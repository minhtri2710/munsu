package task

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"go.yaml.in/yaml/v3"
)

type TaskRef struct {
	ID   string `yaml:"id"`
	UUID string `yaml:"uuid"`
}

// QueueTask is a task EnqueueBatch queues; it runs once each task of After stopped normally and
// its stop applied.
type QueueTask struct {
	TaskRef
	Brief, Layout, Profile, Harness, Workflow string
	After                                     []TaskRef
	// MaxRounds is the task's max_rounds where its layout sets none.
	MaxRounds int
}

type queuedStart struct {
	ID         string      `yaml:"id"`
	UUID       string      `yaml:"uuid"`
	Brief      string      `yaml:"brief"`
	Layout     string      `yaml:"layout"`
	Project    string      `yaml:"project"`
	Harness    string      `yaml:"harness,omitempty"`
	Profile    string      `yaml:"profile,omitempty"`
	Host       string      `yaml:"host"`
	Lead       pane.Addr   `yaml:"lead,omitempty"`
	After      []TaskRef   `yaml:"after,omitempty"`
	NormalStop bool        `yaml:"normal_stop,omitempty"`
	Workflow   string      `yaml:"workflow,omitempty"`
	MaxRounds  int         `yaml:"max_rounds,omitempty"`
	BudgetWait *BudgetWait `yaml:"budget_wait,omitempty"`
	Starting   bool        `yaml:"starting,omitempty"`
	Failure    string      `yaml:"failure,omitempty"`
	// handed is what a step's needs handed on, read when the step starts and kept by its task.
	handed []HandedOn
}

// QueueState is where a queued task is in its lifecycle.
type QueueState string

const (
	QueueReady    QueueState = "ready"
	QueueStarting QueueState = "starting"
	QueuePending  QueueState = "pending"
	QueueRunning  QueueState = "running"
	QueueDone     QueueState = "done"
	QueueFailed   QueueState = "failed"
	QueueBlocked  QueueState = "blocked"
)

type QueueItem struct {
	ID      string `json:"id"`
	Project string `json:"project"`
	// Workflow is the formula run and step it runs, "<run>/<step>", "" for a start of its own.
	Workflow string `json:"workflow,omitempty"`
	// Harness is start's --harness, "" when the layout's roles name theirs.
	Harness string     `json:"harness,omitempty"`
	State   QueueState `json:"state"`
	After   []string   `json:"after,omitempty"`
	Blocked []string   `json:"blocked,omitempty"`
	// Stuck is an entry that never starts by itself: its start failed, or a prerequisite is proven
	// unable to complete. One that cannot be read proves nothing.
	Stuck bool `json:"stuck,omitempty"`
	// Chat is the chat that leads it, "" for none.
	Chat     string `json:"-"`
	terminal bool
	// full is why it waits for a slot of its run (runFull).
	full string
}

// QueueProgress is where a task that must complete with munsu stop is. A failed task is Final
// when nothing of it can still act: its launch failed (Launch), or it stopped other than with
// munsu stop.
// It is Absent when it is not queued, live or archived at all, as a cancelled one is.
type QueueProgress struct {
	State  QueueState
	Error  string
	Final  bool
	Launch bool
	Absent bool
	// Discarded is a Final task stopped with munsu stop --discard: the Human ended it.
	Discarded bool
	// stuck is a task proven never to complete by itself.
	stuck bool
}

type QueueRecord struct {
	ID, UUID, Project, Layout, Host string
	Failed                          bool
}

func QueueRecords(home store.Home) ([]QueueRecord, error) {
	q, err := readQueue(home)
	if err != nil {
		return nil, err
	}
	records := make([]QueueRecord, 0, len(q))
	for _, k := range q {
		records = append(records, QueueRecord{
			ID: k.ID, UUID: k.UUID, Project: k.Project, Layout: k.Layout, Host: k.Host, Failed: k.Failure != "",
		})
	}
	return records, nil
}

var errQueueCapacity = errors.New("max_tasks is full")

const maxQueueBytes = 32 << 20

func readQueue(home store.Home) ([]queuedStart, error) {
	var q []queuedStart
	err := store.ReadYAML(home.Queue(), maxQueueBytes, &q)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return q, err
}

func queueIndex(q []queuedStart, id string) int {
	return slices.IndexFunc(q, func(k queuedStart) bool { return k.ID == id })
}

func changeQueue(e Env, f func([]queuedStart) ([]queuedStart, error)) error {
	wake := false
	defer func() {
		if wake {
			store.WakeWatch(e.Home)
		}
	}()
	lk, err := lockFile(e.Home.QueueLock())
	if err != nil {
		return err
	}
	defer store.Unflock(lk)
	q, err := readQueue(e.Home)
	if err != nil {
		return err
	}
	updated, err := f(q)
	if err != nil || updated == nil {
		return err
	}
	data, err := yaml.Marshal(updated)
	if err != nil {
		return err
	}
	if len(data) > maxQueueBytes {
		return fmt.Errorf("task queue is over %d bytes; shorten the brief or cancel queued tasks", maxQueueBytes)
	}
	if err := store.WriteFile(e.Home.Queue(), data, 0o600); err != nil {
		return err
	}
	wake = true
	return nil
}

