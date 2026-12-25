package formula

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

// Dropped is a task step whose hand-in Sha ended Gate's other outcome, on which a step branches:
// its work is never merged, and its branch is kept.
type Dropped struct {
	UUID    string    `yaml:"uuid" json:"-"`
	Sha     string    `yaml:"sha" json:"sha"`
	Gate    string    `yaml:"gate" json:"gate"`
	Outcome Outcome   `yaml:"outcome" json:"outcome"`
	At      time.Time `yaml:"at" json:"at"`
	// Error is why munsu could not stop its task.
	Error string `yaml:"error,omitempty" json:"error,omitempty"`
}

func (s *RunStep) validDrop() bool {
	d := s.Dropped
	return d == nil || s.kind() == KindTask && d.UUID != "" && d.UUID == s.uuid() && shaRE().MatchString(d.Sha)
}

// refuses is the gate whose other outcome s branches on, and so runs without the work it judged.
func (s Step) refuses(by func(id string) Step) (g Step, ok bool) {
	if s.When == nil {
		return g, false
	}
	g = by(s.When.Step)
	return g, g.kind().gate() && s.When.Outcome == outcomes[g.kind()][1]
}

// buildsOn is whether s, which needs gate g, starts from the work g passed, and so once it is
// merged: not another gate of that work, nor a step that runs because the work was refused.
func (s Step) buildsOn(g Step, by func(id string) Step) bool {
	r, ok := s.refuses(by)
	return s.Of != g.Of && !(ok && r.Of == g.Of)
}

// rests is why s, a branch on work refused by a gate, could never run: it waits for that work.
func (s Step) rests(by func(id string) Step) error {
	g, ok := s.refuses(by)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	var on func(at Step) bool
	on = func(at Step) bool {
		for _, id := range at.edges() {
			n := by(id)
			if id == g.Of || n.Of == g.Of && id != g.ID && at.ID != s.ID {
				return true
			}
			if n.Of == g.Of || seen[id] {
				continue
			}
			if seen[id] = true; on(n) {
				return true
			}
		}
		return false
	}
	if on(s) {
		return fmt.Errorf("step %q runs when %q ends %s, which drops the work of step %q, so it cannot wait on that work; drop the need", s.ID, g.ID, s.When.Outcome, g.Of)
	}
	return nil
}

// drop marks each task step whose work a selected branch runs without. It returns with the flocks
// of their tasks held, so no hand-in or round lands before the caller wrote r; a task that is busy
// is left for the next pass.
func (r *Run) drop(e task.Env) (dropped bool, unlock func(), err error) {
	unlock = func() {}
	due := func() (ids []string) {
		for i := range r.Steps {
			if o := r.refused(&r.Steps[i]); o != nil && !slices.Contains(ids, o.Task) {
				ids = append(ids, o.Task)
			}
		}
		return ids
	}
	ids := due()
	if len(ids) == 0 {
		return false, unlock, nil
	}
	killPoint("refused")
	// Never waits: r's lock is held, and land takes a task's flock before it.
	lk, err := store.TryLockTasks(e.Home, ids)
	if gone := new(store.NoTask); errors.Is(err, syscall.EWOULDBLOCK) || errors.As(err, &gone) {
		return false, unlock, nil
	} else if err != nil {
		return false, unlock, err
	}
	unlock = func() { lk.Unlock() }
	if err := r.read(e); err != nil {
		return false, unlock, err
	}
	killPoint("judged")
	at := time.Now().UTC().Truncate(time.Second)
	for i := range r.Steps {
		if o := r.refused(&r.Steps[i]); o != nil && slices.Contains(ids, o.Task) {
			g := r.Steps[stepIndex(r.Steps, r.Steps[i].When.Step)]
			o.Dropped = cmp.Or(o.Dropped, &Dropped{UUID: o.uuid(), Sha: g.Sha, Gate: g.ID, Outcome: g.Outcome, At: at})
			dropped = true
		}
	}
	if dropped {
		err = r.read(e)
	}
	return dropped, unlock, err
}

// refused is the task step whose work must be dropped before s, else selected, runs.
func (r *Run) refused(s *RunStep) *RunStep {
	if !s.drops {
		return nil
	}
	g := &r.Steps[stepIndex(r.Steps, s.When.Step)]
	return &r.Steps[stepIndex(r.Steps, g.Of)]
}

// brief is the brief of task step s: one that runs as a gate refused a hand-in is told of it.
func (r *Run) brief(e task.Env, s *RunStep) string {
	g, ok := s.refuses(r.def)
	if !ok {
		return s.Brief
	}
	of := r.Steps[stepIndex(r.Steps, g.Of)]
	d := of.Dropped
	if d == nil {
		return s.Brief
	}
	why := ""
	t, err := task.LoadAs(e, of.Task, d.UUID)
	if err == nil {
		why, err = t.Failures(d.Sha)
	}
	if err != nil {
		why = "munsu cannot read what failed on it.\n"
	}
	return fmt.Sprintf("%s\n\n## Dropped work\n\nThis step runs because %s ended %s on commit %s of step %s. That commit is not in your tree; git show %s reads it, if it still exists.\n%s",
		s.Brief, g.ID, d.Outcome, d.Sha, g.Of, d.Sha, why)
}

func (r *Run) def(id string) Step { return r.Steps[stepIndex(r.Steps, id)].Step }

// stopsDropped is whether munsu has yet to stop the task of the dropped step s.
func (s *RunStep) stopsDropped() bool {
	return s.Dropped != nil && s.Dropped.Error == "" && s.last.State == task.QueueRunning
}

// stopDropped stops the task of a dropped step and keeps its branches.
func (l Launch) stopDropped(ctx context.Context, e task.Env) (task.StopResult, error) {
	res, err := task.Stop(ctx, e, l.Task, task.StopOpts{UUID: l.UUID, Keep: true})
	if err != nil && ctx.Err() == nil && res.Moved == nil {
		return res, l.step(e, func(r *Run, s *RunStep, _ Attempt) error {
			s.Dropped.Error = task.Tail(refusal.Lead("its task still runs: ", err, fmt.Sprintf("then run munsu formula retry %s %s", l.Run, l.Step)).Error(), 2000)
			return r.write(e)
		})
	}
	return res, err
}
