package cli

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/spf13/cobra"
)

func (a *app) lsCmd() *cobra.Command {
	var tr bool
	c := &cobra.Command{Use: "ls [<id>[/<seat>]]", Short: "Show tasks, seats, rounds, a seat's scrollback and screen, or its transcript", Args: args(0, 1), Annotations: opens(openReport), GroupID: "task",
		Example: `munsu ls
munsu ls fix.login
# a seat's capture: up to ` + strconv.Itoa(task.ScreenLines) + ` lines of scrollback with the visible screen at the bottom; or its transcript. --json is the task's record cut to that seat, plus capture (transcript with --transcript)
munsu ls fix.login/soldier-1
munsu ls fix.login/soldier-1 --transcript
munsu ls --json`,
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
			s, err := a.snapshot(id, seat, snapshot.In{})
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
			a.emit(s, func(w io.Writer) { snapshot.Render(w, s, title, a.labels(), a.r()) })
			return nil
		}}
	c.Flags().BoolVar(&tr, "transcript", false, "print the seat's transcript instead of its capture")
	return c
}

// snapshot builds the snapshot of id and seat, with in's Notices and Capture.
func (a *app) snapshot(id, seat string, in snapshot.In) (snapshot.Snapshot, error) {
	in.CfgErr, in.ServiceStep = a.cfgErr, a.serviceText
	if a.cfgErr != nil {
		in.ConfigStep = a.configStep()
	}
	return snapshot.Build(a.e, in, id, seat)
}

func (a *app) labels() map[string]string {
	if a.e.Config == nil {
		return nil
	}
	return a.e.Config.Labels
}
