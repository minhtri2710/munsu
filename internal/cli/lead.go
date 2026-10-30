package cli

import (
	"errors"
	"fmt"
	"math"

	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/spf13/cobra"
)

// errRang ends munsu lead bell with exit 2 once it printed the doorbell, the code a lead asset
// reads as mail waiting; run prints nothing more.
var errRang = exitError{errors.New("lead mail waiting"), 2}

// leadCmd is munsu lead, which runs a harness as the lead with munsu's lead assets, and its
// hidden bell, which those assets run (§6 Ring guards, §7 Harness config).
func (a *app) leadCmd() *cobra.Command {
	c := &cobra.Command{Use: "lead <harness>", Short: "Run a harness as the lead, woken for its mail",
		Args: args(1, math.MaxInt), RunE: func(_ *cobra.Command, as []string) error { return task.Lead(a.e, as[0], as[1:]) }}
	var wait bool
	bell := &cobra.Command{Use: "bell", Hidden: true, Args: args(0, 0), RunE: func(*cobra.Command, []string) error {
		if a.e.Seat != "" {
			return nil
		}
		ring := task.LeadBell
		if wait {
			ring = func(e task.Env) (bool, error) { return task.LeadWait(e, a.inboxPoll) }
		}
		rang, err := ring(a.e)
		if !rang {
			return err
		}
		fmt.Fprintln(a.err, pane.Doorbell)
		return errRang
	}}
	bell.Flags().BoolVar(&wait, "wait", false, "wait until a message is claimed or the lead exits")
	c.AddCommand(bell)
	return c
}
