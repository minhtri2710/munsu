package formula

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/redact"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

// Integration is the merge of a task step's passed hand-in Sha into its run's branch, written
// before each act so that a watcher that died is told from one at work. One with an Error holds its
// step: the branch did not move, or, once merged, the task could not be stopped.
type Integration struct {
	// UUID is the task run that handed Sha in, and By the kind of gate that passed it.
	UUID string `yaml:"uuid" json:"-"`
	Sha  string `yaml:"sha" json:"sha"`
	By   Kind   `yaml:"by" json:"by"`
	// From is the run's head the merge was made on, and Merge the commit made.
	From  string     `yaml:"from" json:"from"`
	Merge string     `yaml:"merge,omitempty" json:"merge,omitempty"`
	State MergeState `yaml:"state" json:"state"`
	// Checks are the required checks munsu ran on Merge, nil when the project had none.
	Checks    []task.CheckEvidence `yaml:"checks,omitempty" json:"checks,omitempty"`
	Conflicts []string             `yaml:"conflicts,omitempty" json:"conflicts,omitempty"`
	Error     string               `yaml:"error,omitempty" json:"error,omitempty"`
	At        time.Time            `yaml:"at,omitempty" json:"at,omitzero"`
}

type MergeState string

const (
	Merging  MergeState = "merging"
	Checking MergeState = "checking"
	// Moving is a merge whose required checks passed, which the branch is moved to.
	Moving MergeState = "moving"
	Merged MergeState = "merged"
)

// KindMerge is the Launch of a task step's Integration.
const KindMerge Kind = "merge"

// Head is task.Env.RunHead.
func Head(e task.Env, id string) (task.RunHead, error) {
	var r Run
	if !ValidRunID(id) {
		return task.RunHead{}, fmt.Errorf("invalid formula run ID %q", id)
	}
	if err := store.ReadYAML(e.Home.FormulaRuns(id, "run.yaml"), 32<<20, &r); err != nil {
		return task.RunHead{}, err
	}
	h := task.RunHead{Branch: r.Branch, Sha: r.Head, Base: r.BaseBranch}
	for _, s := range r.Steps {
		if in := s.Integration; in != nil && in.State == Moving {
			h.Next = in.Merge
		}
	}
	return h, r.branched()
}

// branched is why r has no branch munsu can use.
func (r *Run) branched() error {
	if r.Branch != "munsu/run-"+r.ID || !shaRE().MatchString(r.Base) || !shaRE().MatchString(r.Head) {
		return &refusal.Refusal{Why: "formula run " + r.ID + " records no branch of its own, as one an earlier munsu made", Step: "run its formula again; its tasks can still be stopped"}
	}
	return nil
}

// known refuses a run whose project left config.yaml: git would then run where munsu was called.
func (r *Run) known(e task.Env) error {
	if e.Config.Projects[r.Project].Path == "" {
		return &refusal.Refusal{Why: "project " + redact.Shown(r.Project) + " of formula run " + r.ID + " is not in config.yaml, so its branch cannot be read", Step: "add it there again"}
	}
	return nil
}

func (r *Run) branch() task.RunBranch { return task.RunBranch{Project: r.Project, Name: r.Branch} }

// base sets the branch r works on: its own, from where the project's base is now.
func (r *Run) base(ctx context.Context, e task.Env) (err error) {
	r.Branch = "munsu/run-" + r.ID
	if r.BaseBranch, r.Base, err = task.Base(ctx, e, r.Project, "munsu formula run "+r.Formula); err != nil {
		return err
	}
	r.Head = r.Base
	return r.branch().CanMerge(ctx, e, r.Base)
}

// makeBranch makes the branch of r, of which nothing is queued yet; one a crash left is its own.
func (r *Run) makeBranch(e task.Env) error {
	ctx := context.Background()
	tip, err := r.branch().Tip(ctx, e)
	switch {
	case err != nil || tip == r.Base:
		return err
	case tip != "":
		return task.RunHead{Branch: r.Branch, Sha: r.Base}.Moved(e, r.Project, tip, "run the formula again")
	}
	return r.branch().Move(ctx, e, "", r.Base)
}

