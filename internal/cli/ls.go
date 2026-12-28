package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/schedule"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

type lsOpts struct {
	id       string
	seat     string
	tr       bool
	compact  bool
	spend    bool
	hasSince bool
	since    string
}

func (a *app) runLs(opts lsOpts) error {
	id, seat := opts.id, opts.seat
	if opts.spend {
		return a.lsSpend(id, seat, opts.tr || opts.compact || opts.hasSince)
	}
	if opts.compact || opts.hasSince {
		return a.lsCompact(id, seat, opts.tr, opts.hasSince, opts.since)
	}
	if opts.tr && seat == "" && a.prompt && a.e.Seat == "" {
		picked, err := a.target(nil, 1, "Read which seat's transcript?", true, id)
		if err != nil {
			return err
		}
		id, seat, _ = strings.Cut(picked[0], "/")
	}
	if opts.tr && seat == "" {
		return fmt.Errorf("--transcript reads one seat; run munsu ls <id>/<seat> --transcript")
	}
	s, err := a.snapshot(id, seat, snapshot.In{})
	if err == nil && opts.tr {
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
	if opts.tr {
		title = "Transcript " + id + "/" + seat
	}
	a.emit(s, func(w io.Writer) { snapshot.Render(w, s, title, a.labels(), a.r()) })
	return nil
}

func (a *app) lsCmd() *cobra.Command {
	var tr, compact, spend bool
	var since, uuid string
	c := &cobra.Command{Use: "ls [<id>[/<seat>]]", Short: "Show tasks, seats, rounds, a seat's scrollback and screen, or its transcript",
		Long: "Show tasks, seats, rounds, a seat's scrollback and screen, or its transcript: every task, with <id> one task, with <id>/<seat> one seat.", Args: args(0, 1), Annotations: opens(openReport), GroupID: "task",
		Example: `munsu ls
munsu ls fix.login
# a seat's capture: up to ` + strconv.Itoa(task.ScreenLines) + ` lines of scrollback with the visible screen at the bottom; or its transcript. --json is the task's record cut to that seat, plus capture (transcript with --transcript)
munsu ls fix.login/soldier-1
munsu ls fix.login/soldier-1 --transcript
munsu ls --json
# state, seats, latest round, spend, errors and steps alone, for an agent's repeated reads
munsu ls fix.login --compact
# only what changed since the read that printed the cursor, with the next cursor; unchanged keeps it
munsu ls fix.login --since <cursor>
# what the task's headless runs spent, by seat, harness, round and run
munsu ls fix.login --spend
# where the run a start gave this uuid is: live, queued, failed, stopped, starting or absent
munsu ls fix.login --uuid 0f8fad5b-d9cb-469f-a165-70867728950e`,
		RunE: func(c *cobra.Command, as []string) error {
			id, seat, _ := strings.Cut(strings.Join(as, ""), "/")
			if c.Flags().Changed("uuid") {
				return a.lsRun(id, uuid, seat != "" || tr || compact || spend || c.Flags().Changed("since"))
			}
			return a.runLs(lsOpts{
				id:       id,
				seat:     seat,
				tr:       tr,
				compact:  compact,
				spend:    spend,
				hasSince: c.Flags().Changed("since"),
				since:    since,
			})
		}}
	c.Flags().BoolVar(&tr, "transcript", false, "print the seat's transcript instead of its capture")
	c.Flags().BoolVar(&compact, "compact", false, "print state, seats, the latest round, spend, errors and steps alone; of one task, with a cursor for --since")
	c.Flags().BoolVar(&spend, "spend", false, "of one task, print what its headless runs spent by seat, harness, round and run")
	c.Flags().StringVar(&uuid, "uuid", "", "of one task, print only where its run with this uuid is; it matches no other run of the id")
	c.Flags().StringVar(&since, "since", "", "of one task, print only the compact sections that changed since the read that printed this cursor")
	return c
}

// lsRun is ls <id> --uuid: where that one run is, absent being an answer and not an error.
func (a *app) lsRun(id, uuid string, other bool) error {
	switch {
	case id == "" || other:
		return errors.New("--uuid finds one run of one task and prints alone; run munsu ls <id> --uuid UUID")
	case !task.ValidUUID(uuid):
		return fmt.Errorf("--uuid %q is not a lowercase UUID", uuid)
	}
	r, err := task.FindRun(a.e, id, uuid)
	if err != nil {
		return err
	}
	a.emit(r, func(w io.Writer) { fmt.Fprintln(w, ui.Bold(r.ID), r.UUID, r.State) })
	return nil
}

// lsSpend is ls <id> --spend: the task's spend from its seats' counts and its journal, live or
// stopped.
func (a *app) lsSpend(id, seat string, other bool) error {
	switch {
	case id == "" || seat != "":
		return errors.New("--spend reads one task; run munsu ls <id> --spend")
	case other:
		return errors.New("--spend prints alone; drop --compact, --since and --transcript")
	}
	t, err := a.taskOrRecord(id)
	if err != nil {
		return err
	}
	sp, err := t.Spend()
	a.emit(sp, func(w io.Writer) { snapshot.RenderSpend(w, id, sp) })
	return err
}

// taskOrRecord is task id, live, else its newest stopped record.
func (a *app) taskOrRecord(id string) (*task.Task, error) {
	t, err := task.Load(a.e, id)
	if errors.Is(err, fs.ErrNotExist) || errors.As(err, new(*store.NoTask)) {
		r, rerr := task.Stopped(a.e, id)
		switch {
		case rerr != nil:
			return nil, rerr
		case r == nil:
			return nil, store.Missing(id)
		}
		return r.Task, nil
	}
	return t, err
}

// lsCompact is ls --compact of id, which reads no capture or transcript; with since set, only
// what changed since cursor.
func (a *app) lsCompact(id, seat string, tr, since bool, cursor string) error {
	flag := map[bool]string{false: "--compact", true: "--since"}[since]
	switch {
	case seat != "" || tr:
		return fmt.Errorf("%s shows tasks, not a seat's capture or transcript; run munsu ls %s --compact, or munsu ls %s/%s without it", flag, id, id, cmp.Or(seat, "<seat>"))
	case since && id == "":
		return errors.New("--since reads one task; run munsu ls <id> --compact for its cursor")
	}
	c, err := a.compact(id)
	if err != nil {
		return err
	}
	if since {
		ch := snapshot.Since(c, cursor)
		a.emit(ch, func(w io.Writer) { snapshot.RenderChanges(w, ch) })
		return nil
	}
	a.emit(c, func(w io.Writer) { snapshot.RenderCompact(w, c) })
	return nil
}

// compact is the compact view of id, or of every task; a view of one task has a cursor.
func (a *app) compact(id string) (snapshot.Compact, error) {
	s, err := a.snapshot(id, "", snapshot.In{Compact: true})
	if err != nil {
		return snapshot.Compact{}, err
	}
	c := snapshot.Compacted(s)
	if id != "" {
		// Build can read no task for id while still loading it: a task munsu start is writing
		// as ls scans, or a harness verify task, which ls does not list.
		if len(c.Tasks) != 1 {
			return snapshot.Compact{}, fmt.Errorf("ls lists no task %s; run munsu ls for the tasks it lists, and once a munsu start of %[1]s ends run the command again", id)
		}
		c.Cursor = snapshot.Cursor(c)
	}
	return c, nil
}

// snapshot builds the snapshot of id and seat, with in's Notices and Capture.
func (a *app) snapshot(id, seat string, in snapshot.In) (snapshot.Snapshot, error) {
	in.CfgErr, in.ServiceStep = a.cfgErr, a.serviceText
	if a.cfgErr != nil {
		in.ConfigStep = a.configStep()
	}
	s, err := snapshot.Build(a.e, in, id, seat)
	if err == nil && id == "" {
		s.Stuck = a.stuckStarts()
	}
	return s, err
}

// stuckStarts is each queued task that never starts by itself and each schedule that does not
// load or, unless it is paused, whose last fire failed, with its step.
func (a *app) stuckStarts() []task.Finding {
	out := []task.Finding{}
	add := func(kind, next, detail string) {
		out = append(out, task.Finding{Kind: kind, Detail: esc.OneLine(detail), Next: next})
	}
	// The queue is read against config.yaml, whose own error has its step.
	if a.cfgErr == nil {
		q, err := task.Queue(a.e)
		if err != nil {
			add("stuck_queue", "fix it, then run munsu queue", "the queue cannot be read: "+err.Error())
		}
		for _, k := range q {
			if !k.Stuck {
				continue
			}
			next := "drop it with munsu queue cancel " + k.ID + ", then start it again"
			run, step, workflow := strings.Cut(k.Workflow, "/")
			switch behind := slices.IndexFunc(q, func(d task.QueueItem) bool { return d.Stuck && slices.Contains(k.After, d.ID) }); {
			case workflow && k.State == task.QueueFailed:
				next = "fix it, then run munsu formula retry " + run + " " + step
			case workflow:
				next = "see its run with munsu formula status " + run
			case k.State == task.QueueFailed:
				next = "fix it, then run munsu start " + k.ID + ", or drop it with munsu queue cancel " + k.ID
			case behind >= 0:
				next = "it starts once " + q[behind].ID + " completes, or " + next
			}
			add("stuck_queue", next, "queued task "+k.ID+" never starts by itself: "+strings.Join(k.Blocked, "; "))
		}
	}
	if a.cfgErr == nil {
		quiet, err := task.QuietRuns(a.e)
		if err != nil {
			add("unread_run", "fix it, then read them with munsu inbox", "the mail of the formula runs cannot be read: "+err.Error())
		}
		out = append(out, quiet...)
	}
	entries, err := schedule.List(a.e.Home, time.Now())
	if err != nil {
		add("stuck_schedule", "fix it, then run munsu schedule ls", "the schedules cannot be read: "+err.Error())
	}
	for _, s := range entries {
		switch {
		case s.Error != "":
			add("stuck_schedule", a.scheduleFix(s), "schedule "+esc.Line(s.Name)+" does not load, so it never fires: "+s.Error)
		case s.LastError != "" && !s.Skipped && !s.Paused:
			add("stuck_schedule", "fix it, then run munsu schedule run "+s.Name, "the last fire of schedule "+s.Name+" failed: "+s.LastError)
		}
	}
	return out
}

func (a *app) labels() map[string]string {
	if a.e.Config == nil {
		return nil
	}
	return a.e.Config.Labels
}
