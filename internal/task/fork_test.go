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
	"testing"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
)

const forkingHarness = fakeHarness + "session_store: claude\nsession_fork: [--fork-from, \"{source}\", --session, \"{session}\"]\n"

// forkRig is task t1 of layout duo, on a harness that forks, whose soldier has taken a turn and
// ended it.
func forkRig(t *testing.T, provider string) (*fixture, *Task) {
	f := newFixture(t)
	f.e.Config.Defaults.Worktree = provider
	noErr(t, os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(forkingHarness), 0o600))
	tk := f.mustStart("t1")
	converse(f, tk)
	says(f, tk, "soldier-1", "done")
	return f, tk
}

func seatOf(f *fixture, tk *Task, seat string) *taskdir.Seat {
	s, err := tk.seat(seat)
	noErr(f.t, err)
	return s
}

// converse writes the file the harness keeps of the soldier's conversation, as its first turn does.
func converse(f *fixture, tk *Task) {
	p := filepath.Join(filepath.Dir(f.e.Home.Root), ".claude", "projects", "-x", seatOf(f, tk, "soldier-1").Session+".jsonl")
	noErr(f.t, os.MkdirAll(filepath.Dir(p), 0o700))
	noErr(f.t, os.WriteFile(p, []byte("{}\n"), 0o600))
}

// says writes seat's hook state for its generation.
func says(f *fixture, tk *Task, seat, state string) {
	p := tk.SeatDir(seat).Busy()
	noErr(f.t, os.MkdirAll(filepath.Dir(p), 0o700))
	noErr(f.t, os.WriteFile(p, []byte("gen="+strconv.Itoa(seatOf(f, tk, seat).Gen)+" state="+state+"\n"), 0o600))
}

