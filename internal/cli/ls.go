package cli

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"charm.land/lipgloss/v2/tree"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/spf13/cobra"
)

const unconfinedLine = "unconfined seat present: isolation guarantees void for the whole home"

// snapshot is the ls --json contract.
type snapshot struct {
	Tasks      []taskView `json:"tasks"`
	Unconfined bool       `json:"unconfined"`
	Screen     []string   `json:"screen,omitempty"`
}

type taskView struct {
	ID      string       `json:"id"`
	Project string       `json:"project"`
	Layout  string       `json:"layout"`
	Lead    string       `json:"lead"`
	Parent  string       `json:"parent,omitempty"`
	Unacked int          `json:"unacked"`
	Seats   []seatView   `json:"seats"`
	Rounds  []roundView  `json:"rounds"`
	Plugins []pluginView `json:"plugins"`
}

type seatView struct {
	Name      string `json:"name"`
	Role      string `json:"role"`
	Harness   string `json:"harness"`
	State     string `json:"state"`
	Attention string `json:"attention,omitempty"`
	Unacked   int    `json:"unacked"`
	Level     string `json:"level"`
	Fenced    bool   `json:"fenced"`
}

type roundView struct {
	N       int          `json:"n"`
	Sha     string       `json:"sha"`
	Outcome string       `json:"outcome"`
	Reasons []reasonView `json:"reasons"`
}

type reasonView struct {
	Seat    string `json:"seat"`
	Verdict string `json:"verdict"`
	Text    string `json:"text"`
	Path    string `json:"path,omitempty"`
}

type pluginView struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Cause  string `json:"cause,omitempty"`
	Drift  string `json:"drift,omitempty"`
	Status string `json:"status,omitempty"`
}

func (a *app) lsCmd() *cobra.Command {
	return &cobra.Command{Use: "ls [<id>[/<seat>]] [--json]", Short: "Show tasks, seats, rounds and a seat's screen", Args: args(0, 1),
		RunE: func(_ *cobra.Command, as []string) error {
			id, seat, _ := strings.Cut(strings.Join(as, ""), "/")
			s, err := a.snapshot(id, seat)
			if err != nil {
				return err
			}
			a.emit(s, func(w io.Writer) { a.render(w, s) })
			return nil
		}}
}

