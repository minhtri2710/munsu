package task

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/pane"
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
// limit. A refusal records and spawns nothing.
func TestSpawnRefusals(t *testing.T) {
	const fit = "limits: {max_seats: 4, max_depth: 1}\n"
	spawnWorker := func(f *fixture) {
		if _, err := Spawn(f.e, "t1", "worker", "", "lead"); err != nil {
			f.t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, limits string
		setup        func(f *fixture)
		by, role     string
		err, seat    string
	}{
		{"reader role", fit, nil, "lead", "reviewer", "role reviewer is a read or hand-in role, which is never spawned", ""},
		{"hand-in role", fit, nil, "lead", "soldier", "role soldier is a read or hand-in role, which is never spawned", ""},
		{"chair", fit, nil, "lead", "chair", "layout crew has no role chair", ""},
		{"max_seats unset", "limits: {max_depth: 1}\n", nil, "lead", "worker", "layout crew sets no max_seats, so it spawns no seat", ""},
		{"max_depth unset", "limits: {max_seats: 4}\n", nil, "lead", "worker", "would be at spawn depth 1, past max_depth 0", ""},
		// The nearest valid row for each row above: a worker role with both limits set.
		{"worker role, limits set", fit, nil, "lead", "worker", "", "worker-2"},
		{"max_seats full", fit, spawnWorker, "lead", "worker", "4 seats fill max_seats 4; retire one with munsu stop t1 --seat S", ""},
		{"slot freed by a retired seat, index not reused", fit, func(f *fixture) {
			spawnWorker(f)
			if err := Stop(f.e, "t1", StopOpts{Seat: "worker-2", Discard: true}); err != nil {
				f.t.Fatal(err)
			}
		}, "lead", "worker", "", "worker-3"},
		{"chain past max_depth", "limits: {max_seats: 5, max_depth: 1}\n", spawnWorker, "worker-2", "worker", "a seat spawned by worker-2 would be at spawn depth 2, past max_depth 1", ""},
		{"chain within max_depth", "limits: {max_seats: 5, max_depth: 1}\n", spawnWorker, "worker-1", "worker", "", "worker-3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.crew(tc.limits)
			if tc.setup != nil {
				tc.setup(f)
			}
			before, _ := Load(f.e, "t1")
			spawned := len(f.host.spawned)
			seat, err := Spawn(f.e, "t1", tc.role, "", tc.by)
			want(t, err, tc.err)
			after, _ := Load(f.e, "t1")
			if tc.err != "" {
				if !maps.Equal(before.Dynamic, after.Dynamic) || len(f.host.spawned) != spawned {
					t.Fatalf("refusal recorded %v, spawned %v", after.Dynamic, f.host.spawned[spawned:])
				}
				return
			}
			if seat != tc.seat || f.host.spawned[len(f.host.spawned)-1] != "t1/"+seat || after.Dynamic[seat] != 1 {
				t.Fatalf("spawned %q %v, dynamic %v", seat, f.host.spawned, after.Dynamic)
			}
		})
	}
}

// TestSpawnedSeat: a spawned worker's branch forks from the hand-in seat's tip, its -m text
// reaches only its own brief, and a dead spawned seat respawns on resume.
func TestSpawnedSeat(t *testing.T) {
	f := newFixture(t)
	f.crew("limits: {max_seats: 4, max_depth: 1}\n")
	tk, _ := Load(f.e, "t1")
	hand, _ := tk.seat("soldier-1")
	os.WriteFile(filepath.Join(hand.Tree.Path, "h.txt"), []byte("h\n"), 0o644)
	git(t, hand.Tree.Path, "add", "h.txt")
	git(t, hand.Tree.Path, "commit", "-q", "-m", "h")
	tip := git(t, hand.Tree.Path, "rev-parse", "HEAD")
	if _, err := Spawn(f.e, "t1", "worker", "take the parser", "lead"); err != nil {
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
	f.host.state["t1/worker-2"] = pane.Dead
	f.host.spawned = nil
	if _, err := Start(f.e, StartOpts{ID: "t1"}); err != nil || !slices.Equal(f.host.spawned, []string{"t1/worker-2"}) {
		t.Fatalf("resume respawned %v: %v", f.host.spawned, err)
	}
}
