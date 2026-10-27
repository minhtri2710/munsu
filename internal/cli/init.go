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

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/minhtri2710/munsu/internal/worktree"
	"github.com/spf13/cobra"
)

// repoProject returns the git toplevel of the cwd and the recorded project with that path.
func (a *app) repoProject() (name, top string, err error) {
	top, err = a.e.Git("", nil).Run(context.Background(), "rev-parse", "--show-toplevel")
	for n, p := range a.e.Config.Projects {
		if err == nil && atTop(p.Path, top) {
			name = n
		}
	}
	return name, top, err
}

// atTop reports whether path is the git toplevel top or resolves to it: git resolves symlinks
// in the toplevel.
func atTop(path, top string) bool {
	real, err := filepath.EvalSymlinks(path)
	return path == top || err == nil && real == top
}

// optInLine is the reader opt-in note for projects, which have no active isolation plugin, with
// the steps for writers and the reader roles in readers that still lack an opt-in.
func optInLine(e task.Env, projects []string, readers []string) string {
	subject, verb, its := "project "+projects[0], "has", "its"
	if len(projects) > 1 {
		subject, verb, its = "projects "+strings.Join(projects, ", "), "have", "their"
	}
	line := fmt.Sprintf("reader opt-in: %s %s no active isolation plugin, so %s seats run unfenced with full credentials", subject, verb, its)
	if steps := optInSteps(e, projects, readers); steps != "" {
		line += "; " + steps
	}
	return line
}

// optInSteps names the init flags that opt in writers, while those of one of the projects lack
// their opt-in, and the reader roles in readers: the project's name when there is one, else the
// <project> placeholder. It is empty when nothing needs an opt-in.
func optInSteps(e task.Env, projects []string, readers []string) string {
	p := "<project>"
	if len(projects) == 1 {
		p = projects[0]
	}
	var steps []string
	if slices.ContainsFunc(projects, func(n string) bool { return !task.WritersOptedIn(e, n) }) {
		steps = append(steps, fmt.Sprintf("writers start only with munsu init --project %s --fence off", p))
	}
	if len(readers) > 0 {
		flags := make([]string, len(readers))
		for i, r := range readers {
			flags[i] = "--fence-role " + r + "=off"
		}
		role, verb := "reader role "+readers[0], "starts "
		if len(readers) > 1 {
			role, verb = "reader roles "+strings.Join(readers, ", "), "start "
		}
		if len(steps) > 0 {
			role, verb = "and "+role, ""
		}
		steps = append(steps, fmt.Sprintf("%s %sonly with munsu init --project %s %s", role, verb, p, strings.Join(flags, " ")))
	}
	return strings.Join(steps, ", ")
}

// unfencedLine is the note for a project whose recorded opt-ins run seats unfenced under an
// active isolation plugin; it is empty when pc records none.
func unfencedLine(project string, pc store.Project) string {
	var on []string
	if pc.Fence == "off" {
		on = append(on, "writers (fence: off)")
	}
	var roles []string
	for _, r := range slices.Sorted(maps.Keys(pc.FenceRoles)) {
		if pc.FenceRoles[r] == "off" {
			roles = append(roles, r)
		}
	}
	if len(roles) > 0 {
		on = append(on, "roles "+strings.Join(roles, ", ")+" (fence_roles: off)")
	}
	if len(on) == 0 {
		return ""
	}
	return fmt.Sprintf("unfenced opt-in: project %s runs %s unfenced with full credentials", project, strings.Join(on, " and "))
}

