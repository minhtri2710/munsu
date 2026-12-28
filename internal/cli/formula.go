package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/plan"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

func (a *app) formulaCmd() *cobra.Command {
	var opts formula.RunOptions
	var vars []string
	run := &cobra.Command{Use: "run <name>", Short: "Instantiate a formula for the watcher to run",
		Long: `Instantiate the formula <name>, as munsu formula list names it, for the watcher to run; it prints the run's id.
The run keeps the steps as they were rendered: a later edit of the formula changes no run.

A task step (kind task, the default) runs its brief as a queued task, done once munsu stop
ended it and its stop applied. A check, review or approval step gates the hand-in of the task
step its of names, and ends pass or fail (approval: approved or rejected). Gates observe by
default. Set trigger: true to run missing configured checks or open an on-demand review once
per hand-in. A review requires green checks. If interrupted, inspect the task and reconcile
with munsu check or munsu review; the watcher never repeats an uncertain launch.
A step with when
{step, outcome} runs only on that outcome of a gate it needs and is skipped otherwise; a step
whose needs were skipped is skipped too, and join: any runs it once one need ran and the rest
were skipped. A failed or blocked need blocks every step after it.`, Args: args(1, 1),
		Example: `munsu formula run release --project app --var version=1.2.0`,
		RunE: func(_ *cobra.Command, as []string) error {
			if a.e.Seat != "" {
				return errors.New("munsu formula run runs outside a seat; " + task.Step(a.e.Up(), "ask %s"))
			}
			if a.prompt {
				opts.Pick = a.pick
			}
			r, err := formula.Instantiate(a.e, as[0], vars, opts)
			if err != nil {
				return err
			}
			if r.Lead == "" {
				a.warn(noRing)
			}
			a.queued("the formula run waits")
			a.emitFormula(r)
			return nil
		}}
	run.Flags().StringVar(&opts.Project, "project", "", "project to run every step in")
	run.Flags().StringVar(&opts.Harness, "harness", "", "harness for roles with no harness set")
	run.Flags().StringArrayVar(&vars, "var", nil, "set a formula variable (name=value, repeatable)")
	run.Flags().StringVar(&opts.Digest, "digest", "", "run only if the formula still has this digest, as munsu formula show printed it")
	var attempt, profile string
	retry := &cobra.Command{Use: "retry <run-id> <step>", Short: "Start a new attempt of a failed task step",
		Long: `Start a new attempt of the task step <step> of the run <run-id>, once its current attempt
failed for good (its launch failed, or it stopped other than with munsu stop) or was cancelled.
A step held on a failed seat or at its max_rounds still has its task: with --attempt, munsu
stops that task, keeps its branch, which munsu formula status names, and starts the new attempt.
Any other attempt that may still act, or whose end cannot be read, is refused. A step's retry:
N lets the watcher do this itself up to N times, but never for a cancel or a discard. --profile
runs the write roles of the new attempt and of every later one as another profile of config.yaml,
which needs a live pass; the formula or plan file stays as it is.`,
		Args: args(2, 2), Example: `munsu formula retry 838a01ea-7517-4c05-a4f8-c92aba805da1 build`,
		RunE: func(_ *cobra.Command, as []string) error {
			if a.e.Seat != "" {
				return errors.New("munsu formula retry runs outside a seat; " + task.Step(a.e.Up(), "ask %s"))
			}
			r, err := formula.Retry(a.e, as[0], as[1], attempt, profile)
			if err != nil {
				return err
			}
			a.queued("the new attempt waits")
			a.emitFormula(r)
			return nil
		}}
	retry.Flags().StringVar(&attempt, "attempt", "", "retry only while this is the step's attempt, as munsu formula status named it")
	retry.Flags().StringVar(&profile, "profile", "", "run the step as this profile of config.yaml from the new attempt on")
	decide := func(approve bool) *cobra.Command {
		var ask formula.Ask
		verb := map[bool]string{true: "approve", false: "reject"}[approve]
		c := &cobra.Command{Use: verb + " <run-id> <step> --task T --sha SHA --revision N", Short: "Request to " + verb + " the hand-in an approval step awaits",
			Long: `Request to ` + verb + ` the hand-in the approval step <step> of the run <run-id> awaits. The request is
bound to what munsu formula status showed: --task is the attempt, --sha its hand-in and --revision
the step's count of decisions. It decides nothing yet: munsu records it with an id and an expiry it
sets, and munsu formula confirm with that id applies it. A new hand-in, a new attempt (a retry on the
same sha included), another decision or a newer request since refuses the confirmation, as does its
expiry, which bounds only the confirmation: a decision confirmed in time stands. Only the lead
decides; a seat never does.`,
			Args: args(2, 2), Example: "munsu formula " + verb + " 838a01ea-7517-4c05-a4f8-c92aba805da1 go --task TASK --sha SHA --revision 0",
			RunE: func(_ *cobra.Command, as []string) error {
				ask.Run, ask.Step, ask.Approve = as[0], as[1], approve
				p, err := formula.Request(a.e, ask, time.Now)
				if err != nil {
					return err
				}
				a.emit(p, func(w io.Writer) {
					fmt.Fprintf(w, "Requested: %s %s on %s at %s, revision %d, until %s\n", ask.Step, p.Outcome, p.Task, p.Sha, p.Revision, ui.Time(p.Expires))
					fmt.Fprintf(w, "Confirm with: munsu formula confirm %s %s --request %s\n", ask.Run, ask.Step, p.ID)
				})
				return nil
			}}
		c.Flags().StringVar(&ask.Task, "task", "", "the attempt's task the step awaits (required)")
		c.Flags().StringVar(&ask.Sha, "sha", "", "the hand-in sha the step awaits (required)")
		c.Flags().IntVar(&ask.Revision, "revision", 0, "the step's revision munsu formula status showed (required)")
		for _, f := range []string{"task", "sha", "revision"} {
			_ = c.MarkFlagRequired(f)
		}
		return c
	}
	var request string
	confirm := &cobra.Command{Use: "confirm <run-id> <step> --request ID", Short: "Apply the decision munsu formula approve or reject requested",
		Long: `Apply the pending decision --request, which munsu formula approve or reject printed, to the approval
step <step> of the run <run-id>. It applies once, before its expiry, while the step still awaits that
attempt, hand-in and revision; otherwise it is refused and nothing changes, and a new request starts
over. Only the lead decides; a seat never does.`,
		Args: args(2, 2), Example: "munsu formula confirm 838a01ea-7517-4c05-a4f8-c92aba805da1 go --request 5e0c2f6a-1b7d-4e43-9a51-0d6f3c2b9e10",
		RunE: func(_ *cobra.Command, as []string) error {
			r, err := formula.Confirm(a.e, as[0], as[1], request, time.Now)
			if err != nil {
				return err
			}
			a.emitFormula(r)
			return nil
		}}
	confirm.Flags().StringVar(&request, "request", "", "the request id munsu formula approve or reject printed (required)")
	_ = confirm.MarkFlagRequired("request")
	var sha string
	accept := &cobra.Command{Use: "accept <run-id> --sha SHA", Short: "Approve the result of a run",
		Long: `Approve --sha, the result of the run <run-id>, once munsu formula status shows the run awaiting: every
step settled well and --sha is the head of the run's branch. It prints the command that merges the
result into the project's branch, which munsu never runs. A moved branch or another sha is refused.
Only the lead approves, on the Human's yes; a seat never does.`,
		Args: args(1, 1), Example: "munsu formula accept 838a01ea-7517-4c05-a4f8-c92aba805da1 --sha SHA",
		RunE: func(c *cobra.Command, as []string) error {
			if _, err := formula.ApproveRun(c.Context(), a.e, as[0], sha); err != nil {
				return err
			}
			return a.formulaReport(c.Context(), as[0])
		}}
	accept.Flags().StringVar(&sha, "sha", "", "the run's head munsu formula status showed (required)")
	_ = accept.MarkFlagRequired("sha")
	c := group("formula", "Define and run dependency workflows", `munsu formula list
munsu formula run release --project app --var version=1.2.0
munsu formula status 838a01ea-7517-4c05-a4f8-c92aba805da1
munsu formula approve 838a01ea-7517-4c05-a4f8-c92aba805da1 go --task TASK --sha SHA --revision 0
munsu formula confirm 838a01ea-7517-4c05-a4f8-c92aba805da1 go --request ID
munsu formula retry 838a01ea-7517-4c05-a4f8-c92aba805da1 build`, run, retry, decide(true), decide(false), confirm, accept,
		&cobra.Command{Use: "list", Short: "List formulas", Args: args(0, 0), Annotations: opens(openHome),
			Example: `munsu formula list`,
			RunE: func(*cobra.Command, []string) error {
				names, err := formula.List(a.e.Home)
				if err != nil {
					return err
				}
				// A plan is listed with its project and goal, which tell it from a formula to reuse.
				type listed struct {
					Name  string        `json:"name"`
					Plan  *formula.Plan `json:"plan,omitempty"`
					Error string        `json:"error,omitempty"`
				}
				list := []listed{}
				for _, name := range names {
					l := listed{Name: name}
					if d, err := formula.Load(a.e.Home, name); err != nil {
						l.Error = esc.OneLine(err.Error())
					} else {
						l.Plan = d.Plan
					}
					list = append(list, l)
				}
				a.emit(list, func(w io.Writer) {
					if len(list) == 0 {
						fmt.Fprintln(w, "No formulas in", a.e.Home.Formulas())
					}
					for _, l := range list {
						if l.Error != "" {
							l.Name += "  does not load: " + l.Error
						} else if l.Plan != nil {
							l.Name += fmt.Sprintf("  plan for %s: %s", esc.OneLine(l.Plan.Project), esc.Ends(esc.OneLine(l.Plan.Goal), 80, 0))
						}
						fmt.Fprintln(w, l.Name)
					}
				})
				return nil
			}},
		&cobra.Command{Use: "show <name>", Short: "Validate and show a formula definition", Long: "Validate and show the formula definition <name>.", Args: args(1, 1), Annotations: opens(openHome),
			Example: `munsu formula show release`,
			RunE: func(_ *cobra.Command, as []string) error {
				d, err := formula.Load(a.e.Home, as[0])
				if err != nil {
					return err
				}
				b, err := yaml.Marshal(d)
				if err != nil {
					return err
				}
				shown := struct {
					formula.Definition
					Digest string `json:"digest"`
				}{d, d.Digest}
				a.emit(shown, func(w io.Writer) { fmt.Fprintf(w, "%sdigest: %s\n", esc.Strip(string(b)), d.Digest) })
				return nil
			}},
		&cobra.Command{Use: "status [<run-id>]", Short: "List recent runs, or show the steps and states of one", Long: "List the " + strconv.Itoa(runsShown) + " runs that changed last, newest first, or with <run-id> show the steps and states of one run.", Args: args(0, 1), Annotations: opens(openWarn),
			Example: "munsu formula status\nmunsu formula status 838a01ea-7517-4c05-a4f8-c92aba805da1",
			RunE: func(c *cobra.Command, as []string) error {
				if len(as) == 0 {
					return a.formulaRuns()
				}
				return a.formulaReport(c.Context(), as[0])
			}})
	c.GroupID = "task"
	return c
}

