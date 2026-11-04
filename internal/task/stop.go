package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/worktree"
)

type StopOpts struct {
	Seat     string
	Discard  bool
	Children string // stop or reparent
	// DryRun runs the stop's checks before the kills and reports what it would do.
	DryRun bool
	// By names who stops the task when it is not the Human's CLI and no seat asked: council (the
	// watcher, once a council's notice is read), parent (a --children stop) or ByPlugin's text (a
	// plugin command's then: stop).
	By string
	// Requester is the seat, "<task>/<seat>", whose manage request asks for the stop (lockFor).
	Requester string
	// UUID, when set, is the task the stop is for: a later task at the id is left alone.
	UUID string
}

// whyFile is the file in a tasks/.done record that names what stopped the task; its text is
// council, parent, request and the requesting seat (a managed stop), ByPlugin's text, discard or
// stop.
const whyFile = "stop-reason"

// pluginWhy is the whyFile text of a stop by plugin's command.
const pluginWhy = "plugin %q %q"

// ByPlugin is StopOpts.By for a stop that plugin's command asked for with then: stop.
func ByPlugin(plugin, command string) string { return fmt.Sprintf(pluginWhy, plugin, command) }

func (o StopOpts) why() string {
	switch {
	case o.By != "":
		return o.By
	case o.Requester != "":
		return "request " + o.Requester
	case o.Discard:
		return "discard"
	}
	return "stop"
}

// cmd is the stop command o is: id, then --seat and --discard as o sets them.
func (o StopOpts) cmd(id string) string {
	cmd := "munsu stop " + id
	if o.Seat != "" {
		cmd += " --seat " + o.Seat
	}
	if o.Discard {
		cmd += " --discard"
	}
	return cmd
}

// Typed is cmd with --children: the command the Human ran, which a rerun step names. A child's
// plan in a parent's --children stop names its parent's instead, never one for the child.
func (o StopOpts) Typed(id string) string {
	if o.Children == "" {
		return o.cmd(id)
	}
	return o.cmd(id) + " --children " + o.Children
}

// reparent hands child task id to the root task's lead.
func reparent(e Env, id, lead string) error {
	lk, err := store.LockTasks(e.Home, []string{id})
	if err != nil {
		return err
	}
	defer lk.Unlock()
	k, err := loadLocked(e, id)
	if err != nil {
		return err
	}
	k.Parent, k.Lead = "", lead
	return k.save()
}

// pendingApply is tasks/.done/<id>.<seconds>/pending-apply.yaml: the stop apply calls with
// no terminal result. It is written before the hooks run, so a crash leaves it too, and the stop
// holds its flock until its apply ends.
type pendingApply struct {
	Plugins []string `yaml:"plugins"`
	Discard bool     `yaml:"discard"`
	Event   string   `yaml:"event"`
}

// Deleted is a branch a stop deleted in the primary Repo, the commit Sha it pointed at, and the
// command that Restores it; a Kept branch has none.
type Deleted struct {
	Branch  string `json:"branch"`
	Sha     string `json:"sha"`
	Repo    string `json:"repo"`
	Restore string `json:"restore,omitempty"`
}

func deleted(branch, sha, repo string) Deleted {
	return Deleted{branch, sha, repo, fmt.Sprintf("git -C %s branch %s %s", repo, branch, sha)}
}

// String names the deleted branch and the command that restores it.
func (d Deleted) String() string {
	return fmt.Sprintf("deleted branch %s at %s; restore it with %s", d.Branch, d.Sha, d.Restore)
}

// Kept is a branch a seat's tree was on in place of its munsu branch, which a stop never deletes.
type Kept struct {
	Deleted
	Seat string `json:"seat"`
}

// String names the kept branch and why the stop left it.
func (k Kept) String() string {
	return fmt.Sprintf("kept branch %s at %s in %s: %s's tree was on it, and a stop deletes only the branches munsu made", k.Branch, k.Sha, k.Repo, k.Seat)
}

// StopResult is what a stop did, or with DryRun would do: the branches it Deleted and Kept,
// each child task it Stopped, each it Reparented, with the root task's lead it went to, and the
// mail each seat a whole-task stop ended never read, Unread, all also when a later step fails;
// Already, when the task or seat was stopped before; Applied, the plugins whose pending stop
// apply a stop of a stopped task ran, and Pending, those a dry run's would run; Moved, the task
// as its tasks/.done record holds it; and Notices, for the caller to deliver: the stop apply
// hooks' notices, and the release notices of a whole stop whose lead inbox moves or retires with
// it, or that the watcher runs; Unpassed, each direct task's unpassed warning, also warned; and
// Switched, what a direct stop's switch of the primary to the base branch did.
type StopResult struct {
	Deleted    []Deleted
	Kept       []Kept
	Already    bool
	Applied    []string
	Pending    []string
	Stopped    []string
	Reparented map[string]string
	Unread     []Unread
	Moved      *Task
	Notices    []plugin.Notice
	Unpassed   []string
	Switched   string
}

// Branches names each branch r deleted, with its restore command, then each it kept.
func (r StopResult) Branches() []string {
	var out []string
	for _, d := range r.Deleted {
		out = append(out, d.String())
	}
	for _, k := range r.Kept {
		out = append(out, k.String())
	}
	return out
}

// Stop retires one seat or the whole task. A stopped task with a pending apply
// retries only the apply, and stopping a stopped task or a retired seat does nothing. A stop
// takes the task's flock, or lockFor's, first and plans under it. A --children stop and a dry run
// check the whole tree with no flock before anything is touched; each
// child is then stopped under its own flock, and its stop apply run, before the parent takes its
// flock. The cwd refusal follows the kills, per task.
func Stop(ctx context.Context, e Env, id string, o StopOpts) (StopResult, error) {
	if err := checkID(id); err != nil {
		return StopResult{}, err
	}
	if o.Children != "" && o.Children != "stop" && o.Children != "reparent" {
		return StopResult{}, fmt.Errorf("--children takes stop or reparent, not %q", o.Children)
	}
	if _, err := os.Lstat(e.Home.Path("tasks", id)); errors.Is(err, fs.ErrNotExist) {
		var r StopResult
		ran, err := retryApply(ctx, e, id, o, &r)
		r.Already, r.Applied = err == nil, ran
		return r, err
	}
	var r StopResult
	var moved bool
	var err error
	if o.DryRun || o.Children == "stop" {
		var p *stopping
		if p, err = checkStop(e, id, o); err != nil || p == nil {
			return StopResult{Already: p == nil && err == nil}, err
		}
		if o.DryRun {
			if err := p.dry(ctx, e, &r); err != nil {
				// A refused dry run did nothing, and the stop would do nothing.
				return StopResult{}, err
			}
			return r, nil
		}
		moved, err = p.stop(ctx, e, &r)
	} else {
		moved, err = stopLocked(ctx, e, id, o, o.Typed(id), o.UUID, &r)
	}
	switch {
	case moved:
		r.Already = true
	case err != nil && len(r.Stopped) > 0:
		// A later failure leads with the children already stopped, as after leads with seats.
		kids, are := slices.Sorted(slices.Values(r.Stopped)), "child task %s is stopped: %w"
		if len(kids) > 1 {
			are = "child tasks %s are stopped: %w"
		}
		err = fmt.Errorf(are, and(kids), err)
	}
	return r, err
}

// checkStop plans stop o of task id with no flock: a dry run, or the check of a --children
// stop's whole tree. A nil plan is a stop with nothing to do.
func checkStop(e Env, id string, o StopOpts) (*stopping, error) {
	t, err := Load(e, id)
	if err != nil || o.UUID != "" && t.UUID != o.UUID {
		return nil, err
	}
	p, err := planStop(e, t, o, o.Typed(id), true)
	if errors.As(err, new(childRefusal)) && !errors.As(err, new(stepped)) {
		return nil, fmt.Errorf("%w; then run %s again", err, o.Typed(id))
	}
	return p, err
}

