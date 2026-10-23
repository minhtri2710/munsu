package cli

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

// TestDoctorStuckState: doctor exits non-zero on a stuck state and prints its next command,
// and exits zero once a watcher runs.
func TestDoctorStuckState(t *testing.T) {
	for _, watcher := range []bool{true, false} {
		r := newRig(t, false)
		r.fixture(t)
		if !watcher {
			os.Remove(filepath.Join(r.home, ".munsu", "watch.beat"))
		}
		code := r.run("doctor")
		stuck := strings.Contains(r.out.String(), `"next": "munsu start fix.login"`) && strings.Contains(r.err.String(), "doctor found 1 stuck state;")
		if (code != 0) == watcher || stuck == watcher {
			t.Errorf("watcher %v: exit %d\n%s%s", watcher, code, r.out.String(), r.err.String())
		}
	}
}

// TestPluginDoctorExit: plugin doctor exits non-zero when a plugin's doctor fails, in JSON
// and on a TTY, and zero when every check passes.
func TestPluginDoctorExit(t *testing.T) {
	const one = "plugin doctor found 1 failed check; fix it, then run munsu plugin doctor"
	for _, c := range []struct {
		name, reply string
		tty         bool
		projects    int
		code        int
		row, error  string
	}{
		{"failing doctor in JSON", `{"refuse": "token missing"}`, false, 0, 1, `"ok": false`, one},
		{"failing doctor on a TTY", `{"refuse": "token missing"}`, true, 0, 1, "FAIL", one},
		{"failing doctor in two projects", `{"refuse": "token missing"}`, false, 2, 1, `"ok": false`,
			"plugin doctor found 2 failed checks; fix them, then run munsu plugin doctor"},
		{"passing doctor", `{"ok": true}`, false, 0, 0, `"ok": true`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.tty)
			cfg := store.Config{Projects: map[string]store.Project{}}
			for i := range c.projects {
				cfg.Projects["app"+strconv.Itoa(i)] = store.Project{Path: "/src/app" + strconv.Itoa(i)}
			}
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), cfg)
			r.plugin(t)
			write(t, filepath.Join(r.home, ".munsu", "plugins", "p1", "run"), []byte("#!/bin/sh\necho '"+c.reply+"'\n"))
			if code := r.run("plugin", "enable", "p1"); code != 0 {
				t.Fatalf("enable: %s", r.err.String())
			}
			code := r.run("plugin", "doctor")
			if code != c.code || !strings.Contains(r.err.String(), c.error) || c.error == "" && r.err.Len() > 0 || !strings.Contains(r.out.String(), c.row) {
				t.Errorf("exit %d, want %d\n%s%s", code, c.code, r.out.String(), r.err.String())
			}
		})
	}
}

