package cli

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"go.yaml.in/yaml/v3"
)

// TestAdminGolden pins the TTY renders of the layout, harness and plugin commands at 80 and
// 120 columns. harness list runs each adapter's version_cmd: claude and pi are fakes on PATH,
// codex and omp are absent. app runs solo, whose soldier config.yaml sets to claude and reviewer
// to pi, so it needs claude on direct/off and pi on git-worktree/off; claude passed only on clone, pi
// only at another version. The user layouts are
// mine, which sets a model, long args and its own silent_after, a broken one and a copy of
// council-review, and for deep's own render, deep, which sets max_depth and no max_seats. The user adapter mine sets two ready markers, one of two lines, and a quiet_ignore regex with a quote, and only the user layouts own and lost, not app's solo, run it; lost names a prompt that does not exist, so check reads it broken and its verify step names own. p3 has a manifest but no exec, and p4, with two commands, is installed and in no config. bare drops the enabled plugin from
// config.yaml.
func TestAdminGolden(t *testing.T) {
	for _, c := range []struct {
		name  string
		args  []string
		code  int
		bare  bool
		width int
	}{
		{"admin-layout-show-80.tty.golden", []string{"layout", "show", "solo"}, 0, false, 80},
		{"admin-layout-show-120.tty.golden", []string{"layout", "show", "solo"}, 0, false, 120},
		{"admin-layout-show-mine-80.tty.golden", []string{"layout", "show", "mine"}, 0, false, 80},
		{"admin-layout-show-mine-120.tty.golden", []string{"layout", "show", "mine"}, 0, false, 120},
		{"admin-layout-show-deep-80.tty.golden", []string{"layout", "show", "deep"}, 0, false, 80},
		{"admin-layout-show-fleet-80.tty.golden", []string{"layout", "show", "fleet"}, 0, false, 80},
		{"admin-layout-show-council-80.tty.golden", []string{"layout", "show", "council"}, 0, false, 80},
		{"admin-layout-list-80.tty.golden", []string{"layout", "list"}, 0, false, 80},
		{"admin-layout-list-120.tty.golden", []string{"layout", "list"}, 0, false, 120},
		{"admin-harness-list-80.tty.golden", []string{"harness", "list"}, 0, false, 80},
		{"admin-harness-list-120.tty.golden", []string{"harness", "list"}, 0, false, 120},
		{"admin-harness-show-80.tty.golden", []string{"harness", "show", "claude"}, 0, false, 80},
		{"admin-harness-show-120.tty.golden", []string{"harness", "show", "claude"}, 0, false, 120},
		{"admin-harness-show-none-80.tty.golden", []string{"harness", "show", "codex"}, 0, false, 80},
		{"admin-harness-show-user-80.tty.golden", []string{"harness", "show", "mine"}, 0, false, 80},
		{"admin-plugin-list-80.tty.golden", []string{"plugin", "list"}, 0, false, 80},
		{"admin-plugin-list-120.tty.golden", []string{"plugin", "list"}, 0, false, 120},
		{"admin-plugin-list-empty-80.tty.golden", []string{"plugin", "list"}, 0, true, 80},
		{"admin-plugin-enable.tty.golden", []string{"plugin", "enable", "p1"}, 0, false, 0},
		{"admin-plugin-enable-quarantined.tty.golden", []string{"plugin", "enable", "p1"}, 0, false, 0},
		{"admin-plugin-enable-quarantined.json.golden", []string{"plugin", "enable", "p1"}, 0, false, 0},
		{"admin-plugin-enable-repin.tty.golden", []string{"plugin", "enable", "p1"}, 0, false, 0},
		{"admin-plugin-enable-installed.tty.golden", []string{"plugin", "enable", "p4"}, 0, false, 0},
		{"admin-plugin-enable-missing.tty.golden", []string{"plugin", "enable", "p9"}, 1, false, 0},
		{"admin-plugin-enable-missing-project.tty.golden", []string{"plugin", "enable", "p9", "--project", "app"}, 1, false, 0},
		{"admin-plugin-enable-noexec.tty.golden", []string{"plugin", "enable", "p3"}, 1, false, 0},
		{"admin-plugin-disable.tty.golden", []string{"plugin", "disable", "p1", "--project", "app"}, 0, false, 0},
		{"admin-plugin-doctor-empty.tty.golden", []string{"plugin", "doctor"}, 0, true, 0},
		{"admin-plugin-doctor-empty.json.golden", []string{"plugin", "doctor"}, 0, true, 0},
		{"admin-plugin-doctor-other.tty.golden", []string{"plugin", "doctor", "p9"}, 0, false, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, strings.HasSuffix(c.name, ".tty.golden"))
			r.a.width = c.width
			bin := t.TempDir()
			for name, v := range map[string]string{"claude": "2.1.400 (Claude Code)", "pi": "0.9.1"} {
				write(t, filepath.Join(bin, name), []byte("#!/bin/sh\necho '"+v+"'\n"))
				if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin+":/usr/bin:/bin")
			cfg := config.Config{Defaults: config.Defaults{Host: "tmux", Layout: "solo",
				Roles: map[string]config.Role{"soldier": {Harness: config.Names{"claude"}}, "reviewer": {Harness: config.Names{"pi"}}}},
				Plugins:  config.PluginConfig{Enabled: []string{"p1"}},
				Projects: map[string]config.Project{"app": {Path: "/src/app", DisabledPlugins: []string{"p2"}}}}
			if c.bare {
				cfg.Plugins, cfg.Projects = config.PluginConfig{}, nil
			}
			// A cause a hook recorded, and a pin mismatch that enable pins again.
			if cause := map[string]string{"admin-plugin-enable-quarantined.tty.golden": `output field "v" is not allowed`,
				"admin-plugin-enable-quarantined.json.golden": `output field "v" is not allowed`,
				"admin-plugin-enable-repin.tty.golden":        "manifest does not match its pin"}[c.name]; cause != "" {
				cfg.Plugins.Pins = map[string]config.Pin{"p1": {Quarantine: cause}}
			}
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), cfg)
			layouts := filepath.Join(r.home, ".munsu", "layouts")
			write(t, filepath.Join(layouts, "mine.yaml"), []byte("name: mine\nroles:\n  w: {harness: [omp, claude], count: 2, access: write, model: opus, "+
				"args: [--settings, /very/long/path/to/settings/file.json]}\n  r: {harness: pi, count: 1, access: read}\nlimits: {max_seats: 4}\nwatch: {silent_after: 5m}\n"))
			write(t, filepath.Join(layouts, "broken.yaml"), []byte("roles: [\n"))
			if strings.Contains(c.name, "-deep-") {
				write(t, filepath.Join(layouts, "deep.yaml"), []byte("name: deep\nroles:\n  w: {count: 1, access: write, hand_in: true, prompt: soldier.md}\n  r: {count: 1, access: read, prompt: reviewer.md}\nlimits: {max_depth: 2}\n"))
			}
			if strings.Contains(c.name, "-user-") {
				write(t, filepath.Join(r.home, ".munsu", "harnesses", "mine.yaml"), []byte("name: mine\nversion_cmd: [echo, \"1.0\"]\ncommand: [fakeagent]\nready: [\"READY >\", \"ok\\nnext\"]\nquiet_ignore: ['^it''s \\d+s$']\n"))
				for n, prompt := range map[string]string{"own": "soldier.md", "lost": "lost.md"} {
					write(t, filepath.Join(layouts, n+".yaml"), []byte("name: "+n+"\nroles:\n  w: {harness: mine, count: 1, access: write, hand_in: true, prompt: "+prompt+"}\n  r: {count: 1, access: read, prompt: reviewer.md}\n"))
				}
			}
			builtin, err := os.ReadFile(filepath.Join("..", "layout", "builtin", "layouts", "council-review.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(layouts, "council-review.yaml"), builtin)
			key := func(h string) string {
				a, err := harness.Load(h, filepath.Join(r.home, ".munsu", "harnesses"))
				if err != nil {
					t.Fatal(err)
				}
				return a.ArgsKey("", "", nil)
			}
			write(t, filepath.Join(r.home, ".munsu", "verified.yaml"), []byte("rows:\n"+
				"- {harness: claude, version: \"2.1.400\", provider: clone, args: "+key("claude")+", date: \"2026-10-20\"}\n"+
				"- {harness: pi, version: \"0.9.0\", provider: git-worktree, args: "+key("pi")+", date: \"2026-10-01\"}\n"))
			r.plugin(t)
			write(t, filepath.Join(r.home, ".munsu", "plugins", "p3", "plugin.yaml"), []byte("name: p3\nversion: 1\nexec: run\nhooks: [doctor]\nplatforms: [darwin, linux]\n"))
			write(t, filepath.Join(r.home, ".munsu", "plugins", "p4", "plugin.yaml"), []byte("name: p4\nversion: 1\nexec: run\nhooks: [doctor]\ncommands: [land, sync]\nplatforms: [darwin, linux]\n"))
			write(t, filepath.Join(r.home, ".munsu", "plugins", "p4", "run"), []byte("#!/bin/sh\n"))
			if code := r.run(c.args...); code != c.code {
				t.Fatalf("exit %d, want %d: %s%s", code, c.code, r.out.String(), r.err.String())
			}
			got := strings.ReplaceAll(r.out.String()+r.err.String(), r.home, "$HOME")
			if strings.Contains(got, "\x1b") {
				t.Errorf("output carries control bytes: %q", got)
			}
			golden(t, c.name, got)
		})
	}
}

