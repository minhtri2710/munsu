package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// TestHelpTable: help is the prompt an agent learns munsu from, so every example must run as
// written: each flag an example passes exists on the command it runs, each flag and each
// positional of the usage line is explained, and no example carries a real home or secret.
func TestHelpTable(t *testing.T) {
	root := (&app{}).root()
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		if c.Hidden {
			return
		}
		if c.Example == "" {
			t.Errorf("%s has no examples", c.CommandPath())
		}
		if c.Parent() == root && c.GroupID == "" {
			t.Errorf("%s has no group", c.CommandPath())
		}
		for _, e := range exampleFlagErrors(root, commandExample(c)) {
			t.Errorf("%s example: %s", c.CommandPath(), e)
		}
		c.LocalFlags().VisitAll(func(f *pflag.Flag) {
			if !f.Hidden && strings.TrimSpace(f.Usage) == "" {
				t.Errorf("%s --%s has no description", c.CommandPath(), f.Name)
			}
		})
		for _, tok := range usagePositionals(c.Use) {
			if !strings.Contains(c.Short+" "+c.Long, tok) {
				t.Errorf("%s: positional %q of %q not explained in its Short or Long", c.CommandPath(), tok, c.Use)
			}
		}
		if m := privateValue.FindString(commandExample(c)); m != "" {
			t.Errorf("%s example carries a private-looking value %q", c.CommandPath(), m)
		}
		for _, s := range c.Commands() {
			walk(s)
		}
	}
	walk(root)
	for _, c := range []struct {
		rule, example string
		bad           bool
	}{
		{"flag", "munsu ls fix.login --compact", false},
		{"flag", "munsu ls fix.login --bogus", true},
		{"flag", "munsu machine builder -- ls fix.login --json", false},
		{"flag", "munsu machine builder -- ls fix.login --fresh", true},
		{"flag", "# --fresh is restart's\nmunsu hold fix.login/soldier-1", false},
		{"flag", "munsu hold fix.login/soldier-1 -m hi", true},
		{"flag", "munsu nosuch fix.login", true},
		{"private", "munsu init --brief ~/brief.md", false},
		{"private", "munsu init --brief /Users/alice/brief.md", true},
		{"private", "munsu check --task fix.login --sha <sha>", false},
		{"private", "munsu check --task fix.login --sha 4f2a9c1e0b7d3a6f5e8c", true},
	} {
		var bad bool
		if c.rule == "flag" {
			bad = len(exampleFlagErrors(root, c.example)) > 0
		} else {
			bad = privateValue.MatchString(c.example)
		}
		if bad != c.bad {
			t.Errorf("%s rule on %q: refused %v, want %v", c.rule, c.example, bad, c.bad)
		}
	}
}

// privateValue matches what an example must not carry: a real user's home, or a hex run long
// enough to be a real sha, key or token. ~/ stands for any home.
var privateValue = regexp.MustCompile(`/(Users|home)/[A-Za-z0-9._-]+|\b(0x)?[0-9a-fA-F]{17,}\b`)

// usagePositionals returns what a Use line's positionals must be explained by: <name> for a
// placeholder, stdin for -, and each literal word of [A|B].
func usagePositionals(use string) []string {
	var toks []string
	for _, f := range strings.Fields(use)[1:] {
		if strings.HasPrefix(f, "-") || !strings.ContainsAny(f, "<[") {
			continue
		}
		for _, m := range regexp.MustCompile(`<([^<>]+)>`).FindAllStringSubmatch(f, -1) {
			for _, alt := range strings.Split(m[1], "|") {
				toks = append(toks, cmp.Or(map[string]string{"-": "stdin"}[alt], "<"+alt+">"))
			}
		}
		if !strings.Contains(f, "<") {
			toks = append(toks, strings.Split(strings.Trim(f, "[]"), "|")...)
		}
	}
	return toks
}

