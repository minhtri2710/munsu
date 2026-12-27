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
	"github.com/minhtri2710/munsu/internal/store"
)

func TestAdminGolden(t *testing.T) {
	for _, c := range []struct {
		name  string
		args  []string
		code  int
		bare  bool
		width int
		want  []string
	}{
		{"admin-layout-show-80.tty.golden", []string{"layout", "show", "solo"}, 0, false, 80, nil},
		{"admin-layout-show-mine-80.tty.golden", []string{"layout", "show", "mine"}, 0, false, 80, nil},
		{"admin-layout-show-mine-120.tty.golden", []string{"layout", "show", "mine"}, 0, false, 120, nil},
		{"admin-layout-show-deep-80.tty.golden", []string{"layout", "show", "deep"}, 0, false, 80, nil},
		{"admin-layout-show-standing-80.tty.golden", []string{"layout", "show", "standing"}, 0, false, 80, nil},
		{"admin-layout-show-council-80.tty.golden", []string{"layout", "show", "council"}, 0, false, 80, nil},
		{"admin-layout-show-errors-80.tty.golden", []string{"layout", "show", "errors"}, 0, false, 80, nil},
		{"admin-layout-list-80.tty.golden", []string{"layout", "list"}, 0, false, 80, nil},
		{"admin-harness-list-80.tty.golden", []string{"harness", "list"}, 0, false, 80, nil},
		{"admin-harness-list-120.tty.golden", []string{"harness", "list"}, 0, false, 120, nil},
		{"admin-harness-show-80.tty.golden", []string{"harness", "show", "claude"}, 0, false, 80, nil},
		{"admin-harness-show-none-80.tty.golden", []string{"harness", "show", "codex"}, 0, false, 80, nil},
		{"admin-harness-show-user-80.tty.golden", []string{"harness", "show", "mine"}, 0, false, 80, nil},
		{"admin-plugin-list-80.tty.golden", []string{"plugin", "list"}, 0, false, 80, nil},
		{"admin-plugin-list-empty-80.tty.golden", []string{"plugin", "list"}, 0, true, 80, nil},
		{"plugin enable", []string{"plugin", "enable", "p1"}, 0, false, 0, []string{"enabled", "p1", "all projects", "munsu plugin doctor p1"}},
		{"plugin enable quarantined", []string{"plugin", "enable", "p1"}, 0, false, 0, []string{"enabled", "p1", "quarantined", `output field "v" is not allowed`, "munsu plugin doctor p1"}},
		{"admin-plugin-enable-quarantined.json.golden", []string{"plugin", "enable", "p1"}, 0, false, 0, nil},
		{"plugin enable repin", []string{"plugin", "enable", "p1"}, 0, false, 0, []string{"enabled", "p1", "munsu plugin doctor p1"}},
		{"plugin enable installed", []string{"plugin", "enable", "p4"}, 0, false, 0, []string{"enabled", "p4", "munsu plugin doctor p4"}},
		{"plugin enable missing", []string{"plugin", "enable", "p9"}, 1, false, 0, []string{"ERROR", "p9 is not installed", "install it there", "munsu plugin enable p9"}},
		{"plugin enable missing --project", []string{"plugin", "enable", "p9", "--project", "app"}, 1, false, 0, []string{"ERROR", "p9 is not installed", "munsu plugin enable p9 --project app"}},
		{"plugin enable noexec", []string{"plugin", "enable", "p3"}, 1, false, 0, []string{"ERROR", "p3", "does not exist", "fix it", "munsu plugin enable p3"}},
		{"plugin disable", []string{"plugin", "disable", "p1", "--project", "app"}, 0, false, 0, []string{"disabled", "p1", "project app"}},
		{"admin-plugin-doctor-empty.json.golden", []string{"plugin", "doctor"}, 0, true, 0, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, !strings.HasSuffix(c.name, ".json.golden"))
			r.a.width = c.width
			bin := t.TempDir()
			for name, v := range map[string]string{"claude": "2.1.400 (Claude Code)", "pi": "0.9.1"} {
				write(t, filepath.Join(bin, name), []byte("#!/bin/sh\necho '"+v+"'\n"))
				noErr(t, os.Chmod(filepath.Join(bin, name), 0o755))
			}
			t.Setenv("PATH", bin+":/usr/bin:/bin")
			cfg := config.Config{Defaults: config.Defaults{Host: "tmux", Layout: "solo",
				Roles: map[string]config.Role{"soldier": {Harness: config.Names{"claude"}}, "reviewer": {Harness: config.Names{"pi"}}}},
				Plugins:  config.PluginConfig{Enabled: []string{"p1"}},
				Projects: map[string]config.Project{"app": {Path: "/src/app", DisabledPlugins: []string{"p2"}}}}
			if c.bare {
				cfg.Plugins, cfg.Projects = config.PluginConfig{}, nil
			}
			if cause := map[string]string{"plugin enable quarantined": `output field "v" is not allowed`,
				"admin-plugin-enable-quarantined.json.golden": `output field "v" is not allowed`,
				"plugin enable repin":                         "manifest does not match its pin"}[c.name]; cause != "" {
				cfg.Plugins.Pins = map[string]config.Pin{"p1": {Quarantine: cause}}
			}
			write(t, r.h.Config(), cfg)
			write(t, r.h.Layouts("mine.yaml"), []byte("name: mine\nroles:\n  w: {harness: [omp, claude], count: 1, access: write, hand_in: true, prompt: soldier.md, model: opus, "+
				"args: [--settings, /very/long/path/to/settings/file.json]}\n  r: {harness: pi, count: 1, access: read, prompt: reviewer.md}\nlimits: {max_seats: 4}\nwatch: {silent_after: 5m}\n"))
			write(t, r.h.Layouts("broken.yaml"), []byte("roles: [\n"))
			if strings.Contains(c.name, "-deep-") {
				write(t, r.h.Layouts("deep.yaml"), []byte("name: deep\nroles:\n  w: {count: 1, access: write, hand_in: true, prompt: soldier.md}\n  r: {count: 1, access: read, prompt: reviewer.md}\nlimits: {max_depth: 2}\n"))
			}
			if strings.Contains(c.name, "-standing-") {
				write(t, r.h.Layouts("standing.yaml"), []byte("name: standing\nstanding: true\nroles:\n  captain: {count: 1, access: none, prompt: soldier.md, reports_to: lead, can_start: true, can_manage: [review, restart, stop]}\n"+
					"children: {layouts: [solo, council-review, squad, scout], max: 4, depth: 1}\n"))
			}
			if strings.Contains(c.name, "-errors-") {
				write(t, r.h.Layouts("errors.yaml"), []byte("name: errors\nroles:\n  w: {harness: claude, count: 1, access: write, hand_in: true, prompt: soldier.md, reports_to: x}\n  x: {harness: nosuch, count: 1, access: write, prompt: soldier.md, reports_to: w}\n"))
			}
			if strings.Contains(c.name, "-user-") {
				write(t, r.h.Harnesses("mine.yaml"), []byte("name: mine\nversion_cmd: [echo, \"1.0\"]\ncommand: [fakeagent]\nready: [\"READY >\", \"ok\\nnext\"]\nquiet_ignore: ['^it''s \\d+s$']\n"))
				for n, prompt := range map[string]string{"own": "soldier.md", "lost": "lost.md"} {
					write(t, r.h.Layouts(n+".yaml"), []byte("name: "+n+"\nroles:\n  w: {harness: mine, count: 1, access: write, hand_in: true, prompt: "+prompt+"}\n  r: {count: 1, access: read, prompt: reviewer.md}\n"))
				}
			}
			builtin, isBuiltin, err := layout.Source("council-review", t.TempDir())
			if err != nil || !isBuiltin {
				t.Fatalf("built-in council-review: %v, built-in %v", err, isBuiltin)
			}
			write(t, r.h.Layouts("council-review.yaml"), builtin)
			key := func(h string) string {
				a, err := harness.Load(h, r.h.Harnesses())
				noErr(t, err)
				return a.ArgsKey("", "", nil)
			}
			write(t, r.h.Verified(), []byte("rows:\n"+
				"- {harness: claude, version: \"2.1.400\", provider: clone, args: "+key("claude")+", date: \"2026-10-20\"}\n"+
				"- {harness: pi, version: \"0.9.0\", provider: clone, args: "+key("pi")+", date: \"2026-10-01\"}\n"))
			r.plugin(t)
			write(t, r.h.Plugins("p3", "plugin.yaml"), []byte("name: p3\nversion: 1\nexec: run\nhooks: [doctor]\nplatforms: [darwin, linux]\n"))
			write(t, r.h.Plugins("p4", "plugin.yaml"), []byte("name: p4\nversion: 1\nexec: run\nhooks: [doctor]\ncommands: [land, sync]\nplatforms: [darwin, linux]\n"))
			write(t, r.h.Plugins("p4", "run"), []byte("#!/bin/sh\n"))
			if code := r.run(c.args...); code != c.code {
				t.Fatalf("exit %d, want %d: %s%s", code, c.code, r.out.String(), r.err.String())
			}
			got := strings.ReplaceAll(r.out.String()+r.err.String(), r.home, "$HOME")
			if strings.Contains(got, "\x1b") {
				t.Errorf("output carries control bytes: %q", got)
			}
			if c.want == nil {
				golden(t, c.name, got)
				return
			}
			for _, k := range c.want {
				if !strings.Contains(got, k) {
					t.Errorf("output lacks %q: %s", k, got)
				}
			}
			if !strings.Contains(c.name, "quarantined") && strings.Contains(got, "quarantined") {
				t.Errorf("output names a quarantine: %s", got)
			}
		})
	}
}

