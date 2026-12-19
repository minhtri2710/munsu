package cli

import (
	_ "embed"
	"fmt"
	"io"
	"strings"
	"text/template"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/minhtri2710/munsu/internal/worktree"
	"github.com/spf13/cobra"
)

//go:embed skill.md
var skillText string

// skillTopics are the reference sections of skill.md, each printed alone by munsu skill <topic>.
var skillTopics = []string{"setup", "start", "watch", "steer", "review", "integrate", "stop", "rules", "seats", "fleet", "plugins", "commands"}

func (a *app) skillCmd() *cobra.Command {
	var full bool
	c := &cobra.Command{Use: "skill [<topic>]", Short: "Print a SKILL.md that teaches an agent to lead munsu tasks", Args: args(0, 1), GroupID: "admin", ValidArgs: skillTopics,
		Long: "Print a SKILL.md that teaches an agent to lead munsu tasks from its own pane: the short guide, which names the topics, or with <topic> that topic's reference alone, or with --full every topic. The text is plain on a TTY too; munsu writes no file, so save it where your agent reads skills.\n\nTopics: " + strings.Join(skillTopics, ", ") + ".",
		Example: `# save it where your agent reads skills
mkdir -p ~/.claude/skills/munsu && munsu skill > ~/.claude/skills/munsu/SKILL.md
# read one topic when a step needs it
munsu skill stop`,
		// skill reads no config, so a config.yaml that does not load never stops it.
		Annotations: opens(openNone),
		RunE: func(c *cobra.Command, as []string) error {
			var b strings.Builder
			if err := skill(c.Root(), &b); err != nil {
				return err
			}
			guide, ref, _ := strings.Cut(b.String(), "\n# Reference\n")
			switch {
			case full && len(as) > 0:
				return fmt.Errorf("--full prints every topic; drop %s or --full", as[0])
			case full:
				_, err := io.WriteString(a.out, b.String())
				return err
			case len(as) == 0:
				_, err := io.WriteString(a.out, guide)
				return err
			}
			for _, sec := range strings.Split(ref, "\n## ")[1:] {
				if title, _, _ := strings.Cut(sec, "\n"); strings.EqualFold(title, as[0]) {
					_, err := io.WriteString(a.out, "## "+strings.TrimSuffix(sec, "\n")+"\n")
					return err
				}
			}
			return fmt.Errorf("no skill topic %q; the topics are %s", as[0], strings.Join(skillTopics, ", "))
		}}
	c.Flags().BoolVar(&full, "full", false, "Print the short guide and every topic")
	return c
}

func skill(root *cobra.Command, w io.Writer) error {
	t, err := template.New("skill").Funcs(template.FuncMap{
		"ex": func(path string) (string, error) {
			c, _, err := root.Find(strings.Fields(path)[1:])
			ex := commandExample(c)
			if err != nil || c.CommandPath() != path || ex == "" {
				return "", fmt.Errorf("no examples for %s", path)
			}
			return "   " + strings.ReplaceAll(ex, "\n", "\n   "), nil
		},
		"commands": func() string {
			var b strings.Builder
			var walk func(*cobra.Command)
			walk = func(c *cobra.Command) {
				if c.Hidden || c.Name() == "help" || c.Name() == "completion" {
					return
				}
				if c != root && !c.HasAvailableSubCommands() {
					fmt.Fprintf(&b, "- `%s%s`: %s\n", c.CommandPath(), strings.TrimPrefix(c.Use, c.Name()), c.Short)
				}
				for _, s := range c.Commands() {
					walk(s)
				}
			}
			walk(root)
			return strings.TrimSuffix(b.String(), "\n")
		},
	}).Parse(skillText)
	if err != nil {
		return err
	}
	return t.Execute(w, struct {
		PluginTimeout, HookLimit, CommandLimit, StartWait, InboxWait, SilentAfter, Worktree, GCOlder, HookLine, BusyEnv string
		ScreenLines, BottomLines, TailKiB, ClearSecs, StaleSecs, PollSecs                                               int
	}{
		ui.Dur(plugin.DefaultTimeout), fmt.Sprintf("%ds", plugin.HookLimit/time.Second), ui.Dur(plugin.CommandLimit),
		ui.Dur(startWait), ui.Dur(inboxWait), ui.Dur(layout.DefaultSilentAfter), worktree.Direct, gcOlder,
		harness.HookLine("<s>"), harness.BusyEnv,
		task.ScreenLines, harness.BottomLines, task.Preview >> 10,
		int(harness.ScreenClear / time.Second), int(beat.StaleAfter / time.Second), int(beat.Interval / time.Second),
	})
}