func queueDeps(e Env, q []queuedStart, o StartOpts) ([]TaskRef, error) {
	var deps []TaskRef
	for _, id := range o.After {
		if err := ValidateID(id); err != nil {
			return nil, err
		}
		if id == o.ID {
			return nil, &refusal.Refusal{Why: "task " + id + " cannot depend on itself", Step: "drop --after " + id}
		}
		var d TaskRef
		i := queueIndex(q, id)
		switch {
		case i >= 0:
			d = TaskRef{id, q[i].UUID}
		default:
			t, err := Load(e, id)
			if errors.As(err, new(*store.NoTask)) {
				r, rerr := Stopped(e, id)
				if rerr != nil {
					return nil, rerr
				}
				if r != nil {
					t = r.Task
				}
			} else if err != nil {
				return nil, err
			}
			if t == nil {
				return nil, &refusal.Refusal{Why: "unknown prerequisite " + id, Step: "start " + id + " first or drop --after " + id}
			}
			d = TaskRef{id, t.UUID}
		}
		if !slices.Contains(deps, d) {
			deps = append(deps, d)
		}
	}
	return deps, nil
}

func queueCycle(q []queuedStart) string {
	by := make(map[TaskRef]queuedStart, len(q))
	for _, k := range q {
		by[TaskRef{k.ID, k.UUID}] = k
	}
	visiting, visited := map[TaskRef]bool{}, map[TaskRef]bool{}
	var visit func(TaskRef) string
	visit = func(d TaskRef) string {
		if visiting[d] {
			return d.ID
		}
		if visited[d] {
			return ""
		}
		visiting[d] = true
		for _, p := range by[d].After {
			if id := visit(p); id != "" {
				return id
			}
		}
		delete(visiting, d)
		visited[d] = true
		return ""
	}
	for _, k := range q {
		if id := visit(TaskRef{k.ID, k.UUID}); id != "" {
			return id
		}
	}
	return ""
}

// queueView reads each task's tasks/.done records once, and each task its view loads once, for
// every status it gives.
type queueView struct {
	env     Env
	items   map[TaskRef]queuedStart
	strict  map[TaskRef]QueueProgress
	never   map[TaskRef]bool
	stopped map[TaskRef]stoppedRef
	loaded  map[TaskRef]loadedRef
	// steps are the live steps of each formula run, read once a queued step is else ready.
	steps    map[string][]string
	stepsErr error
}

type stoppedRef struct {
	r   *Record
	err error
}

type loadedRef struct {
	t   *Task
	err error
}

func viewQueue(e Env, q []queuedStart) *queueView {
	v := &queueView{env: e, items: make(map[TaskRef]queuedStart, len(q)), strict: make(map[TaskRef]QueueProgress), never: make(map[TaskRef]bool),
		stopped: make(map[TaskRef]stoppedRef), loaded: make(map[TaskRef]loadedRef)}
	for _, k := range q {
		v.items[TaskRef{k.ID, k.UUID}] = k
	}
	return v
}

func (v *queueView) stoppedAs(ref TaskRef) (*Record, error) {
	if s, ok := v.stopped[ref]; ok {
		return s.r, s.err
	}
	r, err := StoppedAs(v.env, ref.ID, ref.UUID)
	v.stopped[ref] = stoppedRef{r, err}
	return r, err
}

func (v *queueView) loadAs(ref TaskRef) (*Task, error) {
	if l, ok := v.loaded[ref]; ok {
		return l.t, l.err
	}
	t, err := loadAs(v.env, ref.ID, ref.UUID, func() (*Record, error) { return v.stoppedAs(ref) })
	v.loaded[ref] = loadedRef{t, err}
	return t, err
}

// stuck reports whether queued ref never starts by itself, as one in a cycle does not.
func (v *queueView) stuck(ref TaskRef) bool {
	if s, ok := v.never[ref]; ok {
		return s
	}
	v.never[ref] = true
	v.never[ref] = v.status(v.items[ref]).Stuck
	return v.never[ref]
}

// gone reports whether ref is proven neither live nor archived: a dir or record at its id that
// holds no run of ref may be ref's.
func (v *queueView) gone(ref TaskRef) error {
	if recs, err := Records(v.env, ref.ID); err != nil || len(recs) > 0 {
		return fmt.Errorf("task %s has a record munsu cannot read as run %s", ref.ID, ref.UUID)
	}
	if _, err := os.Lstat(v.env.Home.Tasks(ref.ID)); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("task %s is there but cannot be read as run %s", ref.ID, ref.UUID)
	}
	return nil
}

// reasonRead reports whether reason, read from the record at dir, is what it holds: readReason
// gives "" for a file it cannot read as for none.
func reasonRead(dir taskdir.Dir, reason StopReason) bool {
	_, err := os.Lstat(dir.StopReason())
	return reason != "" || errors.Is(err, fs.ErrNotExist)
}

// strands is the ids queued behind ref, however far, that never start by themselves once it
// stopped for why. After StopReplaced the run queues them again, behind the new attempt.
func strands(home store.Home, ref TaskRef, why StopReason) ([]string, error) {
	q, err := readQueue(home)
	var out []string
	hit := map[TaskRef]bool{}
	for grew := true; grew; {
		grew = false
		for _, k := range q {
			at := TaskRef{k.ID, k.UUID}
			if !hit[at] && slices.ContainsFunc(k.After, func(d TaskRef) bool {
				return hit[d] || d == ref && (why == StopDiscard || k.NormalStop && why != StopCommand && why != StopReplaced)
			}) {
				hit[at], grew, out = true, true, append(out, k.ID)
			}
		}
	}
	return out, err
}

