package task

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

// TestDispatchDelivery: a pass polls only a record whose poll is due, skips a complete or
// SHA-less one before loading it, and reports a record or live task it cannot read.
func TestDispatchDelivery(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dir := f.fakePlugin("deliverer", "hooks: [delivery]", map[string]string{"delivery": `{"ok":true,"status":"CI pending"}`})
	now := time.Now()
	record := func(name, taskYAML string, state *delivery) {
		t.Helper()
		d := f.stoppedDir(name, "")
		if err := os.WriteFile(filepath.Join(d, "task.yaml"), []byte(taskYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "layout.yaml"), []byte(duo), 0o600); err != nil {
			t.Fatal(err)
		}
		if state != nil {
			if err := errors.Join(os.Mkdir(filepath.Join(d, "delivery"), 0o700), store.WriteYAML(filepath.Join(d, "delivery", "deliverer.yaml"), state)); err != nil {
				t.Fatal(err)
			}
		}
	}
	valid := func(id string) string {
		return "id: " + id + "\nuuid: u-" + id + "\nproject: p\nplugins: [deliverer]\n"
	}
	sha := strings.Repeat("a", 40)
	record("done.100", "{", &delivery{SHA: sha, Complete: true})
	record("nosha.100", "{", nil)
	record("recent.100", "{", &delivery{SHA: sha, Checked: now})
	record("broken.100", "{", &delivery{SHA: sha})
	record("due.100", valid("due"), &delivery{SHA: sha})
	live := f.mustStart("t1")
	gone := &Task{place: placeOf(f.e.Home, "gone"), ID: "gone", Project: "p", Layout: live.Layout}
	err := DispatchDelivery(context.Background(), f.e, []*Task{live, gone}, now)
	want(t, err, "task broken: …does not parse")
	for _, skipped := range []string{"done", "nosha", "recent", "gone", "t1"} {
		if strings.Contains(err.Error(), "task "+skipped+":") {
			t.Fatalf("err %v names %s", err, skipped)
		}
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "delivery.all"))
	if n := strings.Count(string(calls), `"event"`); n != 1 || !strings.Contains(string(calls), "u-due") {
		t.Fatalf("polls %s", calls)
	}
	if err := os.WriteFile(live.dir.TaskYAML(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	want(t, DispatchDelivery(context.Background(), f.e, []*Task{live}, now), "task t1: …does not parse")
}
