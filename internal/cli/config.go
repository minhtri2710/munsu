package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"charm.land/bubbles/v2/key"
	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/minhtri2710/munsu/internal/worktree"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

func (a *app) configCmd() *cobra.Command {
	var raw bool
	show := yamlFlag(&cobra.Command{Use: "show", Short: "Print config.yaml as munsu reads it", Args: args(0, 0), Example: `munsu config show
munsu config show --json`,
		RunE: func(*cobra.Command, []string) error { return a.configShow(raw) }}, &raw)
	var project, file string
	var editor bool
	edit := &cobra.Command{Use: "edit", Short: "Edit the defaults or one project's keys in a form, or the whole file in $EDITOR or from --file",
		Args: func(c *cobra.Command, as []string) error {
			if err := args(0, 0)(c, as); err != nil {
				return err
			}
			return editFlags("munsu config edit", editor, file)
		},
		Example: `munsu config edit
# edit the YAML in $EDITOR; an invalid file is refused
munsu config edit --editor
# off a terminal: write the whole new file, then apply it (- reads stdin)
munsu config edit --file new-config.yaml`,
		Annotations: opens(openEdit),
		RunE: func(*cobra.Command, []string) error {
			if err := a.leadOnly("edit config.yaml"); err != nil {
				return err
			}
			if editor || file != "" {
				return a.configFile(project, file)
			}
			return a.configForm(project)
		}}
	edit.Flags().StringVar(&project, "project", "", "project to edit (default: ask, or the defaults)")
	edit.Flags().BoolVar(&editor, "editor", false, "edit the whole file in $VISUAL or $EDITOR")
	edit.Flags().StringVar(&file, "file", "", "replace the whole file with PATH's contents, - for stdin")
	return group("config", "Show or edit config.yaml", `munsu config show
munsu config edit`, show, edit)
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
	d := a.effectiveConfig(a.e.Home.Config())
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
	Host      setting[string]       `json:"host"`
	Worktree  setting[string]       `json:"worktree"`
	Layout    setting[string]       `json:"layout"`
	RunRings  setting[int]          `json:"run_rings"`
	ChatModel setting[string]       `json:"chat_model"`
	Roles     map[string]configRole `json:"roles"`
}

type configProject struct {
	Path            string                `json:"path"`
	Host            setting[string]       `json:"host"`
	Worktree        setting[string]       `json:"worktree"`
	Layout          setting[string]       `json:"layout"`
	Base            string                `json:"base,omitempty"`
	Roles           map[string]configRole `json:"roles"`
	CacheEnv        []string              `json:"cache_env"`
	CopyIgnored     []string              `json:"copy_ignored"`
	Plugins         []string              `json:"plugins"`
	DisabledPlugins []string              `json:"disabled_plugins"`
	PluginKeys      []string              `json:"plugin_keys"`
}

type configDoc struct {
	Path            string                   `json:"path"`
	Defaults        configDefaults           `json:"defaults"`
	Labels          map[string]string        `json:"labels"`
	MaxTasks        setting[int]             `json:"max_tasks"`
	MaxRunTasks     setting[int]             `json:"max_run_tasks"`
	MaxLoad         setting[float64]         `json:"max_load"`
	Plugins         setting[[]string]        `json:"plugins"`
	DisabledPlugins setting[[]string]        `json:"disabled_plugins"`
	Prompts         []configPrompt           `json:"prompts"`
	Projects        map[string]configProject `json:"projects"`
	Machines        map[string]string        `json:"machines"`
}

func names(s []string) []string { return append([]string{}, s...) }

func copyMap[V any](m map[string]V) map[string]V {
	out := make(map[string]V, len(m))
	maps.Copy(out, m)
	return out
}

func configRoles(rs map[string]config.Role) map[string]configRole {
	out := make(map[string]configRole, len(rs))
	for n, r := range rs {
		out[n] = configRole{names(r.Harness), r.Model, r.Effort}
	}
	return out
}

