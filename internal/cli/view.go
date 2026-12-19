package cli

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/spf13/cobra"
)

func (a *app) viewCmd() *cobra.Command {
	return &cobra.Command{Use: "view <id>/<seat>", Short: "Follow one seat live, read-only: its state, spend and a headless run's activity", Args: a.pickArgs(1, 1), Annotations: opens(openReport), GroupID: "seat",
		Long: "Follow one seat until its task stops or you interrupt the view, in any terminal or a split of its own: each change of its state, exit, spend or step, and for a headless seat what its runs do, by tool name and turn, with the usage they report. " +
			"It shows no reply or thought text, command line or tool payload: munsu ls <id>/<seat> reads the seat's capture and munsu attach opens a pane seat. " +
			"A view only reads: it holds, acks, rings and starts nothing, so opening, closing or killing any number of views leaves the seat as it is. Off a terminal each line is a JSON object.",
		Example: `munsu view fix.login/reviewer-1.r1`,
		RunE: func(c *cobra.Command, as []string) error {
			as, err := a.target(as, 1, "View which seat?", true, "")
			if err != nil {
				return err
			}
			id, seat, err := task.Resolve(a.e, as[0])
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(c.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			defer stop()
			return a.view(ctx, id, seat)
		}}
}

// view prints what a Feed of seat id/seat shows each poll until ctx ends or the task it first
// read stops, even when the id runs another task since.
func (a *app) view(ctx context.Context, id, seat string) error {
	tag := id + "/" + seat
	if t, err := task.Load(a.e, id); err == nil && !t.Headless(seat) {
		a.viewLine(tag + " runs in a pane, so this view follows its state alone; read its screen with munsu ls " + tag + ", or open it with munsu attach " + tag)
	}
	f := &snapshot.Feed{}
	f.Follow(tag)
	tick := time.NewTicker(a.inboxPoll)
	defer tick.Stop()
	for {
		s, err := snapshot.One(a.e, f, id, seat)
		if err != nil {
			return err
		}
		for _, l := range f.Changes(s) {
			a.viewLine(l)
		}
		if len(s.Tasks) == 0 || s.Tasks[0].State != "live" {
			a.viewLine(tag + "'s task stopped, so the view ends")
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

func (a *app) viewLine(l string) {
	l = esc.OneLine(l)
	if !a.tty {
		writeJSON(a.out, struct {
			Line string `json:"line"`
		}{l})
		return
	}
	a.out.Write([]byte(l + "\n"))
}
