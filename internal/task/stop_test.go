package task

import (
	"bytes"
	"cmp"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/store"
	"go.yaml.in/yaml/v3"
)

func (f *fixture) commit(dir, file string) string {
	f.t.Helper()
	os.WriteFile(filepath.Join(dir, file), []byte(file+"\n"), 0o644)
	git(f.t, dir, "add", file)
	git(f.t, dir, "commit", "-q", "-m", file)
	return git(f.t, dir, "rev-parse", "HEAD")
}

// stopped returns the task's .done dirs.
func (f *fixture) stopped(id string) []string {
	dirs, _ := filepath.Glob(f.e.Home.Path("tasks", ".done", id+".*"))
	return dirs
}

// TestStopRefusals holds one blocking row and its nearest valid row per stop refusal. A
// refusal deletes nothing; a whole-task stop clears every tree, branch and pane and moves
// the task to tasks/.done.
func TestStopRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *fixture, w *Seat) StopOpts
		err   string
	}{
		{"unmerged work", func(f *fixture, w *Seat) StopOpts { f.commit(w.Tree.Path, "b.txt"); return StopOpts{} },
			"munsu/t1-soldier-1 not merged into main; merge it, or drop the work with munsu stop t1 --discard"},
		{"work merged into the base branch", func(f *fixture, w *Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			git(f.t, f.primary, "merge", "-q", "--no-ff", "-m", "merge", w.Branch)
			return StopOpts{}
		}, ""},
		{"unmerged work discarded", func(f *fixture, w *Seat) StopOpts { f.commit(w.Tree.Path, "b.txt"); return StopOpts{Discard: true} }, ""},
		{"clone writer with unmerged work", func(f *fixture, w *Seat) StopOpts { f.commit(w.Tree.Path, "b.txt"); return StopOpts{} }, "not merged into main"},
		{"clone writer with merged work", func(f *fixture, w *Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			git(f.t, f.primary, "fetch", "-q", w.Tree.Path, w.Branch)
			git(f.t, f.primary, "merge", "-q", "--no-ff", "-m", "merge", "FETCH_HEAD")
			return StopOpts{}
		}, ""},
		{"squash merge by hand", func(f *fixture, w *Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			git(f.t, f.primary, "merge", "-q", "--squash", w.Branch)
			git(f.t, f.primary, "commit", "-q", "-m", "squash")
			return StopOpts{}
		}, "not merged into main"},
		{"tree gone, branch unmerged", func(f *fixture, w *Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			os.RemoveAll(w.Tree.Path)
			return StopOpts{}
		}, "munsu/t1-soldier-1 not merged into main"},
		{"seat identity unknown", func(f *fixture, w *Seat) StopOpts { f.host.state["t1/soldier-1"] = pane.Unknown; return StopOpts{} },
			"seat t1/soldier-1: identity unknown; nothing stopped or deleted; check it with munsu attach t1/soldier-1"},
		{"seat dead", func(f *fixture, w *Seat) StopOpts { f.host.state["t1/soldier-1"] = pane.Dead; return StopOpts{} }, ""},
		{"no ident, pane kept dead", func(f *fixture, w *Seat) StopOpts {
			os.Remove(f.e.Home.Path("tasks", "t1", "seats", "soldier-1", "ident"))
			f.host.state["t1/soldier-1"] = pane.Dead
			return StopOpts{}
		}, ""},
		{"no ident, pane alive", func(f *fixture, w *Seat) StopOpts {
			os.Remove(f.e.Home.Path("tasks", "t1", "seats", "soldier-1", "ident"))
			return StopOpts{}
		}, ""},
		{"process with its cwd in a tree", func(f *fixture, w *Seat) StopOpts { f.sleepIn(w.Tree.Path); return StopOpts{} },
			"a process has its cwd in a tree (pid "},
		{"process with its cwd elsewhere", func(f *fixture, w *Seat) StopOpts { f.sleepIn(f.primary); return StopOpts{} }, ""},
		{"--seat on the hand-in seat", func(f *fixture, w *Seat) StopOpts { return StopOpts{Seat: "soldier-1"} },
			"seat soldier-1 is the hand-in seat; stop the whole task with munsu stop t1"},
		{"--seat on a static seat", func(f *fixture, w *Seat) StopOpts { return StopOpts{Seat: "worker-1"} },
			"seat worker-1 is not a dynamic seat; only a seat added with munsu spawn can be retired, so stop the whole task with munsu stop t1"},
		{"--seat on a missing seat", func(f *fixture, w *Seat) StopOpts { return StopOpts{Seat: "worker-3"} },
			"t1/worker-3 is not a spawned seat; list the seats with munsu ls t1"},
		{"--seat on a seat whose spawn never finished", func(f *fixture, w *Seat) StopOpts {
			f.halfSpawn("worker-3")
			return StopOpts{Seat: "worker-3"}
		}, "t1/worker-3 never finished spawning; resume it with munsu start t1"},
		{"--seat on the lead", func(f *fixture, w *Seat) StopOpts { return StopOpts{Seat: "lead"} },
			"seat lead is not a dynamic seat; only a seat added with munsu spawn can be retired, so stop the whole task with munsu stop t1"},
		{"--seat on a dynamic seat", func(f *fixture, w *Seat) StopOpts {
			if _, err := Spawn(f.e, "t1", "worker", "", "lead"); err != nil {
				f.t.Fatal(err)
			}
			return StopOpts{Seat: "worker-2"}
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			cwdWait = 300 * time.Millisecond
			t.Cleanup(func() { cwdWait = 5 * time.Second })
			clone := strings.HasPrefix(tc.name, "clone")
			if clone {
				p := f.e.Config.Projects["p"]
				p.Worktree = "clone"
				f.e.Config.Projects["p"] = p
			}
			if strings.HasPrefix(tc.name, "--seat") {
				os.WriteFile(f.e.Home.Path("layouts", "crew.yaml"), []byte(crew+"limits: {max_seats: 4, max_depth: 1}\n"), 0o600)
				f.e.Config.Defaults.Layout = "crew"
			}
			tk := f.mustStart("t1")
			w, _ := tk.seat("soldier-1")
			o := tc.setup(f, w)
			// A seat that ran, alive or dead, has its pane closed; with no ident only a dead one.
			_, ierr := os.Lstat(tk.seatDir("soldier-1", "ident"))
			st := f.host.state["t1/soldier-1"]
			ran := st != pane.Unknown && (ierr == nil || st == pane.Dead)
			err := Stop(f.e, "t1", o)
			want(t, err, tc.err)
			_, terr := os.Lstat(tk.dir)
			_, wterr := os.Lstat(w.Tree.Path)
			// A clone writer's branch lives in its clone.
			branch, _ := exec.Command("git", "-C", map[bool]string{false: f.primary, true: w.Tree.Path}[clone], "branch", "--list", w.Branch).Output()
			if tc.err != "" {
				// The cwd check is step 3, after the kill.
				killed := len(f.host.killed) != 0 && !strings.Contains(tc.err, "cwd")
				if strings.HasPrefix(tc.name, "tree gone") {
					wterr = nil
				}
				if terr != nil || wterr != nil || len(branch) == 0 || killed || len(f.stopped("t1")) != 0 {
					t.Fatalf("refusal deleted something: task %v tree %v branch %q killed %v", terr, wterr, branch, f.host.killed)
				}
				return
			}
			if o.Seat != "" {
				if s, _ := tk.seat(o.Seat); !s.Retired || terr != nil || !slices.Equal(f.host.killed, []string{"t1/" + o.Seat}) {
					t.Fatalf("retired seat %+v, task %v, killed %v", s, terr, f.host.killed)
				}
				return
			}
			if terr == nil || wterr == nil || len(branch) != 0 || len(f.stopped("t1")) != 1 {
				t.Fatalf("after stop: task %v tree %v branch %q done %v", terr, wterr, branch, f.stopped("t1"))
			}
			if _, err := os.Lstat(filepath.Join(f.stopped("t1")[0], "pending-apply.yaml")); err == nil {
				t.Fatal("pending-apply.yaml left after a clean apply")
			}
			if _, err := os.Lstat(w.Tmp); err == nil {
				t.Fatalf("TMPDIR %s kept", w.Tmp)
			}
			if ran != slices.Equal(f.host.killed, []string{"t1/soldier-1"}) {
				t.Fatalf("killed %v", f.host.killed)
			}
			want(t, Stop(f.e, "t1", StopOpts{}), "")
		})
	}
}

