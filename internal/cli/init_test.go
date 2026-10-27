package cli

import (
	"bytes"
	"encoding/json"
	"maps"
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

// installIso installs the isolation plugin name with the levels standard and strict.
func (r *rig) installIso(t *testing.T, name string) {
	t.Helper()
	d := filepath.Join(r.home, ".munsu", "plugins", name)
	write(t, filepath.Join(d, "plugin.yaml"), []byte("name: "+name+"\nversion: 1\nexec: run\nisolation: true\nhooks: [spawn_wrap, seat_probe]\nlevels: [standard, strict]\nplatforms: [darwin, linux]\n"))
	write(t, filepath.Join(d, "run"), []byte("#!/bin/sh\necho '{\"ok\": true}'\n"))
	if err := os.Chmod(filepath.Join(d, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// isoPlugin installs iso and enables it in the config at home.
func (r *rig) isoPlugin(t *testing.T, c store.Config) store.Config {
	t.Helper()
	r.installIso(t, "iso")
	c.Plugins.Enabled = []string{"iso"}
	return c
}

// TestInitProjectRefusals holds the refusals of init --project, --fence and --fence-role, each
// with the nearest valid row.
func TestInitProjectRefusals(t *testing.T) {
	for _, c := range []struct {
		name string
		git  bool
		// iso is "enabled" when the isolation plugin iso is installed and enabled, "installed" when only installed.
		iso string
		// recorded is the cwd repository's own project; others are recorded elsewhere. $dir names
		// the repository directory, the name init gives a new project.
		recorded string
		others   []string
		args     []string
		refusal  string
		// typed is the answers to the TTY form, which asks the project name, host, provider and layout.
		typed string
	}{
		{"project unrecorded outside a repository", false, "", "", nil, []string{"--project", "web"},
			"project web is not recorded and this directory is not a git repository; run munsu init --project web inside its repository", ""},
		{"project recorded outside a repository", false, "", "", []string{"web"}, []string{"--project", "web"}, "", ""},
		{"project unrecorded in another project's repository", true, "", "app", nil, []string{"--project", "web"},
			"this repository is already project app; run munsu init --project app to change it", ""},
		{"project unrecorded in an unrecorded repository", true, "", "", nil, []string{"--project", "web"}, "", ""},
		{"repository name taken by another path", true, "", "", []string{"$dir"}, nil, "already records /src/$dir; pass --project with another name", ""},
		{"repository name taken by another path with a plugin to enable", true, "installed", "", []string{"$dir"}, []string{"--plugin", "iso"}, "already records /src/$dir; pass --project with another name", ""},
		{"repository name recorded at the repository", true, "", "$dir", nil, nil, "", ""},
		{"form name taken by another path", true, "", "", []string{"demo"}, nil, "project demo already records /src/demo; pass --project with another name", "demo\n2\n1\n6\n"},
		{"form name free", true, "", "", []string{"demo"}, nil, "", "fresh\n2\n1\n6\n"},
		{"fence without a project", false, "", "", nil, []string{"--fence", "off"},
			"--fence and --fence-role set a project's fence; run munsu init inside a git repository, or pass --project NAME", ""},
		{"fence with a recorded project outside a repository", false, "", "", []string{"web"}, []string{"--project", "web", "--fence", "off"}, "", ""},
		{"fence level the project does not take", true, "", "", nil, []string{"--fence", "strict"},
			`--fence: \"strict\" is not one of off for project`, ""},
		{"fence off", true, "", "", nil, []string{"--fence", "off"}, "", ""},
		{"fence level the isolation plugin does not declare", true, "enabled", "", nil, []string{"--fence", "loose"},
			`--fence: \"loose\" is not one of off, standard, strict for project`, ""},
		{"fence level the isolation plugin declares", true, "enabled", "", nil, []string{"--fence", "strict"}, "", ""},
		{"fence level of a plugin that init does not enable", true, "installed", "", nil, []string{"--fence", "strict"},
			`--fence: \"strict\" is not one of off for project`, ""},
		{"fence level of the plugin that init enables", true, "installed", "", nil, []string{"--plugin", "iso", "--fence", "strict"}, "", ""},
		{"fence level the plugin that init enables does not declare", true, "installed", "", nil, []string{"--plugin", "iso", "--fence", "loose"},
			`--fence: \"loose\" is not one of off, standard, strict for project`, ""},
		{"fence role level of the plugin that init enables", true, "installed", "", nil, []string{"--plugin", "iso", "--fence-role", "scout=strict"}, "", ""},
		{"fence role level the project does not take", true, "", "", nil, []string{"--fence-role", "scout=strict"},
			`--fence-role scout: \"strict\" is not one of off for project`, ""},
		{"fence role without a level", true, "", "", nil, []string{"--fence-role", "scout="}, "--fence-role takes ROLE=LEVEL, such as scout=off", ""},
		{"fence role off", true, "", "", nil, []string{"--fence-role", "scout=off"}, "", ""},
		{"project layout that names no layout", true, "", "", nil, []string{"--project", "web", "--layout", "nosuch"},
			`--layout \"nosuch\" names no built-in or user layout in`, ""},
		{"defaults layout that names no layout", true, "", "", nil, []string{"--layout", "nosuch"}, `--layout \"nosuch\" names no built-in or user layout in`, ""},
		{"project layout a built-in", true, "", "", nil, []string{"--project", "web", "--layout", "squad"}, "", ""},
		{"project layout a user layout", true, "", "", nil, []string{"--project", "web", "--layout", "mine"}, "", ""},
		{"defaults layout a user layout", true, "", "", nil, []string{"--layout", "mine"}, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.typed != "")
			repo := cwd(t, c.git)
			dir := func(s string) string { return strings.ReplaceAll(s, "$dir", filepath.Base(repo)) }
			cfg := store.Config{Projects: map[string]store.Project{}}
			if c.recorded != "" {
				cfg.Projects[dir(c.recorded)] = store.Project{Path: repo}
			}
			for _, o := range c.others {
				cfg.Projects[dir(o)] = store.Project{Path: "/src/" + dir(o)}
			}
			switch c.iso {
			case "enabled":
				cfg = r.isoPlugin(t, cfg)
			case "installed":
				r.installIso(t, "iso")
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
			if refusal == "" && c.iso == "installed" {
				got, err := store.LoadConfig(store.Home{Root: filepath.Join(r.home, ".munsu")})
				if err != nil {
					t.Fatal(err)
				}
				want := ""
				if i := slices.Index(c.args, "--fence"); i >= 0 {
					want = c.args[i+1]
				}
				role, level := "", ""
				if i := slices.Index(c.args, "--fence-role"); i >= 0 {
					role, level, _ = strings.Cut(c.args[i+1], "=")
				}
				if p := got.Projects[filepath.Base(repo)]; p.Fence != want || p.FenceRoles[role] != level || !slices.Contains(got.Plugins.Enabled, "iso") {
					t.Errorf("fence %q roles %v, enabled %v, want fence %q, role %s=%q and iso enabled", p.Fence, p.FenceRoles, got.Plugins.Enabled, want, role, level)
				}
			}
		})
	}
}

// TestInitFailedPluginLeavesNoFence: a --plugin that cannot be enabled refuses after the project
// is recorded, and the fence and fence_roles are not.
func TestInitFailedPluginLeavesNoFence(t *testing.T) {
	r := newRig(t, false)
	repo := cwd(t, true)
	r.installIso(t, "iso")
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), store.Config{})
	if code := r.run("init", "--plugin", "missing", "--plugin", "iso", "--fence", "strict", "--fence-role", "scout=strict"); code != 1 ||
		!strings.Contains(r.err.String(), "plugin missing is not installed") {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	got, err := store.LoadConfig(store.Home{Root: filepath.Join(r.home, ".munsu")})
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := got.Projects[filepath.Base(repo)]; !ok || p.Fence != "" || len(p.FenceRoles) != 0 || len(got.Plugins.Enabled) != 0 {
		t.Errorf("projects %+v enabled %v", got.Projects, got.Plugins.Enabled)
	}
}

// TestInitEnableSeesConfigWrittenDuringForm: a plugin enabled elsewhere while the form is open
// counts when init enables its --plugin values, so a second isolation plugin is refused.
func TestInitEnableSeesConfigWrittenDuringForm(t *testing.T) {
	r := newRig(t, true)
	cwd(t, true)
	r.installIso(t, "iso")
	r.installIso(t, "iso2")
	path := filepath.Join(r.home, ".munsu", "config.yaml")
	write(t, path, store.Config{})
	r.a.in = &onRead{iotest.OneByteReader(strings.NewReader("fresh\n2\n1\n6\n")), func() {
		write(t, path, store.Config{Plugins: store.PluginConfig{Enabled: []string{"iso2"}}})
	}}
	r.a.prompt, r.a.accessible = true, true
	if code := r.run("init", "--plugin", "iso"); code == 0 || !strings.Contains(r.err.String(), "isolation plugin iso2 is already enabled for all projects") {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	got, err := store.LoadConfig(store.Home{Root: filepath.Join(r.home, ".munsu")})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Plugins.Enabled, []string{"iso2"}) {
		t.Errorf("enabled %v", got.Plugins.Enabled)
	}
}

// TestInitProjectFlags: with --project, --host, --worktree and --layout write that project;
// without it they write the defaults. Fence flags write the project in both; a drop that removes
// nothing says so in a note. Project app records the opt-in scout=off.
func TestInitProjectFlags(t *testing.T) {
	for _, c := range []struct {
		name     string
		git      bool
		recorded string
		args     []string
		// note is the path or nothing-dropped note a run from this repository prints.
		note  string
		check func(t *testing.T, c *store.Config, repo string)
	}{
		{"project flags record a new project", true, "", []string{"--project", "web", "--host", "tmux", "--worktree", "git-worktree", "--layout", "fleet"}, "",
			func(t *testing.T, c *store.Config, repo string) {
				if got := c.Projects["web"]; got.Path != repo || got.Host != "tmux" || got.Worktree != "git-worktree" || got.Layout != "fleet" {
					t.Errorf("project web %+v", got)
				}
				if d := c.Defaults; d.Worktree != "direct" || d.Layout != "solo" {
					t.Errorf("defaults %+v", d)
				}
			}},
		{"project flags change a recorded project and keep its path", true, "", []string{"--project", "app", "--layout", "fleet"},
			"project app keeps its recorded path /src/app, not this repository $repo; to move it, edit its path with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor",
			func(t *testing.T, c *store.Config, _ string) {
				if got := c.Projects["app"]; got.Layout != "fleet" || got.Path != "/src/app" || len(c.Projects) != 1 {
					t.Errorf("projects %+v", c.Projects)
				}
				if c.Defaults.Layout != "solo" {
					t.Errorf("defaults %+v", c.Defaults)
				}
			}},
		{"project flags in the project's own repository print no path note", true, "web", []string{"--project", "web", "--layout", "fleet"}, "",
			func(t *testing.T, c *store.Config, repo string) {
				if got := c.Projects["web"]; got.Layout != "fleet" || got.Path != repo {
					t.Errorf("project web %+v", got)
				}
			}},
		{"flags without a project write the defaults", true, "web", []string{"--layout", "fleet"}, "",
			func(t *testing.T, c *store.Config, _ string) {
				if c.Defaults.Layout != "fleet" || c.Projects["web"].Layout != "" {
					t.Errorf("defaults %+v projects %+v", c.Defaults, c.Projects)
				}
			}},
		{"fence flags write the project", true, "web", []string{"--fence", "off", "--fence-role", "scout=off", "--fence-role", "reviewer=off"}, "",
			func(t *testing.T, c *store.Config, _ string) {
				if p := c.Projects["web"]; p.Fence != "off" || len(p.FenceRoles) != 2 || p.FenceRoles["scout"] != "off" || p.FenceRoles["reviewer"] != "off" {
					t.Errorf("project web %+v", p)
				}
			}},
		{"drop removes a role's opt-in", true, "", []string{"--project", "app", "--drop-fence-role", "scout"},
			"project app keeps its recorded path /src/app, not this repository $repo; to move it, edit its path with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor",
			func(t *testing.T, c *store.Config, _ string) {
				if p := c.Projects["app"]; len(p.FenceRoles) != 0 {
					t.Errorf("project app %+v", p)
				}
			}},
		{"drop wins over set", false, "", []string{"--project", "app", "--fence-role", "reviewer=off", "--drop-fence-role", "reviewer", "--drop-fence-role", "scout"},
			"nothing dropped for role reviewer: project app has no fence_roles entry for it",
			func(t *testing.T, c *store.Config, _ string) {
				if p := c.Projects["app"]; len(p.FenceRoles) != 0 {
					t.Errorf("project app %+v", p)
				}
			}},
		{"drop of a role with no entry changes nothing", false, "", []string{"--project", "app", "--drop-fence-role", "reviewer"},
			"nothing dropped for role reviewer: project app has no fence_roles entry for it",
			func(t *testing.T, c *store.Config, _ string) {
				if p := c.Projects["app"]; !maps.Equal(p.FenceRoles, map[string]string{"scout": "off"}) {
					t.Errorf("project app %+v", p)
				}
			}},
		{"drop with no project changes nothing", false, "", []string{"--drop-fence-role", "scout"},
			"nothing dropped: --drop-fence-role needs a project and this directory is not a git repository; run munsu init --project NAME --drop-fence-role ROLE",
			func(t *testing.T, c *store.Config, _ string) {
				if p := c.Projects["app"]; !maps.Equal(p.FenceRoles, map[string]string{"scout": "off"}) {
					t.Errorf("project app %+v", p)
				}
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			repo := cwd(t, c.git)
			cfg := store.Config{Projects: map[string]store.Project{"app": {Path: "/src/app", FenceRoles: map[string]string{"scout": "off"}}}}
			if c.recorded != "" {
				cfg.Projects[c.recorded] = store.Project{Path: repo}
			}
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), cfg)
			if code := r.run(append([]string{"init"}, c.args...)...); code != 0 {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			var out struct{ Notes []string }
			if err := json.Unmarshal(r.out.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			note := strings.ReplaceAll(c.note, "$repo", repo)
			moved := slices.DeleteFunc(slices.Clone(out.Notes), func(n string) bool {
				return !strings.Contains(n, "recorded path") && !strings.HasPrefix(n, "nothing dropped")
			})
			if note != "" && !slices.Equal(moved, []string{note}) || note == "" && len(moved) > 0 {
				t.Errorf("notes %q, want %q", out.Notes, note)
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

// TestInitOptInNote: with no isolation plugin the reader opt-in note names the --fence off step
// for writers until they hold their opt-in, fence off or a disabled isolation plugin, and each
// reader role of any layout that still lacks its opt-in after the call; with nothing left to opt
// in it prints no note. A config.yaml with no plugins key prints plugins as [].
func TestInitOptInNote(t *testing.T) {
	const line = "reader opt-in: project web has no active isolation plugin, so its seats run unfenced with full credentials; "
	for _, c := range []struct {
		name string
		args []string
		want string
		// disabled installs the isolation plugin iso and records the Human's disable of it.
		disabled bool
	}{
		{"writers not opted in", nil, line + "writers start only with munsu init --project web --fence off, and reader roles advisor, reviewer, scout only with munsu init --project web --fence-role advisor=off --fence-role reviewer=off --fence-role scout=off", false},
		{"fence off set", []string{"--fence", "off"}, line + "reader roles advisor, reviewer, scout start only with munsu init --project web --fence-role advisor=off --fence-role reviewer=off --fence-role scout=off", false},
		{"one reader opted in by this call", []string{"--fence", "off", "--fence-role", "reviewer=off", "--fence-role", "scout=off"}, line + "reader role advisor starts only with munsu init --project web --fence-role advisor=off", false},
		{"every reader opted in by this call", []string{"--fence", "off", "--fence-role", "advisor=off", "--fence-role", "reviewer=off", "--fence-role", "scout=off"}, "", false},
		{"writers opted in by the disabled isolation plugin", []string{"--fence-role", "advisor=off", "--fence-role", "reviewer=off", "--fence-role", "scout=off"}, "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			repo := cwd(t, true)
			cfg := "projects: {web: {path: " + repo + "}}\n"
			if c.disabled {
				r.installIso(t, "iso")
				cfg += "plugins: {disabled: [iso]}\n"
			}
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), []byte(cfg))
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
			if want := []string{c.want}; c.want == "" && len(out.Notes) != 0 || c.want != "" && !slices.Equal(out.Notes, want) {
				t.Errorf("notes %q, want %q", out.Notes, c.want)
			}
		})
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

// TestDoctorOptInPerProject: doctor prints one reader opt-in note per project with no active
// isolation plugin, naming only the opt-ins that project lacks, and it never changes the exit code.
func TestDoctorOptInPerProject(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), store.Config{Defaults: store.Defaults{Host: "tmux"},
		Projects: map[string]store.Project{"app": {Path: "/src/app", FenceRoles: map[string]string{"advisor": "off"}}, "web": {Path: "/src/web"}}})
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
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "reader opt-in: project app has no active isolation plugin, so its seats run unfenced") ||
		strings.Contains(lines[0], "advisor=off") || !strings.HasPrefix(lines[1], "reader opt-in: project web ") || !strings.Contains(lines[1], "--project web --fence-role advisor=off") {
		t.Errorf("notes %q", out.Notes)
	}
}