func listSetting(s []string) setting[[]string] {
	return setting[[]string]{names(s), sourceOf(len(s) > 0)}
}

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
	d := configDoc{
		Path: path,
		Defaults: configDefaults{
			Host:      pick(c.Defaults.Host, ""),
			Worktree:  pick(c.Defaults.Worktree, c.Worktree("")),
			Layout:    pick(c.Defaults.Layout, config.DefaultLayout),
			RunRings:  setting[int]{c.RunRings(), sourceOf(c.Defaults.RunRings != nil)},
			ChatModel: pick(c.Defaults.ChatModel, ""),
			Roles:     configRoles(c.Defaults.Roles),
		},
		Labels:          copyMap(c.Labels),
		Machines:        copyMap(c.Machines),
		MaxTasks:        setting[int]{c.MaxTasks, sourceOf(c.MaxTasks != config.DefaultMaxTasks)},
		MaxRunTasks:     setting[int]{c.MaxRunTasks, sourceOf(c.MaxRunTasks != config.DefaultMaxRunTasks)},
		MaxLoad:         setting[float64]{c.MaxLoad, sourceOf(c.MaxLoad != 0)},
		Plugins:         listSetting(c.Plugins.Enabled),
		DisabledPlugins: listSetting(c.Plugins.Disabled),
		Prompts:         []configPrompt{},
	}
	for _, p := range c.Prompts {
		d.Prompts = append(d.Prompts, configPrompt{p.File, names(p.Roles)})
	}
	projects := make(map[string]configProject, len(c.Projects))
	for name, pc := range c.Projects {
		projects[name] = configProject{
			Path:            pc.Path,
			Host:            pick(pc.Host, c.Host(name)),
			Worktree:        pick(pc.Worktree, c.Worktree(name)),
			Layout:          pick(pc.Layout, c.Layout(name)),
			Base:            pc.Base,
			Roles:           configRoles(pc.Roles),
			CacheEnv:        names(pc.CacheEnv),
			CopyIgnored:     names(pc.CopyIgnored),
			Plugins:         names(a.e.Plugins.Active(name)),
			DisabledPlugins: names(pc.DisabledPlugins),
			PluginKeys:      names(slices.Sorted(maps.Keys(pc.PluginKeys))),
		}
	}
	d.Projects = projects
	return d
}

