package task

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"go.yaml.in/yaml/v3"
)

// headlessSpent makes t1's readers headless under max_tokens 100, each with no run yet, as the
// watcher had not started one, and its usage collected: reviewer-1.r1's at tokens.
func headlessSpent(tokens int64) func(*fixture, *Task) {
	return func(f *fixture, tk *Task) {
		r := tk.Layout.Roles["reviewer"]
		r.Headless = true
		tk.Layout.Roles["reviewer"], tk.Layout.Limits.MaxTokens = r, 100
		ly, _ := yaml.Marshal(tk.Layout)
		errs := []error{os.WriteFile(tk.dir.LayoutYAML(), ly, 0o600), os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(fakeHarness+"headless: {args: [-p], format: claude-stream-json}\n"), 0o600)}
		for i, name := range []string{"reviewer-1.r1", "reviewer-2.r1"} {
			s, _ := tk.seat(name)
			s.Collected, s.Usage = s.Gen, &taskdir.Usage{InputTokens: tokens * int64(1-i), Runs: 1, CostIncomplete: 1}
			errs = append(errs, store.WriteYAML(tk.SeatDir(name).SeatYAML(), s), os.Remove(tk.SeatDir(name).Ident()))
		}
		if err := errors.Join(errs...); err != nil {
			f.t.Fatal(err)
		}
		nt, err := Load(f.e, tk.ID)
		if err != nil {
			f.t.Fatal(err)
		}
		*tk = *nt
	}
}

// leftRunning makes t1/soldier-1's process go on as another program until a seat spawns, its pane
// gone; from is added to its start time, as of a pid another process took.
func leftRunning(f *fixture, from time.Duration) {
	f.host.state["t1/soldier-1"], f.host.died["t1/soldier-1"] = proc.Dead, nil
	probe := f.e.Sys.probe
	f.e.Sys.probe = func(pid int) (proc.Ident, error) {
		id, err := probe(pid)
		if len(f.host.spawned) == 0 {
			id.Program, id.Start = "other", id.Start.Add(from)
		}
		return id, err
	}
}

