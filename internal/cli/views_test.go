package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/store"
	"go.yaml.in/yaml/v3"
)

// TestInboxGolden: the TTY inbox at 80 and 120 columns, and an empty one with no task.
func TestInboxGolden(t *testing.T) {
	for _, c := range []struct {
		name  string
		width int
		empty bool
	}{
		{"inbox-80.tty.golden", 80, false},
		{"inbox-120.tty.golden", 120, false},
		{"inbox-empty-80.tty.golden", 80, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, true)
			r.a.width = c.width
			if c.empty {
				write(t, filepath.Join(r.home, ".munsu", "config.yaml"), store.Config{})
			} else {
				r.fixture(t)
			}
			if code := r.run("inbox"); code != 0 {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			golden(t, c.name, r.out.String())
		})
	}
}

// TestShowYAML: --yaml prints the same YAML on a TTY, off one and with --json.
func TestShowYAML(t *testing.T) {
	solo, err := layout.Load("solo", "")
	if err != nil {
		t.Fatal(err)
	}
	want, err := yaml.Marshal(solo)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args []string
		want func(string) bool
	}{
		{[]string{"layout", "show", "solo", "--yaml"}, func(s string) bool { return s == string(want) }},
		{[]string{"layout", "show", "solo", "--yaml", "--json"}, func(s string) bool { return s == string(want) }},
		{[]string{"harness", "show", "pi", "--yaml"}, func(s string) bool { return strings.HasPrefix(s, "adapter:\n    name: pi\n") }},
		{[]string{"config", "show", "--yaml"}, func(s string) bool {
			return strings.HasPrefix(s, "defaults:\n") && strings.Contains(s, "\nmax_tasks: 16\n")
		}},
	} {
		for _, tty := range []bool{true, false} {
			r := newRig(t, tty)
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), store.Config{})
			if code := r.run(c.args...); code != 0 || !c.want(r.out.String()) {
				t.Errorf("%v on a TTY %v: exit %d\n%s%s", c.args, tty, code, r.out.String(), r.err.String())
			}
		}
	}
}

// TestHarnessListTilde: a path under $HOME in a harness list note is written with ~.
func TestHarnessListTilde(t *testing.T) {
	r := newRig(t, true)
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), []byte("projects: {app: {path: /src/app}}\n"))
	if code := r.run("harness", "list"); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	if out := r.out.String(); !strings.Contains(out, "~/.munsu/layouts/") || strings.Contains(out, r.home) {
		t.Errorf("got %s", out)
	}
}

// TestInboxKeepsPaths: a TTY inbox never splits a token, so a path longer than the panel
// is on one line, whole.
func TestInboxKeepsPaths(t *testing.T) {
	path := "~/.munsu/tasks/fix.login/seats/reviewer-1.r1/files/" + strings.Repeat("deep-", 20) + "review.md"
	r := newRig(t, true)
	r.a.width = 80
	r.fixture(t)
	write(t, filepath.Join(r.home, ".munsu", "tasks", "fix.login", "seats", "lead", "inbox", "m3"), []byte("from: fix.login/reviewer-1.r1\n\nread "+path+" now\n"))
	if code := r.run("inbox"); code != 0 {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	if !strings.Contains(r.out.String(), path) {
		t.Errorf("path split:\n%s", r.out.String())
	}
}
