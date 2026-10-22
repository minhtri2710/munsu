package dashboard

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/tree"
	"github.com/minhtri2710/munsu/internal/plugin"
)

// Bold, Dim, Good, Warn and Bad are the styles of every munsu surface.
var (
	Bold    = lipgloss.NewStyle().Bold(true)
	Dim     = lipgloss.NewStyle().Faint(true)
	Good    = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	Warn    = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	Bad     = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	alarm   = Bad.Bold(true).Reverse(true)
	caution = Warn.Bold(true).Reverse(true)
	chosen  = lipgloss.NewStyle().Bold(true).Reverse(true).Inline(true)
	edge    = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(0, 1)
	lit     = lipgloss.Color("12")
	unlit   = lipgloss.Color("8")
)

type keyMap struct {
	Up, Down, PageUp, PageDown, Attach, Send, Next, Review, Restart, Stop, Filter, Events, Notices, Quit, Submit, Newline, Keep, Cancel key.Binding
}

var keys = keyMap{
	Up:       key.NewBinding(key.WithKeys("k", "up")),
	Down:     key.NewBinding(key.WithKeys("j", "down"), key.WithHelp("j/k", "move")),
	PageUp:   key.NewBinding(key.WithKeys("pgup"), key.WithHelp("pgup/pgdn", "scroll screen")),
	PageDown: key.NewBinding(key.WithKeys("pgdown")),
	Attach:   key.NewBinding(key.WithKeys("enter"), key.WithHelp("⏎", "attach")),
	Send:     key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "send")),
	Next:     key.NewBinding(key.WithKeys("1", "2", "3", "4", "5", "6", "7", "8", "9"), key.WithHelp("1-9", "send next")),
	Review:   key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "review")),
	Restart:  key.NewBinding(key.WithKeys("R"), key.WithHelp("R", "restart")),
	Stop:     key.NewBinding(key.WithKeys("x"), key.WithHelp("x", "stop")),
	Filter:   key.NewBinding(key.WithKeys("/"), key.WithHelp("/", "filter")),
	Events:   key.NewBinding(key.WithKeys("e"), key.WithHelp("e/n", "panes")),
	Notices:  key.NewBinding(key.WithKeys("n")),
	Quit:     key.NewBinding(key.WithKeys("q", "ctrl+c"), key.WithHelp("q", "quit")),
	Submit:   key.NewBinding(key.WithKeys("ctrl+s"), key.WithHelp("ctrl+s", "send")),
	Newline:  key.NewBinding(key.WithKeys("enter"), key.WithHelp("⏎", "new line")),
	Keep:     key.NewBinding(key.WithKeys("enter"), key.WithHelp("⏎", "keep")),
	Cancel:   key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel")),
}

func (k keyMap) ShortHelp() []key.Binding {
	return []key.Binding{k.Down, k.Attach, k.Send, k.Review, k.Restart, k.Stop, k.Filter, k.Quit, k.Events}
}

func (k keyMap) FullHelp() [][]key.Binding {
	events, notices := k.Events, k.Notices
	events.SetHelp("e", "events pane")
	notices.SetHelp("n", "notices pane")
	return [][]key.Binding{{k.Down, k.PageUp, k.Quit}, {k.Attach, k.Send, k.Next}, {k.Review, k.Restart, k.Stop}, {k.Filter, events, notices}}
}

// TaskLine is a task's line in ls and the dashboard.
func TaskLine(label func(string) string, t Task) string {
	lead := label("lead") + " " + cmp.Or(t.Lead, t.Parent)
	if t.Lead == "" && t.Parent == "" {
		lead = label("lead") + " has no pane"
	}
	if t.Unacked > 0 {
		lead += Warn.Render(fmt.Sprintf(" (%d unacked)", t.Unacked))
	}
	if t.FenceFloor != "" {
		lead += "  fence floor " + t.FenceFloor
	}
	return fmt.Sprintf("%s  %s  %s  %s", Bold.Render(t.ID), t.Layout, Dim.Render(t.Project), lead)
}

// Mark is a seat's state mark in ls and the dashboard.
func Mark(s Seat) string {
	return cmp.Or(map[string]string{"alive": Good.Render("●"), "unknown": Warn.Render("○"), "dead": Bad.Render("✕")}[s.State], Dim.Render("◌"))
}

