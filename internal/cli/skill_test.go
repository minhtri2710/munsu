package cli

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

// TestSkill: the guide prints plain on and off a TTY, past a config.yaml that does not load,
// as YAML frontmatter and a body under 500 lines that lists every command and every attention
// code, the screen and capture terms, and names only live commands and flags.
func TestSkill(t *testing.T) {
	for _, tty := range []bool{false, true} {
		r := newRig(t, tty)
		write(t, filepath.Join(r.home, ".munsu", "config.yaml"), []byte("bogus: [\n"))
		if code := r.run("skill"); code != 0 {
			t.Fatalf("tty=%v: exit %d: %s", tty, code, r.err.String())
		}
		out := r.out.String()
		if !tty {
			golden(t, "skill.golden", out)
		}
		if strings.Contains(out, "\x1b") || r.err.Len() > 0 {
			t.Errorf("tty=%v: ANSI or stderr: %q", tty, r.err.String())
		}
		rest, ok := strings.CutPrefix(out, "---\n")
		front, body, ok2 := strings.Cut(rest, "\n---\n")
		if !ok || !ok2 {
			t.Fatalf("tty=%v: no frontmatter", tty)
		}
		var fm struct{ Name, Description string }
		dec := yaml.NewDecoder(strings.NewReader(front))
		dec.KnownFields(true)
		if err := dec.Decode(&fm); err != nil || fm.Name != "munsu" || fm.Description == "" || len(fm.Description) > 1024 {
			t.Errorf("tty=%v: frontmatter %+v: %v", tty, fm, err)
		}
		if n := strings.Count(out, "\n"); strings.TrimSpace(body) == "" || n >= 500 {
			t.Errorf("tty=%v: body empty or %d lines", tty, n)
		}
		root := r.a.root()
		if bad := unknownCommands(root, out); len(bad) > 0 {
			t.Errorf("tty=%v: names no live command or flag: %q", tty, bad)
		}
		for _, code := range harness.Codes {
			if !strings.Contains(out, "`"+code+"`") {
				t.Errorf("tty=%v: attention code %s not listed", tty, code)
			}
		}
		for _, tok := range []string{"visible screen, never its scrollback", "200 lines of scrollback", "`ready:`", "drops the seat's saved capture", "take in turn", "never `exec`s it", "from its start again", "the one its task started with", "munsu help dashboard", "not on `PATH`", "`ready:` markers match the same bottom", "nor saves a new screen", "cut to its last 2 KiB", "never holds it", "rings once the seat is free", "`unread` in `--json`", "from the seat's last ring, the latter checked no sooner than the next ring is due, 90s after it, unless new mail came since", "no second notice if the same mail is rung four times again", "next is ready, which can take up to about 3 minutes", "the rings without an ack since the oldest waiting mail came, if any, and how long that mail has waited", "first saw the oldest waiting mail", "a hold on the seat ends or the watcher restarts", "an ack of every mail that came before the rest if the rest came after the seat's last ring, ends a spell"} {
			if !strings.Contains(out, tok) {
				t.Errorf("tty=%v: %q missing", tty, tok)
			}
		}
		var walk func(*cobra.Command)
		walk = func(c *cobra.Command) {
			if c.Hidden || c.Name() == "help" || c.Name() == "completion" {
				return
			}
			if c != root && !c.HasAvailableSubCommands() && !strings.Contains(out, "\n- `"+c.CommandPath()) {
				t.Errorf("tty=%v: %s not listed", tty, c.CommandPath())
			}
			for _, s := range c.Commands() {
				walk(s)
			}
		}
		walk(root)
	}
}

func TestUnknownCommands(t *testing.T) {
	root := (&app{}).root()
	for _, c := range []struct {
		text string
		want []string
	}{
		{"run `munsu frobnicate` now\n```sh\ngit diff | munsu plugin-run x\n```\n", []string{"munsu frobnicate", "munsu plugin-run x"}},
		{"run `munsu layout show` now\n```sh\ngit diff | munsu send lead -\n```\nmunsu never pushes\n", nil},
		{"`munsu layout shw` and `munsu plugin frob x`", []string{"munsu layout shw", "munsu plugin frob x"}},
		{"`munsu layout show squad` and `munsu plugin doctor notify`", nil},
		{"`munsu hold --of x`\n```sh\nmunsu stop t --discard --kids stop\n```\n", []string{"munsu hold --of x", "munsu stop t --discard --kids stop"}},
		{"`munsu start t -x a`", []string{"munsu start t -x a"}},
		{"`munsu start t -m a`", nil},
		{"`munsu hold --off x`\n```sh\nmunsu ls --json\nmunsu stop t --discard --children=stop\n```\n", nil},
	} {
		if got := unknownCommands(root, c.text); !slices.Equal(got, c.want) {
			t.Errorf("%q: got %q, want %q", c.text, got, c.want)
		}
	}
}

var commandRef = regexp.MustCompile("munsu( [a-z][a-z-]*(?: [^\\s`|&;>]+)*)")

// unknownCommands lists each `munsu <command> ...` in prose backticks or code lines that
// resolves to no visible command, leaves a word under a command with subcommands, or names a
// long or short flag the command lacks.
func unknownCommands(root *cobra.Command, text string) []string {
	var bad []string
	code := false
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "```") {
			code = !code
			continue
		}
		for _, m := range commandRef.FindAllStringSubmatchIndex(l, -1) {
			if !code && (m[0] == 0 || l[m[0]-1] != '`') {
				continue
			}
			ref := l[m[0]:m[1]]
			words := strings.Fields(ref)[1:]
			c, rest, err := root.Find(words)
			ok := err == nil && !c.Hidden
			for _, w := range rest {
				ok = ok && (strings.HasPrefix(w, "-") || !c.HasAvailableSubCommands())
			}
			for _, w := range words {
				if name, found := strings.CutPrefix(w, "--"); found && ok {
					ok = c.Flag(strings.SplitN(name, "=", 2)[0]) != nil
				} else if s, found := strings.CutPrefix(w, "-"); found && s != "" && ok {
					ok = c.Flags().ShorthandLookup(s[:1]) != nil || c.InheritedFlags().ShorthandLookup(s[:1]) != nil
				}
			}
			if !ok {
				bad = append(bad, ref)
			}
		}
	}
	return bad
}