// lockStop flocks task id for a stop by requester (lockFor) and loads it under the flocks. A
// flock may land on the dir of a task another stop moved meanwhile, so only the path is
// trusted: the task stopped is the one at the id with uuid want, or, with want "", the one
// loaded before the flocks. No task.yaml, or another uuid, means that task is already stopped
// and the id holds another, perhaps one still being created; lockStop then returns no task and
// holds nothing.
func lockStop(e Env, id, requester, want string) (*store.Lock, *Task, error) {
	if want == "" {
		t, err := Load(e, id)
		if err != nil {
			return nil, nil, err
		}
		want = t.UUID
	}
	e.Sys.beforeStopLock()
	lk, err := lockFor(e, id, requester, "")
	if nt := new(store.NoTask); errors.As(err, &nt) && nt.ID == id {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	t, err := Load(e, id)
	if err == nil && t.UUID == want {
		return lk, t, nil
	}
	lk.Unlock()
	if _, serr := os.Lstat(e.Home.Path("tasks", id, "task.yaml")); err == nil || errors.Is(serr, fs.ErrNotExist) {
		return nil, nil, nil
	}
	return nil, nil, err
}

// stopLocked runs stop o of task id under lockStop's flocks, recording into r what it did. It
// reports whether there was nothing to stop: the task is already stopped, or the --seat retired.
func stopLocked(ctx context.Context, e Env, id string, o StopOpts, again, want string, r *StopResult) (bool, error) {
	lk, t, err := lockStop(e, id, o.Requester, want)
	if err != nil || t == nil {
		return err == nil, err
	}
	p, err := planStop(e, t, o, again, false)
	if err != nil || p == nil {
		lk.Unlock()
		return err == nil, err
	}
	return false, p.act(ctx, e, lk, r)
}

// childRefusal is a child task's refusal of its parent's --children stop.
type childRefusal struct{ error }

func (c childRefusal) Unwrap() error { return c.error }

// stopping is one checked stop; root is the root task whose lead --children reparent hands
// kids to, and again the command its rerun steps name. proofs holds owned's proof of each seat,
// taken once per stop.
type stopping struct {
	t      *Task
	o      StopOpts
	host   pane.Host
	ss     map[string]*Seat
	proofs map[string]proof
	kids   []*Task
	stops  []*stopping
	root   *Task
	again  string
}

type proof struct {
	tree worktree.Tree
	err  error
}

// owned is t.owned of seat name, proven on its first call.
func (p *stopping) owned(e Env, name string) (worktree.Tree, error) {
	pr, ok := p.proofs[name]
	if !ok {
		pr.tree, pr.err = p.t.owned(e, name, p.ss[name])
		if p.proofs == nil {
			p.proofs = map[string]proof{}
		}
		p.proofs[name] = pr
	}
	return pr.tree, pr.err
}

// planStop runs stop o's checks before the kills on t, and returns a nil plan for a --seat of a
// seat already retired: nothing is left to stop. With tree, a --children stop plans every child
// too; without it, as under the task's flock, any live child refuses.
func planStop(e Env, t *Task, o StopOpts, again string, tree bool) (*stopping, error) {
	host, err := e.Host(t.Host)
	if err != nil {
		return nil, err
	}
	seats := []string{o.Seat}
	if o.Seat == "" {
		seats = nil
		ents, _ := os.ReadDir(filepath.Join(t.dir, "seats"))
		for _, d := range ents {
			if _, err := os.Lstat(t.seatDir(d.Name(), "seat.yaml")); err == nil {
				seats = append(seats, d.Name())
			}
		}
	} else if _, r, err := t.role(o.Seat); err != nil || r.HandIn {
		return nil, cmp.Or(err, t.wholeStop(e, "seat "+o.Seat+" is the hand-in seat", ""))
	} else if _, err := os.Lstat(t.seatDir(o.Seat, "seat.yaml")); errors.Is(err, fs.ErrNotExist) && o.Seat != "lead" {
		return nil, t.unspawned(o.Seat)
	} else if _, dyn := t.Dynamic[o.Seat]; !dyn {
		return nil, t.wholeStop(e, "seat "+o.Seat+" is not a dynamic seat", "only a seat added with munsu spawn can be retired, so ")
	}
	p := &stopping{t: t, o: o, host: host, ss: map[string]*Seat{}, again: again}
	// blocks are the refusals of the checks below, which one refusal names together; a check
	// that cannot run returns at once, and the merged check runs only once every tree is proven
	// and read by clean.
	var blocks, kids []error
	for _, name := range seats {
		if p.ss[name], err = t.seat(name); err != nil {
			return nil, err
		}
		if name == o.Seat && p.ss[name].Retired {
			return nil, nil
		}
		id, err := t.ident(name)
		if err == nil && host.Alive(t.tag(name), id) == pane.Unknown {
			err = errors.New("identity unknown")
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			blocks = append(blocks, &refusal{fmt.Sprintf("seat %s/%s: %v; nothing stopped or deleted", t.ID, name, err), fmt.Sprintf("check it with munsu attach %s/%s", t.ID, name)})
		}
	}
	if p.kids, err = t.kids(e, o.Seat); err != nil {
		return nil, err
	}
	switch {
	case o.Children == "stop" && tree:
		// --discard never propagates.
		for _, k := range p.kids {
			kp, err := planStop(e, k, StopOpts{Children: "stop", By: "parent", DryRun: o.DryRun}, again, true)
			if err != nil {
				for _, err := range joined(err) {
					kids = append(kids, childRefusal{fmt.Errorf("child task %s refuses the stop, so nothing stopped: %w", k.ID, err)})
				}
				continue
			}
			p.stops = append(p.stops, kp)
		}
	case o.Children == "reparent":
		if p.root, err = t.root(e); err != nil {
			return nil, err
		}
	default:
		if err := p.childless(e); err != nil {
			blocks = append(blocks, err)
		}
	}
	if !o.Discard {
		if err := p.unsaved(e); err != nil {
			blocks = append(blocks, joined(err)...)
		}
	}
	// A child's refusal comes last, so Stop's rerun step follows it.
	if err := errors.Join(append(blocks, kids...)...); err != nil {
		return nil, err
	}
	return p, nil
}

// unsaved refuses while a writer's work is not saved where the stop keeps it: clean's refusal,
// then merged's unless clean's needs its step first.
func (p *stopping) unsaved(e Env) error {
	var bad []error
	err := p.clean(e)
	if err != nil {
		bad = joined(err)
	}
	if err == nil || !errors.As(err, new(stepped)) {
		if err := p.merged(e); err != nil {
			bad = append(bad, joined(err)...)
		}
	}
	return errors.Join(bad...)
}

// clean refuses while a writer's tree, which teardown deletes, holds uncommitted changes,
// untracked files included; a tree it cannot prove or a git error refuses too, and it names
// every such tree. A direct writer's tree is the primary,
// which the stop keeps, and a reader's is a fresh checkout every spawn, so neither counts.
func (p *stopping) clean(e Env) error {
	t, o, again := p.t, p.o, p.again
	ctx, proj := context.Background(), e.Config.Projects[t.Project]
	var dirty []string
	var bad []error
	for _, name := range slices.Sorted(maps.Keys(p.ss)) {
		s := p.ss[name]
		role, r, _ := t.role(name)
		if r.Access != "write" || s.Provider == "direct" {
			continue
		}
		tree, err := p.owned(e, name)
		if err != nil {
			bad = append(bad, stepped{fmt.Errorf("%w, then run %s again", err, again)})
			continue
		}
		if _, err := os.Lstat(tree.Path); tree.Path == "" || err != nil {
			continue
		}
		at := fmt.Sprintf("%s/%s's tree %s", t.ID, name, tree.Path)
		out, err := e.Git(tree.Path, proj.CacheEnv).Run(ctx, "--no-optional-locks", "status", "--porcelain", "--untracked-files=normal")
		if err != nil {
			// A clone's release removes its dir without git; a git-worktree's runs git there.
			clone := cmp.Or(s.Provider, t.defaultProvider(e, role)) == "clone"
			bad = append(bad, t.unread(at, "changes are not proven committed", err, o, again, clone))
			continue
		}
		if out == "" {
			continue
		}
		// With no HEAD git can read, as on an unborn branch, status lists every file as added,
		// so the tree's changes are unread rather than uncommitted; git runs there, so release does.
		if _, err := e.Git(tree.Path, proj.CacheEnv).Run(ctx, "rev-parse", "--verify", "HEAD"); err != nil {
			bad = append(bad, t.unread(at, "changes are not proven committed", err, o, again, true))
			continue
		}
		dirty = append(dirty, at)
	}
	if len(dirty) > 0 {
		o.Discard = true
		bad = append([]error{&refusal{"uncommitted changes in " + strings.Join(dirty, ", "), "commit them there, or drop them with " + o.cmd(t.ID)}}, bad...)
	}
	return errors.Join(bad...)
}

// joined is the errors an errors.Join holds, or err alone.
func joined(err error) []error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		return j.Unwrap()
	}
	return []error{err}
}

// unread refuses when git cannot read a seat's tree. Its step names o with --discard only when
// drops holds, that is when the stop's release can still remove the tree.
func (t *Task) unread(at, what string, err error, o StopOpts, again string, drops bool) error {
	step := fmt.Sprintf("fix git in that tree, then run %s again", again)
	o.Discard = true
	switch {
	case !drops:
	case o.By == "parent":
		step = fmt.Sprintf("drop its work with %s, or fix git in that tree; then run %s again", o.cmd(t.ID), again)
	default:
		step = fmt.Sprintf("drop its work with %s, or %s", o.cmd(t.ID), step)
	}
	return stepped{&refusal{fmt.Sprintf("git cannot read %s (%v), so its %s", at, err, what), step}}
}

// wholeStop refuses a --seat stop that only a stop of all of t can do. Its step is the
// requesting seat's own, OwnStep, only while t has no live child: a seat's stop never takes
// --children, so with one it is refused and the seat asks up.
func (t *Task) wholeStop(e Env, why, how string) error {
	step := how + "stop the whole task with munsu stop " + t.ID
	if ks, err := t.kids(e, ""); err != nil || len(ks) > 0 {
		return &refusal{why, step}
	}
	return &OwnStep{why, step}
}

func (p *stopping) childless(e Env) error {
	if len(p.kids) == 0 {
		return nil
	}
	var ids []string
	for _, k := range p.kids {
		ids = append(ids, k.ID)
	}
	cmd := p.o.cmd(p.t.ID)
	step := fmt.Sprintf("stop them too with %s --children stop", cmd)
	// A broken parent chain leaves no root to hand them to, and reparent refuses it.
	if root, err := p.t.root(e); err == nil {
		step += fmt.Sprintf(", or hand them to %s with %s --children reparent", e.rootLead(root), cmd)
	}
	return &refusal{fmt.Sprintf("%s has live children %s", strings.TrimSuffix(p.t.ID+"/"+p.o.Seat, "/"), strings.Join(ids, ", ")), step}
}