func (a *app) initCmd() *cobra.Command {
	var project, host, wt, ly, fence string
	var fenceRoles map[string]string
	var plugins, drop []string
	c := &cobra.Command{Use: "init",
		Short: "Write config, project, host, provider, layout and plugins; idempotent", Args: args(0, 0),
		RunE: func(*cobra.Command, []string) error {
			was := a.e.Config.Defaults
			repo, top, gerr := a.repoProject()
			name, add := repo, false
			_, recorded := a.e.Config.Projects[project]
			switch {
			case project != "" && recorded:
				name = project
			case project != "" && gerr != nil:
				return fmt.Errorf("project %s is not recorded and this directory is not a git repository; run munsu init --project %s inside its repository", project, project)
			case project != "" && repo != "":
				return fmt.Errorf("this repository is already project %s; run munsu init --project %s to change it", repo, repo)
			case project != "" || gerr == nil && repo == "":
				name, add = cmp.Or(project, filepath.Base(top)), true
			}
			// With --project the flags set that project; otherwise they set the defaults.
			dh, dw, dl := host, wt, ly
			if project != "" {
				dh, dw, dl = "", "", ""
			}
			hv, wv, lv := cmp.Or(dh, was.Host, pane.Detect()), cmp.Or(dw, was.Worktree, "direct"), cmp.Or(dl, was.Layout, "solo")
			if a.prompt {
				s := settings{offer: a.offer("")}
				if project == "" {
					if add {
						s.name = &name
					}
					if was.Host == "" && dh == "" {
						s.host = &hv
					}
					if was.Worktree == "" && dw == "" {
						s.worktree = &wv
					}
					if was.Layout == "" && dl == "" {
						s.layout = &lv
					}
				}
				if plugins == nil {
					s.plugins = &plugins
				}
				if err := a.settingsForm(s); err != nil {
					return err
				}
			}
			if fence != "" || len(fenceRoles) > 0 {
				if err := a.checkFence(name, fence, fenceRoles, plugins); err != nil {
					return err
				}
			}
			// The watcher may have written config.yaml during the form, such as a quarantine.
			var now store.Config
			changed := false
			write := func(change func(*store.Config) error) error {
				wrote, err := store.UpdateConfig(a.e.Home, func(c *store.Config) error {
					if err := change(c); err != nil {
						return err
					}
					now = *c
					return nil
				})
				if errors.Is(err, store.ErrUpdateConfig) && !errors.Is(err, store.ErrNextStep) {
					return fmt.Errorf("%w; fix that, then run munsu init again", err)
				}
				changed = changed || wrote
				if err == nil {
					*a.e.Config = now
				}
				return err
			}
			if err := write(func(c *store.Config) error {
				// Under the config lock, so layout rm cannot remove the layout before it is recorded.
				if ldir := a.e.Home.Path("layouts"); ly != "" && !slices.Contains(layout.List(ldir), ly) {
					return fmt.Errorf("--layout %q names no built-in or user layout in %s/; pick one from munsu layout list", ly, ldir)
				}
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
				if name != "" {
					pc := c.Projects[name]
					if add {
						if p, ok := c.Projects[name]; ok && p.Path != top {
							return fmt.Errorf("project %s already records %s; pass --project with another name", name, p.Path)
						}
						pc = store.Project{Path: top}
					} else if err := c.HasProject(name); err != nil {
						return err
					}
					if project != "" {
						pc.Host, pc.Worktree, pc.Layout = cmp.Or(host, pc.Host), cmp.Or(wt, pc.Worktree), cmp.Or(ly, pc.Layout)
					}
					if c.Projects == nil {
						c.Projects = map[string]store.Project{}
					}
					c.Projects[name] = pc
				}
				return nil
			}); err != nil {
				return err
			}
			// Plugins are enabled before the fence is recorded, so a plugin that cannot be
			// enabled never leaves a fence behind.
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
			if err := write(func(c *store.Config) error {
				// Without a project only a drop gets here; checkFence refused the rest.
				if name == "" || fence == "" && len(fenceRoles) == 0 && len(drop) == 0 {
					return nil
				}
				if err := c.HasProject(name); err != nil {
					return err
				}
				pc := c.Projects[name]
				for _, r := range drop {
					if _, ok := pc.FenceRoles[r]; !ok {
						notes = append(notes, fmt.Sprintf("nothing dropped for role %s: project %s has no fence_roles entry for it", r, name))
					}
				}
				pc.Fence = cmp.Or(fence, pc.Fence)
				if len(fenceRoles) > 0 && pc.FenceRoles == nil {
					pc.FenceRoles = map[string]string{}
				}
				maps.Copy(pc.FenceRoles, fenceRoles)
				for _, r := range drop {
					delete(pc.FenceRoles, r)
				}
				c.Projects[name] = pc
				return nil
			}); err != nil {
				return err
			}
			if name == "" && len(drop) > 0 {
				notes = append(notes, "nothing dropped: --drop-fence-role needs a project and this directory is not a git repository; run munsu init --project NAME --drop-fence-role ROLE")
			}
			pc := now.Projects[name]
			if recorded && gerr == nil && !atTop(pc.Path, top) {
				notes = append(notes, fmt.Sprintf("project %s keeps its recorded path %s, not this repository %s; to move it, edit its path with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor", name, pc.Path, top))
			}
			if name == "" {
				notes = append(notes, "not in a git repository: no project recorded; run munsu init inside one to add it")
			} else if iso, _ := a.e.Plugins.Isolation(a.e.Plugins.Active(name)); iso == "" {
				if readers := task.UnoptedReaders(a.e, name); optInSteps(a.e, []string{name}, readers) != "" {
					notes = append(notes, optInLine(a.e, []string{name}, readers))
				}
			} else if line := unfencedLine(name, pc); line != "" {
				notes = append(notes, line)
			}
			if pc.FenceRoles == nil {
				pc.FenceRoles = map[string]string{}
			}
			hv, wv, lv = cmp.Or(pc.Host, hv), cmp.Or(pc.Worktree, wv), cmp.Or(pc.Layout, lv)
			a.emit(map[string]any{"config": a.e.Home.Path("config.yaml"), "project": name, "host": hv, "worktree": wv, "layout": lv,
				"fence": pc.Fence, "fence_roles": pc.FenceRoles,
				"plugins": names(a.e.Config.Plugins.Enabled), "changed": changed, "notes": notes}, func(w io.Writer) {
				head := ui.Bold("config")
				if changed {
					head = ui.Good("wrote")
				}
				fmt.Fprintf(w, "%s %s\n%s%s%s%s%s%s%s%s\n", head, a.e.Home.Path("config.yaml"), ui.Dim("project "), cmp.Or(name, "none"),
					ui.Dim(", host "), hv, ui.Dim(", provider "), wv, ui.Dim(", layout "), lv)
				if !changed {
					fmt.Fprintln(w, ui.Dim("nothing changed"))
				}
				for _, n := range notes {
					fmt.Fprintln(w, ui.Warn(n))
				}
			})
			return nil
		}}
	c.Flags().StringVar(&project, "project", "", "project to set up (default: the repo directory name); --host, --worktree and --layout then write that project, not the defaults")
	c.Flags().StringVar(&host, "host", "", "pane host: tmux or herdr (default: herdr when present)")
	c.Flags().StringVar(&wt, "worktree", "", "worktree provider (default: direct)")
	c.Flags().StringVar(&ly, "layout", "", "layout (default: solo)")
	c.Flags().StringVar(&fence, "fence", "", "the project's fence level: off, or a level of its isolation plugin; off runs its writers unfenced with full credentials")
	c.Flags().StringToStringVar(&fenceRoles, "fence-role", nil, "ROLE=LEVEL entry of the project's fence_roles, with the levels of --fence; ROLE=off lets that role run unfenced; repeatable")
	c.Flags().StringSliceVar(&drop, "drop-fence-role", nil, "ROLE whose fence_roles entry to remove; the role then takes the strictest of the project's fence and its layout's, so a writer role can run unfenced under --fence off; wins over --fence-role; repeatable")
	c.Flags().StringSliceVar(&plugins, "plugin", nil, "plugin to enable; repeatable")
	return c
}

