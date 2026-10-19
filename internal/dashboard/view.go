package dashboard

import (
	"cmp"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

var (
	bold = lipgloss.NewStyle().Bold(true)
	dim  = lipgloss.NewStyle().Faint(true)
	good = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	warn = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	bad  = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
)

// TaskLine is a task's line in ls and the dashboard.
func TaskLine(label func(string) string, t Task) string {
	lead := label("lead") + " " + cmp.Or(t.Lead, t.Parent)
	if t.Lead == "" && t.Parent == "" {
		lead = label("lead") + " has no pane"
	}
	if t.Unacked > 0 {
		lead += warn.Render(fmt.Sprintf(" (%d unacked)", t.Unacked))
	}
	return fmt.Sprintf("%s  %s  %s  %s", bold.Render(t.ID), t.Layout, dim.Render(t.Project), lead)
}

// SeatLine is a seat's line in ls and the dashboard.
func SeatLine(label func(string) string, s Seat) string {
	state := map[string]string{"alive": good.Render("alive"), "dead": bad.Render("dead"), "unknown": warn.Render("unknown")}[s.State]
	line := fmt.Sprintf("%s  %s  %s  %s  fence %s", s.Name, label(s.Role), s.Harness, cmp.Or(state, dim.Render(s.State)), cmp.Or(s.Level, "?"))
	if !s.Fenced && s.State == "alive" {
		line += warn.Render(" unfenced")
	}
	if s.Unacked > 0 {
		line += warn.Render(fmt.Sprintf("  %d unacked", s.Unacked))
	}
	if s.Attention != "" {
		line += bad.Render("  needs you: " + s.Attention)
	}
	return line
}

// RoundLine and PluginLine are a round's and a plugin's lines in ls and the dashboard.
func RoundLine(r Round) string {
	o := warn.Render(r.Outcome)
	switch r.Outcome {
	case "PASS":
		o = good.Render(r.Outcome)
	case "FAIL", "STALLED":
		o = bad.Render(r.Outcome)
	}
	return fmt.Sprintf("round %d  %s  %s", r.N, r.Sha[:min(len(r.Sha), 12)], o)
}

func PluginLine(p Plugin) string {
	line := fmt.Sprintf("plugin %s %s", p.Name, p.State)
	for _, extra := range []string{p.Cause, p.Drift, p.Status} {
		if extra != "" {
			line += "; " + extra
		}
	}
	return line
}

type row struct {
	text string
	seat string // <id>/<seat> on a seat's row
}

// rows is the task and seat tree: each task, its seats, rounds and plugins, then its children.
func (m *model) rows() []row {
	var out []row
	ids, kids, roots := map[string]bool{}, map[string][]Task{}, []Task{}
	for _, t := range m.snap.Tasks {
		ids[t.ID] = true
	}
	for _, t := range m.snap.Tasks {
		if pid, _, _ := strings.Cut(t.Parent, "/"); ids[pid] {
			kids[pid] = append(kids[pid], t)
		} else {
			roots = append(roots, t)
		}
	}
	var walk func(t Task, in string)
	walk = func(t Task, in string) {
		out = append(out, row{text: in + TaskLine(m.label, t)})
		in += "  "
		for _, s := range t.Seats {
			out = append(out, row{text: in + SeatLine(m.label, s), seat: t.ID + "/" + s.Name})
		}
		for _, r := range t.Rounds {
			out = append(out, row{text: in + RoundLine(r)})
			for _, rs := range r.Reasons {
				out = append(out, row{text: in + fmt.Sprintf("  %s %s: %s", rs.Seat, rs.Verdict, rs.Text)})
			}
		}
		for _, p := range t.Plugins {
			out = append(out, row{text: in + dim.Render(PluginLine(p))})
		}
		for _, c := range kids[t.ID] {
			walk(c, in)
		}
	}
	for _, t := range roots {
		walk(t, "")
	}
	return out
}

func (m *model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	return v
}

func (m *model) render() string {
	avail := m.h - 2
	var bottom []string
	if m.showEv {
		bottom = append(bottom, box("Events", last(m.events, 4), m.w, 6)...)
		avail -= 6
	}
	if m.showNo {
		bottom = append(bottom, box("Notices", last(m.notices, 4), m.w, 6)...)
		avail -= 6
	}
	lw, lh := m.w, avail/2
	if m.w >= 120 {
		lw, lh = m.w*11/20, avail
	}
	var list []string
	at := 0
	for i, r := range m.rows() {
		mark := "  "
		if r.seat != "" && r.seat == m.sel {
			mark, at = "▌ ", i
		}
		list = append(list, mark+r.text)
	}
	list = list[max(0, min(at-(lh-3), len(list)-(lh-2))):]
	if len(list) == 0 {
		list = []string{dim.Render("no tasks; start one with munsu start <id> -m TEXT")}
	}
	seats, scr := box("Seats", list, lw, lh), box(strings.TrimSpace("Screen "+m.sel), last(m.snap.Screen, avail-lh-2), m.w, avail-lh)
	if m.w >= 120 {
		scr = box(strings.TrimSpace("Screen "+m.sel), last(m.snap.Screen, avail-2), m.w-lw, avail)
		for i := range seats {
			seats[i] += scr[i]
		}
		scr = nil
	}
	lines := append(append(append([]string{fit(m.header(), m.w)}, seats...), scr...), bottom...)
	return strings.Join(append(lines, fit(m.footer(), m.w)), "\n")
}

func (m *model) header() string {
	alive, needs, unacked := 0, 0, 0
	for _, t := range m.snap.Tasks {
		unacked += t.Unacked
		for _, s := range t.Seats {
			unacked += s.Unacked
			if s.State == "alive" {
				alive++
			}
			if s.Attention != "" {
				needs++
			}
		}
	}
	h := fmt.Sprintf("%s  %d tasks · %d seats alive · %d unacked · ", bold.Render("munsu"), len(m.snap.Tasks), alive, unacked)
	if needs > 0 {
		h += bad.Render(fmt.Sprintf("needs you %d", needs))
	} else {
		h += "needs you 0"
	}
	if m.snap.Unconfined {
		h += warn.Render(" · unconfined seat present")
	}
	return h
}

func (m *model) footer() string {
	switch {
	case m.input != nil:
		return "send to " + m.sel + ": " + *m.input + "▌  enter send · esc cancel"
	case m.asking != "":
		return warn.Render("stop " + m.asking + "? y stops it, any other key cancels")
	case m.note != "":
		return m.note
	}
	return dim.Render("j/k move  ⏎ attach  s send  r review  R restart  x stop  e/n panes  q quit")
}

// box draws lines in a rounded border of w x h with the title in its top edge.
func box(title string, lines []string, w, h int) []string {
	if h < 2 || w < 4 {
		return nil
	}
	top := "╭─ " + title + " "
	out := []string{fit(top+strings.Repeat("─", max(0, w-1-lipgloss.Width(top))), w-1) + "╮"}
	for i := range h - 2 {
		l := ""
		if i < len(lines) {
			l = lines[i]
		}
		out = append(out, "│ "+fit(l, w-4)+" │")
	}
	return append(out, "╰"+strings.Repeat("─", w-2)+"╯")
}

// fit truncates or pads s to w cells.
func fit(s string, w int) string {
	s = lipgloss.NewStyle().MaxWidth(w).Render(s)
	return s + strings.Repeat(" ", max(0, w-lipgloss.Width(s)))
}

func last(lines []string, n int) []string { return lines[max(0, len(lines)-max(n, 0)):] }
