package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/worktree"
	"github.com/spf13/cobra"
)

// repoProject returns the git toplevel of the cwd and the recorded project with that path,
// or one whose path resolves to it: git resolves symlinks in the toplevel.
func (a *app) repoProject() (name, top string, err error) {
	top, err = a.e.Git("", nil).Run(context.Background(), "rev-parse", "--show-toplevel")
	for n, p := range a.e.Config.Projects {
		real, rerr := filepath.EvalSymlinks(p.Path)
		if err == nil && (p.Path == top || rerr == nil && real == top) {
			name = n
		}
	}
	return name, top, err
}

func optInLine(project string) string {
	return fmt.Sprintf("reader opt-in: project %s has no active isolation plugin, so its seats run unfenced with full credentials; writers start only with fence: off, and each reader role only with fence_roles: {<role>: off}", project)
}

func (a *app) initCmd() *cobra.Command {
	var project, host, wt, ly string
	var plugins []string
	c := &cobra.Command{Use: "init",
		Short: "Write config, project, host, provider, layout and plugins; idempotent", Args: args(0, 0),
		RunE: func(*cobra.Command, []string) error {
			was := a.e.Config.Defaults
			name, top, gerr := a.repoProject()
			add := gerr == nil && name == ""
			if add {
				name = cmp.Or(project, filepath.Base(top))
			}
			hv, wv, lv := cmp.Or(host, was.Host, pane.Detect()), cmp.Or(wt, was.Worktree, "direct"), cmp.Or(ly, was.Layout, "solo")
			if a.prompt {
				s := settings{offer: a.offer("")}
				if add && project == "" {
					s.name = &name
				}
				if was.Host == "" && host == "" {
					s.host = &hv
				}
				if was.Worktree == "" && wt == "" {
					s.worktree = &wv
				}
				if was.Layout == "" && ly == "" {
					s.layout = &lv
				}
				if plugins == nil {
					s.plugins = &plugins
				}
				if err := a.settingsForm(s); err != nil {
					return err
				}
			}
			// The watcher may have written config.yaml during the form, such as a quarantine.
			var now store.Config
			changed, err := store.UpdateConfig(a.e.Home, func(c *store.Config) error {
				d := &c.Defaults
				for _, k := range []struct {
					key      *string
					was, now string
				}{{&d.Host, was.Host, hv}, {&d.Worktree, was.Worktree, wv}, {&d.Layout, was.Layout, lv}} {
					if k.now != k.was {
						*k.key = k.now
					}
				}
				if c.Labels == nil {
					c.Labels = map[string]string{"lead": "general"}
				}
				if add {
					if c.Projects == nil {
						c.Projects = map[string]store.Project{}
					}
					c.Projects[name] = store.Project{Path: top}
				}
				now = *c
				return nil
			})
			if errors.Is(err, store.ErrNextStep) {
				return err
			}
			if err != nil {
				return fmt.Errorf("%w; fix that, then run munsu init again", err)
			}
			*a.e.Config = now
			for _, p := range plugins {
				if slices.Contains(now.Plugins.Enabled, p) && now.Plugins.Pins[p].Quarantine == "" {
					continue
				}
				if err := a.e.Plugins.Enable(p, ""); errors.Is(err, store.ErrNextStep) {
					return err
				} else if err != nil {
					return fmt.Errorf("%w; fix it, then run munsu plugin enable %s", err, p)
				}
				changed = true
			}
			var notes []string
			if gerr != nil {
				notes = append(notes, "not in a git repository: no project recorded; run munsu init inside one to add it")
			} else if iso, _ := a.e.Plugins.Isolation(a.e.Plugins.Active(name)); iso == "" {
				notes = append(notes, optInLine(name))
			}
			a.emit(map[string]any{"config": a.e.Home.Path("config.yaml"), "project": name, "host": hv, "worktree": wv, "layout": lv,
				"plugins": a.e.Config.Plugins.Enabled, "changed": changed, "notes": notes}, func(w io.Writer) {
				head := bold.Render("config")
				if changed {
					head = good.Render("wrote")
				}
				fmt.Fprintf(w, "%s %s\n%s%s%s%s%s%s%s%s\n", head, a.e.Home.Path("config.yaml"), dim.Render("project "), cmp.Or(name, "none"),
					dim.Render(", host "), hv, dim.Render(", provider "), wv, dim.Render(", layout "), lv)
				if !changed {
					fmt.Fprintln(w, dim.Render("nothing changed"))
				}
				for _, n := range notes {
					fmt.Fprintln(w, warn.Render(n))
				}
			})
			return nil
		}}
	c.Flags().StringVar(&project, "project", "", "project name (default: the repo directory name)")
	c.Flags().StringVar(&host, "host", "", "pane host: tmux or herdr (default: herdr when present)")
	c.Flags().StringVar(&wt, "worktree", "", "worktree provider (default: direct)")
	c.Flags().StringVar(&ly, "layout", "", "default layout (default: solo)")
	c.Flags().StringSliceVar(&plugins, "plugin", nil, "plugin to enable; repeatable")
	return c
}

