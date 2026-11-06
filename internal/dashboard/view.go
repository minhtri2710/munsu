package dashboard

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/tree"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/ui"
)

type keyMap struct {
	Up, Down, PageUp, PageDown, Attach, Send, Next, Review, Restart, Stop, Filter, Events, Notices, Help, Quit, Submit, Newline, Keep, Cancel key.Binding
}

var keys = keyMap{
	Up:       key.NewBinding(key.WithKeys("k", "up")),
	Down:     key.NewBinding(key.WithKeys("j", "down"), key.WithHelp("j/k", "move")),
	PageUp:   key.NewBinding(key.WithKeys("pgup"), key.WithHelp("pgup/pgdn", "scroll capture")),
	PageDown: key.NewBinding(key.WithKeys("pgdown")),
	Attach:   key.NewBinding(key.WithKeys("enter"), key.WithHelp("⏎", "attach")),
	Send:     key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "send")),
	Next:     key.NewBinding(key.WithKeys("1", "2", "3", "4", "5", "6", "7", "8", "9"), key.WithHelp("1-9", "send next")),
	Review:   key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "review")),
	Restart:  key.NewBinding(key.WithKeys("R"), key.WithHelp("R", "restart")),
	Stop:     key.NewBinding(key.WithKeys("x"), key.WithHelp("x", "stop spawned")),
	Filter:   key.NewBinding(key.WithKeys("/"), key.WithHelp("/", "filter")),
	Events:   key.NewBinding(key.WithKeys("e"), key.WithHelp("e/n", "panes")),
	Notices:  key.NewBinding(key.WithKeys("n")),
	Help:     key.NewBinding(key.WithKeys("?"), key.WithHelp("?", "more")),
	Quit:     key.NewBinding(key.WithKeys("q", "ctrl+c"), key.WithHelp("q", "quit")),
	Submit:   key.NewBinding(key.WithKeys("ctrl+s"), key.WithHelp("ctrl+s", "sends")),
	Newline:  key.NewBinding(key.WithKeys("enter"), key.WithHelp("⏎", "new line")),
	Keep:     key.NewBinding(key.WithKeys("enter"), key.WithHelp("⏎", "keep")),
	Cancel:   key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel")),
}

func (k keyMap) ShortHelp() []key.Binding {
	return []key.Binding{k.Down, k.Attach, k.Send, k.Review, k.Restart, k.Stop, k.Quit, k.Help, k.Filter, k.Events}
}

func (k keyMap) FullHelp() [][]key.Binding {
	events, notices, less := k.Events, k.Notices, k.Help
	events.SetHelp("e", "events pane")
	notices.SetHelp("n", "notices pane")
	less.SetHelp("?", "less")
	return [][]key.Binding{{k.Down, k.PageUp, k.Quit, less}, {k.Attach, k.Send, k.Next}, {k.Review, k.Restart, k.Stop}, {k.Filter, events, notices}}
}

// KeyHelp lists the full help's keys, for munsu dashboard --help; ? toggles that help.
func KeyHelp() string {
	var l []string
	for _, col := range keys.FullHelp() {
		for _, k := range col {
			if h := k.Help(); h.Key != keys.Help.Help().Key {
				l = append(l, h.Key+" "+h.Desc)
			}
		}
	}
	return strings.Join(l, ", ") + "; ? shows more or fewer of them"
}

// indent is the columns a tree draws before the text of a node depth levels under its root.
func indent(depth int) int { return 4 * depth }

// mark is a seat's state glyph: ● alive, ○ unknown or unreadable, ✕ dead, ◌ otherwise.
func mark(s snapshot.Seat) string {
	switch s.State {
	case "alive":
		return ui.Good("●")
	case "unknown", "unreadable":
		return ui.Warn("○")
	case "dead":
		return ui.Bad("✕")
	}
	return ui.Dim("◌")
}

// verdict is the kind of a round outcome or a reader's verdict.
func verdict(v string) ui.Kind {
	switch v {
	case "PASS":
		return ui.OK
	case "FAIL", "STALLED":
		return ui.Failed
	case "open":
		return ui.Held
	}
	return ui.Warning
}

