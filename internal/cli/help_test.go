package cli

import (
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
	if want := "{\n  \"error\": \"usage: munsu spawn <id> <role> [flags]\"\n}\n"; r.err.String() != want {
		t.Errorf("got %q, want %q", r.err.String(), want)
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

// TestHelpRender: on a forced-color writer and a terminal that reports no width, help and the
// usage error hold every example line whole, wrap at 80 columns and query the terminal for nothing.
func TestHelpRender(t *testing.T) {
	t.Setenv("CLICOLOR_FORCE", "1")
	t.Setenv("COLORTERM", "truecolor")
	t.Setenv("TERM", "xterm-256color")
	for _, args := range [][]string{{"--help"}, {"start", "--help"}, {"start"}} {
		r := newRig(t, true)
		r.run(args...)
		out := r.out.String() + r.err.String()
		if !strings.Contains(out, "\x1b[") {
			t.Errorf("%v: output carries no styling", args)
		}
		c, _, _ := r.a.root().Find(args)
		for _, l := range strings.Split(c.Example, "\n") {
			if !strings.Contains(out, l) {
				t.Errorf("%v: example %q missing", args, l)
			}
		}
		for _, l := range strings.Split(out, "\n") {
			if lipgloss.Width(l) > 80 {
				t.Errorf("%v: line wider than 80: %q", args, l)
			}
		}
		for _, q := range []string{"\x1b]11", "\x1b[c"} {
			if strings.Contains(out, q) {
				t.Errorf("%v: output holds terminal query %q", args, q)
			}
		}
	}
}
