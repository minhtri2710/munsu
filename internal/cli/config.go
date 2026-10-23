package cli

import (
	"bytes"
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
	"strings"
	"sync"

	"charm.land/huh/v2"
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

func (a *app) configCmd() *cobra.Command {
	var raw bool
	show := yamlFlag(&cobra.Command{Use: "show", Short: "Print config.yaml as munsu reads it", Args: args(0, 0),
		RunE: func(*cobra.Command, []string) error { return a.configShow(raw) }}, &raw)
	var project string
	var editor bool
	edit := &cobra.Command{Use: "edit", Short: "Edit the defaults or one project's keys in a form, or the whole file in $EDITOR",
		Args: args(0, 0),
		// --editor can fix a config.yaml that does not parse, so it opens the home without it.
		PersistentPreRunE: func(*cobra.Command, []string) error {
			if !editor {
				return a.open()
			}
			h, err := store.Open()
			a.e = task.Env{Home: h}
			return cmp.Or(err, os.Setenv("PATH", store.FilteredPATH(os.Getenv("PATH"), a.e.Roots())))
		},
		RunE: func(*cobra.Command, []string) error {
			if editor {
				return a.configEditor(project)
			}
			return a.configForm(project)
		}}
	edit.Flags().StringVar(&project, "project", "", "project to edit (default: ask, or the defaults)")
	edit.Flags().BoolVar(&editor, "editor", false, "edit the whole file in $VISUAL or $EDITOR")
	return group("config", "Show or edit config.yaml", show, edit)
}

func (a *app) configShow(raw bool) error {
	data, err := yaml.Marshal(a.e.Config)
	if err != nil {
		return err
	}
	if raw {
		_, err := a.out.Write(data)
		return err
	}
	var v map[string]any
	if err := yaml.Unmarshal(data, &v); err != nil {
		return err
	}
	path := a.e.Home.Path("config.yaml")
	a.emit(map[string]any{"path": path, "config": v}, func(w io.Writer) { fmt.Fprintln(w, a.configView(path)) })
	return nil
}

// configView is the defaults and each project's effective values, each marked set or default,
// then the projects whose writers cannot start.
func (a *app) configView(path string) string {
	r, c := a.r(), a.e.Config
	unset := ui.Mark(ui.Warning, "unset")
	or := func(v, d string) (string, bool) {
		switch {
		case v != "":
			return plugin.Strip(v), true
		case d != "":
			return plugin.Strip(d), false
		}
		return unset, false
	}
	row := func(k, v string, set bool) [3]string {
		if v == unset {
			return [3]string{k, v, ""}
		}
		return [3]string{k, v, src(set)}
	}
	list := func(s []string) string { return plugin.Strip(strings.Join(s, ", ")) }
	host, hset := or(c.Defaults.Host, "")
	wt, wset := or(c.Defaults.Worktree, "direct")
	ly, lset := or(c.Defaults.Layout, "")
	defs := [][3]string{row("host", host, hset), row("worktree", wt, wset), row("layout", ly, lset)}
	for _, k := range slices.Sorted(maps.Keys(c.Labels)) {
		defs = append(defs, row(plugin.Strip(k)+" label", plugin.Strip(c.Labels[k]), true))
	}
	defs = append(defs, row("max tasks", fmt.Sprint(c.MaxTasks), c.MaxTasks != 16))
	if c.MaxLoad == 0 {
		defs = append(defs, row("max load", "no limit", false))
	} else {
		defs = append(defs, row("max load", fmt.Sprintf("%g per CPU", c.MaxLoad), true))
	}
	if len(c.Plugins.Enabled) > 0 {
		defs = append(defs, row("plugins", list(c.Plugins.Enabled), true))
	}
	if len(c.Plugins.Disabled) > 0 {
		defs = append(defs, row("disabled", list(c.Plugins.Disabled), true))
	}
	for _, p := range c.Prompts {
		defs = append(defs, row("prompt "+plugin.Strip(p.File), list(p.Roles), true))
	}
	roles := func(rs map[string]store.Role) (rows [][3]string) {
		for _, n := range slices.Sorted(maps.Keys(rs)) {
			r, v := rs[n], []string{list(rs[n].Harness)}
			if r.Model != "" {
				v = append(v, "model "+plugin.Strip(r.Model))
			}
			if r.Effort != "" {
				v = append(v, "effort "+plugin.Strip(r.Effort))
			}
			rows = append(rows, row("role "+plugin.Strip(n), strings.Join(slices.DeleteFunc(v, func(s string) bool { return s == "" }), " · "), true))
		}
		return rows
	}
	defs = append(defs, roles(c.Defaults.Roles)...)
	short := false
	cells := []ui.Cell{a.panel("Defaults", defs, &short)}
	var blocked []string
	for _, name := range slices.Sorted(maps.Keys(c.Projects)) {
		pc, n := c.Projects[name], plugin.Strip(name)
		host, hset := or(pc.Host, c.Defaults.Host)
		wt, wset := or(pc.Worktree, cmp.Or(c.Defaults.Worktree, "direct"))
		ly, lset := or(pc.Layout, c.Defaults.Layout)
		rows := [][3]string{row("host", host, hset), row("worktree", wt, wset), row("layout", ly, lset)}
		if pc.Base != "" {
			rows = append(rows, row("base", plugin.Strip(pc.Base), true))
		}
		active := a.e.Plugins.Active(name)
		iso, levels := a.e.Plugins.Isolation(active)
		off, _ := a.e.Plugins.Isolation(slices.Concat(c.Plugins.Disabled, pc.DisabledPlugins))
		fence := plugin.Strip(pc.Fence)
		if fence == "" {
			fence = "on"
			if len(levels) > 0 {
				fence = plugin.Strip(levels[len(levels)-1])
			}
		}
		if iso == "" && pc.Fence != "off" && off == "" {
			blocked = append(blocked, n)
			fence = ui.Warn(fence)
		}
		rows = append(rows, row("fence", fence, pc.Fence != ""))
		if len(pc.FenceRoles) > 0 {
			var fr []string
			for _, k := range slices.Sorted(maps.Keys(pc.FenceRoles)) {
				fr = append(fr, plugin.Strip(k+": "+pc.FenceRoles[k]))
			}
			rows = append(rows, row("fence roles", strings.Join(fr, ", "), true))
		}
		rows = append(rows, roles(pc.Roles)...)
		if len(pc.CacheEnv) > 0 {
			rows = append(rows, row("cache env", list(pc.CacheEnv), true))
		}
		on := ui.Mark(ui.Unset, "none")
		if len(active) > 0 {
			on = list(active)
		}
		rows = append(rows, [3]string{"plugins", on, ""})
		if len(pc.DisabledPlugins) > 0 {
			rows = append(rows, row("disabled", list(pc.DisabledPlugins), true))
		}
		if len(pc.PluginKeys) > 0 {
			rows = append(rows, row("plugin keys", list(slices.Sorted(maps.Keys(pc.PluginKeys))), true))
		}
		title := "project " + n
		cells = append(cells, func(w, h int) string {
			p := ui.Tilde(plugin.Strip(pc.Path))
			c := cut(p, w-lipgloss.Width(title)-10, true)
			short = short || c != p
			return r.Panel(title+"  "+ui.Dim(c), kv(w-4, rows, &short), w, h)
		})
	}
	grid := r.Grid(cells...)
	var notes, steps []string
	if short {
		steps = append(steps, "munsu config show --yaml")
	}
	if len(blocked) > 0 {
		notes = []string{strings.Join(blocked, ", ") + ": fence is on and no isolation plugin is active, so writers cannot start"}
		p := blocked[0]
		if len(blocked) > 1 {
			p = "<name>"
		}
		steps = append(steps, "set fence: off with munsu config edit --project "+p+", or enable an isolation plugin")
	}
	return strings.Join([]string{r.Header("config", cut(ui.Tilde(path), r.W-24, true)), "", grid, r.Footer(notes, steps)}, "\n")
}

// configForm asks the settings form for the defaults or one project, then re-reads
// config.yaml, applies the keys the form changed and writes it only if munsu check passes on
// the result.
func (a *app) configForm(project string) error {
	if !a.prompt {
		return errors.New("munsu config edit asks in a form on a terminal; run it in one, or run munsu config edit --editor")
	}
	c := a.e.Config
	if err := c.HasProject(project); err != nil {
		return err
	}
	if project == "" && len(c.Projects) > 0 {
		opts := []huh.Option[string]{huh.NewOption("defaults", "")}
		for _, n := range slices.Sorted(maps.Keys(c.Projects)) {
			opts = append(opts, huh.NewOption("project "+n, n))
		}
		if err := a.form(huh.NewSelect[string]().Title("Edit").Options(opts...).Value(&project)); err != nil {
			return err
		}
	}
	// keys are the host, provider, layout and, for a project, fence the form asks.
	get := func(c *store.Config) [4]string {
		if project == "" {
			return [4]string{c.Defaults.Host, c.Defaults.Worktree, c.Defaults.Layout}
		}
		pc := c.Projects[project]
		return [4]string{pc.Host, pc.Worktree, pc.Layout, pc.Fence}
	}
	set := func(c *store.Config, k [4]string) {
		if project == "" {
			c.Defaults.Host, c.Defaults.Worktree, c.Defaults.Layout = k[0], k[1], k[2]
			return
		}
		pc := c.Projects[project]
		pc.Host, pc.Worktree, pc.Layout, pc.Fence = k[0], k[1], k[2], k[3]
		c.Projects[project] = pc
	}
	was := get(c)
	v := was
	var plugins []string
	s := settings{host: &v[0], worktree: &v[1], layout: &v[2], plugins: &plugins, offer: a.offer(project)}
	if project != "" {
		_, s.levels = a.e.Plugins.Isolation(a.e.Plugins.Active(project))
		s.fence, s.inherit = &v[3], &c.Defaults
	}
	if err := a.settingsForm(s); err != nil {
		return err
	}
	roles := func(c *store.Config) map[string]store.Role {
		if project == "" {
			return c.Defaults.Roles
		}
		return c.Projects[project].Roles
	}
	role, entry, err := a.roleForm(roles(c))
	if err != nil {
		return err
	}
	if v == was && len(plugins) == 0 && role == "" {
		a.edited(false)
		return nil
	}
	// The watcher may have written config.yaml during the form, such as a quarantine.
	changed, err := store.UpdateConfig(a.e.Home, func(c *store.Config) error {
		if err := c.HasProject(project); err != nil {
			return err
		}
		k := get(c)
		for i := range k {
			if v[i] != was[i] {
				k[i] = v[i]
			}
		}
		if k == get(c) && role == "" {
			return nil
		}
		set(c, k)
		if role != "" {
			rs := maps.Clone(roles(c))
			delete(rs, role)
			if entry.Harness != nil || entry.Model != "" || entry.Effort != "" {
				if rs == nil {
					rs = map[string]store.Role{}
				}
				rs[role] = entry
			}
			if len(rs) == 0 {
				rs = nil
			}
			if project == "" {
				c.Defaults.Roles = rs
			} else {
				pc := c.Projects[project]
				pc.Roles = rs
				c.Projects[project] = pc
			}
		}
		after, err := yaml.Marshal(c)
		if err != nil {
			return err
		}
		return a.passesCheck(a.e.Home.Path("config.yaml"), a.checkConfig, after, "fix them, then run munsu config edit again")
	})
	if errors.Is(err, store.ErrUpdateConfig) && !errors.Is(err, store.ErrNextStep) {
		err = fmt.Errorf("%w; config.yaml is unchanged; fix that, then run munsu config edit again", err)
	}
	if err != nil {
		return err
	}
	for _, p := range plugins {
		if err := a.e.Plugins.Enable(p, project); errors.Is(err, store.ErrNextStep) {
			return err
		} else if err != nil {
			return fmt.Errorf("%w; fix it, then run munsu plugin enable %s%s", err, p, map[bool]string{true: " --project " + project}[project != ""])
		}
	}
	a.edited(changed || len(plugins) > 0)
	return nil
}

// configEditor opens config.yaml in the Human's editor through editFile. A config that does not
// parse skips the --project check.
func (a *app) configEditor(project string) error {
	argv, err := editorArgv("munsu config edit")
	if err != nil {
		return err
	}
	path := a.e.Home.Path("config.yaml")
	before, err := readFile(path)
	if err != nil {
		return fmt.Errorf("%w; make it a readable file, then run munsu config edit --editor", err)
	}
	if c, err := store.ParseConfig(a.e.Home, before); err == nil {
		if err := c.HasProject(project); err != nil {
			return err
		}
	}
	changed, err := a.editFile(argv, path, before, before, a.checkConfig, "munsu config edit --editor")
	if err != nil {
		return err
	}
	a.edited(changed)
	return nil
}

func (a *app) checkConfig(data []byte) (errs, warns []string) {
	return task.CheckConfig(a.e.Home, data)
}

// editorArgv is $VISUAL or $EDITOR split into words; form is the command that asks instead.
func editorArgv(form string) ([]string, error) {
	argv := strings.Fields(cmp.Or(os.Getenv("VISUAL"), os.Getenv("EDITOR")))
	if len(argv) == 0 {
		return nil, fmt.Errorf("--editor opens $VISUAL or $EDITOR and neither is set; set one, or run %s", form)
	}
	return argv, nil
}

// editFile opens a temp copy of start in editor argv and writes the edit to path only if check
// passes on it and path still holds disk; a refused edit stays in the copy. again is the
// command that runs this edit again.
func (a *app) editFile(argv []string, path string, disk, start []byte, check func([]byte) (errs, warns []string), again string) (bool, error) {
	file := filepath.Base(path)
	f, err := os.CreateTemp("", "munsu-"+strings.TrimSuffix(file, ".yaml")+"-*.yaml")
	if err == nil {
		_, err = f.Write(start)
		if err = cmp.Or(err, f.Close()); err != nil {
			os.Remove(f.Name())
		}
	}
	if err != nil {
		return false, fmt.Errorf("copy %s for the editor: %w; %s is unchanged; set TMPDIR to a writable dir, then run %s", file, err, file, again)
	}
	cmd := exec.Command(argv[0], append(argv[1:], f.Name())...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = a.in, a.out, a.err
	if !a.tty {
		cmd.Stdout = a.err
	}
	if err := cmd.Run(); err != nil {
		os.Remove(f.Name())
		if errors.Is(err, exec.ErrNotFound) {
			return false, fmt.Errorf("editor %s is not installed; set $VISUAL or $EDITOR to one that is, then run %s", argv[0], again)
		}
		return false, fmt.Errorf("editor %s: %w; %s is unchanged, run %s again", argv[0], err, file, again)
	}
	after, err := os.ReadFile(f.Name())
	if err != nil {
		return false, fmt.Errorf("read the edit back: %w; %s is unchanged, run %s again", err, file, again)
	}
	changed := !bytes.Equal(start, after)
	if changed {
		if err := a.passesCheck(path, check, after, "your edit is kept in "+f.Name()+"; fix it there, copy it over "+file+" and run munsu check"); err != nil {
			return false, err
		}
		if same, err := writeIfSame(a.e.Home, path, disk, after); err != nil {
			return false, fmt.Errorf("%w; %s is unchanged and your edit is kept in %s; fix that, copy it over %s and run munsu check", err, file, f.Name(), file)
		} else if !same {
			return false, fmt.Errorf("%s not written; it changed while you edited, and your edit is kept in %s; run %s again and redo it there", file, f.Name(), again)
		}
	}
	os.Remove(f.Name())
	return changed, nil
}

// writeIfSame writes after to path under store.LockConfig only if path still holds before, nil
// for no file, and reports whether it did.
func writeIfSame(h store.Home, path string, before, after []byte) (bool, error) {
	l, err := store.LockConfig(h)
	if err != nil {
		return false, err
	}
	defer l.Unlock()
	now, err := readFile(path)
	if err != nil || !bytes.Equal(now, before) {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	return true, store.WriteFile(path, after, 0o600)
}

// readFile is path's bytes, nil when it does not exist.
func readFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// passesCheck refuses data as path when check, munsu check with data in its place, reports an
// error munsu check does not report with the current file.
func (a *app) passesCheck(path string, check func([]byte) (errs, warns []string), data []byte, next string) error {
	old, _ := task.CheckFiles(a.e.Home)
	errs, _ := check(data)
	errs = slices.DeleteFunc(errs, func(e string) bool { return slices.Contains(old, e) })
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("%s not written; munsu check would report new errors:\n%s\n%s", filepath.Base(path), strings.Join(errs, "\n"), next)
}

func (a *app) edited(changed bool) {
	path := a.e.Home.Path("config.yaml")
	a.emit(map[string]any{"config": path, "changed": changed}, func(w io.Writer) {
		if changed {
			fmt.Fprintf(w, "%s %s\n", ui.Good("wrote"), path)
		} else {
			fmt.Fprintln(w, ui.Dim("nothing changed"))
		}
	})
}

// settings is what init and config edit ask; a nil field is not asked.
type settings struct {
	name, host, worktree, layout, fence *string
	plugins                             *[]string
	// offer is the plugins to offer for enabling, levels the isolation plugin's fence levels.
	offer, levels []string
	// inherit is set for a project: each key then offers "", which takes the default.
	inherit *store.Defaults
}

func (a *app) settingsForm(s settings) error {
	var fs []huh.Field
	sel := func(title string, v *string, unset string, opts ...string) {
		if v == nil {
			return
		}
		var head []huh.Option[string]
		if s.inherit != nil {
			head = append(head, huh.NewOption(unset, ""))
		}
		if *v != "" && !slices.Contains(opts, *v) {
			opts = append(opts, *v)
		}
		fs = append(fs, huh.NewSelect[string]().Title(title).Options(append(head, huh.NewOptions(opts...)...)...).Value(v))
	}
	d := cmp.Or(s.inherit, &store.Defaults{})
	if s.name != nil {
		fs = append(fs, huh.NewInput().Title("Project name").Value(s.name))
	}
	sel("Pane host", s.host, "default ("+cmp.Or(d.Host, "unset")+")", "herdr", "tmux")
	sel("Worktree provider", s.worktree, "default ("+cmp.Or(d.Worktree, "direct")+")", "direct", "git-worktree", "clone")
	sel("Layout", s.layout, "default ("+cmp.Or(d.Layout, "solo")+")", layout.List(a.e.Home.Path("layouts"))...)
	sel("Fence", s.fence, "none", append([]string{"off"}, s.levels...)...)
	if s.plugins != nil && len(s.offer) > 0 {
		// huh v2.0.3 sizes an unset height to the options less the title, hiding the last one.
		fs = append(fs, huh.NewMultiSelect[string]().Title("Enable plugins").Options(huh.NewOptions(s.offer...)...).Height(len(s.offer)+1).Value(s.plugins))
	}
	if len(fs) == 0 {
		return nil
	}
	return a.form(fs...)
}

// roleForm asks which entry of roles to set or clear, then its harnesses, model and effort. It
// returns no name when the Human sets none, and a zero Role to clear one.
func (a *app) roleForm(roles map[string]store.Role) (string, store.Role, error) {
	dir := a.e.Home.Path("layouts")
	names := slices.Collect(maps.Keys(roles))
	for _, n := range layout.List(dir) {
		if l, err := layout.Load(n, dir); err == nil {
			names = slices.AppendSeq(names, maps.Keys(l.Roles))
		}
	}
	slices.Sort(names)
	opts := []huh.Option[string]{huh.NewOption("none", "")}
	for _, n := range slices.Compact(names) {
		opts = append(opts, huh.NewOption("role "+plugin.Strip(n), n))
		if _, ok := roles[n]; ok {
			opts = append(opts, huh.NewOption("clear role "+plugin.Strip(n), "-"+n))
		}
	}
	var pick string
	if err := a.form(huh.NewSelect[string]().Title("Set a role's harness, model and effort").Options(opts...).Value(&pick)); err != nil || pick == "" {
		return "", store.Role{}, err
	}
	if n, ok := strings.CutPrefix(pick, "-"); ok {
		return n, store.Role{}, nil
	}
	r := roles[pick]
	hs := []string(slices.Clone(r.Harness))
	if err := a.form(a.harnessField("Role "+plugin.Strip(pick)+": harnesses (none: the lead's)", &hs)); err != nil {
		return "", store.Role{}, err
	}
	r.Harness = keepOrder(r.Harness, hs)
	if err := a.form(a.modelEffort(r.Harness, &r.Model, &r.Effort)...); err != nil {
		return "", store.Role{}, err
	}
	return pick, r, nil
}

// harnessField is a multi-select of the adapters with hs selected; a name of hs that is no
// adapter stays an option.
func (a *app) harnessField(title string, hs *[]string) huh.Field {
	opts := harness.List(a.e.Home.Path("harnesses"))
	for _, h := range *hs {
		if !slices.Contains(opts, h) {
			opts = append(opts, h)
		}
	}
	// huh v2.0.3 sizes an unset height to the options less the title, hiding the last one.
	return huh.NewMultiSelect[string]().Title(title).Options(huh.NewOptions(opts...)...).Height(len(opts) + 1).Value(hs)
}

// keepOrder is picked in was's order, then the names was lacks; nil when picked is empty.
func keepOrder(was, picked []string) store.Names {
	var out store.Names
	for _, h := range slices.Concat(was, picked) {
		if slices.Contains(picked, h) && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}

// modelEffort is the model input, suggesting what models_cmd lists for the harnesses hs, and the
// effort select of their efforts, where default leaves effort out.
func (a *app) modelEffort(hs []string, model, effort *string) []huh.Field {
	var ads []*harness.Adapter
	for _, h := range hs {
		if ad, err := harness.Load(h, a.e.Home.Path("harnesses")); err == nil {
			ads = append(ads, ad)
		}
	}
	if a.models == nil {
		a.models = map[string][]string{}
	}
	lists := make([][]string, len(ads))
	var wg sync.WaitGroup
	for i, ad := range ads {
		if ms, ok := a.models[ad.Name]; ok {
			lists[i] = ms
		} else {
			wg.Go(func() { lists[i] = ad.Models() })
		}
	}
	wg.Wait()
	var models, efforts []string
	for i, ad := range ads {
		a.models[ad.Name] = lists[i]
		models = append(models, lists[i]...)
		efforts = append(efforts, ad.Efforts...)
	}
	opts := []huh.Option[string]{huh.NewOption("default", "")}
	for _, e := range append(efforts, *effort) {
		if e != "" && !slices.ContainsFunc(opts, func(o huh.Option[string]) bool { return o.Value == e }) {
			opts = append(opts, huh.NewOption(plugin.Strip(e), e))
		}
	}
	return []huh.Field{huh.NewInput().Title("Model (empty: none set)").Suggestions(slices.Compact(slices.Sorted(slices.Values(models)))).Value(model),
		huh.NewSelect[string]().Title("Effort").Options(opts...).Value(effort)}
}

func (a *app) form(fs ...huh.Field) error {
	return huh.NewForm(huh.NewGroup(fs...)).WithAccessible(a.accessible).WithInput(a.in).WithOutput(a.out).Run()
}

// offer is the installed plugins neither active nor disabled for project, "" for the defaults;
// a dir with a built-in name is not offered: enable takes the built-in or refuses the name.
func (a *app) offer(project string) []string {
	c := a.e.Config
	disabled := c.Plugins.Disabled
	if project != "" {
		disabled = c.Projects[project].DisabledPlugins
	}
	var out []string
	ents, _ := os.ReadDir(a.e.Home.Path("plugins"))
	for _, e := range ents {
		if n := e.Name(); e.IsDir() && !plugin.Reserved(n) && !slices.Contains(a.e.Plugins.Active(project), n) && !slices.Contains(disabled, n) {
			out = append(out, n)
		}
	}
	return out
}
