package cli

import (
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/minhtri2710/munsu/internal/worktree"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

func TestSkill(t *testing.T) {
	secs := func(d time.Duration) string { return strconv.Itoa(int(d / time.Second)) }
	for _, tty := range []bool{false, true} {
		r := newRig(t, tty)
		write(t, r.h.Config(), []byte("bogus: [\n"))
		if code := r.run("skill"); code != 0 {
			t.Fatalf("tty=%v: exit %d: %s", tty, code, r.err.String())
		}
		out := r.out.String()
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
		// The seat protocol embedded in every brief names commands too.
		if proto, err := os.ReadFile("../task/protocol.md"); err != nil || len(unknownCommands(root, string(proto))) > 0 {
			t.Errorf("protocol.md names no live command or flag: %q (%v)", unknownCommands(root, string(proto)), err)
		}
		for _, code := range harness.Codes {
			if !strings.Contains(out, "`"+code+"`") {
				t.Errorf("tty=%v: attention code %s not listed", tty, code)
			}
		}
		for _, tok := range []string{"visible screen, never its scrollback", "of live tasks only, so a stopped task is not shown", "`x` only a spawned seat or a done task from its row", "or a project whose path does not exist (`munsu check` only warns of that)", "`munsu stop <id> --seat <seat> --discard` drops that seat's commits", "name that stop again, not `munsu restart`, for the seats it covers", "`munsu plugin enable notify`, which `munsu init --plugin notify` also does; its keys", "`desktop: true` (an OS notification), `ntfy: <topic URL>` and `mute: true`", "it reports no error in a harness or layout file (`munsu check` does)", "or is over 1 MiB quarantines the plugin", "200 lines of scrollback", "`ready:`", "drops the seat's saved capture", "take in turn", "in yours as a `refused` notice", "a worker's lands in its own alone", "lists `older`", "with ctrl+c exits 1", "never `exec`s it", "`release` only when it releases some", "from its start again", "the one its task started with", "munsu help dashboard", "not on `PATH`", "`ready:` markers match the same bottom", "nor saves a new screen", "cut to its last 2 KiB", "never holds it", "rings once the seat is free", "`unread` in `--json`", "from the seat's last ring, the latter checked no sooner than the next ring is due, 90s after it, unless new mail came since", "no second notice if the same mail is rung four times again", "next is ready, which can take up to about 3 minutes", "the rings without an ack since the oldest waiting mail came, if any, and how long that mail has waited", "first saw the oldest waiting mail", "a hold on the seat ends or the watcher restarts", "an ack of every mail that came before the rest if the rest came after the seat's last ring, ends a spell",
			"bottom " + strconv.Itoa(harness.BottomLines) + " lines of the visible screen",
			"`--timeout` (default " + ui.Dur(startWait) + ") passes first",
			"`--timeout` defaults to " + ui.Dur(inboxWait) + ". A task",
			"`--timeout` (default " + ui.Dur(inboxWait) + ") passes with nothing",
			"`silent_after` (default " + ui.Dur(layout.DefaultSilentAfter) + ")",
			"is " + ui.Dur(plugin.DefaultTimeout) + " by default, at most 60s for a hook and " + ui.Dur(plugin.CommandLimit) + " for a command",
			"per command, " + ui.Dur(plugin.DefaultTimeout) + " by default and at most " + ui.Dur(plugin.CommandLimit) + ".",
			"`" + worktree.Direct + "`, the default", "stopped more than " + gcOlder + " ago, the default `--older`", "lead mail never acked too; each task is listed with that count",
			"last beat is over " + secs(beat.StaleAfter) + "s old",
			"the one line `" + harness.HookLine("<s>") + "` its harness writes to the file `$" + harness.BusyEnv + "`",
			"clears the flag about " + secs(harness.ScreenClear) + "s after the dialog leaves the screen",
			"dialog about " + secs(harness.ScreenClear) + "s off the screen",
			"at the next " + secs(beat.Interval) + " s poll", "polls panes about every " + secs(beat.Interval) + "s,"} {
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