// TestPluginListInstalled: plugin list shows a plugin dir that config.yaml does not name as
// installed, in JSON; a fresh home with no plugin dir lists only the built-in notify.
func TestPluginListInstalled(t *testing.T) {
	r := newRig(t, false)
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), config.Config{})
	notify := `{"name": "notify", "source": "built-in", "project": "", "state": "installed"}`
	for _, c := range []struct {
		name, want string
	}{
		{"fresh home", "[" + notify + "]"},
		{"plugin dir", `[{"name": "p1", "source": "user", "project": "", "state": "installed"}, ` + notify + "]"},
	} {
		if c.name == "plugin dir" {
			r.plugin(t)
		}
		var got, want any
		code := r.run("plugin", "list")
		if err := cmp.Or(json.Unmarshal(r.out.Bytes(), &got), json.Unmarshal([]byte(c.want), &want)); code != 0 || err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: exit %d %v: %s%s", c.name, code, err, r.out.String(), r.err.String())
		}
	}
}

// TestShowJSON: layout show and harness show print one object with the YAML keys (A6), and
// harness list is an array of names with their sources.
func TestShowJSON(t *testing.T) {
	r := newRig(t, false)
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), config.Config{})
	for _, c := range []struct {
		args []string
		path []string
		want any
	}{
		{[]string{"layout", "show", "solo"}, []string{"roles", "soldier", "hand_in"}, true},
		{[]string{"layout", "show", "solo"}, []string{"watch", "review_timeout"}, "45m0s"},
		{[]string{"harness", "show", "pi"}, []string{"adapter", "version_cmd"}, []any{"pi", "--version"}},
		{[]string{"harness", "show", "pi"}, []string{"verified"}, []any{}},
		{[]string{"harness", "list"}, nil, []any{map[string]any{"name": "claude", "source": "built-in"}, map[string]any{"name": "codex", "source": "built-in"},
			map[string]any{"name": "omp", "source": "built-in"}, map[string]any{"name": "pi", "source": "built-in"}}},
	} {
		if code := r.run(c.args...); code != 0 {
			t.Fatalf("%v: exit %d: %s", c.args, code, r.err.String())
		}
		var got any
		if err := json.Unmarshal(r.out.Bytes(), &got); err != nil {
			t.Fatalf("%v: %v\n%s", c.args, err, r.out.String())
		}
		for _, k := range c.path {
			got = got.(map[string]any)[k]
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v %v: got %#v, want %#v", c.args, c.path, got, c.want)
		}
	}
}

