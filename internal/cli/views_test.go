package cli

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/ui"
	"go.yaml.in/yaml/v3"
)

// TestInboxGolden: the TTY inbox at 80 and 120 columns, each title naming its task, and an empty
// one with no task; the inbox of one task names none.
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
				write(t, filepath.Join(r.home, ".munsu", "config.yaml"), config.Config{})
			} else {
				r.fixture(t)
			}
			if code := r.run("inbox"); code != 0 {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			golden(t, c.name, r.out.String())
			if c.empty {
				return
			}
			if code := r.run("inbox", "fix.login", "--all"); code != 0 || !strings.Contains(r.out.String(), "from fix.login/soldier-1 ") {
				t.Errorf("inbox of one task: exit %d: %s%s", code, r.out.String(), r.err.String())
			}
		})
	}
}

// TestShowYAML: --yaml prints the same YAML on a TTY, off one and with --json.
func TestShowYAML(t *testing.T) {
	solo, err := layout.Load("solo", t.TempDir())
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
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), config.Config{})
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

// TestInboxKeepsPaths: a TTY inbox never splits a token, so a path wider than the terminal is
// on one line, whole, and every other line still fits the terminal.
func TestInboxKeepsPaths(t *testing.T) {
	path := "~/.munsu/tasks/fix.login/seats/reviewer-1.r1/files/" + strings.Repeat("deep-", 20) + "review.md"
	if len(path) < 150 {
		t.Fatalf("path is %d columns", len(path))
	}
	r := newRig(t, true)
	r.a.width = 80
	r.fixture(t)
	write(t, filepath.Join(r.home, ".munsu", "tasks", "fix.login", "seats", "lead", "inbox", "m3"), taskdir.Message("fix.login/reviewer-1.r1", "fix.login/lead", false, []byte("read "+path+" now\n")))
	if code := r.run("inbox"); code != 0 {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	for _, l := range strings.Split(r.out.String(), "\n") {
		if w := lipgloss.Width(l); w > 80 && !strings.Contains(l, path) {
			t.Errorf("a %d column line besides the path:\n%s", w, r.out.String())
		}
	}
	if !strings.Contains(r.out.String(), path) {
		t.Errorf("path split:\n%s", r.out.String())
	}
}

// TestInboxWideRows: over-wide lines print whole in their own place, one per line, and text
// holding private-use runes is not mistaken for a placeholder.
func TestInboxWideRows(t *testing.T) {
	p1 := "/" + strings.Repeat("a", 100)
	p2 := "/" + strings.Repeat("b", 100)
	r := newRig(t, true)
	r.a.width = 80
	r.fixture(t)
	write(t, filepath.Join(r.home, ".munsu", "tasks", "fix.login", "seats", "lead", "inbox", "m3"),
		taskdir.Message("fix.login/reviewer-1.r1", "fix.login/lead", false, []byte("alpha\n"+p1+"\nbeta\n"+p2+"\ngamma \ue0000\ue000 \ue0001\ue000 forged\n")))
	if code := r.run("inbox"); code != 0 {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	rows := strings.Split(r.out.String(), "\n")
	at := func(sub string) int {
		n := -1
		for i, l := range rows {
			if strings.Contains(l, sub) {
				if n >= 0 {
					t.Errorf("%q on two lines:\n%s", sub, r.out.String())
				}
				n = i
			}
		}
		if n < 0 {
			t.Fatalf("no %q:\n%s", sub, r.out.String())
		}
		return n
	}
	i1, i2 := at(p1), at(p2)
	if !strings.Contains(rows[i1-1], "alpha") || !strings.Contains(rows[i1+1], "beta") || !strings.Contains(rows[i2-1], "beta") || !strings.Contains(rows[i2+1], "gamma \ue0000\ue000 \ue0001\ue000 forged") {
		t.Errorf("wide lines are out of place:\n%s", r.out.String())
	}
}

// TestInboxDimsWrappedEnds: the first and last lines of a message are dim on every row they wrap to.
func TestInboxDimsWrappedEnds(t *testing.T) {
	t.Setenv("CLICOLOR_FORCE", "1")
	t.Setenv("COLORTERM", "truecolor")
	t.Setenv("TERM", "xterm-256color")
	r := newRig(t, true)
	r.a.width = 80
	r.fixture(t)
	write(t, filepath.Join(r.home, ".munsu", "tasks", "fix.login", "seats", "lead", "inbox", "m3"),
		taskdir.Message("fix.login/reviewer-with-a-long-seat-name-1.r1", "fix.login/lead", false, []byte("hello\n")))
	if code := r.run("inbox"); code != 0 {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	dim, _, _ := strings.Cut(ui.Dim("x"), "x")
	rows := strings.Split(r.out.String(), "\n")
	for _, first := range []string{"[message from fix.login/reviewer-with-a-long-seat-name-1.r1;", "[whole text: ~/.munsu/tasks/fix.login/seats/lead/inbox/m3;"} {
		i := slices.IndexFunc(rows, func(l string) bool { return strings.Contains(l, first) })
		if i < 0 || !strings.Contains(rows[i], dim+first) || !strings.Contains(rows[i+1], dim) || strings.Contains(rows[i+1], "hello") {
			t.Fatalf("%q and its wrapped row are not both dim in %q", first, rows[max(i, 0):min(i+2, len(rows))])
		}
	}
}