type check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
	// Fix is the TTY hint for a failed check.
	Fix string `json:"-"`
}

func (a *app) doctorCmd() *cobra.Command {
	return &cobra.Command{Use: "doctor", Short: "Check tools, host, provider, every plugin's doctor, then stuck state", Args: args(0, 0),
		RunE: func(*cobra.Command, []string) error { return a.doctor(false, "") }}
}

// doctor runs the core checks unless pluginsOnly, then the doctor hook of every active
// plugin, or of only that one. A missing host binary refuses (§8).
func (a *app) doctor(pluginsOnly bool, only string) error {
	var cs []check
	var notes []string
	var refusal error
	c := a.e.Config
	projects := slices.Sorted(maps.Keys(c.Projects))
	if len(projects) == 0 {
		projects = []string{""}
	}
	if !pluginsOnly {
		for _, tool := range []string{"git", "ps", "lsof"} {
			_, err := exec.LookPath(tool)
			cs = append(cs, check{"tool " + tool, err == nil, errText(err), "install " + tool})
		}
		seen := map[string]bool{}
		for _, p := range projects {
			pc := c.Projects[p]
			host, wt := cmp.Or(pc.Host, c.Defaults.Host), cmp.Or(pc.Worktree, c.Defaults.Worktree, "direct")
			if !seen["host "+host] {
				seen["host "+host] = true
				_, err := a.e.Host(host)
				if errors.Is(err, pane.ErrNotInstalled) {
					refusal = fmt.Errorf("%w, or set host with munsu config edit, then run munsu doctor", err)
				} else if err != nil {
					refusal = fmt.Errorf("pane host %s is missing: %v; install it or set host in config.yaml, then run munsu doctor", host, err)
				}
				cs = append(cs, check{"host " + host, err == nil, errText(err), "install " + host + " or set host with munsu config edit"})
			}
			_, ok := worktree.Core(wt, worktree.Git{})
			if !ok {
				_, ok = a.e.Plugins.Provider(wt, p, "", a.e.Plugins.Active(p))
			}
			cs = append(cs, check{"provider " + wt + " for project " + p, ok, map[bool]string{false: "no core provider or enabled plugin has this name"}[ok],
				"munsu plugin enable " + wt + " or set worktree with munsu config edit"})
			if iso, _ := a.e.Plugins.Isolation(a.e.Plugins.Active(p)); iso == "" && p != "" {
				notes = append(notes, optInLine(p))
			}
		}
	}
	enabled := false
	for _, p := range projects {
		active := slices.DeleteFunc(a.e.Plugins.Active(p), func(n string) bool { return only != "" && n != only })
		enabled = enabled || len(active) > 0
		for _, r := range a.e.Plugins.Run(context.Background(), active, plugin.Call{Hook: "doctor", Event: task.NewUUID() + "/doctor/run", Project: p,
			Context: map[string]any{"project": p, "primary": c.Projects[p].Path}}) {
			detail := strings.Join(append(r.Checks, r.Refuse, errText(r.Failed)), "; ")
			cs = append(cs, check{"plugin " + r.Plugin + " for project " + p, r.OK && r.Failed == nil, strings.Trim(plugin.Strip(detail), "; "), ""})
		}
	}
	for _, s := range a.e.Plugins.List() {
		if s.State == "quarantined" && (only == "" || s.Name == only) {
			cs = append(cs, check{"plugin " + s.Name + " quarantined", false, s.Cause + "; clear it with munsu plugin enable " + s.Name, ""})
		}
	}
	if s, err := a.snapshot("", ""); err == nil && s.Unconfined {
		notes = append(notes, unconfinedLine)
	}
	failed := 0
	for _, ch := range cs {
		if !ch.OK {
			failed++
		}
	}
	if pluginsOnly && failed > 0 {
		s, them := "s", "them"
		if failed == 1 {
			s, them = "", "it"
		}
		refusal = fmt.Errorf("plugin doctor found %d failed check%s; fix %s, then run munsu plugin doctor%s", failed, s, them, map[bool]string{true: " " + plugin.Strip(only)}[only != ""])
	}
	fs := []task.Finding{}
	if !pluginsOnly {
		found, err := task.Diagnose(a.e)
		if len(found) > 0 {
			fs, err = found, fmt.Errorf("doctor found %d stuck state%s; run the next command of each", len(found), map[bool]string{true: "s"}[len(found) != 1])
		}
		refusal = cmp.Or(refusal, err)
	}
	a.emit(map[string]any{"checks": cs, "findings": fs, "notes": notes}, func(w io.Writer) {
		empty := len(cs)+len(fs) == 0
		switch {
		case empty && only != "" && enabled:
			fmt.Fprintln(w, dim.Render("plugin "+plugin.Strip(only)+" has no doctor check"))
		case empty && only != "":
			fmt.Fprintln(w, dim.Render("plugin "+plugin.Strip(only)+" is not enabled"))
		case empty && enabled:
			fmt.Fprintln(w, dim.Render("no enabled plugin has a doctor check"))
		case empty:
			fmt.Fprintln(w, dim.Render("no plugins enabled"))
		default:
			t := plainTable("", "CHECK", "DETAIL", "FIX")
			for _, ch := range cs {
				if ch.OK {
					t.Row(good.Render("ok"), ch.Name, dim.Render(ch.Detail), "")
				} else {
					t.Row(bad.Render("FAIL"), ch.Name, ch.Detail, ch.Fix)
				}
			}
			for _, f := range fs {
				t.Row(bad.Render("STUCK"), f.Kind, plugin.Strip(f.Detail), plugin.Strip(f.Next))
			}
			fmt.Fprintln(w, t.String())
			sum := fmt.Sprintf("%d ok, %d failed, %d stuck", len(cs)-failed, failed, len(fs))
			if failed+len(fs) == 0 {
				fmt.Fprintln(w, good.Render(sum))
			} else {
				fmt.Fprintln(w, bad.Render(sum))
			}
		}
		for _, n := range notes {
			fmt.Fprintln(w, warn.Render(n))
		}
	})
	return refusal
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

type plain struct{ *table.Table }

func (t plain) String() string { return trimRows(t.Table.String()) }

// plainTable is a borderless table with a dim header row.
func plainTable(head ...string) plain {
	return plain{table.New().BorderTop(false).BorderBottom(false).BorderLeft(false).BorderRight(false).BorderHeader(false).BorderColumn(false).
		StyleFunc(func(row, col int) lipgloss.Style {
			st := lipgloss.NewStyle().PaddingRight(2)
			if col == len(head)-1 {
				st = st.PaddingRight(0)
			}
			if row == table.HeaderRow {
				return st.Inherit(dim)
			}
			return st
		}).Headers(head...)}
}
