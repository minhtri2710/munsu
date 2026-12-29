package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/service"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/minhtri2710/munsu/internal/worktree"
	"github.com/minhtri2710/munsu/sdk"
	"github.com/spf13/cobra"
)

// repoProject is the project recorded at the cwd's git toplevel top. gerr is git's error outside
// a repository; err refuses a toplevel that two projects record.
func (a *app) repoProject(ctx context.Context) (name, top string, gerr, err error) {
	top, gerr = a.e.Git(a.e.Cwd, nil).Run(ctx, "rev-parse", "--show-toplevel")
	if gerr != nil {
		return "", top, gerr, nil
	}
	var names []string
	for n, p := range a.e.Config.Projects {
		if atTop(p.Path, top) {
			names = append(names, n)
		}
	}
	if len(names) > 1 {
		slices.Sort(names)
		return "", top, nil, fmt.Errorf("this repository is recorded by projects %s; pass --project with one of them", strings.Join(names, ", "))
	}
	if len(names) == 1 {
		name = names[0]
	}
	return name, top, nil, nil
}

// addProject records project name at the git toplevel top in c, refusing a name another path
// holds; init and start's own record of the cwd's repository both write it.
func addProject(c *config.Config, name, top string) error {
	if p, ok := c.Projects[name]; ok && p.Path != top {
		return fmt.Errorf("project %s already records %s", name, p.Path)
	}
	if c.Projects == nil {
		c.Projects = map[string]config.Project{}
	}
	c.Projects[name] = config.Project{Path: top}
	return nil
}

// startProject is the project a new task started with no --project runs in: the one recorded
// at the cwd's repository, else that repository recorded now as init records it, named after its
// directory, with a host detected when config.yaml sets none. That one is recorded in memory, and
// record, else nil, writes it to config.yaml, or with dryRun only says so. Outside a repository
// the project is "", which start refuses.
func (a *app) startProject(ctx context.Context) (name string, record func(dryRun bool) error, err error) {
	name, top, gerr, err := a.repoProject(ctx)
	if err != nil || gerr != nil || name != "" {
		return name, nil, err
	}
	name = filepath.Base(top)
	add := func(c *config.Config) error {
		if err := addProject(c, name, top); err != nil {
			return &refusal.Refusal{Why: fmt.Sprintf("this repository is not recorded, and %v", err), Step: "record it under another name with munsu init --project NAME, then pass --project NAME"}
		}
		if c.Defaults.Host == "" {
			c.Defaults.Host = pane.Detect()
		}
		if c.Labels == nil {
			c.Labels = map[string]string{"lead": "general"}
		}
		return nil
	}
	c := *a.e.Config
	c.Projects = maps.Clone(c.Projects)
	if err := add(&c); err != nil {
		return "", nil, err
	}
	*a.e.Config = c
	return name, func(dryRun bool) error {
		verb := "would record"
		if !dryRun {
			verb = "recorded"
			var now config.Config
			if _, err := config.Update(a.e.Home, func(c *config.Config) error {
				if err := add(c); err != nil {
					return err
				}
				now = *c
				return nil
			}); err != nil {
				return updateStep(err, "fix that, then run munsu start again")
			}
			*a.e.Config = now
		}
		c := a.e.Config
		fmt.Fprintf(a.err, "munsu: %s project %s at %s (host %s, provider %s, layout %s); change it with munsu init --project %s --worktree P --layout L, or %s\n",
			verb, name, top, c.Host(name), c.Worktree(name), c.Layout(name), name, task.EditConfig)
		return nil
	}, nil
}

// firstStart checks start o, the first in its repository, before anything of it is written: a
// refused one leaves no project recorded and no watcher running. What the Human picks for it is
// o's from then on.
func (a *app) firstStart(ctx context.Context, o *task.StartOpts) error {
	if _, err := a.watcherAway(); err != nil {
		return err
	}
	if pick := o.Pick; pick != nil {
		picked := ""
		o.Pick = func(choices []string) (h string, err error) {
			if picked == "" {
				picked, err = pick(choices)
			}
			return picked, err
		}
	}
	try := *o
	try.DryRun = true
	// The start itself warns again.
	var warned []string
	warn := a.e.Warn
	a.e.Warn = func(s string) { warned = append(warned, s) }
	_, err := task.Start(ctx, a.e, try)
	if a.e.Warn = warn; err != nil {
		for _, s := range warned {
			a.warn(s)
		}
	}
	return err
}