// root is the task at the top of t's parent links.
func (t *Task) root(e Env) (*Task, error) {
	chain, err := t.ancestors(e, "")
	if err != nil {
		return nil, err
	}
	return chain[len(chain)-1], nil
}

// rootLead names root's lead as ls does: its label, and its pane or that it has none.
func (e Env) rootLead(root *Task) string {
	var as []string
	if l := e.Config.Labels["lead"]; l != "" {
		as = append(as, l)
	}
	if root.Lead == "" {
		as = append(as, "no pane")
	} else {
		as = append(as, "pane "+root.Lead)
	}
	return fmt.Sprintf("the lead of root task %s (%s)", root.ID, strings.Join(as, ", "))
}

// stop stops each child p checked, depth first, each under its own flock with its stop apply
// run, then p's task under its flock, recording into r what it stopped, deleted and reparented
// as it goes. A child's failure leaves the parent live, so its step also names the parent's
// rerun. It reports whether p's task was already stopped.
func (p *stopping) stop(ctx context.Context, e Env, r *StopResult) (bool, error) {
	for _, k := range p.stops {
		if moved, err := k.stop(ctx, e, r); moved {
			continue
		} else if errors.As(err, new(stepped)) {
			return false, err
		} else if err != nil {
			return false, stepped{fmt.Errorf("%w; then run %s again", err, p.again)}
		}
		r.Stopped = append(r.Stopped, k.t.ID)
	}
	return stopLocked(ctx, e, p.t.ID, p.o, p.again, p.t.UUID, r)
}

// dry records into r what p would stop, delete, keep and reparent, after teardown's proofs.
func (p *stopping) dry(ctx context.Context, e Env, r *StopResult) error {
	for _, k := range p.stops {
		if err := k.dry(ctx, e, r); errors.As(err, new(stepped)) {
			return err
		} else if err != nil {
			return stepped{fmt.Errorf("%w; then run %s again", err, p.again)}
		}
		r.Stopped = append(r.Stopped, k.t.ID)
	}
	if p.o.Children == "reparent" {
		for _, k := range p.kids {
			if r.Reparented == nil {
				r.Reparented = map[string]string{}
			}
			r.Reparented[k.ID] = e.rootLead(p.root)
		}
	}
	tg, kept, err := p.teardown(ctx, e, p.t.deliver(e))
	r.Deleted, r.Kept = append(r.Deleted, tg...), append(r.Kept, kept...)
	if err == nil {
		r.Unread = append(r.Unread, p.t.neverRead(e, p.ss)...)
	}
	if err == nil && p.o.Seat == "" {
		p.warnUnpassed(e, r)
	}
	return err
}

// warnUnpassed warns of p's unpassed commits, if any, and records the warning into r.
func (p *stopping) warnUnpassed(e Env, r *StopResult) {
	if w := p.unpassed(e); w != "" {
		e.warn(w)
		r.Unpassed = append(r.Unpassed, w)
	}
}

// act carries out p, planned under lk, which it releases: it reparents p's children for
// --children reparent, then tears the seats down and retires the --seat or moves the task to
// tasks/.done, recording into r what it did as it goes; the stop apply hooks run once the flocks
// are released.
func (p *stopping) act(ctx context.Context, e Env, lk *store.Lock, r *StopResult) error {
	defer lk.Unlock()
	t, o, ss := p.t, p.o, p.ss
	if o.Children == "reparent" {
		for _, k := range p.kids {
			if err := reparent(e, k.ID, p.root.Lead); err != nil {
				return err
			}
			if r.Reparented == nil {
				r.Reparented = map[string]string{}
			}
			r.Reparented[k.ID] = e.rootLead(p.root)
		}
	}
	// A whole stop of a root task moves its lead inbox into the record, its parent's --children
	// stop moves or retires the parent seat that is a child's, and a stop the watcher runs moves
	// the seats a release notice names, so release's notices are held until the task is gone, then
	// returned in Notices: the watcher posts them, as it does the stop hooks', into the stopped
	// task's lead's inbox, and a CLI stop prints them. Until then they are delivered.
	notices, held, gone := t.deliver(e), []plugin.Notice(nil), false
	if o.Seat == "" && (t.Parent == "" || o.By == "parent" || o.By == "council" || o.Requester != "") {
		notices = func(ns []plugin.Notice) { held = append(held, ns...) }
		defer func() {
			if !gone {
				t.notices(e, held)
			}
		}()
	}
	tg, kept, err := p.teardown(ctx, e, notices)
	if r.Deleted, r.Kept = append(r.Deleted, tg...), append(r.Kept, kept...); err != nil {
		return err
	}
	n := len(ss)
	if o.Seat != "" {
		if err := os.Remove(t.seatDir(o.Seat, "hold")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return t.after(o, ss, n, false, err)
		}
		r.Unread = append(r.Unread, t.neverRead(e, ss)...)
		s := *ss[o.Seat]
		s.Retired, s.Tree, s.Branch = true, worktree.Tree{}, ""
		return t.after(o, ss, n, false, store.WriteYAML(t.seatDir(o.Seat, "seat.yaml"), &s))
	}
	// Read after the kills, so no seat commits past the list.
	u := len(r.Unpassed)
	p.warnUnpassed(e, r)
	pa := pendingApply{Plugins: t.Plugins, Discard: o.Discard, Event: t.UUID + "/stop/apply"}
	if err := store.WriteYAML(filepath.Join(t.dir, "pending-apply.yaml"), pa); err != nil {
		return t.after(o, ss, n, false, err)
	}
	// No one reaches the record before the move, so its flock is free; under the task flocks it is
	// taken without a wait, and it is released before the parent's flock is waited on.
	al, err := lockRecord(filepath.Join(t.dir, "pending-apply.yaml"), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return t.after(o, ss, n, false, err)
	}
	defer func() { store.Unflock(al) }()
	if err := os.MkdirAll(e.Home.Path("tasks", ".done"), 0o700); err != nil {
		return t.after(o, ss, n, false, err)
	}
	direct := t.direct(e)
	if err := store.WriteFile(filepath.Join(t.dir, whyFile), []byte(o.why()+"\n"), 0o600); err != nil {
		return t.after(o, ss, n, false, err)
	}
	done, err := t.toDone(e)
	if err != nil {
		return t.after(o, ss, n, false, err)
	}
	rec := *t
	rec.dir = done
	r.Unread, r.Moved, r.Notices = append(r.Unread, rec.neverRead(e, ss)...), &rec, append(r.Notices, held...)
	gone = true
	lk.Unlock()
	_, err = apply(ctx, e, t, done, pa, r)
	store.Unflock(al)
	al = nil
	if t.Parent != "" && t.Parent != o.Requester && o.By != "parent" && o.By != "council" {
		t.toParent(e, o, done, slices.Concat(r.Branches(), r.Unpassed[u:]))
	}
	if direct {
		t.leave(e, o.Discard, r)
	}
	return err
}

// toParent posts a stopped notice to the parent seat of child t, which stop o moved to record
// done, naming who stopped it and the branches it deleted and kept, under the parent's flock: a
// parent that is no longer live gets none.
func (t *Task) toParent(e Env, o StopOpts, done string, branches []string) {
	pid, _, ok := t.ParentSeat()
	if !ok {
		return
	}
	e.Sys.beforeParentLock()
	lk, err := store.LockTasks(e.Home, []string{pid})
	if err != nil {
		return
	}
	defer lk.Unlock()
	p, seat, err := t.LeadBox(e)
	if err != nil {
		return
	}
	how := "by the lead with " + o.Typed(t.ID)
	if o.By != "" || o.Requester != "" {
		how = strings.TrimPrefix(whyText(o.why(), t.Parent), "stopped ")
	}
	var last time.Time
	text := strings.Join(slices.Concat([]string{fmt.Sprintf("task %s was stopped %s", t.ID, how)}, branches, []string{"its record is " + done}), "; ")
	if _, err := p.Post(seat, t.NoticeKey("stopped"), text, time.Now(), &last); err != nil {
		e.warn(fmt.Sprintf("notice of the stop of %s to %s: %v", t.ID, t.Parent, err))
	}
}

// Dir is t's dir: tasks/<id>, or the tasks/.done record a stop moved it to.
func (t *Task) Dir() string { return t.dir }

// toDone moves t's dir to tasks/.done/<id>.<UTC seconds>, taking the first second from now that
// no record of the id holds, so each stop of a reused id keeps its own record, then fsyncs both
// dirs; the move is done when that fails, so it is only warned.
func (t *Task) toDone(e Env) (string, error) {
	for sec := time.Now().UTC().Unix(); ; sec++ {
		done := e.Home.Path("tasks", ".done", fmt.Sprintf("%s.%d", t.ID, sec))
		err := os.Rename(t.dir, done)
		if err == nil {
			if err := cmp.Or(store.SyncDir(filepath.Dir(done)), store.SyncDir(filepath.Dir(t.dir))); err != nil {
				e.warn(fmt.Sprintf("the move of task %s to %s may not survive a crash: %v", t.ID, done, err))
			}
		}
		if !errors.Is(err, fs.ErrExist) {
			return done, err
		}
	}
}

