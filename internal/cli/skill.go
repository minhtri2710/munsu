package cli

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/minhtri2710/munsu/internal/worktree"
	"github.com/spf13/cobra"
)

//go:embed skill.md
var skillText string

// skillTopics are the reference sections of skill.md, each printed alone by munsu skill <topic>.
var skillTopics = []string{"setup", "start", "watch", "steer", "review", "integrate", "stop", "rules", "seats", "plan", "fleet", "plugins", "commands"}

// skillAgents are the coding agents --install writes for: an agent's home dir under $HOME says it
// is installed, and skills is the user skills dir it reads. Codex and pi both read the shared
// Agent Skills dir ~/.agents/skills.
var skillAgents = []struct{ name, home, skills string }{
	{"claude", ".claude", ".claude/skills"},
	{"codex", ".codex", ".agents/skills"},
	{"pi", ".pi", ".agents/skills"},
}

// skillMark ends an installed SKILL.md: the sha256 of the text above it, so --install tells a file
// it wrote and nobody edited from one it must not replace.
var skillMark = regexp.MustCompile(`\n<!-- written by munsu skill --install, sha256:([0-9a-f]{64}); edit it and --install leaves it alone -->\n\z`)

func installedSkill(guide string) string {
	sum := sha256.Sum256([]byte(guide))
	return guide + "\n<!-- written by munsu skill --install, sha256:" + hex.EncodeToString(sum[:]) + "; edit it and --install leaves it alone -->\n"
}

// ownSkill reports whether data is a SKILL.md --install wrote, unedited since.
func ownSkill(data []byte) bool {
	m := skillMark.FindSubmatchIndex(data)
	if m == nil {
		return false
	}
	sum := sha256.Sum256(data[:m[0]])
	return hex.EncodeToString(sum[:]) == string(data[m[2]:m[3]])
}

type skillInstall struct {
	Agents []string `json:"agents"`
	Path   string   `json:"path"`
}

// installSkill writes guide, marked, to the munsu skill of every agent found under home. It checks
// every target before it writes any, so a refusal leaves each file as it was.
func installSkill(home, guide string, force bool) ([]skillInstall, error) {
	var out []skillInstall
	var looked []string
	for _, ag := range skillAgents {
		looked = append(looked, "~/"+ag.home)
		if fi, err := os.Stat(filepath.Join(home, ag.home)); err != nil || !fi.IsDir() {
			continue
		}
		p := filepath.Join(home, ag.skills, "munsu", "SKILL.md")
		if n := len(out); n > 0 && out[n-1].Path == p {
			out[n-1].Agents = append(out[n-1].Agents, ag.name)
			continue
		}
		out = append(out, skillInstall{[]string{ag.name}, p})
	}
	if len(out) == 0 {
		return nil, &refusal.Refusal{Why: "no coding agent's home in " + home + ": looked for " + series(looked, "and"), Step: "install Claude Code, Codex or pi, or save munsu skill's output where your agent reads skills"}
	}
	for _, s := range out {
		data, err := os.ReadFile(s.Path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return nil, err
		case !force && !ownSkill(data):
			return nil, &refusal.Refusal{Why: ui.Tilde(s.Path) + " is not a SKILL.md munsu skill --install wrote, or was edited since", Step: "move it aside, or run munsu skill --install --force to replace it"}
		}
	}
	for _, s := range out {
		if err := os.MkdirAll(filepath.Dir(s.Path), 0o755); err != nil {
			return nil, err
		}
		if err := store.WriteFile(s.Path, []byte(installedSkill(guide)), 0o644); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (a *app) skillCmd() *cobra.Command {
	var full, install, force bool
	c := &cobra.Command{Use: "skill [<topic>]", Short: "Print a SKILL.md that teaches an agent to lead munsu tasks", Args: args(0, 1), GroupID: "admin", ValidArgs: skillTopics,
		Long: "Print a SKILL.md that teaches an agent to lead munsu tasks from its own pane: the short guide, which names the topics, or with <topic> that topic's reference alone, or with --full every topic. The text is plain on a TTY too. --install writes the short guide to munsu/SKILL.md in the skills dir of each coding agent your home has: ~/.claude/skills for Claude Code, ~/.agents/skills for Codex and pi. It replaces only a SKILL.md it wrote that nobody edited since, unless --force.\n\nTopics: " + strings.Join(skillTopics, ", ") + ".",
		Example: `# install it where your coding agents read skills
munsu skill --install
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
			case install && (full || len(as) > 0):
				return fmt.Errorf("--install writes the short guide alone; drop %s", map[bool]string{true: "--full", false: strings.Join(as, "")}[full])
			case force && !install:
				return errors.New("--force only applies with --install; run munsu skill --install --force")
			case install:
				home := a.getenv("HOME")
				if home == "" {
					return errors.New("$HOME is not defined; set it to the home whose agents read skills")
				}
				done, err := installSkill(home, guide, force)
				if err != nil {
					return err
				}
				a.emit(map[string]any{"installed": done}, func(w io.Writer) {
					for _, s := range done {
						fmt.Fprintf(w, "%s %s %s\n", ui.Good("wrote"), ui.Tilde(s.Path), ui.Dim("("+strings.Join(s.Agents, ", ")+")"))
					}
				})
				return nil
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
	c.Flags().BoolVar(&install, "install", false, "write the short guide to each installed coding agent's skills dir instead of printing it")
	c.Flags().BoolVar(&force, "force", false, "with --install, replace a SKILL.md munsu did not write or that was edited")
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
