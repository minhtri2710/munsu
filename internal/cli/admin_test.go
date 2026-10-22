package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/store"
)

// TestAdminGolden pins the TTY renders of layout show, harness list and plugin list. harness
// list runs each adapter's version_cmd: claude and pi are fakes on PATH, codex and omp are
// absent. app runs solo, which needs claude on direct/off and pi on clone/off; claude passed
// only on clone, pi only at another version.
func TestAdminGolden(t *testing.T) {
	for _, c := range []struct {
		name string
		args []string
	}{
		{"admin-layout-show.tty.golden", []string{"layout", "show", "solo"}},
		{"admin-harness-list.tty.golden", []string{"harness", "list"}},
		{"admin-plugin-list.tty.golden", []string{"plugin", "list"}},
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
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), store.Config{Defaults: store.Defaults{Host: "tmux", Layout: "solo"},
				Plugins:  store.PluginConfig{Enabled: []string{"p1"}},
				Projects: map[string]store.Project{"app": {Path: "/src/app", DisabledPlugins: []string{"p2"}}}})
			write(t, filepath.Join(r.home, ".munsu", "verified.yaml"), []byte("rows:\n"+
				"- {harness: claude, version: \"2.1.400\", provider: clone, level: \"off\", date: \"2026-10-20\"}\n"+
				"- {harness: pi, version: \"0.9.0\", provider: clone, level: \"off\", date: \"2026-10-01\"}\n"))
			r.plugin(t)
			if code := r.run(c.args...); code != 0 {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			got := strings.ReplaceAll(r.out.String(), r.home, "$HOME")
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
