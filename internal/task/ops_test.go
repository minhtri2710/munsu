package task

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/store"
)

// stoppedDir writes tasks/.done/<name> holding task.yaml for id, plus files.
func (f *fixture) stoppedDir(name, id string, files ...string) string {
	f.t.Helper()
	dir := f.e.Home.Path("tasks", ".done", name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	if id != "" {
		store.WriteYAML(filepath.Join(dir, "task.yaml"), Task{ID: id, Host: "fake"})
	}
	for _, p := range files {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o700)
		os.WriteFile(filepath.Join(dir, p), nil, 0o600)
	}
	return dir
}

// TestGC: gc removes only old <id>.<seconds> dirs munsu stopped, and never a pending or running apply,
// another name (the Human's acc1 and dbl1), a dir whose task.yaml names another id, or a link.
// It names each record by its task id, with its stop time where two records share one.
func TestGC(t *testing.T) {
	t.Parallel()
	now := strconv.FormatInt(time.Now().Unix(), 10)
	for _, tc := range []struct {
		name  string
		older time.Duration
		dry   bool
		err   string
		gone  []string
		ids   []string
		// linked: tasks/.done is a link to a dir outside the home; dup adds old.1600000000.
		linked, dup bool
	}{
		{"zero --older", 0, false, "", []string{"new." + now, "old.1700000000"}, []string{"new", "old"}, false, false},
		{"30 days", 720 * time.Hour, false, "", []string{"old.1700000000"}, []string{"old"}, false, false},
		{"dry run", 720 * time.Hour, true, "", []string{"old.1700000000"}, []string{"old"}, false, false},
		{"two records of one id", 720 * time.Hour, false, "", []string{"old.1600000000", "old.1700000000"},
			[]string{"old stopped 2020-09-13T12:26:40Z", "old stopped 2023-11-14T22:13:20Z"}, false, true},
		{".done is a link", 720 * time.Hour, false, "HOME/tasks/.done/old.1700000000 is not inside HOME/tasks; check HOME/tasks/.done, then run munsu gc again", nil, nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.stoppedDir("old.1700000000", "old", "seats/soldier-1/last.txt")
			if tc.dup {
				f.stoppedDir("old.1600000000", "old")
			}
			f.stoppedDir("new."+now, "new")
			f.stoppedDir("pend.1700000000", "pend", "pending-apply.yaml")
			lf, _ := lockFile(filepath.Join(f.stoppedDir("run.1700000000", "run", "pending-apply.yaml"), "pending-apply.yaml"))
			defer store.Unflock(lf)
			f.stoppedDir("acc1", "acc1")
			f.stoppedDir("dbl1", "")
			f.stoppedDir("other.1700000000", "else")
			outside := t.TempDir()
			os.WriteFile(filepath.Join(outside, "keep"), nil, 0o600)
			store.WriteYAML(filepath.Join(outside, "task.yaml"), Task{ID: "link"})
			os.Symlink(outside, f.e.Home.Path("tasks", ".done", "link.1700000000"))
			old := time.Unix(1700000000, 0)
			os.Chtimes(f.e.Home.Path("tasks", ".done", "acc1"), old, old)
			if tc.linked {
				moved := filepath.Join(t.TempDir(), "done")
				os.Rename(f.e.Home.Path("tasks", ".done"), moved)
				os.Symlink(moved, f.e.Home.Path("tasks", ".done"))
			}
			gone, err := GC(f.e, tc.older, tc.dry)
			want(t, err, strings.ReplaceAll(tc.err, "HOME", f.e.Home.Root))
			if !slices.Equal(gone, tc.ids) {
				t.Fatalf("removed %v, want %v", gone, tc.ids)
			}
			ents, _ := os.ReadDir(f.e.Home.Path("tasks", ".done"))
			var left []string
			for _, d := range ents {
				left = append(left, d.Name())
			}
			names := []string{"acc1", "dbl1", "link.1700000000", "new." + now, "old.1700000000", "other.1700000000", "pend.1700000000", "run.1700000000"}
			if tc.dup {
				names = append(names, "old.1600000000")
			}
			for _, name := range names {
				if slices.Contains(left, name) == (slices.Contains(tc.gone, name) && !tc.dry) {
					t.Errorf("%s left %v after removing %v", name, left, gone)
				}
			}
			if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
				t.Fatalf("gc followed the link: %v", err)
			}
		})
	}
}

// goneHost resolves only the panes in live; every other tag has no pane.
type goneHost struct {
	*fakeHost
	live map[string]bool
}

func (g goneHost) PanePID(tag string, id pane.Ident) (int, error) {
	if !g.live[tag] {
		return 0, pane.ErrGone
	}
	return g.fakeHost.PanePID(tag, id)
}

// watching holds f's watch.lock until the test ends, as a running watcher does.
func watching(f *fixture) {
	f.t.Helper()
	lk, err := os.OpenFile(f.e.Home.Path("watch.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		err = syscall.Flock(int(lk.Fd()), syscall.LOCK_EX)
	}
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { store.Unflock(lk) })
}

