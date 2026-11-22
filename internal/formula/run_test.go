package formula

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

func TestArchivedStep(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	s := RunStep{Task: "unit.1", UUID: "expected", State: running}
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
	if err := os.WriteFile(d.StopReason(), []byte("stop\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{running, done} {
		if want == running {
			if err := os.WriteFile(d.PendingApply(), []byte("plugins: [test]\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		} else if err := os.Remove(d.PendingApply()); err != nil {
			t.Fatal(err)
		}
		s.sync(context.Background(), task.Env{Home: h}, "app")
		if s.State != want {
			t.Fatalf("state %s, want %s: %s", s.State, want, s.Error)
		}
	}
	for _, tc := range []struct{ name, uuid, failure, state, detail string }{
		{"queued", "expected", "", running, ""},
		{"queued launch failed", "expected", "start hook refused", failed, "start hook refused"},
		{"different queued instance", "other", "", failed, "task disappeared"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := store.Home{Root: t.TempDir()}
			s := RunStep{Task: "unit.1", UUID: "expected", State: running}
			if err := store.WriteYAML(h.Queue(), []map[string]string{{"id": s.Task, "uuid": tc.uuid, "failure": tc.failure}}); err != nil {
				t.Fatal(err)
			}
			s.sync(context.Background(), task.Env{Home: h}, "app")
			if s.State != tc.state || !strings.Contains(s.Error, tc.detail) || tc.detail == "" && s.Error != "" {
				t.Fatalf("state %s, error %q; want %s, %q", s.State, s.Error, tc.state, tc.detail)
			}
		})
	}
}