func (a *app) planCmd() *cobra.Command {
	var r plan.Request
	var file string
	c := &cobra.Command{Use: "plan -m GOAL --file PATH", Short: "Propose steps as a plan to read, approve and run once", GroupID: "task",
		Long: `Write the steps in --file as a plan for GOAL: a formula file named plan-<id> that munsu formula show
prints with its digest and munsu formula run <plan> --project P --digest D runs, once. The file holds
only steps: [{id, needs, brief, layout, profile}]; each step is a task, needs name the steps it waits
for, and steps with no path between them run side by side, each in a tree of its own. A layout is
written by name, the project's default when left out; profile names one of config.yaml's profiles.
Anything else in the file is refused, never dropped. --name with --digest revises that plan as it
was read, until it has its run. Only the lead plans; a seat is refused.`, Args: args(0, 0),
		Example: `munsu plan --project app -m "add rate limits" --file steps.yaml
munsu plan --project app -m "add rate limits" --file - --name plan-1a2b3c4d --digest D`,
		RunE: func(*cobra.Command, []string) error {
			if a.e.Seat != "" {
				return errors.New("munsu plan runs outside a seat; " + task.Step(a.e.Up(), "ask %s"))
			}
			text, err := a.fileText(file, plan.MaxText)
			if err != nil {
				return err
			}
			if _, ok := a.e.Config.Projects[r.Project]; !ok {
				return &refusal.Refusal{Why: fmt.Sprintf("no project %q in config.yaml", r.Project), Step: "pass --project with a project munsu init recorded"}
			}
			r.ID, r.Text = task.NewUUID(), text
			d, err := plan.Write(a.e, r)
			if err != nil {
				return err
			}
			next := fmt.Sprintf("munsu formula run %s --project %s --digest %s", d.Name, task.ShellArg(r.Project), d.Digest)
			a.emit(map[string]string{"name": d.Name, "digest": d.Digest, "run": next}, func(w io.Writer) {
				fmt.Fprintf(w, "%s digest %s\nRead it with munsu formula show %s; run it with %s\n", d.Name, d.Digest, d.Name, next)
			})
			return nil
		}}
	c.Flags().StringVar(&r.Project, "project", "", "project the plan is for (required)")
	c.Flags().StringVarP(&r.Goal, "message", "m", "", "the goal the steps reach (required)")
	c.Flags().StringVar(&file, "file", "", "read the steps from PATH, - for stdin (required)")
	c.Flags().StringVar(&r.Name, "name", "", "revise this plan")
	c.Flags().StringVar(&r.Digest, "digest", "", "the digest the plan to revise was read at")
	_ = c.MarkFlagRequired("message")
	_ = c.MarkFlagRequired("file")
	c.MarkFlagsRequiredTogether("name", "digest")
	return c
}