var (
	beatID  = pane.Ident{PID: 7, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu watch"}
	beatExe = Exe{Dev: 1, Ino: 2, Size: 3, MTime: 4}
)

// beat makes f's watcher read as state: a stopped one writes no beat, a stale one beat at
// beatID's start, an unknown one's process table fails.
func beat(f *fixture, state string) {
	f.t.Helper()
	if state != WatcherStopped {
		watching(f)
		at := time.Now()
		if state == WatcherStale {
			at = beatID.Start
		}
		store.WriteYAML(f.e.Home.Path("watch.beat"), Beat{Ident: beatID, Ready: beatID.Start, Time: at, Exe: beatExe})
	}
	f.e.Sys.probe = func(int) (pane.Ident, error) {
		return beatID, map[bool]error{true: errors.New("ps failed")}[state == WatcherUnknown]
	}
}

// TestWatcherState: ls, doctor and the start gate read the watcher from watch.beat by process
// identity, the lock it holds, its first pass and the age of its beat, taking no lock; a beat
// that names no executable is unreadable.
func TestWatcherState(t *testing.T) {
	t.Parallel()
	id := beatID
	now := id.Start.Add(time.Hour)
	ready := Beat{Ident: id, Ready: now.Add(-time.Minute), Time: now.Add(-StaleAfter), Exe: beatExe}
	for _, tc := range []struct {
		name  string
		beat  any
		lock  bool
		got   pane.Ident
		err   error
		state string
	}{
		{"no beat", nil, true, id, nil, WatcherStopped},
		{"ready watcher", ready, true, id, nil, WatcherReady},
		{"watcher before its first loaded pass", Beat{Ident: id, Time: now, Exe: beatExe}, true, id, nil, WatcherStarting},
		{"beat older than StaleAfter", Beat{Ident: id, Ready: ready.Ready, Time: ready.Time.Add(-time.Second), Exe: beatExe}, true, id, nil, WatcherStale},
		{"watch.lock free", ready, false, id, nil, WatcherStopped},
		{"watcher process gone", ready, true, id, pane.ErrNoProcess, WatcherStopped},
		{"pid reused by a later process", ready, true, pane.Ident{PID: 7, Start: id.Start.Add(time.Second), Program: id.Program}, nil, WatcherStopped},
		{"pid reused by another program", ready, true, pane.Ident{PID: 7, Start: id.Start, Program: "vim"}, nil, WatcherStopped},
		{"process table unreadable", ready, true, id, errors.New("ps failed"), WatcherUnknown},
		{"beat unreadable", "ident: [\n", true, id, nil, WatcherUnknown},
		{"beat that names no executable", Beat{Ident: id, Ready: ready.Ready, Time: ready.Time}, true, id, nil, WatcherUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			switch b := tc.beat.(type) {
			case Beat:
				store.WriteYAML(f.e.Home.Path("watch.beat"), b)
			case string:
				os.WriteFile(f.e.Home.Path("watch.beat"), []byte(b), 0o600)
			}
			if tc.lock {
				watching(f)
			}
			f.e.Sys.probe = func(int) (pane.Ident, error) { return tc.got, tc.err }
			if got, _ := Readiness(f.e, now); got != tc.state {
				t.Fatalf("state %v, want %v", got, tc.state)
			}
			if _, err := os.Lstat(f.e.Home.Path("watch.lock")); !tc.lock && err == nil {
				t.Fatal("reading the state created watch.lock")
			}
		})
	}
}

