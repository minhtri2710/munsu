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

	"github.com/minhtri2710/munsu/internal/store"
)

// cwd moves the test into a new git repository, or into a directory outside any repository,
// and returns it.
func cwd(t *testing.T, git bool) string {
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
	t.Chdir(d)
	return d
}

// isoPlugin installs iso, an isolation plugin with the levels standard and strict, and
// enables it in the config at home.
func (r *rig) isoPlugin(t *testing.T, c store.Config) store.Config {
	t.Helper()
	d := filepath.Join(r.home, ".munsu", "plugins", "iso")
	write(t, filepath.Join(d, "plugin.yaml"), []byte("name: iso\nversion: 1\nexec: run\nisolation: true\nhooks: [spawn_wrap, seat_probe]\nlevels: [standard, strict]\nplatforms: [darwin, linux]\n"))
	write(t, filepath.Join(d, "run"), []byte("#!/bin/sh\necho '{\"ok\": true}'\n"))
	if err := os.Chmod(filepath.Join(d, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	c.Plugins.Enabled = []string{"iso"}
	return c
}

// TestInitProjectRefusals holds the refusals of init --project, --fence and --fence-role, each
// with the nearest valid row.
func TestInitProjectRefusals(t *testing.T) {
	for _, c := range []struct {
		name     string
		git, iso bool
		// recorded is the cwd repository's own project; others are recorded elsewhere. $dir names
		// the repository directory, the name init gives a new project.
		recorded string
		others   []string
		args     []string
		refusal  string
	}{
		{"project unrecorded outside a repository", false, false, "", nil, []string{"--project", "web"},
			"project web is not recorded and this directory is not a git repository; run munsu init --project web inside its repository"},
		{"project recorded outside a repository", false, false, "", []string{"web"}, []string{"--project", "web"}, ""},
		{"project unrecorded in another project's repository", true, false, "app", nil, []string{"--project", "web"},
			"this repository is already project app; run munsu init --project app to change it"},
		{"project unrecorded in an unrecorded repository", true, false, "", nil, []string{"--project", "web"}, ""},
		{"repository name taken by another path", true, false, "", []string{"$dir"}, nil, "already records /src/$dir; pass --project with another name"},
		{"repository name recorded at the repository", true, false, "$dir", nil, nil, ""},
		{"fence without a project", false, false, "", nil, []string{"--fence", "off"},
			"--fence and --fence-role set a project's fence; run munsu init inside a git repository, or pass --project NAME"},
		{"fence with a recorded project outside a repository", false, false, "", []string{"web"}, []string{"--project", "web", "--fence", "off"}, ""},
		{"fence level the project does not take", true, false, "", nil, []string{"--fence", "strict"},
			`--fence: \"strict\" is not one of off for project`},
		{"fence off", true, false, "", nil, []string{"--fence", "off"}, ""},
		{"fence level the isolation plugin does not declare", true, true, "", nil, []string{"--fence", "loose"},
			`--fence: \"loose\" is not one of off, standard, strict for project`},
		{"fence level the isolation plugin declares", true, true, "", nil, []string{"--fence", "strict"}, ""},
		{"fence role level the project does not take", true, false, "", nil, []string{"--fence-role", "scout=strict"},
			`--fence-role scout: \"strict\" is not one of off for project`},
		{"fence role without a level", true, false, "", nil, []string{"--fence-role", "scout="}, "--fence-role takes ROLE=LEVEL, such as scout=off"},
		{"fence role off", true, false, "", nil, []string{"--fence-role", "scout=off"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			repo := cwd(t, c.git)
			dir := func(s string) string { return strings.ReplaceAll(s, "$dir", filepath.Base(repo)) }
			cfg := store.Config{Projects: map[string]store.Project{}}
			if c.recorded != "" {
				cfg.Projects[dir(c.recorded)] = store.Project{Path: repo}
			}
			for _, o := range c.others {
				cfg.Projects[dir(o)] = store.Project{Path: "/src/" + dir(o)}
			}
			if c.iso {
				cfg = r.isoPlugin(t, cfg)
			}
			path := filepath.Join(r.home, ".munsu", "config.yaml")
			write(t, path, cfg)
			before, _ := os.ReadFile(path)
			code := r.run(append([]string{"init"}, c.args...)...)
			got, refusal := r.err.String(), dir(c.refusal)
			if refusal == "" && code != 0 || refusal != "" && (code != 1 || !strings.Contains(got, refusal)) {
				t.Errorf("exit %d, want refusal %q, got %s", code, refusal, got)
			}
			if after, _ := os.ReadFile(path); c.refusal != "" && !bytes.Equal(before, after) {
				t.Errorf("refusal changed config.yaml:\n%s\n%s", before, after)
			}
		})
	}
}

// TestInitProjectNameTaken: a project name typed in the form that another path already records
// is refused after the form, and config.yaml stays as it was.
func TestInitProjectNameTaken(t *testing.T) {
	r := newRig(t, true)
	cwd(t, true)
	path := filepath.Join(r.home, ".munsu", "config.yaml")
	write(t, path, store.Config{Projects: map[string]store.Project{"demo": {Path: "/src/demo"}}})
	before, _ := os.ReadFile(path)
	r.a.in, r.a.prompt, r.a.accessible = iotest.OneByteReader(strings.NewReader("demo\n2\n1\n6\n")), true, true
	if code := r.run("init"); code != 1 || !strings.Contains(r.err.String(), "project demo already records /src/demo; pass --project with another name") {
		t.Errorf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Errorf("refusal changed config.yaml:\n%s\n%s", before, after)
	}
}

// TestInitProjectFlags: with --project, --host, --worktree and --layout write that project;
// without it they write the defaults. Fence flags write the project in both.
func TestInitProjectFlags(t *testing.T) {
	for _, c := range []struct {
		name     string
		git      bool
		recorded string
		args     []string
		check    func(t *testing.T, c *store.Config, repo string)
	}{
		{"project flags record a new project", true, "", []string{"--project", "web", "--host", "tmux", "--worktree", "git-worktree", "--layout", "fleet"},
			func(t *testing.T, c *store.Config, repo string) {
				if got := c.Projects["web"]; got.Path != repo || got.Host != "tmux" || got.Worktree != "git-worktree" || got.Layout != "fleet" {
					t.Errorf("project web %+v", got)
				}
				if d := c.Defaults; d.Worktree != "direct" || d.Layout != "solo" {
					t.Errorf("defaults %+v", d)
				}
			}},
		{"project flags change a recorded project and keep its path", true, "", []string{"--project", "app", "--layout", "fleet"},
			func(t *testing.T, c *store.Config, _ string) {
				if got := c.Projects["app"]; got.Layout != "fleet" || got.Path != "/src/app" || len(c.Projects) != 1 {
					t.Errorf("projects %+v", c.Projects)
				}
				if c.Defaults.Layout != "solo" {
					t.Errorf("defaults %+v", c.Defaults)
				}
			}},
		{"flags without a project write the defaults", true, "web", []string{"--layout", "fleet"},
			func(t *testing.T, c *store.Config, _ string) {
				if c.Defaults.Layout != "fleet" || c.Projects["web"].Layout != "" {
					t.Errorf("defaults %+v projects %+v", c.Defaults, c.Projects)
				}
			}},
		{"fence flags write the project", true, "web", []string{"--fence", "off", "--fence-role", "scout=off", "--fence-role", "reviewer=off"},
			func(t *testing.T, c *store.Config, _ string) {
				if p := c.Projects["web"]; p.Fence != "off" || len(p.FenceRoles) != 2 || p.FenceRoles["scout"] != "off" || p.FenceRoles["reviewer"] != "off" {
					t.Errorf("project web %+v", p)
				}
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			repo := cwd(t, c.git)
			cfg := store.Config{Projects: map[string]store.Project{"app": {Path: "/src/app"}}}
			if c.recorded != "" {
				cfg.Projects[c.recorded] = store.Project{Path: repo}
			}
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), cfg)
			if code := r.run(append([]string{"init"}, c.args...)...); code != 0 {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			got, err := store.LoadConfig(store.Home{Root: filepath.Join(r.home, ".munsu")})
			if err != nil {
				t.Fatal(err)
			}
			c.check(t, got, repo)
			if code := r.run(append([]string{"init"}, c.args...)...); code != 0 || !strings.Contains(r.out.String(), `"changed": false`) {
				t.Errorf("re-run: exit %d %s%s", code, r.out.String(), r.err.String())
			}
		})
	}
}

// TestInitFenceOutput: the JSON carries the project's fence values, and under an isolation
// plugin an opt-in is named in the notes.
func TestInitFenceOutput(t *testing.T) {
	r := newRig(t, false)
	repo := cwd(t, true)
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), r.isoPlugin(t, store.Config{Projects: map[string]store.Project{"web": {Path: repo}}}))
	if code := r.run("init", "--fence", "off", "--fence-role", "scout=off"); code != 0 {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	var out struct {
		Fence      string
		FenceRoles map[string]string `json:"fence_roles"`
		Notes      []string
	}
	if err := json.Unmarshal(r.out.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	want := "unfenced opt-in: project web runs writers (fence: off) and roles scout (fence_roles: off) unfenced with full credentials"
	if out.Fence != "off" || out.FenceRoles["scout"] != "off" || !slices.Equal(out.Notes, []string{want}) {
		t.Errorf("fence %q roles %v notes %q", out.Fence, out.FenceRoles, out.Notes)
	}
}

// TestInitProjectNeverAsks: with --project the form asks neither the name nor the defaults.
func TestInitProjectNeverAsks(t *testing.T) {
	r := newRig(t, true)
	cwd(t, true)
	r.a.prompt = true
	if code := r.run("init", "--project", "web", "--layout", "fleet"); code != 0 {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	got, err := store.LoadConfig(store.Home{Root: filepath.Join(r.home, ".munsu")})
	if err != nil {
		t.Fatal(err)
	}
	if got.Projects["web"].Layout != "fleet" || got.Defaults.Layout != "solo" {
		t.Errorf("projects %+v defaults %+v", got.Projects, got.Defaults)
	}
}

// TestDoctorOptInOnce: doctor prints the reader opt-in note once for all the projects, and it
// never changes the exit code.
func TestDoctorOptInOnce(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), store.Config{Defaults: store.Defaults{Host: "tmux"},
		Projects: map[string]store.Project{"app": {Path: "/src/app"}, "web": {Path: "/src/web"}}})
	if code := r.run("doctor"); code != 0 {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	var out struct{ Notes []string }
	if err := json.Unmarshal(r.out.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, n := range out.Notes {
		if strings.HasPrefix(n, "reader opt-in") {
			lines = append(lines, n)
		}
	}
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "reader opt-in: projects app, web have no active isolation plugin, so their seats run unfenced") {
		t.Errorf("notes %q", out.Notes)
	}
}
