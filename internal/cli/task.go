package cli

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/watch"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

func (a *app) startCmd() *cobra.Command {
	var o task.StartOpts
	var file string
	c := &cobra.Command{Use: "start <id> [-m TEXT | --brief FILE] [--layout L] [--project P] [--dry-run]",
		Short: "Create or resume a task", Args: args(1, 1),
		RunE: func(_ *cobra.Command, as []string) error {
			o.ID = as[0]
			if file != "" {
				b, err := os.ReadFile(file)
				if err != nil {
					return err
				}
				o.Brief = string(b)
			}
			if a.e.Seat != "" {
				req := map[string]any{"kind": "start", "id": o.ID, "layout": o.Layout, "text": o.Brief, "project": o.Project}
				if o.DryRun {
					req["dry_run"] = true // a seat request has no dry run: the watcher's strict decode refuses it
				}
				return a.request(req)
			}
			if o.Project == "" {
				o.Project, _, _ = a.repoProject()
			}
			t, err := task.Start(a.e, o)
			if t != nil && !o.DryRun {
				err = cmp.Or(err, a.ensureLead())
			}
			if err != nil {
				return err
			}
			verb := map[bool]string{true: "started", false: "resumed"}[o.Brief != ""]
			if o.DryRun {
				verb = "valid"
			}
			seats := t.Layout.Seats()
			a.emit(map[string]any{"task": t.ID, "layout": t.Layout.Name, "seats": seats, "state": verb}, func(w io.Writer) {
				fmt.Fprintf(w, "%s %s, layout %s: %s\n", bold.Render(t.ID), verb, t.Layout.Name, strings.Join(seats, ", "))
			})
			return nil
		}}
	c.Flags().StringVarP(&o.Brief, "message", "m", "", "the task text")
	c.Flags().StringVar(&file, "brief", "", "read the task text from a file")
	c.Flags().StringVar(&o.Layout, "layout", "", "layout name")
	c.Flags().StringVar(&o.Project, "project", "", "project name from config.yaml")
	c.Flags().BoolVar(&o.DryRun, "dry-run", false, "validate only")
	c.MarkFlagsMutuallyExclusive("message", "brief")
	return c
}

// ensureLead starts the watcher after a lead command succeeded; seats never start it (§6).
func (a *app) ensureLead() error {
	if a.e.Seat != "" {
		return nil
	}
	return a.ensure(a.e)
}

// request writes a seat request for the watcher to validate and act on (§4 Seat requests).
func (a *app) request(req map[string]any) error {
	data, err := yaml.Marshal(req)
	if err != nil {
		return err
	}
	name := task.NewUUID() + ".yaml"
	if err := store.WriteFile(a.e.Home.Path("tasks", a.e.Task, "seats", a.e.Seat, "rw", "req", name), data, 0o600); err != nil {
		return err
	}
	a.emit(map[string]string{"request": name}, func(w io.Writer) {
		fmt.Fprintf(w, "request %s sent; munsu inbox shows the result\n", name)
	})
	return nil
}

func (a *app) spawnCmd() *cobra.Command {
	var msg string
	c := &cobra.Command{Use: "spawn <id> <role> [-m TEXT]", Short: "Add a seat", Args: args(2, 2),
		RunE: func(_ *cobra.Command, as []string) error {
			if a.e.Seat != "" {
				return a.request(map[string]any{"kind": "spawn", "id": as[0], "role": as[1], "text": msg})
			}
			seat, err := task.Spawn(a.e, as[0], as[1], msg, "lead")
			if seat != "" {
				err = cmp.Or(err, a.ensureLead())
			}
			if err != nil {
				return err
			}
			a.emit(map[string]string{"spawned": as[0] + "/" + seat}, func(w io.Writer) { fmt.Fprintf(w, "%s/%s spawned\n", as[0], seat) })
			return nil
		}}
	c.Flags().StringVarP(&msg, "message", "m", "", "text added to the seat's brief")
	return c
}