// runFull is why queued step workflow, <run>/<step>, waits at max_run_tasks, or "". It counts the
// live tasks themselves; only the dispatcher adds to them, under the queue lock.
func (v *queueView) runFull(workflow string) string {
	run, _, ok := strings.Cut(workflow, "/")
	if !ok || v.env.Config == nil || v.env.Config.MaxRunTasks <= 0 {
		return ""
	}
	if v.steps == nil {
		v.steps, v.stepsErr = liveSteps(v.env)
	}
	if v.stepsErr != nil {
		return "the live tasks of its run cannot be counted: " + v.stepsErr.Error()
	}
	if on := v.steps[run]; len(on) >= v.env.Config.MaxRunTasks {
		return fmt.Sprintf("its run is at max_run_tasks %d, with step %s live", v.env.Config.MaxRunTasks, strings.Join(on, ", "))
	}
	return ""
}

// liveSteps are the steps with a live task, by formula run.
func liveSteps(e Env) (map[string][]string, error) {
	out := map[string][]string{}
	ents, err := os.ReadDir(e.Home.Tasks())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return out, err
	}
	for _, d := range ents {
		if !IsTask(e.Home, d.Name()) {
			continue
		}
		var t Task
		if err := store.ReadYAML(placeOf(e.Home, d.Name()).dir.TaskYAML(), 1<<20, &t); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return out, err
		}
		if run, step, ok := strings.Cut(t.Workflow, "/"); ok {
			out[run] = append(out[run], step)
		}
	}
	return out, nil
}

func (view *queueView) status(k queuedStart) QueueItem {
	v := QueueItem{ID: k.ID, Project: k.Project, Workflow: k.Workflow, Harness: k.Harness, Chat: k.Lead.Chat(), State: QueueReady}
	for _, d := range k.After {
		v.After = append(v.After, d.ID)
		if k.NormalStop {
			p := view.progress(d)
			v.Stuck = v.Stuck || p.stuck
			switch p.State {
			case QueueFailed, QueueBlocked:
				v.terminal = true
				v.Blocked = append(v.Blocked, d.ID+" did not complete")
			case QueueDone:
			default:
				v.Blocked = append(v.Blocked, d.ID+" has not completed")
			}
			continue
		}
		if _, ok := view.items[d]; ok {
			v.Stuck = view.stuck(d) || v.Stuck
			v.Blocked = append(v.Blocked, d.ID+" is queued")
			continue
		}
		t, err := view.loadAs(d)
		switch {
		case err != nil:
			v.Stuck = v.Stuck || view.gone(d) == nil
			v.Blocked = append(v.Blocked, d.ID+" is unavailable")
		case t.dir == placeOf(view.env.Home, d.ID).dir:
			v.Blocked = append(v.Blocked, d.ID+" is still active")
		default:
			switch reason := readReason(t.dir); {
			case reason == StopDiscard:
				v.Stuck = true
				v.Blocked = append(v.Blocked, d.ID+" was stopped without completing")
			case reason == "":
				v.Stuck = v.Stuck || reasonRead(t.dir, reason)
				v.Blocked = append(v.Blocked, d.ID+" has no recorded stop reason")
			case applyOf(string(t.dir), nil) != noApply:
				v.Blocked = append(v.Blocked, d.ID+" has a pending stop apply")
			}
		}
	}
	switch {
	case k.Starting:
		v.State, v.Stuck = QueueStarting, false
	case k.Failure != "":
		v.State, v.Stuck = QueueFailed, true
		v.Blocked = append(v.Blocked, k.Failure)
	case len(v.Blocked) != 0:
		v.State = QueueBlocked
	default:
		if v.full = view.runFull(k.Workflow); v.full != "" {
			v.State, v.Blocked = QueueBlocked, []string{v.full}
		}
	}
	return v
}

// progress reports the lifecycle of a task that must complete with munsu stop.
func (v *queueView) progress(ref TaskRef) (p QueueProgress) {
	if prior, ok := v.strict[ref]; ok {
		return prior
	}
	v.strict[ref] = QueueProgress{State: QueueBlocked, Error: "dependency cycle", stuck: true}
	defer func() { v.strict[ref] = p }()
	if t, err := Load(v.env, ref.ID); err == nil && t.UUID == ref.UUID {
		return QueueProgress{State: QueueRunning}
	}
	r, err := v.stoppedAs(ref)
	switch {
	case err != nil:
		return QueueProgress{State: QueueFailed, Error: err.Error()}
	case r != nil && r.Reason != StopCommand:
		return QueueProgress{State: QueueFailed, Error: "task ended without a normal munsu stop: " + r.Why, Final: true, Discarded: r.Reason == StopDiscard,
			stuck: reasonRead(r.dir, r.Reason)}
	case r != nil && r.StopApplied():
		return QueueProgress{State: QueueDone}
	case r != nil:
		return QueueProgress{State: QueueRunning}
	}
	if k, ok := v.items[ref]; ok {
		switch {
		case k.Failure != "":
			return QueueProgress{State: QueueFailed, Error: k.Failure, Final: true, Launch: true, stuck: true}
		case k.Starting:
			return QueueProgress{State: QueuePending}
		default:
			s := v.status(k)
			if s.terminal {
				return QueueProgress{State: QueueBlocked, Error: strings.Join(s.Blocked, "; "), stuck: s.Stuck}
			}
			if k.BudgetWait != nil {
				return QueueProgress{State: QueuePending, Error: k.BudgetWait.String()}
			}
			return QueueProgress{State: QueuePending, Error: s.full}
		}
	}
	if err := v.gone(ref); err != nil {
		return QueueProgress{State: QueueFailed, Error: err.Error()}
	}
	return QueueProgress{State: QueueFailed, Error: "task is not queued, live, or archived", Absent: true, stuck: true}
}

func QueueProgressOf(e Env, tasks []TaskRef) ([]QueueProgress, error) {
	q, err := readQueue(e.Home)
	if err != nil {
		return nil, err
	}
	view := viewQueue(e, q)
	out := make([]QueueProgress, len(tasks))
	for i, ref := range tasks {
		out[i] = view.progress(ref)
	}
	return out, nil
}

