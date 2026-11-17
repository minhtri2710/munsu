package cli

import (
	"io"
	"strings"

	"github.com/minhtri2710/munsu/internal/dashboard"
	"github.com/spf13/cobra"
)

func (a *app) dashboardCmd() *cobra.Command {
	return &cobra.Command{Use: "dashboard", Short: "Live view of tasks and seats; keys run attach, send, review, restart and stop", Args: args(0, 0), Annotations: opens(openReport), GroupID: "task",
		Example: `munsu dashboard`,
		Long:    "Live view of tasks and seats on a terminal; without one it prints munsu ls. Keys: " + dashboard.KeyHelp() + ".",
		RunE: func(c *cobra.Command, _ []string) error {
			if !a.tty {
				return a.lsCmd().RunE(c, nil)
			}
			return dashboard.Run(dashboard.Deps{Home: a.e.Home, Labels: a.labels(), Snapshot: a.snapshot, Run: a.quiet, Runner: a.runner})
		}}
}

// quiet runs one munsu command with in as its stdin and its output discarded, so the dashboard's
// keys take the commands' own paths and never read the terminal the dashboard holds.
func (a *app) quiet(in string, args ...string) error {
	c := *a
	c.in, c.out, c.err, c.tty, c.prompt = strings.NewReader(in), io.Discard, io.Discard, false, false
	r := c.root()
	r.SetArgs(args)
	r.SetOut(io.Discard)
	r.SetErr(io.Discard)
	return r.Execute()
}