// leave ends a direct task's stop. The primary keeps every file and commit, and
// switches back to the project's home branch only while it is clean and still on the task's;
// a switch is recorded into r.
func (t *Task) leave(e Env, discard bool, r *StopResult) {
	ctx, proj := context.Background(), e.Config.Projects[t.Project]
	g, home := e.Git(proj.Path, proj.CacheEnv), cmp.Or(proj.Base, "main")
	dirty, serr := g.Run(ctx, "--no-optional-locks", "status", "--porcelain", "--untracked-files=normal")
	if dirty != "" {
		e.warn(fmt.Sprintf("uncommitted changes in %s stay for the Human", proj.Path))
	}
	if n, err := g.Run(ctx, "rev-list", "--count", t.BaseSha+"..refs/heads/"+t.BaseBranch); discard && err == nil && n != "0" {
		tip, _ := g.Run(ctx, "rev-parse", "--verify", "refs/heads/"+t.BaseBranch)
		e.warn(fmt.Sprintf("commits %s..%s stay on %s; undo by hand (git revert)", t.BaseSha, tip, t.BaseBranch))
	}
	head, _ := g.Run(ctx, "symbolic-ref", "--short", "-q", "HEAD")
	step := fmt.Sprintf("switch it with git -C %s switch %s", proj.Path, home)
	if dirty != "" {
		step = fmt.Sprintf("commit the changes, or stash them with git -C %s stash -u, then %s", proj.Path, step)
	}
	var why error
	switch {
	case t.BaseBranch == home || head == home:
		return
	case serr != nil:
		why = serr
	case head != t.BaseBranch:
		why = fmt.Errorf("it is on %q, not the task's branch %s", head, t.BaseBranch)
	case dirty != "":
		why = errors.New("it has uncommitted changes")
	default:
		if _, why = g.Run(ctx, "switch", "--no-overwrite-ignore", home); why == nil {
			r.Switched = fmt.Sprintf("switched the primary %s from %s to %s", proj.Path, t.BaseBranch, home)
			return
		}
	}
	e.warn(fmt.Sprintf("the primary stays off %s: %v; %s", home, why, step))
}

// merged refuses while a writer's work is not in the base branch, or not proven to be, and names
// every such branch and tree. Its --discard step reruns o.
// Its merge step names only a sha a round passed that holds every tip of a branch, since a
// round covers nothing else; a branch no such sha holds gets the --discard step alone. A --seat
// stop keeps the hand-in seat's branch, so a tip with no commit off that branch and the base
// holds no work of its own.
func (p *stopping) merged(e Env) error {
	t, o, again := p.t, p.o, p.again
	ctx, proj := context.Background(), e.Config.Projects[t.Project]
	g := e.Git(proj.Path, proj.CacheEnv)
	var open, moved, keeps, drops []string
	var bad []error
	tipsOf, heads := map[string][]string{}, map[string]string{}
	// hb is the hand-in seat's tip, read once by the first --seat check that needs it.
	var hb string
	var hbErr error
	// check adds branch to open while one of tips is not in the base branch.
	check := func(branch string, tips []string) bool {
		var err error
		for _, c := range tips {
			if err == nil {
				_, err = g.Run(ctx, "merge-base", "--is-ancestor", c, "refs/heads/"+t.BaseBranch)
			}
		}
		if err == nil {
			return false
		}
		if hs := t.HandinSeat(); o.Seat != "" && hs != "" {
			if hb == "" && hbErr == nil {
				hb, hbErr = t.Tip(ctx, e, hs)
			}
			if hbErr == nil {
				own, oerr := g.Run(ctx, slices.Concat([]string{"rev-list", "--count"}, tips, []string{"^" + hb, "^refs/heads/" + t.BaseBranch})...)
				if oerr == nil && own == "0" {
					return false
				}
			}
		}
		open = append(open, branch)
		tipsOf[branch] = tips
		return true
	}
	for _, name := range slices.Sorted(maps.Keys(p.ss)) {
		s := p.ss[name]
		if s.Branch == "" || s.Provider == "direct" {
			continue
		}
		tree, err := p.owned(e, name)
		if err != nil {
			bad = append(bad, stepped{fmt.Errorf("%w, then run %s again", err, again)})
			continue
		}
		// The tree's HEAD and the branch teardown deletes can differ, as in a detached tree, or
		// in one on a branch the seat made, whose work is that branch's.
		var tips []string
		if _, lerr := os.Lstat(tree.Path); tree.Path != "" && lerr == nil {
			head, err := e.Git(tree.Path, proj.CacheEnv).Run(ctx, "rev-parse", "--verify", "HEAD")
			if err != nil {
				// clean read this tree, so git runs there and its release works too.
				bad = append(bad, t.unread(fmt.Sprintf("%s/%s's tree %s", t.ID, name, tree.Path), "commits are not proven merged", err, o, again, true))
				continue
			}
			if b := t.seatBranch(e, tree.Path, s); b == "" {
				tips = append(tips, head)
			} else if check(b, []string{head}) {
				at := fmt.Sprintf("%s/%s's tree is on %s, a branch munsu did not make, in place of %s", t.ID, name, b, s.Branch)
				// A git-worktree tree shares its branches with the primary, which the stop keeps; a
				// clone's live only in the clone, which release removes.
				tip, ferr := g.Run(ctx, "for-each-ref", "--format=%(objectname)", "refs/heads/"+b)
				switch {
				case ferr != nil:
					bad = append(bad, stepped{fmt.Errorf("git cannot read branch %s in the primary %s (%v); fix git there, then run %s again", b, proj.Path, ferr, again)})
				case tip == head:
					count := "commits"
					n, cerr := g.Run(ctx, "rev-list", "--count", head, "^refs/heads/"+t.BaseBranch)
					if cerr != nil {
						count = fmt.Sprintf("commits that git cannot count (%v)", cerr)
					} else if n == "1" {
						count = "1 commit"
					} else {
						count = n + " commits"
					}
					moved = append(moved, fmt.Sprintf("%s, and %s has %s past %s, up to %s", at, b, count, t.BaseBranch, head))
					keeps, heads[b] = append(keeps, b), head
				default:
					moved = append(moved, fmt.Sprintf("%s, which only that tree holds, with commits %s does not hold, up to %s", at, t.BaseBranch, head))
					drops = append(drops, fmt.Sprintf("%s with %s/%s's tree", b, t.ID, name))
				}
			}
		}
		if b, berr := g.Run(ctx, "rev-parse", "--verify", "refs/heads/"+s.Branch); berr == nil {
			tips = append(tips, b)
		}
		// With no tip, the tree and the branch are both gone: no work is left.
		if len(tips) > 0 {
			check(s.Branch, tips)
		}
	}
	if len(open) == 0 {
		return errors.Join(bad...)
	}
	o.Discard = true
	rs, _ := t.Rounds()
	var passed []Round
	shas := []string{}
	for _, r := range rs {
		if Outcome(r.Outcome) == RoundPass {
			passed, shas = append(passed, r), append(shas, r.Sha)
		}
	}
	base, _ := g.Run(ctx, "rev-parse", "--verify", "refs/heads/"+t.BaseBranch)
	// up is the base branch's upstream as last fetched; stop never fetches.
	up, _ := g.Run(ctx, "rev-parse", "--verify", "-q", t.BaseBranch+"@{upstream}")
	for _, b := range open {
		if !slices.Contains(keeps, b) {
			shas = append(shas, tipsOf[b]...)
		}
	}
	anc := readAncestry(ctx, g, append(shas, base))
	pull := func(sha string) string {
		if up == "" {
			return ""
		}
		if _, err := g.Run(ctx, "merge-base", "--is-ancestor", sha, up); err != nil {
			return ""
		}
		return fmt.Sprintf(", or pull %s there, whose upstream already holds it", t.BaseBranch)
	}
	// held are the rounds whose sha holds every tip of a branch, and past those whose sha a branch
	// holds with commits beyond it: each with its branches, newest round first per branch.
	var held, past []Round
	heldBy, pastBy := map[int][]string{}, map[int][]string{}
	var unpassed []string
	for _, b := range open {
		if slices.Contains(keeps, b) {
			continue
		}
		var in, under *Round
		for _, c := range slices.Backward(passed) {
			if !slices.ContainsFunc(tipsOf[b], func(tip string) bool { return !anc.ancestor(tip, c.Sha) }) {
				in = &c
				break
			}
			if under == nil && slices.ContainsFunc(tipsOf[b], func(tip string) bool { return anc.ancestor(c.Sha, tip) }) {
				under = &c
			}
		}
		switch {
		case in != nil:
			if heldBy[in.N] == nil {
				held = append(held, *in)
			}
			heldBy[in.N] = append(heldBy[in.N], b)
		case under != nil:
			if pastBy[under.N] == nil {
				past = append(past, *under)
			}
			pastBy[under.N] = append(pastBy[under.N], b)
		default:
			unpassed = append(unpassed, b)
		}
	}
	round := ""
	if t.HandinSeat() != "" {
		round = ", or have a round pass them first"
	}
	// commits names the commits of b that the base and not do not hold, as commitList does. It is
	// "" when git cannot list them.
	commits := func(b string, not ...string) string {
		args := slices.Concat(tipsOf[b], []string{"^refs/heads/" + t.BaseBranch})
		for _, n := range not {
			args = append(args, "^"+n)
		}
		cs, _ := commitList(ctx, g, args)
		return cs
	}
	merges := 0
	var steps []string
	for _, r := range held {
		bs := heldBy[r.N]
		merges++
		steps = append(steps, fmt.Sprintf("round %d passed %s, which holds %s: merge that sha in the primary %s%s, or, if it was squash-merged (a squash reads as unmerged), drop %s with %s",
			r.N, r.Sha, and(bs), proj.Path, pull(r.Sha), plural(bs, "the branch", "the branches"), o.cmd(t.ID)))
	}
	for _, r := range past {
		bs := pastBy[r.N]
		has := plural(bs, "has", "have")
		var named []string
		for _, b := range bs {
			named = append(named, b+commits(b, r.Sha))
		}
		if anc.ancestor(r.Sha, base) {
			steps = append(steps, fmt.Sprintf("round %d passed %s, which %s already holds, and %s %s commits past it that no round passed: drop them with %s%s",
				r.N, r.Sha, t.BaseBranch, and(named), has, o.cmd(t.ID), round))
			continue
		}
		merges++
		steps = append(steps, fmt.Sprintf("round %d passed %s, and %s %s commits past it that no round passed: merge that sha in the primary %s%s, then drop the rest with %s%s",
			r.N, r.Sha, and(named), has, proj.Path, pull(r.Sha), o.cmd(t.ID), round))
	}
	var named []string
	for _, b := range unpassed {
		named = append(named, b+commits(b))
		// A hand-in branch rewritten after its pass holds no passed sha, though the base may.
		if hs := t.HandinSeat(); hs == "" || b != t.Branch(hs) {
			continue
		}
		for _, r := range slices.Backward(passed) {
			if anc.ancestor(r.Sha, base) {
				steps = append(steps, fmt.Sprintf("round %d passed %s, which %s already holds, and %s no longer holds it", r.N, r.Sha, t.BaseBranch, b))
				break
			}
		}
	}
	if len(unpassed) > 0 {
		it := plural(unpassed, "it", "them")
		after := map[bool]string{false: "", true: "after the merge, "}[merges == 1]
		if merges > 1 {
			after = "after the merges, "
		}
		step := fmt.Sprintf("no round passed %s: %sdrop %s with %s", and(named), after, it, o.cmd(t.ID))
		if round != "" {
			step += ", or have a round pass " + it + " first"
		}
		steps = append(steps, step)
	}
	if len(keeps) > 0 {
		// A kept branch is unreviewed unless a round passed its head.
		unreviewed := slices.DeleteFunc(slices.Clone(keeps), func(b string) bool {
			return slices.ContainsFunc(passed, func(r Round) bool { return r.Sha == heads[b] })
		})
		step := fmt.Sprintf("%s stops the task and keeps %s", o.cmd(t.ID), and(keeps))
		switch {
		case len(unreviewed) == len(keeps):
			step += ", unreviewed, for your own git"
		case len(unreviewed) > 0:
			step += fmt.Sprintf(" for your own git, %s unreviewed", and(unreviewed))
		default:
			step += " for your own git"
		}
		if round != "" && len(unreviewed) > 0 {
			step += ", or have a round pass " + plural(unreviewed, "it", "them") + " first"
		}
		steps = append(steps, step)
	}
	if len(drops) > 0 {
		steps = append(steps, "--discard drops "+and(drops))
	}
	rule := fmt.Sprintf("%s not merged into %s", strings.Join(open, ", "), t.BaseBranch)
	// A --seat stop checks the hand-in seat's branch too, so its refusal states that rule. Only a
	// git-worktree seat's branch is in the primary, whence the hand-in seat can merge it, so only
	// its refusal leads with that merge; a clone's lives in its clone alone.
	if hs := t.HandinSeat(); o.Seat != "" && hs != "" && hbErr == nil {
		if hsb := t.Branch(hs); hsb != t.BaseBranch {
			rule = fmt.Sprintf("%s %s commits that neither %s, the hand-in seat's branch, nor %s holds", strings.Join(open, ", "), plural(open, "has", "have"), hsb, t.BaseBranch)
		}
		if role, _, _ := t.role(o.Seat); cmp.Or(p.ss[o.Seat].Provider, t.defaultProvider(e, role)) == "git-worktree" {
			var merges []string
			for _, b := range open {
				_, lead := t.HandinMerge(b)
				merges = append(merges, lead)
			}
			steps = append([]string{strings.Join(merges, "; ") + ", then run " + again + " again"}, steps...)
		}
	}
	why := strings.Join(append([]string{rule}, moved...), "; ")
	return errors.Join(append([]error{&refusal{why, strings.Join(steps, "; ")}}, bad...)...)
}

