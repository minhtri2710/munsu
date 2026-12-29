package cli

import (
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/minhtri2710/munsu/internal/service"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

func (a *app) serviceCmd() *cobra.Command {
	// svc is the watcher's service, and with the argument web the web's.
	svc := func(as []string) (*service.Service, bool, error) {
		s, err := a.svc()
		switch {
		case err != nil || len(as) == 0:
			return s, false, err
		case as[0] != "web":
			return nil, false, fmt.Errorf("no service %q; leave it out for the watcher, or name web", as[0])
		}
		return s.Web(), true, nil
	}
	act := func(use, short, example string, do func(s *service.Service, web bool) (any, func(io.Writer), error)) *cobra.Command {
		return &cobra.Command{Use: use + " [web]", Short: short, Example: example + "\n" + "munsu service " + use + " web", Args: args(0, 1), RunE: func(_ *cobra.Command, as []string) error {
			if a.e.Seat != "" {
				return errors.New("a seat cannot manage the " + append(as, "watcher")[0] + " service; " + task.Step(a.e.Up(), "ask %s"))
			}
			s, web, err := svc(as)
			if err != nil {
				return err
			}
			v, text, err := do(s, web)
			if err != nil {
				return err
			}
			a.emit(v, text)
			return nil
		}}
	}
	return group("service", "The home's watcher and web services", `munsu service install
munsu service status`,
		act("install", "Register the watcher, or with web munsu serve on "+service.WebAddr+", with the user manager and wait until it is ready", service.Step{Verb: service.Reinstall}.String(), func(s *service.Service, _ bool) (any, func(io.Writer), error) {
			r, err := s.Install(a.e.Home, a.e.Environ)
			return r, func(w io.Writer) {
				fmt.Fprintf(w, "%s %s %s\n%s\n", ui.Good("ready"), r.Service, ui.Dim(fmt.Sprintf("pid %d, %s", r.PID, r.Manager)), ui.Dim(r.Registration))
				if service.IsWeb(r.Service) {
					fmt.Fprintf(w, "Open the workbench: http://%s/\n", service.WebAddr)
				}
				if len(r.Differs) > 0 {
					fmt.Fprintln(w, ui.Warn("replaced a registration that differed in "+service.Names(r.Differs)))
				}
			}, err
		}),
		act("restart", "Stop the service's watcher, then its web when registered, and wait until the next of each is ready, up to about 3 minutes each", "# after installing a new munsu binary\n"+service.Step{Verb: service.Restart}.String(), func(s *service.Service, web bool) (any, func(io.Writer), error) {
			r, err := s.Restart(a.e.Home, a.e.Environ)
			if err == nil && !web && s.Web().Registered(a.e.Home, a.e.Environ) {
				wr, werr := s.Web().Restart(a.e.Home, a.e.Environ)
				if werr != nil {
					return nil, nil, fmt.Errorf("the watcher restarted as pid %d, and the web did not: %w", r.PID, werr)
				}
				r.Web = &wr
			}
			return r, func(w io.Writer) {
				for r := &r; r != nil; r = r.Web {
					fmt.Fprintf(w, "%s %s %s\n", ui.Good("restarted"), r.Service, ui.Dim(fmt.Sprintf("pid %d, was %d", r.PID, r.PreviousPID)))
				}
			}, err
		}),
		act("uninstall", "Unload the watcher's service, or with web the web's, and remove its registration; tasks, panes and config stay", "munsu service uninstall", func(s *service.Service, web bool) (any, func(io.Writer), error) {
			r, err := s.Uninstall(a.e.Home, a.e.Environ)
			if err == nil && !web && s.Web().Registered(a.e.Home, a.e.Environ) {
				a.warn("the web service stays; munsu service uninstall web removes it")
			}
			return r, func(w io.Writer) {
				head := ui.Good("removed")
				if !r.Removed {
					head = ui.Dim("not registered")
				}
				fmt.Fprintf(w, "%s %s\n%s\n", head, r.Service, ui.Dim(r.Registration))
			}, err
		}),
		&cobra.Command{Use: "status [web]", Short: "Show the watcher's service, registration and readiness, and the web's when registered; web shows it alone", Args: args(0, 1), Example: `munsu service status
munsu service status --json`, RunE: func(_ *cobra.Command, as []string) error {
			s, web, err := svc(as)
			if err != nil {
				return err
			}
			st, err := s.Status(a.e.Home, a.e.Environ)
			if err != nil {
				return err
			}
			if !web && s.Web().Registered(a.e.Home, a.e.Environ) {
				ws, err := s.Web().Status(a.e.Home, a.e.Environ)
				if err != nil {
					return err
				}
				st.Web = &ws
			}
			for st := &st; st != nil; st = st.Web {
				if a.e.Seat != "" && st.Next != "" {
					st.Next = task.Step(a.e.Up(), "ask %s")
				}
			}
			a.emit(st, func(w io.Writer) {
				for st := &st; st != nil; st = st.Web {
					rows := [][2]string{{"service", st.Service}, {"manager", st.Manager}, {"registration", st.Registration}, {"state", st.State}}
					if st.Watcher != "" {
						rows = append(rows, [2]string{"watcher", st.Watcher})
					}
					rows = append(rows, [2]string{"current", strconv.FormatBool(st.Current)}, [2]string{"restart needed", strconv.FormatBool(st.RestartNeeded)})
					if len(st.Differs) > 0 {
						rows = append(rows, [2]string{"differs", service.Names(st.Differs)})
					}
					if st.PID != 0 {
						rows = append(rows, [2]string{"pid", strconv.Itoa(st.PID)})
					}
					if !st.Beat.IsZero() {
						rows = append(rows, [2]string{"beat", ui.Time(st.Beat)})
					}
					fmt.Fprintln(w, ui.KV(a.r().W, rows))
					if st.Next != "" {
						fmt.Fprintln(w, ui.Warn("→ "+st.Next))
					}
				}
			})
			return nil
		}})
}
