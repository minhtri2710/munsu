package cli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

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
	c := &cobra.Command{Use: use, Short: short, Args: args(0, 0)}
	c.AddCommand(cmds...)
	return c
}

// show prints v as highlighted YAML on a TTY, or as one JSON object with v's YAML keys.
func (a *app) show(v any) error {
	y, err := yaml.Marshal(v)
	var obj any
	if err == nil {
		err = yaml.Unmarshal(y, &obj)
	}
	if err != nil {
		return err
	}
	a.emit(obj, func(w io.Writer) { fmt.Fprint(w, highlightYAML(string(y))) })
	return nil
}

var yamlKey = regexp.MustCompile(`^(\s*(?:- )*)([^\s#'"-][^:]*|'[^']*'|"[^"]*"):(\s|$)`)

// highlightYAML strips control bytes from s and styles its keys, list dashes and comments.
func highlightYAML(s string) string {
	lines := strings.SplitAfter(plugin.Strip(s), "\n")
	for i, l := range lines {
		body := strings.TrimLeft(l, " ")
		switch {
		case strings.HasPrefix(body, "#"):
			lines[i] = l[:len(l)-len(body)] + ui.Dim(body)
		case yamlKey.MatchString(l):
			m := yamlKey.FindStringSubmatchIndex(l)
			lines[i] = ui.Dim(l[:m[3]]) + ui.Bold(l[m[4]:m[5]]) + ui.Dim(":") + l[m[5]+1:]
		case strings.HasPrefix(body, "- "):
			lines[i] = l[:len(l)-len(body)] + ui.Dim("-") + body[1:]
		}
	}
	return strings.Join(lines, "")
}

func (a *app) layoutCmd() *cobra.Command {
	dir := func() string { return a.e.Home.Path("layouts") }
	return group("layout", "Layouts",
		&cobra.Command{Use: "list", Short: "List layouts", Args: args(0, 0), RunE: func(*cobra.Command, []string) error {
			names := layout.List(dir())
			a.emit(names, func(w io.Writer) { fmt.Fprintln(w, layoutTable(names, dir())) })
			return nil
		}},
		&cobra.Command{Use: "show <name>", Short: "Show a layout", Args: args(1, 1), RunE: func(_ *cobra.Command, as []string) error {
			l, err := layout.Load(as[0], dir())
			if errors.Is(err, layout.ErrNoLayout) {
				return err
			}
			if err != nil {
				return fmt.Errorf("%w; fix it, then run munsu check", err)
			}
			return a.show(l)
		}})
}

// layoutTable shows each layout's source (built-in, a user file, or a user file shadowing the
// built-in of that name), writer seats, harnesses and roles, then why each invalid one fails.
func layoutTable(names []string, dir string) string {
	builtins := layout.List("")
	t := plainTable("NAME", "SOURCE", "WRITERS", "HARNESSES", "ROLES")
	var errs []string
	for _, n := range names {
		src := "built-in"
		if _, err := os.Stat(filepath.Join(dir, n+".yaml")); err == nil {
			src = "user"
			if slices.Contains(builtins, n) {
				src = "user, shadows built-in"
			}
		}
		l, err := layout.Load(n, dir)
		if err != nil {
			t.Row(ui.Bold(plugin.Strip(n)), ui.Dim(src), ui.Bad("invalid"), "", "")
			errs = append(errs, "\n"+ui.Bad(plugin.Strip(err.Error())+"; fix it, then run munsu check"))
			continue
		}
		var hs []string
		writers := 0
		for _, r := range l.Roles {
			for _, h := range r.Harness {
				if !slices.Contains(hs, h) {
					hs = append(hs, h)
				}
			}
			if r.Access == "write" {
				writers += r.Count
			}
		}
		slices.Sort(hs)
		t.Row(ui.Bold(plugin.Strip(n)), ui.Dim(src), strconv.Itoa(writers), plugin.Strip(strings.Join(hs, ", ")),
			plugin.Strip(strings.Join(slices.Sorted(maps.Keys(l.Roles)), ", ")))
	}
	return t.String() + strings.Join(errs, "")
}

func (a *app) harnessCmd() *cobra.Command {
	dir := func() string { return a.e.Home.Path("harnesses") }
	passes := func(name string) ([]harness.VerifiedRow, error) {
		v, err := harness.LoadVerified(a.e.Home)
		if err != nil {
			return nil, err
		}
		rows := []harness.VerifiedRow{}
		for _, r := range v.Rows {
			if r.Harness == name {
				rows = append(rows, r)
			}
		}
		return rows, nil
	}
	return group("harness", "Adapters and live passes",
		&cobra.Command{Use: "list", Short: "List adapters, their versions and live passes", Args: args(0, 0), RunE: func(*cobra.Command, []string) error {
			v, err := harness.LoadVerified(a.e.Home)
			if err != nil {
				return err
			}
			names := harness.List(dir())
			needs, needErr := map[string][]task.Need{}, error(nil)
			for _, n := range names {
				if a.tty && needErr == nil {
					needs[n], needErr = task.Needs(a.e, n)
				}
			}
			a.emit(names, func(w io.Writer) {
				lines := make([]strings.Builder, len(names))
				var wg sync.WaitGroup
				for i, n := range names {
					wg.Go(func() { a.harnessLines(&lines[i], n, dir(), v, needs[n]) })
				}
				wg.Wait()
				for i := range lines {
					fmt.Fprint(w, lines[i].String())
				}
				if needErr != nil {
					fmt.Fprintln(w, ui.Bad(needErr.Error()))
				}
			})
			return nil
		}},
		&cobra.Command{Use: "show <name>", Short: "Show an adapter and its live passes", Args: args(1, 1), RunE: func(_ *cobra.Command, as []string) error {
			ad, err := harness.Load(as[0], dir())
			if errors.Is(err, harness.ErrNoHarness) {
				return err
			}
			if err != nil {
				return fmt.Errorf("%w; fix it, then run munsu check", err)
			}
			rows, err := passes(as[0])
			if err != nil {
				return err
			}
			return a.show(map[string]any{"adapter": ad, "verified": rows})
		}},
		a.verifyCmd())
}

