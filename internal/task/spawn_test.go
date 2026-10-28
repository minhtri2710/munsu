package task

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/store"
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
	os.WriteFile(f.e.Home.Path("layouts", "crew.yaml"), []byte(crew+limits), 0o600)
	if _, err := Start(f.e, StartOpts{ID: "t1", Brief: "do it", Project: f.project, Layout: "crew"}); err != nil {
		f.t.Fatal(err)
	}
}

// TestSpawnRefusals holds one blocking row and its nearest valid row per §4 Dynamic spawning
// limit. A refusal records and spawns nothing. With by "restart", the row restarts role (a
// seat) instead: a retired dynamic seat comes back only if it fits max_seats again, and a
// live one restarts even when full.
func TestSpawnRefusals(t *testing.T) {
	const fit = "limits: {max_seats: 4, max_depth: 1}\n"
	spawnAs := func(f *fixture, by string) {
		if _, err := Spawn(f.e, "t1", "worker", "", by, ""); err != nil {
			f.t.Fatal(err)
		}
	}
	spawnWorker := func(f *fixture) { spawnAs(f, "lead") }
	retire := func(f *fixture) {
		spawnWorker(f)
		if _, err := Stop(f.e, "t1", StopOpts{Seat: "worker-2", Discard: true}); err != nil {
			f.t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, limits string
		setup        func(f *fixture)
		by, role     string
		err, seat    string
		depth        int
	}{
		{"reader role", fit, nil, "lead", "reviewer", "role reviewer is a read or hand-in role, which is never spawned", "", 0},
		{"hand-in role", fit, nil, "lead", "soldier", "role soldier is a read or hand-in role, which is never spawned", "", 0},
		{"unknown role", fit, nil, "lead", "nope", "layout crew has no role nope; spawn one of its roles", "", 0},
		{"max_seats unset", "limits: {max_depth: 1}\n", nil, "lead", "worker", "layout crew sets no max_seats, so it spawns no seat; set limits.max_seats with munsu layout edit crew --file PATH, PATH holding the whole new layout, or with --editor; a task started after the edit gets it", "", 0},
		{"max_seats unset, built-in layout", "built-in fleet", nil, "lead", "captain", "layout fleet sets no max_seats, so it spawns no seat; set limits.max_seats with munsu layout edit fleet --file PATH, PATH holding the whole new layout, or with --editor; a task started after the edit gets it", "", 0},
		// The nearest valid row for each row above: a worker role with both limits set.
		{"worker role, limits set", fit, nil, "lead", "worker", "", "worker-2", 1},
		{"max_seats full", fit, spawnWorker, "lead", "worker", "4 seats fill max_seats 4; retire one with munsu stop t1 --seat worker-2", "", 0},
		{"max_seats filled by the layout's own seats", "limits: {max_seats: 3, max_depth: 1}\n", nil, "lead", "worker", "3 seats fill max_seats 3; only a spawned seat can be retired, and task t1 has none live; raise limits.max_seats with munsu layout edit crew --file PATH, PATH holding the whole new layout, or with --editor; a task started after the edit gets it", "", 0},
		{"slot freed by a retired seat, index not reused", fit, retire, "lead", "worker", "", "worker-3", 1},
		{"max_depth unset, the lead spawns at depth 1", "limits: {max_seats: 4}\n", nil, "lead", "worker", "", "worker-2", 1},
		{"chain past the default max_depth 1", "limits: {max_seats: 5}\n", spawnWorker, "worker-2", "worker", "a seat spawned by worker-2 would be at spawn depth 2, past max_depth 1 of layout crew; spawn it as the lead with munsu spawn t1 worker, at depth 1", "", 0},
		{"chain within the default max_depth 1", "limits: {max_seats: 5}\n", spawnWorker, "worker-1", "worker", "", "worker-3", 1},
		{"max_depth 0 written, the lead spawns at depth 1", "limits: {max_seats: 5, max_depth: 0}\n", nil, "lead", "worker", "", "worker-2", 1},
		{"chain past a written max_depth 0, read as 1", "limits: {max_seats: 5, max_depth: 0}\n", spawnWorker, "worker-2", "worker", "a seat spawned by worker-2 would be at spawn depth 2, past max_depth 1 of layout crew; spawn it as the lead with munsu spawn t1 worker, at depth 1", "", 0},
		{"chain past a written max_depth 2", "limits: {max_seats: 9, max_depth: 2}\n", func(f *fixture) { spawnWorker(f); spawnAs(f, "worker-2") }, "worker-3", "worker", "a seat spawned by worker-3 would be at spawn depth 3, past max_depth 2 of layout crew; spawn it as the lead with munsu spawn t1 worker, at depth 1", "", 0},
		{"chain within a written max_depth 2", "limits: {max_seats: 9, max_depth: 2}\n", spawnWorker, "worker-2", "worker", "", "worker-3", 2},
		{"three-link chain records depth 3", "limits: {max_seats: 9, max_depth: 3}\n", func(f *fixture) { spawnWorker(f); spawnAs(f, "worker-2") }, "worker-3", "worker", "", "worker-4", 3},
		{"restart of a retired seat when full", fit, func(f *fixture) { retire(f); spawnWorker(f) }, "restart", "worker-2", "4 seats fill max_seats 4", "", 0},
		{"restart of a retired seat after a slot frees", fit, retire, "restart", "worker-2", "", "worker-2", 1},
		{"restart of a live seat when full", fit, spawnWorker, "restart", "worker-2", "", "worker-2", 1},
		{"host over max_load", fit, func(f *fixture) { f.load(1, 2, nil) }, "lead", "worker", "host_busy: load 2.00 per CPU is over max_load 1; wait for the host to quiet down, then run munsu spawn t1 worker", "", 0},
		{"host under max_load", fit, func(f *fixture) { f.load(1, 0.5, nil) }, "lead", "worker", "", "worker-2", 1},
		{"restart while the host is over max_load", fit, func(f *fixture) { spawnWorker(f); f.load(1, 2, nil) }, "restart", "worker-2", "", "worker-2", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if name, ok := strings.CutPrefix(tc.limits, "built-in "); ok {
				if _, err := Start(f.e, StartOpts{ID: "t1", Brief: "do it", Project: f.project, Layout: name, Harness: "fake"}); err != nil {
					t.Fatal(err)
				}
			} else {
				f.crew(tc.limits)
			}
			if tc.setup != nil {
				tc.setup(f)
			}
			before, _ := Load(f.e, "t1")
			spawned := len(f.host.spawned)
			seat, err := tc.role, error(nil)
			if tc.by == "restart" {
				err = Restart(f.e, "t1", tc.role, false, "", "")
			} else {
				seat, err = Spawn(f.e, "t1", tc.role, "", tc.by, "")
			}
			want(t, err, tc.err)
			after, _ := Load(f.e, "t1")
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

// TestSpawnedSeat: a spawned worker's branch forks from the hand-in seat's tip, its -m text
// reaches only its own brief, and a dead spawned seat respawns on resume, as does one whose
// spawn stopped before its seat.yaml, still with its own brief. A spawn without -m never takes
// the brief an unrecorded spawn left.
func TestSpawnedSeat(t *testing.T) {
	f := newFixture(t)
	f.crew("limits: {max_seats: 6, max_depth: 1}\n")
	tk, _ := Load(f.e, "t1")
	hand, _ := tk.seat("soldier-1")
	os.WriteFile(filepath.Join(hand.Tree.Path, "h.txt"), []byte("h\n"), 0o644)
	git(t, hand.Tree.Path, "add", "h.txt")
	git(t, hand.Tree.Path, "commit", "-q", "-m", "h")
	tip := git(t, hand.Tree.Path, "rev-parse", "HEAD")
	if _, err := Spawn(f.e, "t1", "worker", "take the parser", "lead", ""); err != nil {
		t.Fatal(err)
	}
	w, _ := tk.seat("worker-2")
	if got := git(t, w.Tree.Path, "rev-parse", "HEAD"); got != tip || w.Branch != "munsu/t1-worker-2" {
		t.Fatalf("worker-2 at %s on %s, want the hand-in tip %s", got, w.Branch, tip)
	}
	// The static worker forked from the hand-in branch at start, before this commit.
	if w1, _ := tk.seat("worker-1"); git(t, w1.Tree.Path, "rev-parse", "HEAD") != tk.BaseSha {
		t.Fatal("worker-1 did not fork from the hand-in branch at start")
	}
	brief, _ := os.ReadFile(f.execs["worker-2"].env["MUNSU_BRIEF"])
	shared, _ := os.ReadFile(filepath.Join(tk.dir, "brief.md"))
	if !strings.HasPrefix(string(brief), string(shared)) || !strings.HasSuffix(string(brief), "take the parser\n") || strings.Contains(string(shared), "parser") {
		t.Fatalf("worker-2 brief %q", brief)
	}
	os.MkdirAll(tk.seatDir("worker-3", "seat.yaml"), 0o700)
	if _, err := Spawn(f.e, "t1", "worker", "take the lexer", "lead", ""); err == nil {
		t.Fatal("worker-3 spawned over a seat.yaml directory")
	}
	os.Remove(tk.seatDir("worker-3", "seat.yaml"))
	f.host.state["t1/worker-2"] = pane.Dead
	f.host.spawned = nil
	if _, err := Start(f.e, StartOpts{ID: "t1"}); err != nil || !slices.Equal(f.host.spawned, []string{"t1/worker-2", "t1/worker-3"}) {
		t.Fatalf("resume respawned %v: %v", f.host.spawned, err)
	}
	if b := f.execs["worker-3"].env["MUNSU_BRIEF"]; b != tk.seatDir("worker-3", "brief.md") {
		t.Fatalf("half-spawned worker-3 runs with brief %s", b)
	}
	os.MkdirAll(tk.seatDir("worker-4"), 0o700)
	os.WriteFile(tk.seatDir("worker-4", "brief.md"), []byte("stale\n"), 0o600)
	if _, err := Spawn(f.e, "t1", "worker", "", "lead", ""); err != nil || f.execs["worker-4"].env["MUNSU_BRIEF"] != filepath.Join(tk.dir, "brief.md") {
		t.Fatalf("worker-4 runs with brief %s: %v", f.execs["worker-4"].env["MUNSU_BRIEF"], err)
	}
}

// TestHostBusySparesResumeAndRounds: max_load gates only new work, so a resume and a round's
// readers still spawn while the host is over it (§3 Start, §4).
func TestHostBusySparesResumeAndRounds(t *testing.T) {
	f := newFixture(t)
	tk := f.mustStart("t1")
	f.work(tk)
	f.load(1, 2, nil)
	if _, _, err := Review(f.e, "t1", ""); err != nil {
		t.Fatal(err)
	}
	f.host.state["t1/soldier-1"] = pane.Dead
	if _, err := Start(f.e, StartOpts{ID: "t1"}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"t1/soldier-1", "t1/reviewer-1.r1", "t1/reviewer-2.r1", "t1/soldier-1"}; !slices.Equal(f.host.spawned, want) {
		t.Fatalf("spawned %v, want %v", f.host.spawned, want)
	}
}

// TestUserPrompts: start appends each config prompts file to the roles it names, after the
// role's own prompt, and leaves other roles alone.
func TestUserPrompts(t *testing.T) {
	f := newFixture(t)
	os.MkdirAll(f.e.Home.Path("prompts"), 0o700)
	os.WriteFile(f.e.Home.Path("prompts", "rules.md"), []byte("keep it small\n"), 0o600)
	os.WriteFile(f.e.Home.Path("prompts", "style.md"), []byte("gofmt\n"), 0o600)
	f.e.Config.Prompts = []store.Prompt{{File: "rules.md", Roles: []string{"soldier", "reviewer"}}, {File: "style.md", Roles: []string{"soldier", "captain"}}}
	tk := f.mustStart("t1")
	for role, extra := range map[string]string{"soldier": "\n## rules.md\n\nkeep it small\n\n## style.md\n\ngofmt\n", "reviewer": "\n## rules.md\n\nkeep it small\n"} {
		own, _ := layout.Prompt(role+".md", "")
		got, _ := os.ReadFile(filepath.Join(tk.dir, "roles", role+".md"))
		if len(own) == 0 || string(got) != string(own)+extra {
			t.Errorf("roles/%s.md = %q, want its prompt then %q", role, got, extra)
		}
	}
}

// TestSeatEnvBriefUnchecked: a seat brief that cannot be checked fails the env; only a
// missing one falls back to the task brief.
func TestSeatEnvBriefUnchecked(t *testing.T) {
	f := newFixture(t)
	tk := f.mustStart("t1")
	s, _ := tk.seat("soldier-1")
	a, err := harness.Load(s.Harness, f.e.Home.Path("harnesses"))
	if err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(tk.seatDir("soldier-1"))
	os.WriteFile(tk.seatDir("soldier-1"), nil, 0o600)
	_, err = tk.seatEnv(f.e, "soldier-1", s, a, tk.harnessSpawn("soldier-1", s))
	want(t, err, "brief.md: not a directory")
}

// TestTreeReaderRound: a reader's tree is cut only for a seat of the open round; restart
// refuses an ended round's reader first, so tree is called directly.
func TestTreeReaderRound(t *testing.T) {
	for _, tc := range []struct{ seat, err string }{
		{"reviewer-1.r1", "reader t1/reviewer-1.r1 is not in the open round"},
		{"reviewer-1.r2", ""},
	} {
		f := newFixture(t)
		tk := f.mustStart("t1")
		f.work(tk)
		for range 2 {
			if _, _, err := Review(f.e, "t1", ""); err != nil {
				t.Fatal(err)
			}
		}
		s, err := tk.seat(tc.seat)
		if err != nil {
			t.Fatal(err)
		}
		want(t, tk.tree(f.e, tc.seat, s), tc.err)
	}
}
