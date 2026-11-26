package formula

import (
	"os"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

type noPane struct{ pane.Host }

func (noPane) Adopt() (pane.Addr, error) { return pane.Addr{}, pane.ErrNoPane }

func TestArchivedStep(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	e := task.Env{Home: h, Config: &config.Config{}, Host: func(string) (pane.Host, error) { return noPane{}, nil }}
	s := RunStep{Task: "unit.1", UUID: "expected"}
	next := RunStep{Task: "unit.2", UUID: "next"}
	r := Run{ID: task.NewUUID(), Steps: []RunStep{s, next}}
	if err := os.MkdirAll(h.FormulaRuns(r.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteYAML(h.FormulaRuns(r.ID, "run.yaml"), r); err != nil {
		t.Fatal(err)
	}
	d := taskdir.Dir(h.Done("unit.1.123"))
	if err := os.MkdirAll(string(d), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteYAML(d.TaskYAML(), task.Task{ID: s.Task, UUID: s.UUID}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.LayoutYAML(), []byte("name: solo\nroles:\n  writer: {count: 1, access: write, hand_in: true}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := task.EnqueueBatch(e, "app", []task.QueueTask{
		{TaskRef: task.TaskRef{ID: s.Task, UUID: s.UUID}, Brief: "first"},
		{TaskRef: task.TaskRef{ID: next.Task, UUID: next.UUID}, Brief: "second", After: []string{s.Task}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := task.CancelQueued(e, s.Task); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                 string
		reason               task.StopReason
		apply                bool
		first, second, queue task.QueueState
	}{
		{"non-command stop", task.StopCouncil, false, task.QueueFailed, task.QueueBlocked, task.QueueBlocked},
		{"normal stop with pending apply", task.StopCommand, true, task.QueueRunning, task.QueuePending, task.QueueBlocked},
		{"normal stop after apply", task.StopCommand, false, task.QueueDone, task.QueuePending, task.QueueReady},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(d.StopReason(), []byte(tc.reason+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.apply {
				if err := os.WriteFile(d.PendingApply(), []byte("plugins: [test]\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Remove(d.PendingApply()); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			got, err := ReadRun(e, r.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Steps[0].State != tc.first || got.Steps[1].State != tc.second {
				t.Fatalf("steps %+v, want %s, %s", got.Steps, tc.first, tc.second)
			}
			q, err := task.Queue(e)
			if err != nil || len(q) != 1 || q[0].State != tc.queue {
				t.Fatalf("queue %+v (%v), want one %s task", q, err, tc.queue)
			}
		})
	}
	for _, tc := range []struct {
		name, uuid, failure string
		state               task.QueueState
		detail              string
	}{
		{"queued", "expected", "", task.QueuePending, ""},
		{"queued launch failed", "expected", "start hook refused", task.QueueFailed, "start hook refused"},
		{"different queued instance", "other", "", task.QueueFailed, "not queued, live, or archived"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := store.Home{Root: t.TempDir()}
			s := RunStep{Task: "unit.1", UUID: "expected"}
			r := Run{ID: task.NewUUID(), Steps: []RunStep{s}}
			if err := os.MkdirAll(h.FormulaRuns(r.ID), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := store.WriteYAML(h.FormulaRuns(r.ID, "run.yaml"), r); err != nil {
				t.Fatal(err)
			}
			if err := store.WriteYAML(h.Queue(), []map[string]string{{"id": s.Task, "uuid": tc.uuid, "failure": tc.failure}}); err != nil {
				t.Fatal(err)
			}
			got, err := ReadRun(task.Env{Home: h}, r.ID)
			if err != nil {
				t.Fatal(err)
			}
			s = got.Steps[0]
			if s.State != tc.state || !strings.Contains(s.Error, tc.detail) || tc.detail == "" && s.Error != "" {
				t.Fatalf("state %s, error %q; want %s, %q", s.State, s.Error, tc.state, tc.detail)
			}
		})
	}
}
