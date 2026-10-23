package cli

import (
	"fmt"
	"io"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

func (a *app) checkCmd() *cobra.Command {
	return &cobra.Command{Use: "check", Short: "Validate every user file in ~/.munsu offline", Args: args(0, 0),
		// check reports a config.yaml that does not parse, so it skips open.
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(*cobra.Command, []string) error {
			h, err := store.Open()
			if err != nil {
				return err
			}
			errs, warns := task.CheckFiles(h)
			a.emit(map[string][]string{"errors": append([]string{}, errs...), "warnings": append([]string{}, warns...)}, func(w io.Writer) {
				for _, e := range errs {
					fmt.Fprintln(w, ui.Bad(e))
				}
				for _, s := range warns {
					fmt.Fprintln(w, ui.Warn("warning: ")+s)
				}
				if len(errs)+len(warns) == 0 {
					fmt.Fprintln(w, ui.Good("no problems"))
				}
			})
			if len(errs) > 0 {
				return fmt.Errorf("check found %d errors; fix them, then run munsu check", len(errs))
			}
			return nil
		}}
}

func (a *app) gcCmd() *cobra.Command {
	var older time.Duration
	var dry bool
	c := &cobra.Command{Use: "gc", Short: "Remove the state of tasks stopped longer ago than --older", Args: args(0, 0),
		RunE: func(*cobra.Command, []string) error {
			gone, err := task.GC(a.e, older, dry)
			verb := map[bool]string{true: "would remove", false: "removed"}[dry]
			a.emit(map[string]any{"removed": append([]string{}, gone...), "dry_run": dry}, func(w io.Writer) {
				for _, g := range gone {
					fmt.Fprintf(w, "%s %s\n", verb, a.e.Home.Path("tasks", ".done", g))
				}
				if len(gone) == 0 {
					fmt.Fprintln(w, ui.Dim("no stopped task is old enough"))
				}
			})
			return err
		}}
	c.Flags().DurationVar(&older, "older", 30*24*time.Hour, "remove tasks stopped longer ago than this")
	c.Flags().BoolVar(&dry, "dry-run", false, "print what would be removed, remove nothing")
	return c
}
