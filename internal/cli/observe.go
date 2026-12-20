package cli

import (
	"cmp"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

// foundPane is one pane munsu discover lists.
type foundPane struct {
	Pane    string `json:"pane"`
	ID      string `json:"id"`
	Where   string `json:"where"`
	PID     int    `json:"pid"`
	Start   string `json:"start"`
	Program string `json:"program"`
	Cwd     string `json:"cwd"`
	Adapter string `json:"adapter"`
	Owner   string `json:"owner,omitempty"`
}

func (a *app) discoverCmd() *cobra.Command {
	return &cobra.Command{Use: "discover", Short: "List the agent panes on your own tmux server", Args: args(0, 0), GroupID: "seat",
		Long: "List the panes on your own tmux server, the one your terminal is on, whose foreground program a harness adapter runs: each with its pane, its process and when it started, its cwd, the adapter, and what of munsu holds it, if anything. " +
			"munsu did not launch these panes, so it only reads them: munsu observe shows one in a task.",
		Example: `munsu discover
munsu discover --json`,
		RunE: func(*cobra.Command, []string) error {
			fs, err := task.Discover(a.e)
			if err != nil {
				return err
			}
			out := []foundPane{}
			for _, f := range fs {
				out = append(out, foundPane{Pane: f.Addr.String(), ID: f.ID, Where: esc.Strip(f.Where), PID: f.Fg.PID, Start: f.Fg.Start.Format("2006-01-02T15:04:05Z07:00"),
					Program: esc.OneLine(f.Fg.Program), Cwd: esc.Strip(f.Cwd), Adapter: f.Adapter, Owner: f.Owner})
			}
			a.emit(out, func(w io.Writer) {
				if len(out) == 0 {
					fmt.Fprintln(w, ui.Dim("no agent pane on your tmux server"))
				}
				for _, f := range out {
					fmt.Fprintf(w, "%s  %s  %s  %s\n", ui.Bold(f.ID), f.Adapter, ui.Dim(strings.Join([]string{f.Where, "pid " + strconv.Itoa(f.PID), ui.Tilde(f.Cwd)}, " · ")), ui.Dim(cmp.Or(f.Owner, "not observed")))
				}
			})
			return nil
		}}
}

func (a *app) observeCmd() *cobra.Command {
	var id, as string
	var off bool
	c := &cobra.Command{Use: "observe <pane>", Short: "Show an agent pane munsu did not launch in a task, read-only", Args: args(1, 1), GroupID: "seat",
		Long: "Show the pane <pane> of your own tmux server, its id or session:window.pane as munsu discover lists it, in task --task as observed/<name>: munsu ls, the dashboard and the workbench list it as observed and munsu attach <id>/<name> focuses it. " +
			"munsu did not launch it, so it is no seat: munsu types, rings, restarts and closes nothing there, and send, restart, stop --seat and hold refuse it. " +
			"Once its pane runs another process in the foreground it reads gone, and it is never bound again. With --off, <pane> is <id>/<name>, whose entry is dropped; the pane is left as it is. Stopping the task drops its entries with it.",
		Example: `munsu observe %3 --task fix.login
munsu observe main:1.0 --task fix.login --as claude
munsu observe --off fix.login/claude`,
		RunE: func(_ *cobra.Command, as_ []string) error {
			if off {
				if id != "" || as != "" {
					return fmt.Errorf("--off names its entry as <id>/<name>; drop --task and --as")
				}
				if err := task.Unobserve(a.e, as_[0]); err != nil {
					return err
				}
				a.emit(map[string]any{"observed": as_[0], "dropped": true}, func(w io.Writer) {
					fmt.Fprintf(w, "%s %s%s\n", ui.Bold(as_[0]), ui.Good("dropped"), ui.Dim("; its pane is left as it is"))
				})
				return nil
			}
			if id == "" {
				return fmt.Errorf("observe needs the task: run munsu observe %s --task <id>", as_[0])
			}
			name, o, err := task.Observe(a.e, id, as_[0], as)
			if err != nil {
				return err
			}
			addr := id + "/" + name
			a.emit(map[string]any{"observed": addr, "pane": o.Pane.String(), "pid": o.Ident.PID, "adapter": o.Adapter}, func(w io.Writer) {
				fmt.Fprintf(w, "%s %s %s\n", ui.Bold(addr), ui.Good("observed"), ui.Dim(fmt.Sprintf("(%s, pid %d); munsu reads it and types nothing into it", o.Where, o.Ident.PID)))
			})
			a.next("munsu attach " + addr)
			return nil
		}}
	c.Flags().StringVar(&id, "task", "", "the live task that shows the pane")
	c.Flags().StringVar(&as, "as", "", "the entry's name, by default its adapter's")
	c.Flags().BoolVar(&off, "off", false, "drop the entry <id>/<name>, leaving its pane as it is")
	return c
}