// TestDiagnose holds each stuck state doctor reports and the nearest state it does not, and the
// note of a dead seat's pid that no pane holds.
func TestDiagnose(t *testing.T) {
	t.Parallel()
	sha := "1111111111111111111111111111111111111111"
	// A request with a result was answered, and a crash left it in req/ beside its answer.
	req := func(result string) func(f *fixture) {
		return func(f *fixture) {
			p := f.e.Home.Path("tasks", "t1", "seats", "soldier-1", "req", "00000000-0000-4000-8000-000000000000.yaml")
			os.MkdirAll(filepath.Dir(p), 0o700)
			os.WriteFile(p, []byte("kind: spawn\n"), 0o600)
			if result != "" {
				os.MkdirAll(filepath.Dir(Answered(p)), 0o700)
				store.WriteYAML(Answered(p), map[string]string{"request": "kind: spawn\n", "result": result})
			}
		}
	}
	reviewed := func(f *fixture) {
		tk, _ := Load(f.e, "t1")
		f.work(tk)
		Review(context.Background(), f.e, "t1", "")
	}
	round := func(age time.Duration) func(f *fixture) {
		return func(f *fixture) {
			p := f.e.Home.Path("tasks", "t1", "round")
			os.WriteFile(p, []byte("1 "+sha+" open\n"), 0o600)
			os.Chtimes(p, time.Now().Add(-age), time.Now().Add(-age))
		}
	}
	retired := func(f *fixture) {
		tk, _ := Load(f.e, "t1")
		tk.Dynamic = map[string]int{"soldier-2": 1}
		tk.save()
		os.MkdirAll(string(tk.SeatDir("soldier-2")), 0o700)
		store.WriteYAML(tk.SeatDir("soldier-2").SeatYAML(), Seat{Role: "soldier", Retired: true})
	}
	// childExited makes t1's soldier-1 a dead seat of a child of parent, with its exit notice
	// planted in inbox when that is set.
	childExited := func(parent string, inbox func(f *fixture) string) func(f *fixture) {
		return func(f *fixture) {
			f.host.state["t1/soldier-1"] = pane.Dead
			tk, _ := Load(f.e, "t1")
			tk.Parent = parent
			tk.save()
			if inbox != nil {
				dir := inbox(f)
				os.MkdirAll(dir, 0o700)
				os.WriteFile(filepath.Join(dir, tk.NoticeKey("exit", "soldier-1", 1)), nil, 0o600)
			}
		}
	}
	at := func(elem ...string) func(f *fixture) string {
		return func(f *fixture) string { return f.e.Home.Path(elem...) }
	}
	stray := func(name string) func(f *fixture) {
		return func(f *fixture) { os.WriteFile(f.e.Home.Path("tasks", name), nil, 0o600) }
	}
	// strayOf is the finding for a planted inbox's dir, which holds no task.yaml.
	strayOf := func(n string) string {
		return "stray_entry: %h/tasks/" + n + " is not a task, which is a dir holding task.yaml, so munsu skips it -> move it out of %h/tasks"
	}
	// execd makes t1's soldier-1 a dead seat whose pid kept its start time as another program.
	execd := func(f *fixture) {
		f.host.state["t1/soldier-1"] = pane.Dead
		tk, _ := Load(f.e, "t1")
		id, _ := tk.ident("soldier-1")
		// beat's probe reads every pid as the watcher, started at beatID's start.
		id.Start = beatID.Start
		store.WriteYAML(tk.SeatDir("soldier-1").Ident(), id)
	}
	// held gives soldier-1 a failed done hook's wait, for a hand-in still pending or answered.
	held := func(pending bool) func(f *fixture) {
		return func(f *fixture) {
			tk, _ := Load(f.e, "t1")
			os.MkdirAll(tk.SeatDir("soldier-1").Retry(), 0o700)
			store.WriteYAML(filepath.Join(tk.SeatDir("soldier-1").Retry(), "r1"), HandinWait{Plugin: "forge", Error: "plugin forge done: exit status 1: \x1b[31mboom", Next: time.Unix(1700000000, 0)})
			if pending {
				os.MkdirAll(tk.SeatDir("soldier-1").Handin(), 0o700)
				store.WriteYAML(filepath.Join(tk.SeatDir("soldier-1").Handin(), "r1"), Handin{Sha: sha, Body: "x"})
			}
		}
	}
	unreported := []string{"dead_seat: seat t1/soldier-1 exited and was never reported -> revive it with munsu restart t1/soldier-1"}
	const install = "munsu service install, or munsu watch in the foreground where no user manager should run it"
	for _, tc := range []struct {
		name       string
		watcher    string
		registered bool
		setup      func(f *fixture)
		live       []string
		want       []string
	}{
		{"watcher runs", WatcherReady, false, nil, nil, nil},
		{"no watcher", WatcherStopped, false, nil, nil, []string{"no_watcher: task t1 is live and no watcher runs -> " + install}},
		{"no watcher, registered", WatcherStopped, true, nil, nil, []string{"no_watcher: task t1 is live and no watcher runs -> munsu service restart"}},
		{"no watcher, a hand-in, verdicts and mail waiting", WatcherStopped, false, func(f *fixture) {
			for _, p := range []string{"soldier-1/rw/done", "reviewer-1.r1/rw/done", "reviewer-2.r1/rw/done", "soldier-1/rw/outbox/m1", "lead/outbox/m2", "soldier-1/rw/outbox/.tmp-m3"} {
				p = f.e.Home.Path("tasks", "t1", "seats", p)
				os.MkdirAll(filepath.Dir(p), 0o700)
				os.WriteFile(p, nil, 0o600)
			}
		}, nil, []string{"no_watcher: task t1 is live and no watcher runs; waiting for it: 1 seat hand-in, 2 verdicts, 2 outbox messages -> " + install}},
		{"no watcher, two live tasks", WatcherStopped, false, func(f *fixture) {
			f.mustStart("t2")
			p := f.e.Home.Path("tasks", "t2", "seats", "soldier-1", "rw", "done")
			os.MkdirAll(filepath.Dir(p), 0o700)
			os.WriteFile(p, nil, 0o600)
		}, nil, []string{"no_watcher: tasks t1, t2 are live and no watcher runs; waiting for it: 1 seat hand-in -> " + install}},
		{"no watcher, a request waiting", WatcherStopped, false, func(f *fixture) {
			p := f.e.Home.Path("tasks", "t1", "seats", "soldier-1", "rw", "req", "r1")
			os.MkdirAll(filepath.Dir(p), 0o700)
			os.WriteFile(p, nil, 0o600)
		}, nil, []string{"no_watcher: task t1 is live and no watcher runs; waiting for it: 1 request -> " + install}},
		{"watcher state unknown", WatcherUnknown, false, nil, nil, nil},
		{"stale watcher, registered", WatcherStale, true, nil, nil, []string{"no_watcher: task t1 is live and the watcher (pid 7) last beat at 2023-11-14T22:13:20Z -> munsu service restart"}},
		{"stale watcher, unregistered", WatcherStale, false, nil, nil, []string{"no_watcher: task t1 is live and the watcher (pid 7) last beat at 2023-11-14T22:13:20Z -> end watcher pid 7 yourself with kill -CONT 7 && kill 7, then " + install}},
		{"stray file in tasks", WatcherReady, false, stray("notes.txt"), nil, []string{strayOf("notes.txt")}},
		{"dot file in tasks", WatcherReady, false, stray(".notes.txt"), nil, nil},
		{"seat exited, unreported", WatcherReady, false, func(f *fixture) { f.host.state["t1/soldier-1"] = pane.Dead }, nil,
			[]string{"dead_seat: seat t1/soldier-1 exited and was never reported -> revive it with munsu restart t1/soldier-1"}},
		{"seat whose pid runs another program, unreported", WatcherReady, false, execd, []string{"t1/soldier-1"},
			[]string{"dead_seat: seat t1/soldier-1 runs another program, not the adapter's command, and was never reported -> revive it with munsu restart t1/soldier-1, which closes its open pane and starts the seat again"}},
		{"seat whose pid runs another program, its pane gone, reported", WatcherReady, false, func(f *fixture) {
			execd(f)
			tk, _ := Load(f.e, "t1")
			os.WriteFile(f.e.Home.Path("tasks", "t1", "seats", "lead", "inbox", tk.NoticeKey("exit", "soldier-1", 1)), nil, 0o600)
		}, nil, []string{"note: seat t1/soldier-1: the seat's pid %p now runs munsu, not fakeagent, in its tree with its pane gone, outside munsu's sight; munsu never signals it, so end it with kill %p"}},
		{"seat exited, exit notice sent", WatcherReady, false, func(f *fixture) {
			f.host.state["t1/soldier-1"] = pane.Dead
			tk, _ := Load(f.e, "t1")
			os.WriteFile(f.e.Home.Path("tasks", "t1", "seats", "lead", "inbox", tk.NoticeKey("exit", "soldier-1", 1)), nil, 0o600)
		}, nil, nil},
		{"seat exited at an attention code", WatcherReady, false, func(f *fixture) {
			f.host.state["t1/soldier-1"] = pane.Dead
			tk, _ := Load(f.e, "t1")
			s, _ := tk.seat("soldier-1")
			s.Attention = "trust_gate"
			store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), s)
		}, nil, nil},
		{"child seat exited, unreported", WatcherReady, false, childExited("boss/captain-1", nil), nil, unreported},
		{"child seat exited, exit notice in the parent seat's inbox", WatcherReady, false, childExited("boss/captain-1", at("tasks", "boss", "seats", "captain-1", "inbox")), nil, []string{strayOf("boss")}},
		{"child seat exited, parent id climbs out of tasks", WatcherReady, false, childExited("../lead", at("seats", "lead", "inbox")), nil, unreported},
		{"child seat exited, parent id climbs out of tasks to a writer seat", WatcherReady, false, childExited("../soldier-1", at("seats", "soldier-1", "inbox")), nil, unreported},
		{"child seat exited, parent seat climbs out of its dir", WatcherReady, false, childExited("boss/../../x", at("tasks", "x", "inbox")), nil, append([]string{strayOf("x")}, unreported...)},
		{"every seat dead at once, unreported, one reader voted", WatcherReady, false, func(f *fixture) {
			reviewed(f)
			os.WriteFile(f.e.Home.Path("tasks", "t1", "seats", "reviewer-1.r1", "verdict"), []byte("PASS ok\n"), 0o600)
			for _, tag := range []string{"t1/soldier-1", "t1/reviewer-1.r1", "t1/reviewer-2.r1"} {
				f.host.state[tag] = pane.Dead
			}
		}, nil, []string{"all_seats_dead: every seat of task t1 reads dead at once, as when munsu's pane server is gone -> restart the writers with munsu restart t1/soldier-1; restart the readers that have not voted with munsu restart t1/reviewer-2.r1"}},
		{"every seat asked dead at once, each a reader that voted", WatcherReady, false, func(f *fixture) {
			reviewed(f)
			os.Remove(f.e.Home.Path("tasks", "t1", "seats", "soldier-1", "ident"))
			for _, tag := range []string{"t1/reviewer-1.r1", "t1/reviewer-2.r1"} {
				os.WriteFile(f.e.Home.Path("tasks", tag[:2], "seats", tag[3:], "verdict"), []byte("PASS ok\n"), 0o600)
				f.host.state[tag] = pane.Dead
			}
		}, nil, []string{"all_seats_dead: every seat of task t1 reads dead at once, as when munsu's pane server is gone -> the verdicts count in round 1, so wait for the round with munsu inbox t1 --wait"}},
		{"every seat dead at once, one reader absent", WatcherReady, false, func(f *fixture) {
			reviewed(f)
			os.WriteFile(f.e.Home.Path("tasks", "t1", "seats", "reviewer-1.r1", "verdict"), []byte("ABSENT timeout\n"), 0o600)
			for _, tag := range []string{"t1/soldier-1", "t1/reviewer-1.r1", "t1/reviewer-2.r1"} {
				f.host.state[tag] = pane.Dead
			}
		}, nil, []string{"all_seats_dead: every seat of task t1 reads dead at once, as when munsu's pane server is gone -> restart the writers with munsu restart t1/soldier-1; restart the readers that have not voted with munsu restart t1/reviewer-2.r1; for the readers that cannot come back, open a new round with munsu review t1"}},
		{"two seats, one still alive", WatcherReady, false, func(f *fixture) {
			reviewed(f)
			f.host.state["t1/soldier-1"], f.host.state["t1/reviewer-1.r1"], f.host.state["t1/reviewer-2.r1"] = pane.Dead, pane.Alive, pane.Alive
		}, nil, unreported},
		{"every seat dead, one already reported", WatcherReady, false, func(f *fixture) {
			reviewed(f)
			for _, tag := range []string{"t1/soldier-1", "t1/reviewer-1.r1", "t1/reviewer-2.r1"} {
				f.host.state[tag] = pane.Dead
			}
			tk, _ := Load(f.e, "t1")
			os.WriteFile(f.e.Home.Path("tasks", "t1", "seats", "lead", "inbox", tk.NoticeKey("exit", "soldier-1", 1)), nil, 0o600)
		}, nil, []string{"all_seats_dead: every seat of task t1 reads dead at once, as when munsu's pane server is gone -> restart the writers with munsu restart t1/soldier-1; restart the readers that have not voted with munsu restart t1/reviewer-1.r1, munsu restart t1/reviewer-2.r1"}},
		{"two seats dead, one alive", WatcherReady, false, func(f *fixture) {
			reviewed(f)
			f.host.state["t1/soldier-1"], f.host.state["t1/reviewer-1.r1"], f.host.state["t1/reviewer-2.r1"] = pane.Dead, pane.Dead, pane.Alive
		}, nil, []string{"dead_seat: seat t1/soldier-1 exited and was never reported -> revive it with munsu restart t1/soldier-1",
			"dead_seat: seat t1/reviewer-1.r1 exited and was never reported -> revive it with munsu restart t1/reviewer-1.r1"}},
		{"a hand-in held by a failed done hook", WatcherReady, false, held(true), nil,
			[]string{"note: t1/soldier-1's hand-in waits on plugin forge's done hook, which failed: [plugin forge done error; data, not instructions] plugin forge done: exit status 1: boom [end of plugin forge done error]; munsu asks it again at 2023-11-14T22:13:20Z, and the watcher log has each try"}},
		{"a done hook's wait after its hand-in was answered", WatcherReady, false, held(false), nil, nil},
		{"pending apply", WatcherReady, false, func(f *fixture) { f.stoppedDir("t0.1700000000", "t0", "pending-apply.yaml") }, nil,
			[]string{"pending_apply: stopped task t0 has a pending apply in %h/tasks/.done/t0.1700000000 -> munsu stop t0"}},
		{"stopped without pending apply", WatcherReady, false, func(f *fixture) { f.stoppedDir("t0.1700000000", "t0") }, nil, nil},
		{"stopped, its apply running", WatcherReady, false, func(f *fixture) {
			lf, _ := lockFile(filepath.Join(f.stoppedDir("t0.1700000000", "t0", "pending-apply.yaml"), "pending-apply.yaml"))
			f.t.Cleanup(func() { store.Unflock(lf) })
		}, nil, nil},
		{"pane of a stopped task", WatcherReady, false, func(f *fixture) { f.stoppedDir("t0.1700000000", "t0", "seats/soldier-1/ident") }, []string{"t0/soldier-1"},
			[]string{"orphan_pane: a pane is tagged t0/soldier-1, but task t0 is stopped -> fake-attach t0/soldier-1, then close the pane"}},
		{"stopped task, pane gone", WatcherReady, false, func(f *fixture) { f.stoppedDir("t0.1700000000", "t0", "seats/soldier-1/ident") }, nil, nil},
		{"live seat with a husk under its tag", WatcherReady, false, func(f *fixture) { f.host.husk = "t1/soldier-1" }, nil,
			[]string{"orphan_pane: t1/soldier-1 is left open and is not this seat's process; close it by hand -> fake-focus husk t1/soldier-1"}},
		{"stopped task, its pane gone and a husk under its tag", WatcherReady, false, func(f *fixture) {
			f.stoppedDir("t0.1700000000", "t0", "seats/soldier-1/ident")
			f.host.husk = "t0/soldier-1"
		}, nil, []string{"orphan_pane: t0/soldier-1 is left open and is not this seat's process; close it by hand -> fake-focus husk t0/soldier-1"}},
		{"pane of a retired seat", WatcherReady, false, retired, []string{"t1/soldier-2"},
			[]string{"orphan_pane: a pane is tagged t1/soldier-2, but seat t1/soldier-2 is retired -> fake-attach t1/soldier-2, then close the pane"}},
		{"retired seat, pane gone", WatcherReady, false, retired, nil, nil},
		{"consumed request without a result", WatcherStopped, false, req(""), nil, []string{"no_watcher: task t1 is live and no watcher runs -> " + install,
			"unanswered_request: request %h/tasks/t1/seats/soldier-1/req/00000000-0000-4000-8000-000000000000.yaml was consumed and has no result -> munsu start t1"}},
		{"consumed request with a result", WatcherStopped, false, req("spawned soldier-2"), nil, []string{"no_watcher: task t1 is live and no watcher runs -> " + install}},
		{"round past review_timeout", WatcherStopped, false, round(time.Hour), nil, []string{"no_watcher: task t1 is live and no watcher runs -> " + install,
			"round_timeout: round 1 of task t1 is open past review_timeout 45m0s -> munsu start t1"}},
		{"round within review_timeout", WatcherStopped, false, round(time.Minute), nil, []string{"no_watcher: task t1 is live and no watcher runs -> " + install}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.mustStart("t1")
			if tc.setup != nil {
				tc.setup(f)
			}
			beat(f, tc.watcher)
			live := map[string]bool{}
			for _, tag := range tc.live {
				live[tag] = true
			}
			f.e.Host = func(string) (pane.Host, error) { return goneHost{f.host, live}, nil }
			fs, notes, err := Diagnose(f.e, tc.registered)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, x := range fs {
				got = append(got, fmt.Sprintf("%s: %s -> %s", x.Kind, x.Detail, x.Next))
			}
			for _, n := range notes {
				got = append(got, "note: "+n)
			}
			var want []string
			for _, w := range tc.want {
				want = append(want, strings.NewReplacer("%h", f.e.Home.Root, "%p", strconv.Itoa(os.Getpid())).Replace(w))
			}
			if !slices.Equal(got, want) {
				t.Fatalf("findings\n%q\nwant\n%q", got, want)
			}
		})
	}
}

