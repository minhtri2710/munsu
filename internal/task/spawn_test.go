package task

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// crew has 3 slots of its own (hand-in, worker, reader), so max_seats 4 leaves one dynamic seat.
const crew = `name: crew
roles:
  soldier:  {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}
  worker:   {harness: fake, count: 1, access: write, prompt: soldier.md, can_spawn: [worker]}
  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md}
`

func (f *fixture) crew(limits string) {
	f.t.Helper()
	os.WriteFile(f.e.Home.Layouts("crew.yaml"), []byte(crew+limits), 0o600)
	if _, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: "do it", Project: f.project, Layout: "crew"}); err != nil {
		f.t.Fatal(err)
	}
}

// TestSpawnRefusals: with by "restart", a row restarts role, a seat, instead of spawning it.
func TestSpawnRefusals(t *testing.T) {
	t.Parallel()
	const fit = "limits: {max_seats: 4, max_depth: 1}\n"
	spawnAs := func(f *fixture, by string) {
		if _, err := Spawn(context.Background(), f.e, "t1", "worker", "", by, ""); err != nil {
			f.t.Fatal(err)
		}
	}
	spawnWorker := func(f *fixture) { spawnAs(f, "lead") }
	retire := func(f *fixture) {
		spawnWorker(f)
		if _, err := Stop(context.Background(), f.e, "t1", StopOpts{Seat: "worker-2", Discard: true}); err != nil {
			f.t.Fatal(err)
		}
	}
	texts := map[string]string{"lead": "=take", "worker-1": "take it"}
	for _, tc := range []struct {
		name, limits string
		setup        func(f *fixture)
		by, role     string
		err, seat    string
		depth        int
	}{
		{"reader role", fit, nil, "lead", "reviewer", "role reviewer is a read or hand-in role, which is never spawned; spawn a worker role", "", 0},
		{"hand-in role", fit, nil, "lead", "soldier", "role soldier is a read or hand-in role, which is never spawned", "", 0},
		{"unknown role", fit, nil, "lead", "nope", "layout crew has no role nope; spawn one of its roles", "", 0},
		{"max_seats unset", "limits: {max_depth: 1}\n", nil, "lead", "worker", "layout crew sets no max_seats, so it spawns no seat; set limits.max_seats with munsu layout edit crew --file PATH, PATH holding the whole new layout, or with --editor; a task started after the edit gets it", "", 0},
		// The nearest valid row for each row above: a worker role with both limits set.
		{"workspace cap excludes pane workers", fit, func(f *fixture) { f.e.Config.Budgets.Workspace.MaxTokens = 100 }, "lead", "worker", "remove budgets.workspace", "", 0},
		{"worker role, limits set", fit, nil, "lead", "worker", "", "worker-2", 1},
		{"max_seats full", fit, spawnWorker, "lead", "worker", "4 seats fill max_seats 4; retire one with munsu stop t1 --seat worker-2", "", 0},
		{"max_seats filled by the layout's own seats", "limits: {max_seats: 3, max_depth: 1}\n", nil, "lead", "worker", "3 seats fill max_seats 3; only a spawned seat can be retired, and task t1 has none live; raise limits.max_seats with munsu layout edit crew --file PATH, PATH holding the whole new layout, or with --editor; a task started after the edit gets it", "", 0},
		{"max_seats 1 filled by the layout's one seat", fit, func(f *fixture) {
			tk, _ := Load(f.e, "t1")
			delete(tk.Layout.Roles, "soldier")
			delete(tk.Layout.Roles, "reviewer")
			tk.Layout.Limits.MaxSeats = 1
			if err := store.WriteYAML(tk.dir.LayoutYAML(), tk.Layout); err != nil {
				f.t.Fatal(err)
			}
		}, "lead", "worker", "1 seat fills max_seats 1; only a spawned seat can be retired", "", 0},
		{"slot freed by a retired seat, index not reused", fit, retire, "lead", "worker", "", "worker-3", 1},
		{"max_depth unset, the lead spawns at depth 1", "limits: {max_seats: 4}\n", nil, "lead", "worker", "", "worker-2", 1},
		{"chain past the default max_depth 1", "limits: {max_seats: 5}\n", spawnWorker, "worker-2", "worker", "a seat spawned by worker-2 would be at spawn depth 2, past max_depth 1 of layout crew; spawn it as the lead with munsu spawn t1 worker, at depth 1", "", 0},
		{"chain within the default max_depth 1", "limits: {max_seats: 5}\n", spawnWorker, "worker-1", "worker", "", "worker-3", 1},
		{"chain past a written max_depth 2", "limits: {max_seats: 9, max_depth: 2}\n", func(f *fixture) { spawnWorker(f); spawnAs(f, "worker-2") }, "worker-3", "worker", "a seat spawned by worker-3 would be at spawn depth 3, past max_depth 2 of layout crew; spawn it as the lead with munsu spawn t1 worker, at depth 1", "", 0},
		{"chain within a written max_depth 2", "limits: {max_seats: 9, max_depth: 2}\n", spawnWorker, "worker-2", "worker", "", "worker-3", 2},
		{"three-link chain records depth 3", "limits: {max_seats: 9, max_depth: 3}\n", func(f *fixture) { spawnWorker(f); spawnAs(f, "worker-2") }, "worker-3", "worker", "", "worker-4", 3},
		{"restart of a retired seat when full", fit, func(f *fixture) { retire(f); spawnWorker(f) }, "restart", "worker-2", "4 seats fill max_seats 4", "", 0},
		{"restart of a retired seat after a slot frees", fit, retire, "restart", "worker-2", "", "worker-2", 1},
		{"restart of a live seat when full", fit, spawnWorker, "restart", "worker-2", "", "worker-2", 1},
		{"host over max_load", fit, func(f *fixture) { f.load(1, 2, nil) }, "lead", "worker", "host_busy: load 2.00 per CPU is over max_load 1; wait for the host to quiet down, then run munsu spawn t1 worker -m '=take'", "", 0},
		{"host over max_load, a seat's spawn", fit, func(f *fixture) { f.load(1, 2, nil) }, "worker-1", "worker", "host_busy: load 2.00 per CPU is over max_load 1; wait for the host to quiet down, then run munsu spawn t1 worker -m TEXT, TEXT being the text given to -m", "", 0},
		{"host under max_load", fit, func(f *fixture) { f.load(1, 0.5, nil) }, "lead", "worker", "", "worker-2", 1},
		{"restart while the host is over max_load", fit, func(f *fixture) { spawnWorker(f); f.load(1, 2, nil) }, "restart", "worker-2", "", "worker-2", 1},
		// A task.yaml that cannot be saved records no seat, so Spawn names none: the watcher acks a
		// named one as spawned. Its nearest valid row is "worker role, limits set".
		{"task.yaml not saved", fit, func(f *fixture) {
			// The seat's dir and seat.yaml write; the task dir takes no new task.yaml.
			tk, _ := Load(f.e, "t1")
			noErr(f.t, os.MkdirAll(string(tk.SeatDir("worker-2")), 0o700))
			noErr(f.t, os.Chmod(string(tk.dir), 0o500))
			f.t.Cleanup(func() { os.Chmod(string(tk.dir), 0o700) })
		}, "lead", "worker", "task.yaml", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.crew(tc.limits)
			if tc.setup != nil {
				tc.setup(f)
			}
			before, _ := Load(f.e, "t1")
			spawned := len(f.host.spawned)
			seat, err := tc.role, error(nil)
			if tc.by == "restart" {
				err = Restart(context.Background(), f.e, "t1", tc.role, false, "", "")
			} else {
				seat, err = Spawn(context.Background(), f.e, "t1", tc.role, texts[tc.by], tc.by, "")
			}
			want(t, err, tc.err)
			after, _ := Load(f.e, "t1")
			if after == nil {
				t.Fatal("task t1 no longer loads")
			}
			if tc.err != "" && tc.by != "restart" && seat != "" {
				t.Fatalf("a refused spawn named seat %q", seat)
			}
			if tc.err != "" {
				if !maps.Equal(before.Dynamic, after.Dynamic) || len(f.host.spawned) != spawned {
					t.Fatalf("refusal recorded %v, spawned %v", after.Dynamic, f.host.spawned[spawned:])
				}
				if s, _ := after.seat("worker-2"); tc.by == "restart" && !s.Retired {
					t.Fatal("a refused restart un-retired worker-2")
				}
				return
			}
			if seat != tc.seat || f.host.spawned[len(f.host.spawned)-1] != "t1/"+seat || after.Dynamic[seat] != tc.depth {
				t.Fatalf("spawned %q %v, dynamic %v", seat, f.host.spawned, after.Dynamic)
			}
		})
	}
}

