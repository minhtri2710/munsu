package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/schedule"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

func (a *app) scheduleCmd() *cobra.Command {
	var s schedule.Spec
	var file string
	add := &cobra.Command{Use: "add <name>", Short: "Add a cron automation", Long: "Add the cron automation <name>: at each --cron time it starts a task in --project from the -m or --brief text. The harness its roles run is settled and stored now, as no one is there to ask at a fire.", Example: "munsu schedule add daily --cron '@daily' --project app -m 'review changes'", Args: args(1, 1), RunE: func(cmd *cobra.Command, as []string) error {
		if a.e.Seat != "" {
			return errors.New("munsu schedule add runs outside a seat; " + task.Step(a.e.Up(), "ask %s"))
		}
		s.Name = as[0]
		if cmd.Flags().Changed("message") == cmd.Flags().Changed("brief") {
			return fmt.Errorf("provide exactly one of -m or --brief")
		}
		if file != "" {
			b, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			s.Brief = string(b)
		}
		var pick func([]string) (string, error)
		if a.prompt {
			pick = a.pick
		}
		s, err := schedule.Add(a.e, s, pick)
		if err != nil {
			return err
		}
		a.emit(s, func(w io.Writer) {
			fmt.Fprintf(w, "schedule %s added; it runs %s\n", esc.Strip(s.Name), cmp.Or(esc.Strip(s.Harness), "the harness each role names"))
		})
		return nil
	}}
	add.Flags().StringVar(&s.Cron, "cron", "", "five-field cron expression or @daily, @hourly, @weekly, @monthly, @yearly")
	add.Flags().StringVar(&s.Project, "project", "", "project name from config.yaml")
	add.Flags().StringVar(&s.Layout, "layout", "", "layout override")
	add.Flags().StringVar(&s.Harness, "harness", "", "harness for roles with no harness set; without it, resolved now as munsu start would")
	add.Flags().StringVarP(&s.Brief, "message", "m", "", "task brief")
	add.Flags().StringVar(&file, "brief", "", "read task brief from file")
	add.Flags().BoolVar(&s.Paused, "paused", false, "create paused")
	ls := &cobra.Command{Use: "ls", Short: "List schedules and their run state", Example: "munsu schedule ls --json", Args: args(0, 0), RunE: func(*cobra.Command, []string) error {
		entries, err := schedule.List(a.e.Home, time.Now())
		if err != nil {
			return err
		}
		a.emit(entries, func(w io.Writer) { fmt.Fprintln(w, a.scheduleTable(entries)) })
		// The list is whole, but a schedule that does not load fails it, so a script sees it.
		var bad []string
		for _, e := range entries {
			if e.Error != "" {
				bad = append(bad, "schedule "+esc.Line(e.Name)+": "+esc.Line(e.Error)+"; "+a.scheduleFix(e))
			}
		}
		if len(bad) > 0 {
			return errors.New(strings.Join(bad, "\n"))
		}
		return nil
	}}
	run := &cobra.Command{Use: "run <name>", Short: "Fire a schedule now, even when paused", Long: "Fire the schedule <name> now, even when paused.", Example: "munsu schedule run daily", Args: args(1, 1), RunE: func(cmd *cobra.Command, as []string) error {
		if a.e.Seat != "" {
			return errors.New("munsu schedule run runs outside a seat; " + task.Step(a.e.Up(), "ask %s"))
		}
		name := as[0]
		if _, err := schedule.Load(a.e.Home, name); err != nil {
			return err
		}
		if err := a.ready(); err != nil {
			return err
		}
		start := a.startSchedule
		if start == nil {
			start = schedule.TaskStarter(a.e)
		}
		st, err := (schedule.Engine{Home: a.e.Home, Now: time.Now, Start: start, Live: func(id string) bool { return task.IsTask(a.e.Home, id) }}).Fire(cmd.Context(), name, true, nil)
		a.emit(st, func(w io.Writer) {
			fmt.Fprintf(w, "schedule %s task=%s skipped=%t %s\n", esc.Strip(name), esc.Strip(st.LastTask), st.Skipped, esc.Strip(st.LastError))
		})
		return err
	}}
	// edit runs change on schedule name and reports it as action.
	edit := func(action, short string, change func(store.Home, string, *string) error) *cobra.Command {
		return &cobra.Command{Use: action + " <name>", Short: short, Long: short + ": <name> is its name, as munsu schedule ls lists it.", Example: "munsu schedule " + action + " daily", Args: args(1, 1), RunE: func(_ *cobra.Command, as []string) error {
			if err := a.leadOnly("schedule " + action); err != nil {
				return err
			}
			name := as[0]
			if err := change(a.e.Home, name, nil); err != nil {
				return err
			}
			a.emit(map[string]any{"name": name, "action": action}, func(w io.Writer) { fmt.Fprintf(w, "schedule %s %s\n", esc.Strip(name), action) })
			return nil
		}}
	}
	rm := edit("rm", "Remove a schedule", schedule.Remove)
	return group("schedule", "Cron scheduled automations", "munsu schedule add daily --cron '@daily' --project app -m 'review changes'", add, ls, rm, edit("pause", "Pause a schedule", schedule.Pause), edit("resume", "Resume a schedule", schedule.Resume), run)
}

// scheduleFix is the step past entry e, whose spec does not load: rm when rm takes its name,
// else the file itself, which esc.Line keeps told apart from every other file.
func (a *app) scheduleFix(e schedule.Entry) string {
	if schedule.ValidateName(e.Name) == nil {
		return "fix it, or remove it with munsu schedule rm " + e.Name
	}
	return "fix or remove " + esc.Line(a.e.Home.Schedules(e.Name+".yaml"))
}

func (a *app) scheduleTable(entries []schedule.Entry) string {
	r := a.r()
	rows := make([][]string, 0, len(entries))
	for _, e := range entries {
		next := ui.Time(e.Next)
		switch {
		case e.Error != "":
			next = "invalid: " + esc.Line(e.Error) + "; " + a.scheduleFix(e)
		case e.Paused:
			next = "paused"
		}
		last := "never"
		if !e.LastFire.IsZero() {
			last = ui.Time(e.LastFire)
		}
		// Each stored text is one escaped line; next is built of such lines.
		cell := esc.Line
		rows = append(rows, []string{ui.Bold(cell(e.Name)), cell(e.Cron), cell(e.Project), strconv.FormatBool(e.Paused), next,
			last, cell(e.LastTask), cell(e.LastError)})
	}
	return strings.Join([]string{r.Header("schedule ls", task.Count(len(entries), "schedule")), "",
		r.Table([]string{"NAME", "CRON", "PROJECT", "PAUSED", "NEXT FIRE", "LAST FIRE", "LAST TASK", "LAST ERROR"}, rows)}, "\n")
}
