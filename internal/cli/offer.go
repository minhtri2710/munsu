package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

// offer is what this home could start for a project when it was asked. It reserves nothing: the
// start decides again under its own locks. A part it cannot read is unknown with why, never free,
// and it names no path.
type offer struct {
	At       time.Time `json:"at"`
	Project  string    `json:"project"`
	Recorded bool      `json:"recorded"`
	Watcher  string    `json:"watcher"`
	// Load is loadOK, or why max_load refuses new work.
	Load    string       `json:"load"`
	Tasks   offerTasks   `json:"tasks"`
	Budgets offerBudgets `json:"budgets"`
	// Plan is the layout a start would use, each role with the harnesses it would run.
	Plan      *startPlan    `json:"plan,omitempty"`
	PlanError string        `json:"plan_error,omitempty"`
	Harnesses []harnessCaps `json:"harnesses"`
}

const loadOK = "ok"

// offerTasks is the live tasks against max_tasks, 0 being no limit.
type offerTasks struct {
	Known bool `json:"known"`
	Live  int  `json:"live"`
	Max   int  `json:"max"`
}

// offerBudgets is the project's and workspace's caps; Known with no scope is no cap. PaneCap is
// whether any cap, a task's or seat's too, makes a start refuse a pane, whose spend is unmetered.
type offerBudgets struct {
	Known   bool               `json:"known"`
	Scopes  []task.BudgetScope `json:"scopes"`
	PaneCap bool               `json:"pane_cap"`
}

func (a *app) offerCmd() *cobra.Command {
	var project, lay, harn string
	c := &cobra.Command{Use: "offer", Hidden: true, GroupID: "task", Args: args(0, 0),
		Short: "Say what this home could start now",
		Long: "Say what this home could start now for a project: whether it is recorded, the watcher, live tasks and load against their limits, budgets, and each adapter's capabilities. " +
			"It is advisory, reserves nothing and starts nothing; munsu dispatch asks each machine for it.",
		Example: "munsu offer --project app\nmunsu offer --project app --layout solo --harness codex --json",
		RunE: func(*cobra.Command, []string) error {
			if project == "" {
				return errors.New("an offer is for one project; pass --project")
			}
			o := a.homeOffer(project, lay, harn)
			a.emit(o, func(w io.Writer) {
				reasons, notes := o.judge(wanted{})
				fmt.Fprintln(w, ui.Bold("offer for "+project), ui.Dim("at "+ui.Time(o.At)+", advisory"))
				fmt.Fprintln(w, " "+verdictLine(reasons, notes))
			})
			return nil
		}}
	c.Flags().StringVar(&project, "project", "", "project name from config.yaml")
	c.Flags().StringVar(&lay, "layout", "", "layout name; default: the project's")
	c.Flags().StringVar(&harn, "harness", "", "harness for roles that set none")
	return c
}

// homeOffer is this home's offer for project with these start flags.
func (a *app) homeOffer(project, lay, harn string) *offer {
	e, cfg := a.e, a.e.Config
	o := &offer{At: time.Now().UTC(), Project: project, Recorded: cfg.Projects[project].Path != "", Load: cmp.Or(task.Busy(e), loadOK)}
	o.Watcher, _ = beat.Readiness(e.Home, proc.Probe, time.Now())
	live, err := task.LiveTasks(e)
	o.Tasks = offerTasks{Known: err == nil, Live: live, Max: cfg.MaxTasks}
	scopes, err := task.ProjectBudgets(e, project)
	o.Budgets = offerBudgets{Known: err == nil, Scopes: nonNil(scopes),
		PaneCap: slices.ContainsFunc([]config.Budget{cfg.Budgets.Workspace, cfg.Projects[project].Budget, cfg.Budgets.Task, cfg.Budgets.Seat}, config.Budget.Set)}
	name := cmp.Or(lay, cfg.Layout(project))
	switch l, err := layout.Load(name, e.Home.Layouts()); {
	case errors.Is(err, layout.ErrNoLayout):
		o.PlanError = fmt.Sprintf("it has no layout %q", name)
	case err != nil:
		o.PlanError = fmt.Sprintf("its layout %q does not load; run munsu check there", name)
	default:
		o.Plan = planOf(l.Apply(cfg, project))
		for i, r := range o.Plan.Roles {
			if len(r.Harness) == 0 && harn != "" {
				o.Plan.Roles[i].Harness = []string{harn}
			}
		}
	}
	names, err := harness.Adapters.List(e.Home.Harnesses())
	if err != nil {
		// No adapter is listed then, so every role's is missing.
		names = nil
	}
	o.Harnesses = make([]harnessCaps, len(names))
	for i, n := range names {
		ad, err := harness.Load(n, e.Home.Harnesses())
		o.Harnesses[i] = capsOf(n, ad, err)
		if err != nil {
			o.Harnesses[i].Invalid = "its file does not load; run munsu check there"
		}
	}
	return o
}