func (a *app) configView(d configDoc) string {
	r := a.r()
	unset := ui.Mark(ui.Warning, "unset")
	row := func(k string, s setting[string]) [3]string {
		if s.Source == sourceUnset {
			return [3]string{k, unset, ""}
		}
		return [3]string{k, esc.Strip(s.Value), src(s.Source == sourceSet)}
	}
	set := func(k, v string) [3]string { return [3]string{k, v, src(true)} }
	roles := func(rs map[string]configRole) (rows [][3]string) {
		for _, n := range slices.Sorted(maps.Keys(rs)) {
			v := []string{list(rs[n].Harness)}
			if rs[n].Model != "" {
				v = append(v, "model "+esc.Strip(rs[n].Model))
			}
			if rs[n].Effort != "" {
				v = append(v, "effort "+esc.Strip(rs[n].Effort))
			}
			rows = append(rows, set("role "+esc.Strip(n), strings.Join(slices.DeleteFunc(v, func(s string) bool { return s == "" }), " · ")))
		}
		return rows
	}
	df := d.Defaults
	defs := [][3]string{row("host", df.Host), row("worktree", df.Worktree), row("layout", df.Layout),
		{"run rings", fmt.Sprint(df.RunRings.Value) + " (left unread)", src(df.RunRings.Source == sourceSet)}}
	if df.ChatModel.Source == sourceSet {
		defs = append(defs, row("chat model", df.ChatModel))
	}
	defs = append(defs, roles(df.Roles)...)
	var top [][3]string
	for _, k := range slices.Sorted(maps.Keys(d.Labels)) {
		top = append(top, set(esc.Strip(k)+" label", esc.Strip(d.Labels[k])))
	}
	for _, name := range slices.Sorted(maps.Keys(d.Machines)) {
		top = append(top, set("machine "+esc.Strip(name), esc.Strip(d.Machines[name])))
	}
	top = append(top, [3]string{"max tasks", fmt.Sprint(d.MaxTasks.Value) + " (live tasks)", src(d.MaxTasks.Source == sourceSet)},
		[3]string{"max run tasks", fmt.Sprint(d.MaxRunTasks.Value) + " (per formula run)", src(d.MaxRunTasks.Source == sourceSet)})
	if d.MaxLoad.Value == 0 {
		top = append(top, [3]string{"max load", "no limit", src(false)})
	} else {
		top = append(top, set("max load", fmt.Sprintf("%g per CPU", d.MaxLoad.Value)))
	}
	if len(d.Plugins.Value) > 0 {
		top = append(top, set("plugins", list(d.Plugins.Value)))
	}
	if len(d.DisabledPlugins.Value) > 0 {
		top = append(top, set("disabled", list(d.DisabledPlugins.Value)))
	}
	for _, p := range d.Prompts {
		top = append(top, set("prompt "+esc.Strip(p.File), list(p.Roles)))
	}
	short := false
	cells := []ui.Cell{a.panel("Defaults", defs, &short), a.panel("Top level", top, &short)}
	for _, name := range slices.Sorted(maps.Keys(d.Projects)) {
		pc, n := d.Projects[name], esc.Strip(name)
		rows := [][3]string{row("host", pc.Host), row("worktree", pc.Worktree), row("layout", pc.Layout)}
		if pc.Base != "" {
			rows = append(rows, set("base", esc.Strip(pc.Base)))
		}
		rows = append(rows, roles(pc.Roles)...)
		if len(pc.CacheEnv) > 0 {
			rows = append(rows, set("cache env", list(pc.CacheEnv)))
		}
		if len(pc.CopyIgnored) > 0 {
			rows = append(rows, set("copy ignored", list(pc.CopyIgnored)))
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
			p := ui.Tilde(esc.Strip(pc.Path))
			c := cut(p, w-lipgloss.Width(title)-10, true)
			short = short || c != p
			return r.Panel(title+"  "+ui.Dim(c), kv(w-4, rows, &short), w, h)
		})
	}
	grid := r.Grid(cells...)
	var steps []string
	if short {
		steps = append(steps, "munsu config show --yaml")
	}
	return strings.Join([]string{r.Header("config", cut(ui.Tilde(d.Path), r.W-24, true)), "", grid, r.Footer(nil, steps)}, "\n")
}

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
	get := func(c *config.Config) [3]string {
		if project == "" {
			return [3]string{c.Defaults.Host, c.Defaults.Worktree, c.Defaults.Layout}
		}
		pc := c.Projects[project]
		return [3]string{pc.Host, pc.Worktree, pc.Layout}
	}
	set := func(c *config.Config, k [3]string) {
		if project == "" {
			c.Defaults.Host, c.Defaults.Worktree, c.Defaults.Layout = k[0], k[1], k[2]
			return
		}
		pc := c.Projects[project]
		pc.Host, pc.Worktree, pc.Layout = k[0], k[1], k[2]
		c.Projects[project] = pc
	}
	was := get(c)
	v := was
	var plugins []string
	offer, err := a.offer(project)
	if err != nil {
		return err
	}
	s := settings{host: &v[0], worktree: &v[1], layout: &v[2], plugins: &plugins, offer: offer}
	if project != "" {
		s.inherit = c
	}
	if err := a.settingsForm(s); err != nil {
		return err
	}
	roles := func(c *config.Config) map[string]config.Role {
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
		a.edited(false, nil)
		return nil
	}
	// The watcher may have written config.yaml during the form, such as a quarantine.
	changed, err := config.Update(a.e.Home, func(c *config.Config) error {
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
					rs = map[string]config.Role{}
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
		_, err = a.passesCheck(a.e.Home.Config(), a.checkConfig, after, "fix them, then run munsu config edit again")
		return err
	})
	if err := updateStep(err, "config.yaml is unchanged; fix that, then run munsu config edit again"); err != nil {
		return err
	}
	if err := a.enablePlugins(plugins, project); err != nil {
		return err
	}
	a.edited(changed || len(plugins) > 0, nil)
	return nil
}

func (a *app) configFile(project, file string) error {
	var argv []string
	if file == "" {
		var err error
		if argv, err = a.editorArgv("munsu config edit"); err != nil {
			return err
		}
	}
	path := a.e.Home.Config()
	read := func() ([]byte, error) { return config.ReadFile(a.e.Home) }
	before, err := readOrNone(read)
	if err != nil {
		return fmt.Errorf("%w; make it a readable file, then run %s", err, editAgain("munsu config edit", file))
	}
	if c, err := config.Parse(a.e.Home, before); err == nil {
		if err := c.HasProject(project); err != nil {
			return err
		}
	}
	changed, warns, err := a.editFile(file, argv, path, read, before, before, a.checkConfig, "munsu config edit")
	if err != nil {
		return err
	}
	a.edited(changed, warns)
	return nil
}

