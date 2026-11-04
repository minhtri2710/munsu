package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

func group(use, short string, cmds ...*cobra.Command) *cobra.Command {
	c := &cobra.Command{Use: use, Short: short}
	c.AddCommand(cmds...)
	return c
}

// show prints v as one JSON object with v's YAML keys, its YAML with --yaml, or text on a TTY.
func (a *app) show(v any, raw bool, text func(w io.Writer)) error {
	y, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	if raw {
		_, err := a.out.Write(y)
		return err
	}
	var obj any
	if err := yaml.Unmarshal(y, &obj); err != nil {
		return err
	}
	a.emit(obj, text)
	return nil
}

func yamlFlag(c *cobra.Command, raw *bool) *cobra.Command {
	c.Flags().BoolVar(raw, "yaml", false, "print the raw YAML, on a TTY or not")
	return c
}

// cut shortens s to n cells, ending in …; left cuts from the left instead.
func cut(s string, n int, left bool) string {
	rs := []rune(s)
	if n < 2 || lipgloss.Width(s) <= n {
		return s
	}
	for lipgloss.Width(string(rs)) > n-1 {
		if left {
			rs = rs[1:]
		} else {
			rs = rs[:len(rs)-1]
		}
	}
	if left {
		return "…" + string(rs)
	}
	return string(rs) + "…"
}

// count is n and noun, plural unless n is 1.
func count(n int, noun string) string {
	return fmt.Sprintf("%d %s%s", n, noun, map[bool]string{true: "s"}[n != 1])
}

// dur prints d without its zero minutes and seconds: 20m, 1h, 90s.
func dur(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = s[:len(s)-2]
	}
	if strings.HasSuffix(s, "h0m") {
		s = s[:len(s)-2]
	}
	return s
}

// src is a value's [set] or [default] mark.
func src(set bool) string { return ui.Src(sourceOf(set)) }

// kv renders rows of key, value and an optional mark, with the values cut to fit width w; it
// sets short when it cuts one.
func kv(w int, rows [][3]string, short *bool) string {
	if len(rows) == 0 {
		return ui.Mark(ui.Unset, "none")
	}
	kw, vw := 0, 0
	for _, r := range rows {
		kw, vw = max(kw, lipgloss.Width(r[0])), max(vw, lipgloss.Width(r[1]))
	}
	room := w - kw - 2
	out := make([][2]string, len(rows))
	for i, r := range rows {
		v := r[1]
		if r[2] != "" {
			mw := lipgloss.Width(r[2]) + 2
			v = cut(v, room-mw, false)
			*short = *short || v != r[1]
			v += strings.Repeat(" ", max(0, min(vw, room-mw)-lipgloss.Width(v))) + "  " + r[2]
		} else {
			v = cut(v, room, false)
			*short = *short || v != r[1]
		}
		out[i] = [2]string{r[0], v}
	}
	return ui.KV(w, out)
}

// panel is a cell holding a titled panel of kv rows; it sets short when it cuts a value.
func (a *app) panel(title string, rows [][3]string, short *bool, k ...ui.Kind) ui.Cell {
	return func(w, h int) string { return a.r().Panel(title, kv(w-4, rows, short), w, h, k...) }
}

// source is where a layout or adapter file comes from: built-in, a user file, or a user file
// shadowing the built-in of that name.
func source(name, dir string, builtins []string) string {
	if _, err := os.Stat(filepath.Join(dir, name+".yaml")); err != nil {
		return "built-in"
	}
	if slices.Contains(builtins, name) {
		return "user, shadows built-in"
	}
	return "user"
}

// listed is each name with its source, for the JSON of layout list and harness list.
func listed(names []string, dir string, builtins []string) []map[string]string {
	out := make([]map[string]string, len(names))
	for i, n := range names {
		out[i] = map[string]string{"name": n, "source": source(n, dir, builtins)}
	}
	return out
}

