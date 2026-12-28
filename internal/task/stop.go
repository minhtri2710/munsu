package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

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
	// (the watcher, once a council's notice is read), StopReplaced (the watcher, for the next
	// attempt of a run's step), StopParent (a --children stop) or ByPlugin's reason (a plugin
	// command's then: stop).
	By StopReason
	// Requester is the seat, "<task>/<seat>", whose manage request asks for the stop (lockFor).
	Requester string
	// Base, when set, is the commit whose history proves a writer's work merged, in place of the
	// base branch: a dry run of the stop that follows a merge.
	Base string
	// Keep keeps every branch, so work that is committed need not be merged.
	Keep bool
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

// StopResult is what a stop did, or with DryRun would do: the branches it Deleted and Kept,
// each child task it Stopped, each it Reparented, with the root task's lead it went to, and the
// mail each seat a whole-task stop ended never read, Unread, all also when a later step fails;
// Already, when the task or seat was stopped before; Applied, the plugins whose pending stop
// apply a stop of a stopped task ran, and Pending, those a dry run's would run; Moved, the task
// as its tasks/.done record holds it; and Notices, for the caller to deliver: the stop apply
// hooks' notices, and the release notices of a whole stop whose lead inbox moves or retires with
// it, or that the watcher runs; Unpassed, each direct task's unpassed warning, also warned;
// Stuck, the queued tasks that never start by themselves after it; Switched, what a direct
// stop's switch of the primary to the base branch did; and Dropped, the files a --discard stop
// deletes with the seats' trees.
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
	Stuck      []string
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
		if r.Moved != nil && !o.DryRun {
			recName := filepath.Base(string(r.Moved.dir))
			if err == nil {
				ClearDonePendingApplyIndex(e, recName)
			} else {
				MarkDonePendingApplyIndex(e, recName)
			}
		}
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
	// base is what merged proves the work against.
	base string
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
	host, err := e.PaneHost(t, t.PaneRoles())
	if err != nil {
		return nil, err
	}
	names, err := t.dir.AllSeatNames()
	if err != nil {
		return nil, refusal.Lead("task "+t.ID+": ", err, "nothing stopped or deleted; make "+t.dir.Seats()+" a readable dir, then run "+again+" again")
	}
	seats := []string{o.Seat}
	if o.Seat == "" {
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
		if err == nil && t.SeatAlive(e, host, name, id) == proc.Unknown {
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

func joined(err error) []error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		return j.Unwrap()
	}
	return []error{err}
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
	} else if c := root.Lead.Chat(); c != "" {
		as = append(as, "workbench chat "+c)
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
		for _, name := range slices.Sorted(maps.Keys(p.ss)) {
			p.t.warnLeft(e, p.host, name)
		}
		p.noteDirect(e)
	}
	if err == nil {
		r.Unread = append(r.Unread, p.t.neverRead(e, p.ss)...)
	}
	if err == nil && p.o.Seat == "" {
		p.warnUnpassed(ctx, e, r)
		p.strand(e, r)
	}
	return err
}

// strand records the queued tasks p's stop leaves stuck.
func (p *stopping) strand(e Env, r *StopResult) {
	ids, err := strands(e.Home, TaskRef{p.t.ID, p.t.UUID}, p.o.why())
	if err != nil {
		e.warn(fmt.Sprintf("munsu cannot tell which queued tasks wait on %s: %v", p.t.ID, err))
	}
	r.Stuck = append(r.Stuck, ids...)
}

func (p *stopping) warnUnpassed(ctx context.Context, e Env, r *StopResult) {
	for _, w := range []string{p.unpassed(ctx, e), p.t.unreviewedWarning()} {
		if w != "" {
			e.warn(w)
			r.Unpassed = append(r.Unpassed, w)
		}
	}
}

// unreviewedWarning warns that t's latest hand-in was never reviewed, so nothing delivers it.
func (t *Task) unreviewedWarning() string {
	sha, err := t.Unreviewed()
	if err != nil {
		return fmt.Sprintf("munsu cannot read the hand-in record of %s (%v), so it cannot say whether its latest hand-in was reviewed", t.ID, err)
	}
	if sha == "" {
		return ""
	}
	return fmt.Sprintf("%s's latest hand-in %s is unreviewed: no round passed it, so munsu delivers nothing of it; review it before you integrate it", t.ID, sha)
}