// fileText is what file holds, - for stdin, and one byte of what is over limit.
func (a *app) fileText(file string, limit int64) ([]byte, error) {
	in := io.Reader(a.in)
	if file != "-" {
		f, err := os.Open(file)
		if err != nil {
			return nil, fmt.Errorf("--file %s: %w; pass a readable file, or - for stdin", file, errors.Unwrap(err))
		}
		defer f.Close()
		in = f
	}
	return io.ReadAll(io.LimitReader(in, limit+1))
}

func (a *app) diagramCmd() *cobra.Command {
	var file string
	c := &cobra.Command{Use: "diagram <name>", Short: "Draw a diagram on the canvas of this chat, or print it", GroupID: "task",
		Long: `Draw the boxes and arrows in --file as the diagram <name>, which the Human sees on the canvas of this
chat, read from top to bottom. The file holds only boxes: [{id, text}] and arrows: [{from, to, text}], each text in quotes.
The same name draws over the old one and marks what is new. Without --file it prints the drawing as it
is, to change and send again. It is a picture: nothing runs or is approved by it. It works only in a
chat of munsu serve.`, Args: args(1, 1),
		Example: "munsu diagram login-flow --file login.yaml\nmunsu diagram login-flow",
		RunE: func(_ *cobra.Command, as []string) error {
			if file == "" {
				d, err := plan.Drawn(a.e, as[0])
				if err != nil {
					return err
				}
				b, err := yaml.Marshal(d.Drawing)
				if err != nil {
					return err
				}
				a.emit(d.Drawing, func(w io.Writer) { fmt.Fprint(w, string(b)) })
				return nil
			}
			text, err := a.fileText(file, plan.MaxDrawing)
			if err != nil {
				return err
			}
			d, err := plan.Draw(a.e, as[0], text)
			if err != nil {
				return err
			}
			a.emit(map[string]any{"name": d.Name, "boxes": len(d.Boxes), "arrows": len(d.Arrows)}, func(w io.Writer) {
				fmt.Fprintf(w, "%s is on the canvas of this chat: %d boxes, %d arrows\n", d.Name, len(d.Boxes), len(d.Arrows))
			})
			return nil
		}}
	c.Flags().StringVar(&file, "file", "", "draw what PATH holds, - for stdin")
	return c
}

