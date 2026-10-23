package cli

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"
	"charm.land/lipgloss/v2/tree"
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
			a.emit(s, func(w io.Writer) { a.render(w, s) })
			return nil
		}}
	c.Flags().BoolVar(&tr, "transcript", false, "print the seat's whole transcript instead of its screen")
	return c
}

// snapshot reads every live task, or one, and with seat that seat's screen. Unconfined is
// home-wide: it counts every live task's seats (§2).
func (a *app) snapshot(id, seat string) (dashboard.Snapshot, error) {
	s := dashboard.Snapshot{Tasks: []dashboard.Task{}}
	if id != "" {
		if _, err := task.Load(a.e, id); err != nil {
			return s, err
		}
	}
	ts, err := task.List(a.e)
	if err != nil {
		return s, err
	}
	statuses := a.e.Plugins.List()
	for _, t := range ts {
		v, host := a.taskView(t, statuses)
		for _, sv := range v.Seats {
			s.Unconfined = s.Unconfined || sv.State == "alive" && !sv.Fenced
		}
		if id != "" && t.ID != id {
			continue
		}
		if seat != "" {
			i := slices.IndexFunc(v.Seats, func(sv dashboard.Seat) bool { return sv.Name == seat })
			if i < 0 {
				return s, fmt.Errorf("task %s has no seat %s; list its seats with munsu ls %s", id, seat, id)
			}
			v.Seats = v.Seats[i : i+1]
			s.Screen = screen(a.e.Home, t, seat, v.Seats[0].State, host)
		}
		s.Tasks = append(s.Tasks, v)
	}
	return s, nil
}

func (a *app) taskView(t *task.Task, statuses []plugin.Status) (dashboard.Task, pane.Host) {
	dir := func(elem ...string) string { return a.e.Home.Path(append([]string{"tasks", t.ID}, elem...)...) }
	v := dashboard.Task{ID: t.ID, Project: t.Project, Layout: t.Layout.Name, Lead: t.Lead, Parent: t.Parent, FenceFloor: t.FenceFloor,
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
	active := a.e.Plugins.Active(t.Project)
	for _, n := range slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(t.Plugins), active...)))) {
		pv := dashboard.Plugin{Name: n, State: "not in config"}
		for _, st := range statuses {
			if st.Name == n && (st.Project == "" || st.Project == t.Project) {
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

func (a *app) render(w io.Writer, s dashboard.Snapshot) {
	if len(s.Tasks) == 0 {
		fmt.Fprintln(w, ui.Dim("no tasks; start one with munsu start <id> -m TEXT"))
	}
	nodes, roots := map[string]*tree.Tree{}, []*tree.Tree{}
	for _, v := range s.Tasks {
		n := tree.Root(dashboard.TaskLine(a.label, v))
		if len(v.Seats) > 0 {
			n.Child(a.seatTable(v.Seats))
		}
		for _, r := range v.Rounds {
			rt := tree.Root(dashboard.RoundLine(r))
			for _, rs := range r.Reasons {
				rt.Child(fmt.Sprintf("%s %s: %s", rs.Seat, rs.Verdict, rs.Text))
			}
			n.Child(rt)
		}
		for _, p := range v.Plugins {
			n.Child(dashboard.PluginLine(p))
		}
		nodes[v.ID] = n
	}
	for _, v := range s.Tasks {
		if pid, _, _ := strings.Cut(v.Parent, "/"); nodes[pid] != nil {
			nodes[pid].Child(nodes[v.ID])
		} else {
			roots = append(roots, nodes[v.ID])
		}
	}
	for _, n := range roots {
		fmt.Fprintln(w, trimRows(n.String()))
	}
	if s.Unconfined {
		fmt.Fprintln(w, ui.Warn(unconfinedLine))
	}
	if s.Screen != nil {
		fmt.Fprintln(w, ui.Dim("── screen ──"))
		fmt.Fprintln(w, strings.Join(s.Screen, "\n"))
	}
}

// seatTable is a task's seats in aligned columns, what needs the Human first in its notes.
func (a *app) seatTable(seats []dashboard.Seat) string {
	head := []string{"", "SEAT", "STATE", "ROLE", "HARNESS", "FENCE", "NOTES"}
	t := table.New().Border(lipgloss.HiddenBorder()).BorderTop(false).BorderBottom(false).BorderLeft(false).BorderRight(false).BorderHeader(false).BorderColumn(false).
		StyleFunc(func(row, col int) lipgloss.Style {
			pad := 2
			switch col {
			case 0:
				pad = 1
			case len(head) - 1:
				pad = 0
			}
			st := lipgloss.NewStyle().PaddingRight(pad)
			if row == table.HeaderRow {
				return st.Foreground(ui.T().Dim)
			}
			return st
		}).Headers(head...)
	for _, s := range seats {
		urgent, rest := dashboard.Flags(s)
		t.Row(dashboard.Mark(s), s.Name, s.State, a.label(s.Role), s.Harness, cmp.Or(s.Level, "?"), strings.Join(append(urgent, rest...), "  "))
	}
	return t.String()
}

var lineTail = regexp.MustCompile(`(?m)(?: |\x1b\[[0-9;:]*m)+$`)

// trimRows drops the spaces from each line's tail of spaces and SGR escapes, keeping the
// escapes: lipgloss pads a table's cells to their column's width, an empty styled cell too, and
// a tree child's lines to the child's width.
func trimRows(s string) string {
	return lineTail.ReplaceAllStringFunc(s, func(t string) string { return strings.ReplaceAll(t, " ", "") })
}
