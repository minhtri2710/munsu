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
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/worktree"
)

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

func (r *rig) installPlugin(t *testing.T, name, extra string) {
	t.Helper()
	d := r.h.Plugins(name)
	write(t, filepath.Join(d, "plugin.yaml"), []byte("name: "+name+"\nversion: 1\nexec: run\n"+extra+"platforms: [darwin, linux]\n"))
	write(t, filepath.Join(d, "run"), []byte("#!/bin/sh\necho '{\"ok\": true}'\n"))
	if err := os.Chmod(filepath.Join(d, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestInitProjectRefusals(t *testing.T) {
	for _, c := range []struct {
		name string
		git  bool
		// plugins installs that plugin, not enabled, or for "file" makes plugins/ a file.
		plugins string
		// recorded is the cwd repository's own project; others are recorded elsewhere. $dir names
		// the repository directory, the name init gives a new project.
		recorded string
		others   []string
		args     []string
		refusal  string
		// typed is the project name typed into the TTY form, which then asks host, provider and
		// layout.
		typed string
	}{
		{"project unrecorded outside a repository", false, "", "", nil, []string{"--project", "web"},
			"project web is not recorded and this directory is not a git repository; run munsu init --project web inside its repository", ""},
		{"project recorded outside a repository", false, "", "", []string{"web"}, []string{"--project", "web"}, "", ""},
		{"project unrecorded in another project's repository", true, "", "app", nil, []string{"--project", "web"},
			"this repository is already project app; run munsu init --project app to change it", ""},
		{"project unrecorded in an unrecorded repository", true, "", "", nil, []string{"--project", "web"}, "", ""},
		{"repository name taken by another path", true, "", "", []string{"$dir"}, nil, "already records /src/$dir; pass --project with another name", ""},
		{"repository name taken by another path with a plugin to enable", true, "p", "", []string{"$dir"}, []string{"--plugin", "p"}, "already records /src/$dir; pass --project with another name", ""},
		{"repository name recorded at the repository", true, "", "$dir", nil, nil, "", ""},
		{"form name taken by another path", true, "", "", []string{"demo"}, nil, "project demo already records /src/demo; pass --project with another name", "demo"},
		{"form name free", true, "", "", []string{"demo"}, nil, "", "fresh"},
		{"form name free, layout given", true, "", "", []string{"demo"}, []string{"--layout", "solo"}, "", "fresh"},
		{"form with plugins a file", true, "file", "", nil, nil, "the plugins to offer: open $HOME/.munsu/plugins: not a directory; make $HOME/.munsu/plugins a readable dir", "fresh"},
		{"project layout that names no layout", true, "", "", nil, []string{"--project", "web", "--layout", "nosuch"},
			`projects.web.layout \"nosuch\" names no built-in or user layout`, ""},
		{"defaults layout that names no layout", true, "", "", nil, []string{"--layout", "nosuch"}, `defaults.layout \"nosuch\" names no built-in or user layout`, ""},
		{"defaults layout that fails validation", true, "", "", nil, []string{"--layout", "fails"}, `defaults.layout \"fails\" names a layout that does not load or fails validation`, ""},
		{"defaults layout whose harness cannot be read", true, "", "", nil, []string{"--layout", "lost"}, `defaults.layout \"lost\" names a layout that does not load or fails validation`, ""},
		{"defaults layout whose harness can be read", true, "", "", nil, []string{"--layout", "kept"}, "", ""},
		{"project layout that does not parse", true, "", "", nil, []string{"--project", "web", "--layout", "broken"}, `projects.web.layout \"broken\" names a layout that does not load or fails validation`, ""},
		{"project's own layout names no layout, set again", true, "", "", []string{"web=nosuch"}, []string{"--project", "web", "--layout", "nosuch"}, `projects.web.layout \"nosuch\"`, ""},
		{"project's own layout fails validation, set again", true, "", "", []string{"web=fails"}, []string{"--project", "web", "--layout", "fails"}, `projects.web.layout \"fails\"`, ""},
		{"other project's layout fails validation, none recorded", true, "", "", []string{"old=fails"}, []string{"--project", "web"}, "", ""},
		{"project layout a built-in", true, "", "", nil, []string{"--project", "web", "--layout", "squad"}, "", ""},
		{"project layout a user layout", true, "", "", nil, []string{"--project", "web", "--layout", "mine"}, "", ""},
		{"defaults layout a user layout", true, "", "", nil, []string{"--layout", "mine"}, "", ""},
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
				o, ly, _ := strings.Cut(o, "=")
				cfg.Projects[dir(o)] = config.Project{Path: "/src/" + dir(o), Layout: ly}
			}
			switch c.plugins {
			case "":
			case "file":
				write(t, r.h.Plugins(), []byte(""))
			default:
				r.installPlugin(t, c.plugins, "")
			}
			path := r.h.Config()
			write(t, path, cfg)
			write(t, r.h.Layouts("mine.yaml"), []byte(mineYAML))
			write(t, r.h.Layouts("fails.yaml"), []byte(failsYAML))
			write(t, r.h.Layouts("broken.yaml"), []byte(brokenYAML))
			// lost and kept each have a reader on its own copy of pi; lost's copy cannot be read.
			pi, err := os.ReadFile(filepath.Join("..", "harness", "builtin", "pi.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range []string{"lost", "kept"} {
				write(t, r.h.Layouts(n+".yaml"), []byte("name: "+n+"\nroles:\n  r: {harness: "+n+", count: 1, access: read, prompt: reviewer.md}\n"))
				write(t, r.h.Harnesses(n+".yaml"), bytes.Replace(pi, []byte("name: pi\n"), []byte("name: "+n+"\n"), 1))
			}
			if err := os.Chmod(r.h.Harnesses("lost.yaml"), 0); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(path)
			if c.typed != "" {
				// The form offers no layout init refuses; one more option would move the pick off solo.
				in := c.typed + "\n" + settingsIn(slices.DeleteFunc(layoutNames(t, r.h), func(n string) bool { return n == "fails" || n == "broken" || n == "lost" }), false, pane.Tmux, worktree.Direct, "solo")
				r.a.in, r.a.prompt, r.a.accessible = iotest.OneByteReader(strings.NewReader(in)), true, true
			}
			code := r.run(append([]string{"init"}, c.args...)...)
			got, refusal := strings.ReplaceAll(r.err.String(), r.home, "$HOME"), dir(c.refusal)
			if refusal == "" && code != 0 || refusal != "" && (code != 1 || !strings.Contains(got, refusal)) {
				t.Errorf("exit %d, want refusal %q, got %s", code, refusal, got)
			}
			after, _ := os.ReadFile(path)
			if c.refusal != "" && !bytes.Equal(before, after) {
				t.Errorf("refusal changed config.yaml:\n%s\n%s", before, after)
			}
			// A form that asks the layout names each layout it leaves out, with its own load error,
			// and only those.
			if c.typed != "" && refusal == "" {
				asked := !slices.Contains(c.args, "--layout")
				for n, cause := range map[string]string{"fails": `unknown harness "nosuch"`, "broken": "yaml:", "lost": "permission denied", "mine": "", "kept": ""} {
					_, why, named := strings.Cut(got, "layout "+n+" is not offered: ")
					if why, _, _ = strings.Cut(why, "\n"); named != (asked && cause != "") || named && !strings.Contains(why, cause) {
						t.Errorf("layout %s named as not offered: %v, want %v with %q, in %s", n, named, asked && cause != "", cause, got)
					}
				}
			}
			if c.typed != "" && refusal == "" && !bytes.Contains(after, []byte("layout: solo")) {
				t.Errorf("the form picked another layout than solo:\n%s", after)
			}
		})
	}
}

func TestInitEnableSeesConfigWrittenDuringForm(t *testing.T) {
	r := newRig(t, true)
	r.cwd(t, true)
	r.installPlugin(t, "forge", "commands: [pr]\n")
	r.installPlugin(t, "forge2", "commands: [pr]\n")
	path := r.h.Config()
	write(t, path, config.Config{})
	in := "fresh\n" + settingsIn(layoutNames(t, r.h), false, pane.Tmux, worktree.Direct, "solo")
	r.a.in = &onRead{iotest.OneByteReader(strings.NewReader(in)), func() {
		write(t, path, config.Config{Plugins: config.PluginConfig{Enabled: []string{"forge2"}}})
	}}
	r.a.prompt, r.a.accessible = true, true
	if code := r.run("init", "--plugin", "forge"); code == 0 || !strings.Contains(r.err.String(), `plugin forge command "pr" collides with plugin forge2`) {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	got, err := config.Load(r.h)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Plugins.Enabled, []string{"forge2"}) {
		t.Errorf("enabled %v", got.Plugins.Enabled)
	}
}

func TestInitProjectFlags(t *testing.T) {
	for _, c := range []struct {
		name     string
		git      bool
		recorded string
		// layout is defaults.layout before the run.
		layout string
		args   []string
		// note is the path note a run from this repository prints.
		note  string
		check func(t *testing.T, c *config.Config, repo string)
	}{
		{"project flags record a new project", true, "", "", []string{"--project", "web", "--host", "tmux", "--worktree", "git-worktree", "--layout", "fleet"}, "",
			func(t *testing.T, c *config.Config, repo string) {
				if got := c.Projects["web"]; got.Path != repo || got.Host != "tmux" || got.Worktree != "git-worktree" || got.Layout != "fleet" {
					t.Errorf("project web %+v", got)
				}
				if d := c.Defaults; d.Worktree != "direct" || d.Layout != "solo" {
					t.Errorf("defaults %+v", d)
				}
			}},
		{"project flags change a recorded project and keep its path", true, "", "", []string{"--project", "app", "--layout", "fleet"},
			"project app keeps its recorded path /src/app, not this repository $repo; to move it, edit its path with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor",
			func(t *testing.T, c *config.Config, _ string) {
				if got := c.Projects["app"]; got.Layout != "fleet" || got.Path != "/src/app" || len(c.Projects) != 1 {
					t.Errorf("projects %+v", c.Projects)
				}
				if c.Defaults.Layout != "solo" {
					t.Errorf("defaults %+v", c.Defaults)
				}
			}},
		{"a host that is not installed adds a note and still exits 0", true, "", "", []string{"--project", "web", "--host", "herdr"}, "pane host herdr is not installed; install it, or set host with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor",
			func(t *testing.T, c *config.Config, _ string) {
				if c.Projects["web"].Host != "herdr" {
					t.Errorf("project web %+v", c.Projects["web"])
				}
			}},
		{"project flags in the project's own repository print no path note", true, "web", "", []string{"--project", "web", "--layout", "fleet"}, "",
			func(t *testing.T, c *config.Config, repo string) {
				if got := c.Projects["web"]; got.Layout != "fleet" || got.Path != repo {
					t.Errorf("project web %+v", got)
				}
			}},
		{"flags without a project write the defaults", true, "web", "", []string{"--layout", "fleet"}, "",
			func(t *testing.T, c *config.Config, _ string) {
				if c.Defaults.Layout != "fleet" || c.Projects["web"].Layout != "" {
					t.Errorf("defaults %+v projects %+v", c.Defaults, c.Projects)
				}
			}},
		{"a new project over a defaults layout that names no layout adds a note and still exits 0", true, "", "nosuch", []string{"--project", "web"},
			`defaults.layout "nosuch" names no built-in or user layout, which this init leaves as it is, so start refuses it; pick one from munsu layout list and set it with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor, then run munsu check`,
			func(t *testing.T, c *config.Config, repo string) {
				if got := c.Projects["web"]; got.Path != repo || got.Layout != "" || c.Defaults.Layout != "nosuch" {
					t.Errorf("project web %+v defaults %+v", got, c.Defaults)
				}
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			repo := r.cwd(t, c.git)
			cfg := config.Config{Defaults: config.Defaults{Host: pane.Tmux, Layout: c.layout}, Projects: map[string]config.Project{"app": {Path: "/src/app"}}}
			if c.recorded != "" {
				cfg.Projects[c.recorded] = config.Project{Path: repo}
			}
			write(t, r.h.Config(), cfg)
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
			moved := slices.DeleteFunc(slices.Clone(out.Notes), func(n string) bool {
				return !strings.Contains(n, "recorded path") && !strings.Contains(n, "not installed") && !strings.Contains(n, "leaves as it is")
			})
			if note != "" && !slices.Equal(moved, []string{note}) || note == "" && len(moved) > 0 {
				t.Errorf("notes %q, want %q", out.Notes, note)
			}
			if data, _ := os.ReadFile(r.h.Config()); strings.Contains(string(data), `""`) {
				t.Errorf("config.yaml holds a key init was not given:\n%s", data)
			}
			got, err := config.Load(r.h)
			if err != nil {
				t.Fatal(err)
			}
			c.check(t, got, repo)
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

func TestInitProjectNeverAsks(t *testing.T) {
	r := newRig(t, true)
	r.cwd(t, true)
	r.a.prompt = true
	if code := r.run("init", "--project", "web", "--layout", "fleet"); code != 0 {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	got, err := config.Load(r.h)
	if err != nil {
		t.Fatal(err)
	}
	if got.Projects["web"].Layout != "fleet" || got.Defaults.Layout != "solo" {
		t.Errorf("projects %+v defaults %+v", got.Projects, got.Defaults)
	}
}
