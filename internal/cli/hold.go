package cli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/minhtri2710/munsu/internal/watch"
	"github.com/spf13/cobra"
)

func (a *app) holdCmd() *cobra.Command {
	var off bool
	var pin func() (task.Pin, error)
	c := &cobra.Command{Use: "hold <id>/<seat>", Short: "Stop ringing a seat's pane while you type in it",
		Long: "Stop ringing the pane of seat <seat> of task <id> while you type in it; --off takes it off hold.", Args: a.pickArgs(1, 1), GroupID: "seat",
		Example: `munsu hold fix.login/soldier-1
munsu hold --off fix.login/soldier-1`,
		RunE: func(_ *cobra.Command, as []string) error {
			as, err := a.target(as, 1, map[bool]string{true: "Take which seat off hold?", false: "Hold which seat?"}[off], true, "")
			if err != nil {
				return err
			}
			p, err := pin()
			if err != nil {
				return err
			}
			if err := task.HoldAt(a.e, as[0], p, !off); err != nil {
				return err
			}
			a.emit(map[string]any{"seat": as[0], "hold": !off}, func(w io.Writer) {
				if off {
					fmt.Fprintf(w, "%s is %s%s\n", ui.Bold(as[0]), ui.Good("off hold"), ui.Dim("; the watcher rings it again"))
				} else {
					fmt.Fprintf(w, "%s is %s%s\n", ui.Bold(as[0]), ui.Warn("on hold"), ui.Dim("; its mail waits until munsu hold --off "+as[0]))
				}
			})
			return nil
		}}
	c.Flags().BoolVar(&off, "off", false, "take the seat off hold")
	pin = a.pinFlags(c)
	return c
}

func (a *app) releaseCmd() *cobra.Command {
	var pin func() (task.Pin, error)
	c := &cobra.Command{Use: "release <id>/<seat>", Short: "Deliver a seat's messages held by the mail cap", Long: fmt.Sprintf("Deliver the messages of seat <seat> of task <id> held by the mail cap, a fixed %d messages a minute. With a stopped or stale watcher it warns that they wait for it, but only when it releases some.", watch.MailCap), Args: a.pickArgs(1, 1), GroupID: "seat",
		Example: `munsu release fix.login/soldier-1`,
		RunE: func(_ *cobra.Command, as []string) error {
			as, err := a.target(as, 1, "Release which seat's held messages?", true, "")
			if err != nil {
				return err
			}
			p, err := pin()
			if err != nil {
				return err
			}
			n, err := task.ReleaseAt(a.e, as[0], p)
			if err != nil {
				return err
			}
			if n > 0 {
				a.queued("the released messages wait")
			}
			a.emit(map[string]any{"seat": as[0], "released": n}, func(w io.Writer) {
				if n == 0 {
					fmt.Fprintf(w, "%s %s\n", ui.Bold(as[0]), ui.Dim("has no held messages"))
					return
				}
				fmt.Fprintf(w, "%s %s %s%s\n", ui.Bold(as[0]), ui.Good("released"), task.Count(n, "held message"), ui.Dim("; the watcher delivers them"))
			})
			return nil
		}}
	pin = a.pinFlags(c)
	return c
}

const transcriptTail = 1 << 20

func transcript(d taskdir.SeatDir, tag string) ([]string, error) {
	b, _, err := store.Tail(d.Transcript(), transcriptTail)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("seat %s has no transcript: %s and %s seats keep none, and a %s seat has one once it spawns; read its screen with munsu ls %s", tag, pane.Herdr, pane.Rex, pane.Tmux, tag)
	}
	if err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimRight(esc.Strip(string(b)), "\n"), "\n"), nil
}