func TestPluginListInstalled(t *testing.T) {
	r := newRig(t, false)
	write(t, r.h.Config(), config.Config{})
	notify := `{"name": "notify", "source": "built-in", "project": "", "state": "installed"}`
	gitDelivery := `{"name": "git-delivery", "source": "built-in", "project": "", "state": "installed"}`
	delivery := `{"name": "github-delivery", "source": "built-in", "project": "", "state": "installed"}`
	for _, c := range []struct {
		name, want string
	}{
		{"fresh home", "[" + gitDelivery + "," + delivery + "," + notify + "]"},
		{"plugin dir", `[{"name": "p1", "source": "user", "project": "", "state": "installed"}, ` + gitDelivery + "," + delivery + "," + notify + "]"},
		{"plugin dir that cannot be read", ""},
	} {
		if c.name == "plugin dir" {
			r.plugin(t)
		}
		if c.want == "" {
			os.Chmod(r.h.Plugins(), 0)
			code := r.run("plugin", "list")
			os.Chmod(r.h.Plugins(), 0o700)
			if code == 0 || !strings.Contains(r.err.String(), r.h.Plugins()) || !strings.Contains(r.err.String(), "permission denied") {
				t.Errorf("%s: exit %d: %s%s", c.name, code, r.out.String(), r.err.String())
			}
			continue
		}
		var got, want any
		code := r.run("plugin", "list")
		if err := cmp.Or(json.Unmarshal(r.out.Bytes(), &got), json.Unmarshal([]byte(c.want), &want)); code != 0 || err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: exit %d %v: %s%s", c.name, code, err, r.out.String(), r.err.String())
		}
	}
}