// taskLine is a task's title: its id, then layout, project, lead and unacked. A child task's
// lead is its parent seat, which the root lead's label does not name.
func taskLine(label func(string) string, t snapshot.Task) string {
	lead := label("lead") + " " + t.Lead
	switch {
	case t.Parent != "":
		lead = "lead " + t.Parent
	case t.Lead == "":
		lead = label("lead") + " has no pane"
	}
	meta := []string{ui.Dim(t.Layout), ui.Dim(t.Project), ui.Dim(lead)}
	if t.Unacked > 0 {
		meta = append(meta, ui.Warn(fmt.Sprintf("%d unacked", t.Unacked)))
	}
	return ui.Bold(t.ID) + "  " + strings.Join(meta, ui.Dim(" · "))
}

// seatNode is a seat's lines, w wide: its mark, name, state and why it exited, role and
// harness; then what needs the Human; then its progress and status, inline from 100 columns;
// then its hold, held mail and unacked mail; then a hand-in the watcher has not taken; then each
// done hook that holds its hand-in, its next try first so a cut line keeps it, and the hook's
// framed error on a line of its own.
func seatNode(label func(string) string, s snapshot.Seat, mk, clock string, w int) string {
	head := mk + " " + ui.Bold(s.Name)
	switch s.State {
	case "alive":
		head += "  " + ui.Good(s.State)
	case "dead":
		head += "  " + ui.Bad(s.State)
	case "unknown", "unreadable":
		head += "  " + ui.Warn(s.State)
	default:
		head += "  " + ui.Dim(s.State)
	}
	if s.Exit != "" {
		head += " " + ui.Dim("("+s.Exit+")")
	}
	head += "  " + ui.Dim(strings.Join([]string{label(s.Role), s.Harness}, " · "))
	if clock != "" {
		head += "  " + clock
	}
	var urgent, rest []string
	if s.Attention != "" {
		urgent = append(urgent, ui.Badge(ui.Warning, "NEEDS YOU")+" "+s.Attention)
	}
	if s.Hold {
		rest = append(rest, ui.Badge(ui.Held, "ON HOLD"))
	}
	if s.Held > 0 {
		rest = append(rest, ui.Badge(ui.Held, fmt.Sprintf("HELD %d", s.Held)))
	}
	if s.Unacked > 0 {
		rest = append(rest, ui.Warn(fmt.Sprintf("%d unacked", s.Unacked)))
	}
	var progress string
	switch {
	case s.Percent != nil:
		progress = strings.TrimRight(ui.Bar(*s.Percent, min(30, max(10, w/3)))+"  "+s.Status, " ")
	case s.Status != "":
		progress = ui.Dim(s.Status)
	}
	lines := []string{head}
	if progress != "" && w >= 100 {
		lines[0] += "  " + progress
		progress = ""
	}
	for _, l := range []string{strings.Join(urgent, "  "), progress, strings.Join(rest, "  ")} {
		if l != "" {
			lines = append(lines, l)
		}
	}
	if s.HandinQueued {
		lines = append(lines, ui.Badge(ui.Held, "HAND-IN QUEUED")+" "+ui.Dim("munsu done ran, and the watcher has not taken it yet"))
	}
	for _, hw := range s.HandinWaits {
		why := "asked to retry"
		if hw.Error != "" {
			why = "failed"
		}
		lines = append(lines, ui.Badge(ui.Held, "HAND-IN HELD")+" "+fmt.Sprintf("next try %s · plugin %s's done hook %s", hw.Next.Format(time.RFC3339), hw.Plugin, why))
		if hw.Error != "" {
			lines = append(lines, ui.Dim(hw.Error))
		}
	}
	return strings.Join(lines, "\n")
}

// doneLine is a done task's one dim line: its latest round's outcome and how it ends.
func doneLine(t snapshot.Task) string {
	ends := "awaiting stop; x stops it"
	if t.NoticeUnacked {
		ends = "reading its inbox stops it; x stops it now"
	}
	return ui.Dim("✓ done, " + ends + " · latest round " + t.Rounds[len(t.Rounds)-1].Outcome)
}

