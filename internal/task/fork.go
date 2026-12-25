package task

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// ForkOpts is munsu fork: a new task ID whose seat starts from a copy of the conversation of
// seat From, <task>/<seat>, while it is at Pin. An absent Brief is the source task's.
type ForkOpts struct {
	From, ID, Brief string
	// BriefGiven is set when the caller passed a brief, even an empty one.
	BriefGiven bool
	Pin        Pin
	DryRun     bool
}

// Forking is what munsu fork did, or with DryRun would do: the new task, its forked seat, the
// source, the commit the seat's branch starts at, and how many uncommitted or untracked files of
// the source's tree it does not carry.
type Forking struct {
	Task        *Task
	From, Seat  string
	Tip         string
	Uncommitted int
}

// forkPlan is what a fork gives start in place of a new task's own layout, prompts and base, and
// the seat.yaml its forked seat starts from.
type forkPlan struct {
	layout              *layout.Layout
	prompts             map[string][]byte
	baseBranch, baseSha string
	// profile is the source's, whose applied layout the fork keeps.
	profile string
	seat                string
	record              *taskdir.Seat
}

func unforkable(why string) error {
	return &refusal.Refusal{Why: "munsu fork does not queue a task: " + why, Step: "fork again once that clears"}
}

// Fork starts task o.ID from seat o.From of a live task, which it leaves as it is. It holds the
// source's flock to the end, so the source is neither restarted nor stopped meanwhile. A Forking
// with an error is a task that is live but whose seats did not all start.
func Fork(ctx context.Context, e Env, o ForkOpts) (*Forking, error) {
	if e.Seat != "" {
		return nil, &refusal.Refusal{Why: "only the lead forks a seat", Step: Step(e.Up(), "ask %s")}
	}
	id, name, _ := strings.Cut(o.From, "/")
	if err := cmp.Or(ValidateID(id), ValidateID(o.ID)); err != nil {
		return nil, err
	}
	if o.BriefGiven && strings.TrimSpace(o.Brief) == "" {
		return nil, &refusal.Refusal{Why: fmt.Sprintf("the brief for task %s is empty", o.ID), Step: "give it text with -m, or leave -m out to keep the source's brief"}
	}
	// Refused before the source's flock, which the source's own id would wait on for ever.
	if _, err := os.Lstat(e.Home.Tasks(o.ID)); err == nil && !abandonedCreating(e, e.Home.Tasks(o.ID), true) {
		return nil, taskExists(e, o.ID)
	}
	lk, err := lockFor(e, id, "", "")
	if errors.As(err, new(*store.NoTask)) && stoppedWhy(e, id) != "" {
		return nil, &refusal.Refusal{Why: "task " + id + " is stopped, so munsu forks none of its seats", Step: "read its record with munsu ls " + id}
	}
	if err != nil {
		return nil, err
	}
	defer lk.Unlock()
	t, err := loadLocked(e, id)
	if err != nil {
		return nil, err
	}
	if err := t.pinned(name, o.Pin); err != nil {
		return nil, err
	}
	p, out, err := t.forkPlan(ctx, e, name, o.DryRun)
	if err != nil {
		return nil, err
	}
	brief := o.Brief
	if !o.BriefGiven {
		b, err := os.ReadFile(t.dir.Brief())
		if err != nil {
			return nil, err
		}
		brief = string(bytes.TrimSuffix(b, []byte("\n")))
	}
	if out.Uncommitted > 0 {
		e.warn(fmt.Sprintf("%s in the tree of %s %s not carried: the fork starts at commit %s", Count(out.Uncommitted, "uncommitted file"), out.From, Plural(out.Uncommitted, "is", "are"), out.Tip))
	}
	out.Task, err = Start(ctx, e, StartOpts{ID: o.ID, Brief: brief, Project: t.Project, DryRun: o.DryRun, fork: p, budgetRun: t.budgetRun(),
		Again: fmt.Sprintf("munsu fork %s %s again", out.From, o.ID)})
	if out.Task == nil {
		return nil, err
	}
	return out, err
}

