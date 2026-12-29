package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/asset"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/minhtri2710/munsu/internal/worktree"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

func group(use, short, example string, cmds ...*cobra.Command) *cobra.Command {
	c := &cobra.Command{Use: use, Short: short, Example: example, GroupID: "admin"}
	c.AddCommand(cmds...)
	return c
}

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

func src(set bool) string { return ui.Src(sourceOf(set)) }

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

func (a *app) panel(title string, rows [][3]string, short *bool, k ...ui.Kind) ui.Cell {
	return func(w, h int) string { return a.r().Panel(title, kv(w-4, rows, short), w, h, k...) }
}

// source is where asset name of kind k loaded from; builtin is what its Load said.
func source(k asset.Kind, name string, builtin bool) string {
	if builtin {
		return asset.BuiltIn
	}
	if slices.Contains(k.Builtins(), name) {
		return "user, shadows built-in"
	}
	return "user"
}

func list[S ~string](s []S) string {
	t := make([]string, len(s))
	for i, v := range s {
		t[i] = string(v)
	}
	return esc.Strip(strings.Join(t, ", "))
}

// listed is the --json of a list command: each asset's name, source, and the error load gives
// it, if any, as "invalid".
func listed(k asset.Kind, names []string, load func(name string) (builtin bool, err error)) []map[string]string {
	out := make([]map[string]string, len(names))
	for i, n := range names {
		builtin, err := load(n)
		out[i] = map[string]string{"name": n, "source": source(k, n, builtin)}
		if err != nil {
			out[i]["invalid"] = err.Error()
		}
	}
	return out
}

func (a *app) layoutCmd() *cobra.Command {
	dir := func() string { return a.e.Home.Layouts() }
	var raw bool
	c := group("layout", "Layouts", `munsu layout list
munsu layout show squad
munsu layout new mine --from squad`,
		&cobra.Command{Use: "list", Short: "List layouts", Args: args(0, 0), Example: `munsu layout list`, RunE: func(*cobra.Command, []string) error {
			names, err := layout.Layouts.List(dir())
			if err != nil {
				return err
			}
			checked := make(map[string]checkedLayout, len(names))
			for _, n := range names {
				l, err := task.LoadChecked(a.e, n)
				checked[n] = checkedLayout{l, err}
			}
			a.emit(listed(layout.Layouts, names, func(n string) (bool, error) { return checked[n].builtin(), checked[n].err }), func(w io.Writer) { fmt.Fprintln(w, a.layoutTable(names, checked)) })
			return nil
		}},
		yamlFlag(&cobra.Command{Use: "show <name>", Short: "Show a layout", Long: "Show the layout <name>.", Args: args(1, 1), Example: `munsu layout show solo
munsu layout show squad --json`, RunE: func(_ *cobra.Command, as []string) error {
			l, err := layout.Load(as[0], dir())
			if errors.Is(err, layout.ErrNoLayout) {
				return err
			}
			if err != nil {
				if s := task.LayoutStep(err); s != "" {
					err = fmt.Errorf("%w; %s", err, s)
				}
				return err
			}
			from, errs := source(layout.Layouts, as[0], l.Builtin), a.layoutErrors(l)
			var v any = l
			if len(errs) > 0 && !raw {
				v = struct {
					*layout.Layout `yaml:",inline"`
					Errors         []string `yaml:"errors"`
				}{l, errs}
			}
			return a.show(v, raw, func(w io.Writer) {
				fmt.Fprintln(w, a.layoutView(esc.Strip(as[0]), from, l, errs))
			})
		}}, &raw))
	c.AddCommand(a.layoutWriteCmds()...)
	return c
}

// layoutErrors are the errors munsu check reports for layout l, none for a built-in; check
// validates one only when a file in the layouts dir, even a dangling link, shares its name.
func (a *app) layoutErrors(l *layout.Layout) []string {
	if l.Builtin {
		return []string{}
	}
	return task.LayoutErrors(a.e, l)
}

// checkedLayout is task.LoadChecked's result for one layout.
type checkedLayout struct {
	l   *layout.Layout
	err error
}

