package cli

import (
	"cmp"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/service"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var groups = []*cobra.Group{{ID: "task", Title: "Tasks"}, {ID: "seat", Title: "Seats"}, {ID: "review", Title: "Review"}, {ID: "admin", Title: "Admin"}}

// help holds each visible command's root-help group (top level only) and examples, by command path.
var help = map[string]struct{ group, example string }{
	"munsu": {"", `munsu init --project app
munsu start fix.login --project app -m "fix the login redirect"
munsu ls
munsu dashboard`},
	"munsu start": {"task", `# start a task from a one-line brief
munsu start fix.login --project app -m "fix the login redirect"
# start from a brief file with another layout
munsu start fix.login --project app --brief brief.md --layout council-review
# run the roles that set no harness on pi
munsu start fix.login --project app -m "fix it" --harness pi
# validate only
munsu start fix.login --project app -m "fix it" --dry-run
# start a council without waiting, then wait on every task's inbox (10m by default; start's wait is 5m)
munsu start sc1 --project app --layout scout -m "which way?" --wait=false
munsu inbox --wait`},
	"munsu spawn": {"task", `# squad's soldier role spawns; solo has no role that does
munsu start fix.api --project app --layout squad -m "split the API work"
munsu spawn fix.api soldier
munsu spawn fix.api soldier -m "take the API half"`},
	"munsu stop": {"task", `munsu stop fix.login
# retire one dynamic seat
munsu stop fix.api --seat soldier-2
# see what a stop would stop and delete, stopping and deleting nothing
munsu stop fix.login --children stop --dry-run
# drop this task's unmerged work and uncommitted changes and stop its live children; a child's needs munsu stop <child> --discard first
munsu stop fix.login --discard --children stop`},
	"munsu ls": {"task", `munsu ls
munsu ls fix.login
# a seat's capture: up to 200 lines of scrollback with the visible screen at the bottom; or its transcript
munsu ls fix.login/soldier-1
munsu ls fix.login/soldier-1 --transcript
munsu ls --json`},
	"munsu dashboard": {"task", `munsu dashboard`},
	"munsu send": {"seat", `munsu send fix.login/soldier-1 "merge main in first"
# a reader, once its round is open
git diff | munsu send fix.login/reviewer-1.r1 -
# explain the route, send nothing
munsu send fix.login/soldier-1 hi --dry-run
# inside a seat only: ask the lead
munsu send lead "which config file wins?"`},
	"munsu inbox": {"seat", `munsu inbox
munsu inbox fix.login --all
# wait for a message: 10m by default
munsu inbox --wait --timeout 5m`},
	"munsu attach": {"seat", `munsu attach fix.login/soldier-1`},
	"munsu hold": {"seat", `munsu hold fix.login/soldier-1
munsu hold --off fix.login/soldier-1`},
	"munsu release": {"seat", `munsu release fix.login/soldier-1`},
	"munsu restart": {"seat", `munsu restart fix.login/soldier-1
munsu restart fix.login/soldier-1 --fresh
munsu restart fix.login/soldier-1 --harness claude`},
	"munsu status": {"seat", `# inside a seat
munsu status -m "tests green, writing the hand-in" --percent 80
# clear it
munsu status`},
	"munsu review": {"review", `munsu review fix.login`},
	"munsu done": {"review", `# inside a seat only; a writer hands in
munsu done -m "login redirect fixed; tests added"
# a reader ends its round
munsu done PASS -m "diff matches the brief"
munsu done FAIL -m "redirect loops on expired sessions"`},
	"munsu init": {"admin", `munsu init
munsu init --project app --host tmux --worktree git-worktree --layout council-review
munsu init --plugin notify`},
	"munsu help": {"admin", `munsu help
munsu help start`},
	"munsu completion": {"admin", `munsu completion zsh > "${fpath[1]}/_munsu"
munsu completion fish | source`},
	"munsu completion bash":       {"", `source <(munsu completion bash)`},
	"munsu completion zsh":        {"", `munsu completion zsh > "${fpath[1]}/_munsu"`},
	"munsu completion fish":       {"", `munsu completion fish | source`},
	"munsu completion powershell": {"", `munsu completion powershell | Out-String | Invoke-Expression`},
	"munsu config": {"admin", `munsu config show
munsu config edit`},
	"munsu config show": {"", `munsu config show
munsu config show --json`},
	"munsu config edit": {"", `munsu config edit
# edit the YAML in $EDITOR; an invalid file is refused
munsu config edit --editor
# off a terminal: write the whole new file, then apply it (- reads stdin)
munsu config edit --file new-config.yaml`},
	"munsu doctor": {"admin", `munsu doctor
munsu doctor --json`},
	"munsu check": {"admin", `munsu check
munsu check --json`},
	"munsu gc": {"admin", `munsu gc --dry-run
munsu gc --older 168h`},
	"munsu skill": {"admin", `# save it where your agent reads skills
mkdir -p ~/.claude/skills/munsu && munsu skill > ~/.claude/skills/munsu/SKILL.md`},
	"munsu watch": {"admin", `munsu watch
munsu watch --once`},
	"munsu service": {"admin", `munsu service install
munsu service status`},
	"munsu service install":   {"", service.Step{Verb: service.Reinstall}.String()},
	"munsu service restart":   {"", "# after installing a new munsu binary\n" + service.Step{Verb: service.Restart}.String()},
	"munsu service uninstall": {"", `munsu service uninstall`},
	"munsu service status": {"", `munsu service status
munsu service status --json`},
	"munsu layout": {"admin", `munsu layout list
munsu layout show squad
munsu layout new mine --from squad`},
	"munsu layout list": {"", `munsu layout list`},
	"munsu layout show": {"", `munsu layout show council-review
munsu layout show squad --json`},
	"munsu layout new": {"", `munsu layout new mine
munsu layout new big-review --from council-review`},
	"munsu layout edit": {"", `# edit only a layout that exists: make yours with layout new first
munsu layout new mine
munsu layout edit mine
# a built-in: the write makes a user file that overrides it
munsu layout edit solo
# edit the YAML in $EDITOR; an invalid file is refused
munsu layout edit mine --editor
# off a terminal: write the whole new file, then apply it (- reads stdin)
munsu layout edit mine --file new-mine.yaml`},
	"munsu layout rm": {"", `munsu layout rm mine`},
	"munsu harness": {"admin", `munsu harness list
munsu harness verify claude --project app`},
	"munsu harness list": {"", `munsu harness list`},
	"munsu harness show": {"", `munsu harness show claude`},
	"munsu harness verify": {"", `munsu harness verify claude --project app
munsu harness verify pi --project app --layout council-review`},
	"munsu plugin": {"admin", `munsu plugin list
munsu plugin enable notify
# your own plugin: write ~/.munsu/plugins/forge/plugin.yaml, then munsu plugin enable forge
#   name: forge
#   version: 1
#   exec: forge                    # in its dir, run as forge hook <hook> or forge command <cmd> <args>
#   hooks: [start, done, tick, notice, stop, doctor, worktree]
#   commands: [pr]                 # run as munsu pr <id> [args]
#   platforms: [darwin, linux]
#   timeouts: {done: 60s, pr: 5m}  # 30s by default, at most 60s for a hook and 10m for a command
# a hook reads one JSON object on stdin (v, hook, event, context, config, git_argv) and prints
# one: ok: true or refuse: REASON, optional notices [{kind, to, text}] for the task's seat to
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
#   tick        status, one line of at most 200 bytes that munsu ls shows
#   notice      runs once per exit, attention, answered, silent, failed, decide, stalled, council,
#               undelivered, held, spawn or close notice first linked into the root task's
#               lead's inbox, never for handin or any other kind, nor for a child's notice to
#               its parent seat, with context {task, project, seat, kind, key, seat_text}: seat
#               is empty for decide, stalled, council and close, and seat_text is the notice's
#               text, which can hold seat screens and repo content; a seat that exits while it
#               shows a code other than usage_limit is kind attention, its key ending _exit, not
#               exit; it prints ok, and no notices
#   stop        ok or refuse; the stop's apply step, run once per task after the cleanup
#               of your stop or of a managed stop, a seat's stop request under can_manage
#   doctor      checks, a list of lines
#   worktree    is chosen at acquire, for a seat whose role, project or defaults set
#               worktree: <plugin>, and the seat keeps it for inspect and release;
#               context.op acquire, with context.spec {primary, dest, branch, base, sha,
#               reader}: a writer creates branch at base (a worker's base is the hand-in seat's
#               tip) and gets sha empty, a reader (reader: true) checks out sha detached and
#               gets no branch or base; acquire and inspect, with context.path, return the tree
#               as path, git_dir and common_dir; release, with context.tree {path, git_dir,
#               common_dir}, returns ok`},
	"munsu plugin list": {"", `munsu plugin list`},
	"munsu plugin enable": {"", `munsu plugin enable notify
munsu plugin enable notify --project app`},
	"munsu plugin disable": {"", `munsu plugin disable notify --project app`},
	"munsu plugin doctor": {"", `munsu plugin doctor
munsu plugin doctor notify`},
}

// describe sets every command's group and examples from help.
func describe(root *cobra.Command) {
	root.AddGroup(groups...)
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		h := help[c.CommandPath()]
		c.GroupID, c.Example = h.group, h.example
		for _, s := range c.Commands() {
			walk(s)
		}
	}
	walk(root)
}

