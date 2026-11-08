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

func (a *app) skillCmd() *cobra.Command {
	return &cobra.Command{Use: "skill", Short: "Print a SKILL.md that teaches an agent to lead munsu tasks", Args: args(0, 0), GroupID: "admin",
		Long: "Print a SKILL.md that teaches an agent to lead munsu tasks from its own pane. The text is plain on a TTY too; munsu writes no file, so save it where your agent reads skills.",
		Example: `# save it where your agent reads skills
mkdir -p ~/.claude/skills/munsu && munsu skill > ~/.claude/skills/munsu/SKILL.md`,
		// skill reads no config, so a config.yaml that does not load never stops it.
		Annotations: opens(openNone),
		RunE:        func(c *cobra.Command, _ []string) error { return skill(c.Root(), a.out) }}
}

func skill(root *cobra.Command, w io.Writer) error {
	t, err := template.New("skill").Funcs(template.FuncMap{
		"ex": func(path string) (string, error) {
			c, _, err := root.Find(strings.Fields(path)[1:])
			if err != nil || c.CommandPath() != path || c.Example == "" {
				return "", fmt.Errorf("no examples for %s", path)
			}
			return "   " + strings.ReplaceAll(c.Example, "\n", "\n   "), nil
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