// stoppedLines is what ls <id> says of task id when it is no longer live: when it stopped, then
// why if the record shows it, the record's path, and its pending stop apply.
func stoppedLines(id string, s *snapshot.Stopped) []string {
	out := []string{ui.Bad("stopped") + "  " + ui.Dim(s.At)}
	if s.Why != "" {
		out = append(out, ui.Bold("why")+"  "+s.Why)
	}
	out = append(out, ui.Bold("record")+"  "+ui.Tilde(s.Path))
	if len(s.PendingApply) > 0 {
		out = append(out, ui.Bold("pending")+"  "+ui.Warn("stop apply of "+strings.Join(s.PendingApply, ", ")+"; run it with munsu stop "+id))
	}
	return out
}

func roundLine(r snapshot.Round) string {
	return ui.Bold(fmt.Sprintf("round %d", r.N)) + "  " + ui.Dim(r.Sha[:min(len(r.Sha), 12)]) + "  " + ui.Badge(verdict(r.Outcome), strings.ToUpper(r.Outcome))
}

func treeLine(s snapshot.Seat) string {
	var parts []string
	if s.Tree != "" {
		parts = append(parts, "tree "+s.Tree)
	}
	if s.Branch != "" {
		parts = append(parts, "branch "+s.Branch)
	}
	return ui.Dim(strings.Join(parts, "  "))
}

func reasonLine(r snapshot.Reason) string {
	return strings.TrimRight(ui.Dim(r.Seat)+"  "+ui.Mark(verdict(r.Verdict), r.Verdict)+"  "+r.Text, " ")
}

func pluginLine(p snapshot.Plugin) string {
	k := ui.Warning
	switch p.State {
	case "enabled":
		k = ui.OK
	case "quarantined":
		k = ui.Failed
	case "disabled":
		k = ui.Unset
	}
	line := ui.Bold(p.Name) + "  " + ui.Mark(k, p.State)
	for _, extra := range []string{p.Cause, p.Drift} {
		if extra != "" {
			line += "  " + ui.Warn(extra)
		}
	}
	if p.Status != "" {
		line += "  " + p.Status
	}
	return line
}

// grove is the task tree: a root per task whose parent is not listed, whether a seat under it
// needs the Human, and every selectable row in drawing order with its lines' span: a seat as
// <id>/<seat>, a done task's line as <id>.
type grove struct {
	roots []*tree.Tree
	tops  []snapshot.Task
	warn  []bool
	seats []string
	at    [][2]int
}