func TestSpawnedSeat(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.crew("limits: {max_seats: 6, max_depth: 1}\n")
	tk, _ := Load(f.e, "t1")
	hand, _ := tk.seat("soldier-1")
	os.WriteFile(filepath.Join(hand.Tree.Path, "h.txt"), []byte("h\n"), 0o644)
	git(t, hand.Tree.Path, "add", "h.txt")
	git(t, hand.Tree.Path, "commit", "-q", "-m", "h")
	tip := git(t, hand.Tree.Path, "rev-parse", "HEAD")
	// With text, Spawn reads the shared brief after it made the seat dir and before it records the
	// seat. A fifo in its place holds Spawn there until this test opens it, and the seat must
	// already read claimed.
	shared, err := os.ReadFile(tk.dir.Brief())
	if err != nil || os.Remove(tk.dir.Brief()) != nil || syscall.Mkfifo(tk.dir.Brief(), 0o600) != nil {
		t.Fatal("brief.md was not made a fifo", err)
	}
	spawned := make(chan error, 1)
	go func() {
		_, err := Spawn(context.Background(), f.e, "t1", "worker", "take the parser", "lead", "")
		spawned <- err
	}()
	var fifo *os.File
	for deadline := time.Now().Add(10 * time.Second); fifo == nil; time.Sleep(5 * time.Millisecond) {
		select {
		case err := <-spawned:
			t.Fatalf("Spawn returned before it read the brief: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("Spawn never read the brief")
		}
		fifo, _ = os.OpenFile(tk.dir.Brief(), os.O_WRONLY|syscall.O_NONBLOCK, 0)
	}
	held := isClaimed(t, f.e.Home, "t1", "worker-2")
	fifo.Write(shared)
	fifo.Close()
	if err := <-spawned; err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(tk.dir.Brief()); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		t.Fatal("Spawn replaced the shared brief", err)
	}
	if err := os.Remove(tk.dir.Brief()); err != nil || os.WriteFile(tk.dir.Brief(), shared, 0o600) != nil {
		t.Fatal("brief.md was not restored", err)
	}
	if !held {
		t.Fatal("worker-2 was not claimed while Spawn read the brief")
	}
	w, _ := tk.seat("worker-2")
	if got := git(t, w.Tree.Path, "rev-parse", "HEAD"); got != tip || w.Branch != "munsu/t1-worker-2" {
		t.Fatalf("worker-2 at %s on %s, want the hand-in tip %s", got, w.Branch, tip)
	}
	if w1, _ := tk.seat("worker-1"); git(t, w1.Tree.Path, "rev-parse", "HEAD") != tk.BaseSha {
		t.Fatal("worker-1 did not fork from the hand-in branch at start")
	}
	brief, _ := os.ReadFile(f.execs["worker-2"].env["MUNSU_BRIEF"])
	if !strings.HasPrefix(string(brief), string(shared)) || !strings.HasSuffix(string(brief), "take the parser\n") {
		t.Fatalf("worker-2 brief %q", brief)
	}
	os.MkdirAll(tk.SeatDir("worker-3").SeatYAML(), 0o700)
	if _, err := Spawn(context.Background(), f.e, "t1", "worker", "take the lexer", "lead", ""); err == nil {
		t.Fatal("worker-3 spawned over a seat.yaml directory")
	}
	os.Remove(tk.SeatDir("worker-3").SeatYAML())
	f.host.state["t1/worker-2"] = proc.Dead
	f.host.spawned = nil
	if _, err := Start(context.Background(), f.e, StartOpts{ID: "t1"}); err != nil || !slices.Equal(f.host.spawned, []string{"t1/worker-2", "t1/worker-3"}) {
		t.Fatalf("resume respawned %v: %v", f.host.spawned, err)
	}
	if b := f.execs["worker-3"].env["MUNSU_BRIEF"]; b != tk.SeatDir("worker-3").Brief() {
		t.Fatalf("half-spawned worker-3 runs with brief %s", b)
	}
	noErr(t, os.MkdirAll(string(tk.SeatDir("worker-4")), 0o700))
	noErr(t, os.WriteFile(tk.SeatDir("worker-4").Brief(), []byte("stale\n"), 0o600))
	if _, err := Spawn(context.Background(), f.e, "t1", "worker", "", "lead", ""); err != nil || f.execs["worker-4"].env["MUNSU_BRIEF"] != tk.dir.Brief() {
		t.Fatalf("worker-4 runs with brief %s: %v", f.execs["worker-4"].env["MUNSU_BRIEF"], err)
	}
}

