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
	"slices"
	"strings"

	"charm.land/huh/v2"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

func (a *app) configCmd() *cobra.Command {
	show := &cobra.Command{Use: "show", Short: "Print config.yaml as munsu reads it", Args: args(0, 0),
		RunE: func(*cobra.Command, []string) error { return a.configShow() }}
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

func (a *app) configShow() error {
	data, err := yaml.Marshal(a.e.Config)
	if err != nil {
		return err
	}
	var v map[string]any
	if err := yaml.Unmarshal(data, &v); err != nil {
		return err
	}
	path := a.e.Home.Path("config.yaml")
	a.emit(map[string]any{"path": path, "config": v}, func(w io.Writer) {
		fmt.Fprintf(w, "%s %s\n%s", ui.Bold("config"), path, highlightYAML(string(data)))
	})
	return nil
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
	if v == was && len(plugins) == 0 {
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
		if k == get(c) {
			return nil
		}
		set(c, k)
		after, err := yaml.Marshal(c)
		if err != nil {
			return err
		}
		return a.passesCheck(after, "fix them, then run munsu config edit again")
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

// configEditor opens a temp copy of config.yaml in the Human's editor and writes it back only
// if munsu check passes on it and config.yaml did not change meanwhile; a refused edit stays in
// the copy. A config that does not parse skips the --project check.
func (a *app) configEditor(project string) error {
	argv := strings.Fields(cmp.Or(os.Getenv("VISUAL"), os.Getenv("EDITOR")))
	if len(argv) == 0 {
		return errors.New("--editor opens $VISUAL or $EDITOR and neither is set; set one, or run munsu config edit")
	}
	path := a.e.Home.Path("config.yaml")
	before, err := readConfig(path)
	if err != nil {
		return fmt.Errorf("%w; make it a readable file, then run munsu config edit --editor", err)
	}
	if c, err := store.ParseConfig(a.e.Home, before); err == nil {
		if err := c.HasProject(project); err != nil {
			return err
		}
	}
	f, err := os.CreateTemp("", "munsu-config-*.yaml")
	if err == nil {
		_, err = f.Write(before)
		if err = cmp.Or(err, f.Close()); err != nil {
			os.Remove(f.Name())
		}
	}
	if err != nil {
		return fmt.Errorf("copy config.yaml for the editor: %w; config.yaml is unchanged; set TMPDIR to a writable dir, then run munsu config edit --editor", err)
	}
	cmd := exec.Command(argv[0], append(argv[1:], f.Name())...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = a.in, a.out, a.err
	if !a.tty {
		cmd.Stdout = a.err
	}
	if err := cmd.Run(); err != nil {
		os.Remove(f.Name())
		if errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("editor %s is not installed; set $VISUAL or $EDITOR to one that is, then run munsu config edit --editor", argv[0])
		}
		return fmt.Errorf("editor %s: %w; config.yaml is unchanged, run munsu config edit --editor again", argv[0], err)
	}
	after, err := os.ReadFile(f.Name())
	if err != nil {
		return fmt.Errorf("read the edit back: %w; config.yaml is unchanged, run munsu config edit --editor again", err)
	}
	changed := !bytes.Equal(before, after)
	if changed {
		if err := a.passesCheck(after, "your edit is kept in "+f.Name()+"; fix it there, copy it over config.yaml and run munsu check"); err != nil {
			return err
		}
		if same, err := writeIfSame(a.e.Home, before, after); err != nil {
			return fmt.Errorf("%w; config.yaml is unchanged and your edit is kept in %s; fix that, copy it over config.yaml and run munsu check", err, f.Name())
		} else if !same {
			return fmt.Errorf("config.yaml not written; it changed while you edited, and your edit is kept in %s; run munsu config edit --editor again and redo it there", f.Name())
		}
	}
	os.Remove(f.Name())
	a.edited(changed)
	return nil
}

// writeIfSame writes after as config.yaml under store.LockConfig only if config.yaml still
// holds before, and reports whether it did.
func writeIfSame(h store.Home, before, after []byte) (bool, error) {
	l, err := store.LockConfig(h)
	if err != nil {
		return false, err
	}
	defer l.Unlock()
	now, err := readConfig(h.Path("config.yaml"))
	if err != nil || !bytes.Equal(now, before) {
		return false, err
	}
	return true, store.WriteFile(h.Path("config.yaml"), after, 0o600)
}

// readConfig is config.yaml's bytes, nil when it does not exist.
func readConfig(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// passesCheck refuses data as config.yaml when munsu check would report an error for the home
// that it does not report with the current file.
func (a *app) passesCheck(data []byte, next string) error {
	old, _ := task.CheckFiles(a.e.Home)
	errs, _ := task.CheckConfig(a.e.Home, data)
	errs = slices.DeleteFunc(errs, func(e string) bool { return slices.Contains(old, e) })
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("config.yaml not written; munsu check would report new errors:\n%s\n%s", strings.Join(errs, "\n"), next)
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