func TestRestartRefusals(t *testing.T) {
	t.Parallel()
	pid := strconv.Itoa(os.Getpid())
	const plain = "name: plain\nversion_cmd: [echo, \"1.0\"]\ncommand: [fakeagent]\nsession_new: [--session, \"{session}\"]\nprompt_arg: [\"{prompt}\"]\n"
	for _, tc := range []struct {
		name, seat, harness string
		setup               func(f *fixture, tk *Task)
		err                 string
	}{
		{"harness outside the role's list", "soldier-1", "pi", nil, "harness pi is not in role soldier's list [fake plain]; pick one of them"},
		{"harness in the role's list", "soldier-1", "plain", nil, ""},
		{"harness outside a role that runs one", "soldier-1", "pi", func(f *fixture, tk *Task) {
			r := tk.Layout.Roles["soldier"]
			r.Harness = []string{"fake"}
			tk.Layout.Roles["soldier"] = r
			ly, _ := yaml.Marshal(tk.Layout)
			os.WriteFile(tk.dir.LayoutYAML(), ly, 0o600)
		}, "on fake alone, the harness its layout or its start gave it, and a task keeps its layout; to switch, list both in role soldier's harness with munsu layout"},
		{"non-isolate harness for a reader", "reviewer-1.r1", "plain", nil, "harness plain cannot isolate, which read seat reviewer-1.r1 needs; pick an isolate harness from ["},
		{"isolate harness for a reader", "reviewer-1.r1", "fake", nil, ""},
		{"non-isolate harness for a headless writer", "soldier-1", "plain", func(f *fixture, tk *Task) {
			r := tk.Layout.Roles["soldier"]
			r.Headless = true
			tk.Layout.Roles["soldier"] = r
			ly, _ := yaml.Marshal(tk.Layout)
			os.WriteFile(tk.dir.LayoutYAML(), ly, 0o600)
		}, "harness plain cannot isolate, which headless writer soldier-1 needs; pick an isolate harness from ["},
		{"isolate harness for a headless writer", "soldier-1", "fake", func(f *fixture, tk *Task) {
			r := tk.Layout.Roles["soldier"]
			r.Headless = true
			tk.Layout.Roles["soldier"] = r
			ly, _ := yaml.Marshal(tk.Layout)
			os.WriteFile(tk.dir.LayoutYAML(), ly, 0o600)
			os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(fakeHarness+"headless: {args: [-p], format: claude-stream-json}\n"), 0o600)
			os.Remove(tk.SeatDir("soldier-1").Ident())
		}, ""},
		{"harness that cannot be read for a reader", "reviewer-1.r1", "plain", func(f *fixture, tk *Task) {
			os.Chmod(f.e.Home.Harnesses("plain.yaml"), 0)
		}, "plain.yaml: permission denied"},
		{"reader of an ended round", "reviewer-1.r1", "", func(f *fixture, tk *Task) { Review(context.Background(), f.e, "t1", "") }, "reader reviewer-1.r1 belongs to an ended round; open a new round with munsu review t1"},
		{"reader of the open round", "reviewer-1.r2", "", func(f *fixture, tk *Task) { Review(context.Background(), f.e, "t1", "") }, ""},
		{"reader of a council's ended round", "advisor-1.r1", "", func(f *fixture, tk *Task) {
			Stop(context.Background(), f.e, "t1", StopOpts{Discard: true})
			os.WriteFile(f.e.Home.Layouts("board.yaml"), []byte(board), 0o600)
			f.e.Config.Projects["p"] = config.Project{Path: f.primary}
			c, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: "which way?", Project: "p", Layout: "board"})
			if err != nil {
				f.t.Fatal(err)
			}
			conclude(f.t, f, c)
			*tk = *c
		}, "reader advisor-1.r1 belongs to an ended round; a council ends once the lead has read its notice: run munsu inbox t1, or end it now with munsu stop t1"},
		{"reader that said BLOCKED", "reviewer-1.r1", "", func(f *fixture, tk *Task) {
			tk.SeatDir("reviewer-1.r1").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictBlocked})
		}, "reader reviewer-1.r1 is absent, and absence is final; open a new round with munsu review t1"},
		{"reader marked absent", "reviewer-1.r1", "", func(f *fixture, tk *Task) {
			tk.SeatDir("reviewer-1.r1").WriteMark(taskdir.Absent("timeout"))
		}, "is absent, and absence is final; open a new round with munsu review t1"},
		{"reader at attention", "reviewer-1.r1", "", func(f *fixture, tk *Task) {
			s, _ := tk.seat("reviewer-1.r1")
			s.Attention = "trust_gate"
			store.WriteYAML(tk.SeatDir("reviewer-1.r1").SeatYAML(), s)
		}, "is absent, and absence is final; open a new round with munsu review t1"},
		{"reader that voted", "reviewer-1.r1", "", func(f *fixture, tk *Task) {
			tk.SeatDir("reviewer-1.r1").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictPass})
		}, ""},
		{"headless reader at its task's max_tokens", "reviewer-1.r1", "", headlessSpent(100), "task t1 has spent 100 of its max_tokens 100, so seat t1/reviewer-1.r1 does not restart"},
		{"headless reader under its task's max_tokens", "reviewer-1.r1", "", headlessSpent(99), ""},
		{"lead, even with a planted seat.yaml", "lead", "", func(f *fixture, tk *Task) {
			if err := os.WriteFile(tk.SeatDir("lead").SeatYAML(), []byte("role: lead\n"), 0o600); err != nil {
				f.t.Fatal(err)
			}
		},
			"t1/lead is not a spawned seat; list the seats with munsu ls t1"},
		{"writer index past the role's count", "soldier-99", "", nil, "t1/soldier-99 is not a spawned seat"},
		{"reader index past the role's count", "reviewer-99.r1", "", nil, "t1/reviewer-99.r1 is not a spawned seat"},
		{"reader that never spawned", "reviewer-2.r1", "", func(f *fixture, tk *Task) { os.Remove(tk.SeatDir("reviewer-2.r1").SeatYAML()) },
			"t1/reviewer-2.r1 is not a spawned seat"},
		{"reader that spawned", "reviewer-2.r1", "", nil, ""},
		{"seat state unknown", "soldier-1", "", func(f *fixture, tk *Task) { f.host.state["t1/soldier-1"] = proc.Unknown },
			"seat t1/soldier-1: identity unknown; nothing signalled or deleted"},
		{"seat dead", "soldier-1", "", func(f *fixture, tk *Task) { f.host.state["t1/soldier-1"] = proc.Dead }, ""},
		{"old process left running, its pane gone", "soldier-1", "", func(f *fixture, _ *Task) { leftRunning(f, 0) },
			"seat t1/soldier-1 is not started again: the seat's pid " + pid + " now runs other, not fakeagent, in its tree with its pane gone, outside munsu's sight; munsu never signals it; end it with kill " + pid + ", then try again"},
		{"old process running another program in its open pane", "soldier-1", "", func(f *fixture, _ *Task) { leftRunning(f, 0); delete(f.host.died, "t1/soldier-1") }, ""},
		{"old process still the agent, its pane gone", "soldier-1", "", func(f *fixture, _ *Task) {
			f.host.state["t1/soldier-1"], f.host.died["t1/soldier-1"] = proc.Dead, nil
		}, ""},
		{"old pid another process's, its pane gone", "soldier-1", "", func(f *fixture, _ *Task) { leftRunning(f, time.Hour) }, ""},
		{"resume with no session file", "soldier-1", "", withSessionDir("fake", ""), "no session file to resume; start it fresh with munsu restart t1/soldier-1 --fresh"},
		{"resume with a session file", "soldier-1", "", withSessionDir("fake", "s.jsonl"), ""},
		{"seat with no session to resume, no session file", "soldier-1", "", func(f *fixture, tk *Task) {
			withSessionDir("fake", "")(f, tk)
			s, _ := tk.seat("soldier-1")
			s.Session = ""
			store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), s)
		}, ""},
		{"seat that never ran, no session file", "soldier-1", "", func(f *fixture, tk *Task) {
			withSessionDir("fake", "")(f, tk)
			os.Remove(tk.SeatDir("soldier-1").Ident())
			f.host.state["t1/soldier-1"] = proc.Dead
		}, ""},
		{"resume on --harness with no session file", "soldier-1", "plain", withSessionDir("plain", ""), "no session file to resume; start it fresh with munsu restart t1/soldier-1 --fresh"},
		{"resume on --harness with a session file", "soldier-1", "plain", withSessionDir("plain", "s.jsonl"), ""},
		{"resume on a harness that fails to expand", "soldier-1", "", func(f *fixture, tk *Task) {
			os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(fakeHarness+"session_dir: \"{cfg:x}\"\n"), 0o600)
		}, "harness fake: {cfg:x}: unknown placeholder"},
		{"dynamic seat whose spawn never finished", "soldier-2", "", func(f *fixture, tk *Task) { f.halfSpawn("soldier-2") },
			"t1/soldier-2 never finished spawning; resume it with munsu start t1"},
		{"dynamic seat whose first spawn failed at the tree", "worker-2", "", func(f *fixture, tk *Task) {
			r := tk.Layout.Roles["soldier"]
			r.HandIn, r.Harness = false, []string{"fake"}
			tk.Layout.Roles["worker"], tk.Layout.Limits = r, layout.Limits{MaxSeats: 9, MaxDepth: 1}
			ly, _ := yaml.Marshal(tk.Layout)
			os.WriteFile(tk.dir.LayoutYAML(), ly, 0o600)
			held := filepath.Join(f.t.TempDir(), "held")
			git(f.t, f.primary, "worktree", "add", "-q", "-b", "munsu/t1-worker-2", held)
			if _, err := Spawn(context.Background(), f.e, "t1", "worker", "", "lead", ""); err == nil || !strings.Contains(err.Error(), "branch munsu/t1-worker-2 is checked out in the worktree") {
				f.t.Fatalf("worker-2 spawned onto a branch another worktree holds: %v", err)
			}
			git(f.t, f.primary, "worktree", "remove", held)
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			os.WriteFile(f.e.Home.Harnesses("plain.yaml"), []byte(plain), 0o600)
			tk := f.mustStart("t1")
			for _, name := range []string{"soldier", "reviewer"} {
				r := tk.Layout.Roles[name]
				r.Harness = append(r.Harness, "plain")
				tk.Layout.Roles[name] = r
			}
			ly, _ := yaml.Marshal(tk.Layout)
			os.WriteFile(tk.dir.LayoutYAML(), ly, 0o600)
			f.work(tk)
			if _, _, err := Review(context.Background(), f.e, "t1", ""); err != nil {
				t.Fatal(err)
			}
			if tc.setup != nil {
				tc.setup(f, tk)
			}
			// A start of the live task holds to the same rule.
			if strings.HasPrefix(tc.name, "old process left running") {
				f.host.spawned, f.host.killed = nil, nil
				got, err := Start(context.Background(), f.e, StartOpts{ID: "t1"})
				want(t, err, tc.err)
				if i := slices.IndexFunc(got.Resumed, func(r SeatResume) bool { return r.Seat == tc.seat }); len(f.host.killed)+len(f.host.spawned) != 0 || got.Resumed[i].Outcome != "failed" {
					t.Fatalf("start killed %v spawned %v, resumed %+v", f.host.killed, f.host.spawned, got.Resumed)
				}
			}
			before, _ := tk.seat(tc.seat)
			yb, _ := os.ReadFile(tk.SeatDir(tc.seat).SeatYAML())
			_, ierr := os.Lstat(tk.SeatDir(tc.seat).Ident())
			st := f.host.state["t1/"+tc.seat]
			ran := st != proc.Unknown && (ierr == nil || st == proc.Dead)
			f.host.spawned, f.host.killed = nil, nil
			err := Restart(context.Background(), f.e, "t1", tc.seat, false, tc.harness, "")
			want(t, err, tc.err)
			if tc.err != "" {
				ya, _ := os.ReadFile(tk.SeatDir(tc.seat).SeatYAML())
				if len(f.host.killed)+len(f.host.spawned) != 0 || !bytes.Equal(ya, yb) {
					t.Fatalf("refusal killed %v spawned %v, seat.yaml %q -> %q", f.host.killed, f.host.spawned, yb, ya)
				}
				if strings.Contains(err.Error(), "--fresh") != errors.Is(err, harness.ErrNoSession) {
					t.Fatalf("fresh advice on %v", err)
				}
				if strings.Contains(err.Error(), "munsu review") != strings.Contains(tc.err, "munsu review") {
					t.Fatalf("review advice on %v", err)
				}
				return
			}
			s, _ := tk.seat(tc.seat)
			// A headless seat has no pane to close or spawn: the watcher starts its next run.
			if tk.Headless(tc.seat) {
				if len(f.host.killed)+len(f.host.spawned) != 0 || s.Gen != before.Gen+1 || (before.Usage != nil && (s.Usage == nil || s.Usage.InputTokens != before.Usage.InputTokens)) {
					t.Fatalf("headless restart killed %v spawned %v, seat %+v", f.host.killed, f.host.spawned, s)
				}
				return
			}
			if ran != slices.Equal(f.host.killed, []string{"t1/" + tc.seat}) {
				t.Fatalf("ran %v, killed %v", ran, f.host.killed)
			}
			if !slices.Equal(f.host.spawned, []string{"t1/" + tc.seat}) || s.Gen != before.Gen+1 || s.Harness != cmp.Or(tc.harness, before.Harness, "fake") {
				t.Fatalf("restart spawned %v, seat %+v", f.host.spawned, s)
			}
		})
	}
}