// harnessLines prints adapter n: its installed version and min_version, each live pass, and
// what the §7 start gate says for each provider and level a configured project's layout needs.
func (a *app) harnessLines(w io.Writer, n, dir string, v *harness.Verified, needs []task.Need) {
	ad, err := harness.Load(n, dir)
	if err != nil {
		fmt.Fprintf(w, "%s  %s\n", ui.Bold(n), ui.Bad(err.Error()+"; fix it, then run munsu check"))
		return
	}
	ver, err := ad.Version()
	head := ui.Good(ver)
	var pe *fs.PathError
	switch {
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		head = ui.Warn("not installed") + ui.Dim("; install "+plugin.Strip(ad.VersionCmd[0]))
	case errors.As(err, &pe):
		head = ui.Warn(plugin.Strip(strings.Join(ad.VersionCmd, " ") + ": " + pe.Err.Error()))
	case err != nil:
		head = ui.Warn(plugin.Strip(err.Error()))
	}
	if ad.MinVersion != "" {
		head += ui.Dim("  min_version " + ad.MinVersion)
	}
	fmt.Fprintf(w, "%s  %s\n", ui.Bold(n), head)
	passed := false
	for _, r := range v.Rows {
		if r.Harness == n {
			mark := ui.Good("pass")
			if r.Version != ver {
				mark = ui.Dim("pass")
			}
			fmt.Fprintf(w, "  %s %s %s/%s %s\n", mark, r.Version, r.Provider, r.Level, ui.Dim(r.Date))
			passed = true
		}
	}
	var seen []string
	for _, nd := range needs {
		if ver == "" {
			break
		}
		msg, err := ad.Check(v, ver, nd.Provider, nd.Level)
		style := ui.Warn
		if err != nil {
			msg, style = err.Error(), ui.Bad
		}
		if msg != "" && !slices.Contains(seen, msg) {
			seen = append(seen, msg)
			fmt.Fprintf(w, "  %s\n", style(fmt.Sprintf("project %s, %s/%s: %s", nd.Project, nd.Provider, nd.Level, msg)))
		}
	}
	if !passed && len(needs) == 0 {
		fmt.Fprintf(w, "  %s\n", ui.Warn("no live pass; run munsu harness verify "+n))
	}
}

func (a *app) verifyCmd() *cobra.Command {
	var project, ly string
	c := &cobra.Command{Use: "verify <name>", Short: "Run an adapter's live pass", Args: args(1, 1), RunE: func(_ *cobra.Command, as []string) error {
		if project == "" {
			project, _, _ = a.repoProject()
		}
		var ps []task.Pass
		err := a.spin("munsu harness verify "+as[0]+": spawning seats and running the live checks", func() (err error) {
			ps, err = task.Verify(a.e, project, ly, as[0])
			return err
		})
		if ps == nil {
			return err
		}
		a.emit(ps, func(w io.Writer) {
			for _, p := range ps {
				fmt.Fprintf(w, "%s %s %s/%s %s\n", ui.Bold(p.Harness), p.Version, p.Provider, p.Level, ui.Dim(p.Seat))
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
			a.emit(map[string]string{"plugin": as[0], "project": project, "state": use + "d"}, func(w io.Writer) {
				scope := " for " + map[bool]string{true: "all projects", false: "project " + plugin.Strip(project)}[project == ""]
				line := ui.Good("enabled") + ui.Dim(scope+"; check it with munsu plugin doctor "+n)
				if use == "disable" {
					line = ui.Dim("disabled" + scope)
				}
				fmt.Fprintf(w, "plugin %s %s\n", ui.Bold(n), line)
			})
			return nil
		}}
		c.Flags().StringVar(&project, "project", "", "one project only")
		return c
	}
	return group("plugin", "Plugins",
		&cobra.Command{Use: "list", Short: "List plugins and their state", Args: args(0, 0), RunE: func(*cobra.Command, []string) error {
			l := a.e.Plugins.List()
			if l == nil {
				l = []plugin.Status{}
			}
			a.emit(l, func(w io.Writer) {
				for _, s := range l {
					state := map[string]string{"enabled": ui.Good(s.State), "disabled": ui.Dim(s.State)}[s.State]
					if state == "" {
						state = ui.Bad(s.State) + " " + plugin.Strip(s.Cause) + ui.Dim("; fix it, then run munsu plugin enable "+s.Name)
					}
					fmt.Fprintf(w, "%s  %s  %s\n", ui.Bold(s.Name), ui.Dim(map[bool]string{true: "all projects", false: "project " + s.Project}[s.Project == ""]), state)
				}
				if len(l) == 0 {
					fmt.Fprintln(w, ui.Dim("no plugins; install one in ~/.munsu/plugins/<name>/, then run munsu plugin enable <name>"))
				}
			})
			return nil
		}},
		toggle("enable", "Enable a plugin and pin it", (*plugin.Host).Enable),
		toggle("disable", "Disable a plugin", (*plugin.Host).Disable),
		&cobra.Command{Use: "doctor [<name>]", Short: "Run the plugins' doctor hooks", Args: args(0, 1), RunE: func(_ *cobra.Command, as []string) error {
			return a.doctor(true, strings.Join(as, ""))
		}})
}