// helpFunc prints c's description, usage, examples, commands by group and flags.
func (a *app) helpFunc(c *cobra.Command, _ []string) {
	// A terminal that reports no width gets 80.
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

// usageLine is c's path and positional arguments, then [command] and [--flags] when it has them.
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

// examples renders c.Example under its title, one line each, comments dim, never wrapped or
// cut so every line copies whole.
func examples(c *cobra.Command) string {
	if c.Example == "" {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n%s\n", title("examples"))
	for _, l := range strings.Split(c.Example, "\n") {
		if strings.HasPrefix(l, "# ") {
			l = ui.Dim(l)
		}
		fmt.Fprintf(&b, "    %s\n", l)
	}
	return b.String()
}

func title(s string) string { return "  " + ui.Bold(strings.ToUpper(s)) }

// usageError keeps the refusal text one line; on a TTY the error also shows the command's examples.
type usageError struct{ c *cobra.Command }

func (e usageError) Error() string { return "usage: " + usageLine(e.c) }

// fail prints err as JSON, or on a TTY styled with the next command to try: c's --help unless c
// is nil or hidden.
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
	var b strings.Builder
	fmt.Fprintf(&b, "\n  %s\n\n  %s\n", ui.Badge(ui.Failed, "ERROR"), strings.ReplaceAll(strings.ReplaceAll(err.Error(), "\n", "\n  "), "\n  \n", "\n\n"))
	if usage {
		b.WriteString(examples(c))
	}
	if c != nil && !c.Hidden && !strings.Contains(err.Error(), "--help") {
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
