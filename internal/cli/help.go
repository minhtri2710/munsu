package cli

import (
	"cmp"
	"errors"
	"fmt"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var groups = []*cobra.Group{{ID: "task", Title: "Tasks"}, {ID: "seat", Title: "Seats"}, {ID: "review", Title: "Review"}, {ID: "admin", Title: "Admin"}}

// cobraCommands sets the groups, and the group and examples of help and completion, which cobra
// adds; help opens no home, so a config.yaml that does not load never stops it.
func cobraCommands(root *cobra.Command) {
	root.AddGroup(groups...)
	h, _, _ := root.Find([]string{"help"})
	h.GroupID, h.Annotations, h.Example = "admin", opens(openNone), `munsu help
munsu help start`
	ex := map[string]string{
		"bash":       `source <(munsu completion bash)`,
		"zsh":        `munsu completion zsh > "${fpath[1]}/_munsu"`,
		"fish":       `munsu completion fish | source`,
		"powershell": `munsu completion powershell | Out-String | Invoke-Expression`,
	}
	c, _, _ := root.Find([]string{"completion"})
	c.GroupID, c.Example = "admin", ex["zsh"]+"\n"+ex["fish"]
	for _, s := range c.Commands() {
		s.Example = ex[s.Name()]
	}
}

const pluginExampleSentinel = "\x00pluginExample"

var pluginExample = sync.OnceValue(func() string {
	return `munsu plugin list
munsu plugin enable notify
# munsu init --plugin notify enables it too; its keys go under projects.<project>.plugin_keys.notify,
# set with munsu config edit --file PATH: desktop: true, ntfy: <topic URL>, mute: true (send
# nothing); it needs desktop or ntfy, and munsu plugin doctor notify checks them
# your own plugin: write ~/.munsu/plugins/forge/plugin.yaml, then munsu plugin enable forge
#   name: forge
#   version: 1
#   exec: forge                    # in its dir, run as forge hook <hook> or forge command <cmd> <args>
#   hooks: [` + strings.Join(hook.Names(), ", ") + `]
#   commands: [pr]                 # run as munsu pr <id> [args]
#   platforms: [darwin, linux]     # required: a manifest naming none is quarantined
#   timeouts: {done: 60s, pr: 5m}  # ` + ui.Dur(plugin.DefaultTimeout) + ` by default, at most ` + fmt.Sprintf("%ds", plugin.HookLimit/time.Second) + ` for a hook and ` + ui.Dur(plugin.CommandLimit) + ` for a command
# a hook reads one JSON object on stdin (v, hook, event, context, config, git_argv) and prints
# one (at most 1 MiB, or the plugin is quarantined): ok: true or refuse: REASON, optional notices [{kind, to, text}] for the task's seat to
# names, or its lead when to is empty or lead, a to naming a reader, neither a layout seat nor a
# seat munsu spawn added, or a spawned seat since retired being refused, never moved to the lead,
# the refusal naming the hook and logged in the watcher's log (watch.log under the service, stderr
# under munsu watch) once per plugin, task, hook (and a worktree hook's op), to and reason; each
# event delivers the same text again, a repeating tick once per task (a hook with no live task
# gives every notice, whatever its to, to whoever ran or asked for it: printed to you for doctor,
# your stop's stop hooks or a refused start, off a TTY in the JSON of doctor, stop or a command's
# then: stop instead, put in the seat's inbox for a seat's refused start request; your stop of a
# root task, --children stop, or a start that stops a read child council first, prints the
# worktree release notices so, but a child task's own stop or a --seat stop judges their tos as a
# live task's; a stop the watcher runs refuses the same tos and puts the rest of its release and
# stop notices in the stopped task's lead's inbox, framed as sent to the seat a to named; a root
# task's lead's, in its record, is rung only with a pane, and munsu ls names it); and the hook's
# own fields:
#   start       ok or refuse
#   done        ok, refuse, or retry: true in their place to be asked again; it runs for the
#               hand-in seat's hand-in, never a worker's
#   tick        ok: true (or refuse) and status, one line of at most ` + strconv.Itoa(hook.StatusCap) + ` bytes that munsu ls shows
#   delivery    status as in tick; complete: true ends polling. Context: {task, uuid, sha,
#               primary, base_branch, live}. Publish only while live; track after stop.
` + noticeDoc() + `
#   stop        ok or refuse; the stop's apply step, run once per task after the cleanup
#               of your stop or of a managed stop, a seat's stop request under can_manage
#   doctor      ok: true (or refuse) and checks, a list of lines
#   worktree    is chosen at acquire, for a seat whose role, project or defaults set
#               worktree: <plugin>, and the seat keeps it for inspect and release;
#               context.op acquire, with context.spec {primary, dest, branch, base, sha,
#               reader}: a plugin makes a writer's tree only, a read role using clone or
#               git-worktree, so reader is always false: it creates branch at base (a worker's
#               base is the hand-in seat's tip) and gets sha empty; acquire and inspect, with
#               context.path, return the tree
#               as path, git_dir and common_dir; release, with context.tree {path, git_dir,
#               common_dir}, returns ok`
})

// noticeDoc is the notice hook's entry in pluginExample, its kinds from task's kind table.
func noticeDoc() string {
	var all, seatless, human []string
	for _, k := range task.HookKinds() {
		all = append(all, k.String())
		if !k.Seated() {
			seatless = append(seatless, k.String())
		}
		if k.NeedsHuman() {
			human = append(human, k.String())
		}
	}
	text := "runs once per " + series(all, "or") + " notice first linked into the root task's lead's inbox, never for handin or any other kind, " +
		"nor for a child's notice to its parent seat, with context {task, project, seat, kind, key, needs_human, seat_text}: seat is empty for " +
		series(seatless, "and") + ", needs_human is true for " + series(human, "and") + ", the kinds only the Human can clear, and seat_text is " +
		"the notice's text, which can hold seat screens and repo content; a seat that exits while it shows a code other than " + harness.UsageLimit + " is " +
		"kind attention, its key ending _exit, not exit; it prints ok, and no notices"
	return "#   notice      " + strings.ReplaceAll(lipgloss.Wrap(text, 84, ""), "\n", "\n#               ")
}

// series joins words as "a, b and c", conj in place of and: one word alone, none as "".
func series(words []string, conj string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " " + conj + " " + words[len(words)-1]
}

func (a *app) helpFunc(c *cobra.Command, _ []string) {
	w := cmp.Or(a.width, 80)
	var b strings.Builder
	fmt.Fprintf(&b, "\n  %s\n", strings.ReplaceAll(lipgloss.Wrap(strings.TrimSpace(cmp.Or(c.Long, c.Short)), w-2, ""), "\n", "\n  "))
	fmt.Fprintf(&b, "\n%s\n    %s\n", title("usage"), usageLine(c))
	b.WriteString(examples(c))
	var keys, descs []string
	byGroup := map[string][]int{}
	for _, s := range c.Commands() {
		if s.Hidden {
			continue
		}
		key := strings.TrimPrefix(usageLine(s), c.CommandPath()+" ")
		byGroup[s.GroupID] = append(byGroup[s.GroupID], len(keys))
		keys, descs = append(keys, ui.Good(key)), append(descs, s.Short)
	}
	nc := len(keys)
	c.Flags().VisitAll(func(f *pflag.Flag) {
		if f.Hidden {
			return
		}
		key := "--" + f.Name
		if f.Shorthand != "" {
			key = "-" + f.Shorthand + " " + key
		}
		desc := strings.ToUpper(f.Usage[:1]) + f.Usage[1:]
		if f.DefValue != "" && f.DefValue != "false" && f.DefValue != "0" && f.DefValue != "[]" {
			desc += ui.Dim(" (" + f.DefValue + ")")
		}
		keys, descs = append(keys, ui.Good(key)), append(descs, desc)
	})
	space := 10
	for _, k := range keys {
		space = max(space, lipgloss.Width(k)+2)
	}
	row := func(i int) {
		if w-4-space < 20 {
			d := strings.ReplaceAll(lipgloss.Wrap(descs[i], w-8, ""), "\n", "\n        ")
			fmt.Fprintf(&b, "    %s\n        %s\n", keys[i], d)
			return
		}
		d := lipgloss.Wrap(descs[i], w-4-space, "")
		d = strings.ReplaceAll(d, "\n", "\n"+strings.Repeat(" ", 4+space))
		fmt.Fprintf(&b, "    %s%s%s\n", keys[i], strings.Repeat(" ", space-lipgloss.Width(keys[i])), d)
	}
	for _, g := range append([]*cobra.Group{{Title: "Commands"}}, c.Groups()...) {
		if len(byGroup[g.ID]) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n%s\n", title(g.Title))
		for _, i := range byGroup[g.ID] {
			row(i)
		}
	}
	if len(keys) > nc {
		fmt.Fprintf(&b, "\n%s\n", title("flags"))
		for i := nc; i < len(keys); i++ {
			row(i)
		}
	}
	lipgloss.Fprintln(c.OutOrStdout(), b.String())
}

func usageLine(c *cobra.Command) string {
	u := c.CommandPath() + strings.TrimPrefix(c.Use, c.Name())
	if c.HasAvailableSubCommands() {
		u += " [command]"
	}
	// Inherited flags count before the command runs, when cobra has not merged them yet.
	if c.HasAvailableLocalFlags() || c.HasAvailableInheritedFlags() {
		u += " [--flags]"
	}
	return u
}

// commandExample returns c.Example, expanding the lazily built plugin example only when
// help or skill renders it.
func commandExample(c *cobra.Command) string {
	if c.Example == pluginExampleSentinel {
		return pluginExample()
	}
	return c.Example
}

// examples renders c.Example under its title, one line each, comments dim, never wrapped or
// cut so every line copies whole.
func examples(c *cobra.Command) string {
	ex := commandExample(c)
	if ex == "" {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n%s\n", title("examples"))
	for _, l := range strings.Split(ex, "\n") {
		if strings.HasPrefix(l, "# ") {
			l = ui.Dim(l)
		}
		fmt.Fprintf(&b, "    %s\n", l)
	}
	return b.String()
}

func title(s string) string { return "  " + ui.Bold(strings.ToUpper(s)) }

// usageError is a command given other arguments than it takes; why says how, when it is known.
type usageError struct {
	c   *cobra.Command
	why string
}

func (e usageError) Error() string { return e.why + "usage: " + usageLine(e.c) }

func (a *app) fail(c *cobra.Command, err error) {
	if !a.tty {
		writeJSON(a.err, map[string]string{"error": err.Error()})
		return
	}
	u := usageError{}
	usage := errors.As(err, &u)
	if usage {
		c = u.c
	}
	msg := esc.Strip(err.Error())
	var b strings.Builder
	fmt.Fprintf(&b, "\n  %s\n\n  %s\n", ui.Badge(ui.Failed, "ERROR"), strings.ReplaceAll(strings.ReplaceAll(msg, "\n", "\n  "), "\n  \n", "\n\n"))
	if usage {
		b.WriteString(examples(c))
	}
	if r := (*refusal.Refusal)(nil); c != nil && !c.Hidden && !strings.Contains(msg, "--help") && !(errors.As(err, &r) && r.Step != "") {
		fmt.Fprintf(&b, "\n  %s%s%s\n", ui.Dim("run "), ui.Good(c.CommandPath()+" --help"), ui.Dim(" for usage and examples"))
	}
	lipgloss.Fprintln(a.err, b.String())
}

// Set with -ldflags -X where the build carries no VCS stamp (-buildvcs=false, a source tarball).
var buildVersion, buildCommit string

func version(v, rev string) string {
	dirty := false
	if bi, ok := debug.ReadBuildInfo(); ok {
		if bi.Main.Version != "" && bi.Main.Version != "(devel)" {
			v = bi.Main.Version
		}
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				dirty = s.Value == "true"
			}
		}
	}
	return versionString(v, rev, dirty)
}

// versionString names the commit unless the module version already does, as a pseudo-version does.
func versionString(v, rev string, dirty bool) string {
	v, rev = cmp.Or(v, "unversioned"), rev[:min(12, len(rev))]
	if dirty && !strings.HasSuffix(v, "+dirty") {
		v += "+dirty"
	}
	if rev != "" && !strings.Contains(v, rev) {
		v += " (" + rev + ")"
	}
	return v
}