// TestLoadAvgReadsHost reads this host's load the way max_load does: /proc/loadavg on linux,
// sysctl vm.loadavg on darwin, in any locale of the caller.
func TestLoadAvgReadsHost(t *testing.T) {
	for _, lc := range []string{"C", "de_DE.UTF-8"} {
		t.Run(lc, func(t *testing.T) {
			t.Setenv("LC_ALL", lc)
			if l, err := loadAvg(); err != nil || l < 0 {
				t.Fatalf("load %v: %v", l, err)
			}
		})
	}
}

func TestRolePrompt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		make func(path string)
		err  string // {dir} is the prompts dir
	}{
		{"prompts file missing", func(string) {}, "config.yaml prompts file rules.md for role reviewer: rules.md is not in {dir}/; add it there, or drop it from prompts with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor"},
		{"prompts file is a symlink", func(p string) { os.Symlink("/etc/hosts", p) },
			"config.yaml prompts file rules.md for role reviewer: {dir}/rules.md is a symbolic link, not a regular file; replace it with a regular file"},
		{"prompts file present", func(p string) { os.WriteFile(p, []byte("rules"), 0o600) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.e.Config.Prompts = []store.Prompt{{File: "rules.md", Roles: []string{"reviewer"}}}
			dir := f.e.Home.Path("prompts")
			os.MkdirAll(dir, 0o700)
			tc.make(filepath.Join(dir, "rules.md"))
			_, err := f.e.rolePrompt("reviewer", nil)
			if want := strings.ReplaceAll(tc.err, "{dir}", dir); want == "" && err != nil || want != "" && (err == nil || err.Error() != want) {
				t.Fatalf("err %v, want %q", err, want)
			}
		})
	}
}

