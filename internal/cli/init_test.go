package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/store"
)

// cwd starts r's commands in a new git repository, or in a directory outside any repository,
// and returns it.
func (r *rig) cwd(t *testing.T, git bool) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if git {
		if out, err := exec.Command("git", "init", "-q", d).CombinedOutput(); err != nil {
			t.Fatalf("%s %v", out, err)
		}
	}
	r.a.cwd = d
	return d
}

// installPlugin installs the plugin name, its manifest holding the lines extra.
func (r *rig) installPlugin(t *testing.T, name, extra string) {
	t.Helper()
	d := filepath.Join(r.home, ".munsu", "plugins", name)
	write(t, filepath.Join(d, "plugin.yaml"), []byte("name: "+name+"\nversion: 1\nexec: run\n"+extra+"platforms: [darwin, linux]\n"))
	write(t, filepath.Join(d, "run"), []byte("#!/bin/sh\necho '{\"ok\": true}'\n"))
	if err := os.Chmod(filepath.Join(d, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestInitProjectRefusals holds the refusals of init --project and --layout, each with the
// nearest valid row.
func TestInitProjectRefusals(t *testing.T) {
	for _, c := range []struct {
		name string
		git  bool
		// plugin installs the plugin p, not enabled.
		plugin bool
		// recorded is the cwd repository's own project; others are recorded elsewhere. $dir names
		// the repository directory, the name init gives a new project.
		recorded string
		others   []string
		args     []string
		refusal  string
		// typed is the answers to the TTY form, which asks the project name, host, provider and layout.
		typed string
	}{
		{"project unrecorded outside a repository", false, false, "", nil, []string{"--project", "web"},
			"project web is not recorded and this directory is not a git repository; run munsu init --project web inside its repository", ""},
		{"project recorded outside a repository", false, false, "", []string{"web"}, []string{"--project", "web"}, "", ""},
		{"project unrecorded in another project's repository", true, false, "app", nil, []string{"--project", "web"},
			"this repository is already project app; run munsu init --project app to change it", ""},
		{"project unrecorded in an unrecorded repository", true, false, "", nil, []string{"--project", "web"}, "", ""},
		{"repository name taken by another path", true, false, "", []string{"$dir"}, nil, "already records /src/$dir; pass --project with another name", ""},
		{"repository name taken by another path with a plugin to enable", true, true, "", []string{"$dir"}, []string{"--plugin", "p"}, "already records /src/$dir; pass --project with another name", ""},
		{"repository name recorded at the repository", true, false, "$dir", nil, nil, "", ""},
		{"form name taken by another path", true, false, "", []string{"demo"}, nil, "project demo already records /src/demo; pass --project with another name", "demo\n2\n1\n6\n"},
		{"form name free", true, false, "", []string{"demo"}, nil, "", "fresh\n2\n1\n6\n"},
		{"project layout that names no layout", true, false, "", nil, []string{"--project", "web", "--layout", "nosuch"},
			`--layout \"nosuch\" names no built-in or user layout in`, ""},
		{"defaults layout that names no layout", true, false, "", nil, []string{"--layout", "nosuch"}, `--layout \"nosuch\" names no built-in or user layout in`, ""},
		{"project layout a built-in", true, false, "", nil, []string{"--project", "web", "--layout", "squad"}, "", ""},
		{"project layout a user layout", true, false, "", nil, []string{"--project", "web", "--layout", "mine"}, "", ""},
		{"defaults layout a user layout", true, false, "", nil, []string{"--layout", "mine"}, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.typed != "")
			repo := r.cwd(t, c.git)
			dir := func(s string) string { return strings.ReplaceAll(s, "$dir", filepath.Base(repo)) }
			cfg := config.Config{Projects: map[string]config.Project{}}
			if c.recorded != "" {
				cfg.Projects[dir(c.recorded)] = config.Project{Path: repo}
			}
			for _, o := range c.others {
				cfg.Projects[dir(o)] = config.Project{Path: "/src/" + dir(o)}
			}
			if c.plugin {
				r.installPlugin(t, "p", "")
			}
			path := filepath.Join(r.home, ".munsu", "config.yaml")
			write(t, path, cfg)
			write(t, filepath.Join(r.home, ".munsu", "layouts", "mine.yaml"), []byte(mineYAML))
			before, _ := os.ReadFile(path)
			if c.typed != "" {
				r.a.in, r.a.prompt, r.a.accessible = iotest.OneByteReader(strings.NewReader(c.typed)), true, true
			}
			code := r.run(append([]string{"init"}, c.args...)...)
			got, refusal := r.err.String(), dir(c.refusal)
			if refusal == "" && code != 0 || refusal != "" && (code != 1 || !strings.Contains(got, refusal)) {
				t.Errorf("exit %d, want refusal %q, got %s", code, refusal, got)
			}
			after, _ := os.ReadFile(path)
			if c.refusal != "" && !bytes.Equal(before, after) {
				t.Errorf("refusal changed config.yaml:\n%s\n%s", before, after)
			}
		})
	}
}

// TestInitEnableSeesConfigWrittenDuringForm: a plugin enabled elsewhere while the form is open
// counts when init enables its --plugin values, so a plugin whose command collides with it is refused.
func TestInitEnableSeesConfigWrittenDuringForm(t *testing.T) {
	r := newRig(t, true)
	r.cwd(t, true)
	r.installPlugin(t, "forge", "commands: [pr]\n")
	r.installPlugin(t, "forge2", "commands: [pr]\n")
	path := filepath.Join(r.home, ".munsu", "config.yaml")
	write(t, path, config.Config{})
	r.a.in = &onRead{iotest.OneByteReader(strings.NewReader("fresh\n2\n1\n6\n")), func() {
		write(t, path, config.Config{Plugins: config.PluginConfig{Enabled: []string{"forge2"}}})
	}}
	r.a.prompt, r.a.accessible = true, true
	if code := r.run("init", "--plugin", "forge"); code == 0 || !strings.Contains(r.err.String(), `plugin forge command "pr" collides with plugin forge2`) {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	got, err := config.Load(store.Home{Root: filepath.Join(r.home, ".munsu")})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Plugins.Enabled, []string{"forge2"}) {
		t.Errorf("enabled %v", got.Plugins.Enabled)
	}
}

// TestInitProjectFlags: with --project, --host, --worktree and --layout write that project;
// without it they write the defaults. A config.yaml with no plugins key prints plugins as [].
func TestInitProjectFlags(t *testing.T) {
	for _, c := range []struct {
		name     string
		git      bool
		recorded string
		args     []string
		// note is the path note a run from this repository prints.
		note  string
		check func(t *testing.T, c *config.Config, repo string)
	}{
		{"project flags record a new project", true, "", []string{"--project", "web", "--host", "tmux", "--worktree", "git-worktree", "--layout", "fleet"}, "",
			func(t *testing.T, c *config.Config, repo string) {
				if got := c.Projects["web"]; got.Path != repo || got.Host != "tmux" || got.Worktree != "git-worktree" || got.Layout != "fleet" {
					t.Errorf("project web %+v", got)
				}
				if d := c.Defaults; d.Worktree != "direct" || d.Layout != "solo" {
					t.Errorf("defaults %+v", d)
				}
			}},
		{"project flags change a recorded project and keep its path", true, "", []string{"--project", "app", "--layout", "fleet"},
			"project app keeps its recorded path /src/app, not this repository $repo; to move it, edit its path with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor",
			func(t *testing.T, c *config.Config, _ string) {
				if got := c.Projects["app"]; got.Layout != "fleet" || got.Path != "/src/app" || len(c.Projects) != 1 {
					t.Errorf("projects %+v", c.Projects)
				}
				if c.Defaults.Layout != "solo" {
					t.Errorf("defaults %+v", c.Defaults)
				}
			}},
		{"project flags in the project's own repository print no path note", true, "web", []string{"--project", "web", "--layout", "fleet"}, "",
			func(t *testing.T, c *config.Config, repo string) {
				if got := c.Projects["web"]; got.Layout != "fleet" || got.Path != repo {
					t.Errorf("project web %+v", got)
				}
			}},
		{"flags without a project write the defaults", true, "web", []string{"--layout", "fleet"}, "",
			func(t *testing.T, c *config.Config, _ string) {
				if c.Defaults.Layout != "fleet" || c.Projects["web"].Layout != "" {
					t.Errorf("defaults %+v projects %+v", c.Defaults, c.Projects)
				}
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			repo := r.cwd(t, c.git)
			cfg := config.Config{Projects: map[string]config.Project{"app": {Path: "/src/app"}}}
			if c.recorded != "" {
				cfg.Projects[c.recorded] = config.Project{Path: repo}
			}
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), cfg)
			if code := r.run(append([]string{"init"}, c.args...)...); code != 0 {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			var out struct {
				Notes   []string
				Plugins []string
			}
			if err := json.Unmarshal(r.out.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if out.Plugins == nil {
				t.Errorf("plugins is null, want []: %s", r.out.String())
			}
			note := strings.ReplaceAll(c.note, "$repo", repo)
			moved := slices.DeleteFunc(slices.Clone(out.Notes), func(n string) bool { return !strings.Contains(n, "recorded path") })
			if note != "" && !slices.Equal(moved, []string{note}) || note == "" && len(moved) > 0 {
				t.Errorf("notes %q, want %q", out.Notes, note)
			}
			got, err := config.Load(store.Home{Root: filepath.Join(r.home, ".munsu")})
			if err != nil {
				t.Fatal(err)
			}
			c.check(t, got, repo)
			// With no service and no ready watcher no task can start; a ready watcher, a
			// foreground munsu watch, starts them, so the note keeps only the step; both name the
			// install and a foreground munsu watch; a registered service ends the note.
			s, _ := r.a.svc()
			reg, err := s.Registration(r.a.e.Home, r.a.e.Environ)
			if err != nil || !slices.ContainsFunc(out.Notes, func(n string) bool {
				return strings.Contains(n, "no task can start; install its service with munsu service install, or munsu watch in the foreground")
			}) {
				t.Errorf("notes %q (%v), want one naming munsu service install", out.Notes, err)
			}
			r.watcher(t)
			if code := r.run(append([]string{"init"}, c.args...)...); code != 0 || !strings.Contains(r.out.String(), "tasks start while it runs") || !strings.Contains(r.out.String(), "munsu service install, or munsu watch in the foreground") || strings.Contains(r.out.String(), "no task can start") {
				t.Errorf("ready watcher: exit %d %s%s", code, r.out.String(), r.err.String())
			}
			write(t, reg, []byte{})
			if code := r.run(append([]string{"init"}, c.args...)...); code != 0 || !strings.Contains(r.out.String(), `"changed": false`) || strings.Contains(r.out.String(), "munsu service install") {
				t.Errorf("re-run: exit %d %s%s", code, r.out.String(), r.err.String())
			}
		})
	}
}

// TestInitProjectNeverAsks: with --project the form asks neither the name nor the defaults.
func TestInitProjectNeverAsks(t *testing.T) {
	r := newRig(t, true)
	r.cwd(t, true)
	r.a.prompt = true
	if code := r.run("init", "--project", "web", "--layout", "fleet"); code != 0 {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	got, err := config.Load(store.Home{Root: filepath.Join(r.home, ".munsu")})
	if err != nil {
		t.Fatal(err)
	}
	if got.Projects["web"].Layout != "fleet" || got.Defaults.Layout != "solo" {
		t.Errorf("projects %+v defaults %+v", got.Projects, got.Defaults)
	}
}