// runsShown is how many runs a bare formula status lists.
const runsShown = 20

func (a *app) formulaRuns() error {
	runs, total, err := formula.Runs(a.e, runsShown)
	if err != nil {
		return err
	}
	type listed struct {
		ID      string        `json:"id"`
		Formula string        `json:"formula,omitempty"`
		Project string        `json:"project,omitempty"`
		State   formula.State `json:"state,omitempty"`
		Error   string        `json:"error,omitempty"`
	}
	out := struct {
		Runs  []listed `json:"runs"`
		Total int      `json:"total"`
	}{[]listed{}, total}
	for _, l := range runs {
		v := listed{ID: l.ID}
		if l.Err != nil {
			v.Error = l.Err.Error()
		} else {
			v.Formula, v.Project, v.State = l.Run.Formula, l.Run.Project, l.Run.State()
		}
		out.Runs = append(out.Runs, v)
	}
	a.emit(out, func(w io.Writer) {
		if total == 0 {
			fmt.Fprintln(w, "No formula runs; munsu formula run <name> starts one")
		}
		for _, v := range out.Runs {
			if v.Error != "" {
				fmt.Fprintf(w, "%s cannot be read: %s\n", v.ID, esc.OneLine(v.Error))
				continue
			}
			fmt.Fprintf(w, "%s %s (%s): %s\n", v.ID, v.Formula, esc.OneLine(v.Project), v.State)
		}
		if n := total - len(runs); n > 0 {
			fmt.Fprintf(w, "%d older not listed\n", n)
		}
	})
	return nil
}