// passed is the hand-in of the task step s that may be merged and the kind of gate that passed it,
// "" while one is missing: every gate of s ended its first outcome on it, and a review round or an
// approval did, as required checks alone are no review.
func (r *Run) passed(e task.Env, s *RunStep) (sha string, by Kind) {
	a, ok := s.current()
	if !ok || a.Replaced != nil {
		return "", ""
	}
	t, err := task.LoadAs(e, a.Task, a.UUID)
	if err != nil || t.Dir() != task.DirOf(e.Home, a.Task) {
		return "", ""
	}
	if sha, err = t.HandInSha(); err != nil || sha == "" {
		return "", ""
	}
	for _, g := range r.Steps {
		switch {
		case g.Of != s.ID || g.State == StateSkipped:
			continue
		case g.State != StateDone || g.Sha != sha || g.Outcome != outcomes[g.kind()][0]:
			return "", ""
		case g.kind() == KindApproval:
			by = KindApproval
		}
	}
	if o, _ := reviewOutcome(t, sha); o == OutcomePass {
		by = KindReview
	}
	if by == "" {
		return "", ""
	}
	return sha, by
}

// merges sets the launch of the one merge r needs next: one begun goes on before another begins.
func (r *Run) merges(e task.Env) {
	launch := func(s *RunStep, sha string) {
		s.launch = &Launch{Run: r.ID, Step: s.ID, Task: s.Task, UUID: s.uuid(), Sha: sha, Kind: KindMerge}
	}
	for i := range r.Steps {
		s := &r.Steps[i]
		in := s.Integration
		if s.stopsDropped() {
			launch(s, s.Dropped.Sha)
			return
		}
		if a, _ := s.current(); s.replacing() {
			if a.Replaced.Error != "" {
				continue
			}
			launch(s, "")
			return
		}
		if in != nil && s.Dropped == nil && in.UUID == s.uuid() && in.Error == "" && (in.State != Merged || s.State == StateRunning) {
			// A hand-in after the merge is merged only once it passes too.
			if sha, _ := r.handed(e, s); in.State != Merged || sha == in.Sha {
				launch(s, in.Sha)
				return
			}
		}
	}
	for i := range r.Steps {
		s := &r.Steps[i]
		if s.kind() != KindTask || s.State != StateRunning || s.launch != nil {
			continue
		}
		if sha, _ := r.passed(e, s); sha != "" {
			launch(s, sha)
			return
		}
	}
}

func (r *Run) handed(e task.Env, s *RunStep) (string, error) {
	a, _ := s.current()
	t, err := task.LoadAs(e, a.Task, a.UUID)
	if err != nil {
		return "", err
	}
	return t.HandInSha()
}