// grow builds the task tree ls and the dashboard draw, w columns wide: each task, its seats,
// review rounds and plugins, then its children. Without m, for ls, it wraps each node to fit;
// with m it leaves the dashboard to cut its lines, and draws m's spinner on a busy seat, m's
// timers, and the selected seat's Next lines or why it is unreadable. With dash, a done task is
// one line, its seats, rounds and plugins left out.
func grow(label func(string) string, m *model, snap snapshot.Snapshot, w int, dash bool) grove {
	ids, kids, g := map[string]bool{}, map[string][]snapshot.Task{}, grove{}
	for _, t := range snap.Tasks {
		ids[t.ID] = true
	}
	for _, t := range snap.Tasks {
		if pid, _, _ := strings.Cut(t.Parent, "/"); ids[pid] {
			kids[pid] = append(kids[pid], t)
		} else {
			g.tops = append(g.tops, t)
		}
	}
	n := 0
	width := func(depth int) int {
		if w <= 0 {
			return 0
		}
		return max(1, w-indent(depth))
	}
	node := func(text string, depth int) *tree.Tree {
		if m == nil && w > 0 {
			text = lipgloss.Wrap(text, width(depth), "")
		}
		n += lipgloss.Height(text)
		return ui.Tree(text)
	}
	var walk func(t snapshot.Task, d int) (*tree.Tree, bool)
	walk = func(t snapshot.Task, d int) (*tree.Tree, bool) {
		tn, warn := node(taskLine(label, t), d), false
		if dash && t.Done {
			start := n
			tn.Child(node(doneLine(t), d+1))
			g.seats, g.at = append(g.seats, t.ID), append(g.at, [2]int{start, n})
			for _, c := range kids[t.ID] {
				cn, cw := walk(c, d+1)
				tn.Child(cn)
				warn = warn || cw
			}
			return tn, warn
		}
		if t.Stopped != nil {
			lines := stoppedLines(t.ID, t.Stopped)
			sn := node(lines[0], d+1)
			for _, l := range lines[1:] {
				sn.Child(node(l, d+2))
			}
			tn.Child(sn)
		}
		for _, o := range t.Older {
			tn.Child(node(ui.Bold("older")+"  "+ui.Dim(o.At)+"  "+ui.Tilde(o.Path), d+1))
		}
		if len(t.Seats) > 0 {
			gn := node(ui.Bold("seats"), d+1)
			for _, s := range t.Seats {
				warn = warn || s.Attention != ""
				mk, clock := mark(s), ""
				if m != nil {
					if s.Busy && s.State == "alive" {
						mk = m.spin.View()
					}
					clock = m.clock(t.ID+"/"+s.Name, "silent in %s", "silent")
				}
				start := n
				sn := node(seatNode(label, s, mk, clock, width(d+2)), d+2)
				g.seats, g.at = append(g.seats, t.ID+"/"+s.Name), append(g.at, [2]int{start, n})
				if m == nil && (s.Tree != "" || s.Branch != "") {
					sn.Child(node(treeLine(s), d+3))
				}
				if m != nil && m.sel == t.ID+"/"+s.Name {
					if s.Unreadable != "" {
						sn.Child(node(s.Unreadable, d+3))
					}
					for i, l := range s.Next {
						sn.Child(node(ui.Bold(fmt.Sprint(i+1))+" "+l, d+3))
					}
				}
				gn.Child(sn)
			}
			tn.Child(gn)
		}
		if len(t.Rounds) > 0 {
			gn := node(ui.Bold("review"), d+1)
			for _, r := range t.Rounds {
				line := roundLine(r)
				if c := m.clock(roundKey(t.ID, r.N), "%s left", "past review_timeout"); c != "" {
					line += "  " + c
				}
				rn := node(line, d+2)
				for _, rs := range r.Reasons {
					rn.Child(node(reasonLine(rs), d+3))
				}
				gn.Child(rn)
			}
			tn.Child(gn)
		}
		if len(t.Plugins) > 0 {
			gn := node(ui.Bold("plugins"), d+1)
			for _, p := range t.Plugins {
				gn.Child(node(pluginLine(p), d+2))
			}
			tn.Child(gn)
		}
		for _, c := range kids[t.ID] {
			cn, cw := walk(c, d+1)
			tn.Child(cn)
			warn = warn || cw
		}
		return tn, warn
	}
	for _, t := range g.tops {
		r, warn := walk(t, 0)
		g.roots, g.warn = append(g.roots, r), append(g.warn, warn)
	}
	return g
}

// Panels draws ls's task tree: a panel per task whose parent is not listed, its title the task
// line, warn-colored when a seat in it needs the Human.
func Panels(label func(string) string, s snapshot.Snapshot, r ui.R) string {
	g := grow(label, nil, s, r.W-4, false)
	out := make([]string, len(g.roots))
	for i, n := range g.roots {
		var k []ui.Kind
		if g.warn[i] {
			k = append(k, ui.Warning)
		}
		out[i] = r.Panel(clip(taskLine(label, g.tops[i]), r.W-5), n.Root("").String(), r.W, 0, k...)
	}
	return strings.Join(out, "\n")
}