// TestHarnessShowStale: harness show marks a pass stale, saying why, once the adapter's command
// or a role's model as config.yaml fills it in changes its fingerprint; with the command and
// model it passed with, the pass is live.
func TestHarnessShowStale(t *testing.T) {
	const fake = "name: fake\nversion_cmd: [echo, \"1.0\"]\ncommand: [%s]\n"
	fp := func(model string) string {
		return (&harness.Adapter{Command: []string{"fakeagent"}, VersionCmd: []string{"echo", "1.0"}}).ArgsKey(model, "", nil)
	}
	for _, c := range []struct{ name, command, passed, model, stale string }{
		{"fakeagent", "fakeagent", "", "", ""},
		{"ghostbin", "ghostbin", "", "", "no layout role's model, effort and args under fake's spawn keys give its fingerprint " + fp("") + ", so start refuses it"},
		{"model from config.yaml", "fakeagent", "m1", "m1", ""},
		{"no model in config.yaml", "fakeagent", "m1", "", "no layout role's model, effort and args under fake's spawn keys give its fingerprint " + fp("m1") + ", so start refuses it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), config.Config{Defaults: config.Defaults{Roles: map[string]config.Role{"soldier": {Model: c.model}}}})
			write(t, filepath.Join(r.home, ".munsu", "harnesses", "fake.yaml"), []byte(fmt.Sprintf(fake, c.command)))
			write(t, filepath.Join(r.home, ".munsu", "verified.yaml"), []byte("rows:\n- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+fp(c.passed)+"}\n"))
			var got struct{ Verified []map[string]any }
			if code := r.run("harness", "show", "fake"); code != 0 || json.Unmarshal(r.out.Bytes(), &got) != nil || len(got.Verified) != 1 || cmp.Or(got.Verified[0]["stale"], any("")) != c.stale {
				t.Fatalf("exit %d, want stale %q: %s%s", code, c.stale, r.out.String(), r.err.String())
			}
		})
	}
}