func rootCapacity(e Env) error {
	if e.Config.MaxTasks <= 0 {
		return nil
	}
	n, err := countLiveTasks(e)
	if err != nil {
		return err
	}
	if n >= e.Config.MaxTasks {
		return errQueueCapacity
	}
	return nil
}

// countLiveTasks counts live tasks under tasks/ by reading only task.yaml (skipping layout.yaml
// parsing). Any unreadable or mismatched task.yaml returns the same Guarded refusal error.
func countLiveTasks(e Env) (int, error) {
	f, err := os.Open(e.Home.Tasks())
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		return 0, err
	}
	var bad []Bad
	count := 0
	for _, name := range names {
		if !IsTask(e.Home, name) {
			continue
		}
		p := placeOf(e.Home, name)
		if fastTaskYAML(p.dir.TaskYAML(), name) {
			count++
			continue
		}
		var t Task
		if lerr := store.ReadYAML(p.dir.TaskYAML(), 1<<20, &t); lerr != nil {
			if errors.Is(lerr, fs.ErrNotExist) {
				lerr = store.Missing(name)
			} else if pe := (*store.ParseError)(nil); errors.As(lerr, &pe) {
				lerr = &refusal.Refusal{Why: pe.Path + " does not parse: " + pe.Err.Error(), Step: recordStep(lerr, string(p.dir)), Cause: pe}
			}
			bad = append(bad, Bad{e.Home.Tasks(name), lerr})
			continue
		}
		if t.ID != name {
			lerr := &refusal.Refusal{Why: fmt.Sprintf("no task %s: %s holds task %s", name, p.dir, t.ID), Step: "if a seat asked, it outlived its task, so end it; otherwise " + recordStep(idMismatch{t.ID}, string(p.dir)), Cause: idMismatch{t.ID}}
			bad = append(bad, Bad{e.Home.Tasks(name), lerr})
			continue
		}
		count++
	}
	if len(bad) > 0 {
		slices.SortFunc(bad, func(a, b Bad) int { return strings.Compare(a.Dir, b.Dir) })
		var jerr error
		for _, b := range bad {
			jerr = errors.Join(jerr, &refusal.Refusal{Why: b.Dir + " cannot be loaded, so the tasks it may hold cannot be counted: " + b.Why(), Step: b.Step(), Cause: b.Err})
		}
		return 0, jerr
	}
	return count, nil
}

// fastTaskYAML checks whether path is a regular, munsu-written task.yaml for id without a full
// YAML unmarshal. Any non-matching, unusual, or unreadable file returns false so the caller falls
// back to store.ReadYAML for exact validation and error reporting.
func fastTaskYAML(path, id string) bool {
	data, err := store.ReadNoFollow(path, 1<<20)
	if err != nil || len(data) == 0 {
		return false
	}
	if !bytes.HasPrefix(data, []byte("id: "+id+"\n")) {
		return false
	}
	return bytes.Contains(data, []byte("\nuuid: ")) &&
		bytes.Contains(data, []byte("\nproject: ")) &&
		bytes.Contains(data, []byte("\nhost: ")) &&
		bytes.Contains(data, []byte("\nbase_branch: ")) &&
		bytes.Contains(data, []byte("\nbase_sha: "))
}

func Queue(e Env) ([]QueueItem, error) {
	q, err := readQueue(e.Home)
	if err != nil {
		return nil, err
	}
	out := make([]QueueItem, 0, len(q))
	if len(q) == 0 {
		return out, nil
	}
	wait := rootCapacity(e)
	if wait == nil {
		wait = e.headroom("munsu queue")
	}
	view := viewQueue(e, q)
	for _, k := range q {
		v := view.status(k)
		if v.State == QueueReady && k.BudgetWait != nil {
			v.State = QueueBlocked
			v.Blocked = append(v.Blocked, k.BudgetWait.String())
		}
		if v.State == QueueReady && wait != nil {
			v.State = QueueBlocked
			v.Blocked = append(v.Blocked, wait.Error())
		}
		out = append(out, v)
	}
	return out, nil
}

func CancelQueued(e Env, id string) error {
	if err := ValidateID(id); err != nil {
		return err
	}
	if _, err := os.Stat(e.Home.Root); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("task %s is not queued", id)
	}
	return changeQueue(e, func(q []queuedStart) ([]queuedStart, error) {
		i := queueIndex(q, id)
		if i < 0 {
			return nil, fmt.Errorf("task %s is not queued", id)
		}
		if q[i].Starting {
			return nil, fmt.Errorf("task %s is starting; use munsu stop %s once it starts", id, id)
		}
		return slices.Delete(q, i, i+1), nil
	})
}

var ErrStarting = errors.New("start in progress")

// Withdraw takes ref back from the queue while its start has not begun, as a formula does for
// a step no longer selected. A ref not queued is left as it is; one starting is refused, and the
// caller tries again once the start ended.
func Withdraw(e Env, ref TaskRef) error {
	return changeQueue(e, func(q []queuedStart) ([]queuedStart, error) {
		i := queueIndex(q, ref.ID)
		if i < 0 || q[i].UUID != ref.UUID {
			return nil, nil
		}
		if q[i].Starting {
			return nil, fmt.Errorf("task %s: %w; withdraw once its start ends", ref.ID, ErrStarting)
		}
		return slices.Delete(q, i, i+1), nil
	})
}

