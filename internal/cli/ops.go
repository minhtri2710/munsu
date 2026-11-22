package cli

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/schedule"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

func (a *app) checkCmd() *cobra.Command {
	return &cobra.Command{Use: "check", Short: "Validate every user file in ~/.munsu offline", Args: args(0, 0), GroupID: "admin",
		Example: `munsu check
munsu check --json`,
		// check reports a config.yaml that does not parse, so its open reads none.
		Annotations: opens(openHome),
		RunE: func(*cobra.Command, []string) error {
			errs, warns := task.CheckFiles(a.e)
			names, err := formula.List(a.e.Home)
			if err != nil {
				errs = append(errs, err.Error())
			}
			for _, name := range names {
				if _, err := formula.Load(a.e.Home, name); err != nil {
					errs = append(errs, err.Error())
				}
			}
			if names, err := schedule.Names(a.e.Home); err != nil {
				errs = append(errs, err.Error())
			} else {
				for _, name := range names {
					if s, err := schedule.Load(a.e.Home, name); err != nil {
						errs = append(errs, name+": "+err.Error())
					} else if c, err := config.Load(a.e.Home); err == nil {
						if err := c.HasProject(s.Project); err != nil {
							errs = append(errs, name+": "+err.Error())
						}
					}
				}
			}
			if c, err := config.Load(a.e.Home); err == nil {
				warns = append(warns, task.NoLeadHarness(a.e, c)...)
				for _, r := range task.GoneProjects(c) {
					warns = append(warns, a.e.Home.Config()+": "+r.Why+"; "+r.Step+", then run munsu check")
				}
			}
			a.emit(map[string][]string{"errors": append([]string{}, errs...), "warnings": append([]string{}, warns...)}, func(w io.Writer) {
				r := a.r()
				out := []string{r.Header("check", ui.Tilde(a.e.Home.Root), countBadge(ui.Failed, len(errs), strings.ToUpper(task.Count(len(errs), "error"))), countBadge(ui.Warning, len(warns), strings.ToUpper(task.Count(len(warns), "warning")))), ""}
				var steps []string
				if len(errs) > 0 {
					out = append(out, r.Panel("Errors", ui.List(ui.Failed, r.W-6, clean(errs)...), r.W, 0, ui.Failed))
					steps = append(steps, "fix the errors, then run munsu check")
				} else {
					out = append(out, " "+ui.Mark(ui.OK, "no errors"))
				}
				if len(warns)+len(steps) > 0 {
					out = append(out, r.Footer(clean(warns), steps))
				}
				fmt.Fprintln(w, strings.Join(out, "\n"))
			})
			if len(errs) > 0 {
				return fmt.Errorf("check found %s; fix %s, then run munsu check", task.Count(len(errs), "error"), task.Plural(len(errs), "it", "them"))
			}
			return nil
		}}
}

const gcOlder = "720h"

