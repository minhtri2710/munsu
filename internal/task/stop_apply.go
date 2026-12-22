package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"syscall"

	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/sdk"
)

// pendingApply is tasks/.done/<id>.<seconds>/pending-apply.yaml: the stop apply calls with
// no terminal result. It is written before the hooks run, so a crash leaves it too, and the stop
// holds its flock until its apply ends.
type pendingApply struct {
	Plugins []string `yaml:"plugins"`
	Discard bool     `yaml:"discard"`
	Event   string   `yaml:"event"`
}

// apply runs the stop apply hooks of p.Plugins, adding their notices to sr, returns the plugins
// whose apply ran and succeeded, then keeps only the calls that did not finish in the
// pending-apply record. Its failure leads with the stopped task and that record, which a seat's
// request result keeps; each failed hook's error, as plugin text, follows its step.
func apply(ctx context.Context, e Env, t *Task, done string, p pendingApply, sr *StopResult) ([]string, error) {
	var ran, failed, why, enable, off []string
	for _, r := range e.Plugins.Run(ctx, p.Plugins, plugin.Call{Hook: hook.Stop, Event: p.Event, Project: t.Project,
		Context: sdk.StopContext{Task: t.ID, Discard: p.Discard}}) {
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