func TestHostBusySparesResumeAndRounds(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.mustStart("t1")
	f.work(tk)
	f.load(1, 2, nil)
	if _, _, err := Review(context.Background(), f.e, "t1", ""); err != nil {
		t.Fatal(err)
	}
	f.host.state["t1/soldier-1"] = proc.Dead
	if _, err := Start(context.Background(), f.e, StartOpts{ID: "t1"}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"t1/soldier-1", "t1/reviewer-1.r1", "t1/reviewer-2.r1", "t1/soldier-1"}; !slices.Equal(f.host.spawned, want) {
		t.Fatalf("spawned %v, want %v", f.host.spawned, want)
	}
}

func TestUserPrompts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	os.MkdirAll(f.e.Home.Prompts(), 0o700)
	os.WriteFile(f.e.Home.Prompts("rules.md"), []byte("keep it small\n"), 0o600)
	os.WriteFile(f.e.Home.Prompts("style.md"), []byte("gofmt\n"), 0o600)
	f.e.Config.Prompts = []config.Prompt{{File: "rules.md", Roles: []string{"soldier", "reviewer"}}, {File: "style.md", Roles: []string{"soldier", "captain"}}}
	tk := f.mustStart("t1")
	for role, extra := range map[string]string{"soldier": "\n## rules.md\n\nkeep it small\n\n## style.md\n\ngofmt\n", "reviewer": "\n## rules.md\n\nkeep it small\n"} {
		own, _ := layout.Prompt(role+".md", t.TempDir())
		got, _ := os.ReadFile(tk.dir.Role(role))
		if len(own) == 0 || string(got) != string(own)+extra {
			t.Errorf("roles/%s.md = %q, want its prompt then %q", role, got, extra)
		}
	}
}

