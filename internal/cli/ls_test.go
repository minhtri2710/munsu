package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/dashboard"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

const sha = "0123456789abcdef0123456789abcdef01234567"

// taskDir writes the task id on the named layout into dir, with the rounds file text.
func taskDir(t *testing.T, dir, id, lay, rounds string) {
	t.Helper()
	l, err := layout.Load(lay, "")
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "task.yaml"), task.Task{ID: id, UUID: "u-" + id, Project: "app", Host: "tmux", BaseBranch: "main", Lead: "lead:%1", Plugins: []string{}})
	write(t, filepath.Join(dir, "layout.yaml"), l)
	if rounds != "" {
		write(t, filepath.Join(dir, "round"), []byte(rounds))
	}
}

func (r *rig) tasks(elem ...string) string {
	return filepath.Join(append([]string{r.home, ".munsu", "tasks"}, elem...)...)
}

func seatYAML(t *testing.T, dir, name string, s task.Seat, ident bool) {
	t.Helper()
	s.Role, s.Harness, s.Wrap = "soldier", "claude", plugin.Wrap{Level: "off"}
	write(t, filepath.Join(dir, "seats", name, "seat.yaml"), s)
	if ident {
		write(t, filepath.Join(dir, "seats", name, "ident"), pane.Ident{PID: 42, Start: time.Unix(0, 0).UTC(), Program: "claude"})
	}
}

// TestLsDone: done is a seat, none alive or unknown, and a latest round with an outcome.
func TestLsDone(t *testing.T) {
	passed, open := "1 "+sha+" open\n1 "+sha+" PASS\n", "1 "+sha+" open\n"
	for _, tc := range []struct {
		name    string
		rounds  string
		seats   map[string]task.Seat
		unknown string // the seat given an ident the fake host does not know
		done    bool
	}{
		{"a dead seat and a passed round", passed, map[string]task.Seat{"soldier-1": {}}, "", true},
		{"a retired seat and a failed round", "1 " + sha + " open\n1 " + sha + " FAIL\n", map[string]task.Seat{"soldier-1": {Retired: true}}, "", true},
		{"an open latest round", open, map[string]task.Seat{"soldier-1": {}}, "", false},
		{"a second round open after a passed one", passed + "2 " + sha + " open\n", map[string]task.Seat{"soldier-1": {}}, "", false},
		{"no round", "", map[string]task.Seat{"soldier-1": {}}, "", false},
		{"no seat", passed, nil, "", false},
		{"an unknown seat", passed, map[string]task.Seat{"soldier-1": {}}, "soldier-1", false},
		{"one dead seat and one unknown", passed, map[string]task.Seat{"soldier-1": {}, "soldier-2": {}}, "soldier-2", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.watcher(t)
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), store.Config{Defaults: store.Defaults{Host: "tmux"}, Projects: map[string]store.Project{"app": {Path: "/src/app"}}})
			dir := r.tasks("t1")
			taskDir(t, dir, "t1", "solo", tc.rounds)
			if err := os.MkdirAll(filepath.Join(dir, "seats", "lead"), 0o700); err != nil {
				t.Fatal(err)
			}
			for name, s := range tc.seats {
				seatYAML(t, dir, name, s, name == tc.unknown)
			}
			if code := r.run("ls"); code != 0 {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			var s dashboard.Snapshot
			if err := json.Unmarshal(r.out.Bytes(), &s); err != nil || len(s.Tasks) != 1 {
				t.Fatalf("%v: %s", err, r.out.String())
			}
			if got := s.Tasks[0]; got.Done != tc.done || got.State != "live" {
				t.Errorf("done %v state %q, want done %v", got.Done, got.State, tc.done)
			}
		})
	}
}

