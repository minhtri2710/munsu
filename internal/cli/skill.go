package cli

import (
	_ "embed"
	"fmt"
	"io"
	"strings"
	"text/template"

	"github.com/spf13/cobra"
)

//go:embed skill.md
var skillText string

func (a *app) skillCmd() *cobra.Command {
	return &cobra.Command{Use: "skill", Short: "Print a SKILL.md that teaches an agent to lead munsu tasks", Args: args(0, 0),
		Long: "Print a SKILL.md that teaches an agent to lead munsu tasks from its own pane. The text is plain on a TTY too; munsu writes no file, so save it where your agent reads skills.",
		// skill reads no config, so a config.yaml that does not load never stops it.
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE:              func(c *cobra.Command, _ []string) error { return skill(c.Root(), a.out) }}
}

// skill writes the guide, its examples and command list taken from root's help.
func skill(root *cobra.Command, w io.Writer) error {
	t, err := template.New("skill").Funcs(template.FuncMap{
		"ex": func(path string) (string, error) {
			h, ok := help[path]
			if !ok || h.example == "" {
				return "", fmt.Errorf("no examples for %s", path)
			}
			return "   " + strings.ReplaceAll(h.example, "\n", "\n   "), nil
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
	return t.Execute(w, nil)
}