// act carries out p, planned under lk, which it releases: it reparents p's children for
// --children reparent, then tears the seats down and retires the --seat or moves the task to
// tasks/.done, recording into r what it did as it goes; the stop apply hooks run once the flocks
// are released.
func (p *stopping) act(ctx context.Context, e Env, lk *store.Lock, r *StopResult) error {
	wake := false
	defer func() {
		if wake {
			store.WakeWatch(e.Home)
		}
	}()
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
		wake = true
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
	direct := t.direct(e)
	if err := o.why().write(t.dir); err != nil {
		return t.afterRelease(o, ss, err)
	}
	// The panes it observed are the Human's, never the record's.
	if err := t.dir.RemoveAll(t.dir.Observed()); err != nil {
		return t.afterRelease(o, ss, err)
	}
	done, err := t.toDone(e)
	if err != nil {
		return t.afterRelease(o, ss, err)
	}
	rec := *t
	rec.dir = taskdir.Dir(done)
	rec.warnStoppedBudget(e)
	e.event(rec.dir, taskdir.Event{Kind: taskdir.EventTaskStopped, Detail: string(o.why())})
	if pending {
		rec.dir.Remove(rec.dir.StopPending())
	}
	r.Unread, r.Moved, r.Notices = append(r.Unread, rec.neverRead(e, ss)...), &rec, append(r.Notices, held...)
	gone = true
	lk.Unlock()
	p.strand(e, r)
	_, err = apply(ctx, e, t, done, pa, r)
	if err == nil {
		ClearDonePendingApplyIndex(e, filepath.Base(done))
	} else {
		MarkDonePendingApplyIndex(e, filepath.Base(done))
	}
	store.Unflock(al)
	al = nil
	if t.Parent != "" && t.Parent != o.Requester && o.By != StopParent && o.By != StopCouncil {
		t.toParent(e, o, done, slices.Concat(r.Branches(), r.Unpassed[u:]))
	}
	if direct {
		t.leave(ctx, e, o.Discard, r)
	}
	wake = true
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

// toDone moves t's dir to tasks/.done/<id>.<UTC seconds>, taking the first second from now whose
// name is free (recordNameTaken), so each stop of a reused id keeps its own record; store.Rename
// fsyncs both dirs. Each name is in the sparse index before the move: an index it cannot
// write fails the stop with nothing moved. A move that fails takes its name out again; one that
// a crash cut short leaves an entry with no record, which readers skip and which costs a later
// stop that second.
func (t *Task) toDone(e Env) (string, error) {
	rt, err := ensureDone(e)
	if err != nil {
		return "", err
	}
	defer rt.Close()
	for sec := e.Sys.now().UTC().Unix(); ; sec++ {
		name := taskdir.RecordName(t.ID, sec)
		if taken, err := recordNameTaken(rt, t.ID, name); err != nil {
			return "", err
		} else if taken {
			continue
		}
		if err := indexDone(e, rt, t.ID, name); err != nil {
			return "", err
		}
		done := e.Home.Done(name)
		err := store.Rename(e.Home.Tasks(), string(t.dir), done)
		switch {
		case err == nil:
			settleDone(rt, e, t.ID, name)
			return done, nil
		case !errors.Is(err, fs.ErrExist):
			if _, lerr := rt.Lstat(name); errors.Is(lerr, fs.ErrNotExist) {
				removeDoneIndex(e, t.ID, name)
			}
			return done, err
		}
	}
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
	// The next attempt starts where this one ran, so it holds to the rule of a restart.
	if o.By == StopReplaced {
		for _, name := range slices.Sorted(maps.Keys(ss)) {
			if err := e.notLeft(t, p.host, name); err != nil {
				return nil, nil, err
			}
		}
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
		// Count the last turn before archiving. A launch without an ident
		// cannot be proven ended and remains unknown, not free.
		if st := ss[name]; t.Headless(name) && st.Collected < st.Gen {
			if _, err := t.ident(name); err == nil {
				if _, _, _, err := t.Collect(e, name, st); err != nil {
					e.warn(fmt.Sprintf("cannot collect %s before stop: %v", t.tag(name), err))
				}
			}
		}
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
				unlock, err := worktree.LockRepo(gctx, g, t.trees)
				if err == nil {
					_, err = g.Run(gctx, "worktree", "remove", "--force", "--", wt)
					unlock()
				}
				if err != nil {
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
// whose files or state cannot be read is not, nor a pane seat with no host to read it.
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
		// The watcher runs a headless seat; no resume does.
		if name == except || t.resumeSkips(name, s) || t.Headless(name) {
			continue
		}
		if id, err := t.ident(name); err != nil || host == nil || host.Alive(t.addr(name), id) != proc.Alive {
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