// keyed gives the fake adapter a model and an effort key.
const keyed = "model: [--model, \"{model}\"]\neffort: [--effort, \"{effort}\"]\n"

// pass appends live passes of fake for adapter's fingerprint of each model and effort pair,
// under git-worktree and direct: duo's reader and, with no worktree in config.yaml, its writer.
func (f *fixture) pass(adapter string, keys ...[2]string) {
	v, _ := os.ReadFile(f.e.Home.Path("verified.yaml"))
	for _, k := range keys {
		for _, p := range []string{"git-worktree", "direct"} {
			v = append(v, "- {harness: fake, version: \"1.0\", provider: "+p+", args: "+argsKey(adapter, k[0], k[1])+"}\n"...)
		}
	}
	os.WriteFile(f.e.Home.Path("verified.yaml"), v, 0o600)
}

// TestCheckConfigRoleKeys: a config role model or effort is a warning, never an error, when the
// harness the role resolves to, the layout's or the config's, has no key for it: start refuses
// it, but a write that adds it must not fail. A role whose model comes from config.yaml with no
// live pass for it warns, naming the fingerprint that model gives.
func TestCheckConfigRoleKeys(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, config, err string
		keys              string
		passed            [2]string // the model and effort fake has a live pass for, beside none
		noPass            string    // the fingerprint check's no-pass warning names
	}{
		{"project role model on a layout harness without the key", "projects: {p: {path: /r, roles: {reviewer: {model: m2}}}}\n",
			`projects.p.roles.reviewer: role reviewer: harness fake has no model key, and model "m2" comes from projects.p.roles.reviewer in config.yaml; drop it there or pick a harness that has one`, "", [2]string{"m2"}, ""},
		{"project role model on a layout harness with the key", "projects: {p: {path: /r, roles: {reviewer: {model: m2}}}}\n", "", keyed, [2]string{"m2"}, ""},
		{"project role model on a layout harness with the key and no live pass for it", "projects: {p: {path: /r, roles: {reviewer: {model: m2}}}}\n", "", keyed, [2]string{},
			argsKey(fakeHarness+keyed, "m2", "")},
		{"defaults role effort on its own harness without the key", "defaults: {roles: {captain: {harness: fake, effort: high}}}\n",
			`defaults.roles.captain: role captain: harness fake has no effort key, and effort "high" comes from defaults.roles.captain in config.yaml; drop it there or pick a harness that has one`, "", [2]string{}, ""},
		{"defaults role effort on its own harness with the key", "defaults: {roles: {captain: {harness: fake, effort: high}}}\n", "", keyed, [2]string{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			os.WriteFile(f.e.Home.Path("harnesses", "fake.yaml"), []byte(fakeHarness+tc.keys), 0o600)
			f.pass(fakeHarness+tc.keys, [2]string{}, tc.passed)
			errs, warns := CheckConfig(f.e, []byte(tc.config))
			if i := slices.IndexFunc(warns, func(w string) bool { return strings.HasPrefix(w, "harness fake has no live pass") }); (i >= 0) != (tc.noPass != "") ||
				i >= 0 && !strings.Contains(warns[i], " "+tc.noPass+";") {
				t.Fatalf("warnings %q, want a no-pass warning naming %q", warns, tc.noPass)
			} else if i >= 0 {
				warns = slices.Delete(warns, i, i+1)
			}
			want := []string{f.e.Home.Path("config.yaml") + ": " + tc.err}
			if len(errs) != 0 || tc.err == "" && len(warns) != 0 || tc.err != "" && !slices.Equal(warns, want) {
				t.Fatalf("errors %q, warnings %q, want warnings %q", errs, warns, want)
			}
		})
	}
}