func (a *app) layoutCmd() *cobra.Command {
	dir := func() string { return a.e.Home.Path("layouts") }
	var raw bool
	c := group("layout", "Layouts",
		&cobra.Command{Use: "list", Short: "List layouts", Args: args(0, 0), RunE: func(*cobra.Command, []string) error {
			names := layout.List(dir())
			a.emit(listed(names, dir(), layout.List("")), func(w io.Writer) { fmt.Fprintln(w, a.layoutTable(names, dir())) })
			return nil
		}},
		yamlFlag(&cobra.Command{Use: "show <name>", Short: "Show a layout", Args: args(1, 1), RunE: func(_ *cobra.Command, as []string) error {
			l, err := layout.Load(as[0], dir())
			if errors.Is(err, layout.ErrNoLayout) {
				return err
			}
			if err != nil {
				return fmt.Errorf("%w; fix it, then run munsu check", err)
			}
			from, errs := source(as[0], dir(), layout.List("")), []string{}
			if from != "built-in" {
				errs = task.LayoutErrors(a.e, l)
			}
			var v any = l
			if len(errs) > 0 && !raw {
				v = struct {
					*layout.Layout `yaml:",inline"`
					Errors         []string `yaml:"errors"`
				}{l, errs}
			}
			return a.show(v, raw, func(w io.Writer) {
				fmt.Fprintln(w, a.layoutView(plugin.Strip(as[0]), from, l, errs))
			})
		}}, &raw))
	c.AddCommand(a.layoutWriteCmds()...)
	return c
}

// layoutTable shows each layout's source, writer seats, harnesses and roles, then why each
// invalid one fails.
func (a *app) layoutTable(names []string, dir string) string {
	r, builtins := a.r(), layout.List("")
	var rows [][]string
	var notes []string
	for _, n := range names {
		src := source(n, dir, builtins)
		l, err := layout.Load(n, dir)
		if err != nil {
			rows = append(rows, []string{ui.Bold(plugin.Strip(n)), src, ui.Mark(ui.Failed, "invalid"), "", ""})
			notes = append(notes, ui.Tilde(plugin.Strip(err.Error())))
			continue
		}
		var hs []string
		writers, lead := 0, false
		for _, r := range l.Roles {
			for _, h := range r.Harness {
				if h := plugin.Strip(h); !slices.Contains(hs, h) {
					hs = append(hs, h)
				}
			}
			lead = lead || len(r.Harness) == 0
			if r.Access == "write" {
				writers += r.Count
			}
		}
		slices.Sort(hs)
		if lead {
			hs = append(hs, ui.Dim("lead"))
		}
		rows = append(rows, []string{ui.Bold(plugin.Strip(n)), src, strconv.Itoa(writers), strings.Join(hs, ", "),
			plugin.Strip(strings.Join(slices.Sorted(maps.Keys(l.Roles)), ", "))})
	}
	head := r.Header("layout list", count(len(names), "layout"))
	out := []string{head, "", r.Table([]string{"NAME", "SOURCE", "WRITERS", "HARNESSES", "ROLES"}, rows)}
	if len(notes) > 0 {
		out = append(out, r.Footer(notes, []string{"fix each invalid layout, then run munsu check"}))
	}
	return strings.Join(out, "\n")
}