// TestShowJSONOmitsUnset: layout show and harness show print only the keys a file sets, for
// every built-in, at any depth; the names list stays an array of strings.
func TestShowJSONOmitsUnset(t *testing.T) {
	r := newRig(t, false)
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), config.Config{})
	var empty func(path string, v any)
	empty = func(path string, v any) {
		switch v := v.(type) {
		case nil:
			t.Errorf("%s is null", path)
		case string:
			if v == "" {
				t.Errorf("%s is empty", path)
			}
		case bool:
			if !v {
				t.Errorf("%s is false", path)
			}
		case float64:
			if v == 0 {
				t.Errorf("%s is 0", path)
			}
		case []any:
			if len(v) == 0 {
				t.Errorf("%s is empty", path)
			}
			for _, e := range v {
				if e == "" && strings.HasSuffix(path, ".composer.herdr_empty") {
					continue // a blank composer line is a line the file sets
				}
				empty(path+"[]", e)
			}
		case map[string]any:
			if len(v) == 0 {
				t.Errorf("%s is empty", path)
			}
			for k, e := range v {
				empty(path+"."+k, e)
			}
		}
	}
	show := func(kind string, names []string) {
		for _, n := range names {
			if code := r.run(kind, "show", n); code != 0 {
				t.Fatalf("%s show %s: exit %d: %s", kind, n, code, r.err.String())
			}
			var got map[string]any
			if err := json.Unmarshal(r.out.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if kind == "harness" {
				delete(got, "verified")
			}
			empty(kind+" show "+n, got)
		}
	}
	show("layout", layout.Layouts.Builtins())
	show("harness", harness.Adapters.Builtins())
	if code := r.run("layout", "show", "solo"); code != 0 {
		t.Fatal(r.err.String())
	}
	var solo struct {
		Roles map[string]map[string]any
		Watch map[string]any
	}
	if err := json.Unmarshal(r.out.Bytes(), &solo); err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"access": "read", "count": 1.0, "prompt": "reviewer.md"}; !reflect.DeepEqual(solo.Roles["reviewer"], want) {
		t.Errorf("solo reviewer: got %v, want %v", solo.Roles["reviewer"], want)
	}
}