func TestShowJSON(t *testing.T) {
	r := newRig(t, false)
	write(t, r.h.Config(), config.Config{})
	write(t, r.h.Layouts("zero.yaml"), []byte("name: zero\nroles:\n  w: {count: 0, access: write, hand_in: true, prompt: soldier.md}\n"))
	for _, c := range []struct {
		args []string
		path []string
		want any
	}{
		{[]string{"layout", "show", "solo"}, []string{"roles", "soldier", "hand_in"}, true},
		{[]string{"layout", "show", "zero"}, []string{"roles", "w", "count"}, float64(0)},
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

func TestHarnessShowStale(t *testing.T) {
	const fake = "name: fake\nversion_cmd: [echo, \"1.0\"]\ncommand: [%s]\n"
	fp := func(model string) string {
		return (&harness.Adapter{Command: []string{"fakeagent"}, VersionCmd: []string{"echo", "1.0"}}).ArgsKey(model, "", nil)
	}
	for _, c := range []struct{ name, command, passed, model, stale string }{
		{"fakeagent", "fakeagent", "", "", ""},
		{"ghostbin", "ghostbin", "", "", "no layout role's model, effort and args under fake's spawn keys give its fingerprint " + fp("") + ", so start refuses it"},
		{"model from config.yaml", "fakeagent", "m1", "m1", ""},
		{"model from a profile", "fakeagent", "m1", "", ""},
		{"no model in config.yaml", "fakeagent", "m1", "", "no layout role's model, effort and args under fake's spawn keys give its fingerprint " + fp("m1") + ", so start refuses it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			cfg := config.Config{Defaults: config.Defaults{Roles: map[string]config.Role{"soldier": {Model: c.model}}}}
			if c.name == "model from a profile" {
				cfg.Profiles = map[string]config.Profile{"fast": {Harness: "fake", Model: "m1", Use: "small edits"}}
			}
			write(t, r.h.Config(), cfg)
			write(t, r.h.Harnesses("fake.yaml"), []byte(fmt.Sprintf(fake, c.command)))
			write(t, r.h.Verified(), []byte("rows:\n- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+fp(c.passed)+"}\n"))
			var got struct{ Verified []map[string]any }
			if code := r.run("harness", "show", "fake"); code != 0 || json.Unmarshal(r.out.Bytes(), &got) != nil || len(got.Verified) != 1 || cmp.Or(got.Verified[0]["stale"], any("")) != c.stale {
				t.Fatalf("exit %d, want stale %q: %s%s", code, c.stale, r.out.String(), r.err.String())
			}
		})
	}
}

// TestHarnessFailedVerify: the last failed verify shows in harness show and list, with a pass of
// its key or without one.
func TestHarnessFailedVerify(t *testing.T) {
	key := (&harness.Adapter{Command: []string{"fakeagent"}, VersionCmd: []string{"echo", "1.0"}}).ArgsKey("", "", nil)
	pass := "rows:\n- {harness: fake, version: \"1.0\", provider: git-worktree, args: " + key + "}\n"
	// Two providers fail with the same line in the same second.
	failed := "failed:\n- {harness: fake, version: \"1.0\", provider: git-worktree, args: " + key + ", at: \"2026-11-14T06:40:01Z\", cause: \"idle: no prompt\"}\n" +
		"- {harness: fake, version: \"1.0\", provider: clone, args: " + key + ", at: \"2026-11-14T06:40:01Z\", cause: \"idle: no prompt\"}\n"
	const line = "the last verify failed at 2026-11-14T06:40:01Z: idle: no prompt"
	for _, c := range []struct {
		name, file string
		live       bool
	}{
		{"no pass", failed, false},
		{"a pass and a newer failure", pass + failed, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var outs []string // show as JSON, then show and list as text
			for _, tty := range []bool{false, true} {
				r := newRig(t, tty)
				r.a.width = 400
				write(t, r.h.Config(), config.Config{})
				write(t, r.h.Harnesses("fake.yaml"), []byte("name: fake\nversion_cmd: [echo, \"1.0\"]\ncommand: [fakeagent]\n"))
				write(t, r.h.Verified(), []byte(c.file))
				runs := [][]string{{"harness", "show", "fake"}}
				if tty {
					runs = append(runs, []string{"harness", "list"})
				}
				for _, args := range runs {
					if code := r.run(args...); code != 0 {
						t.Fatalf("%v: exit %d: %s", args, code, r.err.String())
					}
					outs = append(outs, r.out.String())
				}
			}
			var got struct{ Verified, Failed []map[string]any }
			if err := json.Unmarshal([]byte(outs[0]), &got); err != nil || len(got.Failed) != 2 || got.Failed[0]["cause"] != "idle: no prompt" || (len(got.Verified) == 1) != c.live {
				t.Errorf("show JSON %s: %v", outs[0], err)
			}
			var row string
			for _, l := range strings.Split(outs[2], "\n") {
				if f := strings.Fields(strings.Trim(l, "│ ")); len(f) > 0 && f[0] == "fake" && row == "" {
					row = l
				}
			}
			// The clone cell fails either way; the git-worktree cell fails only with no pass.
			failedCells := 2
			if c.live {
				failedCells = 1
			}
			if strings.Count(row, "failed") != failedCells || strings.Contains(row, "pass") != c.live {
				t.Errorf("list row %q, want a pass %v:\n%s", row, c.live, outs[2])
			}
			for _, view := range outs[1:] {
				for _, p := range []string{"clone", "git-worktree"} {
					if !strings.Contains(view, "1.0 "+p+": "+line) {
						t.Errorf("no note for the failure of %s:\n%s", p, view)
					}
				}
			}
		})
	}
}

func TestShowJSONOmitsUnset(t *testing.T) {
	r := newRig(t, false)
	write(t, r.h.Config(), config.Config{})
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
			noErr(t, json.Unmarshal(r.out.Bytes(), &got))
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
	noErr(t, json.Unmarshal(r.out.Bytes(), &solo))
	if want := map[string]any{"access": "read", "count": 1.0, "prompt": "reviewer.md"}; !reflect.DeepEqual(solo.Roles["reviewer"], want) {
		t.Errorf("solo reviewer: got %v, want %v", solo.Roles["reviewer"], want)
	}
}

// TestHarnessListAsks: a role that names no harness asks for one that can run it, not for each.
func TestHarnessListAsks(t *testing.T) {
	const verify, one, codex = "munsu harness verify claude --project app", "needs a harness that can run its roles, and none is installed", "install codex"
	for _, c := range []struct {
		name            string
		installed, pass bool
		role            config.Names
		want, not       []string
		reader          bool
	}{
		{"one passed", true, true, nil, []string{"✓ pass"}, []string{"needs", "install "}, false},
		{"one installed", true, false, nil, []string{verify}, []string{one, "install "}, false},
		{"none installed", false, false, nil, []string{one, "install one of claude, codex, omp, pi"}, []string{codex}, false},
		{"a role names one that is not installed", true, true, config.Names{"codex"}, []string{"codex: project app needs it", codex}, []string{one}, false},
		{"one passed and cannot isolate the reader", true, true, nil, []string{one, "install one of omp, pi"}, []string{verify}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, true)
			r.a.width = 200
			bin := t.TempDir()
			t.Setenv("PATH", bin)
			if c.installed {
				write(t, filepath.Join(bin, "claude"), []byte("#!/bin/sh\necho 2.1.400\n"))
				noErr(t, os.Chmod(filepath.Join(bin, "claude"), 0o755))
			}
			write(t, r.h.Config(), config.Config{Defaults: config.Defaults{Layout: "writer", Roles: map[string]config.Role{"soldier": {Harness: c.role}}},
				Projects: map[string]config.Project{"app": {Path: "/src/app"}}})
			if c.reader {
				write(t, r.h.Layouts("writer.yaml"), []byte("name: writer\nroles:\n  soldier: {count: 1, access: write, hand_in: true, prompt: soldier.md}\n  reviewer: {count: 1, access: read, prompt: reviewer.md}\n"))
				write(t, r.h.Harnesses("claude.yaml"), []byte("name: claude\nversion_cmd: [claude, --version]\ncommand: [claude]\n"))
			}
			a, err := harness.Load("claude", r.h.Harnesses())
			noErr(t, err)
			if c.pass {
				write(t, r.h.Verified(), []byte("rows:\n- {harness: claude, version: \"2.1.400\", provider: direct, args: "+a.ArgsKey("", "", nil)+"}\n"))
			}
			if code := r.run("harness", "list"); code != 0 {
				t.Fatalf("exit %d: %s", code, r.err.String())
			}
			_, got, _ := strings.Cut(r.out.String(), "not verified")
			for _, tok := range c.want {
				if !strings.Contains(r.out.String(), tok) {
					t.Errorf("output lacks %q:\n%s", tok, r.out.String())
				}
			}
			for _, tok := range c.not {
				if strings.Contains(got, tok) {
					t.Errorf("notes and steps hold %q:\n%s", tok, got)
				}
			}
		})
	}
}