// commitList names the commits that rev-list args selects in g: the newest few, their
// seat-written subjects quoted within the status cap, and how many more, as " (...)". It is ""
// when args select none.
func commitList(ctx context.Context, g worktree.Git, args []string) (string, error) {
	n, err := g.Run(ctx, slices.Concat([]string{"rev-list", "--count"}, args)...)
	if err != nil {
		return "", err
	}
	out, err := g.Run(ctx, slices.Concat([]string{"log", "-n3", "--format=%h %s"}, args, []string{"--"})...)
	if err != nil || out == "" {
		return "", err
	}
	var cs []string
	for _, l := range strings.Split(out, "\n") {
		h, subj, _ := strings.Cut(l, " ")
		cs = append(cs, fmt.Sprintf("%s %q", h, strings.ToValidUTF8(subj[:min(len(subj), StatusCap)], "")))
	}
	if m, _ := strconv.Atoi(n); m > len(cs) {
		cs = append(cs, fmt.Sprintf("%d more", m-len(cs)))
	}
	return " (" + and(cs) + ")", nil
}

// unpassed warns of the commits on a direct task's hand-in branch that no round passed: those
// past the last passed sha, which the warning names to integrate, or, with no round passed, those
// since the task started. A direct stop never refuses on them, and its seat may commit
// after a PASS, which the PASS cannot name.
func (p *stopping) unpassed(e Env) string {
	t := p.t
	s := p.ss[t.HandinSeat()]
	if s == nil || s.Provider != "direct" {
		return ""
	}
	proj, b := e.Config.Projects[t.Project], s.Branch
	var last *Round
	rs, _ := t.Rounds()
	for _, r := range slices.Backward(rs) {
		if Outcome(r.Outcome) == RoundPass {
			last = &r
			break
		}
	}
	args := []string{"refs/heads/" + b, "^" + t.BaseSha}
	if last != nil {
		args = append(args, "^"+last.Sha)
	}
	cs, err := commitList(context.Background(), e.Git(proj.Path, proj.CacheEnv), args)
	switch {
	case err != nil:
		return fmt.Sprintf("git cannot list the commits on %s that no round of %s passed (%v)", b, t.ID, err)
	case cs == "":
		return ""
	case last == nil:
		return fmt.Sprintf("no round of %s passed, so no round passed the commits on %s since it started%s", t.ID, b, cs)
	}
	return fmt.Sprintf("%s has commits past %s, the sha round %d of %s passed, that no round passed%s; integrate %s, not the branch, as in git push origin %s:refs/heads/%s",
		b, last.Sha, last.N, t.ID, cs, last.Sha, last.Sha, b)
}

// ancestry is the commit graph above the best common ancestor, base, of a set of commits,
// read in a fixed number of git calls whatever the set's size, so ancestor answers any pair of
// them. Every commit of the set is base or above it: one below would be an ancestor of all
// of them, so base itself.
type ancestry struct {
	base    string
	have    map[string]bool
	parents map[string][]string
}

// readAncestry reads the ancestry of shas in the primary g; a sha that is not a commit there
// is in no relation, and a git error leaves every sha in none.
func readAncestry(ctx context.Context, g worktree.Git, shas []string) ancestry {
	a := ancestry{have: map[string]bool{}, parents: map[string][]string{}}
	out, err := g.Run(ctx, slices.Concat([]string{"rev-list", "--no-walk", "--ignore-missing"}, slices.DeleteFunc(slices.Clone(shas), func(s string) bool { return s == "" }))...)
	have := strings.Fields(out)
	if err != nil || len(have) == 0 {
		return a
	}
	// With no common ancestor, base stays "" and the walk reads the whole history.
	a.base, _ = g.Run(ctx, slices.Concat([]string{"merge-base", "--octopus"}, have)...)
	args := slices.Concat([]string{"rev-list", "--parents"}, have)
	if a.base != "" {
		args = append(args, "^"+a.base)
	}
	if out, err = g.Run(ctx, args...); err != nil {
		return a
	}
	for _, s := range have {
		a.have[s] = true
	}
	for l := range strings.Lines(out) {
		if f := strings.Fields(l); len(f) > 0 {
			a.parents[f[0]] = f[1:]
		}
	}
	return a
}

// ancestor reports whether commit x is y or an ancestor of y, as git merge-base --is-ancestor
// does.
func (a ancestry) ancestor(x, y string) bool {
	if !a.have[x] || !a.have[y] {
		return false
	}
	if x == a.base {
		return true
	}
	seen, next := map[string]bool{}, []string{y}
	for len(next) > 0 {
		c := next[len(next)-1]
		next = next[:len(next)-1]
		if c == x {
			return true
		}
		if !seen[c] {
			seen[c] = true
			next = append(next, a.parents[c]...)
		}
	}
	return false
}

// plural is one when xs holds one item, else many.
func plural(xs []string, one, many string) string {
	if len(xs) == 1 {
		return one
	}
	return many
}

