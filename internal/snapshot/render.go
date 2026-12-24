package snapshot

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/tree"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/ui"
)

// StartOne is the step when no task holds what a view or pick looks for.
const StartOne = "start one with munsu start <id> -m TEXT"

const NoTasks = "no tasks; " + StartOne

func Label(labels map[string]string, role string) string { return cmp.Or(labels[role], role) }

func Render(w io.Writer, s Snapshot, title string, labels map[string]string, r ui.R) {
	fmt.Fprintln(w, r.Header("ls", task.Count(len(s.Tasks), "task"), Pills(s)...))
	if s.ConfigError != "" {
		fmt.Fprintln(w, " "+ui.Mark(ui.Failed, ConfigDoesNotLoad+": "+s.ConfigError))
	}
	if len(s.Tasks) == 0 {
		fmt.Fprintln(w, ui.Dim(NoTasks))
	} else {
		fmt.Fprintln(w, panels(labels, s, r))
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
	if f := r.Footer(notes, Steps(s)); f != "" {
		fmt.Fprintln(w, f)
	}
}

func indent(depth int) int { return 4 * depth }

// ObservedLine is an observed entry's line: its name and state, adapter, pane and pid; it reads
// gone once its process left its pane.
func ObservedLine(o Observed) string {
	k := map[string]ui.Kind{task.ObsLive: ui.Info, task.ObsGone: ui.Failed}[o.State]
	if o.State == task.ObsUnknown {
		k = ui.Warning
	}
	line := ui.Bold(o.Name) + "  " + ui.Paint(k, o.State) + "  " + ui.Dim(strings.Join([]string{o.Adapter, o.Where, fmt.Sprintf("pid %d", o.PID), ui.Tilde(o.Cwd)}, " · "))
	if o.Error != "" {
		line += "  " + ui.Warn(o.Error)
	}
	return line
}

func Mark(s Seat) string {
	k := SeatKind(s.State)
	glyph := map[ui.Kind]string{ui.OK: "●", ui.Warning: "○", ui.Failed: "✕"}[k]
	return ui.Paint(k, cmp.Or(glyph, "◌"))
}

// A child task's lead is its parent seat, which the root lead's label does not name.
func taskLine(labels map[string]string, t Task) string {
	lead := Label(labels, "lead") + " " + t.Lead
	switch {
	case t.Parent != "":
		lead = "lead " + t.Parent
	case t.Lead == "":
		lead = Label(labels, "lead") + " has no pane"
	}
	meta := []string{ui.Dim(t.Layout), ui.Dim(t.Project), ui.Dim(lead)}
	if t.Unacked > 0 {
		meta = append(meta, ui.Warn(fmt.Sprintf("%d unacked", t.Unacked)))
	}
	if t.Queued > 0 {
		meta = append(meta, ui.Warn(fmt.Sprintf("%d queued for the watcher", t.Queued)))
	}
	return ui.Bold(t.ID) + "  " + strings.Join(meta, ui.Dim(" · "))
}

func seatNode(labels map[string]string, s Seat, mk, clock string, w int) string {
	head := mk + " " + ui.Bold(s.Name) + "  " + ui.Paint(SeatKind(s.State), string(s.State))
	if s.Exit != "" {
		head += " " + ui.Dim("("+s.Exit+")")
	}
	head += "  " + ui.Dim(strings.Join([]string{Label(labels, s.Role), s.Harness}, " · "))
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
	if u := s.Usage; u != nil {
		rest = append(rest, ui.Dim(UsageText(*u)))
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
	if s.NextUnreadable != "" {
		lines = append(lines, ui.Mark(ui.Failed, s.NextUnreadable))
	}
	if s.ExitUnreadable != "" {
		lines = append(lines, ui.Mark(ui.Failed, s.ExitUnreadable))
	}
	if s.HandinWaitsUnreadable != "" {
		lines = append(lines, ui.Mark(ui.Failed, s.HandinWaitsUnreadable))
	}
	if s.HandinQueued {
		lines = append(lines, ui.Badge(ui.Held, "HAND-IN QUEUED")+" "+ui.Dim("munsu done ran, and the watcher has not taken it yet"))
	}
	for _, hw := range s.HandinWaits {
		why := "asked to retry"
		if hw.Error != "" {
			why = "failed"
		}
		lines = append(lines, ui.Badge(ui.Held, "HAND-IN HELD")+" "+fmt.Sprintf("next try %s · plugin %s's done hook %s", ui.Time(hw.Next), hw.Plugin, why))
		if hw.Error != "" {
			lines = append(lines, ui.Dim(hw.Error))
		}
	}
	return strings.Join(lines, "\n")
}

func stoppedLines(id string, s *Stopped) []string {
	out := []string{ui.Bad("stopped") + "  " + ui.Dim(ui.Stamp(s.At))}
	if s.Why != "" {
		out = append(out, ui.Bold("why")+"  "+s.Why)
	}
	out = append(out, ui.Bold("record")+"  "+ui.Tilde(s.Path))
	if len(s.PendingApply) > 0 {
		out = append(out, ui.Bold("pending")+"  "+ui.Warn("stop apply of "+strings.Join(s.PendingApply, ", ")+"; run it with munsu stop "+id))
	}
	return out
}

// UnreviewedLine is the hand-in of t that no round reviews, with the step that has one review it.
func UnreviewedLine(t Task) string {
	line := ui.Bold("handed in") + "  " + ui.Dim(t.Unreviewed[:min(len(t.Unreviewed), 12)]) + "  " + ui.Badge(ui.Warning, "UNREVIEWED")
	if t.Stopped == nil {
		line += "  " + ui.Dim("munsu review "+t.ID)
	}
	return line
}

func roundLine(r Round) string {
	line := ui.Bold(fmt.Sprintf("round %d", r.N)) + "  " + ui.Dim(r.Sha[:min(len(r.Sha), 12)]) + "  " + ui.Badge(OutcomeKind(r.Outcome), strings.ToUpper(string(r.Outcome)))
	if r.Usage != nil {
		line += "  " + ui.Dim(UsageText(*r.Usage))
	}
	return line
}

// exchangeLine is an open exchange: its short id, asker and subject, then whose legs are open.
func exchangeLine(x Exchange) string {
	line := ui.Bold(x.ID[:min(len(x.ID), 8)]) + "  " + ui.Dim(x.From+" asks "+strconv.Quote(x.Subject))
	wait := fmt.Sprintf("%d of %d open", len(x.Pending), x.Legs)
	if len(x.Pending) > 0 {
		wait += ": " + strings.Join(x.Pending, ", ")
	}
	if !x.Deadline.IsZero() {
		wait += " · by " + ui.Time(x.Deadline)
	}
	return line + "  " + ui.Warn(wait)
}

// RenderSpend prints sp, task id's spend: its total, then by seat, harness and round, then each
// run, and the runs its journal does not break down.
func RenderSpend(w io.Writer, id string, sp task.Spend) {
	fmt.Fprintf(w, "%s spent %s\n", ui.Bold(id), UsageText(sp.Total))
	group := func(name string, keys []string, at func(string) taskdir.Usage) {
		if len(keys) == 0 {
			return
		}
		fmt.Fprintln(w, ui.Bold(name))
		for _, k := range keys {
			fmt.Fprintf(w, "  %s  %s\n", k, UsageText(at(k)))
		}
	}
	group("by seat", slices.Sorted(maps.Keys(sp.Seats)), func(k string) taskdir.Usage { return sp.Seats[k] })
	group("by harness", slices.Sorted(maps.Keys(sp.ByHarness)), func(k string) taskdir.Usage { return sp.ByHarness[k] })
	var rounds []string
	for _, n := range slices.Sorted(maps.Keys(sp.ByRound)) {
		rounds = append(rounds, strconv.Itoa(n))
	}
	group("by round", rounds, func(k string) taskdir.Usage { n, _ := strconv.Atoi(k); return sp.ByRound[n] })
	if len(sp.Runs) > 0 {
		fmt.Fprintln(w, ui.Bold("runs"))
	}
	for _, r := range sp.Runs {
		line := fmt.Sprintf("  %s gen %d %s  %s", r.Seat, r.Gen, r.Harness, UsageText(r.Usage))
		if r.Failed {
			line += " · failed"
		}
		fmt.Fprintln(w, line)
	}
	for _, s := range slices.Sorted(maps.Keys(sp.Unattributed)) {
		fmt.Fprintf(w, "%s %s\n", ui.Warn("!"), fmt.Sprintf("%s: %s counted in its total with no run record", s, task.Count(sp.Unattributed[s], "run")))
	}
	if len(sp.Unmetered) > 0 {
		fmt.Fprintf(w, "%s %s run in a pane, which munsu does not meter: their spend is unknown, not zero\n", ui.Warn("!"), strings.Join(sp.Unmetered, ", "))
	}
	if len(sp.Unreadable) > 0 {
		fmt.Fprintf(w, "%s %s cannot be read, so the total leaves them out\n", ui.Warn("!"), strings.Join(sp.Unreadable, ", "))
	}
}

// UsageText is u in one line: its tokens and cost, an incomplete one as at least that, then what it
// leaves out.
func UsageText(u taskdir.Usage) string {
	s := fmt.Sprintf("%d in · %d out tokens · $%.4f", u.InputTokens, u.OutputTokens, u.CostUSD)
	if u.Incomplete() {
		s = "at least " + s
	}
	var missing []string
	if u.TokensIncomplete > 0 {
		missing = append(missing, fmt.Sprintf("%d with tokens unknown", u.TokensIncomplete))
	}
	if u.CostIncomplete > 0 {
		missing = append(missing, fmt.Sprintf("%d with cost unknown", u.CostIncomplete))
	}
	if u.Uncollected > 0 {
		missing = append(missing, fmt.Sprintf("%d not yet counted", u.Uncollected))
	}
	if len(missing) > 0 {
		s += " · incomplete: " + strings.Join(missing, ", ")
	}
	return s
}

func treeLine(s Seat) string {
	var parts []string
	if s.Tree != "" {
		parts = append(parts, "tree "+s.Tree)
	}
	if s.Branch != "" {
		parts = append(parts, "branch "+s.Branch)
	}
	return ui.Dim(strings.Join(parts, "  "))
}

func reasonLine(r Reason) string {
	if r.Unreadable != "" {
		return ui.Dim(r.Seat) + "  " + ui.Mark(ui.Failed, r.Unreadable)
	}
	line := ui.Dim(r.Seat) + "  " + ui.Mark(VerdictKind(r.Verdict), string(r.Verdict))
	if r.TextUnreadable != "" {
		return line + "  " + ui.Mark(ui.Failed, r.TextUnreadable)
	}
	if r.Dismissed != "" {
		line += "  " + ui.Dim("dismissed: "+r.Dismissed)
	}
	return strings.TrimRight(line+"  "+r.Text, " ")
}

func pluginLine(p Plugin) string {
	line := ui.Bold(p.Name) + "  " + ui.Mark(PluginKind(p.State), string(p.State))
	for _, extra := range []string{p.Cause, p.Drift} {
		if extra != "" {
			line += "  " + ui.Warn(extra)
		}
	}
	if p.Status != "" {
		line += "  " + p.Status
	}
	if p.StatusUnreadable != "" {
		line += "  " + ui.Mark(ui.Failed, p.StatusUnreadable)
	}
	return line
}

type Decorator interface {
	// Fit is a node's text for a node w columns wide, 0 when the tree has no width.
	Fit(text string, w int) string
	// Done is a task's one folded line, its seats, rounds and plugins left out, or "" to draw
	// the task whole.
	Done(t Task) string
	Seat(t Task, s Seat) (mark, clock string, under []string)
	Round(t Task, r Round) string
}

// Grove is the task tree: a root per task whose parent is not listed, whether a seat under it
// needs the Human, and every selectable row in drawing order with its lines' span: a seat as
// <id>/<seat>, a folded task's line as <id>.
type Grove struct {
	Roots []*tree.Tree
	Tops  []Task
	Warn  []bool
	Rows  []string
	At    [][2]int
}

func Grow(labels map[string]string, snap Snapshot, w int, d Decorator) Grove {
	ids, kids, g := map[string]bool{}, map[string][]Task{}, Grove{}
	for _, t := range snap.Tasks {
		ids[t.ID] = true
	}
	for _, t := range snap.Tasks {
		if pid, _, _ := strings.Cut(t.Parent, "/"); ids[pid] {
			kids[pid] = append(kids[pid], t)
		} else {
			g.Tops = append(g.Tops, t)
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
		text = d.Fit(text, width(depth))
		n += lipgloss.Height(text)
		return ui.Tree(text)
	}
	var walk func(t Task, depth int) (*tree.Tree, bool)
	walk = func(t Task, depth int) (*tree.Tree, bool) {
		tn, warn := node(taskLine(labels, t), depth), false
		for _, name := range slices.Sorted(maps.Keys(t.Delivery)) {
			tn.Child(node(ui.Bold(name)+"  "+t.Delivery[name], depth+1))
		}
		if line := d.Done(t); line != "" {
			start := n
			tn.Child(node(line, depth+1))
			g.Rows, g.At = append(g.Rows, t.ID), append(g.At, [2]int{start, n})
			for _, c := range kids[t.ID] {
				cn, cw := walk(c, depth+1)
				tn.Child(cn)
				warn = warn || cw
			}
			return tn, warn
		}
		if t.Stopped != nil {
			lines := stoppedLines(t.ID, t.Stopped)
			sn := node(lines[0], depth+1)
			for _, l := range lines[1:] {
				sn.Child(node(l, depth+2))
			}
			tn.Child(sn)
		}
		for _, o := range t.Older {
			tn.Child(node(ui.Bold("older")+"  "+ui.Dim(ui.Stamp(o.At))+"  "+ui.Tilde(o.Path), depth+1))
		}
		if len(t.Seats) > 0 || t.SeatsUnreadable != "" {
			gn := node(ui.Bold("seats"), depth+1)
			if t.SeatsUnreadable != "" {
				gn.Child(node(ui.Mark(ui.Failed, t.SeatsUnreadable), depth+2))
			}
			for _, s := range t.Seats {
				warn = warn || s.Attention != ""
				mk, clock, under := d.Seat(t, s)
				start := n
				sn := node(seatNode(labels, s, mk, clock, width(depth+2)), depth+2)
				g.Rows, g.At = append(g.Rows, t.ID+"/"+s.Name), append(g.At, [2]int{start, n})
				for _, l := range under {
					sn.Child(node(l, depth+3))
				}
				gn.Child(sn)
			}
			tn.Child(gn)
		}
		if len(t.Observed) > 0 || t.ObservedUnreadable != "" {
			gn := node(ui.Bold("observed"), depth+1)
			if t.ObservedUnreadable != "" {
				gn.Child(node(ui.Mark(ui.Failed, t.ObservedUnreadable), depth+2))
			}
			for _, o := range t.Observed {
				gn.Child(node(ObservedLine(o), depth+2))
			}
			tn.Child(gn)
		}
		if t.Usage != nil {
			tn.Child(node(ui.Bold("usage")+"  "+ui.Dim(UsageText(*t.Usage)), depth+1))
		}
		if len(t.Exchanges) > 0 || t.ExchangesUnreadable != "" {
			gn := node(ui.Bold("exchanges"), depth+1)
			if t.ExchangesUnreadable != "" {
				gn.Child(node(ui.Mark(ui.Failed, t.ExchangesUnreadable), depth+2))
			}
			for _, x := range t.Exchanges {
				gn.Child(node(exchangeLine(x), depth+2))
			}
			tn.Child(gn)
		}
		if len(t.Rounds) > 0 || t.RoundsUnreadable != "" || t.Unreviewed != "" || t.UnreviewedUnreadable != "" {
			gn := node(ui.Bold("review"), depth+1)
			for _, bad := range []string{t.RoundsUnreadable, t.UnreviewedUnreadable} {
				if bad != "" {
					gn.Child(node(ui.Mark(ui.Failed, bad), depth+2))
				}
			}
			for _, r := range t.Rounds {
				line := roundLine(r)
				if c := d.Round(t, r); c != "" {
					line += "  " + c
				}
				rn := node(line, depth+2)
				for _, rs := range r.Reasons {
					rn.Child(node(reasonLine(rs), depth+3))
				}
				gn.Child(rn)
			}
			if t.Unreviewed != "" {
				gn.Child(node(UnreviewedLine(t), depth+2))
			}
			tn.Child(gn)
		}
		if len(t.Plugins) > 0 {
			gn := node(ui.Bold("plugins"), depth+1)
			for _, p := range t.Plugins {
				gn.Child(node(pluginLine(p), depth+2))
			}
			tn.Child(gn)
		}
		for _, c := range kids[t.ID] {
			cn, cw := walk(c, depth+1)
			tn.Child(cn)
			warn = warn || cw
		}
		return tn, warn
	}
	for _, t := range g.Tops {
		r, warn := walk(t, 0)
		g.Roots, g.Warn = append(g.Roots, r), append(g.Warn, warn)
	}
	return g
}

type lsRows struct{}

func (lsRows) Fit(text string, w int) string {
	if w > 0 {
		return lipgloss.Wrap(text, w, "")
	}
	return text
}

func (lsRows) Done(Task) string { return "" }

func (lsRows) Seat(_ Task, s Seat) (string, string, []string) {
	if s.Tree != "" || s.Branch != "" {
		return Mark(s), "", []string{treeLine(s)}
	}
	return Mark(s), "", nil
}

func (lsRows) Round(Task, Round) string { return "" }

func panels(labels map[string]string, s Snapshot, r ui.R) string {
	g := Grow(labels, s, r.W-4, lsRows{})
	out := make([]string, len(g.Roots))
	for i, n := range g.Roots {
		var k []ui.Kind
		if g.Warn[i] {
			k = append(k, ui.Warning)
		}
		out[i] = r.Panel(Clip(taskLine(labels, g.Tops[i]), r.W-5), n.Root("").String(), r.W, 0, k...)
	}
	return strings.Join(out, "\n")
}

func Pills(s Snapshot) []string {
	n, kinds := map[string]int{}, map[ui.Kind]int{}
	for _, t := range s.Tasks {
		for _, st := range t.Seats {
			kinds[SeatKind(st.State)]++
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
	add(ui.OK, kinds[ui.OK], "%d ALIVE")
	add(ui.Warning, kinds[ui.Warning], "%d UNKNOWN")
	add(ui.Failed, kinds[ui.Failed], "%d DEAD")
	return out
}

// Steps are the lines of s's Needs, which ls prints under its panels.
func Steps(s Snapshot) []string {
	var out []string
	for _, n := range Needs(s) {
		out = append(out, n.Line)
	}
	return out
}

// Need is one thing in a snapshot that waits on the Human: the live task and seat it is of, ""
// for none, and its line, which names the step.
type Need struct {
	Task, Seat, Line string
}

// Needs is what in s waits on the Human, in the order ls lists it.
func Needs(s Snapshot) []Need {
	var out []Need
	add := func(id, seat, line string) { out = append(out, Need{id, seat, line}) }
	if s.ConfigStep != "" {
		add("", "", s.ConfigStep)
	}
	if s.WatcherStep != "" {
		add("", "", s.WatcherStep)
	}
	for _, t := range s.Tasks {
		id := t.ID
		if t.Stopped != nil {
			id = ""
		}
		for _, st := range t.Seats {
			at := t.ID + "/" + st.Name
			if st.Attention != "" {
				add(id, st.Name, fmt.Sprintf("%s needs you (%s): munsu attach %s", at, st.Attention, at))
			}
			if st.Hold {
				add(id, st.Name, fmt.Sprintf("%s is on hold: munsu hold --off %s", at, at))
			}
			if st.Held > 0 {
				add(id, st.Name, fmt.Sprintf("%s has %s held: munsu release %s", at, task.Count(st.Held, "message"), at))
			}
			if st.InboxError != "" {
				add(id, st.Name, fmt.Sprintf("the inbox of %s cannot be read, so it may hold more unacked mail: %s", at, st.InboxError))
			}
		}
		if t.AllDeadNext != "" {
			add(id, "", t.AllDeadNext)
		}
		if t.Unacked > 0 {
			add(id, "", fmt.Sprintf("%s has %s unacked: %s", t.ID, task.Count(t.Unacked, "message"), ui.Tilde(t.UnackedNext)))
		}
		if t.InboxError != "" {
			add(id, "", fmt.Sprintf("the lead inbox of %s cannot be read, so it may hold more unacked mail: %s", t.ID, t.InboxError))
		}
		if t.Unreviewed != "" && t.Stopped == nil {
			add(id, "", fmt.Sprintf("%s handed in %s, unreviewed: munsu review %s", t.ID, t.Unreviewed, t.ID))
		}
	}
	for _, f := range s.Stuck {
		add("", "", f.Detail+"; "+f.Next)
	}
	for _, k := range s.Skipped {
		add("", "", k.Line())
	}
	if len(s.StoppedMail) > 0 {
		held := make([]string, len(s.StoppedMail))
		for i, g := range s.StoppedMail {
			n := task.Count(g.Unacked, "message")
			if g.Unreadable != "" {
				n += ", maybe more: " + g.Unreadable
			}
			held[i] = fmt.Sprintf("%s stopped %s (%s) in %s/", g.Task, g.At, n, ui.Tilde(taskdir.Dir(g.Path).Seat(taskdir.Lead).Inbox()))
		}
		add("", "", "stopped tasks hold unacked lead mail: "+strings.Join(held, ", ")+"; read each unacked message in the inbox it names, one with no file of its name in the ack/ dir beside it")
	}
	return out
}

// Clip cuts s to w cells and marks the cut with an ellipsis. Rendering first turns tabs into
// spaces, which Width does not count.
func Clip(s string, w int) string {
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