func TestHarnessVersionReason(t *testing.T) {
	r := newRig(t, true)
	r.a.width = 400
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	write(t, r.h.Config(), config.Config{})
	write(t, filepath.Join(dir, "noexec"), []byte("#!/bin/sh\necho 1.0.0\n"))
	write(t, filepath.Join(dir, "exits"), []byte("#!/bin/sh\nexit 3\n"))
	noErr(t, os.Chmod(filepath.Join(dir, "exits"), 0o755))
	for _, name := range []string{"noexec", "exits", "missing"} {
		write(t, r.h.Harnesses(name+".yaml"), []byte("name: "+name+"\nversion_cmd: ["+filepath.Join(dir, name)+", --version]\ncommand: [x]\n"))
	}
	if code := r.run("harness", "list"); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	out := r.out.String()
	rows := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(strings.Trim(l, "│ ")); len(f) > 0 {
			rows[f[0]] = l
		}
	}
	for name, version := range map[string]string{"noexec": "no version", "exits": "no version", "missing": "not installed"} {
		if !strings.Contains(rows[name], version) {
			t.Errorf("%s row %q, want %q", name, rows[name], version)
		}
	}
	for _, want := range []string{dir + "/noexec --version: permission denied", dir + "/exits --version: exit status 3"} {
		if !strings.Contains(out, want) || strings.Contains(out, "fork/exec") {
			t.Errorf("notes lack %q or name fork/exec:\n%s", want, out)
		}
	}
}