// teardown runs the stop steps and returns the branches it deleted, also when a later step
// fails, and once it is done those it kept. The caller holds the task flock; again is its
// command, which a refusal tells the Human to run again. Every path it deletes or runs git on is
// proven first, so a refusal stops and deletes nothing. A dry run stops after the proofs and
// returns the branches the stop would delete and keep. Every pane is closed before any seat's
// group gets its hangup wait, which they share. Without o.Discard, unsaved runs again after the
// kills: a writer's edit or commit since the plan keeps every tree and branch, with the seats
// already stopped.
func (p *stopping) teardown(ctx context.Context, e Env, notices func([]plugin.Notice)) ([]Deleted, []Kept, error) {
	t, ss, o, again := p.t, p.ss, p.o, p.again
	primary, err := t.primary(e)
	if err != nil {
		return nil, nil, err
	}
	gctx, proj := context.WithoutCancel(ctx), e.Config.Projects[t.Project]
	g := e.Git(primary, proj.CacheEnv)
	var gone []Deleted
	// made are the branches seats' trees are on that munsu did not make, read before release
	// removes the trees; each the primary still holds once every branch is deleted is kept.
	made := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(ss)) {
		tree, err := p.owned(e, name)
		if err != nil {
			return nil, nil, stepped{fmt.Errorf("%w, then run %s again", err, again)}
		}
		if ss[name].Provider == "direct" {
			continue
		}
		if b := t.seatBranch(e, tree.Path, ss[name]); b != "" {
			made[name] = b
		}
	}
	keep := func() (kept []Kept) {
		for _, name := range slices.Sorted(maps.Keys(made)) {
			tip, err := g.Run(gctx, "rev-parse", "--verify", "refs/heads/"+made[name])
			if err == nil && !slices.ContainsFunc(gone, func(d Deleted) bool { return d.Branch == made[name] }) {
				kept = append(kept, Kept{Deleted{Branch: made[name], Sha: tip, Repo: primary}, t.tag(name)})
			}
		}
		return kept
	}
	if o.DryRun {
		for _, name := range slices.Sorted(maps.Keys(ss)) {
			if tip, ok := doomed(gctx, g, ss[name]); ok {
				gone = append(gone, deleted(ss[name].Branch, tip, primary))
			}
		}
		return gone, keep(), nil
	}
	names, trees := slices.Sorted(maps.Keys(ss)), []string(nil)
	if closed, unended, err := t.kill(e, p.host, names...); err != nil {
		return nil, nil, t.unkilled(o, ss, closed, unended, err)
	}
	for _, name := range names {
		// The Human's shell lives in the primary, which a direct seat works in.
		if path, err := filepath.EvalSymlinks(ss[name].Tree.Path); ss[name].Tree.Path != "" && ss[name].Provider != "direct" && err == nil {
			trees = append(trees, path)
		}
	}
	if err := cwdFree(e, trees, again); err != nil {
		return nil, nil, t.after(o, ss, 0, false, err)
	}
	if !o.Discard {
		if err := p.unsaved(e); err != nil {
			return nil, nil, t.after(o, ss, 0, false, err)
		}
	}
	for i, name := range names {
		s := ss[name]
		tree, _ := p.owned(e, name)
		if err := t.release(ctx, e, name, s, tree, notices); err != nil {
			return gone, nil, t.after(o, ss, i, true, err)
		}
		if tip, ok := doomed(gctx, g, s); ok {
			// A worktree deleted by hand still holds the branch until its admin entry goes.
			wt, _ := g.Run(gctx, "for-each-ref", "--format=%(worktreepath)", "refs/heads/"+s.Branch)
			if _, err := os.Lstat(wt); wt != "" && errors.Is(err, fs.ErrNotExist) {
				if _, err := g.Run(gctx, "worktree", "remove", "--force", "--", wt); err != nil {
					return gone, nil, t.after(o, ss, i+1, false, err)
				}
			}
			if _, err := g.Run(gctx, "branch", "-D", s.Branch); err != nil {
				return gone, nil, t.after(o, ss, i+1, false, err)
			}
			gone = append(gone, deleted(s.Branch, tip, primary))
		}
		if s.Tmp != "" {
			store.RemoveAll(e.Home.Path("t"), s.Tmp)
		}
		store.RemoveAll(e.Home.Path("cache"), e.Home.Path("cache", t.ID, name))
	}
	os.Remove(e.Home.Path("cache", t.ID))
	os.Remove(t.treesDir(e))
	return gone, keep(), nil
}

// unkilled leads err, a failure of the kills, with what they did, which a seat's request result,
// cut at its first "; ", keeps. Of the seats in name order, the first closed had their panes
// closed, and were stopped but for those unended, whose groups were not ended; the next one's
// stop failed before its close. A seat retired before this stop is never named as not stopped.
func (t *Task) unkilled(o StopOpts, ss map[string]*Seat, closed int, unended []string, err error) error {
	names, tree := slices.Sorted(maps.Keys(ss)), "every tree"
	if o.Seat != "" {
		tree = "its tree"
	}
	var did []string
	if ended := slices.DeleteFunc(slices.Clone(names[:closed]), func(n string) bool { return slices.Contains(unended, n) }); len(ended) > 0 {
		did = append(did, t.are(ended)+" stopped")
	}
	switch len(unended) {
	case 0:
	case 1:
		did = append(did, "the stop of "+t.tag(unended[0])+" failed after its pane closed")
	default:
		tags := make([]string, len(unended))
		for i, n := range unended {
			tags[i] = t.tag(n)
		}
		did = append(did, "the stops of "+and(tags)+" failed after their panes closed")
	}
	if closed < len(names) {
		did = append(did, "the stop of "+t.tag(names[closed])+" failed")
		rest := slices.DeleteFunc(slices.Clone(names[closed+1:]), func(n string) bool { return ss[n].Retired })
		if len(rest) > 0 {
			did = append(did, t.are(rest)+" not stopped")
		}
	}
	return fmt.Errorf("%s: %w", and(append(did, tree+" is kept")), err)
}

// after leads err, a failure once every seat is stopped, with what the stop did by then, which
// a seat's request result, cut at its first "; ", keeps. Of the seats in name order, the first
// released had their trees released; failed is a failure of the next seat's release, which may
// have removed part of its tree. A direct seat's tree, the primary, is always kept.
func (t *Task) after(o StopOpts, ss map[string]*Seat, released int, failed bool, err error) error {
	if err == nil {
		return nil
	}
	names, tree := slices.Sorted(maps.Keys(ss)), "every tree"
	if o.Seat != "" {
		tree = "its tree"
	}
	var freed, kept []string
	for i, name := range names {
		switch s := ss[name]; {
		case s.Tree.Path == "" || failed && i == released:
		case i < released && s.Provider != "direct":
			freed = append(freed, name)
		default:
			kept = append(kept, name)
		}
	}
	did := []string{"the seats of " + t.ID + " are stopped"}
	if o.Seat != "" {
		did = []string{"seat " + t.tag(o.Seat) + " is stopped"}
	}
	if failed {
		did = append(did, "the release of "+t.tag(names[released])+" failed")
		tree = "every other tree"
	}
	of := "the tree of "
	if len(freed) > 1 {
		of = "the trees of "
	}
	switch {
	case len(freed) == 0 && (len(kept) > 0 || !failed):
		did = append(did, tree+" is kept")
	case len(freed) == 0:
	case len(kept) == 0 && !failed:
		did = append(did, tree+" is released")
	case len(kept) == 0:
		did = append(did, of+t.are(freed)+" released")
	default:
		did = append(did, of+t.are(freed)+" released", "every other tree is kept")
	}
	return fmt.Errorf("%s: %w", and(did), err)
}

// are names seats ns of t, then is or are.
func (t *Task) are(ns []string) string {
	tags := make([]string, len(ns))
	for i, n := range ns {
		tags[i] = t.tag(n)
	}
	if len(tags) == 1 {
		return tags[0] + " is"
	}
	return and(tags) + " are"
}

// and joins xs with commas and a last "and".
func and(xs []string) string {
	if len(xs) < 2 {
		return strings.Join(xs, "")
	}
	return strings.Join(xs[:len(xs)-1], ", ") + " and " + xs[len(xs)-1]
}

// doomed returns the tip of seat s's branch in the primary g when teardown deletes that branch.
// A direct seat's branch is the task's base branch, which stays.
func doomed(ctx context.Context, g worktree.Git, s *Seat) (string, bool) {
	if s.Branch == "" || s.Provider == "direct" {
		return "", false
	}
	tip, err := g.Run(ctx, "rev-parse", "--verify", "refs/heads/"+s.Branch)
	return tip, err == nil
}

// seatBranch is the branch seat s's proven tree is on when it is neither the seat's munsu branch
// nor the task's base branch: one the seat made, as with git checkout -b. A detached HEAD, or a
// tree that is gone, has none.
func (t *Task) seatBranch(e Env, tree string, s *Seat) string {
	if _, err := os.Lstat(tree); tree == "" || err != nil {
		return ""
	}
	ref, err := e.Git(tree, e.Config.Projects[t.Project].CacheEnv).Run(context.Background(), "symbolic-ref", "-q", "HEAD")
	b, ok := strings.CutPrefix(ref, "refs/heads/")
	if err != nil || !ok || b == s.Branch || b == t.BaseBranch {
		return ""
	}
	return b
}

