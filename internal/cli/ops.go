package cli

import (
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/schedule"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

func (a *app) checkCmd() *cobra.Command {
	var taskID, sha string
	c := &cobra.Command{Use: "check", Short: "Validate every user file in ~/.munsu offline, or run a task's required checks", Args: args(0, 0), GroupID: "admin",
		Example: `munsu check
munsu check --json
munsu check --task fix.login
munsu check --task fix.login --sha <sha>`,
		// check reports a config.yaml that does not parse, so its open reads none.
		Annotations: opens(openHome),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if sha != "" && taskID == "" {
				return &refusal.Refusal{
					Why:  "--sha requires --task",
					Step: "pass --task <id> along with --sha <sha>",
				}
			}
			if taskID != "" {
				if a.e.Seat != "" {
					return &refusal.Refusal{
						Why:  fmt.Sprintf("only the lead runs required checks, and %s/%s is a seat", a.e.Task, a.e.Seat),
						Step: "hand in your commit with munsu done, or ask the lead to run checks",
					}
				}
				cfg, err := config.Load(a.e.Home)
				if err != nil {
					return fmt.Errorf("%w; %s", err, configFix(err))
				}
				e := a.e
				e.Config = cfg
				e.Plugins = plugin.Open(a.e.Home, cfg, a.environ, a.runner)
				rec, err := task.RunChecks(cmd.Context(), e, taskID, sha)
				if err != nil {
					return err
				}
				a.emit(rec, func(w io.Writer) {
					badge := ui.Badge(ui.OK, "PASSED")
					if !rec.Passed {
						badge = ui.Badge(ui.Failed, "FAILED")
					}
					r := a.r()
					out := []string{r.Header("check "+taskID, rec.Sha, badge), ""}
					if len(rec.Results) == 0 {
						out = append(out, " "+ui.Mark(ui.OK, "no required checks configured"))
					} else {
						kv := make([][2]string, len(rec.Results))
						for i, cr := range rec.Results {
							mark := ui.Mark(ui.OK, "pass")
							if !cr.OK {
								mark = ui.Mark(ui.Failed, fmt.Sprintf("exit %d", cr.ExitCode))
							}
							kv[i] = [2]string{esc.Strip(cr.Name), mark}
						}
						out = append(out, r.Panel("Required checks", ui.KV(r.W-4, kv), r.W, 0))
					}
					fmt.Fprintln(w, strings.Join(out, "\n"))
				})
				if !rec.Passed {
					return fmt.Errorf("required checks failed for %s at %s", taskID, rec.Sha)
				}
				a.next("munsu review " + taskID)
				return nil
			}
			errs, warns := task.CheckFiles(a.e)
			names, err := formula.List(a.e.Home)
			if err != nil {
				errs = append(errs, err.Error())
			}
			// CheckFiles has named a config.yaml that does not load.
			c, cerr := config.Load(a.e.Home)
			for _, name := range names {
				d, err := formula.Load(a.e.Home, name)
				if err != nil {
					errs = append(errs, err.Error())
					continue
				}
				if cerr != nil {
					continue
				}
				for _, s := range d.Steps {
					if _, ok := c.Profiles[s.Profile]; s.Profile != "" && !ok {
						errs = append(errs, fmt.Sprintf("%s: step %s: %v", a.e.Home.Formulas(name+".yaml"), s.ID, task.NoProfile(s.Profile)))
					}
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
			a.next("munsu doctor")
			return nil
		}}
	c.Flags().StringVar(&taskID, "task", "", "run configured required_checks for this task id")
	c.Flags().StringVar(&sha, "sha", "", "with --task, commit sha to check (default: latest round or hand-in sha)")
	return c
}

func (a *app) deliveryCmd() *cobra.Command {
	var pluginName string
	retry := &cobra.Command{
		Use:   "retry <id>",
		Short: "Retry a delivery plugin for a task's latest passed commit",
		Long:  "Retry a delivery plugin for the latest passed commit of task <id>.",
		Args:  args(1, 1),
		Example: `munsu delivery retry fix.login
munsu delivery retry fix.login --plugin git-delivery`,
		RunE: func(cmd *cobra.Command, as []string) error {
			if a.e.Seat != "" {
				return &refusal.Refusal{
					Why:  fmt.Sprintf("only the lead retries delivery, and %s/%s is a seat", a.e.Task, a.e.Seat),
					Step: "ask the lead to retry delivery",
				}
			}
			id := as[0]
			pname := pluginName
			if pname == "" {
				var t *task.Task
				var err error
				if t, err = task.Load(a.e, id); err != nil {
					if recs, rerr := task.Records(a.e, id); rerr == nil && len(recs) > 0 {
						t, err = task.LoadRecord(a.e, filepath.Base(recs[0].Dir))
					}
				}
				if err != nil {
					return err
				}
				var active []string
				if a.e.Plugins != nil {
					for _, n := range a.e.Plugins.ActiveForHook(t.Project, hook.Delivery) {
						if slices.Contains(t.Plugins, n) {
							active = append(active, n)
						}
					}
				}
				switch len(active) {
				case 0:
					return &refusal.Refusal{
						Why:  fmt.Sprintf("task %s has no active delivery plugin", id),
						Step: "enable a delivery plugin such as git-delivery or github-delivery, or pass --plugin <name>",
					}
				case 1:
					pname = active[0]
				default:
					return &refusal.Refusal{
						Why:  fmt.Sprintf("task %s has several active delivery plugins (%s)", id, strings.Join(active, ", ")),
						Step: "pass --plugin <name> to choose which delivery plugin to retry",
					}
				}
			}
			res, err := task.RetryDelivery(cmd.Context(), a.e, id, pname)
			if err != nil && res.Task == "" {
				return err
			}
			a.emit(res, func(w io.Writer) {
				state := ui.Good("retried")
				if res.Complete {
					state = ui.Good("complete")
				} else if res.Uncertain {
					state = ui.Bad("uncertain")
				}
				fmt.Fprintf(w, "%s %s %s %s\n", ui.Bold(res.Task), ui.Dim(res.Plugin), state, ui.Dim(res.SHA))
				if res.Status != "" {
					fmt.Fprintln(w, "  "+esc.Strip(res.Status))
				}
			})
			return err
		},
	}
	retry.Flags().StringVar(&pluginName, "plugin", "", "delivery plugin name (default: the task's sole active delivery plugin)")
	c := &cobra.Command{
		Use:     "delivery",
		Short:   "Manage delivery attempts for reviewed commits",
		Example: "munsu delivery retry fix.login\nmunsu delivery retry fix.login --plugin git-delivery",
		GroupID: "review",
	}
	c.AddCommand(retry)
	return c
}

const gcOlder = "720h"

func (a *app) gcCmd() *cobra.Command {
	var typed string
	var dry bool
	c := &cobra.Command{Use: "gc", Short: "Remove the state of tasks stopped longer ago than --older", Long: "Remove the state of tasks stopped longer ago than --older. That state includes the lead's mail the lead never acked, which goes with it:\neach task is listed with its count of unacked lead mails (munsu ls names each stopped task that holds some, with the munsu inbox <id> --uuid U that reads and acks them), so run --dry-run first. A task whose stop apply is pending is listed as skipped, with the munsu stop that runs it.\n\ngc renames a record to <record>.gc before it deletes it. A delete that fails leaves that dir, lists the record with the dir it left (\"left\" in --json), and exits 1; the next gc finishes it. A leftover whose task.yaml is gone has an unknown count of unacked lead mails, null in --json.\n\nA tasks/.done with no index, which no command reads, is first moved aside to tasks/.done.unindexed, or .done.unindexed.<n> when that is taken (\"set_aside\" in --json); the next stop starts a new one. --dry-run moves nothing.\n\nA formula run that ended as long ago goes with its branch, its plan and its mail once your base branch holds its result or you deleted its branch. Any other is listed as kept (\"runs\" in --json, with \"why\" and \"next\"): one that awaits your approval, one with a task live or queued, or one whose branch holds what the base branch does not, as after a squash merge: delete that branch once you need it no more. The records of a run's tasks stay as long as the run does.", Args: args(0, 0), GroupID: "admin",
		Example: `munsu gc --dry-run
munsu gc --older 168h`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := a.leadOnly("run munsu gc"); err != nil {
				return err
			}
			older, err := olderFlag(typed)
			if err != nil {
				return err
			}
			aside := ""
			if !dry {
				if aside, err = task.SetAsideDone(a.e); err != nil {
					return err
				}
			}
			// First, as a run reads how it ended from its tasks' records.
			runs, err := formula.GC(cmd.Context(), a.e, older, dry)
			if err != nil {
				return err
			}
			var going []string
			for _, c := range runs {
				if c.Why == "" {
					going = append(going, c.Run)
				}
			}
			gone, skipped, err := task.GC(a.e, older, dry, going...)
			if err != nil && len(gone) == 0 && len(runs) == 0 {
				return err
			}
			verb := map[bool]string{true: "would remove", false: "removed"}[dry]
			key := map[bool]string{true: "would_remove", false: "removed"}[dry]
			res := map[string]any{key: append([]task.Removed{}, gone...), "skipped": append([]task.Skipped{}, skipped...), "runs": append([]formula.Collected{}, runs...), "dry_run": dry}
			if aside != "" {
				res["set_aside"] = aside
			}
			a.emit(res, func(w io.Writer) {
				r := a.r()
				title := map[bool]string{true: "gc --dry-run", false: "gc"}[dry]
				out := []string{r.Header(title, ui.Tilde(a.e.Home.Done()), ui.Badge(ui.Info, strings.ToUpper(task.Count(len(gone), "task")))), ""}
				if aside != "" {
					out = append(out, " "+ui.Mark(ui.Warning, "moved aside")+" "+esc.Strip(a.e.Home.Done())+" had no index; it is now "+esc.Strip(aside), "")
				}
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
				if len(runs) > 0 {
					kv := make([][2]string, len(runs))
					for i, c := range runs {
						if c.Why != "" {
							kv[i] = [2]string{ui.Mark(ui.Warning, "kept"), c.Run + " · " + esc.Strip(c.Why)}
							steps = append(steps, esc.Strip(c.Next))
							continue
						}
						kv[i] = [2]string{ui.Mark(map[bool]ui.Kind{true: ui.Warning, false: ui.OK}[dry], verb), c.Run + lost(c.Lost) + mail(&c.Unacked, map[bool]string{true: "would be removed", false: "removed"}[dry])}
					}
					out = append(out, r.Panel("Formula runs", ui.KV(r.W-4, kv), r.W, 0))
				}
				if dry && (len(gone) > 0 || len(going) > 0) {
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

// lost names the head that no branch may hold once its formula run is removed.
func lost(sha string) string {
	if sha == "" {
		return ""
	}
	return " · its result " + sha + " is not in your base branch, and its branch is gone"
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
