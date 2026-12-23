package cli

import (
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

// pinFlags gives c --uuid and --gen; the func it returns reads them once c is parsed.
func (a *app) pinFlags(c *cobra.Command) func() (task.Pin, error) {
	var p task.Pin
	c.Flags().StringVar(&p.UUID, "uuid", "", "act only on this run of the task, as munsu inspect prints it")
	c.Flags().IntVar(&p.Gen, "gen", 0, "with --uuid, act only while the seat is at this generation")
	return func() (task.Pin, error) {
		switch {
		case c.Flags().Changed("gen") && (p.Gen < 1 || p.UUID == ""):
			return p, fmt.Errorf("--gen takes a generation of 1 or more together with --uuid; read both with munsu inspect")
		case c.Flags().Changed("uuid") && p.UUID == "":
			return p, fmt.Errorf("--uuid is empty; read it with munsu inspect")
		case p.UUID != "" && a.e.Seat != "":
			return p, fmt.Errorf("--uuid and --gen are the lead's; a seat's request names the seat alone")
		}
		return p, nil
	}
}

func (a *app) inspectCmd() *cobra.Command {
	var uuid string
	c := &cobra.Command{Use: "inspect <id>/<seat>", Short: "Show one seat's generations, hold and capabilities", Args: a.pickArgs(1, 1), GroupID: "seat",
		Long: "Show what munsu recorded of seat <seat> of task <id>, live or stopped: its run's uuid and generation, each generation's harness, launch policy, usage and outcome, its hold, and what munsu can do with its harness. " +
			"What no record holds is shown as unknown, never as zero. It runs nothing and prints no argument or tool payload, and no conversation id but those a rewind left.",
		Example: "munsu inspect fix.login/soldier-1\nmunsu inspect fix.login/soldier-1 --json",
		RunE: func(_ *cobra.Command, as []string) error {
			as, err := a.target(as, 1, "Inspect which seat?", true, "")
			if err != nil {
				return err
			}
			in, err := task.Inspect(a.e, as[0], uuid)
			if err != nil {
				return err
			}
			a.emit(in, func(w io.Writer) { a.renderInspection(w, in) })
			return nil
		}}
	c.Flags().StringVar(&uuid, "uuid", "", "the run of the task to read, live or stopped (default: the live one, else the newest record)")
	return c
}

func (a *app) renderInspection(w io.Writer, in task.Inspection) {
	r := a.r()
	fmt.Fprintln(w, r.Header("seat "+esc.Strip(in.Task+"/"+in.Seat), esc.Strip(fmt.Sprintf("%s · %s · generation %d · %s", in.Harness, in.Mode, in.Gen, in.State))))
	fmt.Fprintln(w, " "+ui.Dim("run "+esc.Strip(in.UUID)))
	if in.Hold {
		fmt.Fprintln(w, " "+ui.Mark(ui.Held, "on hold"))
	}
	if in.Held > 0 {
		fmt.Fprintln(w, " "+ui.Mark(ui.Held, task.Count(in.Held, "message")+" held by the mail cap"))
	}
	if f := in.Forked; f != nil {
		fmt.Fprintln(w, " "+ui.Dim(esc.Strip(fmt.Sprintf("forked from %s/%s generation %d of run %s at %s · conversation %s", f.Task, f.Seat, f.Gen, f.UUID, f.Tip, f.Conversation))))
	}
	for _, rw := range in.Rewinds {
		fmt.Fprintln(w, " "+ui.Dim(esc.Strip(fmt.Sprintf("rewound %s to %s · conversation %s · left %s", rw.At.UTC().Format(time.RFC3339), rw.Point, rw.Conversation, rw.From))))
	}
	rows := make([][]string, len(in.Sessions))
	for i, s := range in.Sessions {
		launched, spent, denied := "unknown", "unknown", "unknown"
		if !s.LaunchUnknown {
			launched = s.Launched.UTC().Format(time.RFC3339)
		}
		if s.Usage != nil {
			spent = snapshot.UsageText(*s.Usage)
		}
		if s.Denied != nil {
			denied = strconv.Itoa(*s.Denied)
		}
		out := string(s.Outcome)
		if s.Why != "" {
			out += ": " + s.Why
		}
		rows[i] = []string{strconv.Itoa(s.Gen), esc.Strip(s.Harness), launched, esc.Strip(s.PolicyText()), esc.Strip(out), spent, denied}
	}
	fmt.Fprintln(w, r.Table([]string{"GEN", "HARNESS", "LAUNCHED", "POLICY", "OUTCOME", "SPENT", "DENIED"}, rows))
	if in.Omitted > 0 {
		fmt.Fprintln(w, " "+ui.Dim(task.Count(in.Omitted, "older generation")+" not shown"))
	}
	if in.CapabilitiesUnknown != "" {
		fmt.Fprintln(w, " "+ui.Mark(ui.Warning, "capabilities unknown: "+esc.Strip(in.CapabilitiesUnknown)))
		return
	}
	fmt.Fprintln(w, r.Table(capHeads, capRows(in.Capabilities)))
}