func TestSeatEnvBriefUnchecked(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.mustStart("t1")
	s, _ := tk.seat("soldier-1")
	a, err := harness.Load(s.Harness, f.e.Home.Harnesses())
	noErr(t, err)
	env, err := tk.seatEnv(f.e, "soldier-1", s, a, tk.harnessSpawn("soldier-1", s))
	noErr(t, err)
	if env["GIT_CONFIG_NOSYSTEM"] != "1" || env["GIT_ATTR_NOSYSTEM"] != "1" {
		t.Fatalf("git nosystem env = %q / %q, want 1 / 1", env["GIT_CONFIG_NOSYSTEM"], env["GIT_ATTR_NOSYSTEM"])
	}
	os.RemoveAll(string(tk.SeatDir("soldier-1")))
	os.WriteFile(string(tk.SeatDir("soldier-1")), nil, 0o600)
	_, err = tk.seatEnv(f.e, "soldier-1", s, a, tk.harnessSpawn("soldier-1", s))
	want(t, err, "brief.md: not a directory")
}

// TestTreeReaderRound calls tree directly, since restart refuses an ended round's reader first.
// A reader never reads the primary: with no worktree of its own it gets a git-worktree in a
// git-worktree project and otherwise a clone of its own at its round's sha, which a stop removes,
// even while a direct writer moves the primary past that sha.
func TestTreeReaderRound(t *testing.T) {
	t.Parallel()
	direct := func(f *fixture) { f.e.Config.Defaults.Worktree = "" }
	layout := func(from, to string) func(f *fixture) {
		return func(f *fixture) {
			direct(f)
			os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(strings.Replace(duo, from, to, 1)), 0o600)
		}
	}
	for _, tc := range []struct {
		name, seat string
		reviews    int
		setup      func(f *fixture)
		after      func(f *fixture, tk *Task)
		provider   string
		err        string
	}{
		{"a reader of an ended round", "reviewer-1.r1", 2, nil, nil, "", "reader t1/reviewer-1.r1 is not in the open round"},
		{"a reader of the open round", "reviewer-1.r2", 2, nil, nil, "git-worktree", ""},
		{"direct project and hand-in seat", "reviewer-1.r1", 1, direct, nil, "clone", ""},
		{"direct project while the writer moves the primary past the round's sha", "reviewer-1.r1", 1, direct, func(f *fixture, tk *Task) { f.commit(f.primary, "late.txt") }, "clone", ""},
		{"direct project, reader set to git-worktree", "reviewer-1.r1", 1, layout("prompt: reviewer.md", "prompt: reviewer.md, worktree: git-worktree"), nil, "git-worktree", ""},
		{"clone project", "reviewer-1.r1", 1, func(f *fixture) { f.e.Config.Defaults.Worktree = "clone" }, nil, "clone", ""},
		{"plugin project", "reviewer-1.r1", 1, nil, func(f *fixture, tk *Task) {
			p := f.e.Config.Projects["p"]
			p.Worktree = "wt"
			f.e.Config.Projects["p"] = p
		}, "clone", ""},
		{"direct council", "advisor-1.r1", 0, func(f *fixture) {
			direct(f)
			f.e.Config.Defaults.Layout = "board"
			os.WriteFile(f.e.Home.Layouts("board.yaml"), []byte(board), 0o600)
		}, nil, "clone", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if tc.setup != nil {
				tc.setup(f)
			}
			tk := f.mustStart("t1")
			if tc.reviews > 0 {
				f.work(tk)
			}
			for range tc.reviews {
				if _, _, err := Review(context.Background(), f.e, "t1", ""); err != nil {
					t.Fatal(err)
				}
			}
			if tc.after != nil {
				tc.after(f, tk)
			}
			s, err := tk.seat(tc.seat)
			noErr(t, err)
			s.Provider = ""
			refs := git(t, f.primary, "for-each-ref")
			before, _ := os.ReadDir(filepath.Join(f.primary, ".git", "worktrees"))
			err = tk.tree(context.Background(), f.e, tc.seat, s, false, false)
			want(t, err, tc.err)
			if tc.err != "" {
				return
			}
			wts, _ := os.ReadDir(filepath.Join(f.primary, ".git", "worktrees"))
			if s.Provider != tc.provider || filepath.Dir(s.Tree.Path) != tk.trees {
				t.Fatalf("reader provider %s tree %s, worktrees %d", s.Provider, s.Tree.Path, len(wts))
			}
			if tc.provider != "clone" {
				return
			}
			rd, _, _ := tk.ReaderRound(tc.seat)
			if head := git(t, s.Tree.Path, "rev-parse", "HEAD"); filepath.Dir(s.Tree.Path) != tk.trees || head != rd.Sha || len(wts) != len(before) || git(t, f.primary, "for-each-ref") != refs {
				t.Fatalf("reader clone %s at %s, want %s under %s; worktrees %d, primary refs changed %v", s.Tree.Path, head, rd.Sha, tk.trees, len(wts), git(t, f.primary, "for-each-ref") != refs)
			}
			noErr(t, tk.dir.WriteYAML(tk.SeatDir(tc.seat).SeatYAML(), s))
			if _, err := Stop(context.Background(), f.e, "t1", StopOpts{Discard: true}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(s.Tree.Path); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("stop left the reader clone %s: %v", s.Tree.Path, err)
			}
		})
	}
}

