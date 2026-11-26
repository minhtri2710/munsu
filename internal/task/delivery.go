package task

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

type delivery struct {
	Checked  time.Time
	SHA      string
	Status   string
	Complete bool
}

const (
	deliveryInterval  = 30 * time.Second
	deliveryFlockWait = time.Second
)

func DispatchDelivery(ctx context.Context, e Env, live []*Task, now time.Time) error {
	active := map[string][]string{}
	for project := range e.Config.Projects {
		if names := e.Plugins.ActiveForHook(project, hook.Delivery); len(names) > 0 {
			active[project] = names
		}
	}
	if len(active) == 0 {
		return nil
	}
	var errs []error
	for _, t := range live {
		if ctx.Err() != nil {
			break
		}
		if t.Parent == "" && t.HandinSeat() != "" && len(active[t.Project]) != 0 {
			errs = append(errs, t.deliverLive(ctx, e, active[t.Project], now))
		}
	}
	var names []string
	for _, ns := range active {
		for _, n := range ns {
			if !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
	}
	entries, err := os.ReadDir(e.Home.Done())
	if errors.Is(err, fs.ErrNotExist) {
		return errors.Join(errs...)
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			break
		}
		id, _, ok := doneName(entry.Name())
		if !ok || !entry.IsDir() || !recordDue(taskdir.Dir(e.Home.Done(entry.Name())), names, now) {
			continue
		}
		t, err := LoadRecord(e, entry.Name())
		if err != nil {
			if !gone(err) {
				errs = append(errs, fmt.Errorf("task %s: %w", id, err))
			}
			continue
		}
		if len(active[t.Project]) == 0 {
			continue
		}
		for _, name := range active[t.Project] {
			if slices.Contains(t.Plugins, name) {
				errs = append(errs, t.deliverWith(ctx, e, name, now, false))
			}
		}
	}
	return errors.Join(errs...)
}

// deliverLive polls hooks names of live task t under its flock, which a stop waits for, so no hook
// acts on work a stop discards. It waits deliveryFlockWait for a flock another holds, as the
// tick's tally does briefly, then leaves the poll to the next pass, so a pass waits that long
// for each live task whose flock another holds longer.
func (t *Task) deliverLive(ctx context.Context, e Env, names []string, now time.Time) error {
	lock, err := store.TryLockTasks(e.Home, []string{t.ID})
	for end := time.Now().Add(deliveryFlockWait); errors.Is(err, syscall.EWOULDBLOCK) && time.Now().Before(end) && ctx.Err() == nil; {
		time.Sleep(10 * time.Millisecond)
		lock, err = store.TryLockTasks(e.Home, []string{t.ID})
	}
	if errors.Is(err, syscall.EWOULDBLOCK) || gone(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("task %s: %w", t.ID, err)
	}
	defer lock.Unlock()
	current, err := loadLocked(e, t.ID)
	switch {
	case gone(err):
		return nil
	case err != nil:
		return fmt.Errorf("task %s: %w", t.ID, err)
	case current.UUID != t.UUID || current.Parent != "":
		return nil
	}
	var errs []error
	for _, name := range names {
		if slices.Contains(current.Plugins, name) {
			errs = append(errs, current.deliverWith(ctx, e, name, now, true))
		}
	}
	return errors.Join(errs...)
}

func (t *Task) deliverWith(ctx context.Context, e Env, name string, now time.Time, live bool) error {
	path := t.dir.Delivery(name)
	var state delivery
	err := store.ReadYAML(path, 4<<10, &state)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if !state.due(now, live) {
		return nil
	}
	if state.SHA == "" {
		if !live {
			return nil
		}
		rs, err := t.dir.Rounds()
		if err != nil || len(rs) == 0 {
			return err
		}
		r := rs[len(rs)-1]
		if r.Outcome != taskdir.RoundPass || r.Sha == t.BaseSha {
			return nil
		}
		state.SHA = r.Sha
		if err := t.dir.Mkdir(filepath.Dir(path)); err != nil {
			return err
		}
		if err := t.dir.WriteYAML(path, state); err != nil {
			return err
		}
	}
	rslt := e.Plugins.Run(ctx, []string{name}, plugin.Call{Hook: hook.Delivery,
		Event: hook.Delivery.Event(t.UUID, "poll"), Project: t.Project,
		Context: map[string]any{"task": t.ID, "uuid": t.UUID, "sha": state.SHA, "base_branch": t.BaseBranch,
			"primary": e.Config.Projects[t.Project].Path, "live": live}})
	if ctx.Err() != nil || len(rslt) == 0 {
		return nil
	}
	result := rslt[0]
	state.Checked = now
	switch {
	case result.Failed != nil:
		state.Status = "delivery hook failed; see watch log"
	case !result.OK:
		state.Status = esc.OneLine(result.Refuse)
	default:
		state.Status, state.Complete = esc.OneLine(result.Status), result.Complete
	}
	return errors.Join(t.dir.WriteYAML(path, state), result.Failed)
}

// due is whether a poll of state is due at now; only a live task's poll may first pin its SHA.
func (s delivery) due(now time.Time, live bool) bool {
	return !s.Complete && now.Sub(s.Checked) >= deliveryInterval && (live || s.SHA != "")
}

// recordDue is whether record dir may hold a poll due for a plugin of names, so that only such a
// record is loaded. A state that cannot be read is left to deliverWith to report.
func recordDue(dir taskdir.Dir, names []string, now time.Time) bool {
	return slices.ContainsFunc(names, func(name string) bool {
		var state delivery
		if err := store.ReadYAML(dir.Delivery(name), 4<<10, &state); err != nil {
			return !errors.Is(err, fs.ErrNotExist)
		}
		return state.due(now, false)
	})
}

// gone is whether err is a task or record that no longer exists, which delivery skips; a load
// names a missing task.yaml so.
func gone(err error) bool { return errors.As(err, new(*store.NoTask)) }

func (t *Task) DeliveryStatus() map[string]string {
	out := map[string]string{}
	for _, name := range t.Plugins {
		var state delivery
		if store.ReadYAML(t.dir.Delivery(name), 4<<10, &state) == nil && state.Status != "" {
			out[name] = esc.OneLine(state.Status)
		}
	}
	return out
}
