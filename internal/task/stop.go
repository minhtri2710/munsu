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
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// Children is what a stop does with the task's live child tasks: with neither, it refuses.
type Children string

const (
	ChildrenStop     Children = "stop"
	ChildrenReparent Children = "reparent"
)

type StopOpts struct {
	Seat     string
	Discard  bool
	Children Children
	// DryRun runs the stop's checks before the kills and reports what it would do.
	DryRun bool
	// By names who stops the task when it is not the Human's CLI and no seat asked: StopCouncil
	// (the watcher, once a council's notice is read), StopParent (a --children stop) or ByPlugin's
	// reason (a plugin command's then: stop).
	By StopReason
	// Requester is the seat, "<task>/<seat>", whose manage request asks for the stop (lockFor).
	Requester string
	// UUID, when set, is the task the stop is for: a later task at the id is left alone.
	UUID string
}

func (o StopOpts) why() StopReason {
	switch {
	case o.By != "":
		return o.By
	case o.Requester != "":
		return stopRequest(o.Requester)
	case o.Discard:
		return StopDiscard
	}
	return StopCommand
}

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
	return o.cmd(id) + " --children " + string(o.Children)
}

func reparent(e Env, id string, lead pane.Addr) error {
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
	return Deleted{branch, sha, repo, fmt.Sprintf("git -C %s branch %s %s", ShellArg(repo), ShellArg(branch), sha)}
}

func (d Deleted) String() string {
	return fmt.Sprintf("deleted branch %s at %s; restore it with %s", d.Branch, d.Sha, d.Restore)
}

// Kept is a branch a seat made in place of its munsu branch, which a stop never deletes. A clone's
// branch only the clone holds, which a stop fetches into the primary before it removes the clone,
// has From, the name it had there; it is Branch in the primary, unless the primary holds that
// name with other work.
type Kept struct {
	Deleted
	Seat string `json:"seat"`
	From string `json:"from,omitempty"`
}

func (k Kept) text(is, how string) string {
	if k.From == "" {
		return fmt.Sprintf("%s branch %s at %s in %s: %s's tree %s on it, and a stop deletes only the branches munsu made", is, k.Branch, k.Sha, k.Repo, k.Seat, how)
	}
	return fmt.Sprintf("%s branch %s at %s in %s: %s's clone %s it as %s, and a stop fetches it there before it removes the clone", is, k.Branch, k.Sha, k.Repo, k.Seat, how, k.From)
}

func (k Kept) String() string {
	return k.text("kept", map[bool]string{true: "held", false: "was"}[k.From != ""])
}

func (k Kept) Would() string {
	return k.text("would keep", map[bool]string{true: "holds", false: "is"}[k.From != ""])
}

// Detached is the commits on the HEAD of seat Seat's tree Tree that no branch holds, which a --discard
// stop deletes with the tree: Sha is that HEAD, Commits names the newest of them, and Restore
// makes a branch of it in the primary Repo.
type Detached struct {
	Seat    string `json:"seat"`
	Tree    string `json:"tree"`
	Sha     string `json:"sha"`
	Repo    string `json:"repo"`
	Commits string `json:"commits"`
	Restore string `json:"restore"`
}

func (d Detached) text(verb string) string {
	return fmt.Sprintf("%s commits no branch holds%s, on the HEAD of %s's tree %s; restore them with %s", verb, d.Commits, d.Seat, d.Tree, d.Restore)
}

func (d Detached) String() string { return d.text("dropped") }

func (d Detached) Would() string { return d.text("would drop") }

// fileCap is the files a Dropped or a done warning names.
const fileCap = 10

// Dropped is the files of seat Seat's tree Tree that a --discard stop deletes with it, uncommitted,
// untracked or ignored: Count of them, and the first fileCap as Files, with their true paths.
type Dropped struct {
	Seat  string   `json:"seat"`
	Tree  string   `json:"tree"`
	Count int      `json:"count"`
	Files []string `json:"files"`
}

func (d Dropped) text(verb string) string {
	return fmt.Sprintf("%s %s (uncommitted, untracked or ignored) with %s's tree %s, which no branch holds: %s", verb, Count(d.Count, "file"), d.Seat, d.Tree, fileList(d.Files, d.Count))
}

func (d Dropped) String() string { return d.text("dropped") }

func (d Dropped) Would() string { return d.text("would drop") }

// fileList names files, which are the first of n, each on one line: a path may hold a newline or an
// escape.
func fileList(files []string, n int) string {
	s := strings.Join(slices.Collect(func(yield func(string) bool) {
		for _, f := range files {
			if !yield(esc.OneLine(f)) {
				return
			}
		}
	}), ", ")
	if n > len(files) {
		s += fmt.Sprintf(" (and %d more)", n-len(files))
	}
	return s
}