// TestCheckLaunchPaneCrash: a pane spawn interrupted with LaunchPending and a dead owner
// transitions to LaunchUncertain via CheckLaunch; an ident present clears Launch.
func TestCheckLaunchPaneCrash(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.e.Sys.probe = func(pid int) (proc.Ident, error) {
		if pid == 99999 {
			return proc.Ident{}, proc.ErrNoProcess
		}
		return proc.Ident{PID: pid, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu"}, nil
	}
	tk := f.mustStart("t1")
	s, err := tk.seat("soldier-1")
	noErr(t, err)
	if s.Launch != nil {
		t.Fatalf("successful pane spawn left Launch = %+v, want nil", s.Launch)
	}
	s.Launch = &taskdir.Launch{
		Gen:   s.Gen,
		At:    time.Now().UTC(),
		Owner: proc.Ident{PID: 99999, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu"},
		State: taskdir.LaunchPending,
	}
	uncertain, changed := tk.CheckLaunch(f.e, "soldier-1", s, os.ErrNotExist)
	if !uncertain || !changed || !s.HasUncertainLaunch() {
		t.Fatalf("dead owner CheckLaunch = (%v, %v), launch %+v; want (true, true, uncertain)", uncertain, changed, s.Launch)
	}
	// Second check is idempotent (no change).
	uncertain, changed = tk.CheckLaunch(f.e, "soldier-1", s, os.ErrNotExist)
	if !uncertain || changed {
		t.Fatalf("second CheckLaunch = (%v, %v), want (true, false)", uncertain, changed)
	}
	// Persist LaunchUncertain and remove ident: Start resume must skip the seat (no double-spawn,
	// Launch preserved, Gen unchanged).
	noErr(t, os.Remove(tk.SeatDir("soldier-1").Ident()))
	noErr(t, store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), s))
	genBefore, spawnsBefore := s.Gen, len(f.host.spawned)
	_, err = Start(context.Background(), f.e, StartOpts{ID: "t1"})
	noErr(t, err)
	after, err := tk.seat("soldier-1")
	noErr(t, err)
	if len(f.host.spawned) != spawnsBefore || after.Gen != genBefore || !after.HasUncertainLaunch() {
		t.Fatalf("resume replayed uncertain pane seat: spawns %d->%d, gen %d->%d, launch %+v",
			spawnsBefore, len(f.host.spawned), genBefore, after.Gen, after.Launch)
	}
	// Once ident exists, Launch clears.
	uncertain, changed = tk.CheckLaunch(f.e, "soldier-1", s, nil)
	if uncertain || !changed || s.Launch != nil {
		t.Fatalf("ident-present CheckLaunch = (%v, %v), launch %+v; want (false, true, nil)", uncertain, changed, s.Launch)
	}
}