// snapshot reads every live task, or one, and with seat that seat's screen. Unconfined is
// home-wide: it counts every live task's seats (§2).
func (a *app) snapshot(id, seat string) (snapshot, error) {
	s := snapshot{Tasks: []taskView{}}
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
			i := slices.IndexFunc(v.Seats, func(sv seatView) bool { return sv.Name == seat })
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

func (a *app) taskView(t *task.Task, statuses []plugin.Status) (taskView, pane.Host) {
	dir := func(elem ...string) string { return a.e.Home.Path(append([]string{"tasks", t.ID}, elem...)...) }
	v := taskView{ID: t.ID, Project: t.Project, Layout: t.Layout.Name, Lead: t.Lead, Parent: t.Parent,
		Unacked: unacked(dir("seats", "lead", "inbox"), dir("seats", "lead", "ack")), Seats: []seatView{}, Rounds: []roundView{}, Plugins: []pluginView{}}
	host, herr := a.e.Host(t.Host)
	ents, _ := os.ReadDir(dir("seats"))
	for _, d := range ents {
		var st task.Seat
		if d.Name() == "lead" || store.ReadYAML(dir("seats", d.Name(), "seat.yaml"), 1<<20, &st) != nil {
			continue
		}
		sv := seatView{Name: d.Name(), Role: st.Role, Harness: st.Harness, Attention: st.Attention, Level: st.Wrap.Level, Fenced: st.Wrap.Fenced,
			Unacked: unacked(dir("seats", d.Name(), "inbox"), dir("seats", d.Name(), "rw", "ack")), State: "dead"}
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
		v.Seats = append(v.Seats, sv)
	}
	rs, _ := t.Rounds()
	for _, r := range rs {
		rv := roundView{N: r.N, Sha: r.Sha, Outcome: cmp.Or(r.Outcome, "open"), Reasons: []reasonView{}}
		for _, rd := range t.Readers(r.N) {
			b, _ := store.ReadNoFollow(dir("seats", rd, "verdict"), 1<<10)
			f := strings.Fields(string(b))
			if len(f) == 0 {
				continue
			}
			rsn := reasonView{Seat: rd, Verdict: f[0], Text: strings.Join(f[1:], " ")}
			if f[0] != "ABSENT" && len(f) > 1 {
				rsn.Path = dir("seats", rd, "files", f[1]+".md")
				body, _ := store.ReadNoFollow(rsn.Path, 256<<10)
				rsn.Text, _, _ = strings.Cut(strings.TrimSpace(plugin.Strip(string(body))), "\n")
			}
			rv.Reasons = append(rv.Reasons, rsn)
		}
		v.Rounds = append(v.Rounds, rv)
	}
	active := a.e.Plugins.Active(t.Project)
	for _, n := range slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(t.Plugins), active...)))) {
		pv := pluginView{Name: n, State: "not in config"}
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

func (a *app) render(w io.Writer, s snapshot) {
	if len(s.Tasks) == 0 {
		fmt.Fprintln(w, dim.Render("no tasks; start one with munsu start <id> -m TEXT"))
	}
	nodes, roots := map[string]*tree.Tree{}, []*tree.Tree{}
	for _, v := range s.Tasks {
		lead := a.label("lead") + " " + cmp.Or(v.Lead, v.Parent)
		if v.Lead == "" && v.Parent == "" {
			lead = a.label("lead") + " has no pane"
		}
		if v.Unacked > 0 {
			lead += warn.Render(fmt.Sprintf(" (%d unacked)", v.Unacked))
		}
		n := tree.Root(fmt.Sprintf("%s  %s  %s  %s", bold.Render(v.ID), v.Layout, dim.Render(v.Project), lead))
		for _, sv := range v.Seats {
			n.Child(seatLine(a, sv))
		}
		for _, r := range v.Rounds {
			rt := tree.Root(fmt.Sprintf("round %d  %s  %s", r.N, short(r.Sha), outcome(r.Outcome)))
			for _, rs := range r.Reasons {
				rt.Child(fmt.Sprintf("%s %s: %s", rs.Seat, rs.Verdict, rs.Text))
			}
			n.Child(rt)
		}
		for _, p := range v.Plugins {
			line := fmt.Sprintf("plugin %s %s", p.Name, p.State)
			for _, extra := range []string{p.Cause, p.Drift, p.Status} {
				if extra != "" {
					line += "; " + extra
				}
			}
			n.Child(line)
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
		fmt.Fprintln(w, n.String())
	}
	if s.Unconfined {
		fmt.Fprintln(w, warn.Render(unconfinedLine))
	}
	if s.Screen != nil {
		fmt.Fprintln(w, dim.Render("── screen ──"))
		fmt.Fprintln(w, strings.Join(s.Screen, "\n"))
	}
}

func seatLine(a *app, sv seatView) string {
	state := map[string]string{"alive": good.Render("alive"), "dead": bad.Render("dead"), "unknown": warn.Render("unknown")}[sv.State]
	line := fmt.Sprintf("%s  %s  %s  %s  fence %s", sv.Name, a.label(sv.Role), sv.Harness, cmp.Or(state, dim.Render(sv.State)), cmp.Or(sv.Level, "?"))
	if !sv.Fenced && sv.State == "alive" {
		line += warn.Render(" unfenced")
	}
	if sv.Unacked > 0 {
		line += warn.Render(fmt.Sprintf("  %d unacked", sv.Unacked))
	}
	if sv.Attention != "" {
		line += bad.Render("  needs you: " + sv.Attention)
	}
	return line
}

func outcome(o string) string {
	switch o {
	case "PASS":
		return good.Render(o)
	case "FAIL", "STALLED":
		return bad.Render(o)
	}
	return warn.Render(o)
}

func short(sha string) string { return sha[:min(len(sha), 12)] }
