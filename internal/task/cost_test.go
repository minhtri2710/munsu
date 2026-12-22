package task

import (
	"errors"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestCost reads spend across runs: a reused id is a run of its own, no seat's runs count twice,
// a window holds the runs that ended in it, a pane seat is unmetered rather than free, and a run
// with no run record is not placed in a window.
func TestCost(t *testing.T) {
	t.Parallel()
	h := store.Home{Root: t.TempDir()}
	e := Env{Home: h}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ly := "name: m\nroles:\n  soldier: {count: 1, access: write, hand_in: true, prompt: soldier.md, headless: true}\n  reviewer: {count: 1, access: read, prompt: reviewer.md}\n"
	type seat struct {
		name, role, harness string
		u                   *taskdir.Usage
		gen, collected      int
		ran                 []taskdir.Usage
		ago                 []time.Duration
	}
	mk := func(dir, id, uuid, project, limits string, seats ...seat) {
		t.Helper()
		d := taskdir.Dir(dir)
		noErr(t, errors.Join(os.MkdirAll(dir, 0o700), store.WriteYAML(d.TaskYAML(), Task{ID: id, UUID: uuid, Project: project, Host: "tmux"}),
			os.WriteFile(d.LayoutYAML(), []byte(ly+limits), 0o600)))
		for _, s := range seats {
			st := &taskdir.Seat{Role: s.role, Harness: s.harness, Gen: s.gen, Collected: s.collected, Usage: s.u}
			if s.gen > s.collected {
				st.Launch = &taskdir.Launch{Gen: s.gen, State: "running"}
			}
			noErr(t, errors.Join(os.MkdirAll(string(d.Seat(s.name)), 0o700), store.WriteYAML(d.Seat(s.name).SeatYAML(), st)))
			for i, u := range s.ran {
				_, err := d.AppendEvent(taskdir.Event{Kind: taskdir.EventHeadlessCompleted, Seat: s.name, Gen: i + 1, Harness: s.harness, Time: now.Add(-s.ago[i]), Usage: &u})
				noErr(t, err)
			}
		}
	}
	run := func(c float64) taskdir.Usage {
		return taskdir.Usage{InputTokens: 10, OutputTokens: 5, CostUSD: c, Runs: 1}
	}
	// t1's first start stopped 9 days ago; its id is live again as u-1, over its cost cap, with a
	// pane reviewer.
	mk(h.Tasks("t1"), "t1", "u-0", "app", "", seat{name: "soldier-1", role: "soldier", harness: "claude", gen: 1, collected: 1,
		u: &taskdir.Usage{InputTokens: 10, OutputTokens: 5, CostUSD: 1, Runs: 1}, ran: []taskdir.Usage{run(1)}, ago: []time.Duration{10 * 24 * time.Hour}})
	stopAt := now.Add(-9 * 24 * time.Hour)
	noErr(t, IndexDone(e, "t1."+strconv.FormatInt(stopAt.Unix(), 10)))
	noErr(t, os.Rename(h.Tasks("t1"), h.Done("t1."+strconv.FormatInt(stopAt.Unix(), 10))))
	mk(h.Tasks("t1"), "t1", "u-1", "app", "limits: {max_cost_usd: 0.25}\n",
		seat{name: "soldier-1", role: "soldier", harness: "claude", gen: 2, collected: 2, u: &taskdir.Usage{InputTokens: 20, OutputTokens: 10, CostUSD: 0.3, Runs: 2},
			ran: []taskdir.Usage{run(0.1), run(0.2)}, ago: []time.Duration{48 * time.Hour, time.Hour}},
		seat{name: "reviewer-1.r1", role: "reviewer", harness: "codex"})
	// t2 has a run that did not report its cost, a run with no record and one not yet counted.
	mk(h.Tasks("t2"), "t2", "u-2", "web", "limits: {max_tokens: 1000}\n", seat{name: "soldier-1", role: "soldier", harness: "codex", gen: 3, collected: 2,
		u: &taskdir.Usage{InputTokens: 7, Runs: 2, CostIncomplete: 1}, ran: []taskdir.Usage{{InputTokens: 7, Runs: 1, CostIncomplete: 1}}, ago: []time.Duration{2 * time.Hour}})

	type row struct {
		key  string
		cost float64
		runs int
	}
	for _, c := range []struct {
		name, q             string
		rows                []row
		unmetered, unplaced int
		uncollected         int
		budget              map[string]Budget
		note                string
	}{
		{"every run by task, each id reuse its own row", "", []row{{"t1", 1, 1}, {"t1", 0.3, 2}, {"t2", 0, 2}}, 1, 0, 1,
			map[string]Budget{"u-0": BudgetNone, "u-1": BudgetCostSpent, "u-2": BudgetPending}, ""},
		{"a week leaves out the run that stopped before it", "window=7d", []row{{"t1", 0.3, 2}, {"t2", 0, 1}}, 1, 1, 1, nil, "1 run counted with no run record"},
		{"a day by harness", "window=24h&by=harness", []row{{"claude", 0.2, 1}, {"codex", 0, 1}}, 1, 1, 1, nil, ""},
		{"one project by seat", "project=web&by=seat", []row{{"t2/soldier-1", 0, 2}}, 0, 0, 1, nil, ""},
		{"one harness by project", "harness=claude&by=project", []row{{"app", 1.3, 3}}, 0, 0, 0, nil, ""},
		{"one task's runs", "task=t1", []row{{"t1", 1, 1}, {"t1", 0.3, 2}}, 1, 0, 0, nil, ""},
	} {
		q, _ := url.ParseQuery(c.q)
		f, err := ParseCost(q)
		noErr(t, err)
		rep, err := Cost(e, f, now)
		noErr(t, err)
		var got []row
		var sum taskdir.Usage
		for _, g := range rep.Groups {
			got = append(got, row{g.Key, g.Usage.CostUSD, g.Usage.Runs})
			sum = sum.Add(g.Usage)
		}
		for _, w := range c.rows {
			found := false
			for _, g := range got {
				found = found || (g.key == w.key && g.runs == w.runs && g.cost > w.cost-1e-9 && g.cost < w.cost+1e-9)
			}
			if !found {
				t.Errorf("%s: groups %v, want %v", c.name, got, c.rows)
			}
		}
		if len(got) != len(c.rows) || sum != rep.Total {
			t.Errorf("%s: groups %v sum %+v, total %+v", c.name, got, sum, rep.Total)
		}
		if rep.Unmetered != c.unmetered || rep.Unplaced != c.unplaced || rep.Total.Uncollected != c.uncollected {
			t.Errorf("%s: unmetered %d unplaced %d uncollected %d, want %d %d %d", c.name, rep.Unmetered, rep.Unplaced, rep.Total.Uncollected, c.unmetered, c.unplaced, c.uncollected)
		}
		for _, r := range rep.Runs {
			if b, ok := c.budget[r.UUID]; ok && r.Budget != b {
				t.Errorf("%s: %s budget %q, want %q", c.name, r.UUID, r.Budget, b)
			}
		}
		if c.note != "" && !strings.Contains(strings.Join(rep.Notes, "\n"), c.note) {
			t.Errorf("%s: notes %q, want %q", c.name, rep.Notes, c.note)
		}
	}
	for q, bad := range map[string]bool{"window=1y": true, "by=round": true, "task=a/b": true, "window=30d&by=seat": false} {
		v, _ := url.ParseQuery(q)
		if _, err := ParseCost(v); (err != nil) != bad {
			t.Errorf("ParseCost(%s) = %v, want refused %v", q, err, bad)
		}
	}
}
