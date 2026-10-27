package cli

import (
	"bytes"
	"cmp"
	"crypto/rand"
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
	var project, file string
	var editor bool
	edit := &cobra.Command{Use: "edit", Short: "Edit the defaults or one project's keys in a form, or the whole file in $EDITOR or from --file",
		Args: args(0, 0),
		// --editor and --file can fix a config.yaml that does not parse, so they open the home without it.
		PersistentPreRunE: func(*cobra.Command, []string) error {
			if err := editFlags("munsu config edit", editor, file); err != nil {
				return err
			}
			if !editor && file == "" {
				return a.open()
			}
			h, err := store.Open()
			a.e = task.Env{Home: h}
			return cmp.Or(err, os.Setenv("PATH", store.FilteredPATH(os.Getenv("PATH"), a.e.Roots())))
		},
		RunE: func(*cobra.Command, []string) error {
			if editor || file != "" {
				return a.configFile(project, file)
			}
			return a.configForm(project)
		}}
	edit.Flags().StringVar(&project, "project", "", "project to edit (default: ask, or the defaults)")
	edit.Flags().BoolVar(&editor, "editor", false, "edit the whole file in $VISUAL or $EDITOR")
	edit.Flags().StringVar(&file, "file", "", "replace the whole file with PATH's contents, - for stdin")
	return group("config", "Show or edit config.yaml", show, edit)
}

func (a *app) configShow(raw bool) error {
	if raw {
		data, err := yaml.Marshal(a.e.Config)
		if err != nil {
			return err
		}
		_, err = a.out.Write(data)
		return err
	}
	d := a.effectiveConfig(a.e.Home.Path("config.yaml"))
	a.emit(d, func(w io.Writer) { fmt.Fprintln(w, a.configView(d)) })
	return nil
}

const (
	sourceSet     = "set"
	sourceDefault = "default"
	sourceUnset   = "unset"
)

func sourceOf(set bool) string {
	if set {
		return sourceSet
	}
	return sourceDefault
}

// setting is a key's effective value and where it comes from: set in config.yaml (by the
// project, for a project's keys), default (munsu's, or the defaults a project inherits), or unset.
type setting[T any] struct {
	Value  T      `json:"value"`
	Source string `json:"source"`
}

type configRole struct {
	Harness []string `json:"harness"`
	Model   string   `json:"model,omitempty"`
	Effort  string   `json:"effort,omitempty"`
}

type configPrompt struct {
	File  string   `json:"file"`
	Roles []string `json:"roles"`
}

type configDefaults struct {
	Host            setting[string]       `json:"host"`
	Worktree        setting[string]       `json:"worktree"`
	Layout          setting[string]       `json:"layout"`
	Labels          map[string]string     `json:"labels"`
	MaxTasks        setting[int]          `json:"max_tasks"`
	MaxLoad         setting[float64]      `json:"max_load"`
	Plugins         setting[[]string]     `json:"plugins"`
	DisabledPlugins setting[[]string]     `json:"disabled_plugins"`
	Prompts         []configPrompt        `json:"prompts"`
	Roles           map[string]configRole `json:"roles"`
}

type configProject struct {
	Path     string          `json:"path"`
	Host     setting[string] `json:"host"`
	Worktree setting[string] `json:"worktree"`
	Layout   setting[string] `json:"layout"`
	Base     string          `json:"base,omitempty"`
	Fence    setting[string] `json:"fence"`
	// WritersBlocked is set when the fence is on and no isolation plugin is active.
	WritersBlocked  bool                  `json:"writers_blocked"`
	FenceRoles      map[string]string     `json:"fence_roles"`
	Roles           map[string]configRole `json:"roles"`
	CacheEnv        []string              `json:"cache_env"`
	Plugins         []string              `json:"plugins"`
	DisabledPlugins []string              `json:"disabled_plugins"`
	PluginKeys      []string              `json:"plugin_keys"`
}

