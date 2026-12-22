package task

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/taskdir"
)

// Cost reads what headless runs spent across runs, as ls --spend reads one: a seat's count is its
// spend, and its journal's headless.completed events say when each run ended. A run is one start
// of a task id, named by its uuid, so a reused id is a run of its own and no run counts twice.
// A pane seat's spend is not metered: it is unknown, never zero.
const (
	// costStopped is the most stopped runs one report reads.
	costStopped = 100
	costName    = 100
)

// CostWindows are the windows a report selects runs by; "all" is every counted run.
var CostWindows = []string{"all", "24h", "7d", "30d"}

// CostGroups are what a report groups spend by.
var CostGroups = []string{"task", "project", "harness", "seat"}

var costSpan = map[string]time.Duration{"24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour}

// CostFilter is what a cost report keeps: runs of a project and task id, spend of a harness, in a
// window, grouped by By.
type CostFilter struct {
	Project string `json:"project,omitempty"`
	Task    string `json:"task,omitempty"`
	Harness string `json:"harness,omitempty"`
	Window  string `json:"window"`
	By      string `json:"by"`
}

// ParseCost is the filter of query q: project, task, harness, window and by; a value no filter
// can take is a refusal naming it.
func ParseCost(q url.Values) (CostFilter, error) {
	f := CostFilter{Project: q.Get("project"), Task: q.Get("task"), Harness: q.Get("harness"), Window: cmp.Or(q.Get("window"), "all"), By: cmp.Or(q.Get("by"), "task")}
	switch {
	case f.Task != "" && ValidateID(f.Task) != nil:
		return f, fmt.Errorf("task %q is not a task id", f.Task)
	case len(f.Project) > costName || len(f.Harness) > costName:
		return f, fmt.Errorf("project and harness take a name of at most %d bytes", costName)
	case !slices.Contains(CostWindows, f.Window):
		return f, fmt.Errorf("window %q is not one of %s", f.Window, strings.Join(CostWindows, ", "))
	case !slices.Contains(CostGroups, f.By):
		return f, fmt.Errorf("by %q is not one of %s", f.By, strings.Join(CostGroups, ", "))
	}
	return f, nil
}

// CostRow is the spend of one group. Unmetered counts its pane seats, whose spend is unknown;
// Unplaced its runs counted with no run record, so not placed in a window and left out of it.
type CostRow struct {
	Key       string        `json:"key"`
	UUID      string        `json:"uuid,omitempty"`
	Usage     taskdir.Usage `json:"usage"`
	Unmetered int           `json:"unmetered,omitempty"`
	Unplaced  int           `json:"unplaced,omitempty"`
}

// CostRun is one run's spend: Usage what the filter selects of it, Spent all of it, which its
// layout's caps count. Budget is where Spent stands against those caps, "" for none: a cap
// refuses a new round, headless spawn or restart, and stops no seat already running.
type CostRun struct {
	Task       string        `json:"task"`
	UUID       string        `json:"uuid"`
	Project    string        `json:"project"`
	Live       bool          `json:"live"`
	Stopped    time.Time     `json:"stopped,omitzero"`
	Usage      taskdir.Usage `json:"usage"`
	Spent      taskdir.Usage `json:"spent"`
	Budget     Budget        `json:"budget,omitempty"`
	MaxCostUSD float64       `json:"max_cost_usd,omitempty"`
	MaxTokens  int64         `json:"max_tokens,omitempty"`
	Unmetered  []string      `json:"unmetered,omitempty"`
	Unplaced   int           `json:"unplaced,omitempty"`
	// Unreadable is why some of the run's spend cannot be read, which leaves it out of Usage.
	Unreadable string `json:"unreadable,omitempty"`
}

// CostReport is the spend of the runs a filter selects. From is the window's start, zero for
// all; Notes say what the report leaves out.
type CostReport struct {
	Filter    CostFilter    `json:"filter"`
	At        time.Time     `json:"at"`
	From      time.Time     `json:"from,omitzero"`
	Total     taskdir.Usage `json:"total"`
	Unmetered int           `json:"unmetered,omitempty"`
	Unplaced  int           `json:"unplaced,omitempty"`
	Groups    []CostRow     `json:"groups"`
	Runs      []CostRun     `json:"runs"`
	Notes     []string      `json:"notes,omitempty"`
}

// costLine is one part of a run's spend, of one seat and harness.
type costLine struct {
	seat, harness string
	u             taskdir.Usage
	unmetered     bool
	unplaced      int
}

// Cost is the report of f at now: the live runs and the newest stopped ones. With a window a run
// counts the runs its journal says ended in it, and a run not yet counted, which runs now; without
// one, each seat's count, as ls --spend totals it.
func Cost(e Env, f CostFilter, now time.Time) (CostReport, error) {
	rep := CostReport{Filter: f, At: now, Groups: []CostRow{}, Runs: []CostRun{}}
	if d, ok := costSpan[f.Window]; ok {
		rep.From = now.Add(-d)
	}
	runs, notes, err := costRuns(e, f, rep.From)
	if err != nil {
		return rep, err
	}
	rep.Notes = notes
	groups := map[string]*CostRow{}
	for _, t := range runs {
		run, lines := costOf(t, rep.From)
		if !run.Live {
			run.Stopped = t.stoppedAt
		}
		for _, l := range lines {
			if f.Harness != "" && l.harness != f.Harness {
				continue
			}
			key, uuid := t.Project, ""
			switch f.By {
			case "task":
				key, uuid = t.ID, t.UUID
			case "harness":
				key = cmp.Or(l.harness, "unknown")
			case "seat":
				key, uuid = t.ID+"/"+l.seat, t.UUID
			}
			g := groups[key+"\x00"+uuid]
			if g == nil {
				g = &CostRow{Key: key, UUID: uuid}
				groups[key+"\x00"+uuid] = g
			}
			switch {
			case l.unmetered:
				g.Unmetered++
				rep.Unmetered++
				run.Unmetered = append(run.Unmetered, l.seat)
			default:
				g.Usage, run.Usage, rep.Total = g.Usage.Add(l.u), run.Usage.Add(l.u), rep.Total.Add(l.u)
				g.Unplaced, run.Unplaced, rep.Unplaced = g.Unplaced+l.unplaced, run.Unplaced+l.unplaced, rep.Unplaced+l.unplaced
			}
		}
		rep.Runs = append(rep.Runs, run)
	}
	for _, k := range slices.Sorted(maps.Keys(groups)) {
		rep.Groups = append(rep.Groups, *groups[k])
	}
	slices.SortStableFunc(rep.Groups, func(a, b CostRow) int { return cmp.Compare(b.Usage.CostUSD, a.Usage.CostUSD) })
	if n := len(slices.DeleteFunc(slices.Clone(rep.Runs), func(r CostRun) bool { return r.Unreadable == "" })); n > 0 {
		rep.Notes = append(rep.Notes, fmt.Sprintf("%s cannot be read whole, so the total is a floor", Plural(n, "1 run's spend", fmt.Sprintf("%d runs' spend", n))))
	}
	if rep.Unplaced > 0 {
		rep.Notes = append(rep.Notes, fmt.Sprintf("%s counted with no run record, so not placed in the window and left out of it", Count(rep.Unplaced, "run")))
	}
	return rep, nil
}

// costTask is a run a report reads: its task, and when a stopped one stopped.
type costTask struct {
	*Task
	stoppedAt time.Time
}

// costRuns is the runs a report reads: each live run of f's project and task, then the newest
// stopped ones, at most costStopped, back to from; notes say what it leaves out.
func costRuns(e Env, f CostFilter, from time.Time) (runs []costTask, notes []string, err error) {
	ts, bad, err := Scan(e)
	if err != nil {
		return nil, nil, err
	}
	if len(bad) > 0 {
		notes = append(notes, fmt.Sprintf("%s not load, so their spend is left out; munsu doctor names the step", Plural(len(bad), "1 task dir does", fmt.Sprintf("%d task dirs do", len(bad)))))
	}
	seen := map[string]bool{}
	keep := func(t *Task, at time.Time) {
		if t.UUID != "" && !seen[t.UUID] && (f.Project == "" || t.Project == f.Project) && (f.Task == "" || t.ID == f.Task) {
			seen[t.UUID] = true
			runs = append(runs, costTask{t, at})
		}
	}
	for _, t := range ts {
		keep(t, time.Time{})
	}
	// A run spends before it stops: one that stopped before from spent nothing in the window.
	cut := fmt.Sprintf("only the newest %d stopped runs are read", costStopped)
	if f.Task != "" {
		recs, rerr := Records(e, f.Task)
		if rerr != nil {
			notes = append(notes, "the stopped runs of "+f.Task+" cannot be read: "+rerr.Error())
		}
		for i := range recs {
			if i == costStopped {
				notes = append(notes, cut)
				break
			}
			if !from.IsZero() && recs[i].At.Before(from) {
				break
			}
			if r, lerr := record(e, f.Task, recs, i); lerr == nil {
				keep(r.Task, r.At)
			} else {
				notes = append(notes, "a stopped run of "+f.Task+" does not load, so its spend is left out")
			}
		}
		return runs, notes, nil
	}
	page, more, aerr := Archive(e, 0, costStopped)
	if aerr != nil {
		return runs, append(notes, "tasks/.done cannot be read, so stopped runs are left out: "+aerr.Error()), nil
	}
	unread := 0
	for _, a := range page {
		if !from.IsZero() && a.At.Before(from) {
			more = false
			break
		}
		if a.Err != nil {
			unread++
			continue
		}
		keep(a.t, a.At)
	}
	if unread > 0 {
		notes = append(notes, fmt.Sprintf("%s not load, so its spend is left out", Plural(unread, "1 stopped run does", fmt.Sprintf("%d stopped runs do", unread))))
	}
	if more {
		notes = append(notes, cut+"; filter by task for an older one")
	}
	return runs, notes, nil
}

// costOf is run t's spend as lines, from from on when it is not zero, and the run with what
// spent it whole and where that stands against its caps.
func costOf(t costTask, from time.Time) (CostRun, []costLine) {
	run := CostRun{Task: t.ID, UUID: t.UUID, Project: t.Project, Live: t.stoppedAt.IsZero(), MaxCostUSD: t.Layout.Limits.MaxCostUSD, MaxTokens: t.Layout.Limits.MaxTokens}
	seats, err := t.seatCosts()
	var errs []error
	if err != nil {
		errs = append(errs, err)
	}
	var lines []costLine
	for _, c := range seats {
		switch {
		case c.Err != nil:
		case c.Spent != nil:
			run.Spent = run.Spent.Add(*c.Spent)
		case !c.Headless:
			lines = append(lines, costLine{seat: c.Name, harness: c.Harness, unmetered: true})
		}
	}
	run.Budget = BudgetOf(t.Layout.Limits, run.Spent)
	if err != nil && run.Budget != BudgetNone {
		run.Budget = BudgetUnreadable
	}
	if from.IsZero() {
		for _, c := range seats {
			if c.Err == nil && c.Spent != nil {
				lines = append(lines, costLine{seat: c.Name, harness: c.Harness, u: *c.Spent})
			}
		}
	} else {
		evs, rerr := t.dir.ReadEvents(0)
		if rerr != nil {
			errs = append(errs, rerr)
		}
		counted := map[string]int{}
		for _, ev := range evs {
			if ev.Kind != taskdir.EventHeadlessCompleted || ev.Usage == nil {
				continue
			}
			counted[ev.Seat] += ev.Usage.Runs
			if !ev.Time.Before(from) {
				lines = append(lines, costLine{seat: ev.Seat, harness: ev.Harness, u: *ev.Usage})
			}
		}
		for _, c := range seats {
			if c.Err != nil || c.Spent == nil {
				continue
			}
			if c.Spent.Uncollected > 0 {
				lines = append(lines, costLine{seat: c.Name, harness: c.Harness, u: taskdir.Usage{Uncollected: c.Spent.Uncollected}})
			}
			if n := c.Spent.Runs - counted[c.Name]; n > 0 && rerr == nil {
				lines = append(lines, costLine{seat: c.Name, harness: c.Harness, unplaced: n})
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		run.Unreadable = err.Error()
	}
	return run, lines
}
