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

	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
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
	json     bool
}

// parseLsFast parses straightforward "ls" invocations without building the full Cobra command
// tree. Any flag or argument shape it does not handle (including -h/--help, unknown flags,
// multiple positional arguments, or --) returns ok=false so run falls back to Cobra.
func parseLsFast(args []string) (lsOpts, bool) {
	var opts lsOpts
	if len(args) == 0 {
		return opts, false
	}
	i := 0
	// Allow global --json before "ls".
	for i < len(args) {
		if v, ok := parseBoolFlag(args[i], "--json"); ok {
			opts.json = v
			i++
			continue
		}
		break
	}
	if i >= len(args) || args[i] != "ls" {
		return opts, false
	}
	i++
	var target string
	hasTarget := false
	for ; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "-") {
			if v, ok := parseBoolFlag(arg, "--json"); ok {
				opts.json = v
			} else if v, ok := parseBoolFlag(arg, "--compact"); ok {
				opts.compact = v
			} else if v, ok := parseBoolFlag(arg, "--spend"); ok {
				opts.spend = v
			} else if v, ok := parseBoolFlag(arg, "--transcript"); ok {
				opts.tr = v
			} else if arg == "--since" {
				if i+1 >= len(args) {
					return lsOpts{}, false
				}
				i++
				opts.hasSince, opts.since = true, args[i]
			} else if v, ok := strings.CutPrefix(arg, "--since="); ok {
				opts.hasSince, opts.since = true, v
			} else {
				return lsOpts{}, false
			}
			continue
		}
		if hasTarget {
			return lsOpts{}, false
		}
		target, hasTarget = arg, true
	}
	opts.id, opts.seat, _ = strings.Cut(target, "/")
	return opts, true
}

func parseBoolFlag(arg, name string) (bool, bool) {
	if arg == name {
		return true, true
	}
	if v, ok := strings.CutPrefix(arg, name+"="); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return false, false
		}
		return b, true
	}
	return false, false
}

func (a *app) runLsFast(opts lsOpts) error {
	mode := openReport
	if opts.spend {
		mode = openHome
	}
	if err := a.open(mode); err != nil {
		return err
	}
	return a.runLs(opts)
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
	var since string
	c := &cobra.Command{Use: "ls [<id>[/<seat>]]", Short: "Show tasks, seats, rounds, a seat's scrollback and screen, or its transcript", Args: args(0, 1), Annotations: opens(openReport), GroupID: "task",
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
munsu ls fix.login --spend`,
		RunE: func(c *cobra.Command, as []string) error {
			id, seat, _ := strings.Cut(strings.Join(as, ""), "/")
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
	c.Flags().StringVar(&since, "since", "", "of one task, print only the compact sections that changed since the read that printed this cursor")
	return c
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
	t, err := task.Load(a.e, id)
	if errors.Is(err, fs.ErrNotExist) || errors.As(err, new(*store.NoTask)) {
		var r *task.Record
		if r, err = task.Stopped(a.e, id); r != nil {
			t = r.Task
		} else if err == nil {
			err = store.Missing(id)
		}
	}
	if err != nil {
		return err
	}
	sp, err := t.Spend()
	a.emit(sp, func(w io.Writer) { snapshot.RenderSpend(w, id, sp) })
	return err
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
	return snapshot.Build(a.e, in, id, seat)
}

func (a *app) labels() map[string]string {
	if a.e.Config == nil {
		return nil
	}
	return a.e.Config.Labels
}