type configDoc struct {
	Path     string                   `json:"path"`
	Defaults configDefaults           `json:"defaults"`
	Projects map[string]configProject `json:"projects"`
}

func names(s []string) []string { return append([]string{}, s...) }

func copyMap[V any](m map[string]V) map[string]V {
	out := make(map[string]V, len(m))
	maps.Copy(out, m)
	return out
}

func configRoles(rs map[string]store.Role) map[string]configRole {
	out := make(map[string]configRole, len(rs))
	for n, r := range rs {
		out[n] = configRole{names(r.Harness), r.Model, r.Effort}
	}
	return out
}

func listSetting(s []string) setting[[]string] {
	return setting[[]string]{names(s), sourceOf(len(s) > 0)}
}

// effectiveConfig is the defaults and each project's effective values with their sources, which
// configView renders and config show --json prints.
func (a *app) effectiveConfig(path string) configDoc {
	c := a.e.Config
	pick := func(v, d string) setting[string] {
		switch {
		case v != "":
			return setting[string]{v, sourceSet}
		case d != "":
			return setting[string]{d, sourceDefault}
		}
		return setting[string]{"", sourceUnset}
	}
	d := configDefaults{
		Host:            pick(c.Defaults.Host, ""),
		Worktree:        pick(c.Defaults.Worktree, "direct"),
		Layout:          pick(c.Defaults.Layout, ""),
		Labels:          copyMap(c.Labels),
		MaxTasks:        setting[int]{c.MaxTasks, sourceOf(c.MaxTasks != 16)},
		MaxLoad:         setting[float64]{c.MaxLoad, sourceOf(c.MaxLoad != 0)},
		Plugins:         listSetting(c.Plugins.Enabled),
		DisabledPlugins: listSetting(c.Plugins.Disabled),
		Prompts:         []configPrompt{},
		Roles:           configRoles(c.Defaults.Roles),
	}
	for _, p := range c.Prompts {
		d.Prompts = append(d.Prompts, configPrompt{p.File, names(p.Roles)})
	}
	projects := make(map[string]configProject, len(c.Projects))
	for name, pc := range c.Projects {
		active := a.e.Plugins.Active(name)
		iso, levels := a.e.Plugins.Isolation(active)
		off, _ := a.e.Plugins.Isolation(slices.Concat(c.Plugins.Disabled, pc.DisabledPlugins))
		fence := setting[string]{pc.Fence, sourceOf(pc.Fence != "")}
		if pc.Fence == "" {
			fence.Value = "on"
			if len(levels) > 0 {
				fence.Value = levels[len(levels)-1]
			}
		}
		projects[name] = configProject{
			Path:            pc.Path,
			Host:            pick(pc.Host, c.Defaults.Host),
			Worktree:        pick(pc.Worktree, cmp.Or(c.Defaults.Worktree, "direct")),
			Layout:          pick(pc.Layout, c.Defaults.Layout),
			Base:            pc.Base,
			Fence:           fence,
			WritersBlocked:  iso == "" && pc.Fence != "off" && off == "",
			FenceRoles:      copyMap(pc.FenceRoles),
			Roles:           configRoles(pc.Roles),
			CacheEnv:        names(pc.CacheEnv),
			Plugins:         names(active),
			DisabledPlugins: names(pc.DisabledPlugins),
			PluginKeys:      names(slices.Sorted(maps.Keys(pc.PluginKeys))),
		}
	}
	return configDoc{Path: path, Defaults: d, Projects: projects}
}