// forkPlan refuses a fork of seat name of t, whose flock the caller holds, or reads what the new
// task takes from it. Only a dry run leaves a clone tree's branch unfetched.
func (t *Task) forkPlan(ctx context.Context, e Env, name string, dryRun bool) (*forkPlan, *Forking, error) {
	from := t.tag(name)
	refuse := func(why, step string) (*forkPlan, *Forking, error) {
		return nil, nil, &refusal.Refusal{Why: "seat " + from + " " + why, Step: step}
	}
	// The new task would hold this one's commits with none of the run's gates on their delivery.
	if t.Workflow != "" {
		return refuse("is of task "+t.ID+", which formula run "+t.Workflow+" gates", "start a new task with munsu start <id> -m TEXT")
	}
	s, err := t.spawned(name)
	if err != nil {
		return nil, nil, err
	}
	role, r, err := t.role(name)
	if err != nil {
		return nil, nil, err
	}
	const writers = "fork a pane writer the layout starts with; munsu ls lists the seats"
	switch {
	case r.Access != layout.AccessWrite:
		return refuse("writes no code, so it has no branch to fork", writers)
	case !slices.Contains(t.Layout.Seats(), name):
		return refuse("is not a seat a new task of layout "+t.Layout.Name+" starts with", writers)
	case r.Headless:
		return refuse("runs headless, whose conversation munsu cannot fork", writers)
	case s.Caps().InPrimary:
		return refuse("works in the primary checkout, which takes no second branch", "fork a seat that has its own tree")
	}
	a, err := harness.Load(s.Harness, e.Home.Harnesses())
	if err != nil {
		return nil, nil, err
	}
	if !a.Forks() {
		return refuse("runs "+a.Name+", which has no session_fork, so munsu cannot fork its conversation", "start a new task with munsu start <id> -m TEXT")
	}
	path, p, err := t.forkTree(ctx, e, name, s)
	if err != nil {
		return nil, nil, err
	}
	rec := &taskdir.Fork{Task: t.ID, UUID: t.UUID, Seat: name, Gen: s.Gen, Harness: a.Name, Session: s.Session, Cwd: path, Conversation: taskdir.ForkPending}
	if err := t.forkable(e, rec); err != nil {
		return nil, nil, err
	}
	proj := e.Config.Projects[t.Project]
	// The new task keeps this base, so startBase's step, which sets another, would not help.
	if _, err := e.Git(proj.Path, proj.CacheEnv).Run(ctx, "rev-parse", "--verify", "-q", "refs/heads/"+t.BaseBranch); worktree.NoRef(err) {
		return refuse("is of task "+t.ID+", whose base branch "+t.BaseBranch+" is gone", "restore that branch in "+proj.Path+", then fork again")
	} else if err != nil {
		return nil, nil, t.gone(e, err)
	}
	g := e.Git(p.Path, proj.CacheEnv)
	branch, detached, err := g.Branch(ctx)
	if err != nil && !detached {
		return nil, nil, err
	}
	if branch != s.Branch {
		return refuse("is not on its branch "+s.Branch+" in "+p.Path+", so its latest commit is unclear", "have it check that branch out, then fork again")
	}
	if rec.Tip, err = g.Run(ctx, "rev-parse", "--verify", "HEAD"); err != nil {
		return nil, nil, err
	}
	dirty, err := g.Files(ctx, false)
	if err != nil {
		return nil, nil, err
	}
	// The primary takes a clone's commits, so the new tree can start at one.
	if s.Caps().Fetch && !dryRun {
		if rec.Tip, err = t.Tip(ctx, e, name); err != nil {
			return nil, nil, err
		}
	}
	prompts := map[string][]byte{}
	for n := range t.Layout.Roles {
		if prompts[n], err = os.ReadFile(t.dir.Role(n)); err != nil {
			return nil, nil, err
		}
	}
	ly := *t.Layout
	return &forkPlan{layout: &ly, prompts: prompts, baseBranch: t.BaseBranch, baseSha: t.BaseSha, profile: t.Profile, seat: name,
			record: &taskdir.Seat{Role: role, Harness: a.Name, Fork: rec}},
		&Forking{From: from, Seat: name, Tip: rec.Tip, Uncommitted: len(dirty)}, nil
}

// forkTree is the proven tree of writer seat name, and its path as its harness sees it.
func (t *Task) forkTree(ctx context.Context, e Env, name string, s *taskdir.Seat) (string, worktree.Tree, error) {
	none := &refusal.Refusal{Why: "seat " + t.tag(name) + " has no tree, so it has no commit to fork from", Step: "restart it with munsu restart " + t.tag(name) + ", then fork again"}
	if s.Tree.Path == "" {
		return "", worktree.Tree{}, none
	}
	tree, err := t.owned(ctx, e, name, s)
	if err != nil || tree.Path == "" {
		return "", worktree.Tree{}, cmp.Or[error](err, none)
	}
	_, p, err := t.provider(e, s.Provider, name, t.deliver(e))
	if err != nil {
		return "", worktree.Tree{}, err
	}
	if tree, err = worktree.VerifyFast(ctx, e.Git("", e.Config.Projects[t.Project].CacheEnv), p, tree.Path); err != nil {
		return "", worktree.Tree{}, refusal.Lead("seat "+t.tag(name)+" tree failed adoption: ", err, "")
	}
	return tree.Path, tree, nil
}