// Pills are the title bar's counts: seats that need the Human, seats on hold or holding mail,
// and seats by state.
func Pills(s snapshot.Snapshot) []string {
	n := map[string]int{}
	for _, t := range s.Tasks {
		for _, st := range t.Seats {
			n[st.State]++
			if st.Attention != "" {
				n["needs"]++
			}
			if st.Hold || st.Held > 0 {
				n["held"]++
			}
		}
	}
	var out []string
	add := func(k ui.Kind, count int, format string) {
		if count > 0 {
			out = append(out, ui.Badge(k, fmt.Sprintf(format, count)))
		}
	}
	add(ui.Warning, n["needs"], "NEEDS YOU %d")
	add(ui.Held, n["held"], "HELD %d")
	add(ui.OK, n["alive"], "%d ALIVE")
	add(ui.Warning, n["unknown"]+n["unreadable"], "%d UNKNOWN")
	add(ui.Failed, n["dead"], "%d DEAD")
	return out
}

// Steps are the next commands for what waits on the Human: a seat that needs it, a hold, held
// mail and the leads' unacked messages, which a stopped task keeps in its record.
func Steps(s snapshot.Snapshot) []string {
	messages := func(n int) string {
		if n == 1 {
			return "1 message"
		}
		return fmt.Sprintf("%d messages", n)
	}
	var out []string
	if s.ConfigStep != "" {
		out = append(out, s.ConfigStep)
	}
	if s.WatcherStep != "" {
		out = append(out, s.WatcherStep)
	}
	for _, t := range s.Tasks {
		for _, st := range t.Seats {
			at := t.ID + "/" + st.Name
			if st.Attention != "" {
				out = append(out, fmt.Sprintf("%s needs you (%s): munsu attach %s", at, st.Attention, at))
			}
			if st.Hold {
				out = append(out, fmt.Sprintf("%s is on hold: munsu hold --off %s", at, at))
			}
			if st.Held > 0 {
				out = append(out, fmt.Sprintf("%s has %s held: munsu release %s", at, messages(st.Held), at))
			}
		}
		if t.AllDeadNext != "" {
			out = append(out, t.AllDeadNext)
		}
		if t.Unacked > 0 {
			out = append(out, fmt.Sprintf("%s has %s unacked: %s", t.ID, messages(t.Unacked), ui.Tilde(t.UnackedNext)))
		}
	}
	return out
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
		return ui.Warn(over)
	}
	return ui.Dim(fmt.Sprintf(format, t.View()))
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
	m.spin.Style = lipgloss.NewStyle().Foreground(ui.T().OK)
	foot := m.footer()
	head := m.header(ui.R{W: w})
	if lines := strings.Split(head, "\n"); len(lines) > 1 && h < len(lines)+lipgloss.Height(foot)+6 {
		head = lines[0]
	}
	hh := lipgloss.Height(head)
	layers := []*lipgloss.Layer{lipgloss.NewLayer(head)}
	if h >= 2 {
		layers = append(layers, lipgloss.NewLayer(foot).Y(h-lipgloss.Height(foot)))
	}
	avail := h - hh - lipgloss.Height(foot)
	type low struct {
		title string
		lines []string
		h     int
		k     []ui.Kind
	}
	var no []ui.Kind
	if len(m.notices) > 0 {
		no = []ui.Kind{ui.Warning}
	}
	var bottom []low
	for _, p := range []struct {
		on bool
		low
	}{{m.showEv, low{"Events", events(m.events), 0, nil}}, {m.showNo, low{"Notices", m.notices, 0, no}}} {
		if p.h = min(max(3, avail/4), max(1, len(p.lines))+2); p.on && avail-p.h >= 6 {
			bottom = append(bottom, p.low)
			avail -= p.h
		}
	}
	side := len(bottom) == 2 && w >= 120
	if side {
		avail += min(bottom[0].h, bottom[1].h)
		bottom[0].h = max(bottom[0].h, bottom[1].h)
		bottom[1].h = bottom[0].h
	}
	title := "Seats"
	if seats := seatsOf(m.shown()); len(seats) > 0 {
		title += fmt.Sprintf(" %d/%d", slices.Index(seats, m.sel)+1, len(seats))
	}
	if q := m.find.Value(); q != "" {
		title += " /" + q
	}
	name, typing := strings.TrimSpace("Capture "+m.sel), m.ta.Focused()
	lw, lh, sx, sy := w, avail/2, 0, hh+avail/2
	if w >= 120 {
		lw, lh, sx, sy = w*3/5, avail, w*3/5, hh
	}
	focus := func(on bool) []ui.Kind {
		if on {
			return []ui.Kind{ui.Info}
		}
		return nil
	}
	list, at := m.seatRows(lw)
	m.box = [4]int{0, hh, lw, lh}
	layers = append(layers, pane(&m.list, list, at, title, 0, hh, lw, lh, focus(!typing)...)...)
	layers = append(layers, pane(&m.scr, m.screen, -1, name, sx, sy, w-sx, avail+hh-sy, focus(typing)...)...)
	x, y := 0, hh+max(avail, 0)
	for i, b := range bottom {
		bw := w
		if side {
			bw = (w - 1) / 2
			if i == 1 {
				x, bw = bw+1, w-1-bw
			}
		}
		v := viewport.New()
		layers = append(layers, pane(&v, b.lines, -1, b.title, x, y, bw, b.h, b.k...)...)
		if !side {
			y += b.h
		}
	}
	c := lipgloss.NewCanvas(w, h)
	c.Compose(lipgloss.NewCompositor(layers...))
	return c.Render()
}