func (a *app) checkConfig(data []byte) (errs, warns []string) {
	return task.CheckConfig(a.e, data)
}

func (a *app) editorArgv(cmd string) ([]string, error) {
	argv := strings.Fields(cmp.Or(a.getenv("VISUAL"), a.getenv("EDITOR")))
	if len(argv) == 0 {
		return nil, fmt.Errorf("--editor opens $VISUAL or $EDITOR and neither is set; set one, or run %s --file PATH with the whole new file, or %s on a terminal", cmd, cmd)
	}
	return argv, nil
}

func editFlags(cmd string, editor bool, file string) error {
	if editor && file != "" {
		return fmt.Errorf("--file and --editor each give the whole new file; run %s --file %s, or %s --editor", cmd, file, cmd)
	}
	return nil
}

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
func (a *app) editFile(file string, argv []string, path string, read func() ([]byte, error), disk, start []byte, check func([]byte) (errs, warns []string), cmd string) (changed bool, warns []string, err error) {
	name, again, after := filepath.Base(path), editAgain(cmd, file), start
	if file != "" {
		var err error
		if file == "-" {
			after, err = io.ReadAll(a.in)
		} else {
			after, err = os.ReadFile(file)
		}
		if err != nil {
			return false, nil, fmt.Errorf("%w; %s is unchanged; fix that, then run %s", err, name, again)
		}
	}
	kept, err := a.keepEdit(name, after)
	if err != nil {
		return false, nil, fmt.Errorf("keep the edit in %s: %w; %s is unchanged; fix that, then run %s", a.e.Home.Edits(), err, name, again)
	}
	drop := func() { store.RemoveAll(a.e.Home.Edits(), kept) }
	if file == "" {
		stdout := a.out
		if !a.tty {
			stdout = a.err
		}
		if err := proc.Attached(context.Background(), append(slices.Clone(argv), kept), nil, a.in, stdout, a.err); err != nil {
			drop()
			if errors.Is(err, proc.ErrNotFound) {
				return false, nil, fmt.Errorf("editor %s is not installed; set $VISUAL or $EDITOR to one that is, then run %s", argv[0], again)
			}
			return false, nil, fmt.Errorf("editor %s: %w; %s is unchanged, run %s again", argv[0], err, name, again)
		}
		if after, err = os.ReadFile(kept); err != nil {
			return false, nil, fmt.Errorf("read the edit back: %w; %s is unchanged, run %s again", err, name, again)
		}
	}
	if bytes.Equal(start, after) {
		drop()
		return false, nil, nil
	}
	retry := "then run " + cmd + " --file " + kept
	same, refused, err := writeIfSame(a.e.Home, path, read, disk, after, func() error {
		var err error
		warns, err = a.passesCheck(path, check, after, "your edit is kept in "+kept+"; fix it there, "+retry)
		return err
	})
	if refused != nil {
		return false, nil, refused
	} else if err != nil {
		return false, nil, fmt.Errorf("%w; %s is unchanged and your edit is kept in %s; fix that, %s", err, name, kept, retry)
	} else if !same {
		return false, nil, fmt.Errorf("%s not written; it changed while you edited, and your edit is kept in %s; carry the new %s's changes into it, %s", name, kept, name, retry)
	}
	drop()
	return true, warns, nil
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
	edits := a.e.Home.Edits()
	rel := filepath.Base(edits)
	if fi, err := rt.Lstat(rel); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		was, err := rt.Readlink(rel)
		if err == nil {
			err = rt.Remove(rel)
		}
		if err != nil {
			return "", err
		}
		a.warn(fmt.Sprintf("removed the link %s to %q; munsu keeps edits in a real dir there", edits, was))
	}
	if err := rt.Mkdir(rel, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	fi, err := rt.Lstat(rel)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", errors.New("it is not a directory")
	}
	dir, err := rt.OpenRoot(rel)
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