// layoutView is a layout's roles in a table with the columns no role sets dropped, then its
// limits, watch timings and children, each value marked set or default.
func (a *app) layoutView(name, from string, l *layout.Layout, errs []string) string {
	r, short := a.r(), false
	sub := []string{"[" + from + "]"}
	if l.Standing {
		sub = append(sub, "standing, runs until munsu stop")
	}
	if l.Council {
		sub = append(sub, "council")
	}
	names := slices.SortedFunc(maps.Keys(l.Roles), func(x, y string) int {
		if hx, hy := l.Roles[x].HandIn, l.Roles[y].HandIn; hx != hy {
			return map[bool]int{true: -1, false: 1}[hx]
		}
		return strings.Compare(x, y)
	})
	yes := func(b bool) string {
		if b {
			return ui.Mark(ui.OK, "yes")
		}
		return ui.Mark(ui.Unset, "no")
	}
	list := func(s []string) string { return plugin.Strip(strings.Join(s, ", ")) }
	cols := []struct {
		head string
		cell func(layout.Role) string
		set  func(layout.Role) bool
	}{
		{"HARNESS", func(x layout.Role) string {
			if len(x.Harness) == 0 {
				return ui.Dim("lead")
			}
			return list(x.Harness)
		}, nil},
		{"N", func(x layout.Role) string { return strconv.Itoa(x.Count) }, nil},
		{"ACCESS", func(x layout.Role) string { return plugin.Strip(x.Access) }, nil},
		{"HAND-IN", func(x layout.Role) string { return yes(x.HandIn) }, func(x layout.Role) bool { return x.HandIn }},
		{"PROMPT", func(x layout.Role) string { return plugin.Strip(x.Prompt) }, nil},
		{"MODEL", func(x layout.Role) string { return plugin.Strip(x.Model) }, nil},
		{"EFFORT", func(x layout.Role) string { return plugin.Strip(x.Effort) }, nil},
		{"ARGS", func(x layout.Role) string {
			args := plugin.Strip(strings.Join(x.Args, " "))
			short = short || len(args) > 0 && cut(args, 24, false) != args
			return cut(args, 24, false)
		}, nil},
		{"WORKTREE", func(x layout.Role) string { return plugin.Strip(x.Worktree) }, nil},
		{"REPORTS TO", func(x layout.Role) string { return plugin.Strip(x.ReportsTo) }, nil},
		{"CAN SPAWN", func(x layout.Role) string { return list(x.CanSpawn) }, nil},
		{"CAN START", func(x layout.Role) string { return yes(x.CanStart) }, func(x layout.Role) bool { return x.CanStart }},
		{"CAN MANAGE", func(x layout.Role) string { return list(x.CanManage) }, nil},
		{"PROJECT CONFIG", func(x layout.Role) string { return yes(x.ProjectConfig) }, func(x layout.Role) bool { return x.ProjectConfig }},
	}
	heads := []string{"ROLE"}
	rows := make([][]string, len(names))
	for i, n := range names {
		rows[i] = []string{plugin.Strip(n)}
	}
	for _, c := range cols {
		used := false
		for _, n := range names {
			used = used || c.set == nil && c.cell(l.Roles[n]) != "" || c.set != nil && c.set(l.Roles[n])
		}
		if !used {
			continue
		}
		heads = append(heads, c.head)
		for i, n := range names {
			rows[i] = append(rows[i], c.cell(l.Roles[n]))
		}
	}
	// Columns past PROMPT that do not fit the width move, last first, to a line per role below.
	more := make([][]string, len(names))
	for len(heads) > 6 && lipgloss.Width(ui.R{W: 1 << 16}.Table(heads, rows)) > r.W {
		last := len(heads) - 1
		for i := range rows {
			if v := rows[i][last]; v != "" && v != ui.Mark(ui.Unset, "no") {
				more[i] = append([]string{ui.Dim(strings.ToLower(heads[last])) + " " + v}, more[i]...)
			}
			rows[i] = rows[i][:last]
		}
		heads = heads[:last]
	}
	var extra []string
	for i, m := range more {
		if len(m) > 0 {
			extra = append(extra, ui.Bold(rows[i][0])+"  "+strings.Join(m, ui.Dim(" · ")))
		}
	}
	var limits [][3]string
	if l.Limits.MaxSeats > 0 {
		limits = append(limits, [3]string{"max seats", strconv.Itoa(l.Limits.MaxSeats), src(true)})
	}
	if l.Limits.MaxSeats > 0 || l.Limits.MaxDepth > 0 {
		limits = append(limits, [3]string{"max depth", strconv.Itoa(cmp.Or(l.Limits.MaxDepth, 1)), src(l.Limits.MaxDepth != 0)})
	}
	silent := cmp.Or(l.Watch.SilentAfter, 20*time.Minute)
	cells := []ui.Cell{a.panel("Limits", limits, &short), a.panel("Watch", [][3]string{
		{"silent after", dur(silent), src(silent != 20*time.Minute)},
		{"review timeout", dur(l.Watch.ReviewTimeout), src(l.Watch.ReviewTimeout != 45*time.Minute)},
	}, &short)}
	if c := l.Children; c != nil {
		projects := list(c.Projects)
		if projects == "" {
			projects = "the parent's"
		}
		cells = append(cells, a.panel("Children", [][3]string{
			{"layouts", list(c.Layouts), ""},
			{"projects", projects, src(len(c.Projects) > 0)},
			{"max live", strconv.Itoa(cmp.Or(c.Max, 4)), src(c.Max != 0)},
			{"max depth", strconv.Itoa(cmp.Or(c.Depth, 1)), src(c.Depth != 0)},
		}, &short))
	}
	if len(extra) > 0 {
		body := strings.Join(extra, "\n")
		cells = append([]ui.Cell{func(w, h int) string { return r.Panel("More role keys", body, w, h) }}, cells...)
	}
	out := []string{r.Header("layout "+name, strings.Join(sub, " · ")), "", ui.Bold(" Roles"), r.Table(heads, rows), r.Grid(cells...)}
	var steps []string
	if len(errs) > 0 {
		out = append(out, r.Panel("Errors", ui.List(ui.Warning, r.W-6, clean(errs)...), r.W, 0, ui.Warning))
		steps = append(steps, "fix them, then run munsu check")
	}
	if short {
		steps = append(steps, "munsu layout show "+name+" --yaml")
	}
	if len(steps) > 0 {
		out = append(out, r.Footer(nil, steps))
	}
	return strings.Join(out, "\n")
}

