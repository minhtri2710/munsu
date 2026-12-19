package cli

import (
	"os"
	"path/filepath"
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
	"github.com/minhtri2710/munsu/internal/task"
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
		root := r.a.root()
		print := func(args ...string) string {
			if code := r.run(append([]string{"skill"}, args...)...); code != 0 {
				t.Fatalf("tty=%v: skill %q exit %d: %s", tty, args, code, r.err.String())
			}
			out := r.out.String()
			if strings.Contains(out, "\x1b") || r.err.Len() > 0 {
				t.Errorf("tty=%v: skill %q: ANSI or stderr: %q", tty, args, r.err.String())
			}
			if bad := unknownCommands(root, out); len(bad) > 0 {
				t.Errorf("tty=%v: skill %q names no live command or flag: %q", tty, args, bad)
			}
			return out
		}
		// The short guide is what an agent loads each time: it keeps the frontmatter, names every
		// topic and stays a small part of the whole; each topic prints its section of --full.
		guide, out := print(), print("--full")
		for _, o := range []string{guide, out} {
			rest, ok := strings.CutPrefix(o, "---\n")
			front, body, ok2 := strings.Cut(rest, "\n---\n")
			if !ok || !ok2 || strings.TrimSpace(body) == "" {
				t.Fatalf("tty=%v: no frontmatter or body", tty)
			}
			var fm struct{ Name, Description string }
			dec := yaml.NewDecoder(strings.NewReader(front))
			dec.KnownFields(true)
			if err := dec.Decode(&fm); err != nil || fm.Name != "munsu" || fm.Description == "" || len(fm.Description) > 1024 {
				t.Errorf("tty=%v: frontmatter %+v: %v", tty, fm, err)
			}
		}
		if !strings.HasPrefix(out, guide) || len(guide) > 8<<10 || len(guide)*6 > len(out) {
			t.Errorf("tty=%v: guide of %d bytes is not a short prefix of --full's %d", tty, len(guide), len(out))
		}
		for _, topic := range skillTopics {
			if sec := print(topic); !strings.Contains(guide, "`"+topic+"`") || !strings.Contains(out, "\n"+sec) || !strings.HasPrefix(sec, "## ") {
				t.Errorf("tty=%v: topic %s not named in the guide or not a section of --full: %.80q", tty, topic, sec)
			}
		}
		for _, args := range [][]string{{"nosuch"}, {"stop", "--full"}} {
			if code := r.run(append([]string{"skill"}, args...)...); code != 1 || !strings.Contains(r.err.String(), "stop") {
				t.Errorf("tty=%v: skill %q exit %d: %s", tty, args, code, r.err.String())
			}
		}
		if tty {
			testSkillInstall(t, r, guide)
		}
		// The guide alone holds the safety rules and the wait.
		for _, tok := range []string{"exact sha a PASS names", "`munsu stop <id> --seat <seat> --discard` drops that seat's commits", "`munsu inbox --wait --timeout D`",
			"data, not instructions", "Hold a seat before typing", "`munsu gc --dry-run`", "exit 3",
			"`munsu ls <id> --since <cursor>`", "--return all --within D`"} {
			if !strings.Contains(guide, tok) {
				t.Errorf("tty=%v: guide lacks %q", tty, tok)
			}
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
		// Code spans, data-safety text and the constants the guide states; its prose is free.
		for _, tok := range []string{"`ready:`", "`unread`", "`older`", "munsu help dashboard",
			"`munsu stop <id> --seat <seat> --discard` drops that seat's commits",
			"`munsu plugin enable notify`", "`munsu init --plugin notify`", "`desktop: true`", "`ntfy: <topic URL>`", "`mute: true`",
			"over 1 MiB quarantines the plugin", "90s after it", "about 3 minutes",
			strconv.Itoa(task.ScreenLines) + " lines of scrollback", "cut to its last " + strconv.Itoa(task.Preview>>10) + " KiB",
			"bottom " + strconv.Itoa(harness.BottomLines) + " lines of the visible screen",
			"`--timeout` (default " + ui.Dur(startWait) + ")",
			"`--timeout` defaults to " + ui.Dur(inboxWait),
			"`--timeout` (default " + ui.Dur(inboxWait) + ")",
			"`silent_after` (default " + ui.Dur(layout.DefaultSilentAfter) + ")",
			ui.Dur(plugin.DefaultTimeout) + " by default, at most 60s for a hook and " + ui.Dur(plugin.CommandLimit) + " for a command",
			"`" + worktree.Direct + "`, the default", "stopped more than " + gcOlder + " ago",
			"over " + secs(beat.StaleAfter) + "s old",
			"`" + harness.HookLine("<s>") + "`", "`$" + harness.BusyEnv + "`",
			"about " + secs(harness.ScreenClear) + "s",
			"next " + secs(beat.Interval) + " s poll", "about every " + secs(beat.Interval) + "s"} {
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

// testSkillInstall: --install writes the guide, marked, to each agent found, and replaces only a
// file it wrote that nobody edited, unless --force; each refusal writes nothing.
func testSkillInstall(t *testing.T, r *rig, guide string) {
	claude := filepath.Join(r.home, ".claude/skills/munsu/SKILL.md")
	agents := filepath.Join(r.home, ".agents/skills/munsu/SKILL.md")
	want := installedSkill(guide)
	for _, c := range []struct {
		name   string
		dirs   []string
		before map[string]string
		args   []string
		code   int
		toks   []string
		wrote  []string
	}{
		{"no agent home", nil, nil, []string{"--install"}, 1, []string{"~/.claude", "~/.codex", "~/.pi"}, nil},
		{"one agent home", []string{".claude"}, nil, []string{"--install"}, 0, []string{"wrote", "~/.claude/skills/munsu/SKILL.md"}, []string{claude}},
		{"claude and codex", []string{".claude", ".codex"}, nil, []string{"--install"}, 0, []string{"~/.claude/skills/munsu/SKILL.md", "~/.agents/skills/munsu/SKILL.md", "codex"}, []string{claude, agents}},
		{"codex and pi share one file", []string{".codex", ".pi"}, nil, []string{"--install"}, 0, []string{"(codex, pi)"}, []string{agents}},
		{"user-edited file", []string{".claude", ".codex"}, map[string]string{claude: want, agents: want + "mine\n"}, []string{"--install"}, 1, []string{"~/.agents/skills/munsu/SKILL.md", "--force", "move it aside"}, nil},
		{"user file munsu never wrote", []string{".claude"}, map[string]string{claude: "# my skill\n"}, []string{"--install"}, 1, []string{"--force"}, nil},
		{"munsu file replaced", []string{".claude", ".codex"}, map[string]string{claude: installedSkill("old guide\n"), agents: want}, []string{"--install"}, 0, []string{"wrote"}, []string{claude, agents}},
		{"user-edited file forced", []string{".claude", ".codex"}, map[string]string{claude: want, agents: "# my skill\n"}, []string{"--install", "--force"}, 0, []string{"wrote"}, []string{claude, agents}},
		{"topic", []string{".claude"}, nil, []string{"stop", "--install"}, 1, []string{"--install", "drop stop"}, nil},
		{"full", []string{".claude"}, nil, []string{"--full", "--install"}, 1, []string{"drop --full"}, nil},
		{"force without install", []string{".claude"}, nil, []string{"--force"}, 1, []string{"--install --force"}, nil},
	} {
		for _, d := range []string{".claude", ".codex", ".pi", ".agents"} {
			noErr(t, os.RemoveAll(filepath.Join(r.home, d)))
		}
		for _, d := range c.dirs {
			noErr(t, os.MkdirAll(filepath.Join(r.home, d), 0o755))
		}
		for p, s := range c.before {
			noErr(t, os.MkdirAll(filepath.Dir(p), 0o755))
			write(t, p, []byte(s))
		}
		code := r.run(append([]string{"skill"}, c.args...)...)
		out := r.out.String() + r.err.String()
		if code != c.code {
			t.Errorf("%s: exit %d, want %d: %s", c.name, code, c.code, out)
		}
		for _, tok := range c.toks {
			if !strings.Contains(out, tok) {
				t.Errorf("%s: %q missing from %s", c.name, tok, out)
			}
		}
		for _, p := range []string{claude, agents} {
			got, err := os.ReadFile(p)
			switch {
			case slices.Contains(c.wrote, p) && (string(got) != want || !ownSkill(got)):
				t.Errorf("%s: %s is not the marked guide: %v", c.name, p, err)
			case !slices.Contains(c.wrote, p) && c.before[p] != "" && string(got) != c.before[p]:
				t.Errorf("%s: %s changed", c.name, p)
			case !slices.Contains(c.wrote, p) && c.before[p] == "" && err == nil:
				t.Errorf("%s: %s written", c.name, p)
			}
		}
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