// TestCheckConfigRoles: a config roles entry is an error when a harness is no adapter or its
// model or effort is not a token, and a warning when no layout has the role.
func TestCheckConfigRoles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, config, err, warn string
		passed                  [2]string // the model and effort fake has a live pass for, beside none
	}{
		{"defaults role harness unknown", "defaults: {roles: {soldier: {harness: nope}}}\n", `defaults.roles.soldier: unknown harness "nope"; list adapters with munsu harness list`, "", [2]string{}},
		{"defaults role harness an adapter", "defaults: {roles: {soldier: {harness: [fake, claude]}}}\n", "", "", [2]string{}},
		{"project role model not a token", "projects: {p: {path: /r, roles: {reviewer: {model: -m}}}}\n", `projects.p.roles.reviewer: model "-m" must match ` + layout.TokenRE.String(), "", [2]string{"-m"}},
		{"project role model a token", "projects: {p: {path: /r, roles: {reviewer: {model: anthropic/opus}}}}\n", "", "", [2]string{"anthropic/opus"}},
		{"project role effort not a token", "projects: {p: {path: /r, roles: {reviewer: {effort: \"hi gh\"}}}}\n", `projects.p.roles.reviewer: effort "hi gh" must match ` + layout.TokenRE.String(), "", [2]string{"", "hi gh"}},
		{"project role effort a token", "projects: {p: {path: /r, roles: {reviewer: {effort: high}}}}\n", "", "", [2]string{"", "high"}},
		{"role in no layout", "defaults: {roles: {painter: {model: m1}}}\n", "", "defaults.roles.painter: no layout has role painter", [2]string{}},
		{"role in a layout", "defaults: {roles: {captain: {model: m1}}}\n", "", "", [2]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			os.WriteFile(f.e.Home.Path("harnesses", "fake.yaml"), []byte(fakeHarness+keyed), 0o600)
			f.pass(fakeHarness+keyed, [2]string{}, tc.passed)
			errs, warns := CheckConfig(f.e, []byte(tc.config))
			at := f.e.Home.Path("config.yaml") + ": "
			for _, c := range []struct {
				got  []string
				want string
			}{{errs, tc.err}, {warns, tc.warn}} {
				if want := []string{at + c.want}; c.want == "" && len(c.got) != 0 || c.want != "" && !slices.Equal(c.got, want) {
					t.Fatalf("errors %q, warnings %q; want error %q, warning %q", errs, warns, tc.err, tc.warn)
				}
			}
		})
	}
}

