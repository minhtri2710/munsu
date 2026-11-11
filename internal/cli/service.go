package cli

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/minhtri2710/munsu/internal/service"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

func (a *app) serviceCmd() *cobra.Command {
	act := func(use, short, example string, do func(*service.Service) (any, func(io.Writer), error)) *cobra.Command {
		return &cobra.Command{Use: use, Short: short, Example: example, Args: args(0, 0), RunE: func(*cobra.Command, []string) error {
			if a.e.Seat != "" {
				return errors.New("a seat cannot manage the watcher service; " + task.Step(a.e.Up(), "ask %s"))
			}
			s, err := a.svc()
			if err != nil {
				return err
			}
			v, text, err := do(s)
			if err != nil {
				return err
			}
			a.emit(v, text)
			return nil
		}}
	}
	return group("service", "The home's watcher service", `munsu service install
munsu service status`,
		act("install", "Register the watcher with the user manager and wait until it is ready", service.Step{Verb: service.Reinstall}.String(), func(s *service.Service) (any, func(io.Writer), error) {
			r, err := s.Install(a.e.Home, a.e.Environ)
			return r, func(w io.Writer) {
				fmt.Fprintf(w, "%s %s %s\n%s\n", ui.Good("ready"), r.Service, ui.Dim(fmt.Sprintf("pid %d, %s", r.PID, r.Manager)), ui.Dim(r.Registration))
				if len(r.Differs) > 0 {
					fmt.Fprintln(w, ui.Warn("replaced a registration that differed in "+service.Names(r.Differs)))
				}
			}, err
		}),
		act("restart", "Stop the service's watcher and wait until the next is ready, which can take up to about 3 minutes", "# after installing a new munsu binary\n"+service.Step{Verb: service.Restart}.String(), func(s *service.Service) (any, func(io.Writer), error) {
			r, err := s.Restart(a.e.Home, a.e.Environ)
			return r, func(w io.Writer) {
				fmt.Fprintf(w, "%s %s %s\n", ui.Good("restarted"), r.Service, ui.Dim(fmt.Sprintf("pid %d, was %d", r.PID, r.PreviousPID)))
			}, err
		}),
		act("uninstall", "Unload the service and remove its registration; tasks, panes and config stay", "munsu service uninstall", func(s *service.Service) (any, func(io.Writer), error) {
			r, err := s.Uninstall(a.e.Home, a.e.Environ)
			return r, func(w io.Writer) {
				head := ui.Good("removed")
				if !r.Removed {
					head = ui.Dim("not registered")
				}
				fmt.Fprintf(w, "%s %s\n%s\n", head, r.Service, ui.Dim(r.Registration))
			}, err
		}),
		&cobra.Command{Use: "status", Short: "Show the service, its registration and its watcher's readiness", Args: args(0, 0), Example: `munsu service status
munsu service status --json`, RunE: func(*cobra.Command, []string) error {
			s, err := a.svc()
			if err != nil {
				return err
			}
			st, err := s.Status(a.e.Home, a.e.Environ)
			if err != nil {
				return err
			}
			if a.e.Seat != "" && st.Next != "" {
				st.Next = task.Step(a.e.Up(), "ask %s")
			}
			a.emit(st, func(w io.Writer) {
				rows := [][2]string{{"service", st.Service}, {"manager", st.Manager}, {"registration", st.Registration},
					{"state", st.State}, {"watcher", st.Watcher}, {"current", strconv.FormatBool(st.Current)}, {"restart needed", strconv.FormatBool(st.RestartNeeded)}}
				if len(st.Differs) > 0 {
					rows = append(rows, [2]string{"differs", service.Names(st.Differs)})
				}
				if st.PID != 0 {
					rows = append(rows, [2]string{"pid", strconv.Itoa(st.PID)}, [2]string{"beat", st.Beat.UTC().Format(time.RFC3339)})
				}
				fmt.Fprintln(w, ui.KV(a.r().W, rows))
				if st.Next != "" {
					fmt.Fprintln(w, ui.Warn("→ "+st.Next))
				}
			})
			return nil
		}})
}
