package formula

import (
	"context"
	"fmt"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/task"
)

// Replaced is an attempt whose live task the lead gave up for the next one. The watcher stops the
// task and keeps Branches, then the next attempt starts; Error is why it could not be stopped.
type Replaced struct {
	Branches []string `yaml:"branches,omitempty" json:"branches,omitempty"`
	Error    string   `yaml:"error,omitempty" json:"error,omitempty"`
}

// replacing is whether s's attempt was given up and its task still runs.
func (s *RunStep) replacing() bool {
	a, _ := s.current()
	return a.Replaced != nil && s.last.State == task.QueueRunning
}

// replace gives up the attempt of step, whose task still runs, for a new one. It stops nothing: what
// it writes, the watcher does. may is why the step's state does not allow it, read under the lock.
func replace(e task.Env, id, step, attempt, profile string, may func(*RunStep) error) (*Run, error) {
	if err := leadOnly(e, "retries a step"); err != nil {
		return nil, err
	}
	if attempt == "" {
		return nil, &refusal.Refusal{Why: fmt.Sprintf("the task of step %q still runs, and a retry stops it", step), Step: "name the attempt it replaces with --attempt"}
	}
	as, err := reprofile(e, id, step, profile)
	if err != nil {
		return nil, err
	}
	r, err := ReadRun(e, id)
	if err != nil {
		return nil, err
	}
	i := stepIndex(r.Steps, step)
	if i < 0 {
		return nil, fmt.Errorf("formula run %s has no step %q", id, step)
	}
	// Before the run's lock: a stop takes the task's flock, which land takes before that lock.
	if _, err := task.Stop(context.Background(), e, r.Steps[i].Task, task.StopOpts{UUID: attempt, Keep: true, By: task.StopReplaced, DryRun: true}); err != nil {
		return nil, err
	}
	killPoint("tried")
	return change(e, id, step, attempt, func(r *Run, s *RunStep, _ int) error {
		if err := may(s); err != nil {
			return err
		}
		switch in := s.Integration; {
		case s.last.State != task.QueueRunning || s.Dropped != nil:
			return fmt.Errorf("step %q is %s; refresh the run", step, s.State)
		case in != nil && in.UUID == attempt && (in.State == Merged || in.Error == ""):
			return &refusal.Refusal{Why: fmt.Sprintf("the hand-in of step %q is in the run's branch or on its way there", step), Step: "run munsu formula status " + id}
		case len(s.Attempts) >= maxAttempts:
			return fmt.Errorf("step %q has used all %d attempts", step, maxAttempts)
		}
		t, err := task.LoadAs(e, s.Task, attempt)
		if err != nil {
			return err
		}
		as(s)
		s.Attempts[len(s.Attempts)-1].Replaced = &Replaced{Branches: t.WriterBranches()}
		return nil
	})
}

// stopKept stops the task of a dropped step or a replaced attempt and keeps its branches; why it
// could not is written to where.
func (l Launch) stopKept(ctx context.Context, e task.Env, by task.StopReason, where func(*RunStep, Attempt) *string) (task.StopResult, error) {
	res, err := task.Stop(ctx, e, l.Task, task.StopOpts{UUID: l.UUID, Keep: true, By: by})
	killPoint("stopped")
	if err != nil && ctx.Err() == nil && res.Moved == nil {
		return res, l.step(e, func(r *Run, s *RunStep, a Attempt) error {
			*where(s, a) = task.Tail(refusal.Lead("its task still runs: ", err, fmt.Sprintf("then run munsu formula retry %s %s", l.Run, l.Step)).Error(), 2000)
			return r.write(e)
		})
	}
	return res, err
}