// TestCheck: each row plants one user file and wants that problem, or none; an error exits 1
// and a warning alone exits 0. Built-in layouts are never reported (squad names codex).
func TestCheck(t *testing.T) {
	const layout = "name: mine\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}\n  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md}\n"
	const fake = "name: fake\nversion_cmd: [echo, \"1.0\"]\ncommand: [fakeagent]\nisolate: {argv: [--isolate]}\n"
	const passed = "rows:\n- {harness: fake, version: \"1.0\", provider: clone, level: \"off\"}\n"
	for _, tc := range []struct {
		name   string
		files  map[string]string
		code   int
		report string
	}{
		{"empty home", nil, 0, `"errors": [],`},
		{"valid layout and harness", map[string]string{"layouts/mine.yaml": layout, "harnesses/fake.yaml": fake, "verified.yaml": passed}, 0, `"warnings": []`},
		{"config does not parse", map[string]string{"config.yaml": "projects: [\n"}, 1, `"$HOME/.munsu/config.yaml: yaml: line 1: did not find expected node content"`},
		{"unknown config key", map[string]string{"config.yaml": "max_lode: 1\n"}, 1,
			`"$HOME/.munsu/config.yaml: yaml: unmarshal errors:",` + "\n    " + `"$HOME/.munsu/config.yaml:   line 1: field max_lode not found`},
		{"verified.yaml does not parse", map[string]string{"verified.yaml": "rows: [\n"}, 1, `"$HOME/.munsu/verified.yaml: yaml: line 1: did not find expected node content"`},
		{"invalid layout", map[string]string{"layouts/mine.yaml": strings.Replace(layout, "count: 1, access: read", "count: 0, access: read", 1),
			"harnesses/fake.yaml": fake, "verified.yaml": passed}, 1, "mine.yaml: role reviewer: count must be at least 1"},
		{"layout prompt missing", map[string]string{"layouts/mine.yaml": strings.Replace(layout, "prompt: reviewer.md", "prompt: nope.md", 1),
			"harnesses/fake.yaml": fake, "verified.yaml": passed}, 1, `mine.yaml: role reviewer prompt: no prompt \"nope.md\" in `},
		{"layout prompt in the layouts dir", map[string]string{"layouts/mine.yaml": strings.Replace(layout, "prompt: reviewer.md", "prompt: mine.md", 1),
			"layouts/mine.md": "mine", "harnesses/fake.yaml": fake, "verified.yaml": passed}, 0, `"errors": [],`},
		{"layout harness unknown", map[string]string{"layouts/mine.yaml": strings.ReplaceAll(layout, "harness: fake", "harness: nope")}, 1, `unknown harness \"nope\"`},
		{"harness file does not parse", map[string]string{"harnesses/fake.yaml": fake + "colour: red\n"}, 1, "field colour not found"},
		{"harness without a live pass", map[string]string{"harnesses/fake.yaml": fake}, 0, "harness fake has no live pass; run munsu harness verify fake"},
		{"prompts file not a plain name", map[string]string{"config.yaml": "prompts: [{file: ../rules.md, roles: [soldier]}]\n"}, 1, `prompts[0] (../rules.md): \"../rules.md\" is not a plain file name`},
		{"prompts file missing", map[string]string{"config.yaml": "prompts: [{file: rules.md, roles: [soldier]}]\n"}, 1,
			`/.munsu/prompts/; add it there, or drop it from prompts with munsu config edit"`},
		{"prompts file present", map[string]string{"config.yaml": "prompts: [{file: rules.md, roles: [soldier, chair]}]\n", "prompts/rules.md": "rules"}, 0, `"warnings": []`},
		{"prompts role in no layout", map[string]string{"config.yaml": "prompts: [{file: rules.md, roles: [painter]}]\n", "prompts/rules.md": "rules"}, 0, "prompts[0] (rules.md): no layout has role painter"},
		{"plugin manifest does not parse", map[string]string{"plugins/p1/plugin.yaml": "name: p1\nhook: [doctor]\n"}, 1, "plugin p1: "},
		{"plugin manifest parses", map[string]string{"plugins/p1/plugin.yaml": "name: p1\nhooks: [doctor]\n"}, 0, `"errors": [],`},
		{"plugin dir with a built-in name", map[string]string{"plugins/notify/plugin.yaml": "name: notify\nhook: [doctor]\n"}, 0,
			`"errors": [],` + "\n  " + `"warnings": [` + "\n    " + `"$HOME/.munsu/plugins/notify is ignored: notify is a built-in plugin name"`},
		{"plugin dir with an ordinary name", map[string]string{"plugins/notifyx/plugin.yaml": "name: notifyx\nhooks: [doctor]\n"}, 0, `"errors": [],` + "\n  " + `"warnings": []`},
		{"enabled plugin without its pin", map[string]string{"config.yaml": "plugins: {enabled: [p1]}\n", "plugins/p1/plugin.yaml": "name: p1\nhooks: [doctor]\n"}, 1, "plugin p1: no pin; fix it, then run munsu plugin enable p1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			for f, body := range tc.files {
				write(t, filepath.Join(r.home, ".munsu", f), []byte(body))
			}
			code := r.run("check")
			if out := strings.ReplaceAll(r.out.String(), r.home, "$HOME"); code != tc.code || !strings.Contains(out, tc.report) {
				t.Errorf("exit %d, want %d and %q in\n%s%s", code, tc.code, tc.report, out, r.err.String())
			}
		})
	}
}

// TestGCDefault: munsu gc without --older removes tasks stopped more than 30 days ago.
func TestGCDefault(t *testing.T) {
	r := newRig(t, false)
	young := "t2." + strconv.FormatInt(time.Now().Add(-29*24*time.Hour).Unix(), 10)
	for _, name := range []string{"t1.1700000000", young} {
		id, _, _ := strings.Cut(name, ".")
		write(t, filepath.Join(r.home, ".munsu", "tasks", ".done", name, "task.yaml"), task.Task{ID: id})
	}
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), store.Config{})
	if code := r.run("gc"); code != 0 || !strings.Contains(r.out.String(), `"t1.1700000000"`) || strings.Contains(r.out.String(), young) {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	if _, err := os.Stat(filepath.Join(r.home, ".munsu", "tasks", ".done", young)); err != nil {
		t.Fatal(err)
	}
}
