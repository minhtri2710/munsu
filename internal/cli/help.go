package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"strings"

	"charm.land/fang/v2"
	"github.com/spf13/cobra"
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
# validate only
munsu start fix.login --project app -m "fix it" --dry-run`},
	"munsu spawn": {"task", `munsu spawn fix.login soldier
munsu spawn fix.login soldier -m "take the API half"`},
	"munsu stop": {"task", `munsu stop fix.login
# retire one dynamic seat
munsu stop fix.login --seat soldier-2
# drop unmerged work and stop live children too
munsu stop fix.login --discard --children stop`},
	"munsu ls": {"task", `munsu ls
munsu ls fix.login
# a seat's screen, or its whole transcript
munsu ls fix.login/soldier-1
munsu ls fix.login/soldier-1 --transcript
munsu ls --json`},
	"munsu dashboard": {"task", `munsu dashboard`},
	"munsu send": {"seat", `munsu send fix.login/soldier-1 "rebase on main first"
# from inside a seat
munsu send lead "which config file wins?"
git diff | munsu send fix.login/reviewer-1.r1 -
# explain the route, send nothing
munsu send fix.login/soldier-1 hi --dry-run`},
	"munsu inbox": {"seat", `munsu inbox
munsu inbox fix.login --all`},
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
	"munsu done": {"review", `# a writer hands in
munsu done -m "login redirect fixed; tests added"
# a reader ends its round
munsu done PASS -m "diff matches the brief"
munsu done FAIL -m "redirect loops on expired sessions"`},
	"munsu init": {"admin", `munsu init
munsu init --project app --host tmux --worktree git-worktree --layout council-review
munsu init --plugin fence-darwin`},
	"munsu config": {"admin", `munsu config show
munsu config edit`},
	"munsu config show": {"", `munsu config show
munsu config show --json`},
	"munsu config edit": {"", `munsu config edit
# edit the YAML in $EDITOR; an invalid file is refused
munsu config edit --editor`},
	"munsu doctor": {"admin", `munsu doctor
munsu doctor --json`},
	"munsu check": {"admin", `munsu check
munsu check --json`},
	"munsu gc": {"admin", `munsu gc --dry-run
munsu gc --older 168h`},
	"munsu watch": {"admin", `munsu watch
munsu watch --once`},
	"munsu layout": {"admin", `munsu layout list
munsu layout show squad`},
	"munsu layout list": {"", `munsu layout list`},
	"munsu layout show": {"", `munsu layout show council-review
munsu layout show squad --json`},
	"munsu harness": {"admin", `munsu harness list
munsu harness verify claude --project app`},
	"munsu harness list": {"", `munsu harness list`},
	"munsu harness show": {"", `munsu harness show claude`},
	"munsu harness verify": {"", `munsu harness verify claude --project app
munsu harness verify pi --project app --layout council-review`},
	"munsu plugin": {"admin", `munsu plugin list
munsu plugin enable fence-darwin`},
	"munsu plugin list": {"", `munsu plugin list`},
	"munsu plugin enable": {"", `munsu plugin enable fence-darwin
munsu plugin enable treehouse --project app`},
	"munsu plugin disable": {"", `munsu plugin disable fence-darwin --project app`},
	"munsu plugin doctor": {"", `munsu plugin doctor
munsu plugin doctor fence-darwin`},
}

// describe sets every command's group and examples from help.
func describe(root *cobra.Command) {
	root.AddGroup(groups...)
	root.SetHelpCommandGroupID("admin")
	root.SetCompletionCommandGroupID("admin")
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

// usageError keeps the refusal text one line; on a TTY the error also shows the command's examples.
type usageError struct{ c *cobra.Command }

func (e usageError) Error() string { return "usage: " + e.c.UseLine() }

// fail prints err as JSON, or on a TTY styled with the next command to try.
func (a *app) fail(c *cobra.Command) fang.ErrorHandler {
	return func(w io.Writer, s fang.Styles, err error) {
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
		fmt.Fprintln(&b, s.ErrorHeader.String())
		fmt.Fprintln(&b, s.ErrorText.UnsetTransform().Render(err.Error()))
		if usage && c.Example != "" {
			fmt.Fprintln(&b, s.Title.Render("examples"))
			fmt.Fprintln(&b, s.Codeblock.Base.PaddingTop(0).PaddingBottom(0).Render(c.Example)+"\n")
		}
		if !strings.Contains(err.Error(), "--help") {
			fmt.Fprintln(&b, s.ErrorText.UnsetTransform().Render(dim.Render("run ")+s.Program.Command.Render(c.CommandPath()+" --help")+dim.Render(" for usage and examples")))
		}
		fmt.Fprintln(w, b.String())
	}
}

// Set with -ldflags -X where the build carries no VCS stamp (-buildvcs=false, a source tarball).
var buildVersion, buildCommit string

func version() string {
	v, rev, dirty := buildVersion, buildCommit, false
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