func (a *app) harnessCmd() *cobra.Command {
	dir := func() string { return a.e.Home.Path("harnesses") }
	var raw bool
	// passes are ad's live passes, each stale when no layout role's model, effort and args, as
	// config.yaml fills them in each project, give its fingerprint under ad's spawn keys, so start
	// refuses it for every role.
	passes := func(ad *harness.Adapter) ([]shownPass, error) {
		v, err := harness.LoadVerified(a.e.Home)
		if err != nil {
			return nil, err
		}
		ps := []string{""}
		if c := a.e.Config; c != nil && len(c.Projects) > 0 {
			ps = slices.Collect(maps.Keys(c.Projects))
		}
		fps, ldir := map[string]bool{}, a.e.Home.Path("layouts")
		for _, n := range layout.List(ldir) {
			for _, p := range ps {
				if l, err := layout.Load(n, ldir); err == nil {
					if a.e.Config != nil {
						l.Apply(a.e.Config, p)
					}
					for _, r := range l.Roles {
						fps[ad.ArgsKey(r.Model, r.Effort, r.Args)] = true
					}
				}
			}
		}
		rows := []shownPass{}
		for _, r := range v.Rows {
			if r.Harness == ad.Name {
				p := shownPass{VerifiedRow: r}
				if !fps[r.Args] {
					p.Stale = "no layout role's model, effort and args under " + ad.Name + "'s spawn keys give its fingerprint " + r.Args + ", so start refuses it"
				}
				rows = append(rows, p)
			}
		}
		return rows, nil
	}
	c := group("harness", "Adapters and live passes",
		&cobra.Command{Use: "list", Short: "List adapters and their sources; the text view adds versions and live passes", Args: args(0, 0), RunE: func(*cobra.Command, []string) error {
			v, err := harness.LoadVerified(a.e.Home)
			if err != nil {
				return err
			}
			names := harness.List(dir())
			needs, needErr := map[string][]task.Need{}, error(nil)
			for _, n := range names {
				if !a.tty || needErr != nil {
					break
				}
				if ad, err := harness.Load(n, dir()); err == nil {
					needs[n], needErr = task.Needs(a.e, ad)
				}
			}
			builtins := harness.List("")
			a.emit(listed(names, dir(), builtins), func(w io.Writer) {
				hs := make([]harnessRow, len(names))
				var wg sync.WaitGroup
				for i, n := range names {
					wg.Go(func() {
						hs[i] = harnessLine(n, dir(), v, needs[n])
						hs[i].source = source(n, dir(), builtins)
					})
				}
				wg.Wait()
				fmt.Fprintln(w, a.harnessTable(hs, needErr))
			})
			return nil
		}},
		yamlFlag(&cobra.Command{Use: "show <name>", Short: "Show an adapter and its live passes", Args: args(1, 1), RunE: func(_ *cobra.Command, as []string) error {
			ad, err := harness.Load(as[0], dir())
			if errors.Is(err, harness.ErrNoHarness) {
				return a.userAdapterAt(err)
			}
			if err != nil {
				return fmt.Errorf("%w; fix it, then run munsu check", err)
			}
			rows, err := passes(ad)
			if err != nil {
				return err
			}
			return a.show(map[string]any{"adapter": ad, "verified": rows}, raw, func(w io.Writer) {
				fmt.Fprintln(w, a.harnessView(ad, source(as[0], dir(), harness.List("")), rows))
			})
		}}, &raw),
		a.verifyCmd())
	c.Long = "Adapters and live passes; " + task.CommandRule + ". An adapter's env_pass copies variables from the pane server's env: a tmux seat server the watcher service started first has only the service's env, so its seats get none of them. " +
		"A seat reports its hook state by writing the one line gen=$MUNSU_GEN state=<s> to the file $MUNSU_BUSY, <s> being busy, idle, done (a turn ended) or failed (an API error ended it). " +
		"An adapter with needs_input markers should write it once its dialog closes; without that, the watcher clears the flag about " + harness.ScreenClear.String() + " after the dialog leaves the screen, as a slower fallback."
	return c
}