// checkFence refuses --fence and --fence-role values outside plugin.Host.FenceLevels, the levels
// of the plugins that are active once this init call enables its --plugin values.
func (a *app) checkFence(project, fence string, roles map[string]string, enabling []string) error {
	if project == "" {
		return errors.New("--fence and --fence-role set a project's fence; run munsu init inside a git repository, or pass --project NAME")
	}
	valid := a.e.Plugins.FenceLevels(project, enabling...)
	check := func(flag, level string) error {
		if level != "" && !slices.Contains(valid, level) {
			return fmt.Errorf("%s: %q is not one of %s for project %s; pick one of them, or enable an isolation plugin that declares it", flag, level, strings.Join(valid, ", "), project)
		}
		return nil
	}
	if err := check("--fence", fence); err != nil {
		return err
	}
	for _, r := range slices.Sorted(maps.Keys(roles)) {
		if r == "" || roles[r] == "" {
			return errors.New("--fence-role takes ROLE=LEVEL, such as scout=off")
		}
		if err := check("--fence-role "+r, roles[r]); err != nil {
			return err
		}
	}
	return nil
}

type check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
	// Fix is the next command of a failed check.
	Fix string `json:"fix,omitempty"`
	// group is the TTY panel; label and meta name the row in it.
	group, label, meta string
}

const paneChecksSkipped = "pane checks skipped: a seat cannot reach munsu's pane server"

