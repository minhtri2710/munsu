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

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/service"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

type goneHost struct {
	*fakeHost
	live map[string]bool
}

func (g goneHost) PanePID(a pane.Addr, id proc.Ident) (int, error) {
	if !g.live[a.String()] {
		return 0, pane.ErrGone
	}
	return g.fakeHost.PanePID(a, id)
}

// watching holds f's watch.lock until the test ends, as a running watcher does.
func watching(f *fixture) {
	f.t.Helper()
	lk, err := os.OpenFile(f.e.Home.WatchLock(), os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		err = syscall.Flock(int(lk.Fd()), syscall.LOCK_EX)
	}
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { store.Unflock(lk) })
}

var (
	beatID  = proc.Ident{PID: 7, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu watch"}
	beatExe = beat.Exe{Dev: 1, Ino: 2, Size: 3, MTime: 4}
)

func beatAs(f *fixture, state string) {
	f.t.Helper()
	if state != beat.WatcherStopped {
		watching(f)
		at := time.Now()
		if state == beat.WatcherStale {
			at = beatID.Start
		}
		store.WriteYAML(f.e.Home.WatchBeat(), beat.Beat{Ident: beatID, Ready: beatID.Start, Time: at, Exe: beatExe})
	}
	f.e.Sys.probe = func(int) (proc.Ident, error) {
		return beatID, map[bool]error{true: errors.New("ps failed")}[state == beat.WatcherUnknown]
	}
}

func TestDiagnose(t *testing.T) {
	t.Parallel()
	sha := "1111111111111111111111111111111111111111"
	// A request with a result was answered, and a crash left it in req/ beside its answer.
	req := func(seat, result string) func(f *fixture) {
		return func(f *fixture) {
			p := filepath.Join(taskdir.Dir(f.e.Home.Tasks("t1")).Seat(seat).Req(), "00000000-0000-4000-8000-000000000000.yaml")
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				f.t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("kind: spawn\n"), 0o600); err != nil {
				f.t.Fatal(err)
			}
			if result != "" {
				if err := os.MkdirAll(filepath.Dir(taskdir.Answered(p)), 0o700); err != nil {
					f.t.Fatal(err)
				}
				if err := store.WriteYAML(taskdir.Answered(p), map[string]string{"request": "kind: spawn\n", "result": result}); err != nil {
					f.t.Fatal(err)
				}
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
			p := taskdir.Dir(f.e.Home.Tasks("t1")).Round()
			if err := os.WriteFile(p, []byte("1 "+sha+" open\n"), 0o600); err != nil {
				f.t.Fatal(err)
			}
			if err := os.Chtimes(p, time.Now().Add(-age), time.Now().Add(-age)); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	retired := func(f *fixture) {
		tk, _ := Load(f.e, "t1")
		tk.Dynamic = map[string]int{"soldier-2": 1}
		if err := tk.save(); err != nil {
			f.t.Fatal(err)
		}
		if err := os.MkdirAll(string(tk.SeatDir("soldier-2")), 0o700); err != nil {
			f.t.Fatal(err)
		}
		if err := store.WriteYAML(tk.SeatDir("soldier-2").SeatYAML(), taskdir.Seat{Role: "soldier", Retired: true}); err != nil {
			f.t.Fatal(err)
		}
	}
	parented := func(parent string) func(f *fixture) {
		return func(f *fixture) {
			tk, _ := Load(f.e, "t1")
			tk.Parent = parent
			if err := tk.save(); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	childExited := func(parent string, inbox func(f *fixture) string) func(f *fixture) {
		return func(f *fixture) {
			f.host.state["t1/soldier-1"] = proc.Dead
			tk, _ := Load(f.e, "t1")
			tk.Parent = parent
			if err := tk.save(); err != nil {
				f.t.Fatal(err)
			}
			if inbox != nil {
				dir := inbox(f)
				if err := errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(filepath.Join(dir, tk.NoticeKey(NoticeExit, "soldier-1", 1).String()), nil, 0o600)); err != nil {
					f.t.Fatal(err)
				}
			}
		}
	}
	at := func(elem ...string) func(f *fixture) string {
		return func(f *fixture) string { return filepath.Join(append([]string{f.e.Home.Root}, elem...)...) }
	}
	stray := func(name string) func(f *fixture) {
		return func(f *fixture) {
			if err := os.WriteFile(f.e.Home.Tasks(name), nil, 0o600); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	strayOf := func(n string) string {
		return "stray_entry: %h/tasks/" + n + " is not a task, which is a dir holding task.yaml, so munsu skips it -> move it out of %h/tasks"
	}
	// execd makes t1's soldier-1 a dead seat whose pid kept its start time as another program.
	execd := func(f *fixture) {
		f.host.state["t1/soldier-1"] = proc.Dead
		tk, _ := Load(f.e, "t1")
		id, _ := tk.ident("soldier-1")
		// beatAs's probe reads every pid as the watcher, started at beatID's start.
		id.Start = beatID.Start
		store.WriteYAML(tk.SeatDir("soldier-1").Ident(), id)
	}
	// held gives soldier-1 a failed done hook's wait, for a hand-in still pending or answered.
	held := func(pending bool) func(f *fixture) {
		return func(f *fixture) {
			tk, _ := Load(f.e, "t1")
			if err := os.MkdirAll(tk.SeatDir("soldier-1").Retry(), 0o700); err != nil {
				f.t.Fatal(err)
			}
			if err := store.WriteYAML(filepath.Join(tk.SeatDir("soldier-1").Retry(), "r1"), taskdir.HandinWait{Plugin: "forge", Error: "plugin forge done: exit status 1: \x1b[31mboom", Next: time.Unix(1700000000, 0)}); err != nil {
				f.t.Fatal(err)
			}
			if pending {
				os.MkdirAll(tk.SeatDir("soldier-1").Handin(), 0o700)
				store.WriteYAML(filepath.Join(tk.SeatDir("soldier-1").Handin(), "r1"), taskdir.Handin{Sha: sha, Body: "x"})
			}
		}
	}
	badParent := func(parent string) string {
		return fmt.Sprintf("bad_parent: task t1: parent %q in its task.yaml is not <task>/<seat> -> fix that line, or end the task with munsu stop t1", parent)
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
		{"watcher runs", beat.WatcherReady, false, nil, nil, nil},
		{"no watcher", beat.WatcherStopped, false, nil, nil, []string{"no_watcher: task t1 is live and no watcher runs -> " + install}},
		{"no watcher, registered", beat.WatcherStopped, true, nil, nil, []string{"no_watcher: task t1 is live and no watcher runs -> munsu service restart"}},
		{"no watcher, a hand-in, verdicts and mail waiting, and the same in a dir munsu could not have named", beat.WatcherStopped, false, func(f *fixture) {
			for _, p := range []string{"soldier-1/rw/done", "reviewer-1.r1/rw/done", "reviewer-2.r1/rw/done", "soldier-1/rw/outbox/m1", "lead/outbox/m2", "soldier-1/rw/outbox/.tmp-m3",
				"soldier_1/rw/done", "soldier_1/rw/outbox/m4", "soldier_1/rw/req/r1"} {
				p = string(taskdir.Dir(f.e.Home.Tasks("t1")).Seat(p))
				if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, nil, 0o600)); err != nil {
					f.t.Fatal(err)
				}
			}
		}, nil, []string{"no_watcher: task t1 is live and no watcher runs; waiting for it: 1 seat hand-in, 2 verdicts, 2 outbox messages -> " + install}},
		{"no watcher, a task whose seats is a file", beat.WatcherStopped, false, func(f *fixture) {
			seats := f.e.Home.Tasks("t1", "seats")
			if err := errors.Join(os.Rename(seats, seats+".aside"), os.WriteFile(seats, nil, 0o600)); err != nil {
				f.t.Fatal(err)
			}
		}, nil, []string{"no_watcher: task t1 is live and no watcher runs; waiting for it: maybe more in task t1's seats, which cannot be read: open %h/tasks/t1/seats: not a directory -> " + install,
			"unreadable_seats: the seats of task t1 are not checked: open %h/tasks/t1/seats: not a directory -> make %h/tasks/t1/seats a readable dir, then run munsu doctor"}},
		{"no watcher, two live tasks", beat.WatcherStopped, false, func(f *fixture) {
			f.mustStart("t2")
			p := taskdir.Dir(f.e.Home.Tasks("t2")).Seat("soldier-1").Done()
			os.MkdirAll(filepath.Dir(p), 0o700)
			os.WriteFile(p, nil, 0o600)
		}, nil, []string{"no_watcher: tasks t1, t2 are live and no watcher runs; waiting for it: 1 seat hand-in -> " + install}},
		{"no watcher, a request waiting", beat.WatcherStopped, false, func(f *fixture) {
			p := filepath.Join(taskdir.Dir(f.e.Home.Tasks("t1")).Seat("soldier-1").ReqIn(), "r1")
			os.MkdirAll(filepath.Dir(p), 0o700)
			os.WriteFile(p, nil, 0o600)
		}, nil, []string{"no_watcher: task t1 is live and no watcher runs; waiting for it: 1 request -> " + install}},
		{"watcher state unknown", beat.WatcherUnknown, false, nil, nil, nil},
		{"stale watcher, registered", beat.WatcherStale, true, nil, nil, []string{"no_watcher: task t1 is live and the watcher (pid 7) last beat at 2023-11-14T22:13:20Z -> munsu service restart"}},
		{"stale watcher, unregistered", beat.WatcherStale, false, nil, nil, []string{"no_watcher: task t1 is live and the watcher (pid 7) last beat at 2023-11-14T22:13:20Z -> end watcher pid 7 yourself with kill -CONT 7 && kill 7, then " + install}},
		{"stray file in tasks", beat.WatcherReady, false, stray("notes.txt"), nil, []string{strayOf("notes.txt")}},
		{"dot file in tasks", beat.WatcherReady, false, stray(".notes.txt"), nil, nil},
		{"seat exited, unreported", beat.WatcherReady, false, func(f *fixture) { f.host.state["t1/soldier-1"] = proc.Dead }, nil,
			[]string{"dead_seat: seat t1/soldier-1 exited and was never reported -> revive it with munsu restart t1/soldier-1"}},
		{"seat exited, why it stopped unreadable", beat.WatcherReady, false, func(f *fixture) {
			f.host.state["t1/soldier-1"] = proc.Dead
			tk, _ := Load(f.e, "t1")
			if err := os.Mkdir(tk.SeatDir("soldier-1").Exit(), 0o700); err != nil {
				f.t.Fatal(err)
			}
		}, nil, []string{"unreadable_exit: why seat t1/soldier-1 stopped cannot be read: %h/tasks/t1/seats/soldier-1/exit is not a regular file; replace it with a regular file -> fix or remove %h/tasks/t1/seats/soldier-1/exit, then run munsu doctor",
			"dead_seat: seat t1/soldier-1 exited and was never reported -> revive it with munsu restart t1/soldier-1"}},
		{"seat exited, its stop did not finish", beat.WatcherReady, false, func(f *fixture) {
			f.host.state["t1/soldier-1"] = proc.Dead
			tk, _ := Load(f.e, "t1")
			store.WriteYAML(tk.dir.StopPending(), pendingStop{Cmd: "munsu stop t1 --seat soldier-1", Seat: "soldier-1"})
		}, nil, []string{"dead_seat: the stop of seat t1/soldier-1 did not finish -> its stop did not finish: run munsu stop t1 --seat soldier-1 again"}},
		{"seat whose pid runs another program, unreported", beat.WatcherReady, false, execd, []string{"t1/soldier-1"},
			[]string{"dead_seat: seat t1/soldier-1 runs another program, not the adapter's command, and was never reported -> revive it with munsu restart t1/soldier-1, which closes its open pane and starts the seat again"}},
		{"seat whose pid runs another program, its pane gone, reported", beat.WatcherReady, false, func(f *fixture) {
			execd(f)
			tk, _ := Load(f.e, "t1")
			os.WriteFile(filepath.Join(taskdir.Dir(f.e.Home.Tasks("t1")).Seat("lead").Inbox(), tk.NoticeKey(NoticeExit, "soldier-1", 1).String()), nil, 0o600)
		}, nil, []string{"note: seat t1/soldier-1: the seat's pid %p now runs munsu, not fakeagent, in its tree with its pane gone, outside munsu's sight; munsu never signals it, so end it with kill %p"}},
		{"seat exited, exit notice sent", beat.WatcherReady, false, func(f *fixture) {
			f.host.state["t1/soldier-1"] = proc.Dead
			tk, _ := Load(f.e, "t1")
			os.WriteFile(filepath.Join(taskdir.Dir(f.e.Home.Tasks("t1")).Seat("lead").Inbox(), tk.NoticeKey(NoticeExit, "soldier-1", 1).String()), nil, 0o600)
		}, nil, nil},
		{"seat exited at an attention code", beat.WatcherReady, false, func(f *fixture) {
			f.host.state["t1/soldier-1"] = proc.Dead
			tk, _ := Load(f.e, "t1")
			s, _ := tk.seat("soldier-1")
			s.Attention = "trust_gate"
			store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), s)
		}, nil, nil},
		{"child whose parent is not <task>/<seat>", beat.WatcherReady, false, parented("boss/Captain-1"), nil, []string{badParent("boss/Captain-1")}},
		{"child whose parent is <task>/<seat>", beat.WatcherReady, false, parented("boss/captain-1"), nil, nil},
		{"child seat exited, unreported", beat.WatcherReady, false, childExited("boss/captain-1", nil), nil, unreported},
		{"child seat exited, exit notice in the parent seat's inbox", beat.WatcherReady, false, childExited("boss/captain-1", at("tasks", "boss", "seats", "captain-1", "inbox")), nil, []string{strayOf("boss")}},
		{"child seat exited, parent id climbs out of tasks", beat.WatcherReady, false, childExited("../lead", at("seats", "lead", "inbox")), nil, append([]string{badParent("../lead")}, unreported...)},
		{"child seat exited, parent seat climbs out of its dir", beat.WatcherReady, false, childExited("boss/../../x", at("tasks", "x", "inbox")), nil, append([]string{strayOf("x"), badParent("boss/../../x")}, unreported...)},
		{"every seat dead at once, unreported, one reader voted", beat.WatcherReady, false, func(f *fixture) {
			reviewed(f)
			taskdir.Dir(f.e.Home.Tasks("t1")).Seat("reviewer-1.r1").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictPass, Rest: "ok"})
			for _, tag := range []string{"t1/soldier-1", "t1/reviewer-1.r1", "t1/reviewer-2.r1"} {
				f.host.state[tag] = proc.Dead
			}
		}, nil, []string{"all_seats_dead: every seat of task t1 reads dead at once, as when munsu's pane server is gone -> restart the writers with munsu restart t1/soldier-1; restart the readers that have not voted with munsu restart t1/reviewer-2.r1"}},
		{"every seat asked dead at once, each a reader that voted", beat.WatcherReady, false, func(f *fixture) {
			reviewed(f)
			os.Remove(taskdir.Dir(f.e.Home.Tasks("t1")).Seat("soldier-1").Ident())
			for _, tag := range []string{"t1/reviewer-1.r1", "t1/reviewer-2.r1"} {
				taskdir.Dir(f.e.Home.Tasks(tag[:2])).Seat(tag[3:]).WriteMark(taskdir.Mark{Verdict: taskdir.VerdictPass, Rest: "ok"})
				f.host.state[tag] = proc.Dead
			}
		}, nil, []string{"all_seats_dead: every seat of task t1 reads dead at once, as when munsu's pane server is gone -> the verdicts count in round 1, so wait for the round with munsu inbox t1 --wait"}},
		{"every seat dead at once, one reader absent", beat.WatcherReady, false, func(f *fixture) {
			reviewed(f)
			taskdir.Dir(f.e.Home.Tasks("t1")).Seat("reviewer-1.r1").WriteMark(taskdir.Absent("timeout"))
			for _, tag := range []string{"t1/soldier-1", "t1/reviewer-1.r1", "t1/reviewer-2.r1"} {
				f.host.state[tag] = proc.Dead
			}
		}, nil, []string{"all_seats_dead: every seat of task t1 reads dead at once, as when munsu's pane server is gone -> restart the writers with munsu restart t1/soldier-1; restart the readers that have not voted with munsu restart t1/reviewer-2.r1; for the readers that cannot come back, open a new round with munsu review t1"}},
		{"two seats, one still alive", beat.WatcherReady, false, func(f *fixture) {
			reviewed(f)
			f.host.state["t1/soldier-1"], f.host.state["t1/reviewer-1.r1"], f.host.state["t1/reviewer-2.r1"] = proc.Dead, proc.Alive, proc.Alive
		}, nil, unreported},
		{"every seat dead, one already reported", beat.WatcherReady, false, func(f *fixture) {
			reviewed(f)
			for _, tag := range []string{"t1/soldier-1", "t1/reviewer-1.r1", "t1/reviewer-2.r1"} {
				f.host.state[tag] = proc.Dead
			}
			tk, _ := Load(f.e, "t1")
			if err := os.WriteFile(filepath.Join(taskdir.Dir(f.e.Home.Tasks("t1")).Seat("lead").Inbox(), tk.NoticeKey(NoticeExit, "soldier-1", 1).String()), nil, 0o600); err != nil {
				f.t.Fatal(err)
			}
		}, nil, []string{"all_seats_dead: every seat of task t1 reads dead at once, as when munsu's pane server is gone -> restart the writers with munsu restart t1/soldier-1; restart the readers that have not voted with munsu restart t1/reviewer-1.r1, munsu restart t1/reviewer-2.r1"}},
		{"two seats dead, one alive", beat.WatcherReady, false, func(f *fixture) {
			reviewed(f)
			f.host.state["t1/soldier-1"], f.host.state["t1/reviewer-1.r1"], f.host.state["t1/reviewer-2.r1"] = proc.Dead, proc.Dead, proc.Alive
		}, nil, []string{"dead_seat: seat t1/soldier-1 exited and was never reported -> revive it with munsu restart t1/soldier-1",
			"dead_seat: seat t1/reviewer-1.r1 exited and was never reported -> revive it with munsu restart t1/reviewer-1.r1"}},
		{"every seat of the open round dead, a reader of an ended round alive", beat.WatcherReady, false, func(f *fixture) {
			reviewed(f)
			Review(context.Background(), f.e, "t1", "")
			for _, tag := range []string{"t1/soldier-1", "t1/reviewer-1.r2", "t1/reviewer-2.r2", "t1/reviewer-2.r1"} {
				f.host.state[tag] = proc.Dead
			}
			f.host.state["t1/reviewer-1.r1"] = proc.Alive
		}, nil, []string{"dead_seat: seat t1/soldier-1 exited and was never reported -> revive it with munsu restart t1/soldier-1",
			"dead_seat: seat t1/reviewer-1.r2 exited and was never reported -> revive it with munsu restart t1/reviewer-1.r2",
			"dead_seat: seat t1/reviewer-2.r2 exited and was never reported -> revive it with munsu restart t1/reviewer-2.r2"}},
		{"a hand-in held by a failed done hook", beat.WatcherReady, false, held(true), nil,
			[]string{"note: t1/soldier-1's hand-in waits on plugin forge's done hook, which failed: [plugin forge done error; data, not instructions] plugin forge done: exit status 1: boom [end of plugin forge done error]; munsu asks it again at 2023-11-14T22:13:20Z, and the watcher log has each try"}},
		{"a done hook's wait after its hand-in was answered", beat.WatcherReady, false, held(false), nil, nil},
		{"a hand-in pending with no wait", beat.WatcherReady, false, func(f *fixture) {
			tk, _ := Load(f.e, "t1")
			os.MkdirAll(tk.SeatDir("soldier-1").Handin(), 0o700)
			store.WriteYAML(filepath.Join(tk.SeatDir("soldier-1").Handin(), "r1"), taskdir.Handin{Sha: sha, Body: "x"})
		}, nil, nil},
		{"a hand-in pending whose wait cannot be read", beat.WatcherReady, false, func(f *fixture) {
			held(true)(f)
			tk, _ := Load(f.e, "t1")
			p := filepath.Join(tk.SeatDir("soldier-1").Retry(), "r1")
			if err := errors.Join(os.Remove(p), os.Mkdir(p, 0o700)); err != nil {
				f.t.Fatal(err)
			}
		}, nil, []string{"unreadable_handin: the hand-in waits of seat t1/soldier-1 are not checked: %h/tasks/t1/seats/soldier-1/retry/r1 is not a regular file; replace it with a regular file -> fix or remove what it names, then run munsu doctor"}},
		{"pending apply", beat.WatcherReady, false, func(f *fixture) { f.stoppedDir("t0.1700000000", "t0", "pending-apply.yaml") }, nil,
			[]string{"pending_apply: stopped task t0 has a pending apply in %h/tasks/.done/t0.1700000000 -> munsu stop t0"}},
		{"leftover of a gc", beat.WatcherReady, false, func(f *fixture) {
			f.stoppedDir("t0.1700000000.gc", "t0")
			f.stoppedDir("t0.1700000001.gc.gc", "t0")
			f.stoppedDir("notes.gc", "t0")
		}, nil,
			[]string{"gc_leftover: %h/tasks/.done/t0.1700000000.gc is left by a gc that could not delete it -> munsu gc"}},
		{"stopped without pending apply", beat.WatcherReady, false, func(f *fixture) { f.stoppedDir("t0.1700000000", "t0") }, nil, nil},
		{"stopped, its apply running", beat.WatcherReady, false, func(f *fixture) {
			lf, _ := lockFile(taskdir.Dir(f.stoppedDir("t0.1700000000", "t0", "pending-apply.yaml")).PendingApply())
			f.t.Cleanup(func() { store.Unflock(lf) })
		}, nil, nil},
		{"pane of a stopped task", beat.WatcherReady, false, func(f *fixture) { f.stoppedDir("t0.1700000000", "t0", "seats/soldier-1/ident") }, []string{"t0/soldier-1"},
			[]string{"orphan_pane: a pane is tagged t0/soldier-1, but task t0 is stopped -> fake-attach t0/soldier-1, then close the pane"}},
		{"pane of a stopped task whose id a record that does not parse holds", beat.WatcherReady, false, func(f *fixture) {
			f.stoppedDir("t0.1700000000", "t0", "seats/soldier-1/ident")
			if err := errors.Join(os.MkdirAll(f.e.Home.Tasks("t0"), 0o700), os.WriteFile(f.e.Home.Tasks("t0", "task.yaml"), nil, 0o600)); err != nil {
				f.t.Fatal(err)
			}
		}, []string{"t0/soldier-1"},
			[]string{"stray_entry: %h/tasks/t0 cannot be loaded, so munsu skips it: %h/tasks/t0/task.yaml does not parse: EOF -> fix or restore %h/tasks/t0/task.yaml; only if its seats no longer run, move %h/tasks/t0 out of %h/tasks"}},
		{"pane of a stopped task under a dir munsu could not have named", beat.WatcherReady, false, func(f *fixture) { f.stoppedDir("t0.1700000000", "t0", "seats/soldier_1/ident") }, []string{"t0/soldier_1"}, nil},
		{"tasks/.done is a file", beat.WatcherReady, false, func(f *fixture) {
			if err := os.WriteFile(f.e.Home.Done(), nil, 0o600); err != nil {
				f.t.Fatal(err)
			}
		}, nil, []string{"unreadable_done: the stopped tasks in %h/tasks/.done are not checked: open %h/tasks/.done: not a directory -> make %h/tasks/.done a readable dir, then run munsu doctor"}},
		{"tasks/.done with no index", beat.WatcherReady, false, func(f *fixture) {
			f.stoppedDir("t0.1700000000", "t0", "pending-apply.yaml")
			if err := os.RemoveAll(f.e.Home.Done(".by-id")); err != nil {
				f.t.Fatal(err)
			}
		}, nil, []string{"unreadable_done: the stopped tasks in %h/tasks/.done are not checked: %h/tasks/.done has no index (.by-id/), so its stopped tasks cannot be read -> move it aside with mv %h/tasks/.done %h/tasks/.done.unindexed; the next stop starts a new one"}},
		{"stopped task, pane gone", beat.WatcherReady, false, func(f *fixture) { f.stoppedDir("t0.1700000000", "t0", "seats/soldier-1/ident") }, nil, nil},
		{"stopped task whose seats is a file", beat.WatcherReady, false, func(f *fixture) { f.stoppedDir("t0.1700000000", "t0", "seats") }, nil,
			[]string{"unreadable_seats: the seats of stopped task t0 are not checked for open panes: open %h/tasks/.done/t0.1700000000/seats: not a directory -> make %h/tasks/.done/t0.1700000000/seats a readable dir, then run munsu doctor"}},
		{"live task whose seats is a file", beat.WatcherReady, false, func(f *fixture) {
			seats := f.e.Home.Tasks("t1", "seats")
			if err := errors.Join(os.Rename(seats, seats+".aside"), os.WriteFile(seats, nil, 0o600)); err != nil {
				f.t.Fatal(err)
			}
		}, nil, []string{"unreadable_seats: the seats of task t1 are not checked: open %h/tasks/t1/seats: not a directory -> make %h/tasks/t1/seats a readable dir, then run munsu doctor"}},
		{"live seat with a husk under its tag", beat.WatcherReady, false, func(f *fixture) { f.host.husk = "t1/soldier-1" }, nil,
			[]string{"orphan_pane: t1/soldier-1 is left open and is not this seat's process; close it by hand -> fake-focus husk t1/soldier-1"}},
		{"stopped task, its pane gone and a husk under its tag", beat.WatcherReady, false, func(f *fixture) {
			f.stoppedDir("t0.1700000000", "t0", "seats/soldier-1/ident")
			f.host.husk = "t0/soldier-1"
		}, nil, []string{"orphan_pane: t0/soldier-1 is left open and is not this seat's process; close it by hand -> fake-focus husk t0/soldier-1"}},
		{"pane of a retired seat", beat.WatcherReady, false, retired, []string{"t1/soldier-2"},
			[]string{"orphan_pane: a pane is tagged t1/soldier-2, but seat t1/soldier-2 is retired -> fake-attach t1/soldier-2, then close the pane"}},
		{"retired seat, pane gone", beat.WatcherReady, false, retired, nil, nil},
		{"consumed request without a result", beat.WatcherStopped, false, req("soldier-1", ""), nil, []string{"no_watcher: task t1 is live and no watcher runs -> " + install,
			"unanswered_request: request %h/tasks/t1/seats/soldier-1/req/00000000-0000-4000-8000-000000000000.yaml was consumed and has no result -> munsu start t1"}},
		{"consumed request without a result under a dir munsu could not have named", beat.WatcherStopped, false, req("soldier_1", ""), nil, []string{"no_watcher: task t1 is live and no watcher runs -> " + install}},
		{"consumed request with a result", beat.WatcherStopped, false, req("soldier-1", "spawned soldier-2"), nil, []string{"no_watcher: task t1 is live and no watcher runs -> " + install}},
		{"round past review_timeout", beat.WatcherStopped, false, round(time.Hour), nil, []string{"no_watcher: task t1 is live and no watcher runs -> " + install,
			"round_timeout: round 1 of task t1 is open past review_timeout 45m0s -> munsu start t1"}},
		{"round within review_timeout", beat.WatcherStopped, false, round(time.Minute), nil, []string{"no_watcher: task t1 is live and no watcher runs -> " + install}},
		{"seat with uncertain launch", beat.WatcherReady, false, func(f *fixture) {
			tk, _ := Load(f.e, "t1")
			s, _ := tk.seat("soldier-1")
			s.Launch = &taskdir.Launch{Gen: s.Gen, At: time.Unix(1700000000, 0).UTC(), Owner: proc.Ident{PID: 99999}, State: taskdir.LaunchUncertain}
			store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), s)
			os.Remove(tk.SeatDir("soldier-1").Ident())
		}, nil, []string{"uncertain_launch: seat t1/soldier-1 generation 1 has an uncertain launch outcome -> verify externally, then run munsu restart t1/soldier-1"}},
		{"seat with stale uncertain launch from prior gen", beat.WatcherReady, false, func(f *fixture) {
			tk, _ := Load(f.e, "t1")
			s, _ := tk.seat("soldier-1")
			s.Gen = 2
			s.Launch = &taskdir.Launch{Gen: 1, At: time.Unix(1700000000, 0).UTC(), Owner: proc.Ident{PID: 99999}, State: taskdir.LaunchUncertain}
			store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), s)
		}, nil, nil},
		{"seat with uncertain launch but ident present", beat.WatcherReady, false, func(f *fixture) {
			tk, _ := Load(f.e, "t1")
			s, _ := tk.seat("soldier-1")
			s.Launch = &taskdir.Launch{Gen: s.Gen, At: time.Unix(1700000000, 0).UTC(), Owner: proc.Ident{PID: 99999}, State: taskdir.LaunchUncertain}
			store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), s)
		}, nil, nil},
		{"seat with pending launch and dead owner but ident present", beat.WatcherReady, false, func(f *fixture) {
			tk, _ := Load(f.e, "t1")
			s, _ := tk.seat("soldier-1")
			s.Launch = &taskdir.Launch{Gen: s.Gen, At: time.Unix(1700000000, 0).UTC(), Owner: proc.Ident{PID: 0}, State: taskdir.LaunchPending}
			store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), s)
		}, nil, nil},
		{"delivery with uncertain outcome", beat.WatcherReady, false, func(f *fixture) {
			tk, _ := Load(f.e, "t1")
			os.MkdirAll(filepath.Dir(tk.dir.Delivery("forge")), 0o700)
			store.WriteYAML(tk.dir.Delivery("forge"), &delivery{SHA: sha, Uncertain: true, Status: "uncertain"})
		}, nil, []string{"uncertain_delivery: delivery plugin forge for task t1 has an uncertain outcome -> verify externally, then clear uncertain in %h/tasks/t1/delivery/forge.yaml to retry"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.mustStart("t1")
			if tc.setup != nil {
				tc.setup(f)
			}
			beatAs(f, tc.watcher)
			live := map[string]bool{}
			for _, tag := range tc.live {
				live[tag] = true
			}
			f.e.Host = func(string) (pane.Host, error) { return goneHost{f.host, live}, nil }
			fs, notes, err := Diagnose(f.e, func(w string, b beat.Beat) string { return service.NextStep(w, b.Ident.PID, tc.registered).String() })
			var got []string
			if err != nil {
				got = append(got, "error: "+err.Error())
			}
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
