package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/worktree"
	"go.yaml.in/yaml/v3"
)

type StartOpts struct {
	ID, Brief, Layout, Project string
	DryRun                     bool
}

// Start creates a task from a brief, or resumes an existing one when no brief is given (§3, §5).
func Start(e Env, o StartOpts) (*Task, error) {
	if err := checkID(o.ID); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(e.Home.Path("tasks", o.ID)); err == nil {
		if o.Brief != "" {
			return nil, fmt.Errorf("task %s exists; resume it with munsu start %s", o.ID, o.ID)
		}
		if o.DryRun {
			return Load(e, o.ID)
		}
		return resume(e, o.ID)
	}
	if o.Brief == "" {
		return nil, fmt.Errorf("task %s does not exist; give it a brief with munsu start %s -m TEXT", o.ID, o.ID)
	}
	if dir, _, err := pending(e.Home, o.ID); err != nil || dir != "" {
		return nil, cmp.Or(err, fmt.Errorf("stopped task %s has a pending apply in %s; retry it with munsu stop %s", o.ID, dir, o.ID))
	}
	name, proj, err := project(e, o.Project)
	if err != nil {
		return nil, err
	}
	t := &Task{ID: o.ID, UUID: newUUID(), Project: name, Host: cmp.Or(proj.Host, e.Config.Defaults.Host),
		Plugins: e.Plugins.Active(name), PluginData: map[string]any{}, dir: e.Home.Path("tasks", o.ID)}
	host, err := e.Host(t.Host)
	if err != nil {
		return nil, fmt.Errorf("pane host missing: %w; install it or set host in config.yaml", err)
	}
	if t.Layout, err = layout.Load(cmp.Or(o.Layout, proj.Layout, e.Config.Defaults.Layout), e.Home.Path("layouts")); err != nil {
		return nil, err
	}
	ctx, g := context.Background(), e.git(proj.Path, proj.CacheEnv)
	if t.BaseBranch = proj.Base; t.BaseBranch == "" {
		if t.BaseBranch, err = g.Run(ctx, "symbolic-ref", "--short", "HEAD"); err != nil {
			return nil, err
		}
	}
	if t.BaseSha, err = g.Run(ctx, "rev-parse", "--verify", "refs/heads/"+t.BaseBranch+"^{commit}"); err != nil {
		return nil, err
	}
	if out, err := g.Run(ctx, "for-each-ref", "--format=%(refname:short)", "refs/heads/munsu/"+o.ID+"-*"); err != nil {
		return nil, err
	} else if out != "" {
		return nil, fmt.Errorf("branch %s exists; delete it or pick another task id", strings.Fields(out)[0])
	}
	for _, s := range t.Layout.Seats() {
		if _, r, _ := t.role(s); r.Access == "write" {
			if _, _, err := t.provider(e, "", s); err != nil {
				return nil, err
			}
		}
	}
	v, err := harness.LoadVerified(e.Home)
	if err != nil {
		return nil, err
	}
	if err := t.Layout.Validate(&facts{e: e, t: t, v: v, seen: map[string]bool{}}); err != nil {
		return nil, err
	}
	if o.DryRun {
		return t, nil
	}
	for _, r := range e.Plugins.Run(ctx, t.Plugins, plugin.Call{Hook: "start", Event: t.UUID + "/start/create", Project: name,
		Context: map[string]any{"task": t.ID, "project": name, "primary": proj.Path, "base_branch": t.BaseBranch, "base_sha": t.BaseSha, "layout": t.Layout.Name}}) {
		if !r.OK {
			return nil, fmt.Errorf("plugin %s refused start: %s", r.Plugin, r.Refuse)
		}
		if r.PluginData != nil {
			t.PluginData[r.Plugin] = r.PluginData
		}
	}
	if t.Lead, err = adopt(host); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(e.Home.Path("tasks"), 0o700); err != nil {
		return nil, err
	}
	if err := os.Mkdir(t.dir, 0o700); err != nil {
		return nil, fmt.Errorf("task %s exists; resume it with munsu start %s", o.ID, o.ID)
	}
	lk, err := store.LockTasks(e.Home, []string{t.ID})
	if err != nil {
		return nil, err
	}
	defer lk.Unlock()
	if err := t.write(e, o.Brief); err != nil {
		return t, err
	}
	var errs []error
	for _, s := range t.Layout.Seats() {
		errs = append(errs, t.spawn(e, host, s, false))
	}
	return t, errors.Join(errs...)
}

func (t *Task) write(e Env, brief string) error {
	ly, err := yaml.Marshal(t.Layout)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(t.dir, "roles"), 0o700); err != nil {
		return err
	}
	for name, r := range t.Layout.Roles {
		p, err := layout.Prompt(r.Prompt, e.Home.Path("layouts"))
		if err == nil {
			err = store.WriteFile(filepath.Join(t.dir, "roles", name+".md"), p, 0o600)
		}
		if err != nil {
			return fmt.Errorf("role %s prompt: %w", name, err)
		}
	}
	return errors.Join(t.save(), store.WriteFile(filepath.Join(t.dir, "layout.yaml"), ly, 0o600),
		store.WriteFile(filepath.Join(t.dir, "brief.md"), []byte(protocol+brief+"\n"), 0o600))
}

