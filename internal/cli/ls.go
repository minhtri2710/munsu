package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/dashboard"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

const configDoesNotLoad = "config.yaml does not load"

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
			s, err := a.snapshot(id, seat)
			if err == nil && tr {
				// The snapshot holds at most id's task; a task ls does not list, such as a harness
				// verify task, has no transcript under tasks/.
				dir, tag := task.TaskDir(a.e.Home, id), id+"/"+seat
				for _, t := range s.Tasks {
					if t.Stopped != nil {
						dir = t.Stopped.Path
					}
					if slices.ContainsFunc(t.Seats, func(v dashboard.Seat) bool { return v.State == "alive" }) {
						s.TranscriptNote = fmt.Sprintf("%s is alive, and its transcript lags its screen by up to a few KiB, as head buffers it; read its capture with munsu ls %[1]s", tag)
					}
				}
				s.Capture, s.CaptureNote = nil, ""
				s.Transcript, err = transcript(task.SeatAt(dir, seat), tag)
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

// snapshot reads every live task, or one, and with seat that seat's capture. A stopped id is
// read from its newest record, its seats included.
func (a *app) snapshot(id, seat string) (dashboard.Snapshot, error) {
	s := dashboard.Snapshot{Tasks: []dashboard.Task{}}
	var b beat.Beat
	s.Watcher, b = beat.Readiness(a.e.Home, pane.Probe, time.Now())
	ts, err := task.List(a.e)
	if err != nil {
		return s, err
	}
	// Whether id is live comes from ts, the list the views below are read from.
	var rec *task.Record
	if id != "" && !slices.ContainsFunc(ts, func(t *task.Task) bool { return t.ID == id }) {
		if _, err := task.Load(a.e, id); err != nil {
			var serr error
			if rec, serr = task.Stopped(a.e, id); serr != nil || rec == nil {
				return s, cmp.Or(serr, err)
			}
		}
	}
	// one keeps only the asked seat of v, whose dir is d, and reads its capture.
	one := func(v *dashboard.Task, d task.SeatDir, host pane.Host) error {
		i := slices.IndexFunc(v.Seats, func(sv dashboard.Seat) bool { return sv.Name == seat })
		if i < 0 {
			return noSeat(id, seat)
		}
		v.Seats = v.Seats[i : i+1]
		tag, state := id+"/"+seat, v.Seats[0].State
		var kept bool
		s.Capture, kept = screen(d, tag, state, host)
		switch {
		case state == "alive" || state == "unknown" || len(s.Capture) > 0:
		case state == "starting":
			s.CaptureNote = fmt.Sprintf("%s is starting: munsu start has not spawned it yet, so it has no capture", tag)
		case v.Seats[0].Exit != "":
			s.CaptureNote = fmt.Sprintf("%s has no saved capture; it ran and stopped: %s", tag, v.Seats[0].Exit)
		case kept:
			s.CaptureNote = fmt.Sprintf("%s has no saved capture: its pane is still open but shows nothing", tag)
		default:
			s.CaptureNote = fmt.Sprintf("%s has no saved capture: its pane never opened, or closed before munsu read it; when a seat does not start, the munsu command that spawned it prints why, or the watcher tells its lead", tag)
		}
		return nil
	}
	var statuses []plugin.Status
	if a.cfgErr != nil {
		s.ConfigError, s.ConfigStep = esc.Strip(a.cfgErr.Error()), a.configStep()
	} else {
		statuses = a.e.Plugins.List()
	}
	parents := map[string]bool{}
	for _, t := range ts {
		if pid, _, ok := strings.Cut(t.Parent, "/"); ok {
			parents[pid] = true
		}
	}
	for _, t := range ts {
		if id != "" && t.ID != id {
			continue
		}
		v, host := a.taskView(t, statuses)
		v.Done = v.Done && !parents[t.ID]
		if id != "" && seat == "" {
			old, _ := task.Records(a.e, id)
			v.Older = olderList(old)
		}
		if seat != "" {
			if err := one(&v, t.SeatDir(seat), host); err != nil {
				return s, err
			}
		}
		s.Tasks = append(s.Tasks, v)
	}
	if rec != nil {
		v := stoppedView(rec)
		if seat != "" {
			v.Older = nil
			if err := one(&v, rec.SeatDir(seat), nil); err != nil {
				return s, err
			}
		}
		s.Tasks = append(s.Tasks, v)
	}
	switch {
	case len(liveIDs(s.Tasks)) == 0:
	case s.Watcher == beat.WatcherStopped:
		s.WatcherNote = "no watcher runs, so hand-ins and mail wait"
	case s.Watcher == beat.WatcherStale:
		s.WatcherNote = "the watcher has not beaten for " + dur(beat.StaleAfter) + ", so hand-ins and mail wait"
	}
	if s.WatcherNote != "" {
		s.WatcherStep = a.serviceStep(s.Watcher, b)
	}
	return s, nil
}

// liveIDs are the ids of the live tasks.
func liveIDs(ts []dashboard.Task) []string {
	var ids []string
	for _, t := range ts {
		if t.State == "live" {
			ids = append(ids, t.ID)
		}
	}
	return ids
}

func noSeat(id, seat string) error {
	return fmt.Errorf("task %s has no seat %s; list its seats with munsu ls %s", id, seat, id)
}

// olderList is rs as the older records ls shows: never nil, so an empty list still prints.
func olderList(rs []task.DoneRecord) []dashboard.Older {
	out := []dashboard.Older{}
	for _, r := range rs {
		out = append(out, dashboard.Older{At: r.At.Format(time.RFC3339), Path: r.Dir})
	}
	return out
}

// stoppedView is a task that is no longer live, from its newest tasks/.done record: the lead's
// unacked mail, and each seat that ran, stopped, with its last status, its unacked mail and why
// it exited.
func stoppedView(r *task.Record) dashboard.Task {
	v := dashboard.Task{ID: r.ID, Project: r.Project, Layout: r.Layout.Name, Lead: r.Lead, Parent: r.Parent, State: "stopped",
		Unacked: len(r.UnackedMail("lead")), Seats: []dashboard.Seat{}, Rounds: []dashboard.Round{}, Plugins: []dashboard.Plugin{},
		Stopped: &dashboard.Stopped{At: r.At.Format(time.RFC3339), Why: r.Why, Path: r.Dir, PendingApply: r.PendingApply()},
		Older:   olderList(r.Older)}
	if v.Unacked > 0 {
		v.UnackedNext = "its lead mail is in " + r.SeatDir("lead").Inbox() + "/"
	}
	ents, _ := os.ReadDir(task.SeatsDir(r.Dir))
	for _, d := range ents {
		if d.Name() == "lead" {
			continue
		}
		ss := r.SeatDir(d.Name()).Read()
		if ss.SeatErr != nil {
			if !noSeatYAML(ss.SeatErr) {
				v.Seats = append(v.Seats, unreadable(r.ID, d.Name(), r.SeatDir(d.Name()), ss.SeatErr))
			}
			continue
		}
		st := ss.Seat
		sv := dashboard.Seat{Name: d.Name(), Role: st.Role, Harness: st.Harness, State: "stopped",
			Unacked: len(r.UnackedMail(d.Name())), Exit: r.ExitWhy(d.Name(), st.Gen)}
		_, sv.Dynamic = r.Dynamic[d.Name()]
		sv.Status, sv.Percent = ss.Status.Text, ss.Status.Percent
		v.Seats = append(v.Seats, sv)
	}
	rs, _ := r.Rounds()
	for _, rd := range rs {
		v.Rounds = append(v.Rounds, dashboard.Round{N: rd.N, Sha: rd.Sha, Outcome: cmp.Or(rd.Outcome, "open"), Reasons: reasons(r.Task, rd.N)})
		v.Stopped.Outcome = v.Rounds[len(v.Rounds)-1].Outcome
	}
	v.Done = seatsDone(v)
	return v
}

// seatsDone is dashboard.Task.Done but for its child tasks: v has a seat, none alive, unknown or
// unreadable, and its latest round has an outcome.
func seatsDone(v dashboard.Task) bool {
	return len(v.Seats) > 0 && len(v.Rounds) > 0 && v.Rounds[len(v.Rounds)-1].Outcome != "open" &&
		!slices.ContainsFunc(v.Seats, func(sv dashboard.Seat) bool {
			return slices.Contains([]string{"alive", "unknown", "unreadable"}, sv.State)
		})
}

// noSeatYAML is whether a seat.yaml read failed for want of one: its seat dir is not written yet,
// or the entry in seats/ is a file, such as a .DS_Store, and no seat at all.
func noSeatYAML(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// unreadable is the row of seat id/name, whose seat.yaml in d exists but does not read.
func unreadable(id, name string, d task.SeatDir, err error) dashboard.Seat {
	return dashboard.Seat{Name: name, State: "unreadable",
		Next: []string{fmt.Sprintf("seat.yaml of %s/%s: %s; fix or remove %s", id, name, esc.Strip(err.Error()), d.SeatYAML())}}
}

func (a *app) taskView(t *task.Task, statuses []plugin.Status) (dashboard.Task, pane.Host) {
	dir := task.TaskDir(a.e.Home, t.ID)
	v := dashboard.Task{ID: t.ID, Project: t.Project, Layout: t.Layout.Name, Lead: t.Lead, Parent: t.Parent, State: "live", NoticeUnacked: t.CouncilNoticeUnacked(a.e),
		Unacked: len(t.UnackedMail("lead")), Seats: []dashboard.Seat{}, Rounds: []dashboard.Round{}, Plugins: []dashboard.Plugin{}}
	if v.Unacked > 0 {
		v.UnackedNext = "munsu inbox " + t.ID
	}
	// From inside a seat Host refuses, so a seat with a pane reads unknown.
	inSeat := a.e.Seat != ""
	host, herr := a.e.Host(t.Host)
	asked := map[string]bool{}
	ents, _ := os.ReadDir(task.SeatsDir(dir))
	for _, d := range ents {
		if d.Name() == "lead" {
			continue
		}
		sd := t.SeatDir(d.Name())
		ss := sd.Read()
		if ss.SeatErr != nil {
			if !noSeatYAML(ss.SeatErr) {
				v.Seats = append(v.Seats, unreadable(t.ID, d.Name(), sd, ss.SeatErr))
			}
			continue
		}
		st := ss.Seat
		sv := dashboard.Seat{Name: d.Name(), Role: st.Role, Harness: st.Harness, Attention: st.Attention,
			Unacked: len(t.UnackedMail(d.Name())), Exit: t.ExitWhy(d.Name(), st.Gen), State: "dead",
			Tree: esc.Strip(st.Tree.Path), Branch: esc.Strip(st.Branch)}
		_, sv.Dynamic = t.Dynamic[d.Name()]
		sv.Hold, sv.Held = ss.Hold, ss.Held
		sv.Status, sv.Percent, sv.Next = ss.Status.Text, ss.Status.Percent, task.NextLines(task.LatestBody(sd))
		sv.HandinWaits = t.HandinWaits(d.Name())
		sv.HandinQueued = ss.Done && t.Layout.Roles[st.Role].Access != "read"
		switch {
		case st.Retired:
			sv.State = "retired"
		case ss.IdentErr != nil:
			if task.Spawning(a.e.Home, t.ID) {
				sv.State = "starting"
			}
		case herr != nil:
			sv.State = "unknown"
		default:
			sv.State = map[pane.State]string{pane.Alive: "alive", pane.Dead: "dead", pane.Unknown: "unknown"}[host.Alive(t.ID+"/"+d.Name(), ss.Ident)]
			asked[d.Name()] = true
		}
		// The watcher's silent rule: a seat with access that is not idle and whose capture,
		// saved to last.txt on each change outside its adapter's quiet_ignore lines, has not
		// changed for silent_after. The watcher skips a seat with attention, a reader that is
		// done, and a seat whose turn failed, which gets failed instead.
		bz := harness.ParseBusy(ss.Busy, st.Gen)
		sv.Busy = bz == harness.Working
		access := t.Layout.Roles[st.Role].Access
		skipped := st.Attention != "" || access == "read" && t.ReaderDone(d.Name()) || harness.Failed(ss.Busy, st.Gen)
		if ss.LastErr == nil && sv.State == "alive" && bz != harness.Idle && access != "none" && !skipped {
			sv.Quiet, sv.SilentAfter = time.Since(ss.Last).Truncate(time.Second), cmp.Or(t.Layout.Watch.SilentAfter, 20*time.Minute)
		}
		if (sv.State == "dead" || inSeat && sv.State == "unknown") && t.ReaderEnded(d.Name()) {
			sv.State = "ended"
			sv.EndStep, _ = a.e.DeadStep(t, d.Name())
		}
		if sv.State == "dead" || sv.State == "retired" {
			sv.DeadStep, sv.Revives = a.e.DeadStep(t, d.Name())
		}
		v.Seats = append(v.Seats, sv)
	}
	// The host cannot tell a lost pane server from seats that all exited, so every seat asked
	// reading dead at once is what it reports.
	var dead []string
	for _, sv := range v.Seats {
		if asked[sv.Name] && sv.State != "ended" && sv.State != "retired" {
			if sv.State != "dead" {
				dead = nil
				break
			}
			dead = append(dead, sv.Name)
		}
	}
	if len(dead) >= 2 {
		v.AllDead, v.AllDeadNext = true, t.AllDeadStep(dead)
	}
	rs, _ := t.Rounds()
	for _, r := range rs {
		rv := dashboard.Round{N: r.N, Sha: r.Sha, Outcome: cmp.Or(r.Outcome, "open"), Reasons: []dashboard.Reason{}}
		if fi, err := os.Stat(filepath.Join(dir, "round")); err == nil && r.Outcome == "" {
			rv.Age, rv.Timeout = time.Since(fi.ModTime()).Truncate(time.Second), t.Layout.Watch.ReviewTimeout
		}
		rv.Reasons = reasons(t, r.N)
		v.Rounds = append(v.Rounds, rv)
	}
	v.Done = seatsDone(v)
	if a.cfgErr != nil {
		for _, n := range slices.Sorted(slices.Values(t.Plugins)) {
			b, _ := store.ReadNoFollow(filepath.Join(dir, "status", n), 1<<10)
			v.Plugins = append(v.Plugins, dashboard.Plugin{Name: n, State: "unknown", Cause: configDoesNotLoad, Status: strings.TrimSpace(esc.Strip(string(b)))})
		}
		return v, host
	}
	active := a.e.Plugins.Active(t.Project)
	for _, n := range slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(t.Plugins), active...)))) {
		pv := dashboard.Plugin{Name: n, State: "not in config"}
		for _, st := range statuses {
			if st.Name == n && st.State != "installed" && st.State != "broken" && (st.Project == "" || st.Project == t.Project) {
				pv.State, pv.Cause = st.State, st.Cause
			}
		}
		switch {
		case !slices.Contains(t.Plugins, n):
			pv.Drift = "enabled after start"
		case !slices.Contains(active, n):
			pv.Drift = "not active now; the snapshot still runs it"
		}
		b, _ := store.ReadNoFollow(filepath.Join(dir, "status", n), 1<<10)
		pv.Status = strings.TrimSpace(esc.Strip(string(b)))
		v.Plugins = append(v.Plugins, pv)
	}
	return v, host
}

