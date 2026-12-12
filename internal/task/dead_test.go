package task

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

func TestDeadStep(t *testing.T) {
	t.Parallel()
	scout := "name: board\nroles:\n  scout: {harness: fake, count: 1, access: read, prompt: reviewer.md}\n"
	reviewed := func(f *fixture, tk *Task) {
		if rs, _ := tk.dir.Rounds(); len(rs) == 0 {
			f.work(tk)
		}
		Review(context.Background(), f.e, "t1", "")
	}
	verdict := func(seat string, m taskdir.Mark) func(*fixture, *Task) {
		return func(f *fixture, tk *Task) {
			reviewed(f, tk)
			tk.SeatDir(seat).WriteMark(m)
		}
	}
	gone := func(f *fixture, _ *Task) { f.host.died["t1/soldier-1"] = nil }
	// goneKept: the watcher kept that the seat's pid ran another program; the pid then ended
	// with its pane.
	goneKept := func(f *fixture, tk *Task) {
		gone(f, tk)
		tk.SeatDir("soldier-1").KeepExit(1, taskdir.RunsOther)
	}
	fitted := strings.Replace(crew, "name: crew", "name: board", 1) + "limits: {max_seats: 4, max_depth: 1}\n"
	for _, tc := range []struct {
		name, layout, seat string
		// runs: the seat's pid still runs, as another program.
		runs    bool
		setup   func(f *fixture, tk *Task)
		want    string
		revives bool
	}{
		{"a writer", "", "soldier-1", false, nil, "revive it with munsu restart t1/soldier-1", true},
		{"a writer whose pid runs another program", "", "soldier-1", true, nil, "revive it with munsu restart t1/soldier-1, which closes its open pane and starts the seat again", true},
		{"a writer whose pid runs another program, its pane gone", "", "soldier-1", true, gone, "the seat's pid PID now runs munsu, not fakeagent, in its tree with its pane gone, outside munsu's sight; munsu never signals it, so end it with kill PID, then revive it with munsu restart t1/soldier-1", true},
		{"a writer whose pid runs another program, why it stopped unreadable", "", "soldier-1", true, func(f *fixture, tk *Task) {
			os.Mkdir(tk.SeatDir("soldier-1").Exit(), 0o700)
		}, "revive it with munsu restart t1/soldier-1", true},
		{"a writer whose pid runs another program, its pane gone, why it stopped unreadable", "", "soldier-1", true, func(f *fixture, tk *Task) {
			gone(f, tk)
			os.Mkdir(tk.SeatDir("soldier-1").Exit(), 0o700)
		}, "revive it with munsu restart t1/soldier-1", true},
		{"a writer whose pid ran another program, gone with its pane", "", "soldier-1", false, goneKept, "revive it with munsu restart t1/soldier-1", true},
		{"a reader of the open round", "", "reviewer-1.r2", false, func(f *fixture, tk *Task) { reviewed(f, tk); reviewed(f, tk) }, "revive it with munsu restart t1/reviewer-1.r2", true},
		{"a reader of the open round that voted", "", "reviewer-1.r1", false, verdict("reviewer-1.r1", taskdir.Mark{Verdict: taskdir.VerdictPass, Rest: "ok"}), "its verdict counts in round 1, so wait for the round with munsu inbox t1 --wait, or revive it with munsu restart t1/reviewer-1.r1 if you need it again", true},
		{"a reader of an ended round, with a hand-in seat", "", "reviewer-1.r1", false, func(f *fixture, tk *Task) { reviewed(f, tk); reviewed(f, tk) }, "open a new round with munsu review t1", false},
		{"a reader of an ended round, readers only", scout, "scout-1.r1", false, func(f *fixture, tk *Task) { f.round(tk, tk.BaseSha, "PASS") }, "end the task with munsu stop t1", false},
		{"an absent council advisor", board, "advisor-1.r1", false, func(f *fixture, tk *Task) {
			tk.SeatDir("advisor-1.r1").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictBlocked})
		}, "council t1's round 1 is open and waits for advisor-2.r1; wait for its notice with munsu inbox t1 --wait, or end it now with munsu stop t1, which ends it with no conclusion", false},
		{"a seat the layout lacks", "", "soldier-99", false, nil, "list the seats with munsu ls t1", false},
		{"a retired dynamic seat when max_seats is full", fitted, "worker-2", false, func(f *fixture, tk *Task) {
			Spawn(context.Background(), f.e, "t1", "worker", "", "lead", "")
			Stop(context.Background(), f.e, "t1", StopOpts{Seat: "worker-2", Discard: true})
			Spawn(context.Background(), f.e, "t1", "worker", "", "lead", "")
		}, "4 seats fill max_seats 4; retire one with munsu stop t1 --seat worker-3, then revive it with munsu restart t1/worker-2", false},
		{"a retired dynamic seat when an unreadable seat fills max_seats", fitted, "worker-2", false, func(f *fixture, tk *Task) {
			Spawn(context.Background(), f.e, "t1", "worker", "", "lead", "")
			Stop(context.Background(), f.e, "t1", StopOpts{Seat: "worker-2", Discard: true})
			Spawn(context.Background(), f.e, "t1", "worker", "", "lead", "")
			os.WriteFile(tk.SeatDir("worker-3").SeatYAML(), []byte("{"), 0o600)
		}, "4 seats fill max_seats 4; munsu counts worker-3 of task t1 as live, since it cannot read their seat.yaml; raise limits.max_seats with munsu layout edit board --file PATH, PATH holding the whole new layout, or with --editor; a task started after the edit gets it", false},
		{"a retired dynamic seat when a slot is free", fitted, "worker-2", false, func(f *fixture, tk *Task) {
			Spawn(context.Background(), f.e, "t1", "worker", "", "lead", "")
			Stop(context.Background(), f.e, "t1", StopOpts{Seat: "worker-2", Discard: true})
		}, "revive it with munsu restart t1/worker-2", true},
		{"a seat.yaml that cannot be parsed", "", "soldier-1", false, func(f *fixture, tk *Task) {
			os.WriteFile(tk.SeatDir("soldier-1").SeatYAML(), []byte("{"), 0o600)
		}, "its state cannot be read (%v); check it with munsu ls t1/soldier-1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if tc.layout != "" {
				os.WriteFile(f.e.Home.Layouts("board.yaml"), []byte(tc.layout), 0o600)
			}
			var tk *Task
			if tc.layout == "" {
				tk = f.mustStart("t1")
			} else {
				var err error
				if tk, err = Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: "which way?", Project: "p", Layout: "board"}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.setup != nil {
				tc.setup(f, tk)
			}
			tk, _ = Load(f.e, "t1")
			want := tc.want
			if strings.Contains(want, "%v") {
				_, serr := tk.seat(tc.seat)
				want = fmt.Sprintf(want, serr)
			}
			want = strings.ReplaceAll(want, "PID", strconv.Itoa(os.Getpid()))
			// A seat that runs reads as munsu, another program than its own; the others exited.
			probe := f.e.Sys.probe
			f.e.Sys.probe = func(pid int) (proc.Ident, error) {
				if !tc.runs {
					return proc.Ident{}, proc.ErrNoProcess
				}
				id, err := probe(pid)
				id.Program = "munsu"
				return id, err
			}
			if got, revives := f.e.DeadStep(tk, tc.seat); got != want || revives != tc.revives {
				t.Errorf("DeadStep(%s) = %q, %v; want %q, %v", tc.seat, got, revives, want, tc.revives)
			}
			if nr := tk.NewRound(tc.seat); nr != (want == "open a new round with munsu review t1") {
				t.Errorf("NewRound(%s) = %v", tc.seat, nr)
			}
		})
	}
}