// pane draws lines through v in a w x h panel at x, y with the title on its top edge, colored
// by k when given. It keeps line at visible, or with at < 0 follows the end while v is at its end.
func pane(v *viewport.Model, lines []string, at int, title string, x, y, w, h int, k ...ui.Kind) []*lipgloss.Layer {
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
	return []*lipgloss.Layer{lipgloss.NewLayer(ui.R{}.Panel(clip(title, w-5), v.View(), w, h, k...)).X(x).Y(y)}
}

// seatRows is the tree's lines for a list pane w wide, a cursor beside the selected seat's lines,
// and that seat's first line.
func (m *model) seatRows(w int) ([]string, int) {
	shown := m.shown()
	switch {
	case len(m.snap.Tasks) == 0:
		return []string{ui.Dim("no tasks; start one with munsu start <id> -m TEXT")}, 0
	case len(shown.Tasks) == 0:
		return []string{ui.Dim("nothing matches /" + m.find.Value() + "; esc clears the filter")}, 0
	}
	g := grow(m.label, m, shown, w-6, true)
	var lines []string
	for _, r := range g.roots {
		lines = append(lines, strings.Split(r.String(), "\n")...)
	}
	i := slices.Index(g.seats, m.sel)
	cursor := lipgloss.NewStyle().Bold(true).Foreground(ui.T().Accent2).Render("▌")
	for j := range lines {
		// the tree pads a node's lines to its widest, which would cut a short line
		lines[j] = strings.TrimRight(lines[j], " ")
		if i >= 0 && j >= g.at[i][0] && j < g.at[i][1] {
			lines[j] = cursor + " " + lines[j]
		} else {
			lines[j] = "  " + lines[j]
		}
	}
	if i < 0 {
		return lines, 0
	}
	return lines, g.at[i][0]
}

// events dims each watch.log line's timestamp and colors a refusal or a failure.
func events(lines []string) []string {
	var out []string
	for _, l := range lines {
		stamp, text := "", l
		if _, err := time.Parse("2006/01/02 15:04:05", l[:min(len(l), 19)]); err == nil {
			stamp, text = ui.Dim(l[:19]), l[19:]
		}
		switch t := strings.ToLower(text); {
		case strings.Contains(t, "fail") || strings.Contains(t, "error") || strings.Contains(t, "panic"):
			text = ui.Bad(text)
		case strings.Contains(t, "refused"):
			text = ui.Warn(text)
		}
		out = append(out, stamp+text)
	}
	return out
}