func TestListSource(t *testing.T) {
	for _, c := range []struct {
		args    []string
		builtin func(dir, name string) ([]byte, bool, error)
		user    func(store.Home, ...string) string
		file    string
		name    string
		linked  string // a built-in the user dir holds a dangling link of, as does gone
		broken  string // a replacement in the built-in that loads but fails validation, as file broken; "" for none
		want    map[string]string
	}{
		{[]string{"layout", "list"}, layout.Layouts.Load, store.Home.Layouts, "solo.yaml", "solo", "scout", "count: 1, access: write", map[string]string{"solo": "user, shadows built-in", "mine": "user", "scout": "built-in", "gone": "user", "broken": "user"}},
		{[]string{"harness", "list"}, harness.Adapters.Load, store.Home.Harnesses, "pi.yaml", "pi", "claude", "", map[string]string{"pi": "user, shadows built-in", "mine": "user", "claude": "built-in", "gone": "user"}},
	} {
		t.Run(c.args[0], func(t *testing.T) {
			r := newRig(t, false)
			write(t, r.h.Config(), config.Config{})
			builtin, isBuiltin, err := c.builtin(t.TempDir(), c.name)
			if err != nil || !isBuiltin {
				t.Fatalf("built-in %s: %v, built-in %v", c.name, err, isBuiltin)
			}
			write(t, c.user(r.h, c.file), builtin)
			brokenYAML := []byte(strings.Replace(strings.Replace(string(builtin), "name: "+c.name, "name: broken", 1), c.broken, "count: 0, access: write", 1))
			write(t, c.user(r.h, "mine.yaml"), []byte(strings.Replace(string(builtin), "name: "+c.name, "name: mine", 1)))
			if c.broken != "" {
				write(t, c.user(r.h, "broken.yaml"), brokenYAML)
			}
			for _, n := range []string{c.linked, "gone"} {
				noErr(t, os.Symlink(filepath.Join(r.h.Root, "nowhere"), c.user(r.h, n+".yaml")))
			}
			if code := r.run(c.args...); code != 0 {
				t.Fatalf("exit %d: %s", code, r.err.String())
			}
			var got []map[string]string
			noErr(t, json.Unmarshal(r.out.Bytes(), &got))
			have := map[string]string{}
			for _, e := range got {
				have[e["name"]] = e["source"]
				if bad := e["invalid"] != ""; bad != (e["name"] == "gone" || e["name"] == "broken") {
					t.Errorf("%s: invalid %q; only gone (dangling link) and broken (fails validation) are invalid", e["name"], e["invalid"])
				}
				if e["name"] == "broken" && !(strings.Contains(e["invalid"], "count") && strings.Contains(e["invalid"], "broken.yaml")) {
					t.Errorf("broken: invalid %q lacks the count error or the file name", e["invalid"])
				}
			}
			for n, src := range c.want {
				if have[n] != src {
					t.Errorf("%s: source %q, want %q in %v", n, have[n], src, have)
				}
			}
			onTTY := func(file string, body []byte) string {
				tty := newRig(t, true)
				tty.a.width = 120
				write(t, tty.h.Config(), config.Config{})
				write(t, c.user(tty.h, file), body)
				if code := tty.run(c.args...); code != 0 {
					t.Fatalf("exit %d: %s", code, tty.err.String())
				}
				return tty.out.String()
			}
			if c.broken != "" {
				if out := onTTY("broken.yaml", brokenYAML); !strings.Contains(out, "invalid") || !strings.Contains(out, "count") {
					t.Errorf("layout list marks:\n%s", out)
				}
			}
			if c.args[0] == "harness" {
				if out := onTTY(c.file, builtin); !strings.Contains(out, "pi (user, shadows built-in)") || strings.Contains(out, "claude (") {
					t.Errorf("harness list marks:\n%s", out)
				}
			}
		})
	}
}