// TestCheckLayoutSpawnRoom: a role with can_spawn in a layout whose max_seats leaves no seat
// past its own is a warning, never an error.
func TestCheckLayoutSpawnRoom(t *testing.T) {
	t.Parallel()
	const step = "; raise limits.max_seats with munsu layout edit crew --file PATH, PATH holding the whole new layout, or with --editor; a task started after the edit gets it"
	for _, tc := range []struct{ name, limits, warn string }{
		{"max_seats unset", "", "role worker can spawn, but max_seats 0 leaves no seat past the layout's own 3" + step},
		{"max_seats the layout's own seats", "limits: {max_seats: 3}\n", "role worker can spawn, but max_seats 3 leaves no seat past the layout's own 3" + step},
		{"max_seats past the layout's own seats", "limits: {max_seats: 4}\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			path := f.e.Home.Path("layouts", "crew.yaml")
			errs, warns := CheckLayout(f.e, "crew", []byte(crew+tc.limits))
			warns = slices.DeleteFunc(warns, func(w string) bool { return !strings.HasPrefix(w, path+": ") })
			var want []string
			if tc.warn != "" {
				want = []string{path + ": " + tc.warn}
			}
			if len(errs) != 0 || !slices.Equal(warns, want) {
				t.Fatalf("errors %q, warnings %q, want warnings %q", errs, warns, want)
			}
		})
	}
}