// builtin is a layout that loaded from the built-ins; one that failed was the user's.
func (c checkedLayout) builtin() bool { return c.l != nil && c.l.Builtin }

func (a *app) layoutTable(names []string, checked map[string]checkedLayout) string {
	r := a.r()
	var rows [][]string
	var notes []string
	for _, n := range names {
		src := source(layout.Layouts, n, checked[n].builtin())
		l, err := checked[n].l, checked[n].err
		if err != nil {
			rows = append(rows, []string{ui.Bold(esc.Strip(n)), src, ui.Mark(ui.Failed, "invalid"), "", ""})
			notes = append(notes, ui.Tilde(esc.Strip(err.Error())))
			continue
		}
		var hs []string
		writers, lead := 0, false
		for _, r := range l.Roles {
			for _, h := range r.Harness {
				if h := esc.Strip(h); !slices.Contains(hs, h) {
					hs = append(hs, h)
				}
			}
			lead = lead || len(r.Harness) == 0
			if r.Access == layout.AccessWrite {
				writers += r.Count
			}
		}
		slices.Sort(hs)
		if lead {
			hs = append(hs, ui.Dim("lead"))
		}
		rows = append(rows, []string{ui.Bold(esc.Strip(n)), src, strconv.Itoa(writers), strings.Join(hs, ", "),
			esc.Strip(strings.Join(slices.Sorted(maps.Keys(l.Roles)), ", "))})
	}
	head := r.Header("layout list", task.Count(len(names), "layout"))
	out := []string{head, "", r.Table([]string{"NAME", "SOURCE", "WRITERS", "HARNESSES", "ROLES"}, rows)}
	if len(notes) > 0 {
		out = append(out, r.Footer(notes, []string{"fix each invalid layout, then run munsu check"}))
	}
	return strings.Join(out, "\n")
}

