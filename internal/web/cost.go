package web

import (
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// costView is what headless runs spent as task.Cost reads it for the API's /v1/cost.
type costView struct {
	Report              task.CostReport
	Projects, Harnesses []string
}

// cost renders the spend of the runs ?project, task, harness, window and by select.
func (s *server) cost(w http.ResponseWriter, r *http.Request) {
	f, err := task.ParseCost(r.URL.Query())
	if err != nil {
		s.respond(w, r, http.StatusBadRequest, "Cost", "/cost", bad(err.Error(), "pick from the page's filters"))
		return
	}
	rep, err := task.Cost(task.Env{Home: s.cfg.Home}, f, time.Now())
	if err != nil {
		s.cfg.Log.Printf("web: read cost: %v", err)
		s.render(w, r, http.StatusInternalServerError, errorPage("Cost", "The cost report did not load; see munsu serve logs."))
		return
	}
	v := costView{Report: rep}
	projects, harnesses := map[string]bool{}, map[string]bool{}
	if env, cerr := s.cfg.Load(); cerr == nil && env.Config != nil {
		for name := range env.Config.Projects {
			projects[name] = true
		}
	}
	for _, run := range rep.Runs {
		projects[run.Project] = true
	}
	for _, g := range rep.Groups {
		if f.By == "harness" {
			harnesses[g.Key] = true
		}
	}
	if f.Harness != "" {
		harnesses[f.Harness] = true
	}
	v.Projects, v.Harnesses = sortedKeys(projects), sortedKeys(harnesses)
	s.render(w, r, http.StatusOK, costPage(v))
}

func windowLabel(w string) string {
	if w == "all" {
		return "all time"
	}
	return "last " + w
}

func sortedKeys(m map[string]bool) []string {
	var out []string
	for k := range m {
		if k != "" {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// usageCost is u's cost, "at least" when some of it is unknown, "unknown" when none of its runs
// reported one, as a run that did not report its cost spent something, and "none metered" with no
// headless run, which is not a measured zero.
func usageCost(u taskdir.Usage) string {
	switch {
	case u.Runs == 0 && u.Uncollected == 0:
		return "none metered"
	case u.Runs > 0 && u.CostIncomplete >= u.Runs && u.CostUSD == 0:
		return "unknown"
	case u.Incomplete():
		return fmt.Sprintf("≥ $%.4f", u.CostUSD)
	}
	return fmt.Sprintf("$%.4f", u.CostUSD)
}

// usageTokens is u's input and output tokens, "at least" when some are unknown.
func usageTokens(u taskdir.Usage) string {
	if u.Runs == 0 && u.Uncollected == 0 {
		return "none metered"
	}
	s := fmt.Sprintf("%d in · %d out", u.InputTokens, u.OutputTokens)
	if u.Incomplete() {
		s = "≥ " + s
	}
	return s
}

// budgetText is where a run stands against its layout's caps, which refuse new rounds, headless
// spawns and restarts past them and stop no run already going.
func budgetText(r task.CostRun) string {
	var caps string
	if r.MaxCostUSD > 0 {
		caps = fmt.Sprintf("max $%.4f", r.MaxCostUSD)
	}
	if r.MaxTokens > 0 {
		if caps != "" {
			caps += ", "
		}
		caps += fmt.Sprintf("max %d tokens", r.MaxTokens)
	}
	switch r.Budget {
	case task.BudgetNone:
		return "no cap"
	case task.BudgetUnder:
		return "under " + caps
	case task.BudgetCostSpent, task.BudgetTokensSpent:
		return "spent: " + caps + "; no new round or spawn"
	case task.BudgetPending:
		return "a run not yet counted; " + caps
	case task.BudgetUnreadable:
		return "spend unreadable; " + caps
	}
	return "spend not reported whole; " + caps
}

func budgetTone(b task.Budget) string {
	switch b {
	case task.BudgetCostSpent, task.BudgetTokensSpent:
		return "bad"
	case task.BudgetUnder, task.BudgetNone:
		return "quiet"
	}
	return "warn"
}

// spentStat is the board's KPI: what the live runs' headless seats spent, as ls reads each.
func spentStat(snap []snapshot.Task) string {
	var sum *taskdir.Usage
	for _, t := range snap {
		if t.State == "live" {
			sum = taskdir.Sum(sum, t.Usage)
		}
	}
	if sum == nil {
		return "none metered"
	}
	return usageCost(*sum)
}