func TestFork(t *testing.T) {
	t.Parallel()
	for _, provider := range []string{worktree.GitWorktree, worktree.Clone} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			f, src := forkRig(t, provider)
			from := seatOf(f, src, "soldier-1")
			noErr(t, os.WriteFile(filepath.Join(from.Tree.Path, "b.txt"), []byte("b\n"), 0o644))
			git(t, from.Tree.Path, "add", "b.txt")
			git(t, from.Tree.Path, "commit", "-q", "-m", "b")
			tip := git(t, from.Tree.Path, "rev-parse", "HEAD")
			noErr(t, os.WriteFile(filepath.Join(from.Tree.Path, "c.txt"), []byte("c\n"), 0o644))
			src.Profile = "fast"
			noErr(t, src.save())
			// records is all the source holds that a fork must not change.
			records := func() string {
				out := git(t, from.Tree.Path, "status", "--porcelain") + git(t, from.Tree.Path, "rev-parse", "HEAD", "--abbrev-ref", "HEAD")
				for _, p := range []string{src.dir.TaskYAML(), src.SeatDir("soldier-1").SeatYAML(), src.dir.Brief()} {
					b, err := os.ReadFile(p)
					noErr(t, err)
					out += string(b)
				}
				return out
			}
			before := records()
			// The base branch moves on, and the fork still keeps the source's base commit.
			git(t, f.primary, "commit", "-q", "--allow-empty", "-m", "moved")

			got, err := Fork(context.Background(), f.e, ForkOpts{From: "t1/soldier-1", ID: "t2", DryRun: true})
			noErr(t, err)
			if _, serr := os.Lstat(f.e.Home.Tasks("t2")); got.Tip != tip || got.Uncommitted != 1 || !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("dry run %+v, t2 %v", got, serr)
			}
			f.warns = nil
			got, err = Fork(context.Background(), f.e, ForkOpts{From: "t1/soldier-1", ID: "t2"})
			noErr(t, err)
			tk := got.Task
			s := seatOf(f, tk, "soldier-1")
			// The branch starts at the source's tip, and the base stays the source's, so review
			// shows the commit it inherited.
			if head := git(t, s.Tree.Path, "rev-parse", "HEAD"); head != tip || tk.BaseSha != src.BaseSha || tk.BaseSha == tip || tk.BaseBranch != src.BaseBranch || tk.Profile != "fast" || s.Tree.Path == from.Tree.Path || s.Branch != seatBranch("t2", "soldier-1") {
				t.Fatalf("head %s, tip %s, base %s of %s, seat %+v", head, tip, tk.BaseSha, src.BaseSha, s)
			}
			if after := records(); after != before {
				t.Fatalf("the source changed:\n%s\nwas:\n%s", after, before)
			}
			b, err := os.ReadFile(tk.dir.Brief())
			noErr(t, err)
			if want, _ := os.ReadFile(src.dir.Brief()); string(b) != string(want) || !strings.Contains(strings.Join(f.warns, "\n"), "1 uncommitted file in the tree of t1/soldier-1 is not carried") {
				t.Fatalf("brief %q, warnings %q", b, f.warns)
			}

			// ran checks one launch of t2's soldier: the harness args, whether it forks, and its prompt.
			sessions := []string{from.Session}
			ran := func(session, state string, argv ...string) string {
				t.Helper()
				s = seatOf(f, tk, "soldier-1")
				got := f.execs["soldier-1"].argv
				want := append([]string{"fakeagent"}, argv...)
				for i, w := range want {
					want[i] = strings.ReplaceAll(w, "NEW", s.Session)
				}
				line := map[string]string{"--fork-from": forkLine, "--resume": restartLine, "--session": restartLine}[argv[0]]
				if prompt := got[len(got)-1]; !slices.Equal(got[:len(want)], want) || !strings.Contains(prompt, line) || s.Fork.Conversation != state {
					t.Fatalf("argv %q, want %q; fork %+v", got, want, s.Fork)
				}
				if session == "new" && slices.Contains(sessions, s.Session) {
					t.Fatalf("session %s was used before: %v", s.Session, sessions)
				}
				sessions = append(sessions, s.Session)
				return s.Session
			}
			ran("new", taskdir.ForkPending, "--fork-from", from.Session, "--session", "NEW")
			evs, err := tk.dir.ReadEvents(0)
			noErr(t, err)
			i := slices.IndexFunc(evs, func(ev taskdir.Event) bool { return ev.Kind == taskdir.EventSeatLaunched && ev.Seat == "soldier-1" })
			if i < 0 || evs[i].Policy.ForkedFrom != "t1/soldier-1" || !strings.Contains(evs[i].Detail, "forked from t1/soldier-1") {
				t.Fatalf("events %+v", evs)
			}

			// A copy the store does not hold was never made: the next launch forks again, with a
			// fresh id, never resuming the source's or the one that did not run.
			restart := func(fresh bool) {
				t.Helper()
				noErr(t, Restart(context.Background(), f.e, "t2", "soldier-1", fresh, "", ""))
			}
			restart(false)
			n := ran("new", taskdir.ForkPending, "--fork-from", from.Session, "--session", "NEW")
			converse(f, tk)
			in, err := Inspect(f.e, "t2/soldier-1", "")
			noErr(t, err)
			if in.Forked == nil || in.Forked.Task != "t1" || in.Forked.Tip != tip || in.Forked.Conversation != taskdir.ForkCopied {
				t.Fatalf("inspect %+v", in.Forked)
			}
			// Once it ran, restart and resume take it back, whatever the source does.
			says(f, src, "soldier-1", "busy")
			restart(false)
			if ran("", taskdir.ForkCopied, "--resume", "NEW") != n {
				t.Fatalf("resumed another conversation than %s", n)
			}
			restart(true)
			ran("new", taskdir.ForkCopied, "--session", "NEW")
		})
	}
}