// header is the title bar, each of its lines cut to the width.
func (m *model) header(r ui.R) string {
	unacked := 0
	for _, t := range m.snap.Tasks {
		unacked += t.Unacked
		for _, s := range t.Seats {
			unacked += s.Unacked
		}
	}
	sub := fmt.Sprintf("%d tasks", len(m.snap.Tasks))
	if unacked > 0 {
		sub += fmt.Sprintf(" · %d unacked", unacked)
	}
	lines := strings.Split(r.Header("dashboard", sub, Pills(m.snap)...), "\n")
	if m.snap.WatcherStep != "" {
		lines = append(lines, ui.Warn(m.snap.WatcherNote+": "+m.snap.WatcherStep))
	}
	for i := range lines {
		lines[i] = clip(lines[i], r.W)
	}
	return strings.Join(lines, "\n")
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

// deadMail is what the send form says of a dead seat: its message waits only if the next step
// revives the seat. A reader of an ended round never runs again.
func deadMail(sel string, st snapshot.Seat) string {
	if st.State == "ended" {
		return sel + " belongs to an ended round and will not run again; " + st.EndStep
	}
	line := sel + " is dead and will not run again"
	if st.Revives {
		line = sel + " is dead; the message waits in its inbox"
	}
	if st.DeadStep != "" {
		line += "; " + st.DeadStep
	}
	return line
}

// footer is the key help, or the note, the confirm, the filter or the send text area, at most
// h-1 rows so it never pushes the panes above the header.
func (m *model) footer() string {
	lines := strings.Split(m.footerText(), "\n")
	return strings.Join(lines[:min(len(lines), max(m.h-1, 1))], "\n")
}

// packUnits joins units with two spaces and breaks lines only between units, so a key stays on
// the line of its action; a unit wider than w wraps inside itself.
func packUnits(units []string, w int) []string {
	var lines []string
	cur := ""
	for _, u := range units {
		switch {
		case cur == "":
			cur = u
		case lipgloss.Width(cur)+2+lipgloss.Width(u) <= w:
			cur += "  " + u
		default:
			lines = append(lines, strings.Split(lipgloss.Wrap(cur, w, ""), "\n")...)
			cur = u
		}
	}
	return append(lines, strings.Split(lipgloss.Wrap(cur, w, ""), "\n")...)
}

// footerText is the footer before the cap; the text area takes up to three rows under its hint,
// fewer on a short screen, and the hint rows give way to it.
func (m *model) footerText() string {
	t := ui.T()
	k, desc, sep := lipgloss.NewStyle().Bold(true).Foreground(t.Accent), lipgloss.NewStyle().Foreground(t.Dim), lipgloss.NewStyle().Foreground(t.Border)
	m.help.Styles = help.Styles{ShortKey: k, ShortDesc: desc, ShortSeparator: sep, FullKey: k, FullDesc: desc, FullSeparator: sep, Ellipsis: sep}
	m.help.ShortSeparator = "  "
	switch {
	case m.ta.Focused():
		cancels := keys.Cancel
		cancels.SetHelp("esc", "cancels")
		units := []string{"send to " + m.to}
		for _, b := range []key.Binding{keys.Submit, keys.Newline, cancels} {
			units = append(units, m.help.ShortHelpView([]key.Binding{b}))
		}
		lines := packUnits(units, max(m.w, 1))
		if st := m.seat(m.to); st.State == "dead" || st.State == "ended" {
			lines = append(lines, strings.Split(lipgloss.Wrap(ui.Warn(deadMail(m.to, st)), max(m.w, 1), ""), "\n")...)
		}
		lines = lines[:min(len(lines), max(m.h-2, 0))]
		m.ta.SetWidth(max(1, m.w))
		m.ta.SetHeight(max(1, min(3, m.h-1-len(lines))))
		hint := strings.Join(lines, "\n")
		lines = strings.Split(m.ta.View(), "\n")
		for i := range lines {
			lines[i] = clip(lines[i], m.w)
		}
		return strings.TrimPrefix(hint+"\n"+strings.Join(lines, "\n"), "\n")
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
		return lipgloss.Wrap(m.note, max(m.w, 1), "")
	}
	m.help.ShowAll = (m.w >= 120 && m.h >= 30) != m.flip
	m.help.SetWidth(max(m.w, 0))
	km := keys
	if m.sel != "" && !strings.Contains(m.sel, "/") {
		km.Stop.SetHelp("x", "stop task")
	}
	return clip(m.help.View(km), m.w)
}