// exampleFlagErrors finds the flags of an example that the command they are passed to lacks.
// A comment line runs nothing. On another line each munsu word runs a command up to a shell
// operator, and munsu machine <name> -- runs the rest as another munsu command.
func exampleFlagErrors(root *cobra.Command, example string) []string {
	var errs []string
	for _, line := range strings.Split(example, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		toks := shellWords(line)
		for i, tok := range toks {
			if strings.TrimLeft(tok, "<($") != "munsu" {
				continue
			}
			var args, flags []string
			check := func() {
				c, _, err := root.Find(args)
				if err != nil {
					errs = append(errs, fmt.Sprintf("%q: %v", line, err))
					return
				}
				for _, f := range flags {
					name, _, _ := strings.Cut(strings.TrimLeft(f, "-"), "=")
					ok := c.Flag(name) != nil
					if !strings.HasPrefix(f, "--") {
						ok = c.Flags().ShorthandLookup(name) != nil || c.InheritedFlags().ShorthandLookup(name) != nil
					}
					if !ok {
						errs = append(errs, fmt.Sprintf("%q: %s has no flag %s", line, c.CommandPath(), f))
					}
				}
			}
			for _, w := range toks[i+1:] {
				w = strings.TrimRight(w, ")")
				if slices.Contains([]string{"|", "||", "&&", ";", ">", ">>", "<", "2>"}, w) {
					break
				}
				switch {
				case w == "--" && len(args) > 0 && args[0] == "machine":
					check()
					args, flags = nil, nil
				case strings.HasPrefix(w, "-") && w != "-":
					flags = append(flags, w)
				default:
					args = append(args, w)
				}
			}
			check()
		}
	}
	return errs
}

// shellWords splits a line on blanks, keeping a quoted string one word.
func shellWords(line string) []string {
	var words []string
	var b strings.Builder
	var quote rune
	in := false
	for _, r := range line {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				b.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, in = r, true
		case r == ' ' || r == '\t':
			if in {
				words, in = append(words, b.String()), false
				b.Reset()
			}
		default:
			b.WriteRune(r)
			in = true
		}
	}
	if in {
		words = append(words, b.String())
	}
	return words
}

func TestHelpGolden(t *testing.T) {
	for _, c := range []struct {
		name string
		tty  bool
		args []string
	}{
		{"help-root", false, []string{"--help"}},
		{"help-start", false, []string{"start", "--help"}},
		{"help-dashboard", false, []string{"dashboard", "--help"}},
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

// TestJSONError: JSON errors keep < > & literal, so a usage line reads as typed, after the count
// of arguments that broke it.
func TestJSONError(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"spawn", "x"}, "munsu spawn takes 2 arguments, got 1; usage: munsu spawn <id> <role> [--flags]"},
		{[]string{"start", "x", "-m", "fix", "the", "login"}, "munsu start takes 1 argument, got 3; quote a text with spaces; usage: munsu start <id> [--flags]"},
		{[]string{"ls", "a", "b"}, "munsu ls takes 0 to 1 argument, got 2; quote a text with spaces; usage: munsu ls [<id>[/<seat>]] [--flags]"},
		{[]string{"doctor", "x"}, "munsu doctor takes no arguments, got 1; usage: munsu doctor [--flags]"},
	} {
		r := newRig(t, false)
		if code, want := r.run(c.args...), "{\n  \"error\": \""+c.want+"\"\n}\n"; code != 1 || r.err.String() != want {
			t.Errorf("%v: exit %d, got %q, want %q", c.args, code, r.err.String(), want)
		}
	}
}

// TestRefusalHelpHint: a TTY error names the command's --help, except a hidden command's, which
// the Human never runs (exec-seat's refusal reaches a seat's screen and transcript), and a
// refusal with a step, which names the step instead.
func TestRefusalHelpHint(t *testing.T) {
	for _, c := range []struct {
		args      []string
		err, hint string
	}{
		{[]string{"exec-seat", "nosuch", "soldier-1"}, "no task nosuch", ""},
		{[]string{"stop", "nosuch"}, "list the tasks with munsu ls", ""},
		{[]string{"spawn", "x"}, "usage: munsu spawn", "run munsu spawn --help for usage and examples"},
	} {
		r := newRig(t, true)
		if code := r.run(c.args...); code != 1 || !strings.Contains(r.err.String(), c.err) || strings.Contains(r.err.String(), "--help") != (c.hint != "") || !strings.Contains(r.err.String(), c.hint) {
			t.Errorf("%v: exit %d, want 1 and hint %q in %s", c.args, code, c.hint, r.err.String())
		}
	}
}

