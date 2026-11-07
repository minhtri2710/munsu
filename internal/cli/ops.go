package cli

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

func (a *app) checkCmd() *cobra.Command {
	return &cobra.Command{Use: "check", Short: "Validate every user file in ~/.munsu offline", Args: args(0, 0),
		// check reports a config.yaml that does not parse, so it skips open.
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(*cobra.Command, []string) error {
			h, err := store.Open(a.environ)
			if err != nil {
				return err
			}
			e := task.Env{Home: h, Environ: a.environ, Sys: a.sys}
			errs, warns := task.CheckFiles(e)
			if c, err := config.Load(h); err == nil {
				warns = append(warns, task.NoLeadHarness(e, c)...)
			}
			a.emit(map[string][]string{"errors": append([]string{}, errs...), "warnings": append([]string{}, warns...)}, func(w io.Writer) {
				r := a.r()
				out := []string{r.Header("check", ui.Tilde(h.Root), countBadge(ui.Failed, len(errs), strings.ToUpper(count(len(errs), "error"))), countBadge(ui.Warning, len(warns), strings.ToUpper(count(len(warns), "warning")))), ""}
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
				return fmt.Errorf("check found %s; fix %s, then run munsu check", count(len(errs), "error"), map[bool]string{true: "it", false: "them"}[len(errs) == 1])
			}
			return nil
		}}
}

func (a *app) gcCmd() *cobra.Command {
	var typed string
	var dry bool
	c := &cobra.Command{Use: "gc", Short: "Remove the state of tasks stopped longer ago than --older", Args: args(0, 0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			older, err := olderFlag(typed)
			if err != nil {
				return err
			}
			gone, err := task.GC(a.e, older, dry)
			if err != nil && len(gone) == 0 {
				return err
			}
			verb := map[bool]string{true: "would remove", false: "removed"}[dry]
			key := map[bool]string{true: "would_remove", false: "removed"}[dry]
			a.emit(map[string]any{key: append([]string{}, gone...), "dry_run": dry}, func(w io.Writer) {
				r := a.r()
				title := map[bool]string{true: "gc --dry-run", false: "gc"}[dry]
				if len(gone) == 0 {
					fmt.Fprintln(w, r.Header(title, ui.Tilde(a.e.Home.Done()))+"\n\n "+ui.Mark(ui.Unset, "no stopped task is old enough"))
					return
				}
				kv := make([][2]string, len(gone))
				for i, g := range gone {
					kv[i] = [2]string{ui.Mark(map[bool]ui.Kind{true: ui.Warning, false: ui.OK}[dry], verb), esc.Strip(g)}
				}
				out := []string{r.Header(title, ui.Tilde(a.e.Home.Done()), ui.Badge(ui.Info, strings.ToUpper(count(len(gone), "task")))), "",
					r.Panel("Tasks", ui.KV(r.W-4, kv), r.W, 0)}
				if dry {
					run := "munsu gc"
					if cmd.Flags().Changed("older") {
						run += " --older " + typed
					}
					out = append(out, r.Footer(nil, []string{run}))
				}
				fmt.Fprintln(w, strings.Join(out, "\n"))
			})
			return err
		}}
	c.Flags().StringVar(&typed, "older", "720h", "remove tasks stopped longer ago than this `duration`, a Go duration such as 720h or 90m; d and w are not units")
	c.Flags().BoolVar(&dry, "dry-run", false, "print what would be removed, remove nothing")
	return c
}

// badUnit is the first unit in the duration text s that time.ParseDuration does not know, or empty.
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

// olderFlag parses --older as typed, and quotes the typed text in each refusal.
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

// clean strips control bytes from each line and shows paths under $HOME as ~.
func clean(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = ui.Tilde(esc.Strip(s))
	}
	return out
}
