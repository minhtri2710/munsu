package cli

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

func (a *app) formulaCmd() *cobra.Command {
	var opts task.StartOpts
	var vars []string
	run := &cobra.Command{Use: "run <name>", Short: "Instantiate a formula for the watcher to run",
		Long: "Instantiate the formula <name>, as munsu formula list names it, for the watcher to run; it prints the run's id.", Args: args(1, 1),
		Example: `munsu formula run release --project app --var version=1.2.0`,
		RunE: func(_ *cobra.Command, as []string) error {
			if a.e.Seat != "" {
				return errors.New("munsu formula run runs outside a seat; " + task.Step(a.e.Up(), "ask %s"))
			}
			if a.prompt {
				opts.Pick = a.pick
			}
			r, err := formula.Instantiate(a.e, as[0], vars, opts)
			if err != nil {
				return err
			}
			a.queued("the formula run waits")
			a.emitFormula(r)
			return nil
		}}
	run.Flags().StringVar(&opts.Project, "project", "", "project to run every step in")
	run.Flags().StringVar(&opts.Harness, "harness", "", "harness for roles with no harness set")
	run.Flags().StringArrayVar(&vars, "var", nil, "set a formula variable (name=value, repeatable)")
	c := group("formula", "Define and run dependency workflows", `munsu formula list
munsu formula run release --project app --var version=1.2.0`, run,
		&cobra.Command{Use: "list", Short: "List formulas", Args: args(0, 0), Annotations: opens(openHome),
			Example: `munsu formula list`,
			RunE: func(*cobra.Command, []string) error {
				names, err := formula.List(a.e.Home)
				if err != nil {
					return err
				}
				a.emit(names, func(w io.Writer) {
					if len(names) == 0 {
						fmt.Fprintln(w, "No formulas in", a.e.Home.Formulas())
					}
					for _, name := range names {
						fmt.Fprintln(w, name)
					}
				})
				return nil
			}},
		&cobra.Command{Use: "show <name>", Short: "Validate and show a formula definition", Long: "Validate and show the formula definition <name>.", Args: args(1, 1), Annotations: opens(openHome),
			Example: `munsu formula show release`,
			RunE: func(_ *cobra.Command, as []string) error {
				d, err := formula.Load(a.e.Home, as[0])
				if err != nil {
					return err
				}
				b, err := yaml.Marshal(d)
				if err != nil {
					return err
				}
				a.emit(d, func(w io.Writer) { fmt.Fprint(w, esc.Strip(string(b))) })
				return nil
			}},
		&cobra.Command{Use: "status <run-id>", Short: "Show the steps and states of a run", Long: "Show the steps and states of the run <run-id>, which munsu formula run printed.", Args: args(1, 1), Annotations: opens(openHome),
			Example: `munsu formula status 838a01ea-7517-4c05-a4f8-c92aba805da1`,
			RunE: func(_ *cobra.Command, as []string) error {
				r, err := formula.ReadRun(a.e, as[0])
				if err != nil {
					return err
				}
				a.emitFormula(r)
				return nil
			}})
	c.GroupID = "task"
	return c
}

func (a *app) emitFormula(r *formula.Run) {
	a.emit(struct {
		*formula.Run
		State task.QueueState `json:"state"`
	}{r, r.State()}, func(w io.Writer) {
		fmt.Fprintf(w, "%s %s (%s): %s\n", r.ID, r.Formula, esc.OneLine(r.Project), r.State())
		for _, s := range r.Steps {
			fmt.Fprintf(w, "%s %s (%s)", s.ID, s.State, s.Task)
			if len(s.Needs) != 0 {
				fmt.Fprintf(w, " needs %s", strings.Join(s.Needs, ", "))
			}
			if s.Error != "" {
				fmt.Fprint(w, ": ", esc.OneLine(s.Error))
			}
			fmt.Fprintln(w)
		}
	})
}
