package api

import (
	"os"
	"slices"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

func TestWebhookURL(t *testing.T) {
	for _, c := range []struct {
		url  string
		good bool
	}{
		{"https://receiver.example/events", true},
		{"http://receiver.example/events", false},
		{"http://127.0.0.1:9000/events", true},
		{"http://[::1]:9000/events", true},
		{"http://localhost:9000/events", false},
		{"https://user:pass@receiver.example/events", false},
		{"https://receiver.example/events#fragment", false},
		{"/events", false},
	} {
		if err := ValidateWebhook(c.url); (err == nil) != c.good {
			t.Errorf("%s: %v, want accepted=%v", c.url, err, c.good)
		}
	}
}

func TestObserver(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	ly, _, err := layout.Source("solo", h.Layouts())
	if err != nil {
		t.Fatal(err)
	}
	write := func(dir, id, uuid string) {
		t.Helper()
		d := taskdir.Dir(dir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := store.WriteYAML(d.TaskYAML(), task.Task{ID: id, UUID: uuid, Project: "app"}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(d.LayoutYAML(), ly, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(h.Done("old.1"), "old", "archived-before-serve")
	write(h.Tasks("a"), "a", "live-before-serve")
	ob, err := baseline(h)
	if err != nil {
		t.Fatal(err)
	}
	check := func(ids ...string) {
		t.Helper()
		var got []string
		now := time.Now()
		err := ob.poll(now, func(e event) {
			got = append(got, e.ID)
			d := e.Data.(taskView)
			if e.Version != 1 || !e.Time.Equal(now) || e.Subject != "task/"+d.UUID || e.ID != d.UUID+":"+e.Type || d.Project != "app" {
				t.Errorf("invalid envelope: %+v", e)
			}
		})
		if err != nil || !slices.Equal(got, ids) {
			t.Fatalf("events %v, want %v: %v", got, ids, err)
		}
	}
	check()
	if err := os.Rename(h.Tasks("a"), h.Done("a.2")); err != nil {
		t.Fatal(err)
	}
	write(h.Tasks("a"), "a", "id-reused")
	write(h.Done("quick.3"), "quick", "between-polls")
	write(h.Tasks("rolling-back"), "rolling-back", "uncommitted")
	lk, err := store.LockTasks(h, []string{"rolling-back"})
	if err != nil {
		t.Fatal(err)
	}
	defer lk.Unlock()
	check("live-before-serve:task.stopped", "between-polls:task.started", "between-polls:task.stopped", "id-reused:task.started")
	if err := os.RemoveAll(h.Tasks("rolling-back")); err != nil {
		t.Fatal(err)
	}
	check()
}