// configView is the defaults and each project's effective values, each marked set or default,
// then the projects whose writers cannot start.
func (a *app) configView(d configDoc) string {
	r := a.r()
	unset := ui.Mark(ui.Warning, "unset")
	list := func(s []string) string { return plugin.Strip(strings.Join(s, ", ")) }
	row := func(k string, s setting[string]) [3]string {
		if s.Source == sourceUnset {
			return [3]string{k, unset, ""}
		}
		return [3]string{k, plugin.Strip(s.Value), src(s.Source == sourceSet)}
	}
	set := func(k, v string) [3]string { return [3]string{k, v, src(true)} }
	roles := func(rs map[string]configRole) (rows [][3]string) {
		for _, n := range slices.Sorted(maps.Keys(rs)) {
			v := []string{list(rs[n].Harness)}
			if rs[n].Model != "" {
				v = append(v, "model "+plugin.Strip(rs[n].Model))
			}
			if rs[n].Effort != "" {
				v = append(v, "effort "+plugin.Strip(rs[n].Effort))
			}
			rows = append(rows, set("role "+plugin.Strip(n), strings.Join(slices.DeleteFunc(v, func(s string) bool { return s == "" }), " · ")))
		}
		return rows
	}
	df := d.Defaults
	defs := [][3]string{row("host", df.Host), row("worktree", df.Worktree), row("layout", df.Layout)}
	for _, k := range slices.Sorted(maps.Keys(df.Labels)) {
		defs = append(defs, set(plugin.Strip(k)+" label", plugin.Strip(df.Labels[k])))
	}
	defs = append(defs, [3]string{"max tasks", fmt.Sprint(df.MaxTasks.Value) + " (child starts)", src(df.MaxTasks.Source == sourceSet)})
	if df.MaxLoad.Value == 0 {
		defs = append(defs, [3]string{"max load", "no limit", src(false)})
	} else {
		defs = append(defs, set("max load", fmt.Sprintf("%g per CPU", df.MaxLoad.Value)))
	}
	if len(df.Plugins.Value) > 0 {
		defs = append(defs, set("plugins", list(df.Plugins.Value)))
	}
	if len(df.DisabledPlugins.Value) > 0 {
		defs = append(defs, set("disabled", list(df.DisabledPlugins.Value)))
	}
	for _, p := range df.Prompts {
		defs = append(defs, set("prompt "+plugin.Strip(p.File), list(p.Roles)))
	}
	defs = append(defs, roles(df.Roles)...)
	short := false
	cells := []ui.Cell{a.panel("Defaults", defs, &short)}
	var blocked []string
	for _, name := range slices.Sorted(maps.Keys(d.Projects)) {
		pc, n := d.Projects[name], plugin.Strip(name)
		rows := [][3]string{row("host", pc.Host), row("worktree", pc.Worktree), row("layout", pc.Layout)}
		if pc.Base != "" {
			rows = append(rows, set("base", plugin.Strip(pc.Base)))
		}
		fence := row("fence", pc.Fence)
		if pc.WritersBlocked {
			blocked = append(blocked, n)
			fence[1] = ui.Warn(fence[1])
		}
		rows = append(rows, fence)
		if len(pc.FenceRoles) > 0 {
			var fr []string
			for _, k := range slices.Sorted(maps.Keys(pc.FenceRoles)) {
				fr = append(fr, plugin.Strip(k+": "+pc.FenceRoles[k]))
			}
			rows = append(rows, set("fence roles", strings.Join(fr, ", ")))
		}
		rows = append(rows, roles(pc.Roles)...)
		if len(pc.CacheEnv) > 0 {
			rows = append(rows, set("cache env", list(pc.CacheEnv)))
		}
		on := ui.Mark(ui.Unset, "none")
		if len(pc.Plugins) > 0 {
			on = list(pc.Plugins)
		}
		rows = append(rows, [3]string{"plugins", on, ""})
		if len(pc.DisabledPlugins) > 0 {
			rows = append(rows, set("disabled", list(pc.DisabledPlugins)))
		}
		if len(pc.PluginKeys) > 0 {
			rows = append(rows, set("plugin keys", list(pc.PluginKeys)))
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
		steps = append(steps, "set projects."+p+".fence: off with "+task.EditConfig+"; or enable an isolation plugin")
	}
	return strings.Join([]string{r.Header("config", cut(ui.Tilde(d.Path), r.W-24, true)), "", grid, r.Footer(notes, steps)}, "\n")
}

// configForm asks the settings form for the defaults or one project, then re-reads
// config.yaml, applies the keys the form changed and writes it only if munsu check passes on
// the result.
func (a *app) configForm(project string) error {
	if !a.prompt {
		return errors.New("munsu config edit asks in a form on a terminal; run it in one, or run munsu config edit --file PATH with the whole new file, or --editor")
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
		s.levels = a.e.Plugins.FenceLevels(project)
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

// configFile replaces config.yaml whole through editFile, from file or else the Human's editor.
// A config that does not parse skips the --project check.
func (a *app) configFile(project, file string) error {
	var argv []string
	if file == "" {
		var err error
		if argv, err = editorArgv("munsu config edit"); err != nil {
			return err
		}
	}
	path := a.e.Home.Path("config.yaml")
	before, err := readFile(path)
	if err != nil {
		return fmt.Errorf("%w; make it a readable file, then run %s", err, editAgain("munsu config edit", file))
	}
	if c, err := store.ParseConfig(a.e.Home, before); err == nil {
		if err := c.HasProject(project); err != nil {
			return err
		}
	}
	changed, err := a.editFile(file, argv, path, before, before, a.checkConfig, "munsu config edit")
	if err != nil {
		return err
	}
	a.edited(changed)
	return nil
}

func (a *app) checkConfig(data []byte) (errs, warns []string) {
	return task.CheckConfig(a.e.Home, data)
}

// editorArgv is $VISUAL or $EDITOR split into words; cmd is the edit command.
func editorArgv(cmd string) ([]string, error) {
	argv := strings.Fields(cmp.Or(os.Getenv("VISUAL"), os.Getenv("EDITOR")))
	if len(argv) == 0 {
		return nil, fmt.Errorf("--editor opens $VISUAL or $EDITOR and neither is set; set one, or run %s --file PATH with the whole new file, or %s on a terminal", cmd, cmd)
	}
	return argv, nil
}

// editFlags refuses --file with --editor, since each gives the whole new file.
func editFlags(cmd string, editor bool, file string) error {
	if editor && file != "" {
		return fmt.Errorf("--file and --editor each give the whole new file; run %s --file %s, or %s --editor", cmd, file, cmd)
	}
	return nil
}

// editAgain is cmd run again with file, or with --editor when file is empty.
func editAgain(cmd, file string) string {
	if file == "" {
		return cmd + " --editor"
	}
	return cmd + " --file " + file
}

// editFile takes the whole new file for path from file, - for stdin, or else from editor argv
// on a copy of start, and writes it only if check passes on it and path still holds disk. The
// candidate is kept in ~/.munsu/edits/ until it is written, so a refused one stays there; file
// itself is never changed. cmd is the edit command without --file or --editor.
func (a *app) editFile(file string, argv []string, path string, disk, start []byte, check func([]byte) (errs, warns []string), cmd string) (bool, error) {
	name, again, after := filepath.Base(path), editAgain(cmd, file), start
	if file != "" {
		var err error
		if file == "-" {
			after, err = io.ReadAll(a.in)
		} else {
			after, err = os.ReadFile(file)
		}
		if err != nil {
			return false, fmt.Errorf("%w; %s is unchanged; fix that, then run %s", err, name, again)
		}
	}
	kept, err := a.keepEdit(name, after)
	if err != nil {
		return false, fmt.Errorf("keep the edit in %s: %w; %s is unchanged; fix that, then run %s", a.e.Home.Path("edits"), err, name, again)
	}
	drop := func() { store.RemoveAll(a.e.Home.Path("edits"), kept) }
	if file == "" {
		c := exec.Command(argv[0], append(argv[1:], kept)...)
		c.Stdin, c.Stdout, c.Stderr = a.in, a.out, a.err
		if !a.tty {
			c.Stdout = a.err
		}
		if err := c.Run(); err != nil {
			drop()
			if errors.Is(err, exec.ErrNotFound) {
				return false, fmt.Errorf("editor %s is not installed; set $VISUAL or $EDITOR to one that is, then run %s", argv[0], again)
			}
			return false, fmt.Errorf("editor %s: %w; %s is unchanged, run %s again", argv[0], err, name, again)
		}
		if after, err = os.ReadFile(kept); err != nil {
			return false, fmt.Errorf("read the edit back: %w; %s is unchanged, run %s again", err, name, again)
		}
	}
	if bytes.Equal(start, after) {
		drop()
		return false, nil
	}
	retry := "then run " + cmd + " --file " + kept
	same, refused, err := writeIfSame(a.e.Home, path, disk, after, func() error {
		return a.passesCheck(path, check, after, "your edit is kept in "+kept+"; fix it there, "+retry)
	})
	if refused != nil {
		return false, refused
	} else if err != nil {
		return false, fmt.Errorf("%w; %s is unchanged and your edit is kept in %s; fix that, %s", err, name, kept, retry)
	} else if !same {
		return false, fmt.Errorf("%s not written; it changed while you edited, and your edit is kept in %s; carry the new %s's changes into it, %s", name, kept, name, retry)
	}
	drop()
	return true, nil
}

// keepEdit writes data to a new 0600 file with a random name in ~/.munsu/edits/, a 0700 dir,
// and returns its path. A link at edits is removed, never followed, and replaced by a real dir.
// The write goes through an os.Root opened on the dir Lstat proved real, so no link swapped in
// later takes it anywhere else.
func (a *app) keepEdit(name string, data []byte) (string, error) {
	if err := os.MkdirAll(a.e.Home.Root, 0o700); err != nil {
		return "", err
	}
	rt, err := os.OpenRoot(a.e.Home.Root)
	if err != nil {
		return "", err
	}
	defer rt.Close()
	edits := a.e.Home.Path("edits")
	if fi, err := rt.Lstat("edits"); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		was, err := rt.Readlink("edits")
		if err == nil {
			err = rt.Remove("edits")
		}
		if err != nil {
			return "", err
		}
		a.warn(fmt.Sprintf("removed the link %s to %q; munsu keeps edits in a real dir there", edits, was))
	}
	if err := rt.Mkdir("edits", 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	fi, err := rt.Lstat("edits")
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", errors.New("it is not a directory")
	}
	dir, err := rt.OpenRoot("edits")
	if err != nil {
		return "", err
	}
	defer dir.Close()
	if st, err := dir.Stat("."); err != nil || !os.SameFile(fi, st) {
		return "", cmp.Or(err, errors.New("it is not a real dir"))
	}
	base := strings.TrimSuffix(name, ".yaml") + "-" + rand.Text()[:8] + ".yaml"
	f, err := dir.OpenFile(base, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if err = cmp.Or(err, f.Close()); err != nil {
		dir.Remove(base)
		return "", err
	}
	return filepath.Join(edits, base), nil
}

// writeIfSame writes after to path under store.LockConfig only if check passes and path still
// holds before, nil for no file, and reports whether path held before. check runs under the
// lock, so no other writer changes what it read before the write; its error is refused.
func writeIfSame(h store.Home, path string, before, after []byte, check func() error) (same bool, refused, err error) {
	l, err := store.LockConfig(h)
	if err != nil {
		return false, nil, err
	}
	defer l.Unlock()
	if err := check(); err != nil {
		return false, err, nil
	}
	now, err := readFile(path)
	if err != nil || !bytes.Equal(now, before) {
		return false, nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, nil, err
	}
	return true, nil, store.WriteFile(path, after, 0o600)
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
	// offer is the plugins to offer for enabling, levels the fence choices: off, then the isolation plugin's levels.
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
	sel("Fence", s.fence, "none", s.levels...)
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