// TestFrozenLayoutRoundTrip: a task's layout.yaml is the marshalled layout, so the omitted zero
// keys must parse back to the same layout: for every built-in, a layout setting every key and one
// setting only a role.
func TestFrozenLayoutRoundTrip(t *testing.T) {
	const full = `name: full
standing: true
council: true
roles:
  soldier: {harness: [pi], count: 1, access: write, hand_in: true, prompt: soldier.md, args: [--a], model: m, effort: high,
    worktree: clone, project_config: true, can_start: true, can_spawn: [helper], can_manage: [helper], reports_to: lead}
  helper: {count: 2, access: read}
limits: {max_seats: 3, max_depth: 2}
watch: {silent_after: 10m, review_timeout: 1h}
children: {layouts: [solo], projects: [app], max: 2, depth: 2}
`
	const minimal = "roles: {soldier: {count: 1, access: write, hand_in: true}}\n"
	docs := map[string][]byte{"full": []byte(full), "minimal": []byte(minimal)}
	for _, n := range layout.Layouts.Builtins() {
		data, _, err := layout.Source(n, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		docs[n] = data
	}
	for n, data := range docs {
		l, err := layout.Parse(data)
		if err != nil {
			t.Fatalf("%s: %v", n, err)
		}
		frozen, err := yaml.Marshal(l)
		if err != nil {
			t.Fatal(err)
		}
		back, err := layout.Parse(frozen)
		if err != nil || !reflect.DeepEqual(l, back) {
			t.Errorf("%s: parsed back %+v, %v; want %+v\n%s", n, back, err, l, frozen)
		}
	}
}

// TestHarnessVersionReason: a version_cmd path that does not exist is not installed; one that
// fails another way prints a short reason, not Go's exec chain.
func TestHarnessVersionReason(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "noexec"), []byte("#!/bin/sh\necho 1.0.0\n"))
	write(t, filepath.Join(dir, "exits"), []byte("#!/bin/sh\nexit 3\n"))
	if err := os.Chmod(filepath.Join(dir, "exits"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"noexec": dir + "/noexec --version: permission denied",
		"exits": dir + "/exits --version: exit status 3", "missing": "not installed"} {
		write(t, filepath.Join(dir, name+".yaml"), []byte("name: "+name+"\nversion_cmd: ["+filepath.Join(dir, name)+", --version]\ncommand: [x]\n"))
		h := harnessLine(name, dir, &harness.Verified{}, nil)
		if got := h.version + "\n" + strings.Join(h.notes, "\n"); !strings.Contains(got, want) || strings.Contains(got, "fork/exec") || strings.Count(got, "not installed") != strings.Count(want, "not installed") {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
}

// TestListSource: layout list and harness list mark each entry built-in, user, or a user file
// shadowing a built-in, in JSON for all and on a TTY for the user files. A dangling user link
// reads as missing: one named like a built-in is the built-in, any other is a user entry.
func TestListSource(t *testing.T) {
	for _, c := range []struct {
		args   []string
		dir    string
		file   string
		name   string
		linked string // a built-in the user dir holds a dangling link of, as does gone
		want   map[string]string
	}{
		{[]string{"layout", "list"}, "layouts", "solo.yaml", "solo", "scout", map[string]string{"solo": "user, shadows built-in", "mine": "user", "scout": "built-in", "gone": "user"}},
		{[]string{"harness", "list"}, "harnesses", "pi.yaml", "pi", "claude", map[string]string{"pi": "user, shadows built-in", "mine": "user", "claude": "built-in", "gone": "user"}},
	} {
		t.Run(c.args[0], func(t *testing.T) {
			r := newRig(t, false)
			munsu := filepath.Join(r.home, ".munsu")
			write(t, filepath.Join(munsu, "config.yaml"), config.Config{})
			builtin, err := os.ReadFile(filepath.Join("..", c.args[0], "builtin", c.dir, c.file))
			if c.args[0] == "harness" {
				builtin, err = os.ReadFile(filepath.Join("..", "harness", "builtin", c.file))
			}
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(munsu, c.dir, c.file), builtin)
			write(t, filepath.Join(munsu, c.dir, "mine.yaml"), []byte(strings.Replace(string(builtin), "name: "+c.name, "name: mine", 1)))
			for _, n := range []string{c.linked, "gone"} {
				if err := os.Symlink(filepath.Join(munsu, "nowhere"), filepath.Join(munsu, c.dir, n+".yaml")); err != nil {
					t.Fatal(err)
				}
			}
			if code := r.run(c.args...); code != 0 {
				t.Fatalf("exit %d: %s", code, r.err.String())
			}
			var got []map[string]string
			if err := json.Unmarshal(r.out.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			have := map[string]string{}
			for _, e := range got {
				have[e["name"]] = e["source"]
			}
			for n, src := range c.want {
				if have[n] != src {
					t.Errorf("%s: source %q, want %q in %v", n, have[n], src, have)
				}
			}
			if c.args[0] == "harness" {
				tty := newRig(t, true)
				tty.a.width = 120
				write(t, filepath.Join(tty.home, ".munsu", "config.yaml"), config.Config{})
				write(t, filepath.Join(tty.home, ".munsu", c.dir, c.file), builtin)
				if code := tty.run(c.args...); code != 0 {
					t.Fatalf("exit %d: %s", code, tty.err.String())
				}
				if out := tty.out.String(); !strings.Contains(out, "pi (user, shadows built-in)") || strings.Contains(out, "claude (") {
					t.Errorf("harness list marks:\n%s", out)
				}
			}
		})
	}
}

// TestLayoutShowErrors: layout show prints a user layout that check refuses, with its errors
// in JSON and in a panel, and exits 0; a sound layout has none, and nor has --yaml.
func TestLayoutShowErrors(t *testing.T) {
	const cycle = "name: cyc\nroles:\n  w: {harness: claude, count: 1, access: write, hand_in: true, prompt: soldier.md, reports_to: x}\n  x: {harness: nosuch, count: 1, access: write, prompt: soldier.md, reports_to: w}\n"
	for _, c := range []struct {
		name, body string
		args       []string
		tty        bool
		want       []string
	}{
		{"broken layout in JSON", cycle, []string{"layout", "show", "cyc"}, false,
			[]string{"role w: reports_to forms a cycle", `role x: unknown harness "nosuch"; list adapters with munsu harness list`}},
		{"broken layout on a TTY", cycle, []string{"layout", "show", "cyc"}, true, []string{"Errors", "role w: reports_to forms a cycle", "fix them, then run munsu check"}},
		{"broken layout as YAML", cycle, []string{"layout", "show", "cyc", "--yaml"}, false, nil},
		{"built-in layout", "", []string{"layout", "show", "solo"}, false, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.tty)
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), config.Config{})
			if c.body != "" {
				write(t, filepath.Join(r.home, ".munsu", "layouts", "cyc.yaml"), []byte(c.body))
			}
			if code := r.run(c.args...); code != 0 {
				t.Fatalf("exit %d: %s", code, r.err.String())
			}
			out := r.out.String()
			if c.tty || len(c.want) == 0 {
				if c.tty {
					for _, w := range c.want {
						if !strings.Contains(out, w) {
							t.Errorf("no %q in\n%s", w, out)
						}
					}
				} else if strings.Contains(out, "errors") {
					t.Errorf("errors in\n%s", out)
				}
				return
			}
			var got struct{ Errors []string }
			if err := json.Unmarshal(r.out.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			for _, w := range c.want {
				if !slices.ContainsFunc(got.Errors, func(e string) bool { return strings.Contains(e, w) }) {
					t.Errorf("no %q in %q", w, got.Errors)
				}
			}
		})
	}
}