// TestLsStopped: ls <id> with no live task reads the newest tasks/.done record of exactly that id.
func TestLsStopped(t *testing.T) {
	passed := "1 " + sha + " open\n1 " + sha + " PASS\n"
	type rec struct {
		name, lay, rounds, reason string
	}
	solo := func(name string) rec { return rec{name, "solo", passed, ""} }
	because := func(name, reason string) rec { return rec{name, "scout", passed, reason} }
	for _, tc := range []struct {
		name    string
		live    bool
		records []rec
		args    []string
		code    int
		err     string
		older   int
		at      time.Time
		why     string
		outcome string
	}{
		{name: "no live task and no record", args: []string{"ls", "gone"}, code: 1, err: "no task gone; start it with munsu start gone -m TEXT"},
		{name: "an id that is a prefix of a recorded id", records: []rec{solo("gone.x.100")}, args: []string{"ls", "gone"}, code: 1, err: "no task gone;"},
		{name: "an id that is a prefix up to a dash", records: []rec{solo("gone-x.100")}, args: []string{"ls", "gone"}, code: 1, err: "no task gone;"},
		{name: "a seat of a stopped task", records: []rec{solo("gone.100")}, args: []string{"ls", "gone/soldier-1"}, code: 1, err: "task gone has no seat soldier-1;"},
		{name: "one record", records: []rec{solo("gone.100")}, args: []string{"ls", "gone"}, at: time.Unix(100, 0), outcome: "PASS"},
		{name: "a dotted id", records: []rec{solo("gone.x.100")}, args: []string{"ls", "gone.x"}, at: time.Unix(100, 0), outcome: "PASS"},
		{name: "a record of a longer id beside it", records: []rec{solo("gone.100"), solo("gone.x.900")}, args: []string{"ls", "gone"}, at: time.Unix(100, 0), outcome: "PASS"},
		{name: "several records", records: []rec{solo("gone.100"), solo("gone.300"), solo("gone.200")}, args: []string{"ls", "gone"}, older: 2, at: time.Unix(300, 0), outcome: "PASS"},
		{name: "stopped with stop", records: []rec{because("gone.100", "stop")}, args: []string{"ls", "gone"}, at: time.Unix(100, 0), why: "stopped with munsu stop", outcome: "PASS"},
		{name: "stopped with stop --discard", records: []rec{because("gone.100", "discard")}, args: []string{"ls", "gone"}, at: time.Unix(100, 0), why: "stopped with munsu stop --discard", outcome: "PASS"},
		{name: "stopped by the council's watcher", records: []rec{because("gone.100", "council")}, args: []string{"ls", "gone"}, at: time.Unix(100, 0), why: "council concluded; its notice was read", outcome: "PASS"},
		{name: "a record with no reason", records: []rec{because("gone.100", "")}, args: []string{"ls", "gone"}, at: time.Unix(100, 0), outcome: "PASS"},
		{name: "a task that is live again", live: true, records: []rec{solo("fix.login.100")}, args: []string{"ls", "fix.login"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			for _, rc := range tc.records {
				dir := r.tasks(".done", rc.name)
				id := rc.name[:strings.LastIndex(rc.name, ".")]
				taskDir(t, dir, id, rc.lay, rc.rounds)
				if rc.reason != "" {
					write(t, filepath.Join(dir, "stop-reason"), []byte(rc.reason+"\n"))
				}
			}
			code := r.run(tc.args...)
			if code != tc.code || !strings.Contains(r.err.String(), tc.err) {
				t.Fatalf("exit %d, want %d; stderr %q", code, tc.code, r.err.String())
			}
			if tc.code != 0 {
				return
			}
			var s dashboard.Snapshot
			if err := json.Unmarshal(r.out.Bytes(), &s); err != nil || len(s.Tasks) != 1 {
				t.Fatalf("%v: %s", err, r.out.String())
			}
			got := s.Tasks[0]
			if tc.live {
				if got.State != "live" || got.Stopped != nil {
					t.Errorf("a live task reads as %q with a record %+v", got.State, got.Stopped)
				}
				return
			}
			id := tc.args[1]
			want := dashboard.Stopped{At: tc.at.UTC().Format(time.RFC3339), Why: tc.why, Outcome: tc.outcome, Older: tc.older, Path: r.tasks(".done", fmt.Sprintf("%s.%d", id, tc.at.Unix()))}
			if got.State != "stopped" || got.ID != id || got.Stopped == nil || *got.Stopped != want || len(got.Seats) != 0 || len(got.Rounds) != 1 {
				t.Errorf("got %+v %+v, want %+v", got, got.Stopped, want)
			}
		})
	}
}

// TestLsStoppedGolden: ls <id> of a stopped council task, on a TTY and as JSON.
func TestLsStoppedGolden(t *testing.T) {
	for _, tc := range []struct {
		name string
		tty  bool
		args []string
	}{
		{"ls-stopped.tty.golden", true, []string{"ls", "scout.q"}},
		{"ls-stopped.json.golden", false, []string{"ls", "scout.q"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, tc.tty)
			r.a.width = 80
			r.fixture(t)
			for _, n := range []string{"scout.q.100", "scout.q.200"} {
				taskDir(t, r.tasks(".done", n), "scout.q", "scout", "1 "+sha+" open\n1 "+sha+" PASS\n")
			}
			write(t, r.tasks(".done", "scout.q.200", "stop-reason"), []byte("council\n"))
			if code := r.run(tc.args...); code != 0 {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			golden(t, tc.name, strings.ReplaceAll(r.out.String(), r.home, "$HOME"))
		})
	}
}
