package cli

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/dashboard"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

const unconfinedLine = "unconfined seat present: isolation guarantees void for the whole home"

func (a *app) lsCmd() *cobra.Command {
	var tr bool
	c := &cobra.Command{Use: "ls [<id>[/<seat>]]", Short: "Show tasks, seats, rounds and a seat's screen or transcript", Args: args(0, 1),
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
				s.Screen, err = transcript(a.e.Home, id, seat)
			}
			if err != nil {
				return err
			}
			title := "Screen " + id + "/" + seat
			if tr {
				title = "Transcript " + id + "/" + seat
			}
			a.emit(s, func(w io.Writer) { a.render(w, s, title) })
			return nil
		}}
	c.Flags().BoolVar(&tr, "transcript", false, "print the seat's whole transcript instead of its screen")
	return c
}

// snapshot reads every live task, or one, and with seat that seat's screen. Unconfined is
// home-wide: it counts every live task's seats (§2).
func (a *app) snapshot(id, seat string) (dashboard.Snapshot, error) {
	s := dashboard.Snapshot{Tasks: []dashboard.Task{}, Watcher: map[pane.State]string{pane.Alive: "running", pane.Dead: "stopped"}[task.Watcher(a.e.Home)]}
	if s.Watcher == "" {
		s.Watcher = "unknown"
	}
	var rec *task.Record
	if id != "" {
		if _, err := task.Load(a.e, id); err != nil {
			var serr error
			if rec, serr = task.Stopped(a.e, id); serr != nil || rec == nil {
				return s, cmp.Or(serr, err)
			}
			if seat != "" {
				return s, noSeat(id, seat)
			}
		}
	}
	ts, err := task.List(a.e)
	if err != nil {
		return s, err
	}
	statuses := a.e.Plugins.List()
	parents := map[string]bool{}
	for _, t := range ts {
		if pid, _, ok := strings.Cut(t.Parent, "/"); ok {
			parents[pid] = true
		}
	}
	for _, t := range ts {
		v, host := a.taskView(t, statuses)
		v.Done = v.Done && !parents[t.ID]
		for _, sv := range v.Seats {
			s.Unconfined = s.Unconfined || sv.State == "alive" && !sv.Fenced
		}
		if id != "" && t.ID != id {
			continue
		}
		if seat != "" {
			i := slices.IndexFunc(v.Seats, func(sv dashboard.Seat) bool { return sv.Name == seat })
			if i < 0 {
				return s, noSeat(id, seat)
			}
			v.Seats = v.Seats[i : i+1]
			s.Screen = screen(a.e.Home, t, seat, v.Seats[0].State, host)
		}
		s.Tasks = append(s.Tasks, v)
	}
	if rec != nil {
		s.Tasks = append(s.Tasks, stoppedView(rec))
	}
	if live := liveIDs(s.Tasks); s.Watcher == "stopped" && len(live) > 0 {
		s.WatcherNote, s.WatcherStep = "no watcher runs, so hand-ins and mail wait", task.WakeStep(live)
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

// stoppedView is a task that is no longer live, from its newest tasks/.done record.
func stoppedView(r *task.Record) dashboard.Task {
	v := dashboard.Task{ID: r.ID, Project: r.Project, Layout: r.Layout.Name, Lead: r.Lead, Parent: r.Parent, FenceFloor: r.FenceFloor, State: "stopped",
		Seats: []dashboard.Seat{}, Rounds: []dashboard.Round{}, Plugins: []dashboard.Plugin{},
		Stopped: &dashboard.Stopped{At: r.At.Format(time.RFC3339), Why: r.Why, Path: r.Dir, Older: r.Older}}
	rs, _ := r.Rounds()
	for _, rd := range rs {
		v.Rounds = append(v.Rounds, dashboard.Round{N: rd.N, Sha: rd.Sha, Outcome: cmp.Or(rd.Outcome, "open"), Reasons: []dashboard.Reason{}})
		v.Stopped.Outcome = v.Rounds[len(v.Rounds)-1].Outcome
	}
	return v
}

func (a *app) taskView(t *task.Task, statuses []plugin.Status) (dashboard.Task, pane.Host) {
	dir := func(elem ...string) string { return a.e.Home.Path(append([]string{"tasks", t.ID}, elem...)...) }
	v := dashboard.Task{ID: t.ID, Project: t.Project, Layout: t.Layout.Name, Lead: t.Lead, Parent: t.Parent, FenceFloor: t.FenceFloor, State: "live", NoticeUnacked: t.CouncilNoticeUnacked(a.e),
		Unacked: unacked(dir("seats", "lead", "inbox"), dir("seats", "lead", "ack")), Seats: []dashboard.Seat{}, Rounds: []dashboard.Round{}, Plugins: []dashboard.Plugin{}}
	host, herr := a.e.Host(t.Host)
	ents, _ := os.ReadDir(dir("seats"))
	for _, d := range ents {
		var st task.Seat
		if d.Name() == "lead" || store.ReadYAML(dir("seats", d.Name(), "seat.yaml"), 1<<20, &st) != nil {
			continue
		}
		sv := dashboard.Seat{Name: d.Name(), Role: st.Role, Harness: st.Harness, Attention: st.Attention, Level: st.Wrap.Level, Fenced: st.Wrap.Fenced,
			Unacked: unacked(dir("seats", d.Name(), "inbox"), dir("seats", d.Name(), "rw", "ack")), State: "dead"}
		_, sv.Dynamic = t.Dynamic[d.Name()]
		_, err := os.Lstat(dir("seats", d.Name(), "hold"))
		held, _ := os.ReadDir(dir("seats", d.Name(), "held"))
		sv.Hold, sv.Held = err == nil, len(held)
		status := task.ReadStatus(a.e.Home, t.ID, d.Name())
		sv.Status, sv.Percent, sv.Next = status.Text, status.Percent, task.NextLines(task.LatestBody(a.e.Home, t.ID, d.Name()))
		var id pane.Ident
		switch {
		case st.Retired:
			sv.State = "retired"
		case store.ReadYAML(dir("seats", d.Name(), "ident"), 1<<20, &id) != nil:
		case herr != nil:
			sv.State = "unknown"
		default:
			sv.State = map[pane.State]string{pane.Alive: "alive", pane.Dead: "dead", pane.Unknown: "unknown"}[host.Alive(t.ID+"/"+d.Name(), id)]
		}
		// The watcher's silent rule (§6): a seat with access that is not idle and whose screen,
		// saved to last.txt on each change, has not changed for silent_after. The watcher skips a
		// seat with attention and a reader that is done.
		data, _ := store.ReadNoFollow(dir("seats", d.Name(), "rw", "busy"), 256)
		bz := harness.ParseBusy(data, st.Gen)
		sv.Busy = bz == harness.Working
		access := t.Layout.Roles[st.Role].Access
		skipped := st.Attention != "" || access == "read" && t.ReaderDone(d.Name())
		if fi, err := os.Stat(dir("seats", d.Name(), "last.txt")); err == nil && sv.State == "alive" && bz != harness.Idle && access != "none" && !skipped {
			sv.Quiet, sv.SilentAfter = time.Since(fi.ModTime()).Truncate(time.Second), cmp.Or(t.Layout.Watch.SilentAfter, 20*time.Minute)
		}
		if sv.State == "dead" && t.ReaderEnded(d.Name()) {
			sv.State = "ended"
			sv.EndStep, _ = t.DeadStep(d.Name())
		}
		if sv.State == "dead" || sv.State == "retired" {
			sv.DeadStep, sv.Revives = t.DeadStep(d.Name())
		}
		v.Seats = append(v.Seats, sv)
	}
	rs, _ := t.Rounds()
	for _, r := range rs {
		rv := dashboard.Round{N: r.N, Sha: r.Sha, Outcome: cmp.Or(r.Outcome, "open"), Reasons: []dashboard.Reason{}}
		if fi, err := os.Stat(dir("round")); err == nil && r.Outcome == "" {
			rv.Age, rv.Timeout = time.Since(fi.ModTime()).Truncate(time.Second), t.Layout.Watch.ReviewTimeout
		}
		for _, rd := range t.Readers(r.N) {
			b, _ := store.ReadNoFollow(dir("seats", rd, "verdict"), 1<<10)
			f := strings.Fields(string(b))
			if len(f) == 0 {
				continue
			}
			rsn := dashboard.Reason{Seat: rd, Verdict: f[0], Text: strings.Join(f[1:], " ")}
			if f[0] != "ABSENT" && len(f) > 1 {
				rsn.Path = dir("seats", rd, "files", f[1]+".md")
				body, _ := store.ReadNoFollow(rsn.Path, 256<<10)
				rsn.Text = reason(plugin.Strip(string(body)))
			}
			rv.Reasons = append(rv.Reasons, rsn)
		}
		v.Rounds = append(v.Rounds, rv)
	}
	v.Done = len(v.Seats) > 0 && len(v.Rounds) > 0 && v.Rounds[len(v.Rounds)-1].Outcome != "open" &&
		!slices.ContainsFunc(v.Seats, func(sv dashboard.Seat) bool { return sv.State == "alive" || sv.State == "unknown" })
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
		b, _ := store.ReadNoFollow(dir("status", n), 1<<10)
		pv.Status = strings.TrimSpace(plugin.Strip(string(b)))
		v.Plugins = append(v.Plugins, pv)
	}
	return v, host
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

// unacked counts the messages in inbox with no ack.
func unacked(inbox, ack string) int {
	ents, _ := os.ReadDir(inbox)
	n := 0
	for _, d := range ents {
		if _, err := os.Lstat(ack + "/" + d.Name()); err != nil {
			n++
		}
	}
	return n
}

// screen reads a live seat's pane, else its saved last.txt, stripped of control bytes.
func screen(h store.Home, t *task.Task, seat, state string, host pane.Host) []string {
	var lines []string
	if state == "alive" {
		lines, _ = host.Read(t.ID+"/"+seat, 200)
	}
	if lines == nil {
		b, _ := store.ReadNoFollow(h.Path("tasks", t.ID, "seats", seat, "last.txt"), 1<<20)
		lines = strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	}
	for i := range lines {
		lines[i] = plugin.Strip(lines[i])
	}
	return lines
}

func (a *app) label(role string) string { return cmp.Or(a.e.Config.Labels[role], role) }

func (a *app) dashboardCmd() *cobra.Command {
	return &cobra.Command{Use: "dashboard", Short: "Live view of tasks and seats; keys run attach, send, review, restart and stop", Args: args(0, 0),
		RunE: func(c *cobra.Command, _ []string) error {
			if !a.tty {
				return a.lsCmd().RunE(c, nil)
			}
			return dashboard.Run(dashboard.Deps{Home: a.e.Home, Labels: a.e.Config.Labels, Snapshot: a.snapshot, Run: a.quiet})
		}}
}

// quiet runs one munsu command with its output discarded, so the dashboard's keys take the
// commands' own paths.
func (a *app) quiet(args ...string) error {
	c := *a
	c.out, c.err, c.tty, c.prompt = io.Discard, io.Discard, false, false
	r := c.root()
	r.SetArgs(args)
	r.SetOut(io.Discard)
	r.SetErr(io.Discard)
	return r.Execute()
}

// render draws the title bar, a panel per task tree, the seat's screen or transcript under
// a rule named by title, then the notes and next steps.
func (a *app) render(w io.Writer, s dashboard.Snapshot, title string) {
	r := a.r()
	n := fmt.Sprintf("%d tasks", len(s.Tasks))
	if len(s.Tasks) == 1 {
		n = "1 task"
	}
	fmt.Fprintln(w, r.Header("ls", n, dashboard.Pills(s, false)...))
	if len(s.Tasks) == 0 {
		fmt.Fprintln(w, ui.Dim("no tasks; start one with munsu start <id> -m TEXT"))
	} else {
		fmt.Fprintln(w, dashboard.Panels(a.label, s, r))
	}
	if s.Screen != nil {
		head := ui.Dim("── ") + ui.Bold(title) + " "
		fmt.Fprintln(w, head+ui.Dim(strings.Repeat("─", max(0, r.W-lipgloss.Width(head)))))
		fmt.Fprintln(w, strings.Join(s.Screen, "\n"))
	}
	var notes []string
	if s.WatcherNote != "" {
		notes = append(notes, s.WatcherNote)
	}
	if s.Unconfined {
		notes = append(notes, unconfinedLine)
	}
	if f := r.Footer(notes, dashboard.Steps(s)); f != "" {
		fmt.Fprintln(w, f)
	}
}