// Merge is the watcher's job of a KindMerge launch: it merges the hand-in into the run's branch
// away from every checkout, runs the project's required checks on the result, moves the branch and
// stops the task, so the steps after it start. What stops it holds the step.
func (l Launch) Merge(ctx context.Context, e task.Env) (task.StopResult, error) {
	none := task.StopResult{}
	// Whoever holds this lock is at work; a claim found once it is free is of a watcher that died.
	lk, err := store.LockFile(syscall.LOCK_EX|syscall.LOCK_NB, func() (*os.File, error) {
		return os.OpenFile(e.Home.FormulaRuns(l.Run, "merge.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	})
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return none, nil
	} else if err != nil {
		return none, err
	}
	defer store.Unflock(lk)
	var r *Run
	var in *Integration
	var end func() (task.StopResult, error)
	err = l.step(e, func(at *Run, s *RunStep, a Attempt) error {
		if s.launch == nil || *s.launch != l || ctx.Err() != nil {
			return nil
		}
		if s.Dropped != nil {
			end = func() (task.StopResult, error) {
				return l.stopKept(ctx, e, "", func(s *RunStep, _ Attempt) *string { return &s.Dropped.Error })
			}
			return nil
		}
		if a.Replaced != nil {
			end = func() (task.StopResult, error) {
				return l.stopKept(ctx, e, task.StopReplaced, func(_ *RunStep, a Attempt) *string { return &a.Replaced.Error })
			}
			return nil
		}
		r, in = at, s.Integration
		if in == nil || in.UUID != l.UUID || in.Sha != l.Sha || in.State == Merging {
			_, by := at.passed(e, s)
			in = &Integration{UUID: l.UUID, Sha: l.Sha, By: by, From: at.Head, State: Merging}
			if by == "" {
				// The claim a dead watcher left no longer passes.
				in, s.Integration = nil, nil
				return at.write(e)
			}
		}
		return nil
	})
	if end != nil && err == nil {
		return end()
	}
	if err != nil || in == nil {
		return none, err
	}
	retry := fmt.Sprintf("munsu formula retry %s %s", l.Run, l.Step)
	switch in.State {
	case Merged:
		return l.stop(ctx, e, in)
	case Checking:
		return none, l.hold(e, in, &refusal.Refusal{Why: "munsu ended while the required checks ran on the merge of " + in.Sha, Step: "run them again with " + retry})
	case Merging:
		// What would keep the task from stopping after the merge keeps it from merging.
		_, err = task.Stop(ctx, e, l.Task, task.StopOpts{UUID: l.UUID, Base: l.Sha, DryRun: true})
		if err == nil {
			err = l.save(e, in)
		}
		killPoint("claimed")
		if err == nil {
			in.Checks, in.Conflicts, err = r.branch().Merge(ctx, e, in.From, in.Sha, task.TaskRef{ID: l.Task, UUID: l.UUID}, fmt.Sprintf("Merge step %s of run %s", l.Step, l.Run), retry, func(merge string) error {
				in.Merge, in.State = merge, Checking
				err := l.save(e, in)
				killPoint("checking")
				return err
			})
		}
		if ctx.Err() != nil {
			// A watcher that ends in order leaves the merge to the next one.
			return none, l.save(e, nil)
		}
		if err != nil {
			return none, l.hold(e, in, err)
		}
	}
	if err := l.land(context.WithoutCancel(ctx), e, in, retry); err != nil || in.State != Merged {
		return none, err
	}
	killPoint("merged")
	return l.stop(ctx, e, in)
}

// land moves the run's branch to in's checked merge, unless the hand-in no longer passes. It holds
// the task's flock, under which a round's result is written, so none lands between.
func (l Launch) land(ctx context.Context, e task.Env, in *Integration, retry string) error {
	lk, err := store.LockTasks(e.Home, []string{l.Task})
	if gone := new(store.NoTask); err != nil && !errors.As(err, &gone) {
		return err
	} else if err == nil {
		defer lk.Unlock()
	}
	var held error
	err = l.step(e, func(r *Run, s *RunStep, _ Attempt) error {
		tip, err := r.branch().Tip(ctx, e)
		if err != nil {
			return err
		}
		if in.State != Moving || tip != in.Merge {
			if sha, _ := r.passed(e, s); sha != in.Sha {
				s.Integration = nil
				return r.write(e)
			}
			if tip != in.From {
				held = task.RunHead{Branch: r.Branch, Sha: r.Head}.Moved(e, r.Project, tip, "run "+retry)
				return nil
			}
			if out, err := r.branch().CheckedOut(ctx, e); err != nil {
				return err
			} else if out {
				held = &refusal.Refusal{Why: "branch " + r.Branch + " is checked out in a worktree, which moving it would leave behind", Step: "switch that worktree to another branch, then run " + retry}
				return nil
			}
			in.State, s.Integration = Moving, in
			if err := r.write(e); err != nil {
				return err
			}
			killPoint("moving")
			if held = r.branch().Move(ctx, e, in.From, in.Merge); held != nil {
				return nil
			}
			killPoint("moved")
		}
		in.State, in.At, s.Integration = Merged, time.Now().UTC().Truncate(time.Second), in
		r.Head = in.Merge
		return r.write(e)
	})
	if err == nil && held != nil {
		return l.hold(e, in, held)
	}
	return err
}

// stop stops the task whose hand-in is merged, as munsu stop does.
func (l Launch) stop(ctx context.Context, e task.Env, in *Integration) (task.StopResult, error) {
	r, err := task.Stop(ctx, e, l.Task, task.StopOpts{UUID: l.UUID})
	if err != nil && ctx.Err() == nil && r.Moved == nil {
		return r, l.hold(e, in, err)
	}
	return r, err
}

// hold keeps l's step where it is, with why.
func (l Launch) hold(e task.Env, in *Integration, why error) error {
	in.Error = task.Tail(why.Error(), 2000)
	if in.State == Moving {
		in.State = Checking
	}
	return l.save(e, in)
}

// save writes in as the integration of l's step.
func (l Launch) save(e task.Env, in *Integration) error {
	return l.step(e, func(r *Run, s *RunStep, _ Attempt) error {
		s.Integration = in
		return r.write(e)
	})
}

// step runs f on l's task step, while l is still of its current attempt.
func (l Launch) step(e task.Env, f func(r *Run, s *RunStep, a Attempt) error) error {
	return locked(e, l.Run, func(r *Run) error {
		if err := r.read(e); err != nil {
			return err
		}
		i := stepIndex(r.Steps, l.Step)
		if i < 0 {
			return nil
		}
		s := &r.Steps[i]
		a, ok := s.current()
		if !ok || a.UUID != l.UUID {
			return nil
		}
		return f(r, s, a)
	})
}

// again lets the watcher try a held step once more, unless it would only conflict again.
func (in *Integration) again(r *Run, s *RunStep) error {
	switch {
	case in.State == Merged:
		in.Error = ""
	case len(in.Conflicts) > 0 && in.From == r.Head:
		return &refusal.Refusal{Why: "nothing moved since " + in.Error, Step: "retry once another step is merged or the writer handed in again"}
	default:
		s.Integration = nil
	}
	return nil
}