// sleepIn runs a process with its cwd in dir for the length of the test.
func (f *fixture) sleepIn(dir string) {
	f.t.Helper()
	cmd := exec.Command("sleep", "30")
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
}

// halfSpawn records seat in t1's Dynamic with no seat.yaml, as a spawn that failed between the two writes.
func (f *fixture) halfSpawn(seat string) {
	tk, err := Load(f.e, "t1")
	if err == nil {
		tk.Dynamic = map[string]int{seat: 1}
		err = tk.save()
	}
	if err != nil {
		f.t.Fatal(err)
	}
}

func TestStopSeatRetires(t *testing.T) {
	f := newFixture(t)
	f.crew("limits: {max_seats: 4, max_depth: 1}\n")
	tk, _ := Load(f.e, "t1")
	if _, err := Spawn(f.e, "t1", "worker", "", "lead"); err != nil {
		t.Fatal(err)
	}
	w, _ := tk.seat("worker-2")
	if err := Stop(f.e, "t1", StopOpts{Seat: "worker-2"}); err != nil {
		t.Fatal(err)
	}
	got, _ := tk.seat("worker-2")
	if _, err := os.Lstat(w.Tree.Path); !got.Retired || got.Tree.Path != "" || err == nil || !slices.Equal(f.host.killed, []string{"t1/worker-2"}) {
		t.Fatalf("retired seat %+v, tree %v, killed %v", got, err, f.host.killed)
	}
	if b := git(t, f.primary, "branch", "--list", w.Branch); w.Branch == "" || got.Branch != "" || b != "" {
		t.Fatalf("retired writer branch %q: seat keeps %q, git lists %q", w.Branch, got.Branch, b)
	}
	f.host.state = map[string]pane.State{"t1/soldier-1": pane.Alive, "t1/worker-1": pane.Alive, "t1/worker-2": pane.Dead}
	f.host.spawned = nil
	if _, err := Start(f.e, StartOpts{ID: "t1"}); err != nil || len(f.host.spawned) != 0 {
		t.Fatalf("resume respawned %v: %v", f.host.spawned, err)
	}
	// A restart brings a retired seat back.
	if err := Restart(f.e, "t1", "worker-2", false, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := tk.seat("worker-2"); got.Retired || !slices.Equal(f.host.spawned, []string{"t1/worker-2"}) {
		t.Fatalf("restarted seat %+v, spawned %v", got, f.host.spawned)
	}
}

// TestStopApplyRetry: a failed apply leaves the pending-apply record, start refuses the id,
// and stop <id> retries only the failed plugin's apply.
func TestStopApplyRetry(t *testing.T) {
	f := newFixture(t)
	okDir := f.fakePlugin("tidy", "hooks: [stop]", nil)
	badDir := f.fakePlugin("forge", "hooks: [stop]", map[string]string{"stop": `{"refuse":"remote down"}`})
	tk := f.mustStart("t1")
	want(t, Stop(f.e, "t1", StopOpts{Discard: true}), "stop apply failed for forge; retry it with munsu stop t1")
	if len(f.stopped("t1")) != 1 {
		t.Fatalf("task not moved: %v", f.stopped("t1"))
	}
	var p pendingApply
	if err := store.ReadYAML(filepath.Join(f.stopped("t1")[0], "pending-apply.yaml"), 1<<20, &p); err != nil ||
		!slices.Equal(p.Plugins, []string{"forge"}) || !p.Discard || p.Event != tk.UUID+"/stop/apply" {
		t.Fatalf("pending apply %+v: %v", p, err)
	}
	_, err := f.start("t1")
	want(t, err, "stopped task t1 has a pending apply")
	want(t, Stop(f.e, "t1", StopOpts{}), "stop apply failed for forge")
	os.Remove(filepath.Join(badDir, "stop.out"))
	want(t, Stop(f.e, "t1", StopOpts{}), "")
	if _, err := os.Lstat(filepath.Join(f.stopped("t1")[0], "pending-apply.yaml")); err == nil {
		t.Fatal("pending-apply.yaml kept after the retry passed")
	}
	tidy, _ := os.ReadFile(filepath.Join(okDir, "stop.all"))
	forge, _ := os.ReadFile(filepath.Join(badDir, "stop.all"))
	ev := `"event":"` + tk.UUID + `/stop/apply"`
	if n, m := strings.Count(string(tidy), ev), strings.Count(string(forge), ev); n != 1 || m != 3 {
		t.Fatalf("apply calls: tidy %d, forge %d", n, m)
	}
	if !strings.Contains(string(forge), `"discard":true`) {
		t.Fatalf("retry lost discard: %s", forge)
	}
	want(t, Stop(f.e, "t1", StopOpts{}), "")
	want(t, Stop(f.e, "t9", StopOpts{}), "no task t9")
	want(t, Stop(f.e, "T1", StopOpts{}), `task id "T1" is not valid`)
}

// TestRestartRefusals holds one blocking row and its nearest valid row per restart refusal.
func TestRestartRefusals(t *testing.T) {
	const plain = "name: plain\nversion_cmd: [echo, \"1.0\"]\ncommand: [fakeagent]\nsession_new: [--session, \"{session}\"]\nprompt_arg: [\"{prompt}\"]\n"
	for _, tc := range []struct {
		name, seat, harness string
		setup               func(f *fixture, tk *Task)
		err                 string
	}{
		{"harness outside the role's list", "soldier-1", "pi", nil, "harness pi is not in role soldier's list [fake plain]; pick one of them"},
		{"harness in the role's list", "soldier-1", "plain", nil, ""},
		{"non-isolate harness for a reader", "reviewer-1.r1", "plain", nil, "harness plain cannot isolate, which read seat reviewer-1.r1 needs"},
		{"isolate harness for a reader", "reviewer-1.r1", "fake", nil, ""},
		{"reader of an ended round", "reviewer-1.r1", "", func(f *fixture, tk *Task) { Review(f.e, "t1", false) }, "reader reviewer-1.r1 belongs to an ended round; open a new one with munsu review t1"},
		{"reader of the open round", "reviewer-1.r2", "", func(f *fixture, tk *Task) { Review(f.e, "t1", false) }, ""},
		{"reader of a council's ended round", "advisor-1.r1", "", func(f *fixture, tk *Task) {
			Stop(f.e, "t1", StopOpts{Discard: true})
			os.WriteFile(f.e.Home.Path("layouts", "board.yaml"), []byte(board), 0o600)
			f.e.Config.Projects["p"] = store.Project{Path: f.primary, Fence: "off", FenceRoles: map[string]string{"advisor": "off", "chair": "off"}}
			c, err := Start(f.e, StartOpts{ID: "t1", Brief: "which way?", Project: "p", Layout: "board"})
			if err != nil {
				f.t.Fatal(err)
			}
			conclude(f.t, f, c, "")
			*tk = *c
		}, "reader advisor-1.r1 belongs to an ended round"},
		{"reader that said BLOCKED", "reviewer-1.r1", "", func(f *fixture, tk *Task) {
			os.WriteFile(tk.seatDir("reviewer-1.r1", "verdict"), []byte("BLOCKED\n"), 0o600)
		}, "reader reviewer-1.r1 is absent, and absence is final"},
		{"reader marked absent", "reviewer-1.r1", "", func(f *fixture, tk *Task) {
			os.WriteFile(tk.seatDir("reviewer-1.r1", "verdict"), []byte("ABSENT timeout\n"), 0o600)
		}, "is absent"},
		{"reader at attention", "reviewer-1.r1", "", func(f *fixture, tk *Task) {
			s, _ := tk.seat("reviewer-1.r1")
			s.Attention = "trust_gate"
			store.WriteYAML(tk.seatDir("reviewer-1.r1", "seat.yaml"), s)
		}, "is absent"},
		{"reader that voted", "reviewer-1.r1", "", func(f *fixture, tk *Task) {
			os.WriteFile(tk.seatDir("reviewer-1.r1", "verdict"), []byte("PASS\n"), 0o600)
		}, ""},
		{"lead, even with a planted seat.yaml", "lead", "", func(f *fixture, tk *Task) {
			os.WriteFile(tk.seatDir("lead", "seat.yaml"), []byte("role: lead\n"), 0o600)
		},
			"t1/lead is not a spawned seat; list the seats with munsu ls t1"},
		{"writer index past the role's count", "soldier-99", "", nil, "t1/soldier-99 is not a spawned seat"},
		{"reader index past the role's count", "reviewer-99.r1", "", nil, "t1/reviewer-99.r1 is not a spawned seat"},
		{"reader that never spawned", "reviewer-2.r1", "", func(f *fixture, tk *Task) { os.Remove(tk.seatDir("reviewer-2.r1", "seat.yaml")) },
			"t1/reviewer-2.r1 is not a spawned seat"},
		{"reader that spawned", "reviewer-2.r1", "", nil, ""},
		{"seat state unknown", "soldier-1", "", func(f *fixture, tk *Task) { f.host.state["t1/soldier-1"] = pane.Unknown },
			"seat t1/soldier-1: identity unknown; nothing signalled or deleted"},
		{"seat dead", "soldier-1", "", func(f *fixture, tk *Task) { f.host.state["t1/soldier-1"] = pane.Dead }, ""},
		{"resume with no session file", "soldier-1", "", withSessionDir("fake", ""), "no session file to resume; start it fresh with munsu restart t1/soldier-1 --fresh"},
		{"resume with a session file", "soldier-1", "", withSessionDir("fake", "s.jsonl"), ""},
		{"seat with no session to resume, no session file", "soldier-1", "", func(f *fixture, tk *Task) {
			withSessionDir("fake", "")(f, tk)
			s, _ := tk.seat("soldier-1")
			s.Session = ""
			store.WriteYAML(tk.seatDir("soldier-1", "seat.yaml"), s)
		}, ""},
		{"seat that never ran, no session file", "soldier-1", "", func(f *fixture, tk *Task) {
			withSessionDir("fake", "")(f, tk)
			os.Remove(tk.seatDir("soldier-1", "ident"))
			f.host.state["t1/soldier-1"] = pane.Dead
		}, ""},
		{"resume on --harness with no session file", "soldier-1", "plain", withSessionDir("plain", ""), "no session file to resume; start it fresh with munsu restart t1/soldier-1 --fresh"},
		{"resume on --harness with a session file", "soldier-1", "plain", withSessionDir("plain", "s.jsonl"), ""},
		{"resume on a harness that fails to expand", "soldier-1", "", func(f *fixture, tk *Task) {
			os.WriteFile(f.e.Home.Path("harnesses", "fake.yaml"), []byte(fakeHarness+"session_dir: \"{cfg:x}\"\n"), 0o600)
		}, "harness fake: {cfg:x}: unknown placeholder"},
		{"dynamic seat whose spawn never finished", "soldier-2", "", func(f *fixture, tk *Task) { f.halfSpawn("soldier-2") },
			"t1/soldier-2 never finished spawning; resume it with munsu start t1"},
		{"dynamic seat whose first spawn failed at the tree", "worker-2", "", func(f *fixture, tk *Task) {
			r := tk.Layout.Roles["soldier"]
			r.HandIn, r.Harness = false, []string{"fake"}
			tk.Layout.Roles["worker"], tk.Layout.Limits = r, layout.Limits{MaxSeats: 9, MaxDepth: 1}
			ly, _ := yaml.Marshal(tk.Layout)
			os.WriteFile(filepath.Join(tk.dir, "layout.yaml"), ly, 0o600)
			git(f.t, f.primary, "branch", "munsu/t1-worker-2")
			if _, err := Spawn(f.e, "t1", "worker", "", "lead"); err == nil {
				f.t.Fatal("worker-2 spawned onto a taken branch")
			}
			git(f.t, f.primary, "branch", "-D", "munsu/t1-worker-2")
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			os.WriteFile(f.e.Home.Path("harnesses", "plain.yaml"), []byte(plain), 0o600)
			tk := f.mustStart("t1")
			for _, name := range []string{"soldier", "reviewer"} {
				r := tk.Layout.Roles[name]
				r.Harness = append(r.Harness, "plain")
				tk.Layout.Roles[name] = r
			}
			ly, _ := yaml.Marshal(tk.Layout)
			os.WriteFile(filepath.Join(tk.dir, "layout.yaml"), ly, 0o600)
			if _, err := Review(f.e, "t1", false); err != nil {
				t.Fatal(err)
			}
			if tc.setup != nil {
				tc.setup(f, tk)
			}
			before, _ := tk.seat(tc.seat)
			yb, _ := os.ReadFile(tk.seatDir(tc.seat, "seat.yaml"))
			_, ierr := os.Lstat(tk.seatDir(tc.seat, "ident"))
			st := f.host.state["t1/"+tc.seat]
			ran := st != pane.Unknown && (ierr == nil || st == pane.Dead)
			f.host.spawned, f.host.killed = nil, nil
			err := Restart(f.e, "t1", tc.seat, false, tc.harness)
			want(t, err, tc.err)
			if tc.err != "" {
				ya, _ := os.ReadFile(tk.seatDir(tc.seat, "seat.yaml"))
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
			if ran != slices.Equal(f.host.killed, []string{"t1/" + tc.seat}) {
				t.Fatalf("ran %v, killed %v", ran, f.host.killed)
			}
			if !slices.Equal(f.host.spawned, []string{"t1/" + tc.seat}) || s.Gen != before.Gen+1 || s.Harness != cmp.Or(tc.harness, before.Harness, "fake") {
				t.Fatalf("restart spawned %v, seat %+v", f.host.spawned, s)
			}
		})
	}
}

// TestRestartSession: a restart resumes the session with the restart line and clears
// attention; --fresh starts a new session, with no session file.
func TestRestartSession(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		f := newFixture(t)
		tk := f.mustStart("t1")
		// A resume needs the session file; --fresh never looks for one.
		file := "s.jsonl"
		if fresh {
			file = ""
		}
		withSessionDir("fake", file)(f, tk)
		w, _ := tk.seat("soldier-1")
		w.Attention = "trust_gate"
		store.WriteYAML(tk.seatDir("soldier-1", "seat.yaml"), w)
		if err := Restart(f.e, "t1", "soldier-1", fresh, ""); err != nil {
			t.Fatal(err)
		}
		s, _ := tk.seat("soldier-1")
		wantArgv := []string{"fakeagent", "--resume", w.Session, "--isolate", restartLine}
		if fresh {
			wantArgv = []string{"fakeagent", "--session", s.Session, "--isolate", restartLine}
		}
		if x := f.execs["soldier-1"]; !slices.Equal(x.argv, wantArgv) || s.Attention != "" || fresh == (s.Session == w.Session) ||
			!slices.Equal(f.host.killed, []string{"t1/soldier-1"}) {
			t.Fatalf("fresh=%v: argv %q seat %+v killed %v", fresh, x.argv, s, f.host.killed)
		}
	}
}

// TestStopDirect: a direct task's stop keeps every commit, file and branch in the primary,
// ignores a process there, and switches back to the home branch only when that is safe.
func TestStopDirect(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *fixture) StopOpts
		head  string
		warns []string
	}{
		{"committed work", func(f *fixture) StopOpts { f.commit(f.primary, "b.txt"); return StopOpts{} }, "main", nil},
		{"uncommitted work", func(f *fixture) StopOpts {
			os.WriteFile(filepath.Join(f.primary, "b.txt"), nil, 0o644)
			return StopOpts{}
		}, "feat",
			[]string{"uncommitted changes in %s stay for the Human", "the primary stays off main: it has uncommitted changes; switch it with git -C %s switch main"}},
		{"discard with commits", func(f *fixture) StopOpts { f.commit(f.primary, "b.txt"); return StopOpts{Discard: true} }, "main",
			[]string{"stay on feat; undo by hand (git revert)"}},
		{"discard without commits", func(f *fixture) StopOpts { return StopOpts{Discard: true} }, "main", nil},
		{"process with its cwd in the primary", func(f *fixture) StopOpts { f.sleepIn(f.primary); return StopOpts{} }, "main", nil},
		{"primary on another branch", func(f *fixture) StopOpts {
			git(f.t, f.primary, "switch", "-q", "-c", "other")
			f.commit(f.primary, "c.txt")
			return StopOpts{}
		}, "other",
			[]string{`the primary stays off main: it is on "other", not the task's branch feat; switch it with git -C %s switch main`}},
		{"ignored file the home branch tracks", func(f *fixture) StopOpts {
			git(f.t, f.primary, "switch", "-q", "main")
			f.commit(f.primary, "cfg")
			git(f.t, f.primary, "switch", "-q", "feat")
			git(f.t, f.primary, "merge", "-q", "main")
			git(f.t, f.primary, "rm", "-q", "--cached", "cfg")
			os.WriteFile(filepath.Join(f.primary, ".gitignore"), []byte("cfg\n"), 0o644)
			git(f.t, f.primary, "add", ".gitignore")
			git(f.t, f.primary, "commit", "-q", "-m", "untrack cfg")
			os.WriteFile(filepath.Join(f.primary, "cfg"), []byte("precious\n"), 0o644)
			return StopOpts{}
		}, "feat", []string{"the primary stays off main: git switch --no-overwrite-ignore main: *; switch it with git -C %s switch main"}},
		{"config moved off direct after start", func(f *fixture) StopOpts { f.e.Config.Defaults.Worktree = "git-worktree"; return StopOpts{} }, "main", nil},
		{"primary back on home", func(f *fixture) StopOpts { git(f.t, f.primary, "switch", "-q", "main"); return StopOpts{} }, "main", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			cwdWait = 300 * time.Millisecond
			t.Cleanup(func() { cwdWait = 5 * time.Second })
			f.e.Config.Defaults.Worktree = ""
			git(t, f.primary, "switch", "-q", "-c", "feat")
			tk := f.mustStart("t1")
			o := tc.setup(f)
			tip := git(t, f.primary, "rev-parse", "feat")
			f.warns = nil
			want(t, Stop(f.e, "t1", o), "")
			var warns []string
			for _, w := range tc.warns {
				warns = append(warns, strings.ReplaceAll(w, "%s", f.primary))
			}
			if git(t, f.primary, "rev-parse", "feat") != tip || git(t, f.primary, "branch", "--show-current") != tc.head || len(f.stopped("t1")) != 1 {
				t.Fatalf("feat %s want %s, head %q want %q, done %v", git(t, f.primary, "rev-parse", "feat"), tip, git(t, f.primary, "branch", "--show-current"), tc.head, f.stopped("t1"))
			}
			if tc.name == "discard with commits" {
				warns = []string{"commits " + tk.BaseSha + ".." + tip + " " + warns[0]}
			}
			// A "*" in a wanted warning stands for git's own error text.
			if !slices.EqualFunc(f.warns, warns, func(got, w string) bool {
				pre, suf, _ := strings.Cut(w, "*")
				return strings.HasPrefix(got, pre) && strings.HasSuffix(got, suf)
			}) {
				t.Fatalf("warns %q, want %q", f.warns, warns)
			}
			if b, _ := os.ReadFile(filepath.Join(f.primary, "cfg")); tc.name == "ignored file the home branch tracks" && string(b) != "precious\n" {
				t.Fatalf("cfg %q", b)
			}
			if _, err := os.Lstat(filepath.Join(f.primary, "b.txt")); tc.name == "uncommitted work" && err != nil {
				t.Fatal(err)
			}
		})
	}
}