// TestReclaimAbandonedCreatingDir: an abandoned tasks/<id> dir with .creating and a dead owner
// is reclaimed cleanly by Start and DispatchQueue.
func TestReclaimAbandonedCreatingDir(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	probe := func(pid int) (proc.Ident, error) {
		if pid == 99999 {
			return proc.Ident{}, proc.ErrNoProcess
		}
		return proc.Ident{PID: pid, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu"}, nil
	}
	f.e.Sys.probe = probe
	dir := f.e.Home.Tasks("t1")
	noErr(t, os.MkdirAll(dir, 0o700))
	noErr(t, store.WriteYAML(filepath.Join(dir, creatingMarker), proc.Ident{PID: 99999, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu"}))

	// A start that dies while staging, its probe of itself the last step before the marker, has
	// published nothing at tasks/<id>; one whose probe of itself fails refuses and leaves nothing.
	// A seat that swaps the staged dir for a link to another dir of tasks/ while the probe runs
	// gets neither the marker there nor the link published as the task; the dir the seat moved
	// away is left empty, and the link stays.
	errCrash := errors.New("crash")
	victim, moved := f.e.Home.Tasks(".victim"), f.e.Home.Tasks(".moved")
	noErr(t, errors.Join(os.Mkdir(victim, 0o700), os.WriteFile(filepath.Join(victim, "keep"), []byte("x"), 0o600)))
	var seen []string
	for _, mode := range []string{"crash", "fails", "swapped"} {
		staged := ""
		f.e.Sys.probe = func(pid int) (proc.Ident, error) {
			if pid != os.Getpid() {
				return probe(pid)
			}
			if _, err := os.Lstat(f.e.Home.Tasks("s1")); !os.IsNotExist(err) {
				t.Fatalf("tasks/s1 while staging: %v, want none", err)
			}
			m, _ := filepath.Glob(f.e.Home.Tasks(".start.s1.*"))
			if m = slices.DeleteFunc(m, func(d string) bool { return slices.Contains(seen, d) }); len(m) != 1 {
				t.Fatalf("new staged dirs = %v, want one", m)
			}
			staged = m[0]
			seen = append(seen, staged)
			switch mode {
			case "crash":
				panic(errCrash)
			case "swapped":
				noErr(t, errors.Join(os.Rename(staged, moved), os.Symlink(filepath.Base(victim), staged)))
				return probe(pid)
			}
			return proc.Ident{}, errors.New("ps failed")
		}
		func() {
			defer func() {
				if r := recover(); r != nil && r != errCrash {
					panic(r)
				}
			}()
			_, err := f.start("s1")
			want(t, err, map[string]string{"fails": "ps failed", "swapped": "was replaced"}[mode])
		}()
		if _, err := os.Lstat(f.e.Home.Tasks("s1")); !os.IsNotExist(err) {
			t.Fatalf("tasks/s1 after %s: %v, want none", mode, err)
		}
		if _, err := os.Lstat(staged); os.IsNotExist(err) != (mode == "fails") {
			t.Fatalf("staged dir after %s: %v", mode, err)
		}
	}
	if v, _ := os.ReadDir(victim); len(v) != 1 || v[0].Name() != "keep" {
		t.Fatalf("the dir the link led to holds %v, want only keep", v)
	}
	if m, err := os.ReadDir(moved); err != nil || len(m) != 0 {
		t.Fatalf("the staged dir moved away holds %v (%v), want it empty", m, err)
	}
	// The crash's unmarked staged dir stays, as do a staged dir whose owner lives and a foreign
	// unmarked dir at a staging name; one whose owner is dead goes with the next start of its id.
	f.e.Sys.probe = func(pid int) (proc.Ident, error) {
		switch pid {
		case 99999:
			return proc.Ident{}, proc.ErrNoProcess
		case 4242:
			return proc.Ident{PID: pid, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu"}, nil
		}
		return probe(pid)
	}
	unmarked, _ := filepath.Glob(f.e.Home.Tasks(".start.s1.*"))
	live, dead := f.e.Home.Tasks(".start.s1.1"), f.e.Home.Tasks(".start.s1.2")
	for d, owner := range map[string]int{live: 4242, dead: 99999} {
		noErr(t, os.Mkdir(d, 0o700))
		noErr(t, store.WriteYAML(filepath.Join(d, creatingMarker), proc.Ident{PID: owner, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu"}))
	}
	foreign := f.e.Home.Tasks(".start.s1.x")
	noErr(t, os.Mkdir(foreign, 0o700))
	noErr(t, store.WriteYAML(filepath.Join(foreign, creatingMarker), proc.Ident{PID: 99999, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu"}))
	f.mustStart("s1")
	if _, err := os.Lstat(f.e.Home.Tasks("s1", creatingMarker)); !os.IsNotExist(err) {
		t.Fatalf(".creating marker survived after Start: %v", err)
	}
	for _, d := range append(unmarked, live, foreign) {
		if _, err := os.Lstat(d); err != nil {
			t.Fatalf("%s after start: %v, want it kept", d, err)
		}
	}
	if _, err := os.Lstat(dead); !os.IsNotExist(err) {
		t.Fatalf("staged dir of a dead owner after start: %v, want none", err)
	}
	f.e.Sys.probe = probe

	// DryRun must not delete the abandoned .creating directory.
	_, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: "do it", Project: "p", DryRun: true})
	noErr(t, err)
	if _, err := os.Lstat(filepath.Join(dir, creatingMarker)); err != nil {
		t.Fatalf("DryRun mutated abandoned .creating dir: %v", err)
	}

	tk, err := f.start("t1")
	noErr(t, err)
	if tk.ID != "t1" {
		t.Fatalf("started task id = %q, want t1", tk.ID)
	}
	if _, err := os.Lstat(filepath.Join(dir, creatingMarker)); !os.IsNotExist(err) {
		t.Fatalf(".creating marker survived after Start: %v", err)
	}

	// Child() and createStart also reclaim an abandoned .creating dir.
	f.boss("children: {layouts: [duo], depth: 1}\n")
	childDir := f.e.Home.Tasks("kid1")
	noErr(t, os.MkdirAll(childDir, 0o700))
	noErr(t, store.WriteYAML(filepath.Join(childDir, creatingMarker), proc.Ident{PID: 99999, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu"}))
	kid, err := Child(context.Background(), f.e, "boss/captain-1", StartOpts{ID: "kid1", Brief: "child work", Layout: "duo"})
	noErr(t, err)
	if kid.ID != "kid1" {
		t.Fatalf("child task id = %q, want kid1", kid.ID)
	}
	if _, err := os.Lstat(filepath.Join(childDir, creatingMarker)); !os.IsNotExist(err) {
		t.Fatalf(".creating marker survived after Child: %v", err)
	}

	// EnqueueBatch also reclaims an abandoned .creating dir.
	batchDir := f.e.Home.Tasks("b1")
	noErr(t, os.MkdirAll(batchDir, 0o700))
	noErr(t, store.WriteYAML(filepath.Join(batchDir, creatingMarker), proc.Ident{PID: 99999, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu"}))
	noErr(t, EnqueueBatch(f.e, "p", "", []QueueTask{{TaskRef: TaskRef{ID: "b1", UUID: "u-b1"}, Brief: "queued"}}))
	if _, err := os.Lstat(batchDir); !os.IsNotExist(err) {
		t.Fatalf("abandoned .creating dir survived EnqueueBatch: %v", err)
	}

	// A reclaim whose removal is cut short still frees the id: what stays is hidden and still
	// marked as the dead start's, so a later start of the id reclaims it.
	stuck := f.e.Home.Tasks("st1")
	noErr(t, errors.Join(os.MkdirAll(filepath.Join(stuck, "seats", "x"), 0o700), store.WriteYAML(filepath.Join(stuck, creatingMarker), proc.Ident{PID: 99999, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu"}), os.Chmod(filepath.Join(stuck, "seats"), 0o500)))
	t.Cleanup(func() {
		m, _ := filepath.Glob(f.e.Home.Tasks("*", "seats"))
		h, _ := filepath.Glob(f.e.Home.Tasks(".start.st1.*", "seats"))
		for _, d := range append(m, h...) {
			os.Chmod(d, 0o700)
		}
	})
	f.mustStart("st1")
	if m, _ := filepath.Glob(f.e.Home.Tasks(".start.st1.*", creatingMarker)); len(m) != 1 {
		t.Fatalf("marked hidden dirs %v, want the one a cut-short reclaim left", m)
	}

	// A .creating dir whose flock is held or whose owner lacks a start time is never reclaimed.
	heldDir := f.e.Home.Tasks("held1")
	noErr(t, os.MkdirAll(heldDir, 0o700))
	noErr(t, store.WriteYAML(filepath.Join(heldDir, creatingMarker), proc.Ident{PID: 99999, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu"}))
	lk, err := store.LockTasks(f.e.Home, []string{"held1"})
	noErr(t, err)
	defer lk.Unlock()
	if isAbandonedCreating(f.e, heldDir) {
		t.Fatal("isAbandonedCreating returned true while dir flock is held")
	}
	zeroDir := f.e.Home.Tasks("zero1")
	noErr(t, os.MkdirAll(zeroDir, 0o700))
	noErr(t, store.WriteYAML(filepath.Join(zeroDir, creatingMarker), proc.Ident{PID: 99999}))
	if isAbandonedCreating(f.e, zeroDir) {
		t.Fatal("isAbandonedCreating returned true for owner with zero Start")
	}

	// A marker the real makeStartDir publishes for a MaxProgram command line stays readable: kept
	// while its owner lives, reclaimed once it is dead.
	long := f.e.Home.Tasks("long1")
	f.e.Sys.probe = func(pid int) (proc.Ident, error) {
		id, err := probe(pid)
		id.Program = strings.Repeat("x", proc.MaxProgram)
		return id, err
	}
	run := NewUUID()
	if r, err := FindRun(f.e, "long1", run); err != nil || r.State != RunAbsent {
		t.Fatalf("FindRun with no start = %+v, %v; want absent", r, err)
	}
	// A start's dir is held from the moment it is at its id: no reader takes it for a stray.
	published := false
	once(f.e.Sys, afterStartDir, func() {
		published = true
		names, serr := strays(f.e)
		if _, err := Load(f.e, "long1"); !errors.As(err, new(*store.NoTask)) || serr != nil || slices.Contains(names, "long1") {
			t.Errorf("as the start's dir appears: Load %v, strays %v, %v; want no task and no stray", err, names, serr)
		}
	})
	made, held, err := makeStartDir(f.e, &Task{ID: "long1", dir: taskdir.Dir(long)}, StartOpts{})
	noErr(t, err)
	made.Close()
	// A start whose dir moves from its stage to its id while munsu looks is still seen.
	stage := f.e.Home.Tasks(stagePrefix("long1") + "1")
	noErr(t, os.Rename(long, stage))
	move := sync.OnceFunc(func() { noErr(t, os.Rename(stage, long)) })
	at(f.e.Sys, betweenCreatingLooks, move)
	if r, err := FindRun(f.e, "long1", run); err != nil || r.State != RunStarting {
		t.Errorf("FindRun as the start's dir moves to its id = %+v, %v; want starting", r, err)
	}
	move()
	store.Unflock(held)
	if !published {
		t.Fatal("the start's dir was never seen at its id")
	}
	if isAbandonedCreating(f.e, long) {
		t.Fatal("isAbandonedCreating returned true for a live owner with a MaxProgram command")
	}
	f.e.Sys.probe = func(int) (proc.Ident, error) { return proc.Ident{}, proc.ErrNoProcess }
	// One no start holds, its owner dead, stays a stray until it is reclaimed.
	if _, err := Load(f.e, "long1"); err == nil || !strings.Contains(err.Error(), "is not a task") {
		t.Fatalf("Load of a dead start's dir = %v, want not a task", err)
	}
	if !reclaimCreating(f.e, long) {
		t.Fatal("reclaimCreating kept a dead owner's marker for a MaxProgram command")
	}
}

// TestStartHeadlessPostStartFailureUncertain: when StartHeadless fails after proc.Start launched
// the child (e.g. Probe fails), seat.Launch transitions to LaunchUncertain instead of clearing.
func TestStartHeadlessPostStartFailureUncertain(t *testing.T) {
	f := newFixture(t)
	adapter := fakeHarness + "headless: {args: [-p], format: claude-stream-json}\n"
	noErr(t, os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(adapter), 0o600))
	bin := t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(bin, "fakeagent"), []byte("#!/bin/sh\nsleep 5\n"), 0o700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	noErr(t, os.WriteFile(f.e.Home.Layouts("head.yaml"), []byte(
		"name: head\nroles:\n"+
			"  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md, headless: true, worktree: git-worktree}\n"+
			"  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md, headless: true}\n"), 0o600))
	hk := argsKey(adapter, "", "")
	v, err := os.ReadFile(f.e.Home.Verified())
	noErr(t, err)
	noErr(t, os.WriteFile(f.e.Home.Verified(), []byte(string(v)+
		"- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+hk+", headless: true, writer: true}\n"+
		"- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+hk+", headless: true}\n"), 0o600))
	tk, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: "do it", Project: "p", Layout: "head"})
	noErr(t, err)
	selfPID := os.Getpid()
	f.e.Sys.probe = func(pid int) (proc.Ident, error) {
		if pid == selfPID {
			return proc.Ident{PID: pid, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu"}, nil
		}
		return proc.Ident{}, errors.New("probe failed after start")
	}
	f.e.Sys.kill = func(pid int, sig syscall.Signal) error {
		return syscall.Kill(pid, sig)
	}
	if _, err := StartHeadless(context.Background(), f.e, tk, "soldier-1"); err == nil {
		t.Fatalf("StartHeadless succeeded, want probe error")
	}
	s, err := tk.seat("soldier-1")
	noErr(t, err)
	if !s.HasUncertainLaunch() {
		t.Fatalf("Launch after post-start failure = %+v, want LaunchUncertain", s.Launch)
	}

	// Dynamic headless seat spawn respects the task's cost budget (blocking vs nearest valid).
	wr := tk.Layout.Roles["soldier"]
	wr.HandIn = false
	tk.Layout.Roles["worker"] = wr
	tk.Layout.Limits.MaxSeats, tk.Layout.Limits.MaxCostUSD = 4, 1.0
	s.Collected = s.Gen
	s.Usage = &taskdir.Usage{Runs: 1, CostUSD: 1.5}
	noErr(t, tk.dir.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), s))
	if _, _, _, err := tk.spawnPlan(f.e, "worker", taskdir.Lead, "munsu spawn t1 worker"); err == nil || !strings.Contains(err.Error(), "max_cost_usd") {
		t.Fatalf("spawnPlan over budget = %v, want max_cost_usd refusal", err)
	}
	s.Usage.CostUSD = 0.5
	noErr(t, tk.dir.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), s))
	if _, _, _, err := tk.spawnPlan(f.e, "worker", taskdir.Lead, "munsu spawn t1 worker"); err != nil {
		t.Fatalf("spawnPlan under budget = %v, want nil", err)
	}
}

// TestTreeFreshSpec verifies that tree passes Spec.Fresh=true only on fresh initial writer
// acquisition (adopt=false, fresh=true, no existing Tree.Path) and false on resume or non-fresh
// spawns (so resume/dynamic spawns still re-adopt or detect existing branches).
func TestTreeFreshSpec(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		adopt     bool
		fresh     bool
		wantFresh bool
	}{
		{"initial createStart writer", false, true, true},
		{"dynamic or non-fresh writer", false, false, false},
		{"resume writer", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tk := f.mustStart("t1")
			// Pre-create a second seat branch so git worktree add -b fails when Fresh=true,
			// while Fresh=false adopts the existing branch via for-each-ref.
			r := tk.Layout.Roles["soldier"]
			r.HandIn = false
			tk.Layout.Roles["worker"] = r
			noErr(t, tk.recordNoSync("worker-1"))
			git(t, f.primary, "branch", seatBranch("t1", "worker-1"), tk.BaseSha)
			s, err := tk.seat("worker-1")
			noErr(t, err)
			err = tk.tree(context.Background(), f.e, "worker-1", s, tc.adopt, tc.fresh)
			if tc.wantFresh {
				want(t, err, "already exists")
			} else {
				noErr(t, err)
			}
		})
	}
}

// TestCountLiveTasksFastPath: countLiveTasks fast-path matches munsu-written task.yaml and falls
// back to full YAML parsing on mismatched or corrupt task.yaml.
func TestCountLiveTasksFastPath(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.mustStart("t1")
	f.mustStart("t2")
	n, err := countLiveTasks(f.e)
	noErr(t, err)
	if n != 2 {
		t.Fatalf("countLiveTasks = %d, want 2", n)
	}
	badDir := f.e.Home.Tasks("t3")
	noErr(t, os.MkdirAll(badDir, 0o700))
	noErr(t, os.WriteFile(filepath.Join(badDir, "task.yaml"), []byte("id: other\n"), 0o600))
	if _, err := countLiveTasks(f.e); err == nil || !strings.Contains(err.Error(), "holds task other") {
		t.Fatalf("countLiveTasks with mismatched id: %v, want holds task other", err)
	}
	noErr(t, os.WriteFile(filepath.Join(badDir, "task.yaml"), []byte("id: t3\n: bad\n"), 0o600))
	if _, err := countLiveTasks(f.e); err == nil || !strings.Contains(err.Error(), "does not parse") {
		t.Fatalf("countLiveTasks with corrupt yaml: %v, want does not parse", err)
	}
}