// StopResult is what a stop did, or with DryRun would do: the branches it Deleted and Kept,
// each child task it Stopped, each it Reparented, with the root task's lead it went to, and the
// mail each seat a whole-task stop ended never read, Unread, all also when a later step fails;
// Already, when the task or seat was stopped before; Applied, the plugins whose pending stop
// apply a stop of a stopped task ran, and Pending, those a dry run's would run; Moved, the task
// as its tasks/.done record holds it; and Notices, for the caller to deliver: the stop apply
// hooks' notices, and the release notices of a whole stop whose lead inbox moves or retires with
// it, or that the watcher runs; Unpassed, each direct task's unpassed warning, also warned; and
// Switched, what a direct stop's switch of the primary to the base branch did; and Dropped, the
// files a --discard stop deletes with the seats' trees.
type StopResult struct {
	Dropped    []Dropped
	Detached   []Detached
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
	if err := ValidateID(id); err != nil {
		return StopResult{}, err
	}
	if o.Children != "" && o.Children != ChildrenStop && o.Children != ChildrenReparent {
		return StopResult{}, fmt.Errorf("--children takes stop or reparent, not %q", o.Children)
	}
	if _, err := os.Lstat(e.Home.Tasks(id)); errors.Is(err, fs.ErrNotExist) {
		var r StopResult
		ran, err := retryApply(ctx, e, id, o, &r)
		r.Already, r.Applied = err == nil, ran
		return r, err
	}
	var r StopResult
	var moved bool
	var err error
	if o.DryRun || o.Children == ChildrenStop {
		var p *stopping
		if p, err = checkStop(ctx, e, id, o); err != nil || p == nil {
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
		kids := slices.Sorted(slices.Values(r.Stopped))
		err = fmt.Errorf("%s %s %s stopped: %w", Plural(len(kids), "child task", "child tasks"), and(kids), Plural(len(kids), "is", "are"), err)
	}
	return r, err
}

// checkStop plans stop o of task id with no flock: a dry run, or the check of a --children
// stop's whole tree. A nil plan is a stop with nothing to do.
func checkStop(ctx context.Context, e Env, id string, o StopOpts) (*stopping, error) {
	t, err := Load(e, id)
	if err != nil || o.UUID != "" && t.UUID != o.UUID {
		return nil, err
	}
	p, err := planStop(ctx, e, t, o, o.Typed(id), true)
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
	e.Sys.hook(beforeStopLock)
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
	if _, serr := os.Lstat(placeOf(e.Home, id).dir.TaskYAML()); err == nil || errors.Is(serr, fs.ErrNotExist) {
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
	p, err := planStop(ctx, e, t, o, again, false)
	if err != nil || p == nil {
		lk.Unlock()
		return err == nil, err
	}
	return false, p.act(ctx, e, lk, r)
}

type childRefusal struct{ error }

func (c childRefusal) Unwrap() error { return c.error }

// stopping is one checked stop; root is the root task whose lead --children reparent hands
// kids to, and again the command its rerun steps name. proofs holds owned's proof of each seat,
// taken once per stop.
type stopping struct {
	t      *Task
	o      StopOpts
	host   pane.Host
	ss     map[string]*taskdir.Seat
	proofs map[string]proof
	kids   []*Task
	stops  []*stopping
	root   *Task
	again  string
	// dropped is what teardown found a --discard stop deletes in the trees, and detached the commits
	// no branch holds that go with them.
	dropped  []Dropped
	detached []Detached
}

type proof struct {
	tree worktree.Tree
	err  error
}

func (p *stopping) owned(ctx context.Context, e Env, name string) (worktree.Tree, error) {
	pr, ok := p.proofs[name]
	if !ok {
		pr.tree, pr.err = p.t.owned(ctx, e, name, p.ss[name])
		if p.proofs == nil {
			p.proofs = map[string]proof{}
		}
		p.proofs[name] = pr
	}
	return pr.tree, pr.err
}

// planStop runs stop o's checks before the kills on t, and returns a nil plan for a --seat of a
// seat already retired: nothing is left to stop. With tree, a --children stop plans every child
// too; without it, as under the task's flock, any live child refuses. Its git reads run to
// completion past ctx's end, so a watcher's stop is never refused by its own shutdown.
func planStop(ctx context.Context, e Env, t *Task, o StopOpts, again string, tree bool) (*stopping, error) {
	ctx = context.WithoutCancel(ctx)
	host, err := e.Host(t.Host)
	if err != nil {
		return nil, err
	}
	seats := []string{o.Seat}
	if o.Seat == "" {
		names, err := t.dir.AllSeatNames()
		if err != nil {
			return nil, refusal.Lead("task "+t.ID+": ", err, "nothing stopped or deleted; make "+t.dir.Seats()+" a readable dir, then run "+again+" again")
		}
		seats = nil
		for _, name := range slices.Sorted(slices.Values(names)) {
			if _, err := os.Lstat(t.SeatDir(name).SeatYAML()); err == nil {
				seats = append(seats, name)
			}
		}
	} else if _, r, err := t.role(o.Seat); err != nil || r.HandIn {
		return nil, cmp.Or(err, t.wholeStop(e, "seat "+o.Seat+" is the hand-in seat", ""))
	} else if _, err := os.Lstat(t.SeatDir(o.Seat).SeatYAML()); errors.Is(err, fs.ErrNotExist) && o.Seat != taskdir.Lead {
		return nil, t.unspawned(o.Seat)
	} else if _, dyn := t.Dynamic[o.Seat]; !dyn {
		return nil, t.wholeStop(e, "seat "+o.Seat+" is not a dynamic seat", "only a seat added with munsu spawn can be retired, so ")
	}
	p := &stopping{t: t, o: o, host: host, ss: map[string]*taskdir.Seat{}, again: again}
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
		if err == nil && host.Alive(t.addr(name), id) == proc.Unknown {
			err = errors.New("identity unknown")
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			blocks = append(blocks, refusal.Lead("seat "+t.tag(name)+": ", err, "nothing stopped or deleted; check it with munsu attach "+t.tag(name)))
		}
	}
	if p.kids, err = t.kids(e, o.Seat); err != nil {
		return nil, err
	}
	switch {
	case o.Children == ChildrenStop && tree:
		for _, k := range p.kids {
			kp, err := planStop(ctx, e, k, StopOpts{Children: ChildrenStop, By: StopParent, DryRun: o.DryRun}, again, true)
			if err != nil {
				for _, err := range joined(err) {
					kids = append(kids, childRefusal{fmt.Errorf("child task %s refuses the stop, so nothing stopped: %w", k.ID, err)})
				}
				continue
			}
			p.stops = append(p.stops, kp)
		}
	case o.Children == ChildrenReparent:
		if p.root, err = t.Root(e); err != nil {
			return nil, err
		}
	default:
		if err := p.childless(e); err != nil {
			blocks = append(blocks, err)
		}
	}
	if !o.Discard {
		if err := p.unsaved(ctx, e); err != nil {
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
func (p *stopping) unsaved(ctx context.Context, e Env) error {
	var bad []error
	err := p.clean(ctx, e)
	if err != nil {
		bad = joined(err)
	}
	if err == nil || !errors.As(err, new(stepped)) {
		if err := p.merged(ctx, e); err != nil {
			bad = append(bad, joined(err)...)
		}
	}
	return errors.Join(bad...)
}

// clean refuses while a writer's tree, which teardown deletes, holds uncommitted changes,
// untracked files included; a tree it cannot prove or a git error refuses too, and it names
// every such tree. A direct writer's tree is the primary,
// which the stop keeps, and a reader's is a fresh checkout every spawn, so neither counts.
func (p *stopping) clean(ctx context.Context, e Env) error {
	t, o, again := p.t, p.o, p.again
	proj := e.Config.Projects[t.Project]
	var dirty []string
	var bad []error
	for _, name := range slices.Sorted(maps.Keys(p.ss)) {
		s := p.ss[name]
		role, r, _ := t.role(name)
		if r.Access != layout.AccessWrite || s.Caps().InPrimary {
			continue
		}
		tree, err := p.owned(ctx, e, name)
		if err != nil {
			bad = append(bad, stepped{fmt.Errorf("%w, then run %s again", err, again)})
			continue
		}
		if _, err := os.Lstat(tree.Path); tree.Path == "" || err != nil {
			continue
		}
		at := fmt.Sprintf("%s/%s's tree %s", t.ID, name, tree.Path)
		out, err := e.Git(tree.Path, proj.CacheEnv).Changes(ctx)
		if err != nil {
			// A clone's release removes its dir without git; a git-worktree's runs git there.
			clone := worktree.CapsOf(cmp.Or(s.Provider, t.defaultProvider(e, role))).Fetch
			bad = append(bad, t.unread(at, "changes are not proven committed", err, o, again, clone))
			continue
		}
		if out == "" {
			continue
		}
		// With no HEAD git can read, as on an unborn branch, status lists every file as added,
		// so the tree's changes are unread rather than uncommitted; git runs there, so release
		// does.
		if _, err := e.Git(tree.Path, proj.CacheEnv).Run(ctx, "rev-parse", "--verify", "HEAD"); err != nil {
			bad = append(bad, t.unread(at, "changes are not proven committed", err, o, again, true))
			continue
		}
		dirty = append(dirty, at)
	}
	if len(dirty) > 0 {
		o.Discard = true
		bad = append([]error{&refusal.Refusal{Why: "uncommitted changes in " + strings.Join(dirty, ", "), Step: "commit them there, or drop them with " + o.cmd(t.ID)}}, bad...)
	}
	return errors.Join(bad...)
}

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
	case o.By == StopParent:
		step = fmt.Sprintf("drop its work with %s, or fix git in that tree; then run %s again", o.cmd(t.ID), again)
	default:
		step = fmt.Sprintf("drop its work with %s, or %s", o.cmd(t.ID), step)
	}
	return stepped{&refusal.Refusal{Why: fmt.Sprintf("git cannot read %s (%v), so its %s", at, err, what), Step: step}}
}

// wholeStop refuses a --seat stop that only a stop of all of t can do. Its step is the
// requesting seat's own, Own, only while t has no live child: a seat's stop never takes
// --children, so with one it is refused and the seat asks up.
func (t *Task) wholeStop(e Env, why, how string) error {
	step := how + "stop the whole task with munsu stop " + t.ID
	if ks, err := t.kids(e, ""); err != nil || len(ks) > 0 {
		return &refusal.Refusal{Why: why, Step: step}
	}
	return &refusal.Refusal{Why: why, Step: step, Own: step}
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
	if root, err := p.t.Root(e); err == nil {
		step += fmt.Sprintf(", or hand them to %s with %s --children reparent", e.rootLead(root), cmd)
	}
	return &refusal.Refusal{Why: fmt.Sprintf("%s has live children %s", strings.TrimSuffix(p.t.ID+"/"+p.o.Seat, "/"), strings.Join(ids, ", ")), Step: step}
}

func (t *Task) Root(e Env) (*Task, error) {
	chain, err := t.ancestors(e, "")
	if err != nil {
		return nil, err
	}
	return chain[len(chain)-1], nil
}

// rootLead names root's lead, for a refusal's step and for StopResult.Reparented: its label, and
// its pane or that it has none.
func (e Env) rootLead(root *Task) string {
	var as []string
	if l := e.Config.Labels["lead"]; l != "" {
		as = append(as, l)
	}
	if root.Lead.IsZero() {
		as = append(as, "no pane")
	} else {
		as = append(as, "pane "+root.Lead.String())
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
	if p.o.Children == ChildrenReparent {
		for _, k := range p.kids {
			if r.Reparented == nil {
				r.Reparented = map[string]string{}
			}
			r.Reparented[k.ID] = e.rootLead(p.root)
		}
	}
	tg, kept, err := p.teardown(ctx, e, p.t.deliver(e))
	r.Deleted, r.Kept, r.Dropped, r.Detached = append(r.Deleted, tg...), append(r.Kept, kept...), append(r.Dropped, p.dropped...), append(r.Detached, p.detached...)
	if err == nil {
		p.noteDirect(e)
	}
	if err == nil {
		r.Unread = append(r.Unread, p.t.neverRead(e, p.ss)...)
	}
	if err == nil && p.o.Seat == "" {
		p.warnUnpassed(ctx, e, r)
	}
	return err
}

func (p *stopping) warnUnpassed(ctx context.Context, e Env, r *StopResult) {
	if w := p.unpassed(ctx, e); w != "" {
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
	if o.Children == ChildrenReparent {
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
	if o.Seat == "" && (t.Parent == "" || o.By == StopParent || o.By == StopCouncil || o.Requester != "") {
		notices = func(ns []plugin.Notice) { held = append(held, ns...) }
		defer func() {
			if !gone {
				t.notices(e, held)
			}
		}()
	}
	tg, kept, err := p.teardown(ctx, e, notices)
	r.Dropped, r.Detached = append(r.Dropped, p.dropped...), append(r.Detached, p.detached...)
	if r.Deleted, r.Kept = append(r.Deleted, tg...), append(r.Kept, kept...); err != nil {
		return err
	}
	p.noteDirect(e)
	// A stop that finished clears the one it ran again; until then a failure keeps it.
	pr, pending := t.pendingStop()
	pending = pending && (o.Seat == "" || pr.Seat == o.Seat)
	if o.Seat != "" {
		if err := t.dir.Remove(t.SeatDir(o.Seat).Hold()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return t.afterRelease(o, ss, err)
		}
		r.Unread = append(r.Unread, t.neverRead(e, ss)...)
		s := *ss[o.Seat]
		s.Retired, s.Tree, s.Branch = true, worktree.Tree{}, ""
		if err := t.dir.WriteYAML(t.SeatDir(o.Seat).SeatYAML(), &s); err != nil {
			return t.afterRelease(o, ss, err)
		}
		if pending {
			t.dir.Remove(t.dir.StopPending())
		}
		return nil
	}
	// Read after the kills, so no seat commits past the list.
	u := len(r.Unpassed)
	p.warnUnpassed(ctx, e, r)
	pa := pendingApply{Plugins: t.Plugins, Discard: o.Discard, Event: hook.Stop.Event(t.UUID, "apply")}
	if err := t.dir.WriteYAML(t.dir.PendingApply(), pa); err != nil {
		return t.afterRelease(o, ss, err)
	}
	// No one reaches the record before the move, so its flock is free; under the task flocks it is
	// taken without a wait, and it is released before the parent's flock is waited on.
	al, err := lockRecord(t.dir.PendingApply(), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return t.afterRelease(o, ss, err)
	}
	defer func() { store.Unflock(al) }()
	if err := os.MkdirAll(e.Home.Done(), 0o700); err != nil {
		return t.afterRelease(o, ss, err)
	}
	direct := t.direct(e)
	if err := o.why().write(t.dir); err != nil {
		return t.afterRelease(o, ss, err)
	}
	done, err := t.toDone(e)
	if err != nil {
		return t.afterRelease(o, ss, err)
	}
	rec := *t
	rec.dir = taskdir.Dir(done)
	if pending {
		rec.dir.Remove(rec.dir.StopPending())
	}
	r.Unread, r.Moved, r.Notices = append(r.Unread, rec.neverRead(e, ss)...), &rec, append(r.Notices, held...)
	gone = true
	lk.Unlock()
	_, err = apply(ctx, e, t, done, pa, r)
	store.Unflock(al)
	al = nil
	if t.Parent != "" && t.Parent != o.Requester && o.By != StopParent && o.By != StopCouncil {
		t.toParent(e, o, done, slices.Concat(r.Branches(), r.Unpassed[u:]))
	}
	if direct {
		t.leave(ctx, e, o.Discard, r)
	}
	return err
}

// toParent posts a stopped notice to the parent seat of child t, which stop o moved to record
// done, naming who stopped it and the branches it deleted and kept, under the parent's flock: a
// parent that is no longer live gets none.
func (t *Task) toParent(e Env, o StopOpts, done string, branches []string) {
	pid, _, ok := t.parentSeat()
	if !ok {
		return
	}
	e.Sys.hook(beforeParentLock)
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
		how = strings.TrimPrefix(o.why().Text(t.Parent), "stopped ")
	}
	var last time.Time
	text := strings.Join(slices.Concat([]string{fmt.Sprintf("task %s was stopped %s", t.ID, how)}, branches, []string{"its record is " + done}), "; ")
	if _, err := p.Post(seat, t.NoticeKey(NoticeStopped, ""), text, time.Now(), &last); err != nil {
		e.warn(fmt.Sprintf("notice of the stop of %s to %s: %v", t.ID, t.Parent, err))
	}
}

// Dir is t's dir: tasks/<id>, or the tasks/.done record a stop moved it to.
func (t *Task) Dir() taskdir.Dir { return t.dir }

// toDone moves t's dir to tasks/.done/<id>.<UTC seconds>, taking the first second from now that
// no record of the id holds, so each stop of a reused id keeps its own record; store.Rename
// fsyncs both dirs.
func (t *Task) toDone(e Env) (string, error) {
	for sec := time.Now().UTC().Unix(); ; sec++ {
		done := e.Home.Done(taskdir.RecordName(t.ID, sec))
		err := store.Rename(e.Home.Tasks(), string(t.dir), done)
		if !errors.Is(err, fs.ErrExist) {
			return done, err
		}
	}
}

// leave ends a direct task's stop. The primary keeps every file and commit, and
// switches back to the project's home branch only while it is clean and still on the task's;
// a switch is recorded into r. Its git calls run to completion past ctx's end.
func (t *Task) leave(ctx context.Context, e Env, discard bool, r *StopResult) {
	ctx, proj := context.WithoutCancel(ctx), e.Config.Projects[t.Project]
	g, home := e.Git(proj.Path, proj.CacheEnv), cmp.Or(proj.Base, "main")
	dirty, serr := g.Changes(ctx)
	if dirty != "" {
		e.warn(fmt.Sprintf("uncommitted changes in %s stay for the Human", proj.Path))
	}
	if n, err := g.Count(ctx, t.BaseSha+"..refs/heads/"+t.BaseBranch); discard && err == nil && n != "0" {
		tip, _ := g.Run(ctx, "rev-parse", "--verify", "refs/heads/"+t.BaseBranch)
		e.warn(fmt.Sprintf("commits %s..%s stay on %s; undo by hand (git revert)", t.BaseSha, tip, t.BaseBranch))
	}
	head, _, _ := g.Branch(ctx)
	step := fmt.Sprintf("switch it with git -C %s switch %s", ShellArg(proj.Path), ShellArg(home))
	if dirty != "" {
		step = fmt.Sprintf("commit the changes, or stash them with git -C %s stash -u, then %s", ShellArg(proj.Path), step)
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

// noteDirect says that --discard drops nothing of the seats that write in the primary, which a
// stop keeps.
func (p *stopping) noteDirect(e Env) {
	var seats []string
	for _, name := range slices.Sorted(maps.Keys(p.ss)) {
		if _, r, _ := p.t.role(name); p.o.Discard && r.Access == layout.AccessWrite && p.ss[name].Caps().InPrimary {
			seats = append(seats, p.t.tag(name))
		}
	}
	if len(seats) > 0 {
		e.warn(fmt.Sprintf("--discard drops nothing of %s, whose work is in the primary %s, which a stop keeps", and(seats), e.Config.Projects[p.t.Project].Path))
	}
}

// dropOf is the files a --discard stop deletes with seat name's tree, which release removes whole,
// ignored files included: none for a reader, a direct writer, a seat with no tree, or a tree whose
// files git cannot list.
func (p *stopping) dropOf(ctx context.Context, e Env, name string) (Dropped, bool) {
	t, proj := p.t, e.Config.Projects[p.t.Project]
	if _, r, _ := t.role(name); !p.o.Discard || r.Access != layout.AccessWrite || p.ss[name].Caps().InPrimary {
		return Dropped{}, false
	}
	tree, err := p.owned(ctx, e, name)
	if err != nil || tree.Path == "" {
		return Dropped{}, false
	}
	if _, err := os.Lstat(tree.Path); err != nil {
		return Dropped{}, false
	}
	files, err := e.Git(tree.Path, proj.CacheEnv).Files(ctx, true)
	if err != nil || len(files) == 0 {
		return Dropped{}, false
	}
	return Dropped{t.tag(name), tree.Path, len(files), files[:min(len(files), fileCap)]}, true
}

// fetches reports whether seat name's tree is a clone, whose commits reach the primary only by a
// fetch.
func (p *stopping) fetches(e Env, name string) bool {
	role, _, _ := p.t.role(name)
	return worktree.CapsOf(cmp.Or(p.ss[name].Provider, p.t.defaultProvider(e, role))).Fetch
}

// strayList names the commits on the HEAD of seat name's tree g that no branch holds, which the
// primary shares with a git-worktree tree. A clone's other branches are fetched into the primary
// by a stop, so with rescued they hold commits too; a refusal, which comes before any fetch, counts
// only its seat branch and its remotes, the primary's.
func (p *stopping) strayList(ctx context.Context, e Env, name string, g worktree.Git, rescued bool) (string, error) {
	args := []string{"HEAD", "--not", "--branches", "--remotes", "--tags"}
	if p.fetches(e, name) && !rescued {
		args = []string{"HEAD", "--not", "--remotes"}
		if _, err := g.Run(ctx, "rev-parse", "--verify", "-q", "refs/heads/"+p.ss[name].Branch); err == nil {
			args = append(args, "refs/heads/"+p.ss[name].Branch)
		}
	}
	return commitList(ctx, g, args)
}

// strayOf is the commits on the HEAD of writer seat name's tree that no branch holds, which a
// --discard stop deletes with the tree: none for a reader, a direct writer, a seat with no tree or
// a HEAD git cannot read.
func (p *stopping) strayOf(ctx context.Context, e Env, name string) (Detached, bool) {
	t, proj := p.t, e.Config.Projects[p.t.Project]
	if _, r, _ := t.role(name); !p.o.Discard || r.Access != layout.AccessWrite || p.ss[name].Caps().InPrimary {
		return Detached{}, false
	}
	tree, err := p.owned(ctx, e, name)
	if err != nil || tree.Path == "" {
		return Detached{}, false
	}
	if _, err := os.Lstat(tree.Path); err != nil {
		return Detached{}, false
	}
	g := e.Git(tree.Path, proj.CacheEnv)
	cs, err := p.strayList(ctx, e, name, g, true)
	if err != nil || cs == "" {
		return Detached{}, false
	}
	head, err := g.Run(ctx, "rev-parse", "--verify", "HEAD")
	primary, perr := t.primary(e)
	if err != nil || perr != nil {
		return Detached{}, false
	}
	return Detached{t.tag(name), tree.Path, head, primary, strings.TrimPrefix(cs, " "), fmt.Sprintf("git -C %s branch %s %s", ShellArg(primary), ShellArg(seatBranch(t.ID, name)+"-detached"), head)}, true
}

// cloneBranches are the branches of seat name's clone, other than its munsu branch, whose commits
// neither that branch nor the clone's remotes, the primary's, hold: they die with the clone. Each
// is Kept in the primary under its own name, as a git-worktree seat's branch is, or, when the
// primary holds that name with other work, under munsu/<task>-<seat>-<name>-<sha7>, which no
// other work holds. The clone's tip is Sha; a branch git cannot read is left out.
func (p *stopping) cloneBranches(ctx context.Context, e Env, g worktree.Git, name string) []Kept {
	t, s := p.t, p.ss[name]
	tree, err := p.owned(ctx, e, name)
	if _, serr := os.Lstat(tree.Path); err != nil || tree.Path == "" || serr != nil || s.Branch == "" || !p.fetches(e, name) {
		return nil
	}
	cg := e.Git(tree.Path, e.Config.Projects[t.Project].CacheEnv)
	out, err := cg.Run(ctx, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/")
	if err != nil {
		return nil
	}
	not := []string{"--not", "--remotes"}
	if _, err := cg.Run(ctx, "rev-parse", "--verify", "-q", "refs/heads/"+s.Branch); err == nil {
		not = append(not, "refs/heads/"+s.Branch)
	}
	var ks []Kept
	for l := range strings.Lines(out) {
		ref, tip, _ := strings.Cut(strings.TrimSpace(l), " ")
		b, _ := strings.CutPrefix(ref, "refs/heads/")
		if n, err := cg.Count(ctx, slices.Concat([]string{tip}, not)...); b == s.Branch || err != nil || n == "0" {
			continue
		}
		to := b
		if have, err := g.Run(ctx, "rev-parse", "--verify", "-q", "refs/heads/"+b); err == nil && have != tip {
			to = fmt.Sprintf("munsu/%s-%s-%s-%.7s", t.ID, name, b, tip)
		}
		ks = append(ks, Kept{Deleted{Branch: to, Sha: tip, Repo: g.Dir}, t.tag(name), b})
	}
	slices.SortFunc(ks, func(x, y Kept) int { return strings.Compare(x.Branch, y.Branch) })
	return ks
}

// rescue fetches into the primary g what only seat name's clone holds, before its release removes
// it: the seat's branch, so the stop deletes it there and names a restore, its cloneBranches, which
// it returns as kept, and, with head, the tree's HEAD. A fetch that fails is returned in fails,
// naming the clone and the ref; head, or that branch, is then not kept.
func (p *stopping) rescue(ctx context.Context, e Env, g worktree.Git, name string, head bool) (bool, []Kept, []error) {
	t, s := p.t, p.ss[name]
	tree, err := p.owned(ctx, e, name)
	if _, serr := os.Lstat(tree.Path); err != nil || tree.Path == "" || serr != nil {
		return false, nil, nil
	}
	var fails []error
	fail := func(what string, err error) { fails = append(fails, t.fetchFail(name, what, tree.Path, g, err)) }
	ref := "refs/heads/" + s.Branch
	if _, err := e.Git(tree.Path, e.Config.Projects[t.Project].CacheEnv).Run(ctx, "rev-parse", "--verify", ref); s.Branch != "" && err == nil {
		if _, err := g.Run(ctx, "fetch", "--no-tags", "--", tree.Path, "+"+ref+":"+ref); err != nil {
			fail("branch "+s.Branch, err)
		}
	}
	var kept []Kept
	for _, k := range p.cloneBranches(ctx, e, g, name) {
		// No +: a branch of other work in the primary is never moved.
		if _, err := g.Run(ctx, "fetch", "--no-tags", "--", tree.Path, "refs/heads/"+k.From+":refs/heads/"+k.Branch); err != nil {
			fail("branch "+k.From, err)
			continue
		}
		kept = append(kept, k)
	}
	if !head {
		return false, kept, fails
	}
	if _, err := g.Run(ctx, "fetch", "--no-tags", "--no-write-fetch-head", "--", tree.Path, "HEAD"); err != nil {
		fail("HEAD", err)
		return false, kept, fails
	}
	return true, kept, fails
}

func (t *Task) fetchFail(name, what, clone string, g worktree.Git, err error) error {
	return fmt.Errorf("seat %s: git cannot fetch the %s of its clone %s into the primary %s (%v)", t.tag(name), what, clone, g.Dir, err)
}

// refClash is the ref in g that keeps the branch from being created: one named by a leading part
// of it, or one beneath it, as git cannot hold both munsu/t1-a and munsu/t1-a/x. A dry run and the
// stop's check before its kills use it, as git fetch --dry-run writes no ref and so finds none.
func refClash(ctx context.Context, g worktree.Git, branch string) string {
	parts := strings.Split(branch, "/")
	for i := 1; i < len(parts); i++ {
		if _, err := g.Run(ctx, "rev-parse", "--verify", "-q", "refs/heads/"+strings.Join(parts[:i], "/")); err == nil {
			return strings.Join(parts[:i], "/")
		}
	}
	out, _ := g.Run(ctx, "for-each-ref", "--count=1", "--format=%(refname:short)", "refs/heads/"+branch+"/")
	return out
}

// clashes are the fetches of rescue that name a ref in the primary g already holds a part of, as
// rescue would return them, but without any write, and the branches they would create.
func (p *stopping) clashes(ctx context.Context, e Env, g worktree.Git, name string) (fails []error, branches []string) {
	t, s := p.t, p.ss[name]
	tree, err := p.owned(ctx, e, name)
	if _, serr := os.Lstat(tree.Path); err != nil || tree.Path == "" || serr != nil || !p.fetches(e, name) {
		return nil, nil
	}
	check := func(what, branch string) {
		if c := refClash(ctx, g, branch); c != "" {
			fails = append(fails, t.fetchFail(name, what, tree.Path, g, fmt.Errorf("the primary holds %s, which clashes with %s", c, branch)))
			branches = append(branches, branch)
		}
	}
	if _, err := e.Git(tree.Path, e.Config.Projects[t.Project].CacheEnv).Run(ctx, "rev-parse", "--verify", "refs/heads/"+s.Branch); s.Branch != "" && err == nil {
		check("branch "+s.Branch, s.Branch)
	}
	for _, k := range p.cloneBranches(ctx, e, g, name) {
		check("branch "+k.From, k.Branch)
	}
	return fails, branches
}

// lostWithClone ends the warning of a fetch that fails in a --discard stop.
const lostWithClone = ", so its commits there are lost with the clone"

// rescueRefusal is the refusal of fails, the fetches that rescue or clashes found failing.
func (p *stopping) rescueRefusal(fails []error) *refusal.Refusal {
	return &refusal.Refusal{
		Why:  errors.Join(fails...).Error() + "; the clone is kept",
		Step: fmt.Sprintf("resolve the fetch, such as a ref in the primary whose name clashes with the branch, then run %s again, or run %s --discard to drop the clone", p.again, p.again),
	}
}

// doomedTip is doomed's tip, but for a clone's seat, whose branch only the clone holds until a
// stop fetches it, the clone's tip.
func (p *stopping) doomedTip(ctx context.Context, e Env, g worktree.Git, name string, fetched bool) (string, bool) {
	s := p.ss[name]
	if !fetched {
		if tree, err := p.owned(ctx, e, name); s.Branch != "" && err == nil && tree.Path != "" && p.fetches(e, name) {
			if tip, err := e.Git(tree.Path, e.Config.Projects[p.t.Project].CacheEnv).Run(ctx, "rev-parse", "--verify", "refs/heads/"+s.Branch); err == nil {
				return tip, true
			}
		}
	}
	return doomed(ctx, g, s)
}

// subjectCap is the bytes of a seat-written commit subject a stop message quotes.
const subjectCap = 200

// commitList names the commits that rev-list args selects in g: the newest few, their
// seat-written subjects quoted within subjectCap, and how many more, as " (...)". It is ""
// when args select none.
func commitList(ctx context.Context, g worktree.Git, args []string) (string, error) {
	n, err := g.Count(ctx, args...)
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
		cs = append(cs, fmt.Sprintf("%s %q", h, strings.ToValidUTF8(subj[:min(len(subj), subjectCap)], "")))
	}
	if m, _ := strconv.Atoi(n); m > len(cs) {
		cs = append(cs, fmt.Sprintf("%d more", m-len(cs)))
	}
	return " (" + and(cs) + ")", nil
}

// unpassed warns of the commits on a direct task's hand-in branch that no round passed: those
// past the last passed sha, which the warning names to integrate, or, with no round passed, those
// since the task started. A direct stop never refuses on them, and its seat may commit
// after a PASS, which the PASS cannot name. Its git calls run to completion past ctx's end.
func (p *stopping) unpassed(ctx context.Context, e Env) string {
	t := p.t
	s := p.ss[t.HandinSeat()]
	if s == nil || !s.Caps().InPrimary {
		return ""
	}
	proj, b := e.Config.Projects[t.Project], s.Branch
	var last *taskdir.Round
	rs, err := t.dir.Rounds()
	if err != nil {
		return fmt.Sprintf("munsu cannot read the rounds of %s (%v), so it cannot name the commits on %s that no round passed", t.ID, err, b)
	}
	for _, r := range slices.Backward(rs) {
		if r.Outcome == taskdir.RoundPass {
			last = &r
			break
		}
	}
	args := []string{"refs/heads/" + b, "^" + t.BaseSha}
	if last != nil {
		args = append(args, "^"+last.Sha)
	}
	cs, err := commitList(context.WithoutCancel(ctx), e.Git(proj.Path, proj.CacheEnv), args)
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

func (p *stopping) madeBranches(ctx context.Context, e Env) (map[string]string, error) {
	t, ss := p.t, p.ss
	// made are the branches seats' trees are on that munsu did not make, read before release
	// removes the trees; each the primary still holds once every branch is deleted is kept.
	made := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(ss)) {
		tree, err := p.owned(ctx, e, name)
		if err != nil {
			return nil, stepped{fmt.Errorf("%w, then run %s again", err, p.again)}
		}
		if ss[name].Caps().InPrimary {
			continue
		}
		// A clone's branches are Kept by cloneBranches.
		if b := t.seatBranch(ctx, e, tree.Path, ss[name]); b != "" && !p.fetches(e, name) {
			made[name] = b
		}
	}
	return made, nil
}

func (p *stopping) keptBranches(ctx context.Context, made map[string]string, gone []Deleted, g worktree.Git, primary string) (kept []Kept) {
	for _, name := range slices.Sorted(maps.Keys(made)) {
		tip, err := g.Run(ctx, "rev-parse", "--verify", "refs/heads/"+made[name])
		if err == nil && !slices.ContainsFunc(gone, func(d Deleted) bool { return d.Branch == made[name] }) {
			kept = append(kept, Kept{Deleted{Branch: made[name], Sha: tip, Repo: primary}, p.t.tag(name), ""})
		}
	}
	return kept
}

func (p *stopping) checkClashes(ctx context.Context, e Env, g worktree.Git) (fails []error, branches []string) {
	for _, name := range slices.Sorted(maps.Keys(p.ss)) {
		fl, bs := p.clashes(ctx, e, g, name)
		fails, branches = append(fails, fl...), append(branches, bs...)
	}
	return fails, branches
}

func (p *stopping) losses(ctx context.Context, e Env, name string, rescued bool) (Dropped, bool, Detached, bool) {
	d, drops := p.dropOf(ctx, e, name)
	sd, strays := p.strayOf(ctx, e, name)
	return d, drops, sd, strays && (!p.fetches(e, name) || rescued)
}

func (p *stopping) predict(ctx context.Context, e Env, g worktree.Git, primary string, clashing []string) (gone []Deleted, fetched []Kept) {
	for _, name := range slices.Sorted(maps.Keys(p.ss)) {
		fetched = append(fetched, slices.DeleteFunc(p.cloneBranches(ctx, e, g, name), func(k Kept) bool { return slices.Contains(clashing, k.Branch) })...)
		// A dry run fetches nothing and cannot know whether rescue's HEAD fetch fails,
		// so it predicts success; known clashes are handled separately.
		d, drops, sd, strays := p.losses(ctx, e, name, true)
		if drops {
			p.dropped = append(p.dropped, d)
		}
		if strays {
			p.detached = append(p.detached, sd)
		}
		if tip, ok := p.doomedTip(ctx, e, g, name, false); ok && !slices.Contains(clashing, p.ss[name].Branch) {
			gone = append(gone, deleted(p.ss[name].Branch, tip, primary))
		}
	}
	return gone, fetched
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
	made, err := p.madeBranches(gctx, e)
	if err != nil {
		return nil, nil, err
	}
	// A fetch that a clashing ref would fail is refused here, before any kill, by the stop and its
	// dry run alike. With --discard the stop goes on and warns, and its dry run warns the same and
	// leaves out the branches that fetch would have made.
	var clashFails []error
	var clashing []string
	if !o.Discard || o.DryRun {
		clashFails, clashing = p.checkClashes(gctx, e, g)
	}
	if !o.Discard && len(clashFails) > 0 {
		return nil, nil, p.rescueRefusal(clashFails)
	}
	var fetched []Kept
	if o.DryRun {
		for _, f := range clashFails {
			e.warn(f.Error() + lostWithClone)
		}
		gone, fetched = p.predict(gctx, e, g, primary, clashing)
		return gone, append(p.keptBranches(gctx, made, gone, g, primary), fetched...), nil
	}
	names, trees := slices.Sorted(maps.Keys(ss)), []string(nil)
	if closed, unended, err := t.kill(e, p.host, names...); err != nil {
		return nil, nil, t.unkilled(o, ss, closed, unended, err)
	}
	for _, name := range names {
		// The Human's shell lives in the primary, which a direct seat works in.
		if path, err := filepath.EvalSymlinks(ss[name].Tree.Path); ss[name].Tree.Path != "" && !ss[name].Caps().InPrimary && err == nil {
			trees = append(trees, path)
		}
	}
	if err := cwdFree(e, trees, again); err != nil {
		return nil, nil, t.beforeRelease(o, ss, err)
	}
	if !o.Discard {
		if err := p.unsaved(gctx, e); err != nil {
			return nil, nil, t.beforeRelease(o, ss, err)
		}
	}
	// Every rescue runs before any release, so a fetch that fails keeps every clone: a refusal
	// without --discard, which warns and goes on with it.
	rescued := map[string]bool{}
	var fails []error
	for _, name := range names {
		if _, strays := p.strayOf(gctx, e, name); p.fetches(e, name) {
			ok, ks, fl := p.rescue(gctx, e, g, name, strays)
			rescued[name], fetched, fails = ok, append(fetched, ks...), append(fails, fl...)
		}
	}
	if !o.Discard && len(fails) > 0 {
		return nil, nil, t.beforeRelease(o, ss, p.rescueRefusal(fails))
	}
	for _, f := range fails {
		e.warn(f.Error() + lostWithClone)
	}
	for i, name := range names {
		s := ss[name]
		tree, _ := p.owned(gctx, e, name)
		// Read before release removes the tree, recorded once it has.
		d, drops, sd, strays := p.losses(gctx, e, name, rescued[name])
		if err := t.release(ctx, e, name, s, tree, notices); err != nil {
			return gone, nil, t.releaseFailed(o, ss, i, err)
		}
		if drops {
			p.dropped = append(p.dropped, d)
		}
		if strays {
			p.detached = append(p.detached, sd)
		}
		if tip, ok := p.doomedTip(gctx, e, g, name, true); ok {
			// A worktree deleted by hand still holds the branch until its admin entry goes.
			wt, _ := g.Run(gctx, "for-each-ref", "--format=%(worktreepath)", "refs/heads/"+s.Branch)
			if _, err := os.Lstat(wt); wt != "" && errors.Is(err, fs.ErrNotExist) {
				if _, err := g.Run(gctx, "worktree", "remove", "--force", "--", wt); err != nil {
					return gone, nil, t.afterReleaseOf(o, ss, i, err)
				}
			}
			if _, err := g.Run(gctx, "branch", "-D", s.Branch); err != nil {
				return gone, nil, t.afterReleaseOf(o, ss, i, err)
			}
			gone = append(gone, deleted(s.Branch, tip, primary))
		}
		if s.Tmp != "" {
			store.RemoveAll(e.Home.Tmp(), s.Tmp)
		}
		store.RemoveAll(e.Home.Cache(), e.Home.Cache(t.ID, name))
	}
	os.Remove(e.Home.Cache(t.ID))
	os.Remove(t.trees)
	return gone, append(p.keptBranches(gctx, made, gone, g, primary), fetched...), nil
}

// unkilled leads err, a failure of the kills, with what they did, which a seat's request result
// keeps. Of the seats in name order, the first closed had their panes
// closed, and were stopped but for those unended, whose groups were not ended; the next one's
// stop failed before its close. A seat retired before this stop is never named as not stopped.
func (t *Task) unkilled(o StopOpts, ss map[string]*taskdir.Seat, closed int, unended []string, err error) error {
	if closed > 0 {
		err = errors.Join(err, t.markStop(o))
	}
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
	return refusal.Lead(and(append(did, tree+" is kept"))+": ", err, "")
}

// beforeRelease is after for err, a failure once every seat is stopped and before any tree's
// release.
func (t *Task) beforeRelease(o StopOpts, ss map[string]*taskdir.Seat, err error) error {
	return t.after(o, ss, 0, false, err)
}

// afterRelease is after for err, a failure once every seat's tree is released.
func (t *Task) afterRelease(o StopOpts, ss map[string]*taskdir.Seat, err error) error {
	return t.after(o, ss, len(ss), false, err)
}

// afterReleaseOf is after for err, a failure once seat i in name order, and every seat before it,
// released its tree.
func (t *Task) afterReleaseOf(o StopOpts, ss map[string]*taskdir.Seat, i int, err error) error {
	return t.after(o, ss, i+1, false, err)
}

// releaseFailed is after for err, the failed release of seat i in name order, once the seats
// before it released their trees.
func (t *Task) releaseFailed(o StopOpts, ss map[string]*taskdir.Seat, i int, err error) error {
	return t.after(o, ss, i, true, err)
}

// after leads err, a failure once every seat is stopped, with what the stop did by then, which
// a seat's request result keeps. Of the seats in name order, the first
// released had their trees released; failed is a failure of the next seat's release, which may
// have removed part of its tree. A direct seat's tree, the primary, is always kept.
func (t *Task) after(o StopOpts, ss map[string]*taskdir.Seat, released int, failed bool, err error) error {
	if err == nil {
		return nil
	}
	err = errors.Join(err, t.markStop(o))
	names, tree := slices.Sorted(maps.Keys(ss)), "every tree"
	if o.Seat != "" {
		tree = "its tree"
	}
	var freed, kept []string
	for i, name := range names {
		switch s := ss[name]; {
		case s.Tree.Path == "" || failed && i == released:
		case i < released && !s.Caps().InPrimary:
			freed = append(freed, name)
		default:
			kept = append(kept, name)
		}
	}
	did := []string{"the seats of " + t.ID + " are stopped"}
	if o.Seat != "" {
		did = []string{"seat " + t.tag(o.Seat) + " is stopped"}
	}
	step := ""
	if failed {
		did = append(did, "the release of "+t.tag(names[released])+" failed")
		tree = "every other tree"
		step = "run " + o.Typed(t.ID) + " again to finish it"
	}
	of := "the " + Plural(len(freed), "tree", "trees") + " of "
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
	return refusal.Lead(and(did)+": ", err, step)
}

// markStop leaves o for the Human to run again, which ls, doctor and the watcher's notices name
// in place of a restart for a seat the stop already killed: after any failure or refusal past the kills.
func (t *Task) markStop(o StopOpts) error {
	if err := t.dir.WriteYAML(t.dir.StopPending(), pendingStop{Cmd: o.Typed(t.ID), Seat: o.Seat}); err != nil {
		return fmt.Errorf("record pending stop for %s: %w", o.Typed(t.ID), err)
	}
	return nil
}

// pendingStop is the stop that failed or refused once its seats were killed: Cmd runs it again, for Seat, or for
// every seat when Seat is empty.
type pendingStop struct{ Cmd, Seat string }

func (t *Task) pendingStop() (pendingStop, bool) {
	var p pendingStop
	return p, store.ReadYAML(t.dir.StopPending(), 1<<10, &p) == nil && p.Cmd != ""
}

// revived drops the pending stop that a respawn finished: seat "" is a resume of every seat, which
// finishes any; a restart of seat finishes the stop of that seat, and a whole-task stop only once
// every other seat a resume would respawn is alive too (backUp).
func (t *Task) revived(host pane.Host, seat string) {
	if p, ok := t.pendingStop(); ok && (seat == "" || p.Seat == seat || p.Seat == "" && t.backUp(host, seat)) {
		t.dir.Remove(t.dir.StopPending())
	}
}

// backUp reports whether every seat but except, other than those a resume skips, reads alive. A seat
// whose files or state cannot be read is not.
func (t *Task) backUp(host pane.Host, except string) bool {
	seats, err := t.seats()
	if err != nil {
		return false
	}
	for _, name := range seats {
		s, err := t.seat(name)
		if err != nil {
			return false
		}
		if name == except || t.resumeSkips(name, s) {
			continue
		}
		if id, err := t.ident(name); err != nil || host.Alive(t.addr(name), id) != proc.Alive {
			return false
		}
	}
	return true
}

// StopAgain is the command that finishes the stop of seat, "" unless a stop that failed or refused
// after its kills left it for that stop to finish.
func (t *Task) StopAgain(seat string) string {
	if p, ok := t.pendingStop(); ok && (p.Seat == "" || p.Seat == seat) {
		return p.Cmd
	}
	return ""
}

func (t *Task) are(ns []string) string {
	tags := make([]string, len(ns))
	for i, n := range ns {
		tags[i] = t.tag(n)
	}
	return and(tags) + " " + Plural(len(tags), "is", "are")
}

func and(xs []string) string {
	if len(xs) < 2 {
		return strings.Join(xs, "")
	}
	return strings.Join(xs[:len(xs)-1], ", ") + " and " + xs[len(xs)-1]
}

// doomed returns the tip of seat s's branch in the primary g when teardown deletes that branch.
// A direct seat's branch is the task's base branch, which stays.
func doomed(ctx context.Context, g worktree.Git, s *taskdir.Seat) (string, bool) {
	if s.Branch == "" || s.Caps().InPrimary {
		return "", false
	}
	tip, err := g.Run(ctx, "rev-parse", "--verify", "refs/heads/"+s.Branch)
	return tip, err == nil
}

// seatBranch is the branch seat s's proven tree is on when it is neither the seat's munsu branch
// nor the task's base branch: one the seat made, as with git checkout -b. A detached HEAD, or a
// tree that is gone, has none.
func (t *Task) seatBranch(ctx context.Context, e Env, tree string, s *taskdir.Seat) string {
	if _, err := os.Lstat(tree); tree == "" || err != nil {
		return ""
	}
	ref, _, err := e.Git(tree, e.Config.Projects[t.Project].CacheEnv).HeadRef(ctx)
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
func (t *Task) owned(ctx context.Context, e Env, name string, s *taskdir.Seat) (worktree.Tree, error) {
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
	if s.Tree.Path != "" && !s.Caps().InPrimary {
		role, _, _ := t.role(name)
		prov, want := worktree.CapsOf(cmp.Or(s.Provider, t.defaultProvider(e, role))), filepath.Join(t.trees, name)
		tree.Path, err = prove(s.Tree.Path, t.trees)
		if err == nil && tree.Path != "" && prov.AtSeat && !at(tree.Path, want) {
			err = fmt.Errorf("%s is not the seat's tree %s", s.Tree.Path, want)
		}
		if err == nil && prov.Branches {
			tree.CommonDir, err = t.primaryGitDir(ctx, e, s.Tree.CommonDir)
		}
	}
	if b := seatBranch(t.ID, name); err == nil && s.Branch != "" && !s.Caps().InPrimary && s.Branch != b {
		err = fmt.Errorf("branch %s is not the seat's branch %s", s.Branch, b)
	}
	if err == nil && s.Tmp != "" {
		var q string
		q, err = prove(s.Tmp, e.Home.Tmp())
		if base := filepath.Base(s.Tmp); err == nil && q != "" && (!tmpRE.MatchString(base) || !at(q, e.Home.Tmp(base))) {
			err = fmt.Errorf("%s is not a TMPDIR munsu makes, %s", s.Tmp, e.Home.Tmp(tmpShape))
		}
	}
	if err == nil {
		_, err = prove(e.Home.Cache(t.ID, name), e.Home.Cache())
	}
	if errors.As(err, new(store.RootError)) {
		return worktree.Tree{}, refusal.Lead("seat "+t.tag(name)+": ", err, "nothing deleted; make it a real dir again")
	}
	if errors.Is(err, worktree.ErrNoDir) && t.vdir != "" {
		return worktree.Tree{}, refusal.Lead("seat "+t.tag(name)+": ", err, "nothing deleted; end its seats if they still run, then rm -r "+ShellArg(t.vdir))
	}
	if errors.Is(err, worktree.ErrNoDir) {
		return worktree.Tree{}, refusal.Lead("seat "+t.tag(name)+": ", err, fmt.Sprintf("nothing deleted; fix the path of project %s with %s", t.Project, EditConfig))
	}
	if err != nil {
		return worktree.Tree{}, refusal.Lead("seat "+t.tag(name)+": ", err, "nothing deleted; correct or clear it in "+t.SeatDir(name).SeatYAML())
	}
	return tree, nil
}

func (t *Task) commonDir(ctx context.Context, e Env) (string, error) {
	primary, err := t.primary(e)
	if err != nil {
		return "", err
	}
	return e.Git(primary, nil).Run(context.WithoutCancel(ctx), "rev-parse", "--path-format=absolute", "--git-common-dir")
}

// primaryGitDir proves a git-worktree common dir is the primary's, where git worktree remove
// runs, and returns it resolved.
func (t *Task) primaryGitDir(ctx context.Context, e Env, dir string) (string, error) {
	want, err := t.commonDir(ctx, e)
	a, aerr := filepath.EvalSymlinks(dir)
	b, berr := filepath.EvalSymlinks(want)
	if err = cmp.Or(err, aerr, berr); err != nil {
		return "", refusal.Lead("git dir "+dir+" cannot be checked against the primary's: ", err, "")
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
func (t *Task) gitDir(ctx context.Context, e Env, name string, tr worktree.Tree) (string, error) {
	p, err := store.Inside(tr.GitDir, tr.Path)
	if err != nil {
		var common string
		if common, err = t.commonDir(ctx, e); err == nil {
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
			err = fmt.Errorf("its gitdir file names %q, not %s", esc.Strip(strings.TrimSpace(string(raw))), own)
		}
	}
	if err != nil {
		return "", refusal.Lead(fmt.Sprintf("seat %s/%s: git dir %s is neither in its tree nor its own entry in the primary's worktrees: ", t.ID, name, tr.GitDir), err,
			fmt.Sprintf("no lock removed; restore %s, then run the command again", filepath.Join(tr.Path, ".git")))
	}
	return p, nil
}

// release hands seat s's tree, as owned proved it, back to its provider, whose notices go to
// notices, then clears the tree from seat.yaml; s keeps it for the caller's report. A seat that
// never got a tree has nothing to release, and one whose tree is gone only has it cleared.
func (t *Task) release(ctx context.Context, e Env, name string, s *taskdir.Seat, tree worktree.Tree, notices func([]plugin.Notice)) error {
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
	return t.dir.WriteYAML(t.SeatDir(name).SeatYAML(), &c)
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
	var hits []string
	err := waitFor(e.Sys.cwdWait, e.Sys.cwdTick, func() (bool, error) {
		bin, err := store.LookPath("lsof", e.getenv("PATH"))
		var out []byte
		if err == nil {
			out, err = exec.Command(bin, "-n", "-d", "cwd", "-Fpn").Output()
		}
		if err != nil && len(out) == 0 {
			return false, stepped{&refusal.Refusal{Why: fmt.Sprintf("lsof could not list process cwds (%v), so no tree is proven free", err), Step: fmt.Sprintf("install or fix lsof, then run %s again", again)}}
		}
		var pid string
		hits = nil
		for _, l := range strings.Split(string(out), "\n") {
			if p, ok := strings.CutPrefix(l, "p"); ok {
				pid = p
			} else if n, ok := strings.CutPrefix(l, "n"); ok && store.Under(n, trees) {
				hits = append(hits, "pid "+pid+" in "+n)
			}
		}
		return len(hits) == 0, nil
	})
	if errors.Is(err, errNotWithin) {
		return stepped{&refusal.Refusal{Why: fmt.Sprintf("a process has its cwd in a tree (%s)", strings.Join(hits, ", ")), Step: fmt.Sprintf("end it, then run %s again", again)}}
	}
	return err
}

// apply runs the stop apply hooks of p.Plugins, adding their notices to sr, returns the plugins
// whose apply ran and succeeded, then keeps only the calls that did not finish in the
// pending-apply record. Its failure leads with the stopped task and that record, which a seat's
// request result keeps; each failed hook's error, as plugin text, follows its step.
func apply(ctx context.Context, e Env, t *Task, done string, p pendingApply, sr *StopResult) ([]string, error) {
	var ran, failed, why, enable, off []string
	for _, r := range e.Plugins.Run(ctx, p.Plugins, plugin.Call{Hook: hook.Stop, Event: p.Event, Project: t.Project,
		Context: map[string]any{"task": t.ID, "discard": p.Discard}}) {
		sr.Notices = append(sr.Notices, r.Notices...)
		switch {
		case r.OK:
			ran = append(ran, r.Plugin)
		case r.Failed != nil:
			failed, why = append(failed, r.Plugin), append(why, plugin.Failure(r.Plugin, hook.Stop, r.Failed.Error()))
			if e.Plugins.Quarantine(r.Plugin) != "" {
				enable = append(enable, "munsu plugin enable "+r.Plugin)
			}
		default:
			failed, why = append(failed, r.Plugin), append(why, plugin.Failure(r.Plugin, hook.Stop, "refused: "+r.Refuse))
		}
		if !r.OK && e.Plugins.Disabled(r.Plugin, t.Project) {
			off = append(off, r.Plugin)
		}
	}
	rec := taskdir.Dir(done).PendingApply()
	var err error
	if len(failed) == 0 {
		err = taskdir.Dir(done).Remove(rec)
	} else {
		p.Plugins = failed
		if err = taskdir.Dir(done).WriteYAML(rec, p); err == nil {
			retry := "retry it with munsu stop " + t.ID
			if len(enable) > 0 {
				retry = "fix the plugin, run " + strings.Join(enable, " and ") + ", then " + retry
			} else if len(off) > 0 {
				retry = "fix what the hook error names, then run munsu stop " + t.ID + " again"
			}
			failure := "stop apply failed for " + strings.Join(failed, ", ")
			if len(off) > 0 {
				failure += "; " + strings.Join(off, ", ") + " " + Plural(len(off), "is", "are") + " disabled, but this stop's pending apply still runs " + Plural(len(off), "its", "their") + " stop hook"
			}
			err = &refusal.Refusal{Why: failure, Step: retry + "; " + strings.Join(why, " ")}
		}
	}
	if err != nil {
		return nil, refusal.Lead(fmt.Sprintf("task %[1]s is stopped and its stop apply is pending in %[2]s, which munsu stop %[1]s retries: ", t.ID, rec), err, "")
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
	rec := taskdir.Dir(dir).PendingApply()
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
		f, err := store.LockFile(how, func() (*os.File, error) { return os.OpenFile(rec, os.O_RDONLY|syscall.O_NOFOLLOW, 0) })
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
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

func readPending(dir string) (pendingApply, error) {
	var p pendingApply
	err := store.ReadYAML(taskdir.Dir(dir).PendingApply(), 1<<20, &p)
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
		return nil, &refusal.Refusal{Why: "no task " + id + ", so there is nothing to stop", Step: "list the tasks with munsu ls"}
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
		return nil, &refusal.Refusal{Why: fmt.Sprintf("task %s is already stopped%s, so %s %s nothing left to change", id, why, and(flags), Plural(len(flags), "has", "have")), Step: "see its record with munsu ls " + id}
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
	e.Sys.hook(beforeApplyLock)
	lf, err := lockRecord(taskdir.Dir(dir).PendingApply(), syscall.LOCK_EX|syscall.LOCK_NB)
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
	t, err := loadAt(recordPlace(e, id, dir), id)
	if err != nil {
		return nil, err
	}
	if o.UUID != "" && t.UUID != o.UUID {
		return nil, nil
	}
	r.Moved = t
	return apply(ctx, e, t, dir, p, r)
}