// TestAdminErrors: each refusal of layout show, harness show and plugin enable names what
// failed and the next step, beside its nearest valid row. b1 to b5 are broken plugins.
func TestAdminErrors(t *testing.T) {
	const fix = "; fix it, then run munsu plugin enable "
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"layout show unknown", []string{"layout", "show", "nope"}, `no layout "nope" in $HOME/.munsu/layouts/ or the built-in layouts; list them with munsu layout list`},
		{"layout show broken", []string{"layout", "show", "broken"}, "$HOME/.munsu/layouts/broken.yaml: yaml: line 1: did not find expected node content; fix it, then run munsu check"},
		{"layout show known", []string{"layout", "show", "solo"}, ""},
		{"harness show unknown", []string{"harness", "show", "nope"}, `unknown harness "nope"; list adapters with munsu harness list, or add one as ~/.munsu/harnesses/<name>.yaml`},
		{"harness show broken", []string{"harness", "show", "broken"}, "$HOME/.munsu/harnesses/broken.yaml: yaml: line 1: colour is not a key at the top level; fix it, then run munsu check"},
		{"harness verify unknown", []string{"harness", "verify", "nope", "--project", "app"}, `unknown harness "nope"; list adapters with munsu harness list, or add one as ~/.munsu/harnesses/<name>.yaml`},
		{"harness verify broken", []string{"harness", "verify", "broken", "--project", "app"}, "$HOME/.munsu/harnesses/broken.yaml: yaml: line 1: colour is not a key at the top level; fix it, then run munsu check"},
		{"harness show known", []string{"harness", "show", "pi"}, ""},
		{"enable without exec for a project", []string{"plugin", "enable", "b1", "--project", "app"}, "plugin b1: exec $HOME/.munsu/plugins/b1/run does not exist" + fix + "b1 --project app"},
		{"enable with a bad manifest", []string{"plugin", "enable", "b2"}, "plugin b2 manifest: yaml: line 1: hook is not a key in plugin.yaml" + fix + "b2"},
		{"enable with an exec outside", []string{"plugin", "enable", "b3"}, `plugin b3: exec "/bin/sh" is outside the plugin dir` + fix + "b3"},
		{"enable with a dir as exec", []string{"plugin", "enable", "b4"}, "plugin b4: exec $HOME/.munsu/plugins/b4 is not a regular file" + fix + "b4"},
		{"enable with a core command", []string{"plugin", "enable", "b5"}, `plugin b5 command "stop" collides with a core command` + fix + "b5"},
		{"enable with a command cobra adds", []string{"plugin", "enable", "b6"}, `plugin b6 command "__complete" collides with a core command` + fix + "b6"},
		{"enable with a command near a core one", []string{"plugin", "enable", "b7"}, ""},
		{"enable for an unknown project", []string{"plugin", "enable", "p1", "--project", "nope"}, `no project "nope" in config.yaml; list them with munsu config show`},
		{"disable for an unknown project", []string{"plugin", "disable", "p1", "--project", "nope"}, `no project "nope" in config.yaml; list them with munsu config show`},
		{"enable a sound plugin", []string{"plugin", "enable", "p1", "--project", "app"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			r.plugin(t)
			munsu := filepath.Join(r.home, ".munsu")
			write(t, filepath.Join(munsu, "config.yaml"), config.Config{Defaults: config.Defaults{Host: "tmux"}, Projects: map[string]config.Project{"app": {Path: "/src/app"}}})
			write(t, filepath.Join(munsu, "layouts", "broken.yaml"), []byte("roles: [\n"))
			write(t, filepath.Join(munsu, "harnesses", "broken.yaml"), []byte("colour: red\n"))
			for name, m := range map[string]string{"b1": "exec: run\n", "b2": "hook: [doctor]\n", "b3": "exec: /bin/sh\n", "b4": "exec: .\n",
				"b5": "exec: run\ncommands: [stop]\n", "b6": "exec: run\ncommands: [__complete]\n", "b7": "exec: run\ncommands: [stops]\n"} {
				if name != "b1" {
					write(t, filepath.Join(munsu, "plugins", name, "run"), []byte("#!/bin/sh\n"))
				}
				write(t, filepath.Join(munsu, "plugins", name, "plugin.yaml"), []byte(m+"name: "+name+"\nplatforms: [darwin, linux]\n"))
			}
			code := r.run(c.args...)
			var got struct{ Error string }
			if c.want != "" {
				json.Unmarshal(r.err.Bytes(), &got)
			}
			want := strings.ReplaceAll(c.want, "$HOME", r.home)
			if code != map[bool]int{true: 0, false: 1}[c.want == ""] || got.Error != want {
				t.Errorf("exit %d, error %q, want %q\n%s", code, got.Error, want, r.err.String())
			}
		})
	}
}