// owned proves that what seat.yaml records for seat name lies where munsu put it before
// munsu deletes it or runs git on it: a tree inside the task's trees dir,
// exactly <trees dir>/<seat> for a core provider, whose git-worktree common dir is the
// primary's; the branch munsu/<id>-<seat>; a TMPDIR t/<8 hex>; and the seat's cache inside
// cache/. It returns the tree with its proven path and common dir, which callers act on; the
// path is empty when nothing is there.
func (t *Task) owned(e Env, name string, s *Seat) (worktree.Tree, error) {
	prove := func(p, root string) (string, error) {
		q, err := store.Inside(p, root)
		if errors.Is(err, fs.ErrNotExist) {
			return q, nil
		}
		return q, err
	}
	// at reports whether proven path q is p, its parent's links resolved as Inside resolves them.
	at := func(q, p string) bool {
		dir, err := filepath.EvalSymlinks(filepath.Dir(p))
		return err == nil && q == filepath.Join(dir, filepath.Base(p))
	}
	tree := s.Tree
	var err error
	if s.Tree.Path != "" && s.Provider != "direct" {
		role, _, _ := t.role(name)
		prov, want := cmp.Or(s.Provider, t.defaultProvider(e, role)), filepath.Join(t.treesDir(e), name)
		tree.Path, err = prove(s.Tree.Path, t.treesDir(e))
		if err == nil && tree.Path != "" && (prov == "git-worktree" || prov == "clone") && !at(tree.Path, want) {
			err = fmt.Errorf("%s is not the seat's tree %s", s.Tree.Path, want)
		}
		if err == nil && prov == "git-worktree" {
			tree.CommonDir, err = t.primaryGitDir(e, s.Tree.CommonDir)
		}
	}
	if b := "munsu/" + t.ID + "-" + name; err == nil && s.Branch != "" && s.Provider != "direct" && s.Branch != b {
		err = fmt.Errorf("branch %s is not the seat's branch %s", s.Branch, b)
	}
	if err == nil && s.Tmp != "" {
		var q string
		q, err = prove(s.Tmp, e.Home.Path("t"))
		if base := filepath.Base(s.Tmp); err == nil && q != "" && (!tmpRE.MatchString(base) || !at(q, e.Home.Path("t", base))) {
			err = fmt.Errorf("%s is not a TMPDIR munsu makes, %s", s.Tmp, e.Home.Path("t", "<8 hex digits>"))
		}
	}
	if err == nil {
		_, err = prove(e.Home.Path("cache", t.ID, name), e.Home.Path("cache"))
	}
	if errors.As(err, new(store.RootError)) {
		return worktree.Tree{}, fmt.Errorf("seat %s/%s: %w; nothing deleted; make it a real dir again", t.ID, name, err)
	}
	if errors.Is(err, worktree.ErrNoDir) && verifyRE.MatchString(t.ID) {
		return worktree.Tree{}, fmt.Errorf("seat %s/%s: %w; nothing deleted; end its seats if they still run, then rm -r %s", t.ID, name, err, filepath.Dir(t.dir))
	}
	if errors.Is(err, worktree.ErrNoDir) {
		return worktree.Tree{}, fmt.Errorf("seat %s/%s: %w; nothing deleted; fix the path of project %s with %s", t.ID, name, err, t.Project, EditConfig)
	}
	if err != nil {
		return worktree.Tree{}, fmt.Errorf("seat %s/%s: %w; nothing deleted; correct or clear it in %s", t.ID, name, err, t.seatDir(name, "seat.yaml"))
	}
	return tree, nil
}

var tmpRE = regexp.MustCompile(`^[0-9a-f]{8}$`)

// commonDir is the primary's git common dir.
func (t *Task) commonDir(e Env) (string, error) {
	primary, err := t.primary(e)
	if err != nil {
		return "", err
	}
	return e.Git(primary, nil).Run(context.Background(), "rev-parse", "--path-format=absolute", "--git-common-dir")
}

// primaryGitDir proves a git-worktree common dir is the primary's, where git worktree remove
// runs, and returns it resolved.
func (t *Task) primaryGitDir(e Env, dir string) (string, error) {
	want, err := t.commonDir(e)
	a, aerr := filepath.EvalSymlinks(dir)
	b, berr := filepath.EvalSymlinks(want)
	if err = cmp.Or(err, aerr, berr); err != nil {
		return "", fmt.Errorf("git dir %s cannot be checked against the primary's: %w", dir, err)
	}
	if a != b {
		return "", fmt.Errorf("git dir %s is not the primary's %s", dir, want)
	}
	return b, nil
}

// gitDir proves the git dir an adopted tree reports is its own before munsu removes locks
// there: inside the tree, as a clone's or the primary's is, or the tree's own entry in the
// primary's worktrees/, whose gitdir file names the tree's .git, as a git-worktree's is. The
// tree's .git is seat-writable.
func (t *Task) gitDir(e Env, name string, tr worktree.Tree) (string, error) {
	p, err := store.Inside(tr.GitDir, tr.Path)
	if err != nil {
		var common string
		if common, err = t.commonDir(e); err == nil {
			p, err = store.Inside(tr.GitDir, filepath.Join(common, "worktrees"))
		}
		var raw []byte
		if err == nil {
			raw, err = store.ReadNoFollow(filepath.Join(p, "gitdir"), 4<<10)
		}
		// git writes the path relative to the entry under worktree.useRelativePaths.
		named := strings.TrimSpace(string(raw))
		if !filepath.IsAbs(named) {
			named = filepath.Join(p, named)
		}
		dir, derr := filepath.EvalSymlinks(filepath.Dir(named))
		if own := filepath.Join(tr.Path, ".git"); err == nil && (derr != nil || filepath.Base(named) != ".git" || filepath.Join(dir, ".git") != own) {
			err = fmt.Errorf("its gitdir file names %q, not %s", plugin.Strip(strings.TrimSpace(string(raw))), own)
		}
	}
	if err != nil {
		return "", fmt.Errorf("seat %s/%s: git dir %s is neither in its tree nor its own entry in the primary's worktrees: %w; no lock removed; restore %s, then run the command again",
			t.ID, name, tr.GitDir, err, filepath.Join(tr.Path, ".git"))
	}
	return p, nil
}

// release hands seat s's tree, as owned proved it, back to its provider, whose notices go to
// notices, then clears the tree from seat.yaml; s keeps it for the caller's report. A seat that
// never got a tree has nothing to release, and one whose tree is gone only has it cleared.
func (t *Task) release(ctx context.Context, e Env, name string, s *Seat, tree worktree.Tree, notices func([]plugin.Notice)) error {
	if s.Tree.Path == "" {
		return nil
	}
	_, p, err := t.provider(e, s.Provider, name, notices)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(tree.Path); tree.Path != "" && err == nil {
		if err := p.Release(ctx, tree); err != nil {
			return err
		}
	}
	c := *s
	c.Tree = worktree.Tree{}
	return store.WriteYAML(t.seatDir(name, "seat.yaml"), &c)
}

// stepped is a refusal that already names the Human's next command.
type stepped struct{ error }

func (s stepped) Unwrap() error { return s.error }

// cwdFree refuses while a process has its cwd in one of the trees, giving killed seats
// cwdWait to exit.
func cwdFree(e Env, trees []string, again string) error {
	if len(trees) == 0 {
		return nil
	}
	for end := time.Now().Add(e.Sys.cwdWait); ; time.Sleep(100 * time.Millisecond) {
		bin, err := store.LookPath("lsof", e.getenv("PATH"))
		var out []byte
		if err == nil {
			out, err = exec.Command(bin, "-n", "-d", "cwd", "-Fpn").Output()
		}
		if err != nil && len(out) == 0 {
			return stepped{fmt.Errorf("lsof could not list process cwds (%v), so no tree is proven free; install or fix lsof, then run %s again", err, again)}
		}
		var pid string
		var hits []string
		for _, l := range strings.Split(string(out), "\n") {
			if p, ok := strings.CutPrefix(l, "p"); ok {
				pid = p
			} else if n, ok := strings.CutPrefix(l, "n"); ok && store.Under(n, trees) {
				hits = append(hits, "pid "+pid+" in "+n)
			}
		}
		if len(hits) == 0 {
			return nil
		}
		if time.Now().After(end) {
			return stepped{fmt.Errorf("a process has its cwd in a tree (%s); end it, then run %s again", strings.Join(hits, ", "), again)}
		}
	}
}