func (a *app) gcCmd() *cobra.Command {
	var typed string
	var dry bool
	c := &cobra.Command{Use: "gc", Short: "Remove the state of tasks stopped longer ago than --older", Long: "Remove the state of tasks stopped longer ago than --older. That state includes the lead's mail the lead never acked, which goes with it:\neach task is listed with its count of unacked lead mails (a stopped task's record keeps them in tasks/.done/<id>.<secs>/seats/lead/inbox/), so run --dry-run first. A task whose stop apply is pending is listed as skipped, with the munsu stop that runs it.\n\ngc renames a record to <record>.gc before it deletes it. A delete that fails leaves that dir, lists the record with the dir it left (\"left\" in --json), and exits 1; the next gc finishes it. A leftover whose task.yaml is gone has an unknown count of unacked lead mails, null in --json.", Args: args(0, 0), GroupID: "admin",
		Example: `munsu gc --dry-run
munsu gc --older 168h`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			older, err := olderFlag(typed)
			if err != nil {
				return err
			}
			gone, skipped, err := task.GC(a.e, older, dry)
			if err != nil && len(gone) == 0 {
				return err
			}
			verb := map[bool]string{true: "would remove", false: "removed"}[dry]
			key := map[bool]string{true: "would_remove", false: "removed"}[dry]
			a.emit(map[string]any{key: append([]task.Removed{}, gone...), "skipped": append([]task.Skipped{}, skipped...), "dry_run": dry}, func(w io.Writer) {
				r := a.r()
				title := map[bool]string{true: "gc --dry-run", false: "gc"}[dry]
				out := []string{r.Header(title, ui.Tilde(a.e.Home.Done()), ui.Badge(ui.Info, strings.ToUpper(task.Count(len(gone), "task")))), ""}
				var steps []string
				ids, sids := taskIDs(gone, func(g task.Removed) string { return g.Task }), taskIDs(skipped, func(s task.Skipped) string { return s.Task })
				if len(gone) == 0 {
					out = append(out, " "+ui.Mark(ui.Unset, "no stopped task is old enough"))
				} else {
					kv := make([][2]string, len(gone))
					for i, g := range gone {
						mark, v, tail := map[bool]ui.Kind{true: ui.Warning, false: ui.OK}[dry], verb, map[bool]string{true: "would be removed", false: "removed"}[dry]
						if g.Left != "" {
							mark, v, tail = ui.Warning, "not deleted", ""
						}
						kv[i] = [2]string{ui.Mark(mark, v), esc.Strip(label(g.Task, g.At, g.Note, ids)) + mail(g.Unacked, tail) + leftOn(g.Left)}
					}
					out = append(out, r.Panel("Tasks", ui.KV(r.W-4, kv), r.W, 0))
				}
				if len(skipped) > 0 {
					kv := make([][2]string, len(skipped))
					for i, s := range skipped {
						kv[i] = [2]string{ui.Mark(ui.Warning, "skipped"), esc.Strip(label(s.Task, s.At, "", sids)) + " · " + esc.Strip(s.Why)}
						steps = append(steps, s.Next+" to run it, then munsu gc")
					}
					out = append(out, r.Panel("Skipped", ui.KV(r.W-4, kv), r.W, 0, ui.Warning))
				}
				if dry && len(gone) > 0 {
					run := "munsu gc"
					if cmd.Flags().Changed("older") {
						run += " --older " + typed
					}
					steps = append([]string{run}, steps...)
				}
				if len(steps) > 0 {
					out = append(out, r.Footer(nil, steps))
				}
				fmt.Fprintln(w, strings.Join(out, "\n"))
			})
			return err
		}}
	c.Flags().StringVar(&typed, "older", gcOlder, "remove tasks stopped longer ago than this `duration`, a Go duration such as 720h or 90m; d and w are not units")
	c.Flags().BoolVar(&dry, "dry-run", false, "print what would be removed, remove nothing")
	return c
}

func taskIDs[T any](rs []T, id func(T) string) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = id(r)
	}
	return out
}

// label is id for a text view, with its stop time where another of ids is the same task, and its
// note in parentheses.
func label(id, at, note string, ids []string) string {
	n := 0
	for _, o := range ids {
		if o == id {
			n++
		}
	}
	if n > 1 {
		id += " stopped " + at
	}
	if note != "" {
		id += " (" + note + ")"
	}
	return id
}

// mail says how many unacked lead mails a task held and, unless gone is "", what happened to them.
func mail(n *int, gone string) string {
	if n == nil {
		return " · unacked lead mail unknown"
	}
	if *n == 0 {
		return ""
	}
	if gone == "" {
		return fmt.Sprintf(" · %s never acked", task.Count(*n, "lead mail"))
	}
	return fmt.Sprintf(" · %s never acked, %s too", task.Count(*n, "lead mail"), gone)
}

// leftOn says a record's delete failed and its dir is still on disk.
func leftOn(dir string) string {
	if dir == "" {
		return ""
	}
	return " · its delete failed; " + esc.Strip(ui.Tilde(dir)) + " is still on disk"
}

func badUnit(s string) string {
	s = strings.TrimLeft(s, "+-")
	for s != "" {
		num := len(s)
		if s = strings.TrimLeft(s, "0123456789."); len(s) == num {
			return ""
		}
		i := strings.IndexAny(s, "0123456789.")
		if i < 0 {
			i = len(s)
		}
		if u := s[:i]; u != "" && !slices.Contains([]string{"ns", "us", "µs", "μs", "ms", "s", "m", "h"}, u) {
			return u
		}
		s = s[i:]
	}
	return ""
}

func olderFlag(typed string) (time.Duration, error) {
	d, err := time.ParseDuration(typed)
	switch u := badUnit(typed); {
	case err != nil && u != "":
		return 0, fmt.Errorf("--older %q: unknown unit %s; give hours, e.g. 720h", typed, u)
	case err != nil:
		return 0, fmt.Errorf("--older %q is not a duration; give hours, e.g. 720h", typed)
	case d < 0:
		return 0, fmt.Errorf("--older %q is negative; pass a duration such as 720h", typed)
	}
	return d, nil
}

func clean(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = ui.Tilde(esc.Strip(s))
	}
	return out
}
