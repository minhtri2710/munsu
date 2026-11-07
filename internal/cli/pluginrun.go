package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

func (a *app) pluginRunCmd() *cobra.Command {
	return &cobra.Command{Use: "plugin-run <name> <args>...", Hidden: true, DisableFlagParsing: true, Args: args(1, 1<<10),
		RunE: func(_ *cobra.Command, as []string) error { return plugin.RunBuiltin(as[0], as[1:], a.in, a.out) }}
}

var errPluginUsage = errors.New("usage")

func isJSON(s string) bool { return s == "--json" || strings.HasPrefix(s, "--json=") }

// flagWords is args before a "--": the words that may be flags.
func flagWords(args []string) []string {
	if i := slices.Index(args, "--"); i >= 0 {
		return args[:i]
	}
	return args
}

// dropJSON is args without the --json flags before a "--".
func dropJSON(args []string) []string {
	n := len(flagWords(args))
	return append(slices.DeleteFunc(slices.Clone(args[:n]), isJSON), args[n:]...)
}

// pluginCommand runs munsu <name> <id> [args], the command name of a plugin active for the
// task's project; unknown is cobra's error for the name, returned when no plugin
// that config.yaml enables, in any project, declares it, with each such plugin whose manifest
// does not load. --help prints the usage for a declared name, or for any name while config.yaml
// does not load, since then no refusal can be told; a seat runs none, refused before
// config is read.
func (a *app) pluginCommand(ctx context.Context, unknown error, name string, as []string) error {
	if a.getenv("MUNSU_SEAT") != "" {
		up := "lead"
		if h, err := store.Open(a.environ); err == nil {
			up = task.Env{Home: h, Task: a.getenv("MUNSU_TASK"), Seat: a.getenv("MUNSU_SEAT"), Environ: a.environ, Sys: a.sys}.Up()
		}
		return addTo(unknown, errors.New("a seat runs no plugin command; "+task.Step(up, "ask %s to run it")))
	}
	help := len(as) > 0 && (as[0] == "-h" || as[0] == "--help")
	err := a.open()
	if err != nil && !help {
		return err
	}
	if err == nil {
		if declared, unreadable := a.e.Plugins.Declares(name); !declared && len(unreadable) > 0 {
			return addTo(unknown, fmt.Errorf("%s; see the plugins with munsu plugin list", esc.Strip(strings.Join(unreadable, "; "))))
		} else if !declared {
			return unknown
		}
	}
	if help {
		fmt.Fprintf(a.out, "usage: munsu %s <id> [args]\n\nRuns %s only if a plugin enabled for the task's project declares it; munsu plugin list names the plugins' commands.\n", name, name)
		return nil
	}
	if len(as) == 0 || strings.HasPrefix(as[0], "-") {
		return fmt.Errorf("%w: munsu %s <id> [args]", errPluginUsage, name)
	}
	id, as := as[0], as[1:]
	again := fmt.Sprintf("munsu %s %s", name, id)
	t, err := task.Load(a.e, id)
	if err != nil {
		return err
	}
	tc, err := t.CommandContext(a.e)
	if err != nil {
		return fmt.Errorf("%w; run %s again", err, again)
	}
	h := hook.Command(name)
	call := plugin.Call{Hook: h, Event: h.Event(t.UUID, task.NewUUID()), Project: t.Project, Args: as, Context: tc}
	var r plugin.Result
	err = a.spin("running "+name+" on "+id, func() (err error) {
		r, err = a.e.Plugins.Command(ctx, call)
		return err
	})
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%s was interrupted, so its plugin's processes were killed and nothing more ran; run %s again", again, again)
	case err != nil && r.Plugin == "":
		return fmt.Errorf("%s; see the plugins' commands with munsu plugin list", esc.Strip(err.Error()))
	case err != nil && a.e.Config.Plugins.Pins[r.Plugin].Quarantine != "":
		return fmt.Errorf("%w; fix it, then run munsu plugin enable %s", err, r.Plugin)
	case err != nil:
		return fmt.Errorf("%w; run %s again", err, again)
	}
	var stopErr error
	var sr task.StopResult
	if r.OK && r.Then == "stop" {
		stopErr = a.spin("stopping "+id, func() (err error) {
			sr, err = task.Stop(ctx, a.e, id, task.StopOpts{By: task.ByPlugin(r.Plugin, name)})
			if a.tty {
				a.e.PrintNotices(sr.Notices)
			}
			return err
		})
	}
	stopped := r.OK && r.Then == "stop" && stopErr == nil
	notices := jsonNotices(r.Notices)
	res := map[string]any{"plugin": r.Plugin, "command": name, "task": id, "event": call.Event, "notices": notices, "stopped": stopped, "unread": append([]task.Unread{}, sr.Unread...), "stop_notices": jsonNotices(sr.Notices),
		"unpassed": append([]string{}, sr.Unpassed...), "switched": sr.Switched}
	if r.OK {
		res["ok"] = true
	} else {
		res["refuse"] = esc.Strip(r.Refuse)
	}
	seats := append(t.Layout.Seats(), slices.Collect(maps.Keys(t.Dynamic))...)
	a.emit(res, func(w io.Writer) {
		what := map[bool]string{true: ui.Good("ok"), false: ui.Bad("refused")}[r.OK]
		fmt.Fprintf(w, "%s %s %s %s\n", ui.Bold(id), name, what, ui.Dim("(plugin "+r.Plugin+")"))
		for _, n := range notices {
			// Only a writer or access none seat the task has, never the lead or a reader:
			// to is plugin text.
			if slices.Contains(seats, n.To) {
				fmt.Fprintf(w, "%s\n", ui.Dim("to "+n.To))
			}
			fmt.Fprintf(w, "%s\n", n.Text)
		}
		if stopped {
			fmt.Fprintf(w, "%s %s\n", ui.Bold(id), ui.Good("stopped"))
		}
		if sr.Switched != "" {
			fmt.Fprintln(w, ui.Dim(sr.Switched))
		}
		for _, u := range sr.Unread {
			fmt.Fprintln(w, ui.Warn(u.String()))
		}
	})
	if !r.OK {
		return fmt.Errorf("plugin %s refused %s: %s; fix what it names, then run %s again", r.Plugin, again, esc.Strip(r.Refuse), again)
	}
	return stopErr
}

// addTo puts more after the first line of cobra's unknown-command error, ahead of its
// suggestions.
func addTo(unknown, more error) error {
	head, tail, _ := strings.Cut(unknown.Error(), "\n")
	return fmt.Errorf("%s; %w%s", head, more, strings.TrimRight("\n"+tail, "\n"))
}

// jsonNotices are plugin notices as JSON gives them, never nil: their kind and to stripped as
// the host stripped their text.
func jsonNotices(ns []plugin.Notice) []plugin.Notice {
	out := []plugin.Notice{}
	for _, n := range ns {
		out = append(out, plugin.Notice{Kind: esc.Strip(n.Kind), To: esc.Strip(n.To), Text: n.Text})
	}
	return out
}