// Flags are what a seat's ls row and dashboard line say about it beyond its columns: first what
// needs the Human, then its mail and hold.
func Flags(s Seat) (urgent, rest []string) {
	if s.Attention != "" {
		urgent = append(urgent, alarm.Render("needs you: "+s.Attention))
	}
	if !s.Fenced && s.State == "alive" {
		urgent = append(urgent, caution.Render("unfenced"))
	}
	if s.Unacked > 0 {
		rest = append(rest, Warn.Render(fmt.Sprintf("%d unacked", s.Unacked)))
	}
	if s.Hold {
		rest = append(rest, caution.Render("on hold"))
	}
	if s.Held > 0 {
		rest = append(rest, Warn.Render(fmt.Sprintf("%d held", s.Held)))
	}
	if s.Percent != nil {
		rest = append(rest, fmt.Sprintf("%d%%", *s.Percent))
	}
	if s.Status != "" {
		rest = append(rest, s.Status)
	}
	return urgent, rest
}

// seatLine is a seat's dashboard line: its mark and name, then what needs the Human, so a cut
// line keeps it.
func seatLine(label func(string) string, s Seat, mark, clock string) string {
	urgent, rest := Flags(s)
	parts := []string{mark + " " + s.Name}
	if s.State != "alive" {
		parts = append(parts, Dim.Render(s.State))
	}
	parts = append(append(parts, urgent...), label(s.Role), s.Harness, "fence "+cmp.Or(s.Level, "?"))
	if clock != "" {
		parts = append(parts, clock)
	}
	return strings.Join(append(parts, rest...), "  ")
}