func (a *app) sendCmd() *cobra.Command {
	var dry bool
	c := &cobra.Command{Use: "send <to> <text|-> [--dry-run]", Short: "Send a message, or explain a route", Args: args(2, 2),
		RunE: func(_ *cobra.Command, as []string) error {
			body := []byte(as[1])
			if as[1] == "-" {
				var err error
				if body, err = io.ReadAll(a.in); err != nil {
					return err
				}
			}
			why, err := task.Send(a.e, as[0], body, dry)
			if err == nil && !dry {
				err = a.ensureLead()
			}
			if err != nil {
				return err
			}
			a.emit(map[string]any{"to": as[0], "route": why, "sent": !dry}, func(w io.Writer) {
				if dry {
					fmt.Fprintf(w, "route to %s: %s\n", as[0], why)
				} else {
					fmt.Fprintf(w, "sent to %s\n", as[0])
				}
			})
			return nil
		}}
	c.Flags().BoolVar(&dry, "dry-run", false, "explain the route only")
	return c
}

func (a *app) inboxCmd() *cobra.Command {
	var all bool
	c := &cobra.Command{Use: "inbox [<id>] [--all]", Short: "Print and ack messages", Args: args(0, 1),
		RunE: func(_ *cobra.Command, as []string) error {
			msgs, err := task.Inbox(a.e, strings.Join(as, ""), all)
			if msgs == nil {
				msgs = []task.Message{}
			}
			a.emit(msgs, func(w io.Writer) {
				for _, m := range msgs {
					fmt.Fprintf(w, "%s\n%s\n\n", bold.Render("from "+m.From), m.Text)
				}
				if len(msgs) == 0 {
					fmt.Fprintln(w, dim.Render("no messages"))
				}
			})
			return err
		}}
	c.Flags().BoolVar(&all, "all", false, "include acked messages")
	return c
}

func (a *app) doneCmd() *cobra.Command {
	var msg string
	c := &cobra.Command{Use: "done [PASS|FAIL|BLOCKED] [-m TEXT]", Short: "Hand in, or end with a verdict", Args: args(0, 1),
		RunE: func(_ *cobra.Command, as []string) error {
			if err := task.Done(a.e, strings.Join(as, ""), []byte(msg)); err != nil {
				return err
			}
			a.emit(map[string]bool{"done": true}, func(w io.Writer) { fmt.Fprintln(w, "handed in; the watcher records it") })
			return nil
		}}
	c.Flags().StringVarP(&msg, "message", "m", "", "summary or reasons")
	return c
}

func (a *app) statusCmd() *cobra.Command {
	var msg string
	var pct int
	c := &cobra.Command{Use: "status [-m TEXT] [--percent N]", Short: "Report your seat's progress in one line", Args: args(0, 0),
		RunE: func(c *cobra.Command, _ []string) error {
			var p *int
			if c.Flags().Changed("percent") {
				p = &pct
			}
			if err := task.Status(a.e, msg, p); err != nil {
				return err
			}
			a.emit(map[string]bool{"status": true}, func(w io.Writer) { fmt.Fprintln(w, "status recorded; munsu ls shows it") })
			return nil
		}}
	c.Flags().StringVarP(&msg, "message", "m", "", "what the seat is doing, one line")
	c.Flags().IntVar(&pct, "percent", 0, "how far along, 0 to 100")
	return c
}

func (a *app) reviewCmd() *cobra.Command {
	return &cobra.Command{Use: "review <id>", Short: "Open a new round on the hand-in head", Args: args(1, 1),
		RunE: func(_ *cobra.Command, as []string) error {
			if a.e.Seat != "" {
				return a.request(map[string]any{"kind": "manage", "verb": "review", "target": as[0]})
			}
			n, err := task.Review(a.e, as[0], false)
			if n > 0 {
				err = cmp.Or(err, a.ensureLead())
			}
			if err != nil {
				return err
			}
			a.emit(map[string]any{"task": as[0], "round": n}, func(w io.Writer) { fmt.Fprintf(w, "%s round %d opened\n", as[0], n) })
			return nil
		}}
}