func (a *app) layoutView(name, from string, l *layout.Layout, errs []string) string {
	r, short := a.r(), false
	sub := []string{"[" + from + "]"}
	if l.Standing {
		sub = append(sub, "standing, runs until munsu stop")
	}
	if l.Council {
		sub = append(sub, "council")
	}
	if l.ReviewOnDemand {
		sub = append(sub, "review on demand: munsu review opens each round")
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
		{"ACCESS", func(x layout.Role) string { return esc.Strip(string(x.Access)) }, nil},
		{"HAND-IN", func(x layout.Role) string { return yes(x.HandIn) }, func(x layout.Role) bool { return x.HandIn }},
		{"PROMPT", func(x layout.Role) string { return esc.Strip(x.Prompt) }, nil},
		{"MODEL", func(x layout.Role) string { return esc.Strip(x.Model) }, nil},
		{"EFFORT", func(x layout.Role) string { return esc.Strip(x.Effort) }, nil},
		{"ARGS", func(x layout.Role) string {
			args := esc.Strip(strings.Join(x.Args, " "))
			short = short || len(args) > 0 && cut(args, 24, false) != args
			return cut(args, 24, false)
		}, nil},
		{"WORKTREE", func(x layout.Role) string { return esc.Strip(x.Worktree) }, nil},
		{"REPORTS TO", func(x layout.Role) string { return esc.Strip(x.ReportsTo) }, nil},
		{"CAN SPAWN", func(x layout.Role) string { return list(x.CanSpawn) }, nil},
		{"CAN START", func(x layout.Role) string { return yes(x.CanStart) }, func(x layout.Role) bool { return x.CanStart }},
		{"CAN MANAGE", func(x layout.Role) string { return list(x.CanManage) }, nil},
		{"PROJECT CONFIG", func(x layout.Role) string { return yes(x.ProjectConfig) }, func(x layout.Role) bool { return x.ProjectConfig }},
		{"HEADLESS", func(x layout.Role) string { return yes(x.Headless) }, func(x layout.Role) bool { return x.Headless }},
	}
	heads := []string{"ROLE"}
	rows := make([][]string, len(names))
	for i, n := range names {
		rows[i] = []string{esc.Strip(n)}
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
		limits = append(limits, [3]string{"max depth", strconv.Itoa(l.MaxDepth()), src(l.Limits.MaxDepth != 0)})
	}
	if l.Limits.MaxRounds > 0 {
		limits = append(limits, [3]string{"max rounds", strconv.Itoa(l.Limits.MaxRounds), src(true)})
	}
	cells := []ui.Cell{a.panel("Limits", limits, &short), a.panel("Watch", [][3]string{
		{"silent after", ui.Dur(l.Watch.SilentAfter), src(l.Watch.SilentAfter != layout.DefaultSilentAfter)},
		{"review timeout", ui.Dur(l.Watch.ReviewTimeout), src(l.Watch.ReviewTimeout != layout.DefaultReviewTimeout)},
	}, &short)}
	if c := l.Children; c != nil {
		projects := list(c.Projects)
		if projects == "" {
			projects = "the parent's"
		}
		cells = append(cells, a.panel("Children", [][3]string{
			{"layouts", list(c.Layouts), ""},
			{"projects", projects, src(len(c.Projects) > 0)},
			{"max live", strconv.Itoa(l.ChildMax()), src(c.Max != 0)},
			{"max depth", strconv.Itoa(l.ChildDepth()), src(c.Depth != 0)},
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
	dir := func() string { return a.e.Home.Harnesses() }
	var raw bool
	passes := func(ad *harness.Adapter) ([]shownPass, []harness.FailedRow, error) {
		v, err := harness.LoadVerified(a.e.Home)
		if err != nil {
			return nil, nil, err
		}
		stale, err := task.PassStale(a.e, ad)
		if err != nil {
			return nil, nil, err
		}
		rows := []shownPass{}
		for _, r := range v.Rows {
			if r.Harness == ad.Name {
				rows = append(rows, shownPass{VerifiedRow: r, Stale: stale(r.Args)})
			}
		}
		return rows, slices.DeleteFunc(slices.Clone(v.Failed), func(f harness.FailedRow) bool { return f.Harness != ad.Name }), nil
	}
	c := group("harness", "Adapters and live passes", `munsu harness list
munsu harness verify claude --project app`,
		&cobra.Command{Use: "list", Short: "List adapters and their sources; the text view adds versions and live passes", Args: args(0, 0), Example: `munsu harness list`, RunE: func(*cobra.Command, []string) error {
			v, err := harness.LoadVerified(a.e.Home)
			if err != nil {
				return err
			}
			names, err := harness.Adapters.List(dir())
			if err != nil {
				return err
			}
			type loadedHarness struct {
				ad  *harness.Adapter
				err error
			}
			loaded := make(map[string]loadedHarness, len(names))
			for _, n := range names {
				ad, err := harness.Load(n, dir())
				loaded[n] = loadedHarness{ad, err}
			}
			needs, needErr := map[string][]task.Need{}, error(nil)
			for _, n := range names {
				if !a.tty || needErr != nil {
					break
				}
				if l := loaded[n]; l.err == nil {
					needs[n], needErr = task.Needs(a.e, l.ad)
				}
			}
			a.emit(listed(harness.Adapters, names, func(n string) (bool, error) {
				l := loaded[n]
				return l.err == nil && l.ad.Builtin, l.err
			}), func(w io.Writer) {
				vers, verErrs := make([]string, len(names)), make([]error, len(names))
				var wg sync.WaitGroup
				for i, n := range names {
					if l := loaded[n]; l.err == nil {
						wg.Go(func() { vers[i], verErrs[i] = l.ad.Version() })
					}
				}
				wg.Wait()
				// For the roles of a project that name no harness: met is whether one harness passed for
				// all of them, able the harnesses that could run them all, installed whether one is.
				met, able, installed := map[string]bool{}, map[string][]string{}, map[string]bool{}
				for i, n := range names {
					pass := map[string]bool{}
					for _, nd := range needs[n] {
						if nd.Named || !nd.Whole {
							continue
						}
						if !slices.Contains(able[nd.Project], n) {
							able[nd.Project] = append(able[nd.Project], n)
						}
						ok, _ := v.Pass(n, vers[i], nd.Key)
						was, seen := pass[nd.Project]
						pass[nd.Project] = ok && (was || !seen) && loaded[n].ad.TooOld(vers[i]) == nil
						installed[nd.Project] = installed[nd.Project] || !notInstalled(verErrs[i])
					}
					for p, ok := range pass {
						met[p] = met[p] || ok
					}
				}
				hs := make([]harnessRow, len(names))
				for i, n := range names {
					nds := slices.DeleteFunc(needs[n], func(nd task.Need) bool { return !nd.Named && (met[nd.Project] || !nd.Whole) })
					hs[i] = harnessLine(n, loaded[n].ad, loaded[n].err, vers[i], verErrs[i], v, nds)
				}
				for _, p := range slices.Sorted(maps.Keys(able)) {
					if h := &hs[len(hs)-1]; !installed[p] {
						h.notes = append(h.notes, fmt.Sprintf("project %s needs a harness that can run its roles, and none is installed", esc.Strip(p)))
						h.steps = append(h.steps, "install one of "+esc.Strip(strings.Join(able[p], ", "))+", then run munsu harness verify for it")
					}
				}
				fmt.Fprintln(w, a.harnessTable(hs, needErr))
			})
			return nil
		}},
		yamlFlag(&cobra.Command{Use: "show <name>", Short: "Show an adapter and its live passes", Long: "Show the adapter <name>, as munsu harness list names it, and its live passes.", Args: args(1, 1), Example: `munsu harness show claude`, RunE: func(_ *cobra.Command, as []string) error {
			ad, err := harness.Load(as[0], dir())
			if errors.Is(err, harness.ErrNoHarness) {
				return a.userAdapterAt(err)
			}
			if err != nil {
				return fmt.Errorf("%w; fix it, then run munsu check", err)
			}
			rows, failed, err := passes(ad)
			if err != nil {
				return err
			}
			out := map[string]any{"adapter": ad, "verified": rows}
			if len(failed) > 0 {
				out["failed"] = failed
			}
			return a.show(out, raw, func(w io.Writer) {
				fmt.Fprintln(w, a.harnessView(ad, source(harness.Adapters, as[0], ad.Builtin), rows, failed))
			})
		}}, &raw),
		a.capabilitiesCmd(),
		a.verifyCmd())
	c.Long = "Adapters and live passes; " + task.CommandRule + ". An adapter's env_pass copies variables from the pane server's env: a " + pane.Tmux + " seat server the watcher service started first has only the service's env, so its seats get none of them. " +
		"A seat reports its hook state by writing the one line " + harness.HookLine("<s>") + " to the file $" + harness.BusyEnv + ", <s> being busy, input (a turn waits on a person's dialog, flagged needs_input with no marker), idle, done (a turn ended) or failed (an API error ended it). As it writes done or failed it should also touch $" + harness.BusyEnv + ".end: without that, a restart in a turn tells the seat again of all the mail its last run read, not only of that turn's. " +
		"An adapter with needs_input markers should write a state other than input once its dialog closes; without that, the watcher clears the flag about " + harness.ScreenClear.String() + " after the dialog leaves the screen, as a slower fallback, and after an input line only once its empty composer shows."
	return c
}

type shownPass struct {
	harness.VerifiedRow `yaml:",inline"`
	Stale               string `yaml:",omitempty"`
}

type harnessRow struct {
	name, source, version, min string
	failed                     bool
	current, failedAt          map[string]bool
	none, stale                []string
	older                      int
	notes, steps               []string
}

func notInstalled(err error) bool {
	return errors.Is(err, proc.ErrNotFound) || errors.Is(err, fs.ErrNotExist)
}

func harnessLine(n string, ad *harness.Adapter, err error, ver string, verErr error, v *harness.Verified, needs []task.Need) harnessRow {
	h := harnessRow{name: esc.Strip(n), current: map[string]bool{}, failedAt: map[string]bool{}}
	h.source = source(harness.Adapters, n, err == nil && ad.Builtin)
	if err != nil {
		h.version, h.failed = "invalid", true
		h.notes, h.steps = []string{esc.Strip(err.Error())}, []string{"fix " + h.name + "'s adapter file, then run munsu check"}
		return h
	}
	h.min = esc.Strip(ad.MinVersion)
	h.version, err = ver, verErr
	var pe *fs.PathError
	switch {
	case notInstalled(err):
		h.version, h.failed = "not installed", true
		if i := slices.IndexFunc(needs, func(nd task.Need) bool { return nd.Named }); i >= 0 {
			h.notes = append(h.notes, fmt.Sprintf("%s: project %s needs it, and it is not installed", h.name, esc.Strip(needs[i].Project)))
			h.steps = append(h.steps, "install "+esc.Strip(ad.VersionCmd[0]))
		}
	case errors.As(err, &pe):
		h.version, h.failed = "no version", true
		h.notes = append(h.notes, esc.Strip(strings.Join(ad.VersionCmd, " ")+": "+pe.Err.Error()))
	case err != nil:
		h.version, h.failed = "no version", true
		h.notes = append(h.notes, esc.Strip(err.Error()))
	}
	for _, r := range v.Rows {
		switch {
		case r.Harness != n:
		case r.Version == ver:
			h.current[r.Key().Mode()] = true
		default:
			h.older++
		}
	}
	for _, nd := range needs {
		if ver == "" {
			break
		}
		warn, fail := ad.Check(v, ver, nd.Key, task.VerifyCmd(n, "", nd.Project, nd.Headless))
		col := nd.Mode()
		if ok, other := v.Pass(n, ver, nd.Key); !ok && !slices.Contains(h.none, col) && !slices.Contains(h.stale, col) {
			if other {
				h.stale = append(h.stale, col)
			} else {
				h.none = append(h.none, col)
			}
		}
		p := cmp.Or(fail, warn)
		if p == nil {
			continue
		}
		note, step := fmt.Sprintf("project %s needs %s: %s", esc.Strip(nd.Project), esc.Strip(nd.Provider), esc.Strip(p.Note)), esc.Strip(p.Step)
		if !slices.Contains(h.notes, note) {
			h.notes = append(h.notes, note)
		}
		if step != "" && !slices.Contains(h.steps, step) {
			h.steps = append(h.steps, step)
		}
	}
	for _, f := range v.Failed {
		if f.Harness != n {
			continue
		}
		h.failedAt[f.Key().Mode()] = true
		// A failure with no live pass is already in the note of the project that needs it.
		line, need := esc.Strip(f.Line()), " needs "+esc.Strip(f.Provider)+": "
		if !slices.ContainsFunc(h.notes, func(s string) bool { return strings.Contains(s, need) && strings.Contains(s, line) }) {
			h.notes = append(h.notes, esc.Strip(fmt.Sprintf("%s %s %s: %s", h.name, f.Version, f.Provider, line)))
		}
	}
	return h
}

func (a *app) harnessTable(hs []harnessRow, needErr error) string {
	r := a.r()
	providers := []string{worktree.Direct, worktree.Clone, worktree.GitWorktree}
	var extra, notes, steps []string
	installed, missing := 0, 0
	for _, h := range hs {
		for p := range h.current {
			extra = append(extra, p)
		}
		for p := range h.failedAt {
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
		notes = append(notes, esc.Strip(needErr.Error()))
	}
	heads := []string{"HARNESS", "VERSION", "MIN"}
	for _, p := range providers {
		heads = append(heads, strings.ToUpper(esc.Strip(p)))
	}
	heads = append(heads, "OLDER")
	var rows [][]string
	for _, h := range hs {
		row := []string{ui.Bold(h.name), h.version, h.min}
		if h.source != asset.BuiltIn {
			row[0] += " " + ui.Dim("("+h.source+")")
		}
		if h.failed {
			row[1] = ui.Mark(ui.Failed, h.version)
		}
		for _, p := range providers {
			switch {
			case h.failedAt[p] && !h.current[p]:
				row = append(row, ui.Mark(ui.Failed, "failed"))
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

func (a *app) harnessView(ad *harness.Adapter, from string, passes []shownPass, failed []harness.FailedRow) string {
	r, short, name := a.r(), false, esc.Strip(ad.Name)
	argv := func(s []string) string { return esc.Strip(strings.Join(s, " ")) }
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
		return esc.Strip(strings.Join(q, " "))
	}
	keys := func(m map[string]string) string { return esc.Strip(strings.Join(slices.Sorted(maps.Keys(m)), ", ")) }
	some := func(rows ...[3]string) [][3]string {
		return slices.DeleteFunc(rows, func(r [3]string) bool { return r[1] == "" })
	}
	cells := []ui.Cell{a.panel("Adapter", some(
		[3]string{"version cmd", argv(ad.VersionCmd), ""},
		[3]string{"min version", esc.Strip(ad.MinVersion), ""},
		[3]string{"command", argv(ad.Command), ""},
		[3]string{"session new", argv(ad.SessionNew), ""},
		[3]string{"session resume", argv(ad.SessionResume), ""},
		[3]string{"session fork", argv(ad.SessionFork), ""},
		[3]string{"session rewind", argv(ad.SessionRewind), ""},
		[3]string{"session dir", esc.Strip(ad.SessionDir), ""},
		[3]string{"approval", argv(ad.Approval), ""},
		[3]string{"deny tools", argv(ad.DenyTools), ""},
		[3]string{"args", argv(ad.Args), ""},
		[3]string{"model", argv(ad.Model), ""},
		[3]string{"effort", argv(ad.Effort), ""},
		[3]string{"prompt arg", argv(ad.PromptArg), ""},
		[3]string{"env", keys(ad.EnvVars), ""},
		[3]string{"env pass", argv(ad.EnvPass), ""},
		[3]string{"ready", quoted(ad.ReadyMarkers), ""},
		[3]string{"composer", esc.Strip(ad.Composer.Border), ""},
		[3]string{"herdr empty", quoted(ad.Composer.HerdrEmpty), ""},
		[3]string{"busy", quoted(ad.Composer.Busy), ""},
		[3]string{"quiet ignore", quoted(ad.QuietIgnore), ""},
	), &short)}
	if iso := some([3]string{"argv", argv(ad.Isolate.Argv), ""}, [3]string{"plant", esc.Strip(ad.Isolate.Plant), ""},
		[3]string{"env", keys(ad.Isolate.Env), ""}); len(iso) > 0 {
		cells = append(cells, a.panel("Isolate", iso, &short))
	}
	if len(ad.Markers) > 0 {
		var att [][3]string
		for _, k := range slices.Sorted(maps.Keys(ad.Markers)) {
			att = append(att, [3]string{esc.Strip(k), quoted(ad.Markers[k]), ""})
		}
		cells = append(cells, a.panel("Attention", att, &short))
	}
	out := []string{r.Header("harness "+name, "["+from+"]"), "", r.Grid(cells...), ui.Bold(" Live passes")}
	var notes, steps []string
	if short {
		steps = append(steps, "munsu harness show "+name+" --yaml")
	}
	for _, f := range failed {
		notes = append(notes, esc.Strip(fmt.Sprintf("%s %s: %s", f.Version, f.Provider, f.Line())))
	}
	if len(passes) == 0 {
		out = append(out, " "+ui.Mark(ui.Unset, "none"))
		steps = append(steps, esc.Strip(task.VerifyStep(a.e, ad)))
	} else {
		rows := make([][]string, len(passes))
		for i, p := range passes {
			rows[i] = []string{esc.Strip(p.Version), esc.Strip(p.Key().Mode()), esc.Strip(p.Date), ui.Mark(ui.OK, "live")}
			if p.Stale != "" {
				rows[i][3] = ui.Mark(ui.Warning, "stale")
				notes = append(notes, esc.Strip(fmt.Sprintf("%s %s is stale: %s", p.Version, p.Provider, p.Stale)))
			}
		}
		out = append(out, r.Table([]string{"VERSION", "PROVIDER", "DATE", "STATE"}, rows))
		if len(notes) > 0 {
			steps = append(steps, esc.Strip(task.VerifyStep(a.e, ad)))
		}
	}
	if len(notes)+len(steps) > 0 {
		out = append(out, r.Footer(notes, steps))
	}
	return strings.Join(out, "\n")
}

func (a *app) userAdapterAt(err error) error {
	return fmt.Errorf("%w, or add one as %s", err, ui.Tilde(a.e.Home.Harnesses("<name>.yaml")))
}

func (a *app) verifyCmd() *cobra.Command {
	var project, ly, profile string
	var headless bool
	c := &cobra.Command{Use: "verify <name>", Short: "Run an adapter's live pass", Long: "Run the live pass of adapter <name>. A ring " + pane.Tmux + " holds while someone types in the seat's pane is tried again for up to 3m; held past that, the pass fails saying someone was typing. " +
		"With --headless it passes the headless mode instead, which a role with headless: true needs: each such role runs one turn with no pane, as the watcher runs it; a read role's reply must open with PASS, and a hand-in writer must commit in its own tree and hand that commit in with munsu done. A pass of one mode, or of a reader, never counts for another.",
		Args: args(1, 1), Example: "munsu harness verify claude --project app\nmunsu harness verify pi --project app --layout squad\nmunsu harness verify claude --project app --headless\nmunsu harness verify claude --project app --layout solo --profile fast", RunE: func(cmd *cobra.Command, as []string) error {
			if err := a.leadOnly("verify a harness"); err != nil {
				return err
			}
			if project == "" {
				var err error
				if project, _, _, err = a.repoProject(cmd.Context()); err != nil {
					return err
				}
			}
			var ps []task.Pass
			err := a.spin("munsu harness verify "+as[0]+": spawning seats and running the live checks", func() (err error) {
				ps, err = task.Verify(cmd.Context(), a.e, project, ly, profile, as[0], headless)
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
					fmt.Fprintf(w, "%s %s %s %s\n", ui.Bold(p.Harness), p.Version, p.Key().Mode(), ui.Dim(p.Seat))
					if u := p.Usage; u != nil {
						fmt.Fprintf(w, "  usage %s\n", spentLine(*u))
					}
					for _, c := range p.Checks {
						mark := ui.Good("pass")
						if !c.OK {
							mark = ui.Bad("fail") + " " + esc.Strip(c.Why)
						}
						fmt.Fprintf(w, "  %s %s\n", c.Name, mark)
					}
				}
			})
			return err
		}}
	c.Flags().StringVar(&project, "project", "", "project name from config.yaml")
	c.Flags().StringVar(&ly, "layout", "", "layout name (default: the project's)")
	c.Flags().StringVar(&profile, "profile", "", "pass the layout's write roles as this profile of config.yaml, for steps that name it")
	c.Flags().BoolVar(&headless, "headless", false, "pass the headless mode of the layout's headless roles")
	return c
}

// spentLine is what a headless pass's run reported spending, a part it did not report whole as
// at least that.
func spentLine(u harness.Usage) string {
	tokens, cost := fmt.Sprintf("%d input and %d output tokens", u.InputTokens, u.OutputTokens), fmt.Sprintf("$%.4f", u.CostUSD)
	if !u.Tokens {
		tokens = "at least " + tokens + " (not all reported)"
	}
	if !u.Cost {
		cost = "at least " + cost + " (not all reported)"
	}
	return tokens + ", " + cost
}

func (a *app) pluginCmd() *cobra.Command {
	var project string
	toggle := func(use, short, example string, f func(p *plugin.Host, name, project string) error) *cobra.Command {
		c := &cobra.Command{Use: use + " <name>", Short: short, Example: example, Args: args(1, 1), RunE: func(_ *cobra.Command, as []string) error {
			if err := a.leadOnly(use + " a plugin"); err != nil {
				return err
			}
			n := esc.Strip(as[0])
			var was string
			if use == "enable" {
				was = a.e.Plugins.Unfixed(as[0])
			}
			if err := f(a.e.Plugins, as[0], project); err != nil {
				again := "munsu plugin " + use + " " + n + map[bool]string{true: " --project " + esc.Strip(project)}[project != ""]
				switch {
				case errors.Is(err, store.ErrNextStep):
				case errors.Is(err, plugin.ErrNotInstalled):
					return fmt.Errorf("%w; install it there, then run %s", err, again)
				case errors.Is(err, plugin.ErrBroken), errors.Is(err, config.ErrUpdate):
					return fmt.Errorf("%w; fix it, then run %s", err, again)
				}
				return err
			}
			state := map[bool]plugin.State{true: plugin.Enabled, false: plugin.Disabled}[use == "enable"]
			res := map[string]string{"plugin": as[0], "project": project, "state": string(state)}
			again := "unless the plugin is fixed first, the next call quarantines it again"
			if was != "" {
				res["was_quarantined"], res["note"] = was, again
			}
			a.emit(res, func(w io.Writer) {
				scope := ui.Dim(" for " + map[bool]string{true: "all projects", false: "project " + esc.Strip(project)}[project == ""])
				fmt.Fprintf(w, "%s plugin %s%s\n", ui.Mark(snapshot.PluginKind(state), string(state)), ui.Bold(n), scope)
				if state == plugin.Disabled {
					return
				}
				if was != "" {
					fmt.Fprintf(w, "%s\n", ui.Mark(ui.Warning, "it was quarantined: "+ui.Tilde(esc.Strip(was))+"; "+again))
				}
				fmt.Fprintf(w, "%s\n", ui.Mark(ui.Info, "check it with munsu plugin doctor "+n))
			})
			return nil
		}}
		c.Flags().StringVar(&project, "project", "", "one project only")
		return c
	}
	disable := toggle("disable", "Disable a plugin", `munsu plugin disable notify --project app`, (*plugin.Host).Disable)
	disable.Long = "Disable the plugin <name>. A pending apply of a disabled plugin still runs its hook: fix what it names and run munsu stop again."
	enable := toggle("enable", "Enable a plugin and pin it", `munsu plugin enable notify
munsu plugin enable notify --project app`, func(p *plugin.Host, name, project string) error { return p.Enable(name, project, a.core) })
	enable.Long = "Enable the plugin <name> and pin it."
	return group("plugin", "Plugins", pluginExampleSentinel,
		&cobra.Command{Use: "list", Short: "List plugins and their state", Args: args(0, 0), Example: `munsu plugin list`, RunE: func(*cobra.Command, []string) error {
			l, err := a.e.Plugins.List()
			if err != nil {
				return fmt.Errorf("%w; make %s a readable dir, then run munsu plugin list", err, a.e.Home.Plugins())
			}
			a.emit(l, func(w io.Writer) { fmt.Fprintln(w, a.pluginTable(l)) })
			return nil
		}},
		enable,
		disable,
		&cobra.Command{Use: "doctor [<name>]", Short: "Run the plugins' doctor hooks", Long: "Run the plugins' doctor hooks, or with <name> that plugin's alone.", Args: args(0, 1), Example: `munsu plugin doctor
munsu plugin doctor notify`, RunE: func(cmd *cobra.Command, as []string) error {
			return a.doctor(cmd.Context(), true, strings.Join(as, ""))
		}})
}

func (a *app) pluginTable(l []plugin.Status) string {
	r := a.r()
	head := r.Header("plugin list", task.Count(len(l), "plugin"))
	var rows [][]string
	var notes, steps []string
	for _, s := range l {
		n := esc.Strip(s.Name)
		k := snapshot.PluginKind(s.State)
		state := ui.Mark(k, esc.Strip(string(s.State)))
		scope := map[bool]string{true: "all projects", false: "project " + esc.Strip(s.Project)}[s.Project == ""]
		if s.State == plugin.Installed || s.State == plugin.Broken {
			scope = "-"
		}
		switch {
		case s.State == plugin.Installed && s.Source == asset.BuiltIn:
		case s.State == plugin.Installed:
			notes = append(notes, n+": installed, not enabled")
			steps = append(steps, "munsu plugin enable "+n)
		case k == ui.Failed:
			notes = append(notes, n+": "+ui.Tilde(esc.Strip(s.Cause)))
			steps = append(steps, plugin.EnableStep(n))
		}
		cmds := "-"
		if len(s.Commands) > 0 {
			cmds = esc.Strip(strings.Join(s.Commands, " "))
		}
		rows = append(rows, []string{ui.Bold(n), s.Source, scope, state, cmds})
	}
	return strings.Join([]string{head, "", r.Table([]string{"PLUGIN", "SOURCE", "SCOPE", "STATE", "COMMANDS"}, rows), r.Footer(notes, steps)}, "\n")
}