// TestHarnessListConcurrent: harness list runs every version_cmd at once and prints the
// adapters in order. Each fake exits 1 unless all four have started within 5 s.
func TestHarnessListConcurrent(t *testing.T) {
	r := newRig(t, true)
	bin, marks := t.TempDir(), t.TempDir()
	t.Setenv("MARKS", marks)
	for _, name := range []string{"claude", "codex", "omp", "pi"} {
		write(t, filepath.Join(bin, name), []byte(`#!/bin/sh
touch "$MARKS/$(basename "$0")"
i=0
while [ "$(ls "$MARKS" | wc -l)" -lt 4 ]; do
	i=$((i+1))
	[ $i -gt 50 ] && exit 1
	sleep 0.1
done
echo 1.0.0
`))
		if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), config.Config{})
	if code := r.run("harness", "list"); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	var heads []string
	for _, l := range strings.Split(r.out.String(), "\n") {
		if f := strings.Fields(strings.Trim(l, "│ ")); len(f) > 1 && slices.Contains([]string{"claude", "codex", "omp", "pi"}, f[0]) {
			heads = append(heads, f[0]+" "+f[1])
		}
	}
	want := []string{"claude 1.0.0", "codex 1.0.0", "omp 1.0.0", "pi 1.0.0"}
	if !reflect.DeepEqual(heads, want) {
		t.Errorf("got %q, want %q", heads, want)
	}
}
