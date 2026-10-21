package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

func group(use, short string, cmds ...*cobra.Command) *cobra.Command {
	c := &cobra.Command{Use: use, Short: short, Args: args(0, 0)}
	c.AddCommand(cmds...)
	return c
}

// list prints names as a JSON array or one per line.
func (a *app) list(names []string, line func(string) string) {
	a.emit(names, func(w io.Writer) {
		for _, n := range names {
			fmt.Fprintln(w, line(n))
		}
	})
}

// show prints v as YAML on a TTY, or {"name", "yaml"}.
func (a *app) show(name string, v any) error {
	y, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	a.emit(map[string]string{"name": name, "yaml": string(y)}, func(w io.Writer) { fmt.Fprint(w, string(y)) })
	return nil
}

func (a *app) layoutCmd() *cobra.Command {
	dir := func() string { return a.e.Home.Path("layouts") }
	return group("layout", "Layouts",
		&cobra.Command{Use: "list", Short: "List layouts", Args: args(0, 0), RunE: func(*cobra.Command, []string) error {
			a.list(layout.List(dir()), func(n string) string { return n })
			return nil
		}},
		&cobra.Command{Use: "show <name>", Short: "Show a layout", Args: args(1, 1), RunE: func(_ *cobra.Command, as []string) error {
			l, err := layout.Load(as[0], dir())
			if err != nil {
				return fmt.Errorf("%w; list layouts with munsu layout list", err)
			}
			return a.show(as[0], l)
		}})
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
		&cobra.Command{Use: "list", Short: "List adapters and their live passes", Args: args(0, 0), RunE: func(*cobra.Command, []string) error {
			v, err := harness.LoadVerified(a.e.Home)
			if err != nil {
				return err
			}
			a.list(harness.List(dir()), func(n string) string {
				var p []string
				for _, r := range v.Rows {
					if r.Harness == n {
						p = append(p, fmt.Sprintf("%s %s/%s %s", r.Version, r.Provider, r.Level, r.Date))
					}
				}
				if len(p) == 0 {
					return n + "  " + warn.Render("no live pass; run munsu harness verify "+n)
				}
				return n + "  " + good.Render(strings.Join(p, ", "))
			})
			return nil
		}},
		&cobra.Command{Use: "show <name>", Short: "Show an adapter and its live passes", Args: args(1, 1), RunE: func(_ *cobra.Command, as []string) error {
			ad, err := harness.Load(as[0], dir())
			if err != nil {
				return fmt.Errorf("%w; list adapters with munsu harness list", err)
			}
			rows, err := passes(as[0])
			if err != nil {
				return err
			}
			return a.show(as[0], map[string]any{"adapter": ad, "verified": rows})
		}},
		a.verifyCmd())
}

func (a *app) verifyCmd() *cobra.Command {
	var project, ly string
	c := &cobra.Command{Use: "verify <name> [--project P] [--layout L]", Short: "Run an adapter's live pass", Args: args(1, 1), RunE: func(_ *cobra.Command, as []string) error {
		if project == "" {
			project, _, _ = a.repoProject()
		}
		ps, err := task.Verify(a.e, project, ly, as[0])
		if ps == nil {
			return err
		}
		a.emit(ps, func(w io.Writer) {
			for _, p := range ps {
				fmt.Fprintf(w, "%s %s %s/%s %s\n", bold.Render(p.Harness), p.Version, p.Provider, p.Level, dim.Render(p.Seat))
				for _, c := range p.Checks {
					mark := good.Render("pass")
					if !c.OK {
						mark = bad.Render("fail") + " " + plugin.Strip(c.Why)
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
		c := &cobra.Command{Use: use + " <name> [--project P]", Short: short, Args: args(1, 1), RunE: func(_ *cobra.Command, as []string) error {
			if err := f(a.e.Plugins, as[0], project); err != nil {
				return err
			}
			a.emit(map[string]string{"plugin": as[0], "project": project, "state": use + "d"}, func(w io.Writer) {
				fmt.Fprintf(w, "plugin %s %sd\n", as[0], use)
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
					fmt.Fprintf(w, "%s %s %s %s\n", s.Name, dim.Render("project "+s.Project), s.State, s.Cause)
				}
				if len(l) == 0 {
					fmt.Fprintln(w, dim.Render("no plugins; install one in ~/.munsu/plugins/<name>/, then run munsu plugin enable <name>"))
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