// resume is §5 Recovery 1-5 under the task flock.
func resume(e Env, id string) (*Task, error) {
	lk, err := store.LockTasks(e.Home, []string{id})
	if err != nil {
		return nil, err
	}
	defer lk.Unlock()
	t, err := Load(e, id)
	if err != nil {
		return nil, err
	}
	host, err := e.Host(t.Host)
	if err != nil {
		return nil, fmt.Errorf("pane host missing: %w", err)
	}
	if t.Parent == "" {
		if t.Lead, err = adopt(host); err != nil {
			return nil, err
		}
		if err := t.save(); err != nil {
			return nil, err
		}
	}
	var errs []error
	for _, s := range t.seats() {
		errs = append(errs, t.spawn(e, host, s, true))
	}
	return t, errors.Join(errs...)
}

// adopt returns the caller's pane tag, or "" when it runs in no pane: the lead is then
// inbox-only.
func adopt(host pane.Host) (string, error) {
	tag, err := host.Adopt()
	if errors.Is(err, pane.ErrNoPane) {
		return "", nil
	}
	return tag, err
}

// project picks --project, or the configured project holding the cwd.
func project(e Env, name string) (string, store.Project, error) {
	if name == "" {
		wd, _ := os.Getwd()
		for _, n := range slices.Sorted(maps.Keys(e.Config.Projects)) {
			if p := e.Config.Projects[n].Path; p != "" && under(wd, []string{p}) && len(p) > len(e.Config.Projects[name].Path) {
				name = n
			}
		}
	}
	p, ok := e.Config.Projects[name]
	if !ok || p.Path == "" {
		return "", p, fmt.Errorf("no project %q in config.yaml; run munsu init in the repo or pass --project", name)
	}
	return name, p, nil
}

// provider returns a seat's worktree provider: the recorded one, else the role's, the
// project's or the default, from the core or the task's plugin snapshot.
func (t *Task) provider(e Env, name, seat string) (string, worktree.Provider, error) {
	proj := e.Config.Projects[t.Project]
	if name == "" {
		role, _, _ := t.role(seat)
		name = t.defaultProvider(e, role)
	}
	if p, ok := worktree.Core(name, e.git("", proj.CacheEnv)); ok {
		return name, p, nil
	}
	if p, ok := e.Plugins.Provider(name, t.Project, t.UUID+"/worktree/"+seat, t.Plugins); ok {
		return name, p, nil
	}
	return name, nil, fmt.Errorf("worktree provider %s is missing; enable its plugin or set worktree in config.yaml", name)
}

func (t *Task) defaultProvider(e Env, role string) string {
	r := t.Layout.Roles[role]
	if r.Access == "read" {
		return cmp.Or(r.Worktree, "clone")
	}
	return cmp.Or(r.Worktree, e.Config.Projects[t.Project].Worktree, e.Config.Defaults.Worktree, "git-worktree")
}

// level resolves a role's fence level. ponytail: no isolation plugin levels are passed yet,
// so every seat resolves to off; an enabled isolation plugin's other level fails spawn_wrap
// closed. Pass its levels once plugin exposes them (M5 fence-darwin).
func (t *Task) level(e Env, role string) string {
	p, r := e.Config.Projects[t.Project], t.Layout.Roles[role]
	return plugin.ResolveLevel(plugin.LevelInputs{Project: p.Fence, Role: r.Fence, ProjectRole: p.FenceRoles[role],
		Floor: t.FenceFloor, Reader: r.Access == "read"}, nil)
}

// facts answers layout validation: a harness is verified when every role using it has a
// live pass for its provider and level at the installed version (§7 Verification).
type facts struct {
	e    Env
	t    *Task
	v    *harness.Verified
	seen map[string]bool
}

func (f *facts) Verified(h string) bool {
	if ok, done := f.seen[h]; done {
		return ok
	}
	f.seen[h] = f.verified(h)
	return f.seen[h]
}

func (f *facts) verified(h string) bool {
	a, err := harness.Load(h, f.e.Home.Path("harnesses"))
	if err != nil {
		return false
	}
	ver, err := a.Version()
	if err != nil {
		return false
	}
	for _, name := range slices.Sorted(maps.Keys(f.t.Layout.Roles)) {
		r := f.t.Layout.Roles[name]
		if !slices.Contains(r.Harness, h) {
			continue
		}
		warn, err := a.Check(f.v, ver, f.t.defaultProvider(f.e, name), f.t.level(f.e, name))
		if err != nil {
			return false
		}
		if warn != "" {
			f.e.warn(warn)
		}
	}
	return true
}

func (f *facts) Isolates(h string) bool {
	a, err := harness.Load(h, f.e.Home.Path("harnesses"))
	return err == nil && len(a.Isolate.Argv) > 0
}

func (f *facts) CoreProvider(name string) bool {
	_, ok := worktree.Core(name, worktree.Git{})
	return ok
}

// pending finds tasks/.done/<id>.<seconds> dirs: the one holding a pending apply, if any,
// and whether any exists.
func pending(h store.Home, id string) (dir string, any bool, err error) {
	ents, err := os.ReadDir(h.Path("tasks", ".done"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	for _, d := range ents {
		sec, ok := strings.CutPrefix(d.Name(), id+".")
		if !ok || sec == "" || strings.Trim(sec, "0123456789") != "" {
			continue
		}
		any = true
		if _, err := os.Lstat(h.Path("tasks", ".done", d.Name(), "pending-apply.yaml")); err == nil {
			dir = h.Path("tasks", ".done", d.Name())
		}
	}
	return dir, any, err
}