func TestTTYErrorIndent(t *testing.T) {
	for _, c := range []struct{ name, err, want string }{
		{"two lines", "first blocker; its step\nsecond blocker; its step", "\n  first blocker; its step\n  second blocker; its step\n"},
		{"control bytes in the text", "bad path /tmp/\x1b[2Jx\x1b]0;title\x07y\rz\nsecond; step", "\n  bad path /tmp/xyz\n  second; step\n"},
	} {
		r := newRig(t, true)
		r.a.fail(nil, errors.New(c.err))
		if got := r.err.String(); !strings.Contains(got, c.want) {
			t.Errorf("%s: TTY error %q", c.name, got)
		}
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
	if got := version("v0.1.0", "72d89aa5f3df855cf45d6d4994953d4f6d525ed9"); got != "v0.1.0 (72d89aa5f3df)" {
		t.Errorf("version = %q", got)
	}
	r := newRig(t, false)
	if r.run("--version"); r.out.String() != "munsu version unversioned\n" {
		t.Errorf("--version printed %q", r.out.String())
	}
}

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

// tree lists every path under dirs with its size and mtime, so a write shows as a change.
func tree(t *testing.T, dirs ...string) []string {
	t.Helper()
	var paths []string
	for _, d := range dirs {
		noErr(t, filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			i, err := e.Info()
			if err != nil {
				return err
			}
			paths = append(paths, fmt.Sprintf("%s %d %d", p, i.Size(), i.ModTime().UnixNano()))
			return nil
		}))
	}
	return paths
}

func TestHelpEveryCommand(t *testing.T) {
	r := newRig(t, true)
	var human []string
	for _, k := range task.HookKinds() {
		if k.NeedsHuman() {
			human = append(human, k.String())
		}
	}
	toks := map[string][]string{
		"munsu attach": {"munsu hold <id>/<seat> first"},
		"munsu inbox":  {ui.Dur(inboxWait) + " by default"},
		"munsu plugin": {ui.Dur(plugin.DefaultTimeout) + " by default, at most 60s for a hook and " + ui.Dur(plugin.CommandLimit) + " for a command",
			"hooks: [" + strings.Join(hook.Names(), ", ") + "]", "at most 1 MiB, or the plugin is quarantined",
			"needs_human is true for " + series(human, "and") + ", the kinds only the Human can clear"},
	}
	if got := series([]string{"held"}, "and"); got != "held" {
		t.Errorf("series of one word: %q", got)
	}
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		if c.Hidden {
			return
		}
		args := append(strings.Fields(c.CommandPath())[1:], "--help")
		before := tree(t, r.home, r.a.cwd)
		if code := r.run(args...); code != 0 || !strings.Contains(r.out.String(), "USAGE") {
			t.Errorf("%v: exit %d: %s%s", args, code, r.out.String(), r.err.String())
		}
		if after := tree(t, r.home, r.a.cwd); !slices.Equal(before, after) {
			t.Errorf("%v wrote files: %v", args, slices.DeleteFunc(after, func(p string) bool { return slices.Contains(before, p) }))
		}
		// A wrapped example line goes on after a lone #.
		flat := strings.Join(slices.DeleteFunc(strings.Fields(esc.Strip(r.out.String())), func(f string) bool { return f == "#" }), " ")
		for _, tok := range toks[c.CommandPath()] {
			if !strings.Contains(flat, tok) {
				t.Errorf("%v: %q missing", args, tok)
			}
		}
		delete(toks, c.CommandPath())
		for _, s := range c.Commands() {
			walk(s)
		}
	}
	walk(r.a.root())
	if len(toks) > 0 {
		t.Errorf("not walked: %v", toks)
	}
}
