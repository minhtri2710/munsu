package formula

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/redact"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

// Collected is a run GC removed, or with dry would remove, and the lead's mail it held unacked; or,
// with Why, one it kept, and the step that lets a later gc remove it.
type Collected struct {
	Run     string `json:"run"`
	At      string `json:"at"`
	Unacked int    `json:"unacked"`
	// Lost is the head of a run whose branch is gone and whose base branch does not hold it, which
	// nothing names once the record is gone.
	Lost string `json:"lost,omitempty"`
	Why  string `json:"why,omitempty"`
	Next string `json:"next,omitempty"`
}

// GC removes each run last changed more than older ago that ended with no task of it live or queued,
// once its base branch holds its head or the Human deleted its branch: its branch, its plan, its mail
// and its record. Any other run that old is kept, with why. A crash leaves what a later gc removes,
// once that is older too.
func GC(ctx context.Context, e task.Env, older time.Duration, dry bool) (out []Collected, err error) {
	if err := leadOnly(e, "runs gc"); err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(e.Home.FormulaRuns())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, d := range ents {
		id := d.Name()
		if !d.IsDir() || !runRE().MatchString(id) {
			continue
		}
		fi, serr := os.Stat(e.Home.FormulaRuns(id, "run.yaml"))
		if errors.Is(serr, fs.ErrNotExist) {
			// What a creation undone or an earlier gc left.
			fi, serr = os.Stat(e.Home.FormulaRuns(id))
		}
		if errors.Is(serr, fs.ErrNotExist) || serr == nil && !fi.ModTime().Before(time.Now().Add(-older)) {
			continue
		}
		c := Collected{Run: id}
		if serr == nil {
			c.At = fi.ModTime().UTC().Format(time.RFC3339)
			serr = collect(ctx, e, &c, dry)
		}
		if serr != nil {
			c.Why, c.Next = serr.Error(), "fix it, then run munsu gc again"
			var rf *refusal.Refusal
			if errors.As(serr, &rf) {
				c.Why, c.Next = rf.Why, rf.Step
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// collect removes run c.Run, or refuses with why it stays.
func collect(ctx context.Context, e task.Env, c *Collected, dry bool) error {
	id := c.Run
	keep := func(step, why string, args ...any) error {
		return &refusal.Refusal{Why: fmt.Sprintf(why, args...), Step: step}
	}
	see := "see it with munsu formula status " + id
	// A dry run makes no file: a new one would make the dir young again.
	flag := os.O_CREATE
	if dry {
		flag = 0
	}
	lk, err := lockRunFile(e, id, syscall.LOCK_EX|syscall.LOCK_NB, flag)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return keep("run munsu gc again", "it is in use")
	}
	if err == nil {
		defer store.Unflock(lk)
	} else if !dry || !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if c.Unacked, err = task.UnackedRun(e.Home, id); err != nil {
		return err
	}
	var r *Run
	if _, err := os.Lstat(e.Home.FormulaRuns(id, "run.yaml")); errors.Is(err, fs.ErrNotExist) {
		if _, aerr := os.Lstat(e.Home.FormulaRuns(activeDir, id)); aerr == nil {
			return keep("start the watcher, which drops it, then run munsu gc", "its creation did not end")
		}
	} else if r, err = ReadRun(e, id); err != nil {
		return err
	} else if err := r.collectable(ctx, e, c, keep, see); err != nil {
		return err
	}
	if dry {
		return nil
	}
	if r != nil {
		// A plan runs once as long as its run is there, so its file goes before the run does.
		if err := r.dropPlan(e); err != nil {
			return err
		}
		killPoint("unplanned")
		if tip, err := r.branch().Tip(ctx, e); err != nil {
			return err
		} else if tip != "" {
			if err := r.branch().Move(ctx, e, r.Head, ""); err != nil {
				return err
			}
		}
		killPoint("collected")
		if err := os.Remove(e.Home.FormulaRuns(id, "run.yaml")); err != nil {
			return err
		}
		killPoint("removed")
	}
	if err := task.DropRunRings(e.Home, id); err != nil {
		return err
	}
	return store.RemoveAll(e.Home.FormulaRuns(), e.Home.FormulaRuns(id))
}

// collectable refuses a run that has not ended, or whose branch holds what its base branch does not:
// the Human deletes that branch himself once he needs it no more.
func (r *Run) collectable(ctx context.Context, e task.Env, c *Collected, keep func(step, why string, args ...any) error, see string) error {
	if st := r.State(); st == StateAwaiting {
		return keep(see, "its result awaits your approval")
	} else if st != StateDone && st != StateFailed {
		return keep(see, "it is %s", st)
	}
	if _, err := os.Lstat(e.Home.FormulaRuns(activeDir, r.ID)); err == nil {
		return keep(see, "it can still move")
	}
	queue, err := task.Queue(e)
	if err != nil {
		return err
	}
	for _, q := range queue {
		if strings.HasPrefix(q.Workflow, r.ID+"/") {
			return keep("cancel it with munsu queue cancel "+q.ID, "task %s of it is queued", q.ID)
		}
	}
	for _, s := range r.Steps {
		for _, a := range s.Attempts {
			if t, err := task.Load(e, a.Task); err == nil && t.UUID == a.UUID || err != nil && task.IsTask(e.Home, a.Task) {
				return keep("stop it with munsu stop "+a.Task, "task %s of it still runs", a.Task)
			}
		}
	}
	if err := r.known(e); err != nil {
		return err
	}
	b := r.branch()
	p, err := b.Primary(ctx, e, r.BaseBranch, r.Head)
	if err != nil {
		return err
	}
	tip, err := b.Tip(ctx, e)
	if err != nil {
		return err
	}
	if !p.Held && tip != "" {
		return keep(fmt.Sprintf("once you need its work no more run git -C %s branch -D %s, then munsu gc", task.ShellArg(p.Path), r.Branch), "%s does not hold its head %s, as after a squash merge or with none", redact.Shown(r.BaseBranch), r.Head)
	} else if !p.Held {
		c.Lost = r.Head
	}
	if tip != "" && tip != r.Head {
		return task.RunHead{Branch: r.Branch, Sha: r.Head}.Moved(e, r.Project, tip, "run munsu gc again")
	}
	if out, err := b.CheckedOut(ctx, e); err != nil {
		return err
	} else if out {
		return keep("switch that worktree to another branch", "a worktree has its branch %s checked out", r.Branch)
	}
	return nil
}

// dropPlan removes the file of the plan r ran, if r ran one.
func (r *Run) dropPlan(e task.Env) error {
	fl, err := store.LockDir(e.Home.Formulas())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer fl.Unlock()
	file := e.Home.Formulas(r.Formula + ".yaml")
	if _, err := os.Lstat(file); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	// One that reads but no longer validates still holds the plan.
	d, _, err := Open(e.Home, r.Formula)
	if err != nil {
		return err
	}
	if d.Plan == nil || d.Plan.ID != r.ID {
		return nil
	}
	return os.Remove(file)
}