// DropFailed removes ref from the queue once its launch failed, as a retry of it does.
func DropFailed(e Env, ref TaskRef) error {
	return changeQueue(e, func(q []queuedStart) ([]queuedStart, error) {
		i := queueIndex(q, ref.ID)
		if i < 0 || q[i].UUID != ref.UUID {
			return nil, nil
		}
		if q[i].Failure == "" || q[i].Starting {
			return nil, fmt.Errorf("task %s has not failed to launch", ref.ID)
		}
		return slices.Delete(q, i, i+1), nil
	})
}

// again is the command that tries k's failed start again.
func (k queuedStart) again() string {
	if run, step, ok := strings.Cut(k.Workflow, "/"); ok {
		return "munsu formula retry " + run + " " + step
	}
	return "munsu start " + k.ID
}

// retryQueued clears the failure of queued start o.ID, so the watcher starts it again as it was
// queued. It returns nil when no failed start is queued at the id.
func retryQueued(e Env, o StartOpts) (t *Task, err error) {
	err = changeQueue(e, func(q []queuedStart) ([]queuedStart, error) {
		i := queueIndex(q, o.ID)
		if i < 0 || q[i].Failure == "" || q[i].Starting {
			return nil, nil
		}
		if q[i].Workflow != "" {
			return nil, reserved(q, o.ID, "")
		}
		q[i].Failure = ""
		v := viewQueue(e, q).status(q[i])
		t = &Task{ID: o.ID, UUID: q[i].UUID, Project: q[i].Project, Lead: q[i].Lead, Queued: &v}
		if o.DryRun {
			return nil, nil
		}
		return q, nil
	})
	if err != nil {
		return nil, err
	}
	if t != nil && !o.DryRun {
		store.WakeWatch(e.Home)
	}
	return t, nil
}

func reserved(q []queuedStart, id, uuid string) error {
	if i := queueIndex(q, id); i >= 0 && q[i].UUID != uuid {
		if q[i].Failure != "" {
			return &refusal.Refusal{Why: "task " + id + " is queued and its start failed: " + q[i].Failure, Step: "try it again as it was queued with " + q[i].again() + ", or drop it with munsu queue cancel " + id}
		}
		return &refusal.Refusal{Why: "task " + id + " is already queued", Step: "see munsu queue or cancel it with munsu queue cancel " + id}
	}
	return nil
}

func cycleRefusal(id string) error {
	return &refusal.Refusal{Why: "dependency cycle through task " + id, Step: "remove the cycle before queueing another task"}
}

// AdoptLead is the lead the tasks of project with layouts report to, adopted as each one's start
// would adopt it, in its text form for EnqueueBatch. A layout that does not load needs the host,
// and its start says why it does not load.
func AdoptLead(e Env, project string, layouts []string) (string, error) {
	hostName := e.Config.Host(project)
	var host pane.Host
	for _, name := range layouts {
		t := &Task{Host: hostName}
		l, err := layout.Load(cmp.Or(name, e.Config.Layout(project)), e.Home.Layouts())
		if err != nil {
			host, err = e.Host(hostName)
			if err != nil {
				return "", configHost(err)
			}
			break
		}
		t.Layout = l.Apply(e.Config, project)
		if h, err := e.leadHost(t, t.startsInPane()); err != nil {
			return "", err
		} else if h != nil {
			host = h
		}
	}
	lead, err := e.adopt(host)
	return lead.String(), err
}