func TestLayoutShowErrors(t *testing.T) {
	const cycle = "name: cyc\nroles:\n  w: {harness: claude, count: 1, access: write, hand_in: true, prompt: soldier.md, reports_to: x}\n  x: {harness: nosuch, count: 1, access: write, prompt: soldier.md, reports_to: w}\n"
	const reader = "name: cyc\nroles:\n  w: {harness: claude, count: 1, access: write, hand_in: true, prompt: soldier.md}\n  r: {harness: pi, count: 1, access: read, prompt: reviewer.md}\n"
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
		{"a reader's harness that cannot be read", reader, []string{"layout", "show", "cyc"}, false, []string{"pi.yaml: permission denied"}},
		{"a reader's harness that can be read", reader, []string{"layout", "show", "cyc"}, false, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.tty)
			write(t, r.h.Config(), config.Config{})
			if c.body != "" {
				write(t, r.h.Layouts("cyc.yaml"), []byte(c.body))
			}
			if c.body == reader {
				b, err := os.ReadFile(filepath.Join("..", "harness", "builtin", "pi.yaml"))
				noErr(t, err)
				write(t, r.h.Harnesses("pi.yaml"), b)
				if strings.Contains(c.name, "cannot") {
					os.Chmod(r.h.Harnesses("pi.yaml"), 0)
				}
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
			noErr(t, json.Unmarshal(r.out.Bytes(), &got))
			// Each error once: a harness that does not exist is not named again as one that does not load.
			for _, w := range c.want {
				if n := len(slices.DeleteFunc(slices.Clone(got.Errors), func(e string) bool { return !strings.Contains(e, w) })); n != 1 {
					t.Errorf("%q %d times in %q, want once", w, n, got.Errors)
				}
			}
		})
	}
}

