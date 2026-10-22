package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/store"
)

// TestAdminGolden pins the TTY renders of the layout, harness and plugin commands. harness
// list runs each adapter's version_cmd: claude and pi are fakes on PATH, codex and omp are
// absent. app runs solo, which needs claude on direct/off and pi on clone/off; claude passed
// only on clone, pi only at another version. The user layouts are mine, a broken one and a
// copy of council-review. p3 has a manifest but no exec. bare drops the enabled plugin from
// config.yaml.
func TestAdminGolden(t *testing.T) {
	for _, c := range []struct {
		name string
		args []string
		code int
		bare bool
	}{
		{"admin-layout-show.tty.golden", []string{"layout", "show", "solo"}, 0, false},
		{"admin-layout-list.tty.golden", []string{"layout", "list"}, 0, false},
		{"admin-harness-list.tty.golden", []string{"harness", "list"}, 0, false},
		{"admin-plugin-list.tty.golden", []string{"plugin", "list"}, 0, false},
		{"admin-plugin-enable.tty.golden", []string{"plugin", "enable", "p1"}, 0, false},
		{"admin-plugin-enable-missing.tty.golden", []string{"plugin", "enable", "p9"}, 1, false},
		{"admin-plugin-enable-missing-project.tty.golden", []string{"plugin", "enable", "p9", "--project", "app"}, 1, false},
		{"admin-plugin-enable-noexec.tty.golden", []string{"plugin", "enable", "p3"}, 1, false},
		{"admin-plugin-disable.tty.golden", []string{"plugin", "disable", "p1", "--project", "app"}, 0, false},
		{"admin-plugin-doctor-empty.tty.golden", []string{"plugin", "doctor"}, 0, true},
		{"admin-plugin-doctor-other.tty.golden", []string{"plugin", "doctor", "p9"}, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, true)
			bin := t.TempDir()
			for name, v := range map[string]string{"claude": "2.1.400 (Claude Code)", "pi": "0.9.1"} {
				write(t, filepath.Join(bin, name), []byte("#!/bin/sh\necho '"+v+"'\n"))
				if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin+":/usr/bin:/bin")
			cfg := store.Config{Defaults: store.Defaults{Host: "tmux", Layout: "solo"},
				Plugins:  store.PluginConfig{Enabled: []string{"p1"}},
				Projects: map[string]store.Project{"app": {Path: "/src/app", DisabledPlugins: []string{"p2"}}}}
			if c.bare {
				cfg.Plugins, cfg.Projects = store.PluginConfig{}, nil
			}
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), cfg)
			layouts := filepath.Join(r.home, ".munsu", "layouts")
			write(t, filepath.Join(layouts, "mine.yaml"), []byte("name: mine\nroles:\n  w: {harness: [omp, claude], count: 2, access: write}\n  r: {harness: pi, count: 1, access: read}\n"))
			write(t, filepath.Join(layouts, "broken.yaml"), []byte("roles: [\n"))
			builtin, err := os.ReadFile(filepath.Join("..", "layout", "builtin", "layouts", "council-review.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(layouts, "council-review.yaml"), builtin)
			write(t, filepath.Join(r.home, ".munsu", "verified.yaml"), []byte("rows:\n"+
				"- {harness: claude, version: \"2.1.400\", provider: clone, level: \"off\", date: \"2026-10-20\"}\n"+
				"- {harness: pi, version: \"0.9.0\", provider: clone, level: \"off\", date: \"2026-10-01\"}\n"))
			r.plugin(t)
			write(t, filepath.Join(r.home, ".munsu", "plugins", "p3", "plugin.yaml"), []byte("name: p3\nversion: 1\nexec: run\nhooks: [doctor]\nplatforms: [darwin, linux]\n"))
			if code := r.run(c.args...); code != c.code {
				t.Fatalf("exit %d, want %d: %s%s", code, c.code, r.out.String(), r.err.String())
			}
			resolved, err := filepath.EvalSymlinks(r.home)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.ReplaceAll(strings.ReplaceAll(r.out.String()+r.err.String(), resolved, "$HOME"), r.home, "$HOME")
			if strings.Contains(got, "\x1b") {
				t.Errorf("output carries control bytes: %q", got)
			}
			golden(t, c.name, got)
		})
	}
}

// TestShowJSON: layout show and harness show print one object with the YAML keys (A6), and
// harness list stays an array of names.
func TestShowJSON(t *testing.T) {
	r := newRig(t, false)
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), store.Config{})
	for _, c := range []struct {
		args []string
		path []string
		want any
	}{
		{[]string{"layout", "show", "solo"}, []string{"roles", "soldier", "harness"}, []any{"claude"}},
		{[]string{"layout", "show", "solo"}, []string{"watch", "review_timeout"}, "45m0s"},
		{[]string{"harness", "show", "pi"}, []string{"adapter", "version_cmd"}, []any{"pi", "--version"}},
		{[]string{"harness", "show", "pi"}, []string{"verified"}, []any{}},
		{[]string{"harness", "list"}, nil, []any{"claude", "codex", "omp", "pi"}},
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

// TestHighlightYAMLStrips: highlightYAML drops the control bytes of its input.
func TestHighlightYAMLStrips(t *testing.T) {
	got := highlightYAML("name: \x1b]0;title\x07x\x9b\n")
	if strings.Contains(got, "\x07") || strings.Contains(got, "]0;title") || strings.Contains(got, "\x9b") || !strings.Contains(got, "x") {
		t.Errorf("got %q", got)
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
		var b strings.Builder
		(&app{}).harnessLines(&b, name, dir, &harness.Verified{}, nil)
		if got := b.String(); !strings.Contains(got, want) || strings.Contains(got, "fork/exec") || strings.Count(got, "not installed") != strings.Count(want, "not installed") {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
}
