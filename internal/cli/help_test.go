package cli

import (
	"cmp"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/spf13/cobra"
)

// TestHelpTable: every visible command has examples, every visible top-level command a group,
// and every row names a live command.
func TestHelpTable(t *testing.T) {
	root := (&app{}).root()
	seen := map[string]bool{}
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		if c.Hidden {
			return
		}
		seen[c.CommandPath()] = true
		if c.Example == "" {
			t.Errorf("%s has no examples", c.CommandPath())
		}
		if c.Parent() == root && c.GroupID == "" {
			t.Errorf("%s has no group", c.CommandPath())
		}
		for _, s := range c.Commands() {
			walk(s)
		}
	}
	walk(root)
	for p := range help {
		if !seen[p] {
			t.Errorf("help row %q names no visible command", p)
		}
	}
}

func TestHelpGolden(t *testing.T) {
	for _, c := range []struct {
		name string
		tty  bool
		args []string
	}{
		{"help-root", false, []string{"--help"}},
		{"help-start", false, []string{"start", "--help"}},
		{"help-usage-error.tty", true, []string{"spawn"}},
		{"help-flag-error.tty", true, []string{"spawn", "--bogus"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.tty)
			r.run(c.args...)
			golden(t, c.name+".golden", r.out.String()+r.err.String())
		})
	}
}

// TestJSONError: JSON errors keep < > & literal, so a usage line reads as typed.
func TestJSONError(t *testing.T) {
	r := newRig(t, false)
	if code := r.run("spawn", "x"); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if want := "{\n  \"error\": \"usage: munsu spawn <id> <role> [--flags]\"\n}\n"; r.err.String() != want {
		t.Errorf("got %q, want %q", r.err.String(), want)
	}
}

// TestRefusalHelpHint: a TTY refusal names the command's --help, except a hidden command's,
// which the Human never runs: exec-seat's refusal reaches a seat's screen and transcript.
func TestRefusalHelpHint(t *testing.T) {
	// ExecSeat filters PATH in this process.
	t.Setenv("PATH", os.Getenv("PATH"))
	for _, c := range []struct {
		args      []string
		err, hint string
	}{
		{[]string{"exec-seat", "nosuch", "soldier-1"}, "exec-seat refuses to run inside a fence", ""},
		{[]string{"stop", "nosuch"}, "no task nosuch", "run munsu stop --help for usage and examples"},
	} {
		r := newRig(t, true)
		if code := r.run(c.args...); code != 1 || !strings.Contains(r.err.String(), c.err) || strings.Contains(r.err.String(), "--help") != (c.hint != "") || !strings.Contains(r.err.String(), c.hint) {
			t.Errorf("%v: exit %d, want 1 and hint %q in %s", c.args, code, c.hint, r.err.String())
		}
	}
}

// TestTTYErrorIndent: on a TTY every line of a refusal that names several blockers keeps the
// indent of the first.
func TestTTYErrorIndent(t *testing.T) {
	r := newRig(t, true)
	r.a.fail(nil, errors.New("first blocker; its step\nsecond blocker; its step"))
	if got := r.err.String(); !strings.Contains(got, "\n  first blocker; its step\n  second blocker; its step\n") {
		t.Errorf("TTY error %q", got)
	}
}

func TestVersion(t *testing.T) {
	for _, c := range []struct {
		v, rev string
		dirty  bool
		want   string
	}{
		{"v0.0.0-20261022125245-72d89aa5f3df+dirty", "72d89aa5f3df855cf45d6d4994953d4f6d525ed9", true, "v0.0.0-20261022125245-72d89aa5f3df+dirty"},
		{"v1.0.0", "72d89aa5f3df855cf45d6d4994953d4f6d525ed9", false, "v1.0.0 (72d89aa5f3df)"},
		{"v1.0.0", "72d89aa", true, "v1.0.0+dirty (72d89aa)"},
		{"", "", false, "unversioned"},
	} {
		if got := versionString(c.v, c.rev, c.dirty); got != c.want {
			t.Errorf("versionString(%q, %q, %v) = %q, want %q", c.v, c.rev, c.dirty, got, c.want)
		}
	}
	// A test binary carries no module version or VCS stamp, so the linker values show.
	buildVersion, buildCommit = "v0.1.0", "72d89aa5f3df855cf45d6d4994953d4f6d525ed9"
	r := newRig(t, false)
	if r.run("--version"); r.out.String() != "munsu version v0.1.0 (72d89aa5f3df)\n" {
		t.Errorf("--version printed %q", r.out.String())
	}
	buildVersion, buildCommit = "", ""
	if r.run("--version"); r.out.String() != "munsu version unversioned\n" {
		t.Errorf("--version printed %q", r.out.String())
	}
}

// TestHelpRender: on a forced-color writer, help and the usage error hold every example line
// whole, and every other line fits the terminal: 80 columns when it reports no width.
func TestHelpRender(t *testing.T) {
	t.Setenv("CLICOLOR_FORCE", "1")
	t.Setenv("COLORTERM", "truecolor")
	t.Setenv("TERM", "xterm-256color")
	for _, c := range []struct {
		width int
		args  []string
	}{
		{0, []string{"--help"}}, {0, []string{"start", "--help"}}, {0, []string{"start"}},
		{40, []string{"--help"}}, {40, []string{"start", "--help"}},
	} {
		r := newRig(t, true)
		r.a.width = c.width
		r.run(c.args...)
		out := r.out.String() + r.err.String()
		if !strings.Contains(out, "\x1b[") {
			t.Errorf("%v: output carries no styling", c.args)
		}
		cmd, _, _ := r.a.root().Find(c.args)
		examples := strings.Split(cmd.Example, "\n")
		for _, l := range examples {
			if !strings.Contains(out, l) {
				t.Errorf("%v: example %q missing", c.args, l)
			}
		}
		for _, l := range strings.Split(out, "\n") {
			example := slices.ContainsFunc(examples, func(e string) bool { return strings.Contains(l, e) })
			if lipgloss.Width(l) > cmp.Or(c.width, 80) && !example {
				t.Errorf("width %d %v: line too wide: %q", c.width, c.args, l)
			}
		}
	}
}

// TestHelpEveryCommand renders --help for every visible command, so a flag with no usage
// text fails here first.
func TestHelpEveryCommand(t *testing.T) {
	r := newRig(t, true)
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		if c.Hidden {
			return
		}
		args := append(strings.Fields(c.CommandPath())[1:], "--help")
		if code := r.run(args...); code != 0 || !strings.Contains(r.out.String(), "USAGE") {
			t.Errorf("%v: exit %d: %s%s", args, code, r.out.String(), r.err.String())
		}
		for _, s := range c.Commands() {
			walk(s)
		}
	}
	walk(r.a.root())
}