func (a *app) emitFormula(r *formula.Run) {
	a.emit(struct {
		*formula.Run
		State formula.State `json:"state"`
	}{r, r.State()}, func(w io.Writer) { formulaText(w, r) })
}

// formulaReport prints run id with how its result is approved and merged.
func (a *app) formulaReport(ctx context.Context, id string) error {
	r, err := formula.Report(ctx, a.e, id)
	if err != nil {
		return err
	}
	a.emit(r, func(w io.Writer) {
		formulaText(w, r.Run)
		mergeText(w, r)
	})
	return nil
}

func mergeText(w io.Writer, r *formula.RunReport) {
	if r.Merge == nil {
		return
	}
	fmt.Fprintf(w, "result %s\n", r.Head)
	for _, n := range r.Merge.Notes {
		fmt.Fprintln(w, "note:", esc.OneLine(n))
	}
	if r.State == formula.StateAwaiting {
		fmt.Fprintf(w, "approve it with: munsu formula accept %s --sha %s\n", r.ID, r.Head)
	}
	if r.Merge.Command != "" {
		fmt.Fprintf(w, "merge it with: %s\n%s\n", esc.OneLine(r.Merge.Command), esc.OneLine(r.Merge.After))
	}
}

// formulaText prints r's steps and states, a line each.
func formulaText(w io.Writer, r *formula.Run) {
	fmt.Fprintf(w, "%s %s (%s): %s\n", r.ID, r.Formula, esc.OneLine(r.Project), r.State())
	for _, s := range r.Steps {
		fmt.Fprintf(w, "%s %s", s.ID, s.State)
		if s.Outcome != "" {
			fmt.Fprintf(w, " %s", s.Outcome)
		}
		if s.Task != "" {
			fmt.Fprintf(w, " (%s", s.Task)
			if a := len(s.Attempts); a > 1 && (s.Kind == "" || s.Kind == formula.KindTask) {
				fmt.Fprintf(w, ", attempt %d", a)
			}
			fmt.Fprint(w, ")")
		}
		if s.Kind != "" && s.Kind != formula.KindTask {
			fmt.Fprintf(w, " %s of %s", s.Kind, s.Of)
			if s.Sha != "" {
				fmt.Fprintf(w, " at %s revision %d", s.Sha, len(s.Attempts))
			}
		}
		if s.Profile != "" {
			fmt.Fprintf(w, " profile %s", s.Profile)
		}
		for _, a := range s.Attempts {
			if a.Replaced != nil && len(a.Replaced.Branches) != 0 {
				fmt.Fprintf(w, " attempt %d kept %s", a.N, esc.OneLine(strings.Join(a.Replaced.Branches, ", ")))
			}
		}
		if p := s.Repairing; p != nil {
			fmt.Fprintf(w, " repairs %d/%d", p.Used, p.Max)
			if p.State != "" {
				fmt.Fprintf(w, " %s", p.State)
			}
			if p.Note != "" {
				fmt.Fprintf(w, ": %s", esc.OneLine(esc.Strip(p.Note)))
			}
		}
		if len(s.Needs) != 0 {
			fmt.Fprintf(w, " needs %s", strings.Join(s.Needs, ", "))
			if s.Join == formula.JoinAny {
				fmt.Fprint(w, " (any)")
			}
		}
		if s.When != nil {
			fmt.Fprintf(w, " when %s is %s", s.When.Step, s.When.Outcome)
		}
		if s.Error != "" {
			fmt.Fprint(w, ": ", esc.OneLine(s.Error))
		}
		fmt.Fprintln(w)
	}
}