// forkable refuses a copy of f's source conversation: one its harness's store does not hold,
// which has not run, or one whose seat is in a turn. A source task gone or run again since has no
// seat in that turn, and the store alone decides.
func (t *Task) forkable(e Env, f *taskdir.Fork) error {
	a, err := harness.Load(f.Harness, e.Home.Harnesses())
	if err != nil {
		return err
	}
	// Without session_fork the launch would name no conversation and start a blank one.
	if !a.Forks() {
		return &refusal.Refusal{Why: "harness " + a.Name + " has no session_fork now", Step: "restore it in its adapter, or start fresh with munsu restart --fresh"}
	}
	if _, err := sessionFile(e, a, f.Cwd, f.Session); errors.Is(err, harness.ErrNoSessionFile) {
		return &refusal.Refusal{Why: "no conversation of " + f.From() + " has run that " + a.Name + " still holds", Step: "fork a seat that has taken a turn, or start fresh with munsu restart --fresh"}
	} else if err != nil {
		return err
	}
	src, err := Load(e, f.Task)
	if errors.As(err, new(*store.NoTask)) {
		return nil
	}
	if err != nil {
		return err
	}
	if src.UUID != f.UUID {
		return nil
	}
	s, err := src.seat(f.Seat)
	if err != nil || s.Session != f.Session {
		return err
	}
	return src.betweenTurns(e, f.Seat, s)
}

// betweenTurns refuses seat name, read as s, unless its process is proven gone or its hook says
// its turn ended.
func (t *Task) betweenTurns(e Env, name string, s *taskdir.Seat) error {
	busy := func(why string) error {
		return &refusal.Refusal{Why: "seat " + t.tag(name) + " " + why, Step: "wait for its turn to end (munsu ls " + t.ID + " shows it) or exit its harness, then try again"}
	}
	if s.Launch != nil && s.Launch.Gen == s.Gen {
		return busy("has a launch that may be running")
	}
	id, err := t.ident(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	host, err := e.PaneHost(t, t.InPane(name))
	if err != nil {
		return err
	}
	switch t.SeatAlive(e, host, name, id) {
	case proc.Dead:
		return nil
	case proc.Unknown:
		return busy("may be running, its state unknown")
	}
	data, err := t.SeatDir(name).ReadBusy()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// A turn an API error ended is over too.
	switch hs := harness.ParseHookState(data, s.Gen); {
	case hs.Failed:
		return nil
	case hs.Input:
		return busy("waits for a person's answer in a turn")
	case hs.Busy == harness.Working:
		return busy("is in a turn")
	case hs.Busy != harness.Idle:
		return busy("has not said whether it is in a turn")
	}
	return nil
}

// sessionFile is the file a's session store holds conversation sid in, run in dir cwd.
func sessionFile(e Env, a *harness.Adapter, cwd, sid string) (string, error) {
	ss, ok := harness.SessionsOf(a)
	if !ok {
		return "", fmt.Errorf("harness %s names no session_store", a.Name)
	}
	home := e.getenv("HOME")
	// An empty HOME would read a store under the process's own cwd.
	if home == "" {
		return "", errors.New("HOME is not set, so the harness's session store is unknown")
	}
	if real, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = real
	}
	return ss.File(home, cwd, sid)
}

// settleCopy marks s's pending copy, a fork's or a rewind's, made once its harness's store holds
// it, and reports that it did: from then the seat resumes it as its own.
func (t *Task) settleCopy(e Env, name string, s *taskdir.Seat) (bool, error) {
	rw := s.Rewinding()
	if !s.Forking() && rw == nil || s.Session == "" {
		return false, nil
	}
	a, err := harness.Load(s.Harness, e.Home.Harnesses())
	if err != nil {
		return false, err
	}
	path, err := sessionFile(e, a, t.harnessSpawn(name, s).Cwd, s.Session)
	if errors.Is(err, harness.ErrNoSessionFile) {
		return false, nil
	}
	if err != nil {
		return false, refusal.Lead("seat "+t.tag(name)+": ", err, "not respawned")
	}
	if rw == nil {
		s.Fork.Conversation = taskdir.ForkCopied
		return true, nil
	}
	// A copy that stops short of the point is one the harness did not finish.
	ss, _ := harness.SessionsOf(a)
	if ok, err := ss.Holds(path, rw.Point); err != nil {
		return false, refusal.Lead("seat "+t.tag(name)+": ", err, "not respawned")
	} else if !ok {
		return false, &refusal.Refusal{Why: "seat " + t.tag(name) + "'s rewound conversation " + path + " does not reach " + rw.Point,
			Step: "start fresh with munsu restart " + t.tag(name) + " --fresh"}
	}
	rw.Conversation = taskdir.ForkCopied
	return true, nil
}

// rewindable refuses a launch of s's pending rewind with no copy to start from, which would
// start a blank conversation.
func (t *Task) rewindable(e Env, name string, s *taskdir.Seat) error {
	a, err := harness.Load(s.Harness, e.Home.Harnesses())
	if err != nil {
		return err
	}
	fresh := "start fresh with munsu restart " + t.tag(name) + " --fresh"
	if !a.Rewinds() {
		return &refusal.Refusal{Why: "seat " + t.tag(name) + " waits for a rewound conversation, and harness " + a.Name + " has no session_rewind now", Step: "restore it in its adapter, or " + fresh}
	}
	if _, err := os.Lstat(t.SeatDir(name).Cut()); errors.Is(err, fs.ErrNotExist) {
		return &refusal.Refusal{Why: "seat " + t.tag(name) + "'s cut copy of its conversation is gone", Step: fresh}
	} else if err != nil {
		return err
	}
	return nil
}