// TestForkPending: what a launch of a copy not yet made refuses, and what drops it.
func TestForkPending(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(f *fixture, src, tk *Task)
		fresh bool
		harn  string
		err   string
		argv  string
	}{
		{"source in a turn", func(f *fixture, src, _ *Task) { says(f, src, "soldier-1", "busy") }, false, "", "is in a turn", ""},
		{"source in a turn, --fresh", func(f *fixture, src, _ *Task) { says(f, src, "soldier-1", "busy") }, true, "", "", "--session"},
		{"source between turns", nil, false, "", "", "--fork-from"},
		{"source conversation gone", func(f *fixture, _, _ *Task) {
			noErr(f.t, os.RemoveAll(filepath.Join(filepath.Dir(f.e.Home.Root), ".claude")))
		}, false, "", "no conversation of t1/soldier-1 has run", ""},
		{"source task stopped, its conversation kept", func(f *fixture, src, _ *Task) {
			noErr(f.t, os.RemoveAll(string(src.dir)))
		}, false, "", "", "--fork-from"},
		{"adapter lost session_fork", func(f *fixture, _, _ *Task) {
			noErr(f.t, os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(fakeHarness+"session_store: claude\n"), 0o600))
		}, false, "", "has no session_fork now", ""},
		{"a switch to another harness", func(f *fixture, src, tk *Task) {
			noErr(f.t, os.WriteFile(f.e.Home.Harnesses("plain.yaml"), []byte("name: plain"+"\nversion_cmd: [echo, '1.0']\ncommand: [fakeagent]\nsession_new: [--plain, '{session}']\n"), 0o600))
			noErr(f.t, os.WriteFile(tk.dir.LayoutYAML(), []byte(strings.Replace(duo, "harness: fake, count: 1, access: write", "harness: [fake, plain], count: 1, access: write", 1)), 0o600))
			says(f, src, "soldier-1", "busy")
		}, false, "plain", "", "--plain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, src := forkRig(t, worktree.GitWorktree)
			got, err := Fork(context.Background(), f.e, ForkOpts{From: "t1/soldier-1", ID: "t2"})
			noErr(t, err)
			if tc.setup != nil {
				tc.setup(f, src, got.Task)
			}
			delete(f.execs, "soldier-1")
			want(t, Restart(context.Background(), f.e, "t2", "soldier-1", tc.fresh, tc.harn, ""), tc.err)
			argv := f.execs["soldier-1"].argv
			if tc.argv == "" && argv != nil || tc.argv != "" && (len(argv) < 2 || argv[1] != tc.argv) {
				t.Fatalf("argv %q, want %q", argv, tc.argv)
			}
		})
	}
}

