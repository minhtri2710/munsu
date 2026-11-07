package cli

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/dashboard"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

func (a *app) lsCmd() *cobra.Command {
	var tr bool
	c := &cobra.Command{Use: "ls [<id>[/<seat>]]", Short: "Show tasks, seats, rounds, a seat's scrollback and screen, or its transcript", Args: args(0, 1), Annotations: map[string]string{configOptional: configReports},
		RunE: func(_ *cobra.Command, as []string) error {
			id, seat, _ := strings.Cut(strings.Join(as, ""), "/")
			if tr && seat == "" && a.prompt && a.e.Seat == "" {
				picked, err := a.target(nil, 1, "Read which seat's transcript?", true, id)
				if err != nil {
					return err
				}
				id, seat, _ = strings.Cut(picked[0], "/")
			}
			if tr && seat == "" {
				return fmt.Errorf("--transcript reads one seat; run munsu ls <id>/<seat> --transcript")
			}
			s, err := a.snapshot(id, seat, false)
			if err == nil && tr {
				// The snapshot holds at most id's task; a task ls does not list, such as a harness
				// verify task, has no transcript under tasks/.
				dir, tag := taskdir.Dir(a.e.Home.Tasks(id)), id+"/"+seat
				for _, t := range s.Tasks {
					if t.Stopped != nil {
						dir = taskdir.Dir(t.Stopped.Path)
					}
					if slices.ContainsFunc(t.Seats, func(v snapshot.Seat) bool { return v.State == snapshot.SeatAlive }) {
						s.TranscriptNote = fmt.Sprintf("%s is alive, and its transcript lags its screen by up to a few KiB, as head buffers it; read its capture with munsu ls %[1]s", tag)
					}
				}
				s.Capture, s.CaptureNote = nil, ""
				s.Transcript, err = transcript(dir.Seat(seat), tag)
			}
			if err != nil {
				return err
			}
			title := "Capture " + id + "/" + seat
			if tr {
				title = "Transcript " + id + "/" + seat
			}
			a.emit(s, func(w io.Writer) { a.render(w, s, title) })
			return nil
		}}
	c.Flags().BoolVar(&tr, "transcript", false, "print the seat's transcript instead of its capture")
	return c
}

// snapshot is ls's snapshot.Build, with what only the app knows; notices reads the lead notice
// lines only the dashboard shows.
func (a *app) snapshot(id, seat string, notices bool) (snapshot.Snapshot, error) {
	in := snapshot.In{CfgErr: a.cfgErr, ServiceStep: a.serviceText, Notices: notices}
	if a.cfgErr != nil {
		in.ConfigStep = a.configStep()
	}
	return snapshot.Build(a.e, in, id, seat)
}

func (a *app) label(role string) string {
	if a.e.Config == nil {
		return role
	}
	return cmp.Or(a.e.Config.Labels[role], role)
}

func (a *app) dashboardCmd() *cobra.Command {
	return &cobra.Command{Use: "dashboard", Short: "Live view of tasks and seats; keys run attach, send, review, restart and stop", Args: args(0, 0),
		Long: "Live view of tasks and seats on a terminal; without one it prints munsu ls. Keys: " + dashboard.KeyHelp() + ".",
		RunE: func(c *cobra.Command, _ []string) error {
			if !a.tty {
				return a.lsCmd().RunE(c, nil)
			}
			return dashboard.Run(dashboard.Deps{Home: a.e.Home, Labels: a.e.Config.Labels, Snapshot: a.snapshot, Run: a.quiet, Runner: a.runner})
		}}
}

// quiet runs one munsu command with in as its stdin and its output discarded, so the dashboard's
// keys take the commands' own paths and never read the terminal the dashboard holds.
func (a *app) quiet(in string, args ...string) error {
	c := *a
	c.in, c.out, c.err, c.tty, c.prompt = strings.NewReader(in), io.Discard, io.Discard, false, false
	r := c.root()
	r.SetArgs(args)
	r.SetOut(io.Discard)
	r.SetErr(io.Discard)
	return r.Execute()
}

// render draws the title bar, a panel per task tree, the seat's capture or transcript under
// a rule named by title, then the notes and next steps.
func (a *app) render(w io.Writer, s snapshot.Snapshot, title string) {
	r := a.r()
	n := fmt.Sprintf("%d tasks", len(s.Tasks))
	if len(s.Tasks) == 1 {
		n = "1 task"
	}
	fmt.Fprintln(w, r.Header("ls", n, dashboard.Pills(s)...))
	if s.ConfigError != "" {
		fmt.Fprintln(w, " "+ui.Mark(ui.Failed, snapshot.ConfigDoesNotLoad+": "+s.ConfigError))
	}
	if len(s.Tasks) == 0 {
		fmt.Fprintln(w, ui.Dim("no tasks; start one with munsu start <id> -m TEXT"))
	} else {
		fmt.Fprintln(w, dashboard.Panels(a.label, s, r))
	}
	body := s.Capture
	if s.Transcript != nil {
		body = s.Transcript
	}
	if body != nil {
		head := ui.Dim("── ") + ui.Bold(title) + " "
		fmt.Fprintln(w, head+ui.Dim(strings.Repeat("─", max(0, r.W-lipgloss.Width(head)))))
		fmt.Fprintln(w, strings.Join(body, "\n"))
	}
	var notes []string
	for _, n := range []string{s.WatcherNote, s.CaptureNote, s.TranscriptNote} {
		if n != "" {
			notes = append(notes, n)
		}
	}
	for _, t := range s.Tasks {
		if t.AllDead {
			notes = append(notes, fmt.Sprintf("every seat of %s reads dead at once, as when munsu's pane server is gone", t.ID))
		}
	}
	if f := r.Footer(notes, dashboard.Steps(s)); f != "" {
		fmt.Fprintln(w, f)
	}
}