func (a *app) restartCmd() *cobra.Command {
	var fresh bool
	var harn string
	c := &cobra.Command{Use: "restart <id>/<seat> [--fresh] [--harness H]", Short: "Kill and respawn one seat", Args: args(1, 1),
		RunE: func(_ *cobra.Command, as []string) error {
			if a.e.Seat != "" {
				return a.request(map[string]any{"kind": "manage", "verb": "restart", "target": as[0], "fresh": fresh, "harness": harn})
			}
			id, seat, err := task.Resolve(a.e, as[0])
			if err != nil {
				return err
			}
			if err = task.Restart(a.e, id, seat, fresh, harn); err == nil {
				err = a.ensureLead()
			}
			if err != nil {
				return err
			}
			a.emit(map[string]string{"restarted": id + "/" + seat}, func(w io.Writer) { fmt.Fprintf(w, "%s/%s restarted\n", id, seat) })
			return nil
		}}
	c.Flags().BoolVar(&fresh, "fresh", false, "start a new harness session")
	c.Flags().StringVar(&harn, "harness", "", "another harness from the role's list")
	return c
}

func (a *app) stopCmd() *cobra.Command {
	var o task.StopOpts
	c := &cobra.Command{Use: "stop <id> [--seat S] [--discard] [--children stop|reparent]", Short: "Retire a seat or a task", Args: args(1, 1),
		RunE: func(_ *cobra.Command, as []string) error {
			if a.e.Seat != "" {
				req := map[string]any{"kind": "manage", "verb": "stop", "target": as[0], "seat": o.Seat}
				// Never manageable: the watcher's strict decode refuses both.
				if o.Discard {
					req["discard"] = true
				}
				if o.Children != "" {
					req["children"] = o.Children
				}
				return a.request(req)
			}
			if err := task.Stop(a.e, as[0], o); err != nil {
				return err
			}
			what := as[0]
			if o.Seat != "" {
				what += "/" + o.Seat
			}
			a.emit(map[string]string{"stopped": what}, func(w io.Writer) { fmt.Fprintf(w, "%s stopped\n", what) })
			return nil
		}}
	c.Flags().StringVar(&o.Seat, "seat", "", "retire one dynamic seat")
	c.Flags().BoolVar(&o.Discard, "discard", false, "drop unmerged work")
	c.Flags().StringVar(&o.Children, "children", "", "with live children: stop them too, or reparent them to the root pane")
	return c
}

func (a *app) attachCmd() *cobra.Command {
	return &cobra.Command{Use: "attach <id>/<seat>", Short: "Take over a seat", Args: args(1, 1),
		RunE: func(_ *cobra.Command, as []string) error {
			id, seat, err := task.Resolve(a.e, as[0])
			if err != nil {
				return err
			}
			t, err := task.Load(a.e, id)
			if err != nil {
				return err
			}
			h, err := a.e.Host(t.Host)
			if err != nil {
				return err
			}
			return h.Attach(id + "/" + seat)
		}}
}

func (a *app) watchCmd() *cobra.Command {
	var once bool
	c := &cobra.Command{Use: "watch [--once]", Short: "Run the watcher", Args: args(0, 0),
		RunE: func(*cobra.Command, []string) error { return watch.Run(a.e, once) }}
	c.Flags().BoolVar(&once, "once", false, "run one pass")
	return c
}

func (a *app) execSeatCmd() *cobra.Command {
	return &cobra.Command{Use: "exec-seat <task> <seat>", Hidden: true, Args: args(2, 2),
		RunE: func(_ *cobra.Command, as []string) error { return task.ExecSeat(a.e, as[0], as[1]) }}
}
