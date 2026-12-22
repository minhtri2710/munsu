package task

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/sdk"
)

type delivery struct {
	Checked   time.Time   `yaml:"checked,omitempty"`
	SHA       string      `yaml:"sha,omitempty"`
	Status    string      `yaml:"status,omitempty"`
	Complete  bool        `yaml:"complete,omitempty"`
	AttemptID string      `yaml:"attempt_id,omitempty"`
	InFlight  *proc.Ident `yaml:"in_flight,omitempty"`
	Uncertain bool        `yaml:"uncertain,omitempty"`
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
	recs, err := doneAll(e)
	if err != nil {
		return err
	}
	for _, r := range recs {
		if ctx.Err() != nil {
			break
		}
		dir := e.Home.Done(r.name)
		if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() || !recordDue(taskdir.Dir(dir), names, now) {
			continue
		}
		errs = append(errs, deliverDone(ctx, e, r.name, r.id, active, names, now))
	}
	return errors.Join(errs...)
}

// deliverDone polls delivery hooks for stopped record recordName under a per-record directory
// flock, mirroring deliverLive's retry and skip behavior so concurrent DispatchDelivery calls
// never invoke the delivery plugin twice for the same stopped record.
func deliverDone(ctx context.Context, e Env, recordName, id string, active map[string][]string, names []string, now time.Time) error {
	dir := e.Home.Done(recordName)
	open := func() (*os.File, error) {
		return os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	}
	lf, err := store.LockFile(syscall.LOCK_EX|syscall.LOCK_NB, open)
	for end := time.Now().Add(deliveryFlockWait); errors.Is(err, syscall.EWOULDBLOCK) && time.Now().Before(end) && ctx.Err() == nil; {
		time.Sleep(10 * time.Millisecond)
		lf, err = store.LockFile(syscall.LOCK_EX|syscall.LOCK_NB, open)
	}
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, fs.ErrNotExist) || gone(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("task %s: %w", id, err)
	}
	defer store.Unflock(lf)
	if !recordDue(taskdir.Dir(dir), names, now) {
		return nil
	}
	t, err := LoadRecord(e, recordName)
	if err != nil {
		if gone(err) {
			return nil
		}
		return fmt.Errorf("task %s: %w", id, err)
	}
	if len(active[t.Project]) == 0 {
		return nil
	}
	var errs []error
	for _, name := range active[t.Project] {
		if slices.Contains(t.Plugins, name) {
			errs = append(errs, t.deliverWith(ctx, e, name, now, false))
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

// readDelivery reads delivery/<name>.yaml through os.Root so intermediate or leaf symlinks
// escaping the task directory fail closed.
func readDelivery(dir taskdir.Dir, name string) (delivery, error) {
	path := dir.Delivery(name)
	data, err := dir.ReadFile(path, 4<<10)
	if err != nil {
		return delivery{}, err
	}
	var state delivery
	if err := store.DecodeYAML(data, &state); err != nil && !errors.Is(err, io.EOF) {
		return delivery{}, &store.ParseError{Path: path, Err: err}
	}
	return state, nil
}

func (t *Task) deliverWith(ctx context.Context, e Env, name string, now time.Time, live bool) error {
	path := t.dir.Delivery(name)
	state, err := readDelivery(t.dir, name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if state.InFlight != nil {
		if state.InFlight.PID != 0 {
			if _, s := proc.Now(*state.InFlight, e.Sys.probe); s != proc.Dead {
				return nil
			}
		}
		state.Uncertain = true
		state.InFlight = nil
		state.Checked = now
		state.Status = "previous delivery attempt was interrupted with uncertain outcome; verify externally before retrying"
		return t.dir.WriteYAML(path, state)
	}
	if !state.due(now, live) {
		return nil
	}
	passed, rs, err := t.Passed()
	if err != nil {
		return err
	}
	// A pinned sha a later round failed is no longer passed (Passed): if a newer round has since
	// passed on a different commit (and passes required checks), re-pin to that SHA; otherwise no
	// hook polls it and its status says so.
	pinned := func(r taskdir.Round) bool { return r.Sha == state.SHA }
	if state.SHA != "" && slices.ContainsFunc(rs, pinned) && !slices.ContainsFunc(passed, pinned) {
		if len(rs) > 0 {
			r := rs[len(rs)-1]
			if slices.Contains(passed, r) && r.Sha != state.SHA && r.Sha != t.BaseSha {
				if cerr := t.CheckGate(e, r.Sha); cerr != nil {
					state.Checked = now
					state.Status = esc.OneLine(cerr.Error())
					return t.dir.WriteYAML(path, state)
				}
				state.SHA = r.Sha
				state.Complete = false
				state.Uncertain = false
				if err := t.dir.Mkdir(filepath.Dir(path)); err != nil {
					return err
				}
				if err := t.dir.WriteYAML(path, state); err != nil {
					return err
				}
			} else {
				state.Checked = now
				state.Status = fmt.Sprintf("a later round failed %s, so no round passes it now; do not merge it", state.SHA)
				return t.dir.WriteYAML(path, state)
			}
		} else {
			state.Checked = now
			state.Status = fmt.Sprintf("a later round failed %s, so no round passes it now; do not merge it", state.SHA)
			return t.dir.WriteYAML(path, state)
		}
	}
	if state.SHA == "" {
		if !live || len(rs) == 0 {
			return nil
		}
		r := rs[len(rs)-1]
		if !slices.Contains(passed, r) || r.Sha == t.BaseSha {
			return nil
		}
		if cerr := t.CheckGate(e, r.Sha); cerr != nil {
			state.Checked = now
			state.Status = esc.OneLine(cerr.Error())
			if err := t.dir.Mkdir(filepath.Dir(path)); err != nil {
				return err
			}
			return t.dir.WriteYAML(path, state)
		}
		state.SHA = r.Sha
		if err := t.dir.Mkdir(filepath.Dir(path)); err != nil {
			return err
		}
		if err := t.dir.WriteYAML(path, state); err != nil {
			return err
		}
	}
	cerr := t.CheckGate(e, state.SHA)
	if cerr == nil {
		cerr = t.workflowGate(e, state.SHA)
	}
	if cerr != nil {
		state.Checked = now
		state.Status = esc.OneLine(cerr.Error())
		if err := t.dir.Mkdir(filepath.Dir(path)); err != nil {
			return err
		}
		return t.dir.WriteYAML(path, state)
	}
	self := e.selfIdent()
	state.AttemptID = NewUUID()
	state.InFlight = &self
	if err := t.dir.Mkdir(filepath.Dir(path)); err != nil {
		return err
	}
	if err := t.dir.WriteYAML(path, state); err != nil {
		return err
	}
	rslt := e.Plugins.Run(ctx, []string{name}, plugin.Call{Hook: hook.Delivery,
		Event: hook.Delivery.Event(t.UUID, "poll"), Project: t.Project,
		Context: sdk.DeliveryContext{Task: t.ID, UUID: t.UUID, SHA: state.SHA, BaseBranch: t.BaseBranch,
			Primary: e.Config.Projects[t.Project].Path, Live: live}})
	if ctx.Err() != nil {
		state.Uncertain = true
		state.InFlight = nil
		state.Checked = now
		state.Status = "delivery attempt was interrupted with uncertain outcome; verify externally before retrying"
		return t.dir.WriteYAML(path, state)
	}
	if len(rslt) == 0 {
		state.InFlight = nil
		state.Checked = now
		return t.dir.WriteYAML(path, state)
	}
	result := rslt[0]
	state.InFlight = nil
	state.Checked = now
	switch {
	case result.Failed != nil:
		state.Uncertain = true
		state.Status = "delivery hook failed (uncertain outcome); see watch log"
	case !result.OK:
		state.Status = esc.OneLine(result.Refuse)
	default:
		state.Status, state.Complete = esc.OneLine(result.Status), result.Complete
	}
	return errors.Join(t.dir.WriteYAML(path, state), result.Failed)
}

// workflowGate refuses a delivery of t at sha that its formula run's gates do not let on, and
// any delivery of a workflow task when no gate is there to judge it.
func (t *Task) workflowGate(e Env, sha string) error {
	if t.Workflow == "" {
		return nil
	}
	if e.WorkflowGate == nil {
		return &refusal.Refusal{Why: fmt.Sprintf("task %s is gated by formula run %s, which this munsu cannot read", t.ID, t.Workflow), Step: "deliver it from munsu, whose watcher reads formula runs"}
	}
	return e.WorkflowGate(e, t, sha)
}

// due is whether a poll of state is due at now; only a live task's poll may first pin its SHA.
// An interrupted in-flight attempt is always due so deliverWith reconciles it to Uncertain.
func (s delivery) due(now time.Time, live bool) bool {
	if s.InFlight != nil {
		return true
	}
	return !s.Complete && !s.Uncertain && now.Sub(s.Checked) >= deliveryInterval && (live || s.SHA != "")
}

// recordDue is whether record dir may hold a poll due for a plugin of names, so that only such a
// record is loaded. A state that cannot be read is left to deliverWith to report.
func recordDue(dir taskdir.Dir, names []string, now time.Time) bool {
	return slices.ContainsFunc(names, func(name string) bool {
		state, err := readDelivery(dir, name)
		if err != nil {
			return !errors.Is(err, fs.ErrNotExist)
		}
		return state.due(now, false)
	})
}

// gone is whether err is a task or record that no longer exists, which delivery skips; a load
// names a missing task.yaml so.
func gone(err error) bool { return errors.As(err, new(*store.NoTask)) }

// DeliveryRetryResult summarizes what RetryDelivery did for one task and delivery plugin.
type DeliveryRetryResult struct {
	Task      string `json:"task"`
	Plugin    string `json:"plugin"`
	SHA       string `json:"sha"`
	Status    string `json:"status,omitempty"`
	Complete  bool   `json:"complete,omitempty"`
	Uncertain bool   `json:"uncertain,omitempty"`
}

// RetryDelivery is the lead-only delivery retry command: it locks task id (live or newest stopped
// record), verifies that the latest round passed review and required checks, refuses if a live
// delivery attempt is still in flight, clears uncertain/checked state, re-pins to the latest
// passed SHA if needed, emits delivery.retried, and runs deliverWith immediately.
func RetryDelivery(ctx context.Context, e Env, id, pluginName string) (DeliveryRetryResult, error) {
	if e.Seat != "" {
		return DeliveryRetryResult{}, &refusal.Refusal{
			Why:  fmt.Sprintf("only the lead retries delivery, and %s/%s is a seat", e.Task, e.Seat),
			Step: "ask the lead to retry delivery",
		}
	}
	if err := ValidateID(id); err != nil {
		return DeliveryRetryResult{}, err
	}
	if pluginName == "" {
		return DeliveryRetryResult{}, &refusal.Refusal{
			Why:  "delivery retry requires a plugin name",
			Step: "pass the delivery plugin name",
		}
	}

	var t *Task
	var live bool
	lk, err := store.LockTasks(e.Home, []string{id})
	if err == nil {
		defer lk.Unlock()
		t, err = loadLocked(e, id)
		if err != nil {
			return DeliveryRetryResult{}, err
		}
		live = true
	} else if errors.As(err, new(*store.NoTask)) {
		recs, rerr := Records(e, id)
		if rerr != nil {
			return DeliveryRetryResult{}, rerr
		}
		if len(recs) == 0 {
			return DeliveryRetryResult{}, &refusal.Refusal{
				Why:  fmt.Sprintf("no live task or stopped record %s", id),
				Step: "list tasks with munsu ls",
			}
		}
		recDir := recs[0].Dir
		open := func() (*os.File, error) {
			return os.OpenFile(recDir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
		}
		lf, lerr := store.LockFile(syscall.LOCK_EX, open)
		if lerr != nil {
			return DeliveryRetryResult{}, lerr
		}
		defer store.Unflock(lf)
		t, err = LoadRecord(e, filepath.Base(recDir))
		if err != nil {
			return DeliveryRetryResult{}, err
		}
		live = false
	} else {
		return DeliveryRetryResult{}, err
	}

	if t.Parent != "" || t.HandinSeat() == "" {
		return DeliveryRetryResult{}, &refusal.Refusal{
			Why:  fmt.Sprintf("task %s is not a root task with a hand-in seat, so delivery hooks do not run for it", id),
			Step: "list root tasks with munsu ls",
		}
	}
	if !slices.Contains(t.Plugins, pluginName) {
		return DeliveryRetryResult{}, &refusal.Refusal{
			Why:  fmt.Sprintf("task %s does not have plugin %s enabled", id, pluginName),
			Step: fmt.Sprintf("enable %s for project %s before retrying delivery", pluginName, t.Project),
		}
	}
	if e.Plugins == nil || !slices.Contains(e.Plugins.ActiveForHook(t.Project, hook.Delivery), pluginName) {
		return DeliveryRetryResult{}, &refusal.Refusal{
			Why:  fmt.Sprintf("plugin %s is not an active delivery hook for project %s", pluginName, t.Project),
			Step: "check enabled delivery plugins with munsu plugin ls",
		}
	}

	passed, rs, err := t.Passed()
	if err != nil {
		return DeliveryRetryResult{}, err
	}
	if len(rs) == 0 {
		return DeliveryRetryResult{}, &refusal.Refusal{
			Why:  fmt.Sprintf("task %s has no passed review round to deliver", id),
			Step: fmt.Sprintf("open and pass a review round for %s before retrying delivery", id),
		}
	}
	latest := rs[len(rs)-1]
	if !slices.Contains(passed, latest) || latest.Sha == t.BaseSha {
		return DeliveryRetryResult{}, &refusal.Refusal{
			Why:  fmt.Sprintf("task %s's latest round %d (%s) is %s, not a passed review of a new commit", id, latest.N, latest.Sha, latest.Outcome),
			Step: fmt.Sprintf("resolve the review round for %s before retrying delivery", id),
		}
	}
	if err := t.CheckGate(e, latest.Sha); err != nil {
		return DeliveryRetryResult{}, err
	}
	if err := t.workflowGate(e, latest.Sha); err != nil {
		return DeliveryRetryResult{}, err
	}

	path := t.dir.Delivery(pluginName)
	state, err := readDelivery(t.dir, pluginName)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return DeliveryRetryResult{}, err
	}
	if state.InFlight != nil && state.InFlight.PID != 0 {
		switch _, s := proc.Now(*state.InFlight, e.Sys.probe); s {
		case proc.Alive:
			return DeliveryRetryResult{}, &refusal.Refusal{
				Why:  fmt.Sprintf("delivery plugin %s for task %s already has a live attempt in flight (pid %d)", pluginName, id, state.InFlight.PID),
				Step: "wait for the in-flight delivery attempt to finish, then check munsu ls " + id,
			}
		case proc.Unknown:
			return DeliveryRetryResult{}, &refusal.Refusal{
				Why:  fmt.Sprintf("delivery plugin %s for task %s has an in-flight attempt (pid %d) whose process state is unknown", pluginName, id, state.InFlight.PID),
				Step: "verify externally whether that attempt finished, then retry delivery",
			}
		}
	}

	state.InFlight = nil
	state.Uncertain = false
	state.Checked = time.Time{}
	if state.SHA != latest.Sha {
		state.SHA = latest.Sha
		state.Complete = false
	}
	if err := t.dir.Mkdir(filepath.Dir(path)); err != nil {
		return DeliveryRetryResult{}, err
	}
	if err := t.dir.WriteYAML(path, state); err != nil {
		return DeliveryRetryResult{}, err
	}
	e.event(t.dir, taskdir.Event{Kind: taskdir.EventDeliveryRetried, Detail: fmt.Sprintf("%s %s", pluginName, state.SHA)})

	deliverErr := t.deliverWith(ctx, e, pluginName, e.Sys.now().UTC(), live)
	after, _ := readDelivery(t.dir, pluginName)
	res := DeliveryRetryResult{
		Task:      id,
		Plugin:    pluginName,
		SHA:       after.SHA,
		Status:    after.Status,
		Complete:  after.Complete,
		Uncertain: after.Uncertain,
	}
	return res, deliverErr
}

func (t *Task) DeliveryStatus() map[string]string {
	out := map[string]string{}
	for _, d := range t.Deliveries() {
		if d.Err == nil && d.Status != "" {
			out[d.Plugin] = d.Status
		}
	}
	return out
}

// Delivered is a delivery plugin's record of t: the sha it polls, its status, whether the hook
// said that sha is delivered, whether an attempt's outcome is uncertain or one is in flight, and
// why the record cannot be read. A plugin with no record has none.
type Delivered struct {
	Plugin, SHA, Status           string
	Complete, Uncertain, InFlight bool
	Err                           error
}

// Deliveries are the delivery records of t's plugins, in t.Plugins order.
func (t *Task) Deliveries() []Delivered {
	var out []Delivered
	for _, name := range t.Plugins {
		state, err := readDelivery(t.dir, name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			out = append(out, Delivered{Plugin: name, Err: err})
		default:
			out = append(out, Delivered{Plugin: name, SHA: state.SHA, Status: esc.OneLine(state.Status), Complete: state.Complete,
				Uncertain: state.Uncertain, InFlight: state.InFlight != nil})
		}
	}
	return out
}
