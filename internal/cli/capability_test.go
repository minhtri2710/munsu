package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestHarnessCapabilities: the command shows each adapter's and one seat's capabilities, and runs
// no harness to do so.
func TestHarnessCapabilities(t *testing.T) {
	const noHeadless = "name: %s\nversion_cmd: [%s, --version]\ncommand: [%s]\n"
	for _, c := range []struct {
		name string
		args []string
		tty  bool
		code int
		want []string
	}{
		{"every adapter", nil, false, 0, []string{`"harness": "claude"`, `"harness": "mine"`, `"installed": true`, `"harness": "broken"`, `"invalid": `}},
		{"every adapter as text", nil, true, 0, []string{"claude", "headless", "mine", "invalid", "colour"}},
		{"one adapter", []string{"claude"}, false, 0, []string{`"headless_format": "claude-stream-json"`, `"pane": [`, `"headless": [`, `"name": "fork"`}},
		{"one adapter as text", []string{"mine"}, true, 0, []string{"resume", "unsupported", "no headless block"}},
		{"a pane seat", []string{"fix.login/soldier-1"}, false, 0, []string{`"uuid": "u1"`, `"gen": 3`, `"harness": "claude"`, `"mode": "pane"`}},
		{"a pane seat as text", []string{"fix.login/soldier-1"}, true, 0, []string{"generation 3", "claude", "steer"}},
		{"a seat never spawned", []string{"fix.login/reviewer-1.r2"}, false, 1, []string{"never spawned", "munsu ls fix.login"}},
		{"no such task", []string{"nope/soldier-1"}, false, 1, []string{"nope"}},
		{"no such adapter", []string{"nope"}, false, 1, []string{"unknown harness", "munsu harness list"}},
		{"a broken adapter", []string{"broken"}, false, 1, []string{"colour is not a key", "munsu check"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.tty)
			r.a.width = 120
			r.fixture(t)
			write(t, taskdir.Dir(r.h.Tasks("fix.login")).Seat("soldier-1").SeatYAML(), taskdir.Seat{Role: "soldier", Harness: "claude", Gen: 3})
			bin, ran := t.TempDir(), filepath.Join(t.TempDir(), "ran")
			for _, n := range []string{"claude", "mine"} {
				write(t, filepath.Join(bin, n), []byte("#!/bin/sh\ntouch "+ran+"\n"))
				noErr(t, os.Chmod(filepath.Join(bin, n), 0o755))
			}
			t.Setenv("PATH", bin)
			write(t, r.h.Harnesses("mine.yaml"), []byte(strings.ReplaceAll(noHeadless, "%s", "mine")))
			write(t, r.h.Harnesses("broken.yaml"), []byte("name: broken\ncolour: red\n"))
			code := r.run(append([]string{"harness", "capabilities"}, c.args...)...)
			out := r.out.String() + r.err.String()
			if code != c.code {
				t.Fatalf("exit %d, want %d: %s", code, c.code, out)
			}
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("no %q in:\n%s", w, out)
				}
			}
			if !c.tty && c.code == 0 && !json.Valid(r.out.Bytes()) {
				t.Errorf("not JSON: %s", out)
			}
			if _, err := os.Lstat(ran); err == nil {
				t.Error("the command ran a harness")
			}
		})
	}
	// A headless seat reads its headless mode, from its stopped record too.
	r := newRig(t, false)
	r.fixture(t)
	d := taskdir.Dir(r.h.Tasks("fix.login"))
	write(t, d.LayoutYAML(), []byte("name: solo\nroles:\n  soldier: {count: 1, access: write, hand_in: true, prompt: soldier.md}\n  reviewer: {count: 1, access: read, prompt: reviewer.md, headless: true}\n"))
	for _, stopped := range []bool{false, true} {
		if stopped {
			write(t, r.h.Done(".by-id", "fix.login", "fix.login.1000"), []byte{})
			noErr(t, os.Rename(r.h.Tasks("fix.login"), r.h.Tasks(".done", "fix.login.1000")))
		}
		if code := r.run("harness", "capabilities", "fix.login/reviewer-1.r1"); code != 0 || !strings.Contains(r.out.String(), `"mode": "headless"`) {
			t.Errorf("stopped %v: exit %d: %s%s", stopped, code, r.out.String(), r.err.String())
		}
	}
}