type shownPass struct {
	harness.VerifiedRow `yaml:",inline"`
	Stale               string `yaml:",omitempty"`
}

// harnessRow is one adapter in harness list: its installed version, its passes at that version
// by provider, the providers a configured project needs with no live pass at any version, the
// count of passes at other versions, and what the start gate says.
type harnessRow struct {
	name, source, version, min string
	failed                     bool
	current                    map[string]bool
	none, stale                []string
	older                      int
	notes, steps               []string
}

// harnessLine runs adapter n's version_cmd and checks each need against the start gate.
func harnessLine(n, dir string, v *harness.Verified, needs []task.Need) harnessRow {
	h := harnessRow{name: plugin.Strip(n), current: map[string]bool{}}
	ad, err := harness.Load(n, dir)
	if err != nil {
		h.version, h.failed = "invalid", true
		h.notes, h.steps = []string{plugin.Strip(err.Error())}, []string{"fix " + h.name + "'s adapter file, then run munsu check"}
		return h
	}
	h.min = plugin.Strip(ad.MinVersion)
	ver, err := ad.Version()
	h.version = ver
	var pe *fs.PathError
	switch {
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		h.version, h.failed = "not installed", true
		if len(needs) > 0 {
			h.notes = append(h.notes, fmt.Sprintf("%s: project %s needs it, and it is not installed", h.name, plugin.Strip(needs[0].Project)))
			h.steps = append(h.steps, "install "+plugin.Strip(ad.VersionCmd[0]))
		}
	case errors.As(err, &pe):
		h.version, h.failed = "no version", true
		h.notes = append(h.notes, plugin.Strip(strings.Join(ad.VersionCmd, " ")+": "+pe.Err.Error()))
	case err != nil:
		h.version, h.failed = "no version", true
		h.notes = append(h.notes, plugin.Strip(err.Error()))
	}
	for _, r := range v.Rows {
		switch {
		case r.Harness != n:
		case r.Version == ver:
			h.current[r.Provider] = true
		default:
			h.older++
		}
	}
	for _, nd := range needs {
		if ver == "" {
			break
		}
		msg, err := ad.Check(v, ver, nd.Key, "munsu harness verify "+n+" --project "+nd.Project)
		if ok, other := v.Pass(n, ver, nd.Key); !ok && !slices.Contains(h.none, nd.Provider) && !slices.Contains(h.stale, nd.Provider) {
			if other {
				h.stale = append(h.stale, nd.Provider)
			} else {
				h.none = append(h.none, nd.Provider)
			}
		}
		if err != nil {
			msg = err.Error()
		}
		if msg == "" {
			continue
		}
		note, step, ok := strings.Cut(plugin.Strip(msg), "; run ")
		if !ok {
			note, step, _ = strings.Cut(note, "; ")
		}
		note = fmt.Sprintf("project %s needs %s: %s", plugin.Strip(nd.Project), plugin.Strip(nd.Provider), note)
		if !slices.Contains(h.notes, note) {
			h.notes = append(h.notes, note)
		}
		if step != "" && !slices.Contains(h.steps, step) {
			h.steps = append(h.steps, step)
		}
	}
	return h
}

