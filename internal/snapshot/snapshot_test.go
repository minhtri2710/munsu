package snapshot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

func TestBuildSingleIDFastPaths(t *testing.T) {
	home := store.Home{Root: t.TempDir()}
	cfg := &config.Config{Defaults: config.Defaults{Host: "tmux"}, Projects: map[string]config.Project{"app": {Path: "/src/app"}}}
	e := task.Env{
		Home:    home,
		Config:  cfg,
		Plugins: plugin.Open(home, cfg, nil, nil),
		Host:    func(string) (pane.Host, error) { return nil, nil },
	}
	in := In{ServiceStep: func(string, beat.Beat) string { return "" }}

	writeTask := func(dir, id string, headless bool) {
		t.Helper()
		l, err := layout.Load("solo", t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if headless {
			r := l.Roles["soldier"]
			r.Headless = true
			l.Roles["soldier"] = r
		}
		d := taskdir.Dir(dir)
		if err := os.MkdirAll(string(d), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := store.WriteYAML(d.TaskYAML(), task.Task{ID: id, UUID: "u-" + id, Project: "app", Host: "tmux", BaseBranch: "main", Lead: pane.LeadAddr("%1"), Plugins: []string{}}); err != nil {
			t.Fatal(err)
		}
		if err := store.WriteYAML(d.LayoutYAML(), l); err != nil {
			t.Fatal(err)
		}
	}

	// Live headless task with an exit reason already recorded for Gen 1, and an ident pointing at
	// the current (alive) process: live.state must short-circuit to SeatDead without probing.
	writeTask(home.Tasks("t1"), "t1", true)
	sd := taskdir.Dir(home.Tasks("t1")).Seat("soldier-1")
	if err := os.MkdirAll(string(sd), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteYAML(sd.SeatYAML(), taskdir.Seat{Role: "soldier", Harness: "claude", Gen: 1}); err != nil {
		t.Fatal(err)
	}
	if id, err := proc.Probe(os.Getpid()); err == nil {
		if err := store.WriteYAML(sd.Ident(), id); err != nil {
			t.Fatal(err)
		}
	}
	if err := sd.KeepExit(1, taskdir.ExitedOwn); err != nil {
		t.Fatal(err)
	}

	// An older record in tasks/.done/ for t1.
	if err := task.IndexDone(task.Env{Home: home}, "t1.100"); err != nil {
		t.Fatal(err)
	}
	writeTask(home.Done("t1.100"), "t1", false)

	// Unreadable sibling dir under tasks/: single-ID Build must not scan it (layout has no children).
	if err := os.MkdirAll(home.Tasks("sibling"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home.Tasks("sibling"), "task.yaml"), []byte("id: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Full single-ID Build populates Older and marks exited headless seat SeatDead without probing.
	full, err := Build(e, in, "t1", "")
	if err != nil || len(full.Tasks) != 1 {
		t.Fatalf("full Build: %v %+v", err, full.Tasks)
	}
	if len(full.Tasks[0].Older) != 1 {
		t.Fatalf("full Build Older = %+v, want 1", full.Tasks[0].Older)
	}
	if len(full.Tasks[0].Seats) != 1 || full.Tasks[0].Seats[0].State != SeatDead || full.Tasks[0].Seats[0].Exit == "" {
		t.Fatalf("full Build seat = %+v, want SeatDead with exit", full.Tasks[0].Seats)
	}

	// A uuid reads that run: the live one, an older record, and none for a uuid no run has.
	for _, c := range []struct{ uuid, state, err string }{{"u-t1", "live", ""}, {"u-t1-old", "stopped", ""}, {"u-none", "", "no task t1"}} {
		if c.uuid == "u-t1-old" {
			if err := store.WriteYAML(taskdir.Dir(home.Done("t1.100")).TaskYAML(), task.Task{ID: "t1", UUID: "u-t1-old", Project: "app", Host: "tmux", Plugins: []string{}}); err != nil {
				t.Fatal(err)
			}
		}
		in := in
		in.UUID = c.uuid
		s, err := Build(e, in, "t1", "")
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("uuid %s: err %v, want %q", c.uuid, err, c.err)
			}
			continue
		}
		if err != nil || len(s.Tasks) != 1 || s.Tasks[0].State != c.state || s.Tasks[0].UUID != c.uuid || s.Tasks[0].Run == nil || s.Tasks[0].Run.UUID != c.uuid {
			t.Errorf("uuid %s: %v %+v", c.uuid, err, s.Tasks)
		}
	}

	// Compact single-ID Build skips task.Records (Older is nil).
	cin := in
	cin.Compact = true
	comp, err := Build(e, cin, "t1", "")
	if err != nil || len(comp.Tasks) != 1 {
		t.Fatalf("compact Build: %v %+v", err, comp.Tasks)
	}
	if comp.Tasks[0].Older != nil {
		t.Fatalf("compact Build Older = %+v, want nil", comp.Tasks[0].Older)
	}

	// Compact Build handles nil e.Plugins without panicking or calling Configured.
	eNil := e
	eNil.Plugins = nil
	compNil, err := Build(eNil, cin, "t1", "")
	if err != nil || len(compNil.Tasks) != 1 {
		t.Fatalf("compact Build nil Plugins: %v %+v", err, compNil.Tasks)
	}
	if comp.Tasks[0].Delivery != nil {
		t.Fatalf("compact Build Delivery = %+v, want nil when task has no plugins", comp.Tasks[0].Delivery)
	}

	// A symlink at spawning/<seat> must NOT be short-circuited as ENOENT; Claimed rejects it as SeatUnknown.
	sp := taskdir.Dir(home.Tasks("t1")).Spawning("soldier-1")
	if err := os.MkdirAll(filepath.Dir(sp), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home.Tasks("t1"), "task.yaml"), sp); err != nil {
		t.Fatal(err)
	}
	symSnap, err := Build(e, cin, "t1", "")
	if err != nil || len(symSnap.Tasks) != 1 || len(symSnap.Tasks[0].Seats) != 1 {
		t.Fatalf("symlink spawning Build: %v %+v", err, symSnap.Tasks)
	}
	if symSnap.Tasks[0].Seats[0].State != SeatUnknown {
		t.Fatalf("symlink spawning seat state = %q, want %q", symSnap.Tasks[0].Seats[0].State, SeatUnknown)
	}
}
