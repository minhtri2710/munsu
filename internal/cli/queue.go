package cli

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

func (a *app) queueCmd() *cobra.Command {
	c := &cobra.Command{Use: "queue", GroupID: "task", Short: "Show tasks waiting to start", Args: args(0, 0),
		Example: "munsu queue\nmunsu queue --json",
		RunE: func(_ *cobra.Command, _ []string) error {
			q, err := task.Queue(a.e)
			if err != nil {
				return err
			}
			a.emit(q, func(w io.Writer) {
				if len(q) == 0 {
					fmt.Fprintln(w, "no queued tasks")
				}
				for _, k := range q {
					line := fmt.Sprintf("%s %s %s", ui.Bold(k.ID), k.Project, k.State)
					if len(k.After) != 0 {
						line += " after " + strings.Join(k.After, ", ")
					}
					if len(k.Blocked) != 0 {
						line += ": " + strings.Join(k.Blocked, "; ")
					}
					fmt.Fprintln(w, line)
				}
			})
			return nil
		}}
	c.AddCommand(&cobra.Command{Use: "cancel <id>", Short: "Remove a task before it starts", Long: "Remove the queued task <id> before it starts.", Args: args(1, 1),
		Example: "munsu queue cancel test.login",
		RunE: func(_ *cobra.Command, as []string) error {
			if a.e.Seat != "" {
				return errors.New("only the lead can cancel queued tasks")
			}
			id := as[0]
			if err := task.CancelQueued(a.e, id); err != nil {
				return err
			}
			a.emit(map[string]string{"task": id, "state": "cancelled"}, func(w io.Writer) {
				fmt.Fprintf(w, "%s cancelled\n", ui.Bold(id))
			})
			return nil
		}})
	return c
}
