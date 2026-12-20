package cli

import (
	"cmp"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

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

func (a *app) adoptCmd() *cobra.Command {
	o := task.AdoptOpts{Wait: 5 * time.Minute}
	c := &cobra.Command{Use: "adopt <pane>", Short: "Take over an agent pane's conversation as a munsu seat", Args: args(1, 1), GroupID: "seat",
		Long: "Take over the conversation the agent in pane <pane> of your own tmux server runs, its id or session:window.pane as munsu discover lists it, as a seat of task --task: a new seat of --role, a role munsu spawn spawns, or the seat --seat, whose process has ended, as munsu restart restarts it. " +
			"The seat runs as every seat does, in its own tree with munsu's hooks and fence, and resumes that session; a reader's role is refused, since a round's readers start fresh. " +
			"Adopt refuses an unverified harness, one with no session to resume, a pane mid-turn or showing a dialog, and a session it cannot name: claude's is read from claude's record of the pane's process, pi's needs --session, and pi resumes only in the dir it ran in, so a pi pane is adopted only as a writer of a direct project whose primary is that dir. " +
			"The pane's process must end first: with --close adopt closes the pane, after reading it still runs the process it checked; without it adopt waits up to --wait for you to end it. Either way it goes on only once that process is gone, and changes nothing while it still runs. A pane with a draft in its prompt is not idle. --dry-run prints what it would do.",
		Example: `munsu adopt %3 --task fix.login --seat soldier-1 --dry-run
munsu adopt %3 --task fix.login --seat soldier-1 --close
munsu adopt main:1.0 --task fix.api --role soldier --session 0b6f…`,
		RunE: func(c *cobra.Command, as []string) error {
			if o.ID == "" {
				return fmt.Errorf("adopt needs the task: run munsu adopt %s --task <id>", as[0])
			}
			o.Pane = as[0]
			if !o.DryRun {
				if err := a.ready(); err != nil {
					return err
				}
			}
			ad, err := task.Adopt(c.Context(), a.e, o)
			if err != nil {
				return err
			}
			addr := o.ID + "/" + ad.Seat
			closes := map[bool]string{true: "closes pane " + ad.Where, false: "waits for pane " + ad.Where + " to end"}[ad.Closes]
			a.emit(map[string]any{"seat": addr, "harness": ad.Harness, "session": ad.Session, "cwd": ad.Cwd, "pane": ad.Pane, "pid": ad.Fg.PID, "dry_run": o.DryRun}, func(w io.Writer) {
				if o.DryRun {
					fmt.Fprintf(w, "%s would resume %s session %s in %s; it %s (pid %d)\n", ui.Bold(addr), ad.Harness, ad.Session, ad.Cwd, closes, ad.Fg.PID)
					return
				}
				fmt.Fprintf(w, "%s %s %s\n", ui.Bold(addr), ui.Good("adopted"), ui.Dim(fmt.Sprintf("(%s session %s, from %s)", ad.Harness, ad.Session, ad.Where)))
			})
			if !o.DryRun {
				a.next("munsu attach " + addr)
			}
			return nil
		}}
	c.Flags().StringVar(&o.ID, "task", "", "the live task the seat joins")
	c.Flags().StringVar(&o.Role, "role", "", "a role munsu spawn spawns, for a new seat")
	c.Flags().StringVar(&o.Seat, "seat", "", "a seat of the task whose process has ended, to restart with the conversation")
	c.Flags().StringVar(&o.Session, "session", "", "the session id, when munsu cannot read it from the pane's process")
	c.Flags().BoolVar(&o.Close, "close", false, "close the pane once its process is still the one checked")
	c.Flags().BoolVar(&o.DryRun, "dry-run", false, "print what adopt would do, and change nothing")
	c.Flags().DurationVar(&o.Wait, "wait", o.Wait, "how long to wait for the pane's process to end, without --close")
	c.MarkFlagsMutuallyExclusive("role", "seat")
	c.MarkFlagsOneRequired("role", "seat")
	return c
}

func (a *app) observeCmd() *cobra.Command {
	var id, as string
	var off bool
	c := &cobra.Command{Use: "observe <pane>", Short: "Show an agent pane munsu did not launch in a task, read-only", Args: args(1, 1), GroupID: "seat",
		Long: "Show the pane <pane> of your own tmux server, its id or session:window.pane as munsu discover lists it, in task --task as observed/<name>: munsu ls, the dashboard and the workbench list it as observed and munsu attach <id>/<name> selects its window. " +
			"munsu did not launch it, so it is no seat: munsu types, rings, restarts and closes nothing there, and send, restart, stop --seat and hold refuse it. " +
			"While its pane runs another process in the foreground it reads gone, and it is never bound to that process. With --off, <pane> is <id>/<name>, whose entry is dropped; the pane is left as it is. Stopping the task drops its entries with it.",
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