func TestForkRefusals(t *testing.T) {
	t.Parallel()
	state := func(s string) func(*fixture, *Task, *ForkOpts) {
		return func(f *fixture, tk *Task, _ *ForkOpts) { says(f, tk, "soldier-1", s) }
	}
	role := func(edit string) func(*fixture, *Task, *ForkOpts) {
		return func(f *fixture, tk *Task, _ *ForkOpts) {
			noErr(f.t, os.WriteFile(tk.dir.LayoutYAML(), []byte(strings.Replace(duo, "access: write", edit, 1)), 0o600))
		}
	}
	record := func(edit func(*taskdir.Seat)) func(*fixture, *Task, *ForkOpts) {
		return func(f *fixture, tk *Task, _ *ForkOpts) {
			s := seatOf(f, tk, "soldier-1")
			edit(s)
			noErr(f.t, tk.dir.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), s))
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(f *fixture, tk *Task, o *ForkOpts)
		err   string
	}{
		{"a turn that ended", nil, ""},
		{"a seat asks", func(f *fixture, _ *Task, _ *ForkOpts) { f.e.Seat, f.e.Task = "soldier-1", "t1" }, "only the lead forks a seat"},
		{"an empty brief", func(_ *fixture, _ *Task, o *ForkOpts) { o.Brief, o.BriefGiven = " ", true }, "the brief for task t2 is empty"},
		{"a brief", func(_ *fixture, _ *Task, o *ForkOpts) { o.Brief, o.BriefGiven = "other", true }, ""},
		{"the source's own id", func(_ *fixture, _ *Task, o *ForkOpts) { o.ID = "t1" }, "task t1 exists"},
		{"a stale run", func(_ *fixture, _ *Task, o *ForkOpts) { o.Pin = Pin{UUID: "old"} }, "not run old"},
		{"a stale generation", func(_ *fixture, tk *Task, o *ForkOpts) { o.Pin = Pin{UUID: tk.UUID, Gen: 9} }, "is at generation 1 now, not 9"},
		{"the current generation", func(_ *fixture, tk *Task, o *ForkOpts) { o.Pin = Pin{UUID: tk.UUID, Gen: 1} }, ""},
		{"a stopped task", func(f *fixture, _ *Task, _ *ForkOpts) {
			_, err := Stop(context.Background(), f.e, "t1", StopOpts{Discard: true})
			noErr(f.t, err)
		}, "task t1 is stopped"},
		{"a task a formula gates", func(f *fixture, tk *Task, _ *ForkOpts) {
			tk.Workflow = "r1/build"
			noErr(f.t, tk.save())
		}, "formula run r1/build gates"},
		{"a reader", func(_ *fixture, _ *Task, o *ForkOpts) { o.From = "t1/reviewer-1.r1" }, "was never spawned"},
		{"a seat that writes nothing", role("access: none"), "writes no code"},
		{"a seat no new task starts with", func(f *fixture, tk *Task, o *ForkOpts) {
			s := seatOf(f, tk, "soldier-1")
			noErr(f.t, tk.dir.Mkdir(string(tk.SeatDir("soldier-2"))))
			noErr(f.t, tk.dir.WriteYAML(tk.SeatDir("soldier-2").SeatYAML(), s))
			o.From = "t1/soldier-2"
		}, "is not a seat a new task of layout duo starts with"},
		{"a headless writer", role("access: write, headless: true"), "runs headless"},
		{"a writer in the primary", record(func(s *taskdir.Seat) { s.Provider = worktree.Direct }), "works in the primary checkout"},
		{"a harness with no session_fork", func(f *fixture, _ *Task, _ *ForkOpts) {
			noErr(f.t, os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(fakeHarness), 0o600))
		}, "has no session_fork"},
		{"a conversation that has not run", func(f *fixture, tk *Task, _ *ForkOpts) {
			record(func(s *taskdir.Seat) { s.Session = NewUUID() })(f, tk, nil)
		}, "no conversation of t1/soldier-1 has run"},
		{"a seat in a turn", state("busy"), "is in a turn"},
		{"a turn waiting on a person", state("input"), "waits for a person"},
		{"no hook state", func(f *fixture, tk *Task, _ *ForkOpts) { noErr(f.t, os.Remove(tk.SeatDir("soldier-1").Busy())) }, "has not said whether it is in a turn"},
		{"an idle seat", state("idle"), ""},
		{"a turn an error ended", state("failed"), ""},
		{"a busy state left by a process now gone", func(f *fixture, tk *Task, _ *ForkOpts) {
			says(f, tk, "soldier-1", "busy")
			f.host.state["t1/soldier-1"] = proc.Dead
		}, ""},
		{"a process of unknown state", func(f *fixture, _ *Task, _ *ForkOpts) { f.host.state["t1/soldier-1"] = proc.Unknown }, "its state unknown"},
		{"an uncertain launch", record(func(s *taskdir.Seat) { s.Launch = &taskdir.Launch{Gen: s.Gen, State: taskdir.LaunchUncertain} }), "launch that may be running"},
		{"a tree off its branch", func(f *fixture, tk *Task, _ *ForkOpts) {
			git(f.t, seatOf(f, tk, "soldier-1").Tree.Path, "checkout", "-q", "--detach")
		}, "is not on its branch"},
		{"a base branch that is gone", func(f *fixture, _ *Task, _ *ForkOpts) {
			git(f.t, f.primary, "checkout", "-q", "-b", "other")
			git(f.t, f.primary, "branch", "-q", "-D", "main")
		}, "base branch main is gone"},
		{"a primary off the base branch", func(f *fixture, _ *Task, _ *ForkOpts) { git(f.t, f.primary, "checkout", "-q", "-b", "other") }, ""},
		{"a task that would queue", func(f *fixture, _ *Task, _ *ForkOpts) { f.e.Config.MaxTasks = 1 }, "does not queue a task"},
		{"a machine with no headroom", func(f *fixture, _ *Task, _ *ForkOpts) { f.load(1, 2, nil) }, "max_load"},
		{"a harness with no live pass", func(f *fixture, _ *Task, _ *ForkOpts) { noErr(f.t, os.Remove(f.e.Home.Verified())) }, "harness verify"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, tk := forkRig(t, worktree.GitWorktree)
			o := ForkOpts{From: "t1/soldier-1", ID: "t2"}
			if tc.setup != nil {
				tc.setup(f, tk, &o)
			}
			_, err := Fork(context.Background(), f.e, o)
			want(t, err, tc.err)
			if strings.Count(fmt.Sprint(err), "seat t1/soldier-1") > 1 {
				t.Errorf("the refusal names the seat twice: %v", err)
			}
			_, serr := os.Lstat(f.e.Home.Tasks("t2"))
			q, qerr := readQueue(f.e.Home)
			noErr(t, qerr)
			if (serr == nil) != (tc.err == "") || len(q) != 0 {
				t.Fatalf("t2 %v, queue %v", serr, q)
			}
		})
	}
}