// harnessTable is one row per adapter with a column per provider: whether it passed at the
// installed version, or whether a configured project needs a pass there that it lacks.
func (a *app) harnessTable(hs []harnessRow, needErr error) string {
	r := a.r()
	providers := []string{"direct", "clone", "git-worktree"}
	var extra, notes, steps []string
	installed, missing := 0, 0
	for _, h := range hs {
		for p := range h.current {
			extra = append(extra, p)
		}
		extra = append(append(extra, h.none...), h.stale...)
		notes, steps = append(notes, h.notes...), append(steps, h.steps...)
		if h.failed {
			missing++
		} else {
			installed++
		}
	}
	slices.Sort(extra)
	for _, p := range slices.Compact(extra) {
		if !slices.Contains(providers, p) {
			providers = append(providers, p)
		}
	}
	if needErr != nil {
		notes = append(notes, plugin.Strip(needErr.Error()))
	}
	heads := []string{"HARNESS", "VERSION", "MIN"}
	for _, p := range providers {
		heads = append(heads, strings.ToUpper(plugin.Strip(p)))
	}
	heads = append(heads, "OLDER")
	var rows [][]string
	for _, h := range hs {
		row := []string{ui.Bold(h.name), h.version, h.min}
		if h.source != "built-in" {
			row[0] += " " + ui.Dim("("+h.source+")")
		}
		if h.failed {
			row[1] = ui.Mark(ui.Failed, h.version)
		}
		for _, p := range providers {
			switch {
			case slices.Contains(h.none, p):
				row = append(row, ui.Mark(ui.Failed, "no pass"))
			case h.current[p]:
				row = append(row, ui.Mark(ui.OK, "pass"))
			case slices.Contains(h.stale, p):
				row = append(row, ui.Mark(ui.Warning, "older"))
			case h.failed:
				row = append(row, "")
			default:
				row = append(row, ui.Mark(ui.Unset, ""))
			}
		}
		row = append(row, map[bool]string{true: strconv.Itoa(h.older)}[h.older > 0])
		rows = append(rows, row)
	}
	badges := []string{countBadge(ui.OK, installed, fmt.Sprint(installed, " installed"))}
	if missing > 0 {
		badges = append(badges, countBadge(ui.Failed, missing, fmt.Sprint(missing, " missing")))
	}
	for i := range notes {
		notes[i] = ui.Tilde(notes[i])
	}
	var legend []string
	for _, it := range []string{"✓ passed at this version", "! needed, older version passed", "✕ needed, never passed", "· not verified"} {
		if n := len(legend) - 1; n >= 0 && lipgloss.Width(legend[n]+"   "+it) < r.W {
			legend[n] += "   " + it
		} else {
			legend = append(legend, " "+it)
		}
	}
	for i := range legend {
		legend[i] = ui.Dim(legend[i])
	}
	return strings.Join([]string{r.Header("harness list", "", badges...), "", r.Table(heads, rows), strings.Join(legend, "\n"), r.Footer(notes, steps)}, "\n")
}