// wanted is what a dispatch asks of the roles its start launches.
type wanted struct {
	needs []string
	mode  string
}

// judge is every reason o cannot take the start, and what is worth knowing when it can. Only what
// o states counts: a missing or unknown part is a reason.
func (o *offer) judge(w wanted) (reasons, notes []string) {
	no := func(f string, as ...any) {
		if s := fmt.Sprintf(f, as...); !slices.Contains(reasons, s) {
			reasons = append(reasons, s)
		}
	}
	if !o.Recorded {
		no("project %s is not recorded there; run munsu init in its checkout", o.Project)
	}
	if o.Watcher != beat.WatcherReady {
		no("its watcher is %s", cmp.Or(o.Watcher, beat.WatcherUnknown))
	}
	if o.Load != loadOK {
		no("%s", cmp.Or(o.Load, "its load is unknown"))
	}
	switch t := o.Tasks; {
	case !t.Known:
		no("its live tasks are unknown; run munsu doctor there")
	case t.Max > 0 && t.Live >= t.Max:
		notes = append(notes, fmt.Sprintf("max_tasks is full (%d of %d), so the start would queue", t.Live, t.Max))
	}
	if !o.Budgets.Known {
		no("its budgets are unknown; run munsu doctor there")
	}
	for _, b := range o.Budgets.Scopes {
		if b.State != task.BudgetUnder {
			no("its %s budget is %s", b.Scope, cmp.Or(string(b.State), "unknown"))
		}
	}
	if o.Plan == nil {
		no("%s", cmp.Or(o.PlanError, "its layout is unknown"))
		return reasons, notes
	}
	launched := 0
	for _, r := range o.Plan.Roles {
		read := r.Access == layout.AccessRead
		if r.Count <= 0 || read && o.Plan.OnDemand {
			continue
		}
		if len(r.Harness) == 0 {
			no("role %s sets no harness; pass --harness", r.Role)
		}
		mode := harness.ModeOf(r.Headless)
		launch := !read || o.Plan.Council
		if launch {
			launched++
			if w.mode != "" && w.mode != mode {
				no("role %s runs in mode %s", r.Role, mode)
			}
			if mode == harness.ModePane && (o.Budgets.PaneCap || len(o.Budgets.Scopes) > 0) {
				no("role %s runs in a pane, which a budget there refuses", r.Role)
			}
		}
		if !launch && mode == harness.ModePane && o.Budgets.PaneCap {
			notes = append(notes, fmt.Sprintf("role %s runs in a pane, so a budget there will refuse its review rounds", r.Role))
		}
		for _, h := range r.Harness {
			i := slices.IndexFunc(o.Harnesses, func(hc harnessCaps) bool { return hc.Harness == h })
			switch {
			case i < 0:
				no("it has no harness %s", h)
				continue
			case o.Harnesses[i].Invalid != "":
				no("harness %s: %s", h, o.Harnesses[i].Invalid)
				continue
			case !o.Harnesses[i].Installed:
				no("harness %s is not installed", h)
			}
			caps := o.Harnesses[i].Modes[mode]
			if len(caps) == 0 {
				no("harness %s has no %s mode", h, mode)
				continue
			}
			for _, need := range w.needs {
				state := harness.CapUnknown
				if k := slices.IndexFunc(caps, func(c harness.Capability) bool { return c.Name == need }); k >= 0 {
					state = caps[k].State
				}
				if launch && state != harness.CapSupported {
					no("%s is %s for %s in mode %s", need, state, h, mode)
				}
			}
		}
	}
	if launched == 0 {
		no("its layout launches no seat")
	}
	return reasons, notes
}

func verdictLine(reasons, notes []string) string {
	if len(reasons) > 0 {
		return ui.Mark(ui.Failed, "not eligible: "+strings.Join(reasons, "; "))
	}
	return ui.Mark(ui.OK, strings.Join(append([]string{"eligible"}, notes...), "; "))
}