func TestAdminErrors(t *testing.T) {
	const fix = "; fix it, then run munsu plugin enable "
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"layout show unknown", []string{"layout", "show", "nope"}, `no layout "nope" in $HOME/.munsu/layouts/ or the built-in layouts; list them with munsu layout list`},
		{"layout show broken", []string{"layout", "show", "broken"}, "$HOME/.munsu/layouts/broken.yaml: yaml: line 1: did not find expected node content; fix it, then run munsu check"},
		{"layout show renamed", []string{"layout", "show", "renamed"}, `$HOME/.munsu/layouts/renamed.yaml: file renamed.yaml names "other"; set name: renamed in it`},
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
			write(t, r.h.Config(), config.Config{Defaults: config.Defaults{Host: "tmux"}, Projects: map[string]config.Project{"app": {Path: "/src/app"}}})
			write(t, r.h.Layouts("broken.yaml"), []byte("roles: [\n"))
			write(t, r.h.Layouts("renamed.yaml"), []byte("name: other\n"))
			write(t, r.h.Harnesses("broken.yaml"), []byte("colour: red\n"))
			for name, m := range map[string]string{"b1": "exec: run\n", "b2": "hook: [doctor]\n", "b3": "exec: /bin/sh\n", "b4": "exec: .\n",
				"b5": "exec: run\ncommands: [stop]\n", "b6": "exec: run\ncommands: [__complete]\n", "b7": "exec: run\ncommands: [stops]\n"} {
				if name != "b1" {
					write(t, r.h.Plugins(name, "run"), []byte("#!/bin/sh\n"))
				}
				write(t, r.h.Plugins(name, "plugin.yaml"), []byte(m+"name: "+name+"\nplatforms: [darwin, linux]\n"))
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
		noErr(t, os.Chmod(filepath.Join(bin, name), 0o755))
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	write(t, r.h.Config(), config.Config{})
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
