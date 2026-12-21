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
		{"https://169.254.169.254/latest/meta-data", false},
		{"https://0.0.0.0/events", false},
		{"https://[fe80::1]/events", false},
		{"https://224.0.0.1/events", false},
		{"https://localhost:9443/events", false},
		{"https://sub.localhost./events", false},
		{"https://127.0.0.1:9443/events", true},
		{"/events", false},
	} {
		if err := ValidateWebhook(c.url); (err == nil) != c.good {
			t.Errorf("%s: %v, want accepted=%v", c.url, err, c.good)
		}
	}
	h := store.Home{Root: t.TempDir()}
	if _, err := NewWebhooks(h, []string{"https://169.254.169.254/meta"}, NewCreds(Keys{}), nil); err == nil {
		t.Error("NewWebhooks accepted a link-local metadata URL")
	}
	wh, err := NewWebhooks(h, []string{"http://127.0.0.1:9000/events"}, NewCreds(Keys{}), nil)
	noErr(t, err)
	if retry, err := wh.post(t.Context(), "http://127.0.0.1:9000/events", []byte("{}")); retry || err == nil {
		t.Errorf("post with empty signing secret: retry=%v err=%v, want non-retryable error", retry, err)
	}
}

func TestObserver(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	ly, _, err := layout.Source("solo", h.Layouts())
	noErr(t, err)
	write := func(dir, id, uuid string) {
		t.Helper()
		d := taskdir.Dir(dir)
		noErr(t, os.MkdirAll(dir, 0o700))
		noErr(t, store.WriteYAML(d.TaskYAML(), task.Task{ID: id, UUID: uuid, Project: "app"}))
		noErr(t, os.WriteFile(d.LayoutYAML(), ly, 0o600))
	}
	write(doneRec(t, h, "old.1"), "old", "archived-before-serve")
	write(h.Tasks("a"), "a", "live-before-serve")
	queued := func(id, uuid, failure string) map[string]string {
		return map[string]string{"id": id, "uuid": uuid, "project": "app", "layout": "solo", "host": "tmux",
			"brief": "private brief", "failure": failure}
	}
	writeQueue := func(entries ...map[string]string) {
		t.Helper()
		noErr(t, store.WriteYAML(h.Queue(), entries))
	}
	writeQueue(queued("old-failed", "failed-before-serve", "private error"))
	// The clock reads as a's task.yaml was written, so neither it nor the later queue has settled.
	fi, err := os.Stat(taskdir.Dir(h.Tasks("a")).TaskYAML())
	noErr(t, err)
	at := store.StampOf(fi).Ctime()
	ob, err := baseline(h, func() time.Time { return at })
	noErr(t, err)
	// Fresh files are re-read while inside the ctime settlement window, without duplicating events.
	if ls, err := ob.scan(); err != nil || len(ls) != 1 || ls[0].t.ID != "a" || ob.queue != (store.Stamp{}) {
		t.Fatalf("unsettled baseline files were remembered: %d tasks re-read, queue %v: %v", len(ls), ob.queue, err)
	}
	ob.clock = func() time.Time { return time.Now().Add(store.Racy + time.Second) }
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
			if state, ok := map[string]string{"task.queued": "queued", "task.queue_failed": "failed"}[e.Type]; ok {
				if want := (taskView{ID: "follow", UUID: d.UUID, Project: "app", Layout: "solo", Host: "tmux", State: state}); d != want {
					t.Errorf("invalid queue payload: %+v, want %+v", d, want)
				}
			}
		})
		if err != nil || !slices.Equal(got, ids) {
			t.Fatalf("events %v, want %v: %v", got, ids, err)
		}
		// Only a task a start still holds is parsed again on the next poll.
		if ls, err := ob.scan(); err != nil || slices.ContainsFunc(ls, func(l loaded) bool { return l.t.ID != "rolling-back" }) {
			t.Fatalf("a poll with nothing changed parsed %d tasks: %v", len(ls), err)
		}
	}
	check()
	if ob.queue == (store.Stamp{}) {
		t.Fatal("a settled queue was not remembered")
	}
	writeQueue(queued("follow", "failed-in-queue", "private error"))
	check("failed-in-queue:task.queued", "failed-in-queue:task.queue_failed")
	check()
	writeQueue(queued("follow", "started-from-queue", ""))
	check("started-from-queue:task.queued")
	writeQueue()
	write(h.Tasks("follow"), "follow", "started-from-queue")
	check("started-from-queue:task.started")
	writeQueue(queued("follow", "failed-later", ""))
	check("failed-later:task.queued")
	writeQueue(queued("follow", "failed-later", "another private error"))
	check("failed-later:task.queue_failed")
	check()
	noErr(t, os.Rename(h.Tasks("a"), doneRec(t, h, "a.2")))
	write(h.Tasks("a"), "a", "id-reused")
	write(doneRec(t, h, "quick.3"), "quick", "between-polls")
	write(h.Tasks("rolling-back"), "rolling-back", "uncommitted")
	lk, err := store.LockTasks(h, []string{"rolling-back"})
	noErr(t, err)
	defer lk.Unlock()
	check("live-before-serve:task.stopped", "between-polls:task.started", "between-polls:task.stopped", "id-reused:task.started")
	noErr(t, os.RemoveAll(h.Tasks("rolling-back")))
	check()
}