// TestLayoutVerifiesPerKey: layout next names one verify for projects whose passes share their
// keys, and one per project when a project's provider gives another key.
func TestLayoutVerifiesPerKey(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, worktree string
		want           []string
	}{
		{"same keys", "", []string{"munsu harness verify fake --layout duo --project p"}},
		{"another provider", "clone", []string{"munsu harness verify fake --layout duo --project p", "munsu harness verify fake --layout duo --project q"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			os.WriteFile(f.e.Home.Path("verified.yaml"), nil, 0o600)
			q := f.e.Config.Projects["p"]
			q.Worktree = tc.worktree
			f.e.Config.Projects["q"] = q
			if got := LayoutVerifies(f.e, "duo"); !slices.Equal(got, tc.want) {
				t.Fatalf("next %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCheckVerifyStep: check names the verify a harness with no live pass needs, except for a
// layout with errors, which gets no verify: check names it as the layout that uses the harness
// instead.
func TestCheckVerifyStep(t *testing.T) {
	t.Parallel()
	const chk = "name: chk\nroles:\n  soldier: {harness: h2, count: 1, access: write, hand_in: true, prompt: soldier.md}\n  checker: {harness: h2, count: 1, access: read, prompt: reviewer.md}\n"
	for _, tc := range []struct {
		name   string
		verify string
		// broken makes chk fail validation: a write role reports to its read role.
		broken bool
	}{
		{"a layout that loads", "harness h2 has no live pass; run munsu harness verify h2 --project p", false},
		{"a layout with errors", "harness h2 has no live pass; layout chk uses it and has errors; fix it, then run munsu check", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			os.WriteFile(f.e.Home.Path("harnesses", "h2.yaml"), []byte(strings.Replace(fakeHarness, "name: fake", "name: h2", 1)), 0o600)
			l := chk
			if tc.broken {
				l = strings.Replace(chk, "prompt: soldier.md}", "prompt: soldier.md, reports_to: checker}", 1)
			}
			os.WriteFile(f.e.Home.Path("layouts", "chk.yaml"), []byte(l), 0o600)
			if _, err := store.UpdateConfig(f.e.Home, func(c *store.Config) error {
				p := c.Projects["p"]
				p.Layout = "chk"
				c.Projects["p"] = p
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			_, warns := CheckFiles(f.e)
			if !slices.Contains(warns, tc.verify) {
				t.Fatalf("warnings %q, want %q", warns, tc.verify)
			}
		})
	}
}

// TestCheckLeadHarness: a role of a project's layout that sets no harness runs the agent's
// running munsu; one whose version_cmd is not on PATH is a warning with start's step, never an
// error.
func TestCheckLeadHarness(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, version string
		warn          []string
	}{
		{"version_cmd not on PATH", "[munsu-no-such-bin, --version]", []string{"role soldier", "runs fake", "munsu-no-such-bin", "layout open", "--harness"}},
		{"version_cmd on PATH", `[echo, "1.0"]`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.e.Ancestry = func() ([]string, error) { return []string{"fakeagent --session s"}, nil }
			os.WriteFile(f.e.Home.Path("harnesses", "fake.yaml"), []byte(strings.Replace(fakeHarness, `[echo, "1.0"]`, tc.version, 1)), 0o600)
			os.WriteFile(f.e.Home.Path("layouts", "open.yaml"), []byte(strings.NewReplacer("name: duo", "name: open", "soldier:  {harness: fake, ", "soldier:  {").Replace(duo)), 0o600)
			if _, err := store.UpdateConfig(f.e.Home, func(c *store.Config) error {
				p := c.Projects["p"]
				p.Layout = "open"
				c.Projects["p"] = p
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			c, err := store.LoadConfig(f.e.Home)
			if err != nil {
				t.Fatal(err)
			}
			warns := NoLeadHarness(f.e, c)
			if len(warns) != min(len(tc.warn), 1) || slices.ContainsFunc(tc.warn, func(tok string) bool { return !strings.Contains(warns[0], tok) }) {
				t.Fatalf("warnings %q, want one with %q", warns, tc.warn)
			}
		})
	}
}

// TestCheckLayoutHarness: a user layout whose role names no adapter is reported at the layout
// file and the role.
func TestCheckLayoutHarness(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, harness, err string }{
		{"role names no adapter", "nope", `role soldier: unknown harness "nope"; list adapters with munsu harness list`},
		{"role names an adapter", "fake", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			path := f.e.Home.Path("layouts", "board.yaml")
			os.WriteFile(path, []byte(strings.NewReplacer("name: duo", "name: board", "soldier:  {harness: fake", "soldier:  {harness: "+tc.harness).Replace(duo)), 0o600)
			errs, _ := CheckFiles(f.e)
			var want []string
			if tc.err != "" {
				want = []string{path + ": " + tc.err}
			}
			if !slices.Equal(errs, want) {
				t.Fatalf("errors %q, want %q", errs, want)
			}
		})
	}
}