// apply runs the stop apply hooks of p.Plugins, adding their notices to sr, returns the plugins
// whose apply ran and succeeded, then keeps only the calls that did not finish in the
// pending-apply record. Its failure leads with the stopped task and that record, which a seat's
// request result, cut at its first "; ", keeps; each failed hook's error, as plugin text, follows
// its step.
func apply(ctx context.Context, e Env, t *Task, done string, p pendingApply, sr *StopResult) ([]string, error) {
	var ran, failed, why []string
	for _, r := range e.Plugins.Run(ctx, p.Plugins, plugin.Call{Hook: "stop", Event: p.Event, Project: t.Project,
		Context: map[string]any{"task": t.ID, "discard": p.Discard}}) {
		sr.Notices = append(sr.Notices, r.Notices...)
		switch {
		case r.OK:
			ran = append(ran, r.Plugin)
		case r.Failed != nil:
			failed, why = append(failed, r.Plugin), append(why, plugin.Failure(r.Plugin, "stop", r.Failed.Error()))
		default:
			failed, why = append(failed, r.Plugin), append(why, plugin.Failure(r.Plugin, "stop", "refused: "+r.Refuse))
		}
	}
	rec := filepath.Join(done, "pending-apply.yaml")
	var err error
	if len(failed) == 0 {
		err = os.Remove(rec)
	} else {
		p.Plugins = failed
		if err = store.WriteYAML(rec, p); err == nil {
			err = &refusal{"stop apply failed for " + strings.Join(failed, ", "), "retry it with munsu stop " + t.ID + "; " + strings.Join(why, " ")}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("task %[1]s is stopped and its stop apply is pending in %[2]s, which munsu stop %[1]s retries: %[3]w", t.ID, rec, err)
	}
	return ran, nil
}

// applyState is what a tasks/.done record holds of its stop apply.
type applyState int

const (
	noApply applyState = iota
	// applyRunning: a stop or retry running the apply holds the record's flock.
	applyRunning
	// applyPending: the record is left by a crashed or failed apply, or cannot be read.
	applyPending
)

// applyOf is the state of the stop apply of record dir, the one check of it. With wait, which runs
// once a record is found, it waits out a running apply and reports what that left; with nil, a
// held flock is applyRunning. Only a caller holding no flock may wait.
func applyOf(dir string, wait func()) applyState {
	rec := filepath.Join(dir, "pending-apply.yaml")
	if _, err := os.Lstat(rec); errors.Is(err, fs.ErrNotExist) {
		return noApply
	}
	how := syscall.LOCK_SH | syscall.LOCK_NB
	if wait != nil {
		wait()
		how = syscall.LOCK_SH
	}
	f, err := lockRecord(rec, how)
	switch {
	case errors.Is(err, syscall.EWOULDBLOCK):
		return applyRunning
	case err != nil:
		return applyPending
	case f == nil:
		return noApply
	}
	store.Unflock(f)
	return applyPending
}

// lockRecord flocks pending-apply record rec with how, opening it again until the file flocked
// is the one at rec, since a failed apply replaces it; nil means rec is gone.
func lockRecord(rec string, how int) (*os.File, error) {
	for {
		f, err := os.OpenFile(rec, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if err := syscall.Flock(int(f.Fd()), how); err != nil {
			f.Close()
			return nil, err
		}
		fi, ferr := f.Stat()
		pi, perr := os.Lstat(rec)
		switch {
		case errors.Is(perr, fs.ErrNotExist):
			store.Unflock(f)
			return nil, nil
		case ferr != nil || perr != nil:
			store.Unflock(f)
			return nil, cmp.Or(ferr, perr)
		case os.SameFile(fi, pi):
			return f, nil
		}
		store.Unflock(f)
	}
}

// readPending reads the pending-apply record in tasks/.done record dir.
func readPending(dir string) (pendingApply, error) {
	var p pendingApply
	err := store.ReadYAML(filepath.Join(dir, "pending-apply.yaml"), 1<<20, &p)
	return p, err
}

// retryApply stops a task that is no longer live: it retries a pending apply, recording the
// record's task in r.Moved and returning the plugins whose apply ran and succeeded, or with
// DryRun recording those it would run in r.Pending, and refuses
// --seat, --discard and --children, which have nothing left to change. A managed stop takes
// lockFor's flocks, and holds them through the apply.
func retryApply(ctx context.Context, e Env, id string, o StopOpts, r *StopResult) ([]string, error) {
	// A dry run takes no flock and never waits; a retry waits out a running apply first, holding
	// no flock.
	dir, pend, err := pending(e, id, !o.DryRun)
	switch {
	case err != nil:
		return nil, err
	case dir == "":
		return nil, &refusal{"no task " + id + ", so there is nothing to stop", "list the tasks with munsu ls"}
	}
	var lk *store.Lock
	if o.Requester != "" {
		if lk, err = lockFor(e, id, o.Requester, dir); err != nil {
			return nil, err
		}
		defer lk.Unlock()
	}
	var flags []string
	for flag, set := range map[string]bool{"--seat": o.Seat != "", "--discard": o.Discard, "--children": o.Children != ""} {
		if set {
			flags = append(flags, flag)
		}
	}
	if len(flags) > 0 {
		why := ""
		if r, _ := Stopped(e, id); r != nil && r.Why != "" {
			why = " (" + r.Why + ")"
		}
		slices.Sort(flags)
		list, verb := flags[0], "has"
		if n := len(flags); n > 1 {
			list, verb = strings.Join(flags[:n-1], ", ")+" and "+flags[n-1], "have"
		}
		return nil, &refusal{fmt.Sprintf("task %s is already stopped%s, so %s %s nothing left to change", id, why, list, verb),
			"see its record with munsu ls " + id}
	}
	if !pend {
		return nil, nil
	}
	if o.DryRun {
		if applyOf(dir, nil) != applyPending {
			return nil, nil
		}
		p, err := readPending(dir)
		r.Pending = p.Plugins
		return nil, err
	}
	// The apply runs under the record's flock, so a concurrent retry runs no hook twice and a
	// start waits it out. Under the task flocks it is taken without a wait: an apply that took it
	// first is waited out again with every flock released.
	e.Sys.beforeApplyLock()
	lf, err := lockRecord(filepath.Join(dir, "pending-apply.yaml"), syscall.LOCK_EX|syscall.LOCK_NB)
	switch {
	case errors.Is(err, syscall.EWOULDBLOCK):
		if lk != nil {
			lk.Unlock()
		}
		return retryApply(ctx, e, id, o, r)
	case err != nil || lf == nil:
		return nil, err
	}
	defer store.Unflock(lf)
	p, err := readPending(dir)
	if err != nil {
		return nil, err
	}
	t, err := loadAt(dir, id)
	if err != nil {
		return nil, err
	}
	r.Moved = t
	return apply(ctx, e, t, dir, p, r)
}

// unspawned refuses a seat with no seat.yaml. A dynamic one was recorded by a spawn that
// failed before writing it, and start resumes it; a reader of a round not open yet is recorded
// when its round opens.
func (t *Task) unspawned(name string) error {
	if _, dyn := t.Dynamic[name]; dyn {
		return &refusal{t.ID + "/" + name + " never finished spawning", "resume it with munsu start " + t.ID}
	}
	if m := layout.SeatRE.FindStringSubmatch(name); m != nil && m[2] != "" {
		n, _ := strconv.Atoi(m[2][2:])
		if rs, _ := t.Rounds(); n > len(rs) && slices.Contains(t.Readers(n), name) {
			return &refusal{fmt.Sprintf("%s/%s is a reader of round %d, which has not opened", t.ID, name, n),
				fmt.Sprintf("it spawns when round %d opens; munsu ls %s lists the open round's readers", n, t.ID)}
		}
	}
	return &refusal{t.ID + "/" + name + " is not a spawned seat", "list the seats with munsu ls " + t.ID}
}

// Restart kills and respawns one seat. --fresh starts a new harness session,
// and --harness picks another harness from the role's list. by is the seat of a manage
// request (lockFor), or "" for the lead's own restart.
func Restart(ctx context.Context, e Env, id, name string, fresh bool, harn, by string) error {
	if err := checkID(id); err != nil {
		return err
	}
	lk, err := lockFor(e, id, by, "")
	if err != nil {
		return stopped(e, id, err)
	}
	defer lk.Unlock()
	t, err := loadLocked(e, id)
	if err != nil {
		return err
	}
	roleName, r, err := t.role(name)
	if err != nil {
		return err
	}
	switch {
	case harn != "" && len(r.Harness) == 1 && r.Harness[0] != harn:
		return fmt.Errorf("harness %s is not in role %s's list %v: this task runs that role on %s alone, the harness its layout or its start gave it, and a task keeps its layout; to switch, list both in role %[2]s's harness with %[5]s", harn, roleName, []string(r.Harness), r.Harness[0], t.layoutEdit())
	case harn != "" && !slices.Contains(r.Harness, harn):
		return fmt.Errorf("harness %s is not in role %s's list %v; pick one of them", harn, roleName, []string(r.Harness))
	case harn != "" && r.Access != "write" && !isolates(e, harn):
		return fmt.Errorf("harness %s cannot isolate, which %s seat %s needs; pick an isolate harness from %v", harn, r.Access, name, []string(r.Harness))
	}
	if err := t.restartable(name); err != nil {
		return err
	}
	s, err := t.seat(name)
	if err != nil {
		return err
	}
	// A resume refusal comes before the kill.
	sp := t.harnessSpawn(name, s)
	_, ierr := t.ident(name)
	sp.Resume = !fresh && ierr == nil && s.Session != ""
	if sp.Resume {
		a, err := harness.Load(cmp.Or(harn, s.Harness), e.Home.Path("harnesses"))
		if err == nil {
			err = a.Resumable(sp)
		}
		if err != nil {
			return t.resumeErr(name, err)
		}
	}
	host, err := e.Host(t.Host)
	if err != nil {
		return err
	}
	if err := t.Kill(e, host, name); err != nil {
		return err
	}
	s.Harness, s.Attention, s.AttentionAt, s.AttentionHash, s.Retired = cmp.Or(harn, s.Harness), "", time.Time{}, "", false
	if fresh {
		s.Session = ""
	}
	if err := store.WriteYAML(t.seatDir(name, "seat.yaml"), s); err != nil {
		return err
	}
	if err := t.spawn(ctx, e, host, name, false); err != nil {
		return fmt.Errorf("%w\nfix it, then run munsu restart %s/%s", spawnErr(name, err), t.ID, name)
	}
	return nil
}