// RoundLine and PluginLine are a round's and a plugin's lines in ls and the dashboard.
func RoundLine(r Round) string {
	o := Warn.Render(r.Outcome)
	switch r.Outcome {
	case "PASS":
		o = Good.Render(r.Outcome)
	case "FAIL", "STALLED":
		o = Bad.Render(r.Outcome)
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

// grow builds the task tree: each task, its seats, rounds and plugins,
// then its children. It lists every seat as <id>/<seat>, in drawing order, with its first line.
// With m it draws m's spinner on a busy seat, m's timers, and the selected seat's Next lines.
func grow(label func(string) string, m *model, snap Snapshot) (roots []*tree.Tree, seats []string, at []int) {
	ids, kids, top := map[string]bool{}, map[string][]Task{}, []Task{}
	for _, t := range snap.Tasks {
		ids[t.ID] = true
	}
	for _, t := range snap.Tasks {
		if pid, _, _ := strings.Cut(t.Parent, "/"); ids[pid] {
			kids[pid] = append(kids[pid], t)
		} else {
			top = append(top, t)
		}
	}
	n := 0
	node := func(text string) *tree.Tree {
		n += lipgloss.Height(text)
		return tree.Root(text).EnumeratorStyle(Dim.PaddingRight(1))
	}
	var walk func(t Task) *tree.Tree
	walk = func(t Task) *tree.Tree {
		tn := node(TaskLine(label, t))
		for _, s := range t.Seats {
			seats, at = append(seats, t.ID+"/"+s.Name), append(at, n)
			mark, clock := Mark(s), ""
			if m != nil {
				if s.Busy && s.State == "alive" {
					mark = m.spin.View()
				}
				clock = m.clock(t.ID+"/"+s.Name, "silent in %s", "silent")
			}
			sn := node(seatLine(label, s, mark, clock))
			if m != nil && m.sel == t.ID+"/"+s.Name {
				for i, l := range s.Next {
					sn.Child(node(Dim.Render(fmt.Sprintf("%d %s", i+1, l))))
				}
			}
			tn.Child(sn)
		}
		for _, r := range t.Rounds {
			line := RoundLine(r)
			if c := m.clock(roundKey(t.ID, r.N), "%s left", "past review_timeout"); m != nil && c != "" {
				line += "  " + c
			}
			rn := node(line)
			for _, rs := range r.Reasons {
				rn.Child(node(fmt.Sprintf("%s %s: %s", rs.Seat, rs.Verdict, rs.Text)))
			}
			tn.Child(rn)
		}
		for _, p := range t.Plugins {
			tn.Child(node(Dim.Render(PluginLine(p))))
		}
		for _, c := range kids[t.ID] {
			tn.Child(walk(c))
		}
		return tn
	}
	for _, t := range top {
		roots = append(roots, walk(t))
	}
	return roots, seats, at
}

func roundKey(id string, n int) string { return fmt.Sprintf("%s round %d", id, n) }

// clock is a timer's text: the time left in format, or over once it has run out.
func (m *model) clock(k, format, over string) string {
	if m == nil {
		return ""
	}
	t, ok := m.timers[k]
	switch {
	case !ok:
		return ""
	case t.Timedout():
		return Warn.Render(over)
	}
	return Dim.Render(fmt.Sprintf(format, t.View()))
}

func (m *model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	return v
}

// render draws at most h lines of w cells; a pane that does not fit is left out.
func (m *model) render() string {
	w, h := max(m.w, 0), max(m.h, 0)
	foot := m.footer()
	layers := []*lipgloss.Layer{lipgloss.NewLayer(m.header())}
	if h >= 2 {
		layers = append(layers, lipgloss.NewLayer(foot).Y(h-lipgloss.Height(foot)))
	}
	avail := h - 1 - lipgloss.Height(foot)
	type low struct {
		title string
		lines []string
		h     int
	}
	var bottom []low
	for _, p := range []struct {
		on bool
		low
	}{{m.showEv, low{"Events", events(m.events), 0}}, {m.showNo, low{"Notices", m.notices, 0}}} {
		if p.h = min(max(3, avail/4), max(1, len(p.lines))+2); p.on && avail-p.h >= 6 {
			bottom = append(bottom, p.low)
			avail -= p.h
		}
	}
	title := "Seats"
	if seats := seatsOf(m.shown()); len(seats) > 0 {
		title += fmt.Sprintf(" %d/%d", slices.Index(seats, m.sel)+1, len(seats))
	}
	if q := m.find.Value(); q != "" {
		title += " /" + q
	}
	name, typing := strings.TrimSpace("Screen "+m.sel), m.ta.Focused()
	lw, lh, sx, sy := w, avail/2, 0, 1+avail/2
	if w >= 120 {
		lw, lh, sx, sy = w*11/20, avail, w*11/20, 1
	}
	list, at := m.seatRows(lw)
	m.box = [4]int{0, 1, lw, lh}
	layers = append(layers, pane(&m.list, list, at, title, 0, 1, lw, lh, !typing)...)
	layers = append(layers, pane(&m.scr, m.screen, -1, name, sx, sy, w-sx, avail+1-sy, typing)...)
	y := 1 + max(avail, 0)
	for _, b := range bottom {
		v := viewport.New()
		layers = append(layers, pane(&v, b.lines, -1, b.title, 0, y, w, b.h, false)...)
		y += b.h
	}
	c := lipgloss.NewCanvas(w, h)
	c.Compose(lipgloss.NewCompositor(layers...))
	return c.Render()
}

// pane draws lines through v in a w x h box at x, y with the title on its top edge. It keeps
// line at visible, or with at < 0 follows the end while v is at its end.
func pane(v *viewport.Model, lines []string, at int, title string, x, y, w, h int, on bool) []*lipgloss.Layer {
	if w < 5 || h < 3 {
		return nil
	}
	follow := at < 0 && v.AtBottom()
	lines = slices.Clone(lines)
	for i := range lines {
		lines[i] = clip(lines[i], w-4)
	}
	v.SetWidth(w - 4)
	v.SetHeight(h - 2)
	v.SetContentLines(lines)
	if follow {
		v.GotoBottom()
	}
	if at >= 0 {
		v.SetYOffset(min(max(v.YOffset(), at-v.Height()+1), at))
	} else if v.TotalLineCount() > v.VisibleLineCount() {
		title += fmt.Sprintf(" %d/%d", v.YOffset()+v.VisibleLineCount(), v.TotalLineCount())
	}
	box, head := edge.BorderForeground(unlit), Dim
	if on {
		box, head = edge.Border(lipgloss.ThickBorder()).BorderForeground(lit), Bold.Foreground(lit)
	}
	return []*lipgloss.Layer{lipgloss.NewLayer(box.Render(v.View())).X(x).Y(y),
		lipgloss.NewLayer(head.Render(clip(" "+title+" ", w-4))).X(x + 2).Y(y)}
}

// seatRows is the tree's lines for a pane w wide, the selected seat's row reversed across it,
// and that row's index.
func (m *model) seatRows(w int) ([]string, int) {
	shown := m.shown()
	switch {
	case len(m.snap.Tasks) == 0:
		return []string{Dim.Render("no tasks; start one with munsu start <id> -m TEXT")}, 0
	case len(shown.Tasks) == 0:
		return []string{Dim.Render("nothing matches /" + m.find.Value() + "; esc clears the filter")}, 0
	}
	roots, seats, at := grow(m.label, m, shown)
	var lines []string
	for _, r := range roots {
		lines = append(lines, strings.Split(r.String(), "\n")...)
	}
	i := slices.Index(seats, m.sel)
	if i < 0 {
		return lines, 0
	}
	lines[at[i]] = chosen.Width(max(w-4, 0)).Render(clip(plugin.Strip(lines[at[i]]), w-4))
	return lines, at[i]
}

// events dims each watch.log line's timestamp and colors a refusal or a failure.
func events(lines []string) []string {
	var out []string
	for _, l := range lines {
		stamp, text := "", l
		if _, err := time.Parse("2006/01/02 15:04:05", l[:min(len(l), 19)]); err == nil {
			stamp, text = Dim.Render(l[:19]), l[19:]
		}
		switch t := strings.ToLower(text); {
		case strings.Contains(t, "fail") || strings.Contains(t, "error") || strings.Contains(t, "panic"):
			text = Bad.Render(text)
		case strings.Contains(t, "refused"):
			text = Warn.Render(text)
		}
		out = append(out, stamp+text)
	}
	return out
}

func (m *model) header() string {
	n, needs, unacked := map[string]int{}, 0, 0
	for _, t := range m.snap.Tasks {
		unacked += t.Unacked
		for _, s := range t.Seats {
			unacked += s.Unacked
			n[s.State]++
			if s.Attention != "" {
				needs++
			}
		}
	}
	parts := []string{Bold.Reverse(true).Padding(0, 1).Render("munsu")}
	if needs > 0 {
		parts = append(parts, alarm.Render(fmt.Sprintf("needs you %d", needs)))
	} else {
		parts = append(parts, Dim.Render("needs you 0"))
	}
	if m.snap.Unconfined {
		parts = append(parts, caution.Render("unconfined seat"))
	}
	parts = append(parts, fmt.Sprintf("%d tasks", len(m.snap.Tasks)), Good.Render(fmt.Sprintf("● %d alive", n["alive"])))
	if n["unknown"] > 0 {
		parts = append(parts, Warn.Render(fmt.Sprintf("○ %d unknown", n["unknown"])))
	}
	if n["dead"] > 0 {
		parts = append(parts, Bad.Render(fmt.Sprintf("✕ %d dead", n["dead"])))
	}
	if unacked > 0 {
		parts = append(parts, Warn.Render(fmt.Sprintf("%d unacked", unacked)))
	}
	return clip(strings.Join(parts, "  "), m.w)
}

// clip cuts s to w cells and marks the cut with an ellipsis. Rendering first turns tabs into
// spaces, which Width does not count.
func clip(s string, w int) string {
	s = lipgloss.NewStyle().Render(s)
	switch {
	case w <= 0:
		return ""
	case lipgloss.Width(s) <= w:
		return s
	case w == 1:
		return "…"
	}
	return lipgloss.NewStyle().MaxWidth(w-1).Render(s) + "…"
}

// footer is the key help, or the note, the confirm, the filter or the send text area; the text
// area takes up to three rows under its hint, fewer on a short screen.
func (m *model) footer() string {
	switch {
	case m.ta.Focused():
		m.ta.SetWidth(max(1, m.w))
		m.ta.SetHeight(max(1, min(3, m.h-2)))
		hint := clip("send to "+m.sel+"  "+m.help.ShortHelpView([]key.Binding{keys.Submit, keys.Newline, keys.Cancel}), m.w)
		lines := strings.Split(m.ta.View(), "\n")
		for i := range lines {
			lines[i] = clip(lines[i], m.w)
		}
		return hint + "\n" + strings.Join(lines, "\n")
	case m.form != nil:
		return clip(m.form.View(), m.w)
	case m.find.Focused():
		hint := "  " + m.help.ShortHelpView([]key.Binding{keys.Keep, keys.Cancel})
		room := m.w - lipgloss.Width(m.find.Prompt) - 1
		if room < lipgloss.Width(hint)+8 {
			hint = ""
		}
		m.find.SetWidth(max(1, room-lipgloss.Width(hint)))
		return clip(m.find.View()+hint, m.w)
	case m.note != "":
		return m.note
	}
	m.help.ShowAll = m.w >= 120 && m.h >= 30
	m.help.SetWidth(max(m.w, 0))
	return clip(m.help.View(keys), m.w)
}