// reasons are the verdicts of round n's readers of t, live or a stopped record.
func reasons(t *task.Task, n int) []dashboard.Reason {
	out := []dashboard.Reason{}
	for _, rd := range t.Readers(n) {
		b, _ := store.ReadNoFollow(t.SeatDir(rd).Verdict(), 1<<10)
		f := strings.Fields(string(b))
		if len(f) == 0 {
			continue
		}
		rsn := dashboard.Reason{Seat: rd, Verdict: f[0], Text: strings.Join(f[1:], " ")}
		if f[0] != "ABSENT" && len(f) > 1 {
			rsn.Path = filepath.Join(t.SeatDir(rd).Files(), f[1]+".md")
			body, _ := store.ReadNoFollow(rsn.Path, 256<<10)
			rsn.Text = reason(esc.Strip(string(body)))
		}
		out = append(out, rsn)
	}
	return out
}

// reason is a verdict body's first line that is neither blank nor a heading, its Remember
// sections left out.
func reason(body string) string {
	for _, l := range strings.Split(task.Without(body, "Remember"), "\n") {
		l = strings.TrimSpace(l)
		if h := strings.TrimLeft(l, "#"); l != "" && (h == l || h != "" && h[0] != ' ') {
			return l
		}
	}
	return ""
}

// screen reads seat tag's pane while it is alive, else the last.txt saved in its seat dir, else
// the pane a dead seat left open, which the watcher has yet to save; stripped of control bytes,
// and empty when nothing is shown. kept reports that a dead seat's open pane was read. The seat's
// ident in d picks its pane.
func screen(d task.SeatDir, tag, state string, host pane.Host) (lines []string, kept bool) {
	var id pane.Ident
	if host != nil {
		store.ReadYAML(d.Ident(), 1<<20, &id)
	}
	if state == "alive" {
		s, _ := host.Read(tag, id, 200)
		lines = s.Lines
	}
	if lines == nil {
		b, _ := store.ReadNoFollow(d.Last(), 1<<20)
		if saved := strings.TrimRight(string(b), "\n"); saved != "" {
			lines = strings.Split(saved, "\n")
		}
	}
	if lines == nil && state == "dead" && host != nil {
		s, err := host.Read(tag, id, 200)
		lines, kept = s.Lines, err == nil
	}
	if !shown(lines) {
		return []string{}, kept
	}
	lines = slices.Clone(lines)
	for i := range lines {
		lines[i] = esc.Strip(lines[i])
	}
	return lines, kept
}

// shown reports whether a screen has a line that is not blank.
func shown(lines []string) bool {
	return slices.ContainsFunc(lines, func(l string) bool { return strings.TrimSpace(l) != "" })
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
			return dashboard.Run(dashboard.Deps{Home: a.e.Home, Labels: a.e.Config.Labels, Snapshot: a.snapshot, Run: a.quiet})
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
func (a *app) render(w io.Writer, s dashboard.Snapshot, title string) {
	r := a.r()
	n := fmt.Sprintf("%d tasks", len(s.Tasks))
	if len(s.Tasks) == 1 {
		n = "1 task"
	}
	fmt.Fprintln(w, r.Header("ls", n, dashboard.Pills(s)...))
	if s.ConfigError != "" {
		fmt.Fprintln(w, " "+ui.Mark(ui.Failed, configDoesNotLoad+": "+s.ConfigError))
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