// writeIfSame writes after to path under config.Lock only if check passes and path still
// holds before, nil for no file, and reports whether path held before. check runs under the
// lock, so no other writer changes what it read before the write; its error is refused.
func writeIfSame(h store.Home, path string, read func() ([]byte, error), before, after []byte, check func() error) (same bool, refused, err error) {
	l, err := config.Lock(h)
	if err != nil {
		return false, nil, err
	}
	defer l.Unlock()
	if err := check(); err != nil {
		return false, err, nil
	}
	now, err := readOrNone(read)
	if err != nil || !bytes.Equal(now, before) {
		return false, nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, nil, err
	}
	return true, nil, store.WriteFile(path, after, 0o600)
}

// readOrNone is what read returns, nil for no file. The caller gives the reader of its file:
// config.ReadFile for config.yaml, which every reader of it uses.
func readOrNone(read func() ([]byte, error)) ([]byte, error) {
	data, err := read()
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

func (a *app) passesCheck(path string, check func([]byte) (errs, warns []string), data []byte, next string) ([]string, error) {
	old, _ := task.CheckFiles(a.e)
	errs, warns := check(data)
	errs = slices.DeleteFunc(errs, func(e string) bool { return slices.Contains(old, e) })
	if len(errs) == 0 {
		return warns, nil
	}
	return nil, fmt.Errorf("%s not written; munsu check would report new errors:\n%s\n%s", filepath.Base(path), strings.Join(errs, "\n"), next)
}

func (a *app) edited(changed bool, warns []string) {
	path := a.e.Home.Config()
	a.emit(map[string]any{"config": path, "changed": changed, "warnings": append([]string{}, warns...)}, func(w io.Writer) {
		if changed {
			fmt.Fprintf(w, "%s %s\n", ui.Good("wrote"), path)
		} else {
			fmt.Fprintln(w, ui.Dim("nothing changed"))
		}
		for _, s := range clean(warns) {
			fmt.Fprintln(w, ui.Mark(ui.Warning, s))
		}
	})
}

type settings struct {
	name, host, worktree, layout *string
	plugins                      *[]string
	offer                        []string
	// inherit is set for a project: each key then offers "", which takes the default.
	inherit *config.Config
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
	d := cmp.Or(s.inherit, &config.Config{})
	if s.name != nil {
		fs = append(fs, huh.NewInput().Title("Project name").Value(s.name))
	}
	sel("Pane host", s.host, "default ("+cmp.Or(d.Defaults.Host, "unset")+")", slices.Clone(pane.Hosts)...)
	sel("Worktree provider", s.worktree, "default ("+d.Worktree("")+")", slices.Clone(worktree.Names)...)
	lnames, err := layout.Layouts.List(a.e.Home.Layouts())
	if err != nil {
		return err
	}
	// A layout start refuses is left out of the choices, and a warning says why, so none goes
	// missing unseen. sel keeps the preselected value selectable, config edit's recorded layout or
	// init's proposed one, so its warning says that instead. A project's inherited default stays
	// reachable as "default (...)", so that option and its warning name the refusal and its cause.
	dl := ""
	if s.inherit != nil {
		dl = d.Defaults.Layout
	}
	var offered []string
	var dErr error
	refused := func(n, what string, err error) {
		a.warn(fmt.Sprintf("layout %s %s: %s; fix it, then run munsu check", esc.Strip(n), what, esc.Strip(err.Error())))
	}
	inherited := "is the inherited default and stays selectable as default (" + esc.Strip(dl) + "), though start refuses it"
	for _, n := range lnames {
		if s.layout == nil {
			break
		}
		if _, err := task.LoadChecked(a.e, n); err != nil {
			what := "is not offered"
			if n == dl {
				what, dErr = inherited, err
			}
			if n == *s.layout {
				what = "is preselected and stays selectable, though start refuses it"
			}
			refused(n, what, err)
			continue
		}
		offered = append(offered, n)
	}
	if s.layout != nil && dl != "" && !slices.Contains(lnames, dl) {
		if _, dErr = task.LoadChecked(a.e, dl); dErr != nil && dl != *s.layout {
			refused(dl, inherited, dErr)
		}
	}
	unset := "default (" + d.Layout("") + ")"
	if dErr != nil {
		unset = "default (" + esc.Strip(dl) + ", refused: " + esc.Strip(dErr.Error()) + ")"
	}
	sel("Layout", s.layout, unset, offered...)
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
func (a *app) roleForm(roles map[string]config.Role) (string, config.Role, error) {
	dir := a.e.Home.Layouts()
	names := slices.Collect(maps.Keys(roles))
	lnames, err := layout.Layouts.List(dir)
	if err != nil {
		return "", config.Role{}, err
	}
	for _, n := range lnames {
		if l, err := layout.Load(n, dir); err == nil {
			names = slices.AppendSeq(names, maps.Keys(l.Roles))
		}
	}
	slices.Sort(names)
	opts := []huh.Option[string]{huh.NewOption("none", "")}
	for _, n := range slices.Compact(names) {
		opts = append(opts, huh.NewOption("role "+esc.Strip(n), n))
		if _, ok := roles[n]; ok {
			opts = append(opts, huh.NewOption("clear role "+esc.Strip(n), "-"+n))
		}
	}
	var pick string
	if err := a.form(huh.NewSelect[string]().Title("Set a role's harness, model and effort").Options(opts...).Value(&pick)); err != nil || pick == "" {
		return "", config.Role{}, err
	}
	if n, ok := strings.CutPrefix(pick, "-"); ok {
		return n, config.Role{}, nil
	}
	r := roles[pick]
	hs := []string(slices.Clone(r.Harness))
	if err := a.form(a.harnessField("Role "+esc.Strip(pick)+": harnesses (none: the lead's)", &hs)); err != nil {
		return "", config.Role{}, err
	}
	r.Harness = keepOrder(r.Harness, hs)
	if err := a.form(a.modelEffort(r.Harness, &r.Model, &r.Effort)...); err != nil {
		return "", config.Role{}, err
	}
	return pick, r, nil
}

func (a *app) harnessField(title string, hs *[]string) huh.Field {
	// A harnesses dir that cannot be listed offers the built-ins; check names its error.
	opts, _ := harness.Adapters.List(a.e.Home.Harnesses())
	for _, h := range *hs {
		if !slices.Contains(opts, h) {
			opts = append(opts, h)
		}
	}
	// huh v2.0.3 sizes an unset height to the options less the title, hiding the last one.
	return huh.NewMultiSelect[string]().Title(title).Options(huh.NewOptions(opts...)...).Height(len(opts) + 1).Value(hs)
}

func keepOrder(was, picked []string) config.Names {
	var out config.Names
	for _, h := range slices.Concat(was, picked) {
		if slices.Contains(picked, h) && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}

func (a *app) modelEffort(hs []string, model, effort *string) []huh.Field {
	var ads []*harness.Adapter
	for _, h := range hs {
		if ad, err := harness.Load(h, a.e.Home.Harnesses()); err == nil {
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
			opts = append(opts, huh.NewOption(esc.Strip(e), e))
		}
	}
	return []huh.Field{huh.NewInput().Title("Model (empty: none set)").Suggestions(slices.Compact(slices.Sorted(slices.Values(models)))).Value(model),
		huh.NewSelect[string]().Title("Effort").Options(opts...).Value(effort)}
}

func (a *app) form(fs ...huh.Field) error {
	// huh's footer lists a field's own keys only, so each key that ends a field names the way out.
	// Esc stays the filter's: huh's form would take it before the field does.
	km := huh.NewDefaultKeyMap()
	for _, k := range []*key.Binding{&km.Select.Next, &km.Select.Submit, &km.MultiSelect.Next, &km.MultiSelect.Submit, &km.Input.Next, &km.Input.Submit, &km.Confirm.Next, &km.Confirm.Submit} {
		k.SetHelp(k.Help().Key, k.Help().Desc+" • ctrl+c leave")
	}
	return huh.NewForm(huh.NewGroup(fs...)).WithKeyMap(km).WithAccessible(a.accessible).WithInput(a.in).WithOutput(a.out).Run()
}

// offer is the installed plugins neither active nor disabled for project, "" for the defaults.
func (a *app) offer(project string) ([]string, error) {
	c := a.e.Config
	disabled := c.Plugins.Disabled
	if project != "" {
		disabled = c.Projects[project].DisabledPlugins
	}
	ents, err := plugin.Entries(a.e.Home)
	if err != nil {
		return nil, fmt.Errorf("the plugins to offer: %w; make %s a readable dir", err, a.e.Home.Plugins())
	}
	var out []string
	for _, e := range ents {
		if n := e.Name(); e.IsDir() && !slices.Contains(a.e.Plugins.Active(project), n) && !slices.Contains(disabled, n) {
			out = append(out, n)
		}
	}
	return out, nil
}
