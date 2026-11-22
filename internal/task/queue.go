package task

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"go.yaml.in/yaml/v3"
)

type dependency struct {
	ID   string `yaml:"id"`
	UUID string `yaml:"uuid"`
}

type queuedStart struct {
	ID       string       `yaml:"id"`
	UUID     string       `yaml:"uuid"`
	Brief    string       `yaml:"brief"`
	Layout   string       `yaml:"layout"`
	Project  string       `yaml:"project"`
	Harness  string       `yaml:"harness,omitempty"`
	Host     string       `yaml:"host"`
	Lead     pane.Addr    `yaml:"lead,omitempty"`
	After    []dependency `yaml:"after,omitempty"`
	Starting bool         `yaml:"starting,omitempty"`
	Failure  string       `yaml:"failure,omitempty"`
}

type QueueItem struct {
	ID      string   `json:"id"`
	Project string   `json:"project"`
	State   string   `json:"state"`
	After   []string `json:"after,omitempty"`
	Blocked []string `json:"blocked,omitempty"`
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

func QueuedAs(home store.Home, id, uuid string) (failure string, found bool, err error) {
	q, err := readQueue(home)
	if err != nil {
		return "", false, err
	}
	if i := queueIndex(q, id); i >= 0 && q[i].UUID == uuid {
		return q[i].Failure, true, nil
	}
	return "", false, nil
}

func changeQueue(e Env, f func([]queuedStart) ([]queuedStart, error)) error {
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
	return store.WriteFile(e.Home.Queue(), data, 0o600)
}

func queueDeps(e Env, q []queuedStart, o StartOpts) ([]dependency, error) {
	var deps []dependency
	for _, id := range o.After {
		if err := ValidateID(id); err != nil {
			return nil, err
		}
		if id == o.ID {
			return nil, &refusal.Refusal{Why: "task " + id + " cannot depend on itself", Step: "drop --after " + id}
		}
		var d dependency
		i := queueIndex(q, id)
		switch {
		case i >= 0:
			d = dependency{id, q[i].UUID}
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
			d = dependency{id, t.UUID}
		}
		if !slices.Contains(deps, d) {
			deps = append(deps, d)
		}
	}
	return deps, nil
}

func queueCycle(q []queuedStart) string {
	by := make(map[dependency]queuedStart, len(q))
	for _, k := range q {
		by[dependency{k.ID, k.UUID}] = k
	}
	visiting, visited := map[dependency]bool{}, map[dependency]bool{}
	var visit func(dependency) string
	visit = func(d dependency) string {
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
		if id := visit(dependency{k.ID, k.UUID}); id != "" {
			return id
		}
	}
	return ""
}

func queueStatus(e Env, q []queuedStart, k queuedStart) QueueItem {
	v := QueueItem{ID: k.ID, Project: k.Project, State: "ready"}
	for _, d := range k.After {
		v.After = append(v.After, d.ID)
		if i := queueIndex(q, d.ID); i >= 0 && q[i].UUID == d.UUID {
			v.Blocked = append(v.Blocked, d.ID+" is queued")
			continue
		}
		t, err := LoadAs(e, d.ID, d.UUID)
		switch {
		case err != nil:
			v.Blocked = append(v.Blocked, d.ID+" is unavailable")
		case t.dir == placeOf(e.Home, d.ID).dir:
			v.Blocked = append(v.Blocked, d.ID+" is still active")
		default:
			switch reason := readReason(t.dir); {
			case reason == StopDiscard:
				v.Blocked = append(v.Blocked, d.ID+" was stopped without completing")
			case reason == "":
				v.Blocked = append(v.Blocked, d.ID+" has no recorded stop reason")
			case applyOf(string(t.dir), nil) != noApply:
				v.Blocked = append(v.Blocked, d.ID+" has a pending stop apply")
			}
		}
	}
	switch {
	case k.Starting:
		v.State = "starting"
	case k.Failure != "":
		v.State = "failed"
		v.Blocked = append(v.Blocked, k.Failure)
	case len(v.Blocked) != 0:
		v.State = "blocked"
	}
	return v
}

func rootCapacity(e Env) error {
	if e.Config.MaxTasks <= 0 {
		return nil
	}
	ts, err := Guarded(e)
	if err != nil {
		return err
	}
	if len(ts) >= e.Config.MaxTasks {
		return errQueueCapacity
	}
	return nil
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
	for _, k := range q {
		v := queueStatus(e, q, k)
		if v.State == "ready" && wait != nil {
			v.State = "blocked"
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

func reserved(q []queuedStart, id, uuid string) error {
	if i := queueIndex(q, id); i >= 0 && q[i].UUID != uuid {
		return &refusal.Refusal{Why: "task " + id + " is already queued", Step: "see munsu queue or cancel it with munsu queue cancel " + id}
	}
	return nil
}

func queueStart(e Env, t *Task, o StartOpts, resolvedHarness string, force bool) error {
	k := queuedStart{ID: t.ID, UUID: t.UUID, Brief: o.Brief, Layout: t.Layout.Name,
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
			return nil, &refusal.Refusal{Why: "dependency cycle through task " + id, Step: "remove the cycle before queueing another task"}
		}
		v := queueStatus(e, q, k)
		if force {
			v.Blocked = append(v.Blocked, errQueueCapacity.Error())
		} else if v.State == "ready" {
			if err := rootCapacity(e); errors.Is(err, errQueueCapacity) {
				v.Blocked = append(v.Blocked, err.Error())
			} else if err != nil {
				return nil, err
			}
			if len(v.Blocked) == 0 {
				for _, older := range q {
					state := queueStatus(e, q, older).State
					if state == "ready" || state == "starting" {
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
			return nil, taskExists(e, t.ID)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if t.Lead.IsZero() {
			host, err := e.Host(t.Host)
			if err != nil {
				return nil, err
			}
			if k.Lead, err = adopt(host); err != nil {
				return nil, err
			}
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

func makeStartDir(e Env, t *Task, o StartOpts) error {
	return changeQueue(e, func(q []queuedStart) ([]queuedStart, error) {
		if err := reserved(q, t.ID, o.queueUUID()); err != nil {
			return nil, err
		}
		if err := os.Mkdir(string(t.dir), 0o700); err != nil {
			return nil, taskExists(e, t.ID)
		}
		return nil, nil
	})
}

// DispatchQueue starts one eligible task. The watcher holds watch.lock; Starting coordinates
// cancellation and lets the next watcher reconcile an interrupted launch by UUID.
func DispatchQueue(ctx context.Context, e Env) error {
	q, err := readQueue(e.Home)
	if err != nil || len(q) == 0 {
		return err
	}
	var k queuedStart
	err = changeQueue(e, func(q []queuedStart) ([]queuedStart, error) {
		for i := range q {
			if q[i].Starting {
				k = q[i]
				return nil, nil
			}
			if queueStatus(e, q, q[i]).State != "ready" {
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
		return err
	}
	var launchErr error
	t, _ := LoadAs(e, k.ID, k.UUID)
	if t == nil {
		t, launchErr = Start(ctx, e, StartOpts{ID: k.ID, Brief: k.Brief, Project: k.Project,
			Layout: k.Layout, Harness: k.Harness, queued: &k})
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
		if launchErr != nil && !errors.Is(launchErr, errQueueCapacity) && !errors.Is(launchErr, errHostBusy) && ctx.Err() == nil {
			q[i].Failure = strings.TrimSpace(launchErr.Error())
		}
		return q, nil
	})
	return errors.Join(err, launchErr)
}
