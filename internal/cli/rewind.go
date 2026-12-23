package cli

import (
	"fmt"
	"io"
	"time"

	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

func (a *app) rewindCmd() *cobra.Command {
	var to string
	var dryRun bool
	var pin func() (task.Pin, error)
	c := &cobra.Command{Use: "rewind <id>/<seat>", Short: "Take a seat's conversation back to an earlier turn", Args: a.pickArgs(1, 1), GroupID: "seat",
		Long: "Without --to, list the finished turns of the conversation of seat <seat> of task <id>. With --to, restart the seat in a copy of its conversation cut at the end of that turn; the old conversation is kept. " +
			"Only the conversation goes back: files and commits do not, and munsu says how many are newer than the turn. The copy is checked before the running agent is stopped, and one that does not end at the turn changes nothing. " +
			"Only the lead rewinds, and not while the seat is in a turn. It takes a pane seat that is no reader, on a harness whose adapter has session_rewind (claude and pi).",
		Example: `munsu rewind fix.login/soldier-1
munsu rewind fix.login/soldier-1 --to 4f1c9a2e-6b0d-4c41-9a2f-0d5e8b7c1a33 --dry-run
munsu rewind fix.login/soldier-1 --to 4f1c9a2e-6b0d-4c41-9a2f-0d5e8b7c1a33`,
		RunE: func(c *cobra.Command, as []string) error {
			as, err := a.target(as, 1, "Rewind which seat?", true, "")
			if err != nil {
				return err
			}
			p, err := pin()
			if err != nil {
				return err
			}
			if c.Flags().Changed("to") && to == "" {
				return fmt.Errorf("--to is empty; read a turn's point with munsu rewind %s", as[0])
			}
			id, seat := "", ""
			// A seat is refused by Rewind before anything starts a watcher.
			if a.e.Seat == "" {
				if id, seat, err = task.Resolve(a.e, as[0]); err != nil {
					return err
				}
			}
			if to == "" {
				l, err := task.RewindPoints(c.Context(), a.e, id, seat, p)
				if err != nil {
					return err
				}
				a.emit(l, func(w io.Writer) { a.renderPoints(w, l) })
				return nil
			}
			if a.e.Seat == "" {
				if err := a.readyOr(!dryRun); err != nil {
					return err
				}
			}
			var res *task.Rewinding
			err = a.spin(map[bool]string{true: "validating ", false: "rewinding "}[dryRun]+id+"/"+seat, func() (err error) {
				res, err = task.Rewind(c.Context(), a.e, id, seat, to, p, dryRun)
				return err
			})
			if res == nil {
				return err
			}
			a.emit(res, func(w io.Writer) {
				verb := map[bool]string{true: "would rewind", false: "rewound"}[dryRun]
				fmt.Fprintf(w, "%s %s %s\n", ui.Bold(id+"/"+seat), ui.Good(verb), ui.Dim("to "+res.Point.ID+": "+res.Point.Prompt))
				fmt.Fprintln(w, sinceText(res.Point.Since))
			})
			if err == nil && !dryRun {
				a.next(inboxNext(id))
			}
			return err
		}}
	c.Flags().StringVar(&to, "to", "", "the turn to go back to the end of, as the list names it")
	c.Flags().BoolVar(&dryRun, "dry-run", false, "run the checks and write nothing")
	pin = a.pinFlags(c)
	return c
}

// sinceText says what of the seat's tree a rewind leaves newer than its conversation.
func sinceText(s *task.SinceRewind) string {
	if s == nil {
		return "files are not taken back: only the conversation is"
	}
	return fmt.Sprintf("files and commits stay: %s committed after that turn by commit time, %s", task.Count(s.Commits, "commit"), task.Count(s.Uncommitted, "uncommitted file"))
}

func (a *app) renderPoints(w io.Writer, l *task.RewindList) {
	r := a.r()
	fmt.Fprintln(w, r.Header("rewind "+l.Task+"/"+l.Seat, l.Harness))
	// A table would cut an id short, and --to takes it whole.
	for _, p := range l.Points {
		end := ""
		if p.End {
			end = " · current"
		}
		if p.Since != nil && !p.End {
			end = fmt.Sprintf(" · %s newer", task.Count(p.Since.Commits, "commit"))
		}
		fmt.Fprintf(w, " %s %s\n   %s\n", ui.Bold(p.ID), ui.Dim(p.At.UTC().Format(time.RFC3339)+end), p.Prompt)
	}
	if len(l.Points) > 0 && l.Points[0].Since != nil {
		fmt.Fprintln(w, " "+ui.Dim(task.Count(l.Points[0].Since.Uncommitted, "uncommitted file")+" in the seat's tree; a rewind changes no file or commit"))
	}
	if l.Omitted > 0 {
		fmt.Fprintln(w, " "+ui.Dim(task.Count(l.Omitted, "older turn")+" not shown"))
	}
	if l.Compacted {
		fmt.Fprintln(w, " "+ui.Dim("the harness compacted this conversation; turns before that are not offered"))
	}
}
