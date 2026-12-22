package task

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestActivity reads the journals of many runs as one: pages that cover every event once, newest
// first with ties in a fixed order, filters, a follow that resumes from any event's cursor with
// nothing repeated or lost across a stop, a reuse of the id and a new task, and the cursors and
// gaps it refuses or reports.
func TestActivity(t *testing.T) {
	t.Parallel()
	h := store.Home{Root: t.TempDir()}
	e := Env{Home: h}
	ly, _, err := layout.Source("solo", h.Layouts())
	noErr(t, err)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	mk := func(dir, id, uuid, project string, kinds ...string) taskdir.Dir {
		t.Helper()
		d := taskdir.Dir(dir)
		noErr(t, errors.Join(os.MkdirAll(dir, 0o700), store.WriteYAML(d.TaskYAML(), Task{ID: id, UUID: uuid, Project: project, Host: "tmux"}),
			os.WriteFile(d.LayoutYAML(), ly, 0o600)))
		for _, k := range kinds {
			_, err := d.AppendEvent(taskdir.Event{Kind: k, Time: at, Seat: "soldier-1", Detail: id + " " + k})
			noErr(t, err)
		}
		return d
	}
	stop := func(id string, sec int64) taskdir.Dir {
		t.Helper()
		name := fmt.Sprintf("%s.%d", id, sec)
		noErr(t, IndexDone(e, name))
		noErr(t, os.Rename(h.Tasks(id), h.Done(name)))
		return taskdir.Dir(h.Done(name))
	}
	// Two live runs and a stopped one, every event at the same instant.
	mk(h.Tasks("old"), "old", "u-old", "web", taskdir.EventTaskStarted, taskdir.EventTaskStopped)
	stop("old", at.Unix())
	t1 := mk(h.Tasks("t1"), "t1", "u-a", "app", taskdir.EventTaskStarted, taskdir.EventRoundOpened, taskdir.EventRoundClosed)
	mk(h.Tasks("t2"), "t2", "u-b", "app", taskdir.EventTaskStarted, taskdir.EventChecksPassed)
	now := time.Now()

	key := func(ev ActivityEvent) string { return fmt.Sprintf("%s:%d", ev.UUID, ev.Seq) }
	var got []string
	first, err := ActivityHistory(e, ActivityFilter{}, "", 3, now)
	noErr(t, err)
	for p := first; ; {
		for _, ev := range p.Events {
			got = append(got, key(ev))
		}
		if p.Before == "" {
			break
		}
		p, err = ActivityHistory(e, ActivityFilter{}, p.Before, 3, now)
		noErr(t, err)
	}
	// Same time: the greater uuid first, and within a run the greater seq.
	if want := []string{"u-old:2", "u-old:1", "u-b:2", "u-b:1", "u-a:3", "u-a:2", "u-a:1"}; !slices.Equal(got, want) {
		t.Fatalf("pages = %v, want %v", got, want)
	}

	for _, c := range []struct {
		q    string
		want []string
		err  string
	}{
		{"project=app&kind=task.started", []string{"u-b:1", "u-a:1"}, ""},
		{"task=t1&kind=round.opened,round.closed", []string{"u-a:3", "u-a:2"}, ""},
		{"q=CHECKS", []string{"u-b:2"}, ""},
		{"task=old", []string{"u-old:2", "u-old:1"}, ""},
		{"kind=task.exploded", nil, "is not an event kind"},
		{"task=Bad..id", nil, "is not a task id"},
		{"q=" + strings.Repeat("x", 201), nil, "at most 200"},
	} {
		q, _ := url.ParseQuery(c.q)
		f, err := ParseActivity(q)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: err %v, want %q", c.q, err, c.err)
			}
			continue
		}
		noErr(t, err)
		p, err := ActivityHistory(e, f, "", 50, now)
		noErr(t, err)
		var keys []string
		for _, ev := range p.Events {
			keys = append(keys, key(ev))
		}
		if !slices.Equal(keys, c.want) || p.Before != "" {
			t.Errorf("%s: %v before %q, want %v", c.q, keys, p.Before, c.want)
		}
	}
	// A cursor munsu did not give, or gave for other filters, is refused, for a page and a follow.
	onlyApp := ActivityFilter{Project: "app"}
	for _, bad := range []string{"x", "1~zz~t1:u-a:1", first.Before, strings.Repeat("9", CursorMax+1)} {
		if _, err := ActivityHistory(e, onlyApp, bad, 3, now); !errors.Is(err, ErrCursor) {
			t.Errorf("history before %.20q: %v, want ErrCursor", bad, err)
		}
		if _, _, err := Follow(e, onlyApp, bad, now); !errors.Is(err, ErrCursor) {
			t.Errorf("follow after %.20q: %v, want ErrCursor", bad, err)
		}
	}

	// A follow from where the first page read sees what is appended after, in each run's order.
	fw, gaps, err := Follow(e, ActivityFilter{}, first.After, now)
	noErr(t, err)
	if len(gaps) != 0 {
		t.Fatalf("gaps %v", gaps)
	}
	read := func(fw *Follower) (keys []string, cursors []string) {
		t.Helper()
		evs, gaps, _, err := fw.Next(time.Now(), 1000)
		noErr(t, err)
		if len(gaps) != 0 {
			t.Fatalf("gaps %v", gaps)
		}
		for _, ev := range evs {
			keys, cursors = append(keys, key(ev)), append(cursors, ev.Cursor)
		}
		return keys, cursors
	}
	if k, _ := read(fw); len(k) != 0 {
		t.Fatalf("nothing new, read %v", k)
	}
	later := time.Now()
	for _, k := range []string{taskdir.EventChecksPassed, taskdir.EventRoundOpened} {
		_, err := t1.AppendEvent(taskdir.Event{Kind: k, Time: later})
		noErr(t, err)
	}
	// A new task starts, t1 stops, and t1 is started again as another run.
	mk(h.Tasks("t3"), "t3", "u-c", "app", taskdir.EventTaskStarted)
	stopped := stop("t1", later.Unix())
	_, err = stopped.AppendEvent(taskdir.Event{Kind: taskdir.EventTaskStopped, Time: later})
	noErr(t, err)
	mk(h.Tasks("t1"), "t1", "u-d", "app", taskdir.EventTaskStarted)
	k, cursors := read(fw)
	slices.Sort(k)
	if want := []string{"u-a:4", "u-a:5", "u-a:6", "u-c:1", "u-d:1"}; !slices.Equal(k, want) {
		t.Fatalf("follow read %v, want %v", k, want)
	}
	// A reconnect from each event's cursor reads exactly what came after it.
	all, _ := read(following(Follow(e, ActivityFilter{}, first.After, now)))
	for i, c := range cursors {
		rest, _ := read(following(Follow(e, ActivityFilter{}, c, now)))
		if want := all[i+1:]; !slices.Equal(rest, want) {
			t.Errorf("reconnect after event %d: %v, want %v", i, rest, want)
		}
	}
	// A journal shorter than the cursor, and a run whose record gc removed, are gaps.
	last := cursors[len(cursors)-1]
	noErr(t, os.RemoveAll(string(stopped)))
	noErr(t, os.WriteFile(h.Tasks("t2", "events.jsonl"), nil, 0o600))
	_, gaps, err = Follow(e, ActivityFilter{}, last, now)
	noErr(t, err)
	if len(gaps) != 2 || !slices.ContainsFunc(gaps, func(g string) bool { return strings.Contains(g, "u-a") && strings.Contains(g, "gc removed") }) ||
		!slices.ContainsFunc(gaps, func(g string) bool { return strings.Contains(g, "u-b") && strings.Contains(g, "was replaced") }) {
		t.Errorf("gaps %v, want the gc'd u-a and the replaced u-b", gaps)
	}
}

func following(fw *Follower, _ []string, err error) *Follower {
	if err != nil {
		panic(err)
	}
	return fw
}