// harnessView is an adapter's keys in panels, those with no value left out, then its passes.
func (a *app) harnessView(ad *harness.Adapter, from string, passes []shownPass) string {
	r, short, name := a.r(), false, plugin.Strip(ad.Name)
	argv := func(s []string) string { return plugin.Strip(strings.Join(s, " ")) }
	// Each pattern copies back into the YAML as is: one with a backslash single-quoted, as regexes
	// are, unless it has a byte only a double-quoted escape can write.
	quoted := func(s []string) string {
		q := make([]string, len(s))
		for i, l := range s {
			q[i] = strconv.Quote(l)
			if strings.Contains(l, `\`) && !strings.ContainsFunc(l, func(r rune) bool { return !strconv.IsPrint(r) }) {
				q[i] = "'" + strings.ReplaceAll(l, "'", "''") + "'"
			}
		}
		return plugin.Strip(strings.Join(q, " "))
	}
	keys := func(m map[string]string) string { return plugin.Strip(strings.Join(slices.Sorted(maps.Keys(m)), ", ")) }
	some := func(rows ...[3]string) [][3]string {
		return slices.DeleteFunc(rows, func(r [3]string) bool { return r[1] == "" })
	}
	cells := []ui.Cell{a.panel("Adapter", some(
		[3]string{"version cmd", argv(ad.VersionCmd), ""},
		[3]string{"min version", plugin.Strip(ad.MinVersion), ""},
		[3]string{"command", argv(ad.Command), ""},
		[3]string{"session new", argv(ad.SessionNew), ""},
		[3]string{"session resume", argv(ad.SessionResume), ""},
		[3]string{"session dir", plugin.Strip(ad.SessionDir), ""},
		[3]string{"approval", argv(ad.Approval), ""},
		[3]string{"deny tools", argv(ad.DenyTools), ""},
		[3]string{"args", argv(ad.Args), ""},
		[3]string{"model", argv(ad.Model), ""},
		[3]string{"effort", argv(ad.Effort), ""},
		[3]string{"prompt arg", argv(ad.PromptArg), ""},
		[3]string{"env", keys(ad.EnvVars), ""},
		[3]string{"env pass", argv(ad.EnvPass), ""},
		[3]string{"ready", quoted(ad.ReadyMarkers), ""},
		[3]string{"composer", plugin.Strip(ad.Composer.Border), ""},
		[3]string{"herdr empty", quoted(ad.Composer.HerdrEmpty), ""},
		[3]string{"busy", quoted(ad.Composer.Busy), ""},
		[3]string{"quiet ignore", quoted(ad.QuietIgnore), ""},
	), &short)}
	if iso := some([3]string{"argv", argv(ad.Isolate.Argv), ""}, [3]string{"plant", plugin.Strip(ad.Isolate.Plant), ""},
		[3]string{"env", keys(ad.Isolate.Env), ""}); len(iso) > 0 {
		cells = append(cells, a.panel("Isolate", iso, &short))
	}
	if len(ad.Markers) > 0 {
		var att [][3]string
		for _, k := range slices.Sorted(maps.Keys(ad.Markers)) {
			att = append(att, [3]string{plugin.Strip(k), quoted(ad.Markers[k]), ""})
		}
		cells = append(cells, a.panel("Attention", att, &short))
	}
	out := []string{r.Header("harness "+name, "["+from+"]"), "", r.Grid(cells...), ui.Bold(" Live passes")}
	var notes, steps []string
	if short {
		steps = append(steps, "munsu harness show "+name+" --yaml")
	}
	if len(passes) == 0 {
		out = append(out, " "+ui.Mark(ui.Unset, "none"))
		steps = append(steps, plugin.Strip(task.VerifyStep(a.e, ad)))
	} else {
		rows := make([][]string, len(passes))
		for i, p := range passes {
			rows[i] = []string{plugin.Strip(p.Version), plugin.Strip(p.Provider), plugin.Strip(p.Date), ui.Mark(ui.OK, "live")}
			if p.Stale != "" {
				rows[i][3] = ui.Mark(ui.Warning, "stale")
				notes = append(notes, plugin.Strip(fmt.Sprintf("%s %s is stale: %s", p.Version, p.Provider, p.Stale)))
			}
		}
		out = append(out, r.Table([]string{"VERSION", "PROVIDER", "DATE", "STATE"}, rows))
		if len(notes) > 0 {
			steps = append(steps, plugin.Strip(task.VerifyStep(a.e, ad)))
		}
	}
	if len(notes)+len(steps) > 0 {
		out = append(out, r.Footer(notes, steps))
	}
	return strings.Join(out, "\n")
}

// userAdapterAt adds to an unknown-harness error where a user adapter file goes.
func (a *app) userAdapterAt(err error) error {
	return fmt.Errorf("%w, or add one as %s", err, ui.Tilde(a.e.Home.Path("harnesses", "<name>.yaml")))
}

func (a *app) verifyCmd() *cobra.Command {
	var project, ly string
	c := &cobra.Command{Use: "verify <name>", Short: "Run an adapter's live pass", Long: "Run an adapter's live pass. A ring tmux holds while someone types in the seat's pane is tried again for up to 3m; held past that, the pass fails saying someone was typing.", Args: args(1, 1), RunE: func(cmd *cobra.Command, as []string) error {
		if project == "" {
			project, _, _ = a.repoProject()
		}
		var ps []task.Pass
		err := a.spin("munsu harness verify "+as[0]+": spawning seats and running the live checks", func() (err error) {
			ps, err = task.Verify(cmd.Context(), a.e, project, ly, as[0])
			return err
		})
		if ps == nil {
			if errors.Is(err, harness.ErrNoHarness) {
				err = a.userAdapterAt(err)
			}
			return err
		}
		a.emit(ps, func(w io.Writer) {
			for _, p := range ps {
				fmt.Fprintf(w, "%s %s %s %s\n", ui.Bold(p.Harness), p.Version, p.Provider, ui.Dim(p.Seat))
				for _, c := range p.Checks {
					mark := ui.Good("pass")
					if !c.OK {
						mark = ui.Bad("fail") + " " + plugin.Strip(c.Why)
					}
					fmt.Fprintf(w, "  %s %s\n", c.Name, mark)
				}
			}
		})
		return err
	}}
	c.Flags().StringVar(&project, "project", "", "project name from config.yaml")
	c.Flags().StringVar(&ly, "layout", "", "layout name (default: the project's)")
	return c
}

func (a *app) pluginCmd() *cobra.Command {
	var project string
	toggle := func(use, short string, f func(p *plugin.Host, name, project string) error) *cobra.Command {
		c := &cobra.Command{Use: use + " <name>", Short: short, Args: args(1, 1), RunE: func(_ *cobra.Command, as []string) error {
			n := plugin.Strip(as[0])
			var was string
			if use == "enable" {
				was = a.e.Plugins.Unfixed(as[0])
			}
			if err := f(a.e.Plugins, as[0], project); err != nil {
				again := "munsu plugin " + use + " " + n + map[bool]string{true: " --project " + plugin.Strip(project)}[project != ""]
				switch {
				case errors.Is(err, store.ErrNextStep):
				case errors.Is(err, plugin.ErrNotInstalled):
					return fmt.Errorf("%w; install it there, then run %s", err, again)
				case errors.Is(err, plugin.ErrBroken), errors.Is(err, store.ErrUpdateConfig):
					return fmt.Errorf("%w; fix it, then run %s", err, again)
				}
				return err
			}
			res := map[string]string{"plugin": as[0], "project": project, "state": use + "d"}
			again := "unless the plugin is fixed first, the next call quarantines it again"
			if was != "" {
				res["was_quarantined"], res["note"] = was, again
			}
			a.emit(res, func(w io.Writer) {
				scope := ui.Dim(" for " + map[bool]string{true: "all projects", false: "project " + plugin.Strip(project)}[project == ""])
				if use == "disable" {
					fmt.Fprintf(w, "%s plugin %s%s\n", ui.Mark(ui.Unset, "disabled"), ui.Bold(n), scope)
					return
				}
				fmt.Fprintf(w, "%s plugin %s%s\n", ui.Mark(ui.OK, "enabled"), ui.Bold(n), scope)
				if was != "" {
					fmt.Fprintf(w, "%s\n", ui.Mark(ui.Warning, "it was quarantined: "+ui.Tilde(plugin.Strip(was))+"; "+again))
				}
				fmt.Fprintf(w, "%s\n", ui.Mark(ui.Info, "check it with munsu plugin doctor "+n))
			})
			return nil
		}}
		c.Flags().StringVar(&project, "project", "", "one project only")
		return c
	}
	return group("plugin", "Plugins",
		&cobra.Command{Use: "list", Short: "List plugins and their state", Args: args(0, 0), RunE: func(*cobra.Command, []string) error {
			l := a.e.Plugins.List()
			a.emit(l, func(w io.Writer) { fmt.Fprintln(w, a.pluginTable(l)) })
			return nil
		}},
		toggle("enable", "Enable a plugin and pin it", (*plugin.Host).Enable),
		toggle("disable", "Disable a plugin", (*plugin.Host).Disable),
		&cobra.Command{Use: "doctor [<name>]", Short: "Run the plugins' doctor hooks", Args: args(0, 1), RunE: func(_ *cobra.Command, as []string) error {
			return a.doctor(true, strings.Join(as, ""))
		}})
}

// pluginTable is each plugin's source, scope, state and commands; a quarantined plugin's cause
// and next step go in the footer, and so does the enable step of an installed user plugin.
func (a *app) pluginTable(l []plugin.Status) string {
	r := a.r()
	head := r.Header("plugin list", count(len(l), "plugin"))
	var rows [][]string
	var notes, steps []string
	for _, s := range l {
		n := plugin.Strip(s.Name)
		state := map[string]string{"enabled": ui.Mark(ui.OK, "enabled"), "disabled": ui.Mark(ui.Unset, "disabled"), "installed": ui.Mark(ui.Unset, "installed")}[s.State]
		scope := map[bool]string{true: "all projects", false: "project " + plugin.Strip(s.Project)}[s.Project == ""]
		if s.State == "installed" || s.State == "broken" {
			scope = "-"
		}
		switch {
		case s.State == "installed" && s.Source == "built-in":
		case s.State == "installed":
			notes = append(notes, n+": installed, not enabled")
			steps = append(steps, "munsu plugin enable "+n)
		case state == "":
			state = ui.Mark(ui.Failed, plugin.Strip(s.State))
			notes = append(notes, n+": "+ui.Tilde(plugin.Strip(s.Cause)))
			steps = append(steps, "fix "+n+", then run munsu plugin enable "+n)
		}
		cmds := "-"
		if len(s.Commands) > 0 {
			cmds = plugin.Strip(strings.Join(s.Commands, " "))
		}
		rows = append(rows, []string{ui.Bold(n), s.Source, scope, state, cmds})
	}
	return strings.Join([]string{head, "", r.Table([]string{"PLUGIN", "SOURCE", "SCOPE", "STATE", "COMMANDS"}, rows), r.Footer(notes, steps)}, "\n")
}