func (a *app) doctorCmd() *cobra.Command {
	return &cobra.Command{Use: "doctor", Short: "Check tools, host, provider, every plugin's doctor, then stuck state", Args: args(0, 0), Annotations: map[string]string{configOptional: configReports},
		RunE: func(*cobra.Command, []string) error { return a.doctor(false, "") }}
}

// doctor runs the core checks unless pluginsOnly, then the doctor hook of every active
// plugin, or of only that one. A missing host binary refuses (§8); any other failed check
// or stuck state exits non-zero too, and the notes never do.
func (a *app) doctor(pluginsOnly bool, only string) error {
	cs, notes := []check{}, []string{}
	var unfenced []string
	var refusal error
	c := a.e.Config
	var projects []string
	if c != nil {
		projects = slices.Sorted(maps.Keys(c.Projects))
		if len(projects) == 0 {
			projects = []string{""}
		}
	}
	skipped := ""
	if !pluginsOnly {
		for _, tool := range []string{"git", "ps", "lsof"} {
			_, err := exec.LookPath(tool)
			cs = append(cs, check{Name: "tool " + tool, OK: err == nil, Detail: errText(err), Fix: "install " + tool, group: "Tools", label: tool})
		}
		if a.cfgErr != nil {
			skipped = "host, provider, plugin and fence checks skipped: " + configDoesNotLoad
			notes = append(notes, skipped)
			cs = append(cs, check{Name: "config", Detail: plugin.Strip(a.cfgErr.Error()), Fix: a.configStep(), group: "Config", label: "config.yaml"})
		}
		if c != nil {
			if errs := task.PromptErrors(a.e.Home, c); len(errs) > 0 {
				causes := make([]string, len(errs))
				for i, e := range errs {
					causes[i] = strings.TrimSuffix(e, "; "+task.NoPromptStep)
				}
				fix := "add the file to prompts/ or drop the entry with " + task.EditConfig + ", then run munsu check"
				if a.e.Seat != "" {
					fix = "tell the lead with munsu send lead TEXT"
				}
				cs = append(cs, check{Name: "prompts", Detail: plugin.Strip(strings.Join(causes, "; ")), Fix: fix, group: "Config", label: "prompts"})
			}
			if refs := task.DanglingLayouts(c, layout.List(a.e.Home.Path("layouts"))); len(refs) > 0 {
				fix := task.DanglingLayoutStep + ", then run munsu check"
				if a.e.Seat != "" {
					fix = "tell the lead with munsu send lead TEXT"
				}
				cs = append(cs, check{Name: "layouts", Detail: plugin.Strip(strings.Join(refs, "; ")), Fix: fix, group: "Config", label: "layouts"})
			}
		}
		seen := map[string]bool{}
		for _, p := range projects {
			pc := c.Projects[p]
			host, wt := cmp.Or(pc.Host, c.Defaults.Host), cmp.Or(pc.Worktree, c.Defaults.Worktree, "direct")
			if !seen["host "+host] {
				seen["host "+host] = true
				if host == "" {
					refusal = errors.New("no pane host is set; run munsu init, then run munsu doctor")
					cs = append(cs, check{Name: "host", Detail: "no pane host is set", Fix: "run munsu init", group: "Hosts", label: "not set"})
				} else {
					_, err := a.host(host, a.e.Home.Root)
					if errors.Is(err, pane.ErrNotInstalled) {
						refusal = fmt.Errorf("%w, or set host with %s, then run munsu doctor", err, task.EditConfig)
					} else if err != nil {
						refusal = fmt.Errorf("pane host %s is missing: %v; install it or set host in config.yaml, then run munsu doctor", host, err)
					}
					cs = append(cs, check{Name: "host " + host, OK: err == nil, Detail: errText(err),
						Fix: "install " + host + ", or set host with " + task.EditConfig, group: "Hosts", label: host})
				}
			}
			_, ok := worktree.Core(wt, worktree.Git{})
			if !ok {
				_, ok = a.e.Plugins.Provider(wt, p, "", a.e.Plugins.Active(p))
			}
			cs = append(cs, check{Name: "provider " + wt + " for project " + p, OK: ok, Detail: map[bool]string{false: "no core provider or enabled plugin has this name"}[ok],
				Fix: "munsu plugin enable " + wt + ", or set worktree with " + task.EditConfig, group: "Providers", label: cmp.Or(p, "defaults"), meta: wt})
			if iso, _ := a.e.Plugins.Isolation(a.e.Plugins.Active(p)); iso == "" && p != "" {
				unfenced = append(unfenced, p)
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
			cs = append(cs, check{Name: "plugin " + r.Plugin + " for project " + p, OK: r.OK && r.Failed == nil, Detail: strings.Trim(plugin.Strip(detail), "; "),
				Fix: "fix it, then run munsu plugin doctor " + r.Plugin, group: "Plugins", label: r.Plugin, meta: map[bool]string{true: "project " + p}[p != ""]})
		}
	}
	var listed []plugin.Status
	if a.e.Plugins != nil {
		listed = a.e.Plugins.List()
	}
	for _, s := range listed {
		if s.State == "quarantined" && (only == "" || s.Name == only) {
			// The doctor hook of a quarantined plugin only repeats its quarantine.
			cs = slices.DeleteFunc(cs, func(ch check) bool { return ch.group == "Plugins" && ch.label == s.Name })
			cs = append(cs, check{Name: "plugin " + s.Name + " quarantined", Detail: s.Cause, Fix: "fix it, then run munsu plugin enable " + s.Name, group: "Plugins", label: s.Name, meta: "quarantined"})
		}
	}
	var readers []string
	for _, p := range unfenced {
		for _, r := range task.UnoptedReaders(a.e, p) {
			if !slices.Contains(readers, r) {
				readers = append(readers, r)
			}
		}
	}
	slices.Sort(readers)
	if len(unfenced) > 0 {
		notes = append(notes, optInLine(a.e, unfenced, readers))
	}
	unconfined := false
	if s, err := a.snapshot("", ""); err == nil && s.Unconfined {
		notes = append(notes, unconfinedLine)
		unconfined = true
	}
	failed := 0
	for i, ch := range cs {
		if !ch.OK {
			failed++
		} else {
			cs[i].Fix = ""
		}
	}
	if failed > 0 {
		s, them, name, run := "s", "them", "doctor", "doctor"
		if failed == 1 {
			s, them = "", "it"
		}
		if pluginsOnly {
			name, run = "plugin doctor", strings.TrimSpace("plugin doctor "+plugin.Strip(only))
		}
		refusal = cmp.Or(refusal, fmt.Errorf("%s found %d failed check%s; fix %s, then run munsu %s", name, failed, s, them, run))
	}
	fs := []task.Finding{}
	inSeat := !pluginsOnly && a.e.Seat != ""
	if inSeat {
		notes = append(notes, paneChecksSkipped)
	}
	if !pluginsOnly {
		found, err := task.Diagnose(a.e)
		if len(found) > 0 {
			fs, err = found, fmt.Errorf("doctor found %d stuck state%s; run the next command of each", len(found), map[bool]string{true: "s"}[len(found) != 1])
		}
		refusal = cmp.Or(refusal, err)
	}
	a.emit(map[string]any{"checks": cs, "findings": fs, "notes": notes}, func(w io.Writer) {
		var tty []string
		if len(unfenced) > 0 {
			its := map[bool]string{true: "its", false: "their"}[len(unfenced) == 1]
			line := plugin.Strip(strings.Join(unfenced, ", ")) + ": no active isolation plugin, so " + its + " seats run unfenced with full credentials"
			if steps := optInSteps(a.e, unfenced, readers); steps != "" {
				line += "; " + plugin.Strip(steps)
			}
			tty = append(tty, line+".")
		}
		if unconfined {
			tty = append(tty, unconfinedLine)
		}
		if skipped != "" {
			tty = append(tty, skipped)
		}
		if inSeat {
			tty = append(tty, paneChecksSkipped)
		}
		if len(cs)+len(fs) == 0 {
			switch {
			case only != "" && enabled:
				fmt.Fprintln(w, ui.Dim("plugin "+plugin.Strip(only)+" has no doctor check"))
			case only != "":
				fmt.Fprintln(w, ui.Dim("plugin "+plugin.Strip(only)+" is not enabled"))
			case enabled:
				fmt.Fprintln(w, ui.Dim("no enabled plugin has a doctor check"))
			default:
				fmt.Fprintln(w, ui.Dim("no plugins enabled"))
			}
			if len(tty) > 0 {
				fmt.Fprintln(w, a.r().Footer(tty, nil))
			}
			return
		}
		fmt.Fprintln(w, a.doctorView(pluginsOnly, enabled, cs, fs, tty))
	})
	return refusal
}

// doctorView is doctor's TTY render: pills, one panel per check group, then the notes and
// every next command, each once.
func (a *app) doctorView(pluginsOnly, enabled bool, cs []check, fs []task.Finding, notes []string) string {
	r := a.r()
	failed := 0
	var steps []string
	step := func(s string) {
		if s = plugin.Strip(s); s != "" && !slices.Contains(steps, s) {
			steps = append(steps, s)
		}
	}
	for _, ch := range cs {
		if !ch.OK {
			failed++
			step(ch.Fix)
		}
	}
	for _, f := range fs {
		step(f.Next)
	}
	pills := []string{ui.Badge(ui.OK, fmt.Sprint(len(cs)-failed)+" OK"), countBadge(ui.Failed, failed, fmt.Sprint(failed)+" FAILED")}
	title := "plugin doctor"
	if !pluginsOnly {
		pills, title = append(pills, countBadge(ui.Failed, len(fs), fmt.Sprint(len(fs))+" STUCK")), "doctor"
	}
	// panel's body renders at the panel's inner width.
	panel := func(title string, body func(w int) string, bad bool) ui.Cell {
		var k []ui.Kind
		if bad {
			k = []ui.Kind{ui.Failed}
		}
		return func(w, h int) string { return r.Panel(title, body(w-4), w, h, k...) }
	}
	text := func(s string) func(int) string { return func(int) string { return s } }
	group := func(name string) ui.Cell {
		var rows []check
		bad := false
		for _, ch := range cs {
			if ch.group == name {
				rows, bad = append(rows, ch), bad || !ch.OK
			}
		}
		if name == "Plugins" && len(rows) == 0 {
			return panel(name, text(ui.Mark(ui.Unset, map[bool]string{true: "no doctor check", false: "none enabled"}[enabled])), false)
		}
		var body []string
		if name == "Tools" {
			var badges []string
			for _, ch := range rows {
				badges = append(badges, ui.Badge(map[bool]ui.Kind{true: ui.OK, false: ui.Failed}[ch.OK], ch.label))
			}
			body = append(body, strings.Join(badges, " "))
			rows = slices.DeleteFunc(rows, func(ch check) bool { return ch.OK })
		}
		width := 0
		for _, ch := range rows {
			width = max(width, len(plugin.Strip(ch.label)))
		}
		var kv [][2]string
		for _, ch := range rows {
			k, word, detail := ui.OK, "ok", ui.Dim(plugin.Strip(ch.Detail))
			if !ch.OK {
				k, word, detail = ui.Failed, "failed", ui.Bad(plugin.Strip(ch.Detail))
			}
			v := ui.Bold(fmt.Sprintf("%-*s", width, plugin.Strip(ch.label)))
			if ch.meta != "" {
				v += "  " + ui.Dim(plugin.Strip(ch.meta))
			}
			if ch.Detail != "" {
				v += "  " + detail
			}
			kv = append(kv, [2]string{ui.Mark(k, word), v})
		}
		return panel(name, func(w int) string {
			if len(kv) > 0 {
				return strings.Join(append(slices.Clone(body), ui.KV(w, kv)), "\n")
			}
			return strings.Join(body, "\n")
		}, bad)
	}
	cells := []ui.Cell{group("Plugins")}
	if !pluginsOnly {
		stuck := text(ui.Mark(ui.OK, "nothing stuck"))
		if len(fs) > 0 {
			width := 0
			for _, f := range fs {
				width = max(width, len(f.Kind))
			}
			var kv [][2]string
			for _, f := range fs {
				kv = append(kv, [2]string{ui.Mark(ui.Failed, "stuck"), ui.Bold(fmt.Sprintf("%-*s", width, f.Kind)) + "  " + plugin.Strip(f.Detail)})
			}
			stuck = func(w int) string { return ui.KV(w, kv) }
		}
		cells = []ui.Cell{group("Tools"), group("Hosts"), group("Providers"), cells[0], panel("Stuck state", stuck, len(fs) > 0)}
		if slices.ContainsFunc(cs, func(ch check) bool { return ch.group == "Config" }) {
			cells = slices.Insert(cells, 1, group("Config"))
		}
	}
	out := []string{r.Header(title, "", pills...), "", r.Grid(cells...)}
	if len(notes)+len(steps) > 0 {
		out = append(out, r.Footer(notes, steps))
	}
	return strings.Join(out, "\n")
}

// countBadge is the pill text in k's color, dim when n is 0.
func countBadge(k ui.Kind, n int, text string) string {
	if n == 0 {
		k = ui.Unset
	}
	return ui.Badge(k, text)
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