func TestRestartSession(t *testing.T) {
	t.Parallel()
	// failed: a restart before this one failed once it deleted the ident.
	for _, c := range []struct{ fresh, failed bool }{{false, false}, {true, false}, {false, true}} {
		fresh := c.fresh
		f := newFixture(t)
		tk := f.mustStart("t1")
		// A resume needs the session file; --fresh never looks for one.
		file := "s.jsonl"
		if fresh {
			file = ""
		}
		withSessionDir("fake", file)(f, tk)
		w, _ := tk.seat("soldier-1")
		w.Attention, w.AttentionAt, w.AttentionHash = "trust_gate", time.Now(), "ab"
		noErr(t, store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), w))
		if c.failed {
			f.host.silent, f.e.Sys.identWait = true, 200*time.Millisecond
			if err := Restart(context.Background(), f.e, "t1", "soldier-1", false, "", ""); err == nil {
				t.Fatal("a restart whose seat never ran exec-seat did not fail")
			}
			f.host.silent, f.host.killed, f.e.Sys.identWait = false, nil, OS().identWait
		}
		noErr(t, Restart(context.Background(), f.e, "t1", "soldier-1", fresh, "", ""))
		s, _ := tk.seat("soldier-1")
		wantArgv := []string{"fakeagent", "--resume", w.Session, "--isolate", restartLine}
		if fresh {
			wantArgv = []string{"fakeagent", "--session", s.Session, "--isolate", restartLine}
		}
		if x := f.execs["soldier-1"]; !slices.Equal(x.argv, wantArgv) || s.Attention != "" || !s.AttentionAt.IsZero() || s.AttentionHash != "" || fresh == (s.Session == w.Session) ||
			!c.failed && !slices.Equal(f.host.killed, []string{"t1/soldier-1"}) {
			t.Fatalf("%+v: argv %q seat %+v killed %v", c, x.argv, s, f.host.killed)
		}
	}
}