// EnqueueBatch queues tasks of project for lead, a text AdoptLead gave, in one write, each to
// start once those of its After completed with munsu stop. It is idempotent by id and uuid, so a
// caller that crashed may give the batch again: a task queued already keeps its place and takes
// the After given, unless its start began, and one live or archived already is left as it is.
func EnqueueBatch(e Env, project, lead string, tasks []QueueTask) error {
	var addr pane.Addr
	if err := addr.UnmarshalText([]byte(lead)); err != nil {
		return err
	}
	hostName := e.Config.Host(project)
	ids := make(map[string]bool, len(tasks))
	for _, t := range tasks {
		if err := ValidateID(t.ID); err != nil {
			return err
		}
		if t.UUID == "" {
			return fmt.Errorf("task %s has no uuid", t.ID)
		}
		if ids[t.ID] {
			return fmt.Errorf("task %s appears twice in the batch", t.ID)
		}
		ids[t.ID] = true
	}
	return changeQueue(e, func(q []queuedStart) ([]queuedStart, error) {
		changed := false
		known := func(d TaskRef) bool {
			if slices.ContainsFunc(tasks, func(t QueueTask) bool { return t.TaskRef == d }) {
				return true
			}
			if i := queueIndex(q, d.ID); i >= 0 {
				return q[i].UUID == d.UUID
			}
			l, err := LoadAs(e, d.ID, d.UUID)
			return err == nil && l != nil
		}
		for _, t := range tasks {
			k := queuedStart{ID: t.ID, UUID: t.UUID, Brief: t.Brief, Layout: t.Layout, Profile: t.Profile,
				Project: project, Harness: t.Harness, Host: hostName, Lead: addr, NormalStop: true, Workflow: t.Workflow, MaxRounds: t.MaxRounds}
			for _, d := range t.After {
				if d.ID == t.ID {
					return nil, &refusal.Refusal{Why: "task " + t.ID + " cannot depend on itself", Step: "drop it from its own prerequisites"}
				}
				if !known(d) {
					return nil, &refusal.Refusal{Why: "task " + t.ID + " has an unknown prerequisite " + d.ID, Step: "queue " + d.ID + " first"}
				}
				if !slices.Contains(k.After, d) {
					k.After = append(k.After, d)
				}
			}
			if i := queueIndex(q, t.ID); i >= 0 {
				if q[i].UUID != t.UUID {
					return nil, reserved(q, t.ID, t.UUID)
				}
				if !q[i].Starting && !slices.Equal(q[i].After, k.After) {
					q[i].After, changed = k.After, true
				}
				continue
			}
			if l, err := LoadAs(e, t.ID, t.UUID); err == nil && l != nil {
				continue
			}
			if _, err := os.Lstat(e.Home.Tasks(t.ID)); err == nil {
				if !reclaimCreating(e, e.Home.Tasks(t.ID)) {
					return nil, taskExists(e, t.ID)
				}
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			q, changed = append(q, k), true
		}
		if !changed {
			return nil, nil
		}
		if id := queueCycle(q); id != "" {
			return nil, cycleRefusal(id)
		}
		return q, nil
	})
}

func queueStart(e Env, t *Task, o StartOpts, resolvedHarness string, force bool) error {
	k := queuedStart{ID: t.ID, UUID: t.UUID, Brief: o.Brief, Layout: t.Layout.Name, Profile: t.Profile,
		Project: t.Project, Harness: resolvedHarness, Host: t.Host}
	admit := func(q []queuedStart) ([]queuedStart, error) {
		if err := reserved(q, t.ID, ""); err != nil {
			return nil, err
		}
		deps, err := queueDeps(e, q, o)
		if err != nil {
			return nil, err
		}
		k.After = deps
		if id := queueCycle(append(q, k)); id != "" {
			return nil, cycleRefusal(id)
		}
		view := viewQueue(e, q)
		v := view.status(k)
		if force {
			v.Blocked = append(v.Blocked, errQueueCapacity.Error())
		} else if v.State == QueueReady {
			if err := rootCapacity(e); errors.Is(err, errQueueCapacity) {
				v.Blocked = append(v.Blocked, err.Error())
			} else if err != nil {
				return nil, err
			}
			if len(v.Blocked) == 0 {
				for _, older := range q {
					state := view.status(older).State
					if state == QueueReady || state == QueueStarting {
						v.Blocked = append(v.Blocked, "waiting behind "+older.ID)
						break
					}
				}
			}
		}
		if len(v.Blocked) == 0 {
			return nil, nil
		}
		t.Queued = &v
		if o.DryRun {
			return nil, nil
		}
		if _, err := os.Lstat(e.Home.Tasks(t.ID)); err == nil {
			if !reclaimCreating(e, e.Home.Tasks(t.ID)) {
				return nil, taskExists(e, t.ID)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if t.Lead.IsZero() {
			host, err := e.leadHost(t, t.startsInPane())
			if err != nil {
				return nil, err
			}
			if k.Lead, err = e.adopt(host); err != nil {
				return nil, err
			}
			t.Lead = k.Lead
		} else {
			k.Lead = t.Lead
		}
		return append(q, k), nil
	}
	if o.DryRun {
		q, err := readQueue(e.Home)
		if err != nil {
			return err
		}
		_, err = admit(q)
		return err
	}
	return changeQueue(e, admit)
}

const creatingMarker = ".creating"

// isAbandonedCreating reports whether dir holds a .creating marker with no task.yaml and a dead
// creator process, without mutating disk.
func isAbandonedCreating(e Env, dir string) bool {
	if _, err := os.Lstat(filepath.Join(dir, "task.yaml")); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if held, err := store.Held(dir, syscall.O_DIRECTORY); err != nil || held {
		return false
	}
	var owner proc.Ident
	if err := store.ReadYAML(filepath.Join(dir, creatingMarker), 4<<10, &owner); err != nil {
		return false
	}
	if owner.PID <= 0 || owner.Start.IsZero() {
		return false
	}
	_, s := proc.Now(owner, e.Sys.probe)
	return s == proc.Dead
}

// abandonedCreating checks isAbandonedCreating, serializing under queue.lock unless dryRun.
func abandonedCreating(e Env, dir string, dryRun bool) bool {
	if dryRun {
		return isAbandonedCreating(e, dir)
	}
	abandoned := false
	_ = changeQueue(e, func([]queuedStart) ([]queuedStart, error) {
		abandoned = isAbandonedCreating(e, dir)
		return nil, nil
	})
	return abandoned
}

// reclaimCreating takes back dir, an abandoned tasks/<id> or staged dir that holds a .creating
// marker with no task.yaml and a dead creator process, as discard does. It returns true once
// nothing is at dir.
func reclaimCreating(e Env, dir string) bool {
	rt, err := os.OpenRoot(e.Home.Tasks())
	if err != nil {
		return false
	}
	defer rt.Close()
	st, err := taskdir.RealDir(rt, filepath.Base(dir), dir)
	if err != nil {
		return false
	}
	defer st.Close()
	if !isAbandonedCreating(e, dir) {
		return false
	}
	freed, _ := discard(e.Home.Tasks(), dir, st)
	return freed
}

// stagePrefix starts the name of a dir a start of task id stages or takes back: a dot dir no
// scan reads as a task, which makeStartDir reclaims once its marker's owner is dead.
func stagePrefix(id string) string { return ".start." + id + "." }

// discard takes back dir, a dir in tasks that st is open at and that holds a start's .creating
// marker. A dir at a task id is first renamed to a free staging name, so the id is free at once
// and nothing half removed is ever read as a task; then task.yaml goes, then all in it but the
// marker, then the marker, then the dir. A removal cut short leaves the dir still marked and with
// no task.yaml, hidden when the rename took, which a later start of the id reclaims once the
// marker's owner is dead. A dir at dir that is not st's, a replacement or a link, is left as it
// is. freed is whether nothing is at dir.
func discard(tasks, dir string, st *os.Root) (freed bool, err error) {
	name := filepath.Base(dir)
	if !pinned(st, dir) {
		return false, fmt.Errorf("%s was replaced, so munsu leaves it", dir)
	}
	var hide error
	if !strings.HasPrefix(name, ".") {
		hidden := ""
		for range 100 {
			hidden = stagePrefix(name) + strconv.FormatUint(uint64(rand.Uint32()), 10)
			if hide = store.RenameNoReplace(tasks, name, hidden); !errors.Is(hide, fs.ErrExist) {
				break
			}
		}
		if hide == nil {
			if !pinned(st, filepath.Join(tasks, hidden)) {
				// A swap between the check and the rename moved what is not munsu's: it goes back.
				err = fmt.Errorf("%s was replaced, so munsu leaves it", dir)
				if uerr := store.RenameNoReplace(tasks, hidden, name); uerr != nil {
					return false, fmt.Errorf("%w at %s: %w", err, filepath.Join(tasks, hidden), uerr)
				}
				return false, err
			}
			freed, dir = true, filepath.Join(tasks, hidden)
		}
	}
	if err := st.Remove("task.yaml"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return freed, errors.Join(hide, err)
	}
	ents, err := taskdir.ListIn(st)
	if err != nil {
		return freed, errors.Join(hide, err)
	}
	for _, d := range ents {
		if d.Name() == creatingMarker {
			continue
		}
		if err := st.RemoveAll(d.Name()); err != nil {
			return freed, errors.Join(hide, err)
		}
	}
	if err := st.Remove(creatingMarker); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return freed, errors.Join(hide, err)
	}
	if pinned(st, dir) {
		err = os.Remove(dir)
	}
	return err == nil || freed, errors.Join(hide, err)
}

// makeStartDir makes tasks/<id> under queue.lock: a hidden dir is made beside it holding the
// .creating marker of this process, then renamed onto the id only while nothing is there, so a
// crash at any step leaves either no tasks/<id> or one a later start reclaims once this process
// is dead. What is at the id already stays unless reclaimCreating proves it abandoned.
// The dir it made is returned open, so that a start that fails takes back only it; the caller
// closes it. held is the dir's flock, the one LockTasks takes, which the caller drops with
// store.Unflock: it is taken before the rename, which it outlasts, so a tasks/<id> with no
// task.yaml and no holder is never a running start's.
func makeStartDir(e Env, t *Task, o StartOpts) (made *os.Root, held *os.File, err error) {
	err = changeQueue(e, func(q []queuedStart) ([]queuedStart, error) {
		if err := reserved(q, t.ID, o.queueUUID()); err != nil {
			return nil, err
		}
		if _, err := os.Lstat(string(t.dir)); err == nil {
			if !reclaimCreating(e, string(t.dir)) {
				return nil, taskExists(e, t.ID)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		tasks := filepath.Dir(string(t.dir))
		prefix := stagePrefix(t.ID)
		if old, err := filepath.Glob(filepath.Join(tasks, prefix+"*")); err == nil {
			for _, d := range old {
				if n := strings.TrimPrefix(filepath.Base(d), prefix); n != "" && strings.Trim(n, "0123456789") == "" {
					reclaimCreating(e, d)
				}
			}
		}
		stage, err := os.MkdirTemp(tasks, prefix)
		if err != nil {
			return nil, err
		}
		// A seat writes in tasks/ and can swap the staged dir while munsu works: the dir is pinned
		// once, real and empty, so the marker goes only into it, and only it is published.
		st, err := openStage(tasks, stage)
		if err != nil {
			return nil, fmt.Errorf("task %s is not made: %w", t.ID, err)
		}
		// It waits, though under queue.lock: the dir is new, so only a reader's short probe can
		// hold it, which takes no other lock meanwhile.
		lock, err := store.LockFile(syscall.LOCK_EX, func() (*os.File, error) { return st.Open(".") })
		if err != nil {
			unstage(st, stage)
			st.Close()
			return nil, fmt.Errorf("task %s is not made: %w", t.ID, err)
		}
		owner, err := e.Sys.probe(os.Getpid())
		if err == nil && (owner.PID <= 0 || owner.Start.IsZero()) {
			err = errors.New("its start time is unknown")
		}
		if err != nil {
			err = fmt.Errorf("this munsu cannot read its own process, which marks task %s as being created: %w", t.ID, err)
		} else {
			// proc.Now judges life by pid and start time alone; dropping the command line keeps the
			// marker inside isAbandonedCreating's read limit however long it is.
			owner.Program = ""
			err = store.WriteYAMLAt(st, creatingMarker, owner)
		}
		if err == nil && !pinned(st, stage) {
			err = fmt.Errorf("%s was replaced while munsu made task %s", stage, t.ID)
		}
		if err == nil {
			err = store.RenameNoReplace(tasks, filepath.Base(stage), t.ID)
			if errors.Is(err, fs.ErrExist) {
				err = taskExists(e, t.ID)
			} else if err == nil && !pinned(st, string(t.dir)) {
				// A swap between the check and the rename: what it moved was not the pinned dir, so
				// it goes back to the staged name and stays, as anything not munsu's does.
				err = fmt.Errorf("%s was replaced while munsu made task %s", stage, t.ID)
				if uerr := store.RenameNoReplace(tasks, t.ID, filepath.Base(stage)); uerr != nil {
					err = fmt.Errorf("%w, and what replaced it stays at %s: %w", err, t.dir, uerr)
				}
			}
		}
		if err != nil {
			unstage(st, stage)
			store.Unflock(lock)
			st.Close()
			return nil, err
		}
		e.Sys.hook(afterStartDir)
		made, held = st, lock
		return nil, nil
	})
	return made, held, err
}

// openStage opens stage, a dir in tasks just made, as a root while it is a real dir and empty.
func openStage(tasks, stage string) (*os.Root, error) {
	rt, err := os.OpenRoot(tasks)
	if err != nil {
		return nil, err
	}
	defer rt.Close()
	st, err := taskdir.RealDir(rt, filepath.Base(stage), stage)
	if err != nil {
		return nil, err
	}
	if ents, err := taskdir.ListIn(st); err != nil || len(ents) > 0 {
		st.Close()
		return nil, cmp.Or(err, fmt.Errorf("%s was replaced while munsu made it", stage))
	}
	return st, nil
}

// pinned is whether the dir at path is the one st is open at, never a link.
func pinned(st *os.Root, path string) bool {
	fi, err := os.Lstat(path)
	own, serr := st.Stat(".")
	return err == nil && serr == nil && os.SameFile(fi, own)
}

// unstage removes what munsu put in the staged dir st, its marker and a write's temp file, and
// then the dir at stage while it is st's and empty: a dir or link a seat put there stays.
func unstage(st *os.Root, stage string) {
	ents, _ := taskdir.ListIn(st)
	for _, d := range ents {
		if d.Name() == creatingMarker || taskdir.IsTemp(d.Name()) {
			st.Remove(d.Name())
		}
	}
	if pinned(st, stage) {
		os.Remove(stage)
	}
}

// harnessStep is the step when a role of k lost the harness it had once k was queued with none.
func (k queuedStart) harnessStep() string {
	step := "set the role's harness again in config.yaml or its layout, then run " + k.again()
	if k.Workflow == "" {
		step += "; or run munsu queue cancel " + k.ID + " and start it again with --harness H"
	}
	return step
}

// ErrNeedAgain is StepNeeds' of a step whose need has a new attempt to come: it stays queued, and its
// run queues it behind that one.
var ErrNeedAgain = errors.New("a step it needs starts again")

// DispatchQueue starts one eligible task, past those refused with ErrNeedAgain, which their own run
// must queue anew and which hold back no other. The watcher holds watch.lock; Starting coordinates
// cancellation and lets the next watcher reconcile an interrupted launch by UUID.
func DispatchQueue(ctx context.Context, e Env) error {
	refused := map[string]bool{}
	var errs error
	for {
		again, err := dispatchOne(ctx, e, refused)
		errs = errors.Join(errs, err)
		if again == "" {
			return errs
		}
		refused[again] = true
	}
}

// dispatchOne starts the first eligible task whose uuid is not in refused. again is its uuid when
// it was refused with ErrNeedAgain and is back in the queue.
func dispatchOne(ctx context.Context, e Env, refused map[string]bool) (again string, err error) {
	if fi, err := os.Stat(e.Home.Queue()); errors.Is(err, fs.ErrNotExist) || err == nil && fi.Size() == 0 {
		return "", nil
	}
	var k queuedStart
	err = changeQueue(e, func(q []queuedStart) ([]queuedStart, error) {
		for i := range q {
			if q[i].Starting {
				k = q[i]
				return nil, nil
			}
		}
		view := viewQueue(e, q)
		for i := range q {
			if refused[q[i].UUID] || q[i].BudgetWait.Waiting(e) || view.status(q[i]).State != QueueReady {
				continue
			}
			if rootCapacity(e) != nil || e.headroom("") != nil {
				return nil, nil
			}
			q[i].Starting, k = true, q[i]
			k.Starting = true
			return q, nil
		}
		return nil, nil
	})
	if err != nil || k.ID == "" {
		return "", err
	}
	wait := BudgetTimer(e)
	var launchErr error
	failed := false
	t, _ := LoadAs(e, k.ID, k.UUID)
	brief := k.Brief
	if t == nil && k.Workflow != "" && e.StepNeeds != nil {
		// Read as the step starts: its needs have ended, and a new attempt reads them anew.
		var block string
		block, k.handed, launchErr = e.StepNeeds(ctx, e, k.Workflow)
		brief += block
	}
	if t == nil && launchErr == nil {
		t, launchErr = Start(ctx, e, StartOpts{ID: k.ID, Brief: brief, Project: k.Project,
			Layout: k.Layout, Profile: k.Profile, Harness: k.Harness, Unattended: k.harnessStep(), queued: &k})
	}
	err = changeQueue(e, func(q []queuedStart) ([]queuedStart, error) {
		i := queueIndex(q, k.ID)
		if i < 0 || q[i].UUID != k.UUID {
			return nil, nil
		}
		if t != nil {
			return slices.Delete(q, i, i+1), nil
		}
		q[i].Starting = false
		q[i].BudgetWait = nil
		if errors.Is(launchErr, ErrBudget) {
			q[i].BudgetWait = wait(launchErr)
			launchErr = nil
		}
		if launchErr != nil && !errors.Is(launchErr, errQueueCapacity) && !errors.Is(launchErr, ErrNeedAgain) && !errors.Is(launchErr, errHostBusy) && ctx.Err() == nil {
			q[i].Failure = strings.TrimSpace(launchErr.Error())
			failed = true
		}
		return q, nil
	})
	// No task exists to hold a notice, so the lead is told, as best it can be.
	if failed && err == nil && !k.Lead.IsZero() {
		_ = TellLead(e, k.Host, k.Lead, "queued task "+k.ID+" did not start; see why with munsu queue")
	}
	if err == nil && errors.Is(launchErr, ErrNeedAgain) {
		again = k.UUID
	}
	return again, errors.Join(err, launchErr)
}