// atTop reports whether path is the git toplevel top or resolves to it: git resolves symlinks
// in the toplevel.
func atTop(path, top string) bool {
	real, err := filepath.EvalSymlinks(path)
	return path == top || err == nil && real == top
}

func (a *app) initCmd() *cobra.Command {
	var project, host, wt, ly string
	var plugins []string
	c := &cobra.Command{Use: "init",
		Short: "Write config, project, host, provider, layout and plugins; idempotent", Args: args(0, 0), GroupID: "admin",
		Example: `munsu init
munsu init --project app --host tmux --worktree git-worktree --layout solo
munsu init --plugin notify`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := a.leadOnly("run munsu init"); err != nil {
				return err
			}
			was := a.e.Config.Defaults
			repo, top, gerr, err := a.repoProject(cmd.Context())
			name, add := repo, false
			_, recorded := a.e.Config.Projects[project]
			if err != nil && !recorded {
				return err
			}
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
			dh, dw, dl := host, wt, ly
			if project != "" {
				dh, dw, dl = "", "", ""
			}
			hv, wv, lv := cmp.Or(dh, was.Host, pane.Detect()), cmp.Or(dw, a.e.Config.Worktree("")), cmp.Or(dl, was.Layout, config.DefaultLayout)
			if a.prompt {
				offer, err := a.offer("")
				if err != nil {
					return err
				}
				s := settings{offer: offer}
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
			// The watcher may have written config.yaml during the form, such as a quarantine.
			var now config.Config
			changed := false
			write := func(change func(*config.Config) error) error {
				wrote, err := config.Update(a.e.Home, func(c *config.Config) error {
					if err := change(c); err != nil {
						return err
					}
					now = *c
					return nil
				})
				changed = changed || wrote
				if err == nil {
					*a.e.Config = now
				}
				return updateStep(err, "fix that, then run munsu init again")
			}
			if err := write(func(c *config.Config) error {
				// Under the config lock, so layout rm cannot remove the layout before it is
				// recorded.
				names, err := layout.Layouts.List(a.e.Home.Layouts())
				if err != nil {
					return err
				}
				refused := task.LayoutRefused(a.e)
				old := task.DanglingLayouts(c, names, refused)
				d := &c.Defaults
				for _, k := range []struct {
					key      *string
					was, now string
				}{{&d.Host, was.Host, hv}, {&d.Worktree, was.Worktree, wv}, {&d.Layout, was.Layout, lv}} {
					if k.now != k.was {
						*k.key = k.now
					}
				}
				if name != "" && add {
					if err := addProject(c, name, top); err != nil {
						return fmt.Errorf("%w; pass --project with another name", err)
					}
				} else if err := c.HasProject(name); err != nil {
					return err
				}
				if c.Labels == nil {
					c.Labels = map[string]string{"lead": "general"}
				}
				if name != "" && project != "" {
					pc := c.Projects[name]
					pc.Host, pc.Worktree, pc.Layout = cmp.Or(host, pc.Host), cmp.Or(wt, pc.Worktree), cmp.Or(ly, pc.Layout)
					c.Projects[name] = pc
				}
				// A key init was told to set is always checked; any other only for a new error.
				target := task.DefaultLayoutKey
				if project != "" {
					target = task.LayoutKey(name)
				}
				refs := slices.DeleteFunc(task.DanglingLayouts(c, names, refused), func(r task.DanglingLayout) bool {
					return slices.Contains(old, r) && (ly == "" || r.Key != target)
				})
				if len(refs) > 0 {
					return fmt.Errorf("%s; pick one from munsu layout list, then run munsu init again", task.JoinDangling(refs))
				}
				return nil
			}); err != nil {
				return err
			}
			enable := slices.DeleteFunc(slices.Clone(plugins), func(p string) bool {
				return slices.Contains(now.Plugins.Enabled, p) && a.e.Plugins.Quarantine(p) == ""
			})
			if err := a.enablePlugins(enable, ""); err != nil {
				return err
			}
			changed = changed || len(enable) > 0
			var notes []string
			pc := now.Projects[name]
			if recorded && gerr == nil && !atTop(pc.Path, top) {
				notes = append(notes, fmt.Sprintf("project %s keeps its recorded path %s, not this repository %s; to move it, edit its path with %s", name, pc.Path, top, task.EditConfig))
			}
			if name == "" {
				notes = append(notes, "not in a git repository: no project recorded; run munsu init inside one to add it")
			}
			if !a.registered() {
				switch w, b := beat.Readiness(a.e.Home, proc.Probe, time.Now()); w {
				case beat.WatcherReady:
					notes = append(notes, "a watcher is ready, so tasks start while it runs; no watcher service is registered for this home, so nothing runs one after it ends: "+service.Step{Verb: service.Install}.String())
				case beat.WatcherStopped:
					notes = append(notes, "no watcher runs this home, so munsu start runs one in the background until it ends; keep one running with "+service.Step{Verb: service.Install}.String())
				default:
					notes = append(notes, "no watcher service runs this home, so no task can start; "+service.NextStep(w, b.Ident.PID, false).Clause())
				}
			}
			// The layout printed below is the one key whose refusal init leaves in place.
			lkey := task.DefaultLayoutKey
			if pc.Layout != "" {
				lkey = task.LayoutKey(name)
			}
			lnames, err := layout.Layouts.List(a.e.Home.Layouts())
			if err != nil {
				return err
			}
			for _, r := range task.DanglingLayouts(&now, lnames, task.LayoutRefused(a.e)) {
				if r.Key == lkey {
					notes = append(notes, fmt.Sprintf("%s, which this init leaves as it is, so start refuses it; %s, then run munsu check", r, task.DanglingLayoutStep))
				}
			}
			hv, wv, lv = cmp.Or(pc.Host, hv), cmp.Or(pc.Worktree, wv), cmp.Or(pc.Layout, lv)
			if _, err := a.host(hv, a.e.Home); errors.Is(err, pane.ErrNotInstalled) {
				notes = append(notes, fmt.Sprintf("%v, or set host with %s", err, task.EditConfig))
			}
			a.emit(map[string]any{"config": a.e.Home.Config(), "project": name, "host": hv, "worktree": wv, "layout": lv,
				"plugins": names(a.e.Config.Plugins.Enabled), "changed": changed, "notes": notes}, func(w io.Writer) {
				head := ui.Bold("config")
				if changed {
					head = ui.Good("wrote")
				}
				fmt.Fprintf(w, "%s %s\n%s%s%s%s%s%s%s%s\n", head, a.e.Home.Config(), ui.Dim("project "), cmp.Or(name, "none"),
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
	c.Flags().StringVar(&host, "host", "", "pane host: "+pane.Tmux+", "+pane.Herdr+" or "+pane.Rex+" (default: "+pane.Rex+" in a Rex terminal, else "+pane.Herdr+" when present)")
	c.Flags().StringVar(&wt, "worktree", "", "worktree provider (default: "+worktree.Direct+")")
	c.Flags().StringVar(&ly, "layout", "", "layout (default: "+config.DefaultLayout+", one writer reviewed on demand)")
	c.Flags().StringSliceVar(&plugins, "plugin", nil, "plugin to enable; repeatable")
	return c
}

type check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
	Fix    string `json:"fix,omitempty"`
	// group is the TTY panel; label and meta name the row in it.
	group, label, meta string
	// quarantined: the row is a quarantined plugin's, which only plugin enable lifts.
	quarantined bool
}

// The doctor panels a check is in.
const (
	groupTools     = "Tools"
	groupConfig    = "Config"
	groupHosts     = "Hosts"
	groupProviders = "Providers"
	groupPlugins   = "Plugins"
)

type doctorNotice struct {
	Project string `json:"project"`
	plugin.Notice
}

const paneChecksSkipped = "pane checks skipped: a seat cannot reach munsu's pane server"

func (a *app) doctorCmd() *cobra.Command {
	return &cobra.Command{Use: "doctor", Short: "Check tools, host, provider, every plugin's doctor, then stuck state", Args: args(0, 0), GroupID: "admin",
		Example: `munsu doctor
munsu doctor --json`,
		Annotations: opens(openReport),
		RunE:        func(cmd *cobra.Command, _ []string) error { return a.doctor(cmd.Context(), false, "") }}
}

// whyStep is the why and the step of the refusal err holds, "" for none.
func whyStep(err error) (why, step string) {
	if r := (*refusal.Refusal)(nil); errors.As(err, &r) {
		return r.Why, r.Step
	}
	return errText(err), ""
}

func (a *app) doctor(ctx context.Context, pluginsOnly bool, only string) error {
	cs, notes := []check{}, []string{}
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
			_, err := proc.LookPath(tool)
			cs = append(cs, check{Name: "tool " + tool, OK: err == nil, Detail: errText(err), Fix: "install " + tool, group: groupTools, label: tool})
		}
		if a.cfgErr != nil {
			skipped = "host, provider and plugin checks skipped: " + snapshot.ConfigDoesNotLoad
			notes = append(notes, skipped)
			cs = append(cs, check{Name: "config", Detail: esc.Strip(a.cfgErr.Error()), Fix: a.configStep(), group: groupConfig, label: "config.yaml"})
		}
		if mode, loose := config.LooseMode(a.e.Home); loose {
			notes = append(notes, fmt.Sprintf("%s is mode %#o, so group or others can read it, and it can hold plugin settings such as a notify topic; run chmod 600 %s", a.e.Home.Config(), mode, a.e.Home.Config()))
		}
		if c != nil {
			if rs := task.PromptErrors(a.e.Home, c); len(rs) > 0 {
				causes := make([]string, len(rs))
				for i, r := range rs {
					causes[i] = r.Why
				}
				fix := a.leadStep("add the file to prompts/ or drop the entry with " + task.EditConfig + ", then run munsu check")
				cs = append(cs, check{Name: "prompts", Detail: esc.Strip(strings.Join(causes, "; ")), Fix: fix, group: groupConfig, label: "prompts"})
			}
			for _, r := range task.GoneProjects(c) {
				cs = append(cs, check{Name: "project path", Detail: esc.Strip(r.Why), Fix: a.leadStep(r.Step + ", then run munsu doctor"), group: groupConfig, label: "project path"})
			}
			if lnames, err := layout.Layouts.List(a.e.Home.Layouts()); err != nil {
				cs = append(cs, check{Name: "layouts", Detail: esc.Strip(err.Error()), Fix: a.leadStep("make " + a.e.Home.Layouts() + " readable, then run munsu check"), group: "Config", label: "layouts"})
			} else if refs := task.DanglingLayouts(c, lnames, task.LayoutRefused(a.e)); len(refs) > 0 {
				fix := a.leadStep(task.DanglingLayoutStep + ", then run munsu check")
				cs = append(cs, check{Name: "layouts", Detail: esc.Strip(task.JoinDangling(refs)), Fix: fix, group: groupConfig, label: "layouts"})
			}
			notes = append(notes, task.NoLeadHarness(a.e, c)...)
		}
		seen := map[string]bool{}
		for _, p := range projects {
			host, wt := c.Host(p), c.Worktree(p)
			if !seen["host "+host] {
				seen["host "+host] = true
				if host == "" {
					refusal = errors.New("no pane host is set; run munsu init, then run munsu doctor")
					cs = append(cs, check{Name: "host", Detail: "no pane host is set", Fix: "run munsu init", group: groupHosts, label: "not set"})
				} else {
					_, err := a.host(host, a.e.Home)
					set := "set host with " + task.EditConfig
					fix := set
					if errors.Is(err, pane.ErrNotInstalled) {
						fix = "install " + host + ", or " + set
					}
					if err != nil {
						refusal = fmt.Errorf("%w, or %s, then run munsu doctor", err, set)
					}
					cs = append(cs, check{Name: "host " + host, OK: err == nil, Detail: errText(err), Fix: fix, group: groupHosts, label: host})
				}
			}
			if task.GoneProject(c, p) {
				continue // its project path check is the one finding
			}
			if len(c.Projects[p].CopyIgnored) > 0 {
				_, err := a.e.Copied(ctx, p, "HEAD")
				why, step := whyStep(err)
				cs = append(cs, check{Name: "copy_ignored for project " + p, OK: err == nil, Detail: esc.Strip(why), Fix: a.leadStep(step), group: groupConfig, label: "copy_ignored " + p})
			}
			_, ok := worktree.Core(wt, worktree.Git{}, "")
			if !ok {
				_, ok = a.e.Plugins.Provider(wt, p, "", "", a.e.Plugins.Active(p), a.e.PrintNotices)
			}
			cs = append(cs, check{Name: "provider " + wt + " for project " + p, OK: ok, Detail: map[bool]string{false: "no core provider or enabled plugin has this name"}[ok],
				Fix: "munsu plugin enable " + wt + ", or set worktree with " + task.EditConfig, group: groupProviders, label: cmp.Or(p, "defaults"), meta: wt})
		}
	}
	enabled, notices := false, []doctorNotice{}
	for _, p := range projects {
		active := slices.DeleteFunc(a.e.Plugins.Active(p), func(n string) bool { return only != "" && n != only })
		enabled = enabled || len(active) > 0
		for _, r := range a.e.Plugins.Run(ctx, active, plugin.Call{Hook: hook.Doctor, Event: hook.Doctor.Event(task.NewUUID(), "run"), Project: p,
			Context: sdk.DoctorContext{Project: p, Primary: c.Projects[p].Path}}) {
			for _, n := range jsonNotices(a.e.CallerNotices(r.Notices)) {
				notices = append(notices, doctorNotice{p, n})
			}
			detail := strings.Join(append(r.Checks, r.Refuse, errText(r.Failed)), "; ")
			cs = append(cs, check{Name: "plugin " + r.Plugin + " for project " + p, OK: r.OK && r.Failed == nil, Detail: strings.Trim(esc.Strip(detail), "; "),
				Fix: "fix it, then run munsu plugin doctor " + r.Plugin, group: groupPlugins, label: r.Plugin, meta: map[bool]string{true: "project " + p}[p != ""]})
		}
	}
	var listed []plugin.Status
	if a.e.Plugins != nil {
		listed = a.e.Plugins.Configured()
	}
	for _, s := range listed {
		if s.State == plugin.Quarantined && (only == "" || s.Name == only) {
			// The doctor hook of a quarantined plugin only repeats its quarantine.
			cs = slices.DeleteFunc(cs, func(ch check) bool { return ch.group == groupPlugins && ch.label == s.Name })
			cs = append(cs, check{Name: "plugin " + s.Name + " " + string(plugin.Quarantined), Detail: s.Cause, Fix: plugin.EnableStep(s.Name), group: groupPlugins, label: s.Name, meta: string(plugin.Quarantined), quarantined: true})
		}
	}
	failed, quarantined := 0, []string{}
	for i, ch := range cs {
		if !ch.OK {
			failed++
			if ch.quarantined {
				quarantined = append(quarantined, "munsu plugin enable "+ch.label)
			}
		} else {
			cs[i].Fix = ""
		}
	}
	if failed > 0 {
		name, run := "doctor", "doctor"
		if pluginsOnly {
			name, run = "plugin doctor", strings.TrimSpace("plugin doctor "+esc.Strip(only))
		}
		// Running doctor again never lifts a quarantine, only plugin enable does.
		rerun := "munsu " + run
		switch {
		case len(quarantined) == failed:
			rerun = strings.Join(quarantined, " and ")
		case len(quarantined) > 0:
			rerun = "each failed check's step"
		}
		refusal = cmp.Or(refusal, fmt.Errorf("%s found %s; fix %s, then run %s", name, task.Count(failed, "failed check"), task.Plural(failed, "it", "them"), rerun))
	}
	fs := []task.Finding{}
	inSeat := !pluginsOnly && a.e.Seat != ""
	if inSeat {
		notes = append(notes, paneChecksSkipped)
	}
	if !pluginsOnly {
		found, left, err := task.Diagnose(a.e, a.serviceText)
		notes = append(notes, left...)
		if err == nil {
			found = append(found, a.stuckStarts()...)
		}
		if len(found) > 0 {
			fs, err = found, fmt.Errorf("doctor found %s; run the next command of each", task.Count(len(found), "stuck state"))
		}
		refusal = cmp.Or(refusal, err)
	}
	a.emit(map[string]any{"checks": cs, "findings": fs, "notes": notes, "notices": notices}, func(w io.Writer) {
		if len(cs)+len(fs) == 0 {
			switch {
			case only != "" && enabled:
				fmt.Fprintln(w, ui.Dim("plugin "+esc.Strip(only)+" has no doctor check"))
			case only != "":
				fmt.Fprintln(w, ui.Dim("plugin "+esc.Strip(only)+" is not enabled"))
			case enabled:
				fmt.Fprintln(w, ui.Dim("no enabled plugin has a doctor check"))
			default:
				fmt.Fprintln(w, ui.Dim("no plugins enabled"))
			}
			if len(notes) > 0 {
				fmt.Fprintln(w, a.r().Footer(notes, nil))
			}
			return
		}
		fmt.Fprintln(w, a.doctorView(pluginsOnly, enabled, cs, fs, notes))
		for _, n := range notices {
			if n.Project != "" {
				fmt.Fprintln(w, ui.Dim("project "+esc.Strip(n.Project)))
			}
			fmt.Fprintln(w, n.Text)
		}
	})
	return refusal
}

func (a *app) doctorView(pluginsOnly, enabled bool, cs []check, fs []task.Finding, notes []string) string {
	r := a.r()
	failed := 0
	var steps []string
	step := func(s string) {
		if s = esc.Strip(s); s != "" && !slices.Contains(steps, s) {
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
		if name == groupPlugins && len(rows) == 0 {
			return panel(name, text(ui.Mark(ui.Unset, map[bool]string{true: "no doctor check", false: "none enabled"}[enabled])), false)
		}
		var body []string
		if name == groupTools {
			var badges []string
			for _, ch := range rows {
				badges = append(badges, ui.Badge(map[bool]ui.Kind{true: ui.OK, false: ui.Failed}[ch.OK], ch.label))
			}
			body = append(body, strings.Join(badges, " "))
			rows = slices.DeleteFunc(rows, func(ch check) bool { return ch.OK })
		}
		width := 0
		for _, ch := range rows {
			width = max(width, len(esc.Strip(ch.label)))
		}
		var kv [][2]string
		for _, ch := range rows {
			k, word, detail := ui.OK, "ok", ui.Dim(esc.Strip(ch.Detail))
			if !ch.OK {
				k, word, detail = ui.Failed, "failed", ui.Bad(esc.Strip(ch.Detail))
			}
			v := ui.Bold(fmt.Sprintf("%-*s", width, esc.Strip(ch.label)))
			if ch.meta != "" {
				v += "  " + ui.Dim(esc.Strip(ch.meta))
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
	cells := []ui.Cell{group(groupPlugins)}
	if !pluginsOnly {
		stuck := text(ui.Mark(ui.OK, "nothing stuck"))
		if len(fs) > 0 {
			width := 0
			for _, f := range fs {
				width = max(width, len(f.Kind))
			}
			var kv [][2]string
			for _, f := range fs {
				kv = append(kv, [2]string{ui.Mark(ui.Failed, "stuck"), ui.Bold(fmt.Sprintf("%-*s", width, f.Kind)) + "  " + esc.Strip(f.Detail)})
			}
			stuck = func(w int) string { return ui.KV(w, kv) }
		}
		cells = []ui.Cell{group(groupTools), group(groupHosts), group(groupProviders), cells[0], panel("Stuck state", stuck, len(fs) > 0)}
		if slices.ContainsFunc(cs, func(ch check) bool { return ch.group == groupConfig }) {
			cells = slices.Insert(cells, 1, group(groupConfig))
		}
	}
	out := []string{r.Header(title, "", pills...), "", r.Grid(cells...)}
	if len(notes)+len(steps) > 0 {
		out = append(out, r.Footer(notes, steps))
	}
	return strings.Join(out, "\n")
}

// updateStep is err of a config.Update with again, the step that writes config.yaml once more,
// unless err already names its step.
func updateStep(err error, again string) error {
	if errors.Is(err, config.ErrUpdate) && !errors.Is(err, store.ErrNextStep) {
		return fmt.Errorf("%w; %s", err, again)
	}
	return err
}

// enablePlugins enables each of plugins, for project when it is set, and stops at the first
// that fails.
func (a *app) enablePlugins(plugins []string, project string) error {
	for _, p := range plugins {
		if err := a.e.Plugins.Enable(p, project, a.core); errors.Is(err, store.ErrNextStep) {
			return err
		} else if err != nil {
			return fmt.Errorf("%w; fix it, then run munsu plugin enable %s%s", err, p, map[bool]string{true: " --project " + project}[project != ""])
		}
	}
	return nil
}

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
