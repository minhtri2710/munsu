package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"charm.land/bubbles/v2/spinner"
	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/service"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/minhtri2710/munsu/internal/watch"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.yaml.in/yaml/v3"
)

const startWait = 5 * time.Minute

func startWaits(c *cobra.Command, wait bool, l *layout.Layout) bool {
	if c.Flags().Changed("wait") {
		return wait
	}
	return l.Council
}

// startAgain is the start c ran for id with every flag its caller set and still marks changed,
// each value quoted for a shell, then more, so a refusal's step runs as written. On a TTY, which
// indents each line of an error, a -m text of more than one line is named as a --brief file
// instead.
func (a *app) startAgain(c *cobra.Command, id string, more ...string) string {
	out, file := "munsu start "+task.ShellArg(id), ""
	c.Flags().Visit(func(f *pflag.Flag) {
		if !f.Changed {
			return
		}
		name := "--" + f.Name
		if f.Shorthand != "" {
			name = "-" + f.Shorthand
		}
		v := f.Value.String()
		if d, err := time.ParseDuration(v); err == nil && f.Value.Type() == "duration" {
			v = ui.Dur(d)
		}
		switch {
		case f.Name == "after":
			ids, _ := c.Flags().GetStringArray("after")
			for _, id := range ids {
				out += " --after " + task.ShellArg(id)
			}
		case f.Name == "message" && a.tty && strings.Contains(v, "\n"):
			out, file = out+" --brief FILE", ", FILE holding the text you gave -m"
		case f.Value.Type() != "bool":
			out += " " + name + " " + task.ShellArg(v)
		case v == "true":
			out += " " + name
		default:
			out += " " + name + "=" + v
		}
	})
	return strings.Join(append([]string{out}, more...), " ") + file
}

func (a *app) startCmd() *cobra.Command {
	var o task.StartOpts
	var file string
	var wait bool
	var timeout time.Duration
	c := &cobra.Command{Use: "start <id>", GroupID: "task",
		Short: "Create or resume a task", Args: args(1, 1),
		Long: "Create or resume a task: a new task <id> takes its brief from -m or --brief, and a bare munsu start <id> resumes a live one with its saved layout and project.",
		Example: `# start a task from a one-line brief
munsu start fix.login --project app -m "fix the login redirect"
# start in the cwd's repository, recording it as a project on first use
munsu start fix.login -m "fix the login redirect"
# queue a task behind a prerequisite
munsu start test.login --project app -m "test the login fix" --after fix.login
# start from a brief file with another layout
munsu start fix.login --project app --brief brief.md --layout squad
# run the roles that set no harness on pi
munsu start fix.login --project app -m "fix it" --harness pi
# validate only
munsu start fix.login --project app -m "fix it" --dry-run
# start a council without waiting, then wait on every task's inbox (` + ui.Dur(inboxWait) + ` by default; start's wait is ` + ui.Dur(startWait) + `)
munsu start sc1 --project app --layout scout -m "which way?" --wait=false
munsu inbox --wait`,
		RunE: func(c *cobra.Command, as []string) error {
			o.ID = as[0]
			if err := a.validateStartFlags(c, o, wait, timeout); err != nil {
				return err
			}
			o.Gate = a.startGate(c, o.ID, wait)
			if file != "" {
				b, err := os.ReadFile(file)
				if err != nil {
					return fmt.Errorf("--brief %s: %w; pass a readable file, or the text with -m", file, errors.Unwrap(err))
				}
				o.Brief = string(b)
			}
			o.BriefGiven = file != "" || c.Flags().Changed("message")
			if a.e.Seat != "" {
				return a.request(task.StartReq{Kind: task.RequestStart, ID: o.ID, Layout: o.Layout, Project: o.Project, Harness: o.Harness, Text: o.Brief, BriefGiven: o.BriefGiven, DryRun: o.DryRun})
			}
			if c.Flags().Changed("uuid") {
				if err := a.newRun(o); err != nil {
					return err
				}
			}
			o.Again = a.startAgain(c, o.ID)
			if a.prompt {
				o.Pick = a.pick
			}
			if o.Project == "" && strings.TrimSpace(o.Brief) != "" {
				var record func(bool) error
				var err error
				if o.Project, record, err = a.startProject(c.Context()); err != nil {
					return err
				}
				if record != nil && !o.DryRun {
					if err := a.firstStart(c.Context(), &o); err != nil {
						return err
					}
				}
				if record != nil {
					if err := record(o.DryRun); err != nil {
						return err
					}
				}
			}
			if err := a.readyOr(!o.DryRun); err != nil {
				return err
			}
			var t *task.Task
			err := a.spin(map[bool]string{true: "validating ", false: "starting "}[o.DryRun]+o.ID, func() (err error) {
				t, err = task.Start(c.Context(), a.e, o)
				return err
			})
			if err != nil && (t == nil || o.DryRun) {
				return err
			}
			if !o.DryRun && t.Parent == "" && t.Lead.IsZero() {
				a.warn(noRing)
			}
			if t.Queued != nil {
				a.emitQueuedStart(t, o.DryRun)
				return nil
			}
			verb := map[bool]string{true: "started", false: "resumed"}[strings.TrimSpace(o.Brief) != ""]
			if o.DryRun {
				verb = "valid"
			}
			seats, serr := t.Spawns()
			err = errors.Join(err, serr)
			seats = nonNil(seats)
			res := &startResult{Task: t.ID, Layout: t.Layout.Name, Seats: seats, State: verb, Resumed: t.Resumed}
			if o.DryRun {
				res.Plan = planOf(t.Layout)
			} else {
				res.UUID = t.UUID
			}
			// On stderr, before every later line, so a wait's output and the Next line come after.
			a.resumeReport(t.Resumed)
			line := func(w io.Writer) {
				fmt.Fprintf(w, "%s %s %s %s\n", ui.Bold(t.ID), ui.Good(verb), ui.Dim("layout "+t.Layout.Name+":"), cmp.Or(strings.Join(seats, ", "), "no seats"))
				if res.Plan != nil {
					res.Plan.render(w)
				}
			}
			if err != nil {
				// The task runs, so stdout says what started and stderr what did not.
				a.emit(res, line)
				return err
			}
			if o.DryRun || t.Parent != "" || !startWaits(c, wait, t.Layout) {
				a.emitNoWaitStart(t, o.DryRun, res, line)
				return nil
			}
			return a.waitForStart(t, timeout, res, line)
		}}
	c.Flags().StringVarP(&o.Brief, "message", "m", "", "the task text")
	c.Flags().StringVar(&file, "brief", "", "read the task text from a file")
	c.Flags().StringVar(&o.Layout, "layout", "", "layout name")
	c.Flags().StringVar(&o.Project, "project", "", "project name from config.yaml; default: the cwd's repository, recorded as a project named after its directory when none records it")
	c.Flags().StringVar(&o.Harness, "harness", "", "harness for roles that set none; default: the agent running munsu")
	c.Flags().StringArrayVar(&o.After, "after", nil, "wait for this task to stop without discard (repeatable)")
	c.Flags().StringVar(&o.UUID, "uuid", "", "UUID of the new task's run, never used by a run of <id>, so munsu ls <id> --uuid finds it; default: munsu makes one")
	c.Flags().BoolVar(&o.DryRun, "dry-run", false, "validate only")
	c.Flags().BoolVar(&wait, "wait", false, "wait for the task's first message, then print and ack it; default: on for a council layout, --wait=false opts out")
	c.Flags().DurationVar(&timeout, "timeout", startWait, "with a wait, give up after this long, a duration with a unit such as 30s or 5m, and exit 3")
	c.MarkFlagsMutuallyExclusive("message", "brief")
	return c
}

// newRun refuses a start --uuid that is not a new run's: with no brief, or a UUID in another form or
// that a run of the task has already.
func (a *app) newRun(o task.StartOpts) error {
	if !task.ValidUUID(o.UUID) {
		return fmt.Errorf("--uuid %q is not a lowercase UUID; drop it, and munsu makes one", o.UUID)
	}
	if strings.TrimSpace(o.Brief) == "" {
		return errors.New("--uuid is for a new task; give it a brief with -m or --brief, or drop --uuid to resume")
	}
	r, err := task.FindRun(a.e, o.ID, o.UUID)
	if err != nil {
		return err
	}
	if r.State != task.RunAbsent && r.State != task.RunStarting {
		return &refusal.Refusal{Why: fmt.Sprintf("run %s of task %s is %s already", o.UUID, o.ID, r.State), Step: "drop --uuid, and munsu makes a new one"}
	}
	return nil
}

// resumeReport prints what a resume did to each seat, one aligned line each, on stderr.
func (a *app) resumeReport(rs []task.SeatResume) {
	if !a.tty || len(rs) == 0 {
		return
	}
	w := 0
	for _, r := range rs {
		w = max(w, len(r.Seat))
	}
	var b strings.Builder
	for _, r := range rs {
		fmt.Fprintf(&b, "  %-*s  %-9s", w, r.Seat, r.Outcome)
		if r.Note != "" {
			b.WriteString("  " + ui.Dim(esc.Strip(r.Note)))
		}
		b.WriteString("\n")
	}
	lipgloss.Fprint(a.err, b.String())
}

func (a *app) validateStartFlags(c *cobra.Command, o task.StartOpts, wait bool, timeout time.Duration) error {
	waitSet, timeoutSet := c.Flags().Changed("wait"), c.Flags().Changed("timeout")
	seatWait := "start in a seat is a request and never waits; the doorbell rings when its result lands, or read it with munsu inbox --wait"
	switch {
	case a.e.Seat != "" && len(o.After) > 0:
		return errors.New("--after is for tasks submitted by the lead; ask the lead to start it")
	case a.e.Seat != "" && c.Flags().Changed("uuid"):
		return errors.New("--uuid is for tasks submitted by the lead; drop it, and munsu makes one")
	case a.e.Seat != "" && waitSet && wait:
		return errors.New(seatWait)
	case o.DryRun && waitSet && wait:
		return errors.New("--wait cannot run with --dry-run: a dry run starts nothing to wait on; drop --wait")
	case a.e.Seat != "" && timeoutSet:
		return errors.New(seatWait + " --timeout " + ui.Dur(timeout))
	case o.DryRun && timeoutSet:
		return errors.New("--timeout has nothing to bound with --dry-run; drop --timeout")
	case waitSet && !wait && timeoutSet:
		return errors.New("--timeout has nothing to bound with --wait=false; drop one of them")
	case timeout < 0:
		// The step drops --timeout, so no --wait or --timeout refusal meets it, whatever
		// the task.
		c.Flags().Lookup("timeout").Changed = false
		return fmt.Errorf("--timeout %s is negative; run %s", ui.Dur(timeout), a.startAgain(c, o.ID))
	}
	return nil
}

func (a *app) startGate(c *cobra.Command, id string, wait bool) func(*task.Task) error {
	waitSet, timeoutSet := c.Flags().Changed("wait"), c.Flags().Changed("timeout")
	return func(t *task.Task) error {
		if t.Parent != "" {
			parented := fmt.Sprintf("task %s has a parent; its results land in the inbox of %s, not a box start can wait on; drop ", t.ID, esc.Strip(t.Parent))
			switch {
			case waitSet && wait:
				return errors.New(parented + "--wait")
			case timeoutSet:
				return errors.New(parented + "--timeout")
			}
		} else if timeoutSet && !startWaits(c, wait, t.Layout) {
			return fmt.Errorf("layout %s does not wait by default; run %s", t.Layout.Name, a.startAgain(c, id, "--wait"))
		}
		return nil
	}
}

// startResult is start --json; Messages is set only by a start that waits.
type startResult struct {
	Layout   string         `json:"layout"`
	Plan     *startPlan     `json:"plan,omitempty"`
	Messages []task.Message `json:"messages,omitzero"`
	Next     string         `json:"next,omitempty"`
	ResultTo string         `json:"result_to,omitempty"`
	// Resumed is what a resume did to each seat; a start that is not a resume has none.
	Resumed []task.SeatResume `json:"resumed,omitempty"`
	Seats   []string          `json:"seats"`
	State   string            `json:"state"`
	Task    string            `json:"task"`
	// UUID is the run's; a dry run makes none.
	UUID string `json:"uuid,omitempty"`
}

// startPlan is what a dry run's resolved layout runs: each role's seats, and what a review
// round spawns, with the limits that bound it. It predicts no number of rounds and no price.
type startPlan struct {
	Roles []planRole `json:"roles"`
	// RoundReaders is how many readers each review round spawns, Metered how many of them run
	// headless, whose runs munsu counts; a pane seat's spend is not metered.
	RoundReaders int  `json:"round_readers"`
	Metered      int  `json:"metered_readers"`
	Council      bool `json:"council,omitempty"`
	// OnDemand is a review_on_demand layout: a hand-in opens no round, and waits unreviewed
	// until munsu review opens one.
	OnDemand      bool    `json:"review_on_demand,omitempty"`
	MaxCostUSD    float64 `json:"max_cost_usd,omitempty"`
	MaxTokens     int64   `json:"max_tokens,omitempty"`
	MaxRounds     int     `json:"max_rounds,omitempty"`
	MaxSeats      int     `json:"max_seats,omitempty"`
	ReviewTimeout string  `json:"review_timeout"`
}

type planRole struct {
	Role     string        `json:"role"`
	Count    int           `json:"count"`
	Access   layout.Access `json:"access"`
	Harness  []string      `json:"harness"`
	HandIn   bool          `json:"hand_in,omitempty"`
	Headless bool          `json:"headless,omitempty"`
}

func planOf(l *layout.Layout) *startPlan {
	p := &startPlan{Roles: []planRole{}, Council: l.Council, OnDemand: l.ReviewOnDemand, MaxCostUSD: l.Limits.MaxCostUSD, MaxTokens: l.Limits.MaxTokens, MaxRounds: l.Limits.MaxRounds, MaxSeats: l.Limits.MaxSeats,
		ReviewTimeout: ui.Dur(l.Watch.ReviewTimeout)}
	for _, name := range slices.Sorted(maps.Keys(l.Roles)) {
		r := l.Roles[name]
		p.Roles = append(p.Roles, planRole{Role: name, Count: r.Count, Access: cmp.Or(r.Access, layout.AccessWrite), Harness: nonNil([]string(r.Harness)), HandIn: r.HandIn, Headless: r.Headless})
		if r.Access == layout.AccessRead {
			p.RoundReaders += r.Count
			if r.Headless {
				p.Metered += r.Count
			}
		}
	}
	return p
}

func (p *startPlan) render(w io.Writer) {
	for _, r := range p.Roles {
		what := []string{string(r.Access), strings.Join(r.Harness, "/")}
		if r.HandIn {
			what = append(what, "hand-in")
		}
		if r.Headless {
			what = append(what, "headless, metered")
		}
		fmt.Fprintf(w, "  %s ×%d  %s\n", r.Role, r.Count, ui.Dim(strings.Join(what, ", ")))
	}
	round := "a review round"
	switch {
	case p.Council:
		round = "the council's one round"
	case p.OnDemand:
		round = "a hand-in waits unreviewed, never delivered, until munsu review opens a round, which"
	}
	limits := []string{fmt.Sprintf("%s spawns %d %s, %d metered; review_timeout %s", round, p.RoundReaders, task.Plural(p.RoundReaders, "reader", "readers"), p.Metered, p.ReviewTimeout)}
	if p.MaxSeats > 0 {
		limits = append(limits, fmt.Sprintf("max_seats %d", p.MaxSeats))
	}
	if p.MaxCostUSD > 0 {
		limits = append(limits, fmt.Sprintf("max_cost_usd $%.4f", p.MaxCostUSD))
	}
	if p.MaxTokens > 0 {
		limits = append(limits, fmt.Sprintf("max_tokens %d", p.MaxTokens))
	}
	if p.MaxRounds > 0 {
		limits = append(limits, fmt.Sprintf("max_rounds %d", p.MaxRounds))
	}
	fmt.Fprintln(w, "  "+ui.Dim(strings.Join(limits, " · ")))
}

type queuedStartResult struct {
	Blocked []string `json:"blocked"`
	State   string   `json:"state"`
	Task    string   `json:"task"`
	// UUID is the run's; a dry run makes none.
	UUID string `json:"uuid,omitempty"`
}

// nonNil is s, or an empty slice for nil, so JSON prints [] and never null.
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func (a *app) emitQueuedStart(t *task.Task, dryRun bool) {
	state := "queued"
	if dryRun {
		state = "would queue"
	}
	res := queuedStartResult{Task: t.ID, State: state, Blocked: nonNil(t.Queued.Blocked)}
	if !dryRun {
		res.UUID = t.UUID
	}
	a.emit(res, func(w io.Writer) {
		fmt.Fprintf(w, "%s %s: %s\n", ui.Bold(t.ID), state, cmp.Or(strings.Join(t.Queued.Blocked, "; "), "the watcher starts it next"))
		if !dryRun {
			fmt.Fprintln(w, "results land in your inbox once the task starts")
		}
	})
	if !dryRun {
		a.next("munsu queue")
	}
}

// inboxNext is the wait that follows a command whose results land in the lead's inbox.
func inboxNext(id string) string {
	return "munsu inbox " + id + " --wait --timeout " + ui.Dur(startWait)
}

const noRing = "munsu cannot prove that it runs in a pane it can ring, so messages only wait in your inbox"

const inboxLands = "results land in your inbox, never in your pane"

// startInboxHint names the wait in the output itself, for a start that failed and so ends with
// no Next line.
func startInboxHint(next string) string {
	return ui.Dim(inboxLands+"; wait with") + " " + next
}

func (a *app) emitNoWaitStart(t *task.Task, dryRun bool, res *startResult, line func(io.Writer)) {
	var hint func() string
	switch {
	case dryRun:
	case t.Parent != "":
		res.ResultTo = t.Parent
		hint = func() string {
			return ui.Dim("results land in the inbox of " + esc.Strip(t.Parent) + ", not yours; there is nothing here to wait on")
		}
	default:
		res.Next = inboxNext(t.ID)
		hint = func() string { return ui.Dim(inboxLands) }
	}
	a.emit(res, func(w io.Writer) {
		line(w)
		if hint != nil {
			fmt.Fprintln(w, hint())
		}
	})
	a.next(res.Next)
}

func (a *app) waitForStart(t *task.Task, timeout time.Duration, res *startResult, line func(io.Writer)) error {
	notice, _, _, ok, _ := t.CouncilNotice(a.e)
	if a.tty {
		a.emit(res, line)
	}
	// On a TTY each plugin notice prints as it lands; elsewhere the wait claims it only
	// when it ends, so a kill mid-wait acks nothing.
	var notices []task.Message
	var pass func([]task.Message)
	if a.tty {
		pass = func(ms []task.Message) {
			notices = append(notices, ms...)
			a.emit(ms, func(w io.Writer) { a.inboxView(w, ms, false) })
		}
	}
	fresh, err := a.waitInbox(a.e, t.ID, t.UUID, timeout, a.inboxPoll, pass)
	msgs := nonNil(append(notices, fresh...))
	timedOut := errors.Is(err, task.ErrNoMessage)
	if err != nil && !timedOut && len(fresh) == 0 {
		return err
	}
	concluded := ok && slices.ContainsFunc(msgs, func(m task.Message) bool { return filepath.Base(m.Path) == notice.String() })
	res.Messages = msgs
	step, held, serr := t.OutcomeStep(msgs)
	gone := err != nil && !timedOut && task.CheckInbox(a.e, t.ID, t.UUID) != nil
	fin := errors.Join(err, serr)
	next := inboxNext(t.ID)
	if gone {
		next = "munsu ls " + t.ID
	}
	if !concluded && !held {
		res.Next = next
	}
	a.emit(res, func(w io.Writer) {
		switch {
		case timedOut:
			fmt.Fprintln(w, startInboxHint(next))
		case concluded:
			a.inboxView(w, fresh, false)
			fmt.Fprintf(w, "%s\n", ui.Dim("the council concluded; munsu stops "+t.ID+" now"))
		case held:
			a.inboxView(w, fresh, false)
			fmt.Fprintf(w, "%s\n", ui.Dim(step))
		case gone:
			a.inboxView(w, fresh, false)
			fmt.Fprintf(w, "%s\n", ui.Dim("see its record with "+next))
		case fin != nil:
			a.inboxView(w, fresh, false)
			fmt.Fprintln(w, startInboxHint(next))
		default:
			a.inboxView(w, fresh, false)
			fmt.Fprintln(w, ui.Dim(inboxLands))
		}
	})
	if timedOut {
		return noMessage(timeout, "munsu inbox "+t.ID+" --wait")
	}
	if fin == nil {
		a.next(res.Next)
	}
	return fin
}

func (a *app) pick(choices []string) (string, error) {
	if a.draw != nil {
		a.draw.Lock()
		defer a.draw.Unlock()
		fmt.Fprint(a.out, "\r\x1b[K")
	}
	if len(choices) == 1 {
		fmt.Fprintf(a.err, "munsu: roles that set no harness run %s, the only one with a live pass\n", esc.Strip(choices[0]))
		return choices[0], nil
	}
	var h string
	err := a.form(huh.NewSelect[string]().Title("Harness for the roles that set none").Options(huh.NewOptions(choices...)...).Value(&h))
	return h, err
}

func (a *app) request(req any) error {
	if err := task.ValidateID(a.e.Task); err != nil {
		return &refusal.Refusal{
			Why:  fmt.Sprintf("%s names %q, which is not a valid task id", task.TaskEnv, esc.Strip(a.e.Task)),
			Step: "run this in a live seat's pane, or unset " + task.TaskEnv + " and " + task.SeatEnv + " to run it as the lead",
		}
	}
	if _, ok := taskdir.ParseName(a.e.Seat); !ok {
		return &refusal.Refusal{
			Why:  fmt.Sprintf("%s names %q, which is not a valid seat name", task.SeatEnv, esc.Strip(a.e.Seat)),
			Step: "run this in a live seat's pane, or unset " + task.TaskEnv + " and " + task.SeatEnv + " to run it as the lead",
		}
	}
	data, err := yaml.Marshal(req)
	if err != nil {
		return err
	}
	name := task.NewUUID() + ".yaml"
	// The watcher reads only the real rw/req, so a request is never left where a link led.
	d := taskdir.Dir(a.e.Home.Tasks(a.e.Task))
	in, err := d.OpenReal(d.Seat(a.e.Seat).ReqIn(), false)
	if err == nil {
		err = store.WriteFileAt(in, name, data, 0o600)
		in.Close()
	}
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s and %s name %s/%s, which is not a live seat; run this in a live seat's pane, or unset both to run it as the lead",
			task.TaskEnv, task.SeatEnv, esc.Strip(a.e.Task), esc.Strip(a.e.Seat))
	}
	if err != nil {
		return err
	}
	store.WakeWatch(a.e.Home)
	next := "munsu inbox --wait --timeout " + ui.Dur(startWait)
	a.emit(map[string]string{"request": name, "next": next}, func(w io.Writer) {
		fmt.Fprintf(w, "%s %s %s%s\n", ui.Dim("request"), ui.Bold(name), ui.Good("sent"), ui.Dim("; the result lands in your inbox: "+next))
	})
	return nil
}

// ready refuses unless the home's watcher is ready. With no watcher running and no service
// registered, a lead's call first starts one in the background; a dry run only says so.
func (a *app) ready() error { return a.readyOr(true) }

func (a *app) readyOr(launch bool) error {
	away, err := a.watcherAway()
	if err != nil || !away {
		return err
	}
	if launch {
		return a.background()
	}
	fmt.Fprintln(a.err, "munsu: no watcher runs this home; without --dry-run munsu starts one in the background")
	return nil
}

// watcherAway reports whether the home has no watcher and this command may start one; it refuses
// a watcher that is neither ready nor munsu's to start here.
func (a *app) watcherAway() (bool, error) {
	w, b := beat.Readiness(a.e.Home, proc.Probe, time.Now())
	if w == beat.WatcherReady {
		return false, nil
	}
	if a.e.Seat == "" && a.launchWatch != nil && w == beat.WatcherStopped && !a.registered() {
		return true, nil
	}
	return false, fmt.Errorf("the home's watcher is %s, so munsu opens no seat pane; %s", w, a.serviceStep(w, b).Clause())
}

// bgStop bounds the wait for a launched watcher that was not ready to end after SIGTERM, and then
// after SIGKILL.
const bgStop = 5 * time.Second

// background starts munsu watch for the home detached, logging to watch.log, and waits until it
// is ready. Launches hold watch.log's flock, which no watcher takes, so of two starts at once only
// the first launches and the other waits for its watcher; watch.lock keeps any watcher from
// running beside another.
func (a *app) background() error {
	h := a.e.Home
	logPath := h.WatchLog()
	fail := func(why string, err error) error {
		if err != nil {
			why += err.Error()
		}
		return &refusal.Refusal{Why: "munsu could not start a background watcher: " + why,
			Step: fmt.Sprintf("read %s, then run munsu watch in the foreground, or install its service with munsu service install", logPath)}
	}
	if err := os.MkdirAll(h.Root, 0o700); err != nil {
		return fail("", err)
	}
	lk, err := store.LockFile(syscall.LOCK_EX, func() (*os.File, error) {
		return os.OpenFile(logPath, os.O_CREATE|os.O_RDWR|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	})
	if err != nil {
		return fail("", err)
	}
	defer store.Unflock(lk)
	var exited <-chan error
	var p *os.Process
	pid := 0
	if held, err := store.Held(h.WatchLock(), 0); err != nil {
		return fail("", err)
	} else if !held {
		if p, exited, err = a.launchWatch(h, a.environ, logPath); err != nil {
			return fail("", err)
		}
		pid = p.Pid
	}
	for end := time.Now().Add(a.bgReady); ; time.Sleep(100 * time.Millisecond) {
		w, b := beat.Readiness(h, proc.Probe, time.Now())
		switch {
		case w == beat.WatcherReady && pid != 0 && b.Ident.PID == pid:
			fmt.Fprintf(a.err, "munsu: started a background watcher for this home, pid %d, logging to %s; stop it with kill %[1]d, or keep one running across logins with munsu service install\n", pid, logPath)
			return nil
		case w == beat.WatcherReady:
			// Another watcher won watch.lock; the one launched here waits for it, so it ends.
			if p != nil {
				p.Signal(syscall.SIGTERM)
			}
			return nil
		case time.Now().After(end):
			why := fmt.Sprintf("it was not ready within %s (it is %s)", ui.Dur(a.bgReady), w)
			if p != nil {
				why += stopLaunched(p, exited)
			}
			return fail(why, nil)
		}
		select {
		case err := <-exited:
			return fail(fmt.Sprintf("it exited before it was ready (%v)", err), nil)
		default:
		}
	}
}

// stopLaunched ends watcher p, which this command launched and exited yields the end of: SIGTERM,
// then SIGKILL once bgStop passes. p signals only its own process, never one that took its pid
// after it was reaped. It says what became of the watcher.
func stopLaunched(p *os.Process, exited <-chan error) string {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		if err := p.Signal(sig); errors.Is(err, os.ErrProcessDone) {
			return fmt.Sprintf(", and pid %d exited", p.Pid)
		} else if err != nil {
			return fmt.Sprintf(", and munsu could not stop pid %d: %v", p.Pid, err)
		}
		select {
		case <-exited:
			return fmt.Sprintf(", so munsu stopped it, pid %d", p.Pid)
		case <-time.After(bgStop):
		}
	}
	return fmt.Sprintf(", and pid %d still runs after SIGKILL; kill it", p.Pid)
}

func (a *app) serviceStep(w string, b beat.Beat) service.Step {
	return service.NextStep(w, b.Ident.PID, a.registered())
}

func (a *app) serviceText(w string, b beat.Beat) string { return a.serviceStep(w, b).String() }

func (a *app) queued(what string) {
	w, b := beat.Readiness(a.e.Home, proc.Probe, time.Now())
	if w == beat.WatcherReady {
		return
	}
	step := "it moves once a watcher runs"
	if a.e.Seat == "" {
		step = a.serviceStep(w, b).Clause()
	}
	a.warn(fmt.Sprintf("the home's watcher is %s, so %s for it; %s", w, what, step))
}

// A service that cannot be resolved has none, so the step is install, which reports why.
func (a *app) registered() bool {
	s, err := a.svc()
	return err == nil && s.Registered(a.e.Home, a.e.Environ)
}

func (a *app) spawnCmd() *cobra.Command {
	var msg string
	c := &cobra.Command{Use: "spawn <id> <role>", Short: "Add a seat",
		Long: "Add a seat to task <id> from its layout's role <role>, a role that spawns, such as squad's soldier.", Args: args(2, 2), GroupID: "task",
		Example: `# squad's soldier role spawns; solo has no role that does
munsu start fix.api --project app --layout squad -m "split the API work"
munsu spawn fix.api soldier
munsu spawn fix.api soldier -m "take the API half"`,
		RunE: func(c *cobra.Command, as []string) error {
			if a.e.Seat != "" {
				return a.request(task.SpawnReq{Kind: task.RequestSpawn, ID: as[0], Role: as[1], Text: msg})
			}
			if err := a.ready(); err != nil {
				return err
			}
			var seat string
			err := a.spin("spawning "+as[1]+" in "+as[0], func() (err error) {
				seat, err = task.Spawn(c.Context(), a.e, as[0], as[1], msg, "lead", "")
				return err
			})
			if err != nil {
				return err
			}
			a.emit(map[string]string{"spawned": as[0] + "/" + seat}, func(w io.Writer) { fmt.Fprintf(w, "%s %s\n", ui.Bold(as[0]+"/"+seat), ui.Good("spawned")) })
			return nil
		}}
	c.Flags().StringVarP(&msg, "message", "m", "", "text added to the seat's brief")
	return c
}

// sendResult is send --json; Held is set only in a seat whose mail the cap holds.
type sendResult struct {
	Held   int    `json:"held,omitempty"`
	Note   string `json:"note,omitempty"`
	OnHold bool   `json:"on_hold,omitempty"`
	Route  string `json:"route"`
	Sent   bool   `json:"sent"`
	To     string `json:"to"`
}

func (a *app) sendCmd() *cobra.Command {
	var dry, steer bool
	c := &cobra.Command{Use: "send <to> <text|->", Short: "Send a message, or explain a route", Long: "Send a message, or explain a route. <to> is a seat as <id>/<seat>, or its name alone when one live task has it, or in a seat a seat of its own task, such as lead; <text> is the message, or - to read it from stdin. A text over 256 KiB is refused; write it to a file and send its path.", Args: a.pickArgs(2, 2), Annotations: opens(openWarn), GroupID: "seat",
		Example: `munsu send fix.login/soldier-1 "merge main in first"
# a reader, once its round is open
git diff | munsu send fix.login/reviewer-1.r1 -
# explain the route, send nothing
munsu send fix.login/soldier-1 hi --dry-run
# inside a seat only: ask the lead
munsu send lead "which config file wins?"`,
		RunE: func(_ *cobra.Command, as []string) error {
			lone := len(as) == 1
			var amb *task.AmbiguousError
			if lone {
				_, _, err := task.ResolveSend(a.e, as[0])
				lone = err == nil || errors.As(err, &amb)
			}
			var body []byte
			var err error
			if lone {
				to, text := as[0], ""
				if amb == nil && !dry {
					if _, err := task.Send(a.e, to, nil, true, steer); err != nil {
						return err
					}
				}
				var gs []*huh.Group
				if amb != nil {
					gs = append(gs, huh.NewGroup(huh.NewSelect[string]().Title("Send to which seat?").Options(huh.NewOptions(amb.Hits...)...).Value(&to)))
				}
				if !dry {
					gs = append(gs, huh.NewGroup(huh.NewText().TitleFunc(func() string { return "Message to " + to }, &to).Value(&text).Validate(huh.ValidateNotEmpty())))
				}
				if len(gs) > 0 {
					err = huh.NewForm(gs...).WithAccessible(a.accessible).WithInput(a.in).WithOutput(a.out).Run()
				}
				as, body = []string{to}, []byte(text)
			} else if as, err = a.target(as, 2, "Send to which seat?", true, ""); err == nil {
				body = []byte(as[1])
				if as[1] == "-" {
					body, err = io.ReadAll(io.LimitReader(a.in, taskdir.MaxBody+1))
				}
			}
			if err != nil {
				return err
			}
			why, err := task.Send(a.e, as[0], body, dry, steer)
			if err != nil {
				return err
			}
			res, held, hold := sendResult{To: as[0], Route: why, Sent: !dry}, "", ""
			if !dry {
				res.Note = a.e.DeadNote(as[0])
				if hold = a.e.HoldNote(as[0]); hold != "" {
					res.OnHold = true
				}
				a.queued("the message waits")
				// The cap counts in the watcher, so a seat's send knows only what is held when it reads,
				// which a watcher pass may or may not have made include this message.
				if a.e.Seat != "" {
					if n := taskdir.Dir(a.e.Home.Tasks(a.e.Task)).Seat(a.e.Seat).Read().Held; n > 0 {
						res.Held = n
						held = fmt.Sprintf("the mail cap (%d messages a minute) holds %d of your messages until the lead releases them; that count may not include this one, which the cap holds too if it is over the cap; munsu ls counts it once the watcher has seen it", watch.MailCap, n)
					}
				}
			}
			a.emit(res, func(w io.Writer) {
				if dry {
					fmt.Fprintf(w, "%s %s\n", ui.Dim("route to "+as[0]+":"), why)
				} else {
					fmt.Fprintf(w, "%s to %s\n", ui.Good("sent"), ui.Bold(as[0]))
				}
				if res.Note != "" {
					fmt.Fprintln(w, ui.Dim(res.Note))
				}
				// A dead seat's note leads: its bell waits for the restart first.
				if hold != "" && res.Note == "" {
					fmt.Fprintln(w, ui.Dim(hold))
				}
				if held != "" {
					fmt.Fprintln(w, ui.Warn(held))
				}
			})
			return nil
		}}
	c.Flags().BoolVar(&dry, "dry-run", false, "explain the route only")
	c.Flags().BoolVar(&steer, "steer", false, "ring a busy seat mid-turn instead of at its turn's end")
	return c
}

const inboxWait = 10 * time.Minute

const exitTimeout = 3

type exitError struct {
	error
	code int
}

func (e exitError) Unwrap() error { return e.error }

// noMessage is an inbox wait's timeout after timeout; keep is the command that waits on.
func noMessage(timeout time.Duration, keep string) error {
	return exitError{fmt.Errorf("no message arrived within %s; run %s to keep waiting", ui.Dur(timeout), keep), exitTimeout}
}

func (a *app) inboxCmd() *cobra.Command {
	var all, wait, compact, peek bool
	var ack []string
	var uuid string
	var timeout time.Duration
	c := &cobra.Command{Use: "inbox [<id>]", Short: "Print and ack messages",
		Long: "Print and ack messages: in a seat its own inbox, else the lead's of every live task and formula run, or with <id> of that task alone. The agent of a workbench chat reads the mail of what its chat leads, and every other lead all but the mail of open chats. A stopped task's lead mail is read and acked with the --uuid munsu ls names for it.", Args: args(0, 1), Annotations: opens(openWarn), GroupID: "seat",
		Example: `munsu inbox
munsu inbox fix.login --all
# wait for a message: ` + ui.Dur(inboxWait) + ` by default
munsu inbox --wait --timeout 5m
# each message's text whole, its frame as one word and no path unless it is cut
munsu inbox --wait --compact
# read without acking, then ack by the ids it printed once the messages are handled
munsu inbox --wait --peek --compact
munsu inbox --ack ID --ack ID`,
		RunE: func(c *cobra.Command, as []string) error {
			id := strings.Join(as, "")
			if c.Flags().Changed("uuid") {
				if uuid == "" {
					return errors.New("--uuid is empty; take the uuid of a run from munsu ls --json")
				}
				for _, f := range []string{"wait", "timeout"} {
					if c.Flags().Changed(f) {
						return fmt.Errorf("--uuid takes no --%s, as a stopped run gets no more mail to wait for; wait on a live task with munsu inbox <id> --wait", f)
					}
				}
			}
			if c.Flags().Changed("ack") {
				for _, f := range []string{"peek", "all", "wait", "timeout", "compact"} {
					if c.Flags().Changed(f) {
						return fmt.Errorf("--ack takes no --%s; run munsu inbox --ack ID, one --ack per message", f)
					}
				}
				done, err := task.Ack(a.e, id, uuid, ack)
				if err != nil && len(done) == 0 {
					return err
				}
				a.emit(done, func(w io.Writer) {
					for _, d := range done {
						fmt.Fprintln(w, map[bool]string{false: "acked ", true: "acked before "}[d.Before]+d.ID)
					}
				})
				return err
			}
			// A seat's inbox ignores the id, so its steps never echo one.
			again := "munsu inbox"
			if id != "" && a.e.Seat == "" {
				again += " " + id
			}
			if all {
				again += " --all"
			}
			if !wait && c.Flags().Changed("timeout") {
				if err := task.CheckInbox(a.e, id, ""); errors.Is(err, task.ErrNoLive) {
					return errors.New("--timeout only applies with --wait")
				} else if err != nil {
					return fmt.Errorf("--timeout only applies with --wait; %w", err)
				}
				if timeout < 0 {
					// A negative --timeout is refused, so the step carries the default.
					timeout = inboxWait
				}
				return fmt.Errorf("--timeout only applies with --wait; run %s --wait --timeout %s", again, ui.Dur(timeout))
			}
			if timeout < 0 {
				return fmt.Errorf("--timeout %s is negative; run %s --wait --timeout %s", ui.Dur(timeout), again, ui.Dur(inboxWait))
			}
			var msgs []task.Message
			var err error
			if wait {
				if a.e.Seat == "" && task.CheckInbox(a.e, id, "") == nil {
					a.queued("hand-ins and seat mail wait")
				}
				msgs, err = task.WaitInbox(a.e, id, "", all, peek, timeout, a.inboxPoll)
				if errors.Is(err, task.ErrNoMessage) {
					return noMessage(timeout, again+" --wait")
				}
			} else {
				msgs, err = task.Inbox(a.e, id, uuid, all, peek)
			}
			if err != nil && len(msgs) == 0 {
				return err
			}
			if msgs == nil {
				msgs = []task.Message{}
			}
			if compact {
				c := compactInbox(msgs)
				a.emit(c, func(w io.Writer) { compactInboxView(w, c) })
				return err
			}
			a.emit(msgs, func(w io.Writer) { a.inboxView(w, msgs, a.e.Seat == "" && id == "") })
			return err
		}}
	c.Flags().BoolVar(&all, "all", false, "include acked messages")
	c.Flags().BoolVar(&wait, "wait", false, "block until a message is unacked, then print and ack")
	c.Flags().DurationVar(&timeout, "timeout", inboxWait, "with --wait, give up after this long, a duration with a unit such as 30s or 5m, and exit 3")
	c.Flags().BoolVar(&compact, "compact", false, "print each message's text whole with its frame as one word, and a path only for a cut preview")
	c.Flags().BoolVar(&peek, "peek", false, "print without acking, each message with the id --ack takes")
	c.Flags().StringVar(&uuid, "uuid", "", "read or ack the lead mail of the run of <id> with this uuid, live or stopped")
	c.Flags().StringArrayVar(&ack, "ack", nil, "ack the message with this id from --peek; repeat for more, and an id acked already is no error")
	return c
}

// compactInboxResult is inbox --compact: Kinds says once what each message's kind means.
type compactInboxResult struct {
	Kinds    string                `json:"kinds,omitempty"`
	Messages []task.CompactMessage `json:"messages"`
	Error    string                `json:"error,omitempty"`
}

func compactInbox(msgs []task.Message) compactInboxResult {
	c := compactInboxResult{Messages: []task.CompactMessage{}}
	for _, m := range msgs {
		c.Messages = append(c.Messages, m.Compact())
	}
	if len(msgs) > 0 {
		c.Kinds = task.KindsNote
	}
	return c
}

func compactInboxView(w io.Writer, c compactInboxResult) {
	fmt.Fprintln(w, task.Count(len(c.Messages), "message"))
	if c.Kinds != "" {
		fmt.Fprintln(w, "kinds: "+c.Kinds)
	}
	for _, m := range c.Messages {
		head := "── " + m.Kind + " from " + m.From + ", task " + m.Task
		if m.ID != "" {
			head += ", id " + m.ID
		}
		if m.Acked {
			head += ", acked before"
		}
		if m.Again {
			head += ", read before in a turn that never ended, maybe handled"
		}
		fmt.Fprintln(w, head)
		fmt.Fprintln(w, m.Text)
		if m.Cut != "" {
			fmt.Fprintln(w, ui.Tilde(m.Cut))
		}
	}
}

func (a *app) inboxView(w io.Writer, msgs []task.Message, tasks bool) {
	r := a.r()
	out := []string{r.Header("inbox", task.Count(len(msgs), "message")), ""}
	for _, m := range msgs {
		logical := strings.Split(m.Text, "\n")
		cut := m.Compact().Cut != ""
		if cut {
			logical[len(logical)-1] = ui.Tilde(logical[len(logical)-1])
		}
		// A line wider than the panel is left out of the body and put back whole in its row:
		// every other body line fits, so row 1+j of the panel, under its title row, is line j.
		var lines []string
		wide := map[int]string{}
		for i, l := range logical {
			for _, wl := range strings.Split(ui.WrapWords(l, r.W-4), "\n") {
				if i == 0 || (cut && i == len(logical)-1) {
					wl = ui.Dim(wl)
				}
				if lipgloss.Width(wl) > r.W-4 {
					wide[len(lines)], wl = wl, ""
				}
				lines = append(lines, wl)
			}
		}
		title := "from " + esc.Strip(m.From)
		if tasks {
			title += ", task " + m.Task
		}
		if m.ID != "" {
			title += ", id " + m.ID
		}
		rows := strings.Split(r.Panel(title, strings.Join(lines, "\n"), r.W, 0), "\n")
		for j, wl := range wide {
			rows[1+j] = "  " + wl
		}
		out = append(out, strings.Join(rows, "\n"))
	}
	if len(msgs) == 0 {
		out = append(out, " "+ui.Mark(ui.Unset, "no messages"))
	}
	fmt.Fprintln(w, strings.Join(out, "\n"))
}

func (a *app) doneCmd() *cobra.Command {
	var msg string
	c := &cobra.Command{Use: "done [PASS|FAIL|BLOCKED]", Short: "Hand in, or end with a verdict",
		Long: "Hand in, or end with a verdict, inside a seat only: with no verdict a writer hands in its work; a reader ends its round with PASS, FAIL or BLOCKED.", Args: args(0, 1), Annotations: opens(openWarn), GroupID: "review",
		Example: `# inside a seat only; a writer hands in
munsu done -m "login redirect fixed; tests added"
# a reader ends its round
munsu done PASS -m "diff matches the brief"
munsu done FAIL -m "redirect loops on expired sessions"`,
		RunE: func(cmd *cobra.Command, as []string) error {
			if err := task.Done(cmd.Context(), a.e, strings.Join(as, ""), []byte(msg)); err != nil {
				return err
			}
			a.queued(map[bool]string{true: "the verdict waits", false: "the hand-in waits"}[len(as) > 0])
			a.emit(map[string]bool{"done": true}, func(w io.Writer) { fmt.Fprintln(w, ui.Good("handed in")+ui.Dim("; the watcher records it")) })
			return nil
		}}
	c.Flags().StringVarP(&msg, "message", "m", "", "summary or reasons")
	return c
}

func (a *app) statusCmd() *cobra.Command {
	var msg string
	var pct int
	c := &cobra.Command{Use: "status", Short: "Report your seat's progress in one line", Args: args(0, 0), Annotations: opens(openWarn), GroupID: "seat",
		Example: `# inside a seat
munsu status -m "tests green, writing the hand-in" --percent 80
# clear it
munsu status`,
		RunE: func(c *cobra.Command, _ []string) error {
			var p *int
			if c.Flags().Changed("percent") {
				p = &pct
			}
			if err := task.Status(a.e, msg, p); err != nil {
				return err
			}
			a.queued("its pane host's status display waits")
			a.emit(map[string]bool{"status": true}, func(w io.Writer) { fmt.Fprintln(w, ui.Good("status recorded")+ui.Dim("; munsu ls shows it")) })
			return nil
		}}
	c.Flags().StringVarP(&msg, "message", "m", "", "what the seat is doing, one line")
	c.Flags().IntVar(&pct, "percent", 0, "how far along, 0 to 100")
	return c
}

type reviewResult struct {
	Round      int    `json:"round"`
	Superseded int    `json:"superseded,omitempty"`
	Task       string `json:"task"`
}

func (a *app) reviewCmd() *cobra.Command {
	var more string
	c := &cobra.Command{Use: "review <id>", Short: "Open a review round on the latest hand-in", Long: "Open a review round on the latest hand-in of task <id>. A task at its layout's max_rounds opens none until the lead allows one more with --one-more and the hand-in it is on.", Args: a.pickArgs(1, 1), GroupID: "review",
		Example: `munsu review fix.login`,
		RunE: func(c *cobra.Command, as []string) error {
			as, err := a.target(as, 1, "Open a round on which task?", false, "")
			if err != nil {
				return err
			}
			if c.Flags().Changed("one-more") {
				if err := task.OneMore(a.e, as[0], more); err != nil {
					return err
				}
				a.emit(oneMore{Task: as[0], Sha: more}, func(w io.Writer) {
					fmt.Fprintf(w, "%s may run one more round: on %s if it waits for one, else on its next hand-in\n", ui.Bold(as[0]), more)
				})
				return nil
			}
			if a.e.Seat != "" {
				return a.request(task.ManageReq{Kind: task.RequestManage, Verb: layout.VerbReview, Target: as[0]})
			}
			if err := a.ready(); err != nil {
				return err
			}
			var n int
			var sup taskdir.Round
			err = a.spin("opening a round on "+as[0], func() (err error) {
				n, sup, err = task.Review(c.Context(), a.e, as[0], "")
				return err
			})
			if err != nil && n == 0 {
				return err
			}
			a.emit(reviewResult{Task: as[0], Round: n, Superseded: sup.N}, func(w io.Writer) {
				fmt.Fprintf(w, "%s round %d %s\n", ui.Bold(as[0]), n, ui.Good("opened"))
				if sup.N > 0 {
					fmt.Fprintf(w, "%s\n", ui.Dim(fmt.Sprintf("round %d ended %s, superseded by round %d", sup.N, sup.Outcome, n)))
				}
			})
			if err == nil {
				a.next(inboxNext(as[0]))
			}
			return err
		}}
	c.Flags().StringVar(&more, "one-more", "", "allow one round past max_rounds while this full sha is the hand-in; opens none itself")
	return c
}

type oneMore struct {
	Task string `json:"task"`
	Sha  string `json:"one_more"`
}

func (a *app) evidenceCmd() *cobra.Command {
	var sha, uuid string
	c := &cobra.Command{Use: "evidence <id> --sha SHA", Short: "Show recorded checks and review findings for one hand-in", Long: "Read exact-SHA evidence for task <id>. Exit 0 means the report was produced, not that the work is ready. Finding follow-up refers to the latest review; labels do not affect gates.", GroupID: "review", Args: args(1, 1), Example: "munsu evidence fix.login --sha <sha>", RunE: func(c *cobra.Command, as []string) error {
		r, err := task.HandInEvidence(a.e, as[0], uuid, sha)
		if err != nil {
			return err
		}
		a.emit(r, func(w io.Writer) {
			fmt.Fprintf(w, "%s uuid %s sha %s (report only)\nchecks: %s\n", r.Task, esc.Line(r.UUID), r.Sha, r.Checks)
			for _, check := range r.Results {
				fmt.Fprintf(w, "  %s ok=%t exit=%d\n", esc.Line(check.Name), check.OK, check.Exit)
			}
			for _, rev := range r.Reviews {
				fmt.Fprintf(w, "round %d %s %s %s dismissed=%t\n", rev.Round, esc.Line(string(rev.Outcome)), rev.Seat, esc.Line(string(rev.Verdict)), rev.Dismissed)
				for _, f := range rev.Findings {
					fmt.Fprintf(w, "  %s %s blocking=%t since round %d", f.Key, f.State, f.Blocking, f.Since)
					if f.FollowUp > 0 {
						fmt.Fprintf(w, " (round %d %s)", f.FollowUp, esc.Line(f.FollowUpSHA))
					}
					if f.Path != "" {
						fmt.Fprintf(w, " %s:%d", esc.Line(f.Path), f.Line)
					}
					fmt.Fprintln(w, " "+esc.Line(f.Text))
				}
			}
			for _, d := range r.Deliveries {
				fmt.Fprintf(w, "delivery %s complete=%t uncertain=%t in-flight=%t %s\n", esc.Line(d.Plugin), d.Complete, d.Uncertain, d.InFlight, esc.Line(d.Status))
			}
			for _, gap := range r.Partial {
				fmt.Fprintln(w, "partial: "+esc.Line(gap))
			}
		})
		return nil
	}}
	c.Flags().StringVar(&sha, "sha", "", "full hand-in SHA")
	c.Flags().StringVar(&uuid, "uuid", "", "select one task run by UUID")
	return c
}

func (a *app) dismissCmd() *cobra.Command {
	var sha, finding, reason string
	c := &cobra.Command{Use: "dismiss <id>/<reader>", Short: "Dismiss a reader's FAIL on the sha it failed",
		Long: "Dismiss the FAIL a reader gave on the sha it failed: <id> is the task, <reader> the reader's seat as munsu ls shows it, and --sha the full sha of that round. Only the lead dismisses.", Args: a.pickArgs(1, 1), Annotations: opens(openWarn), GroupID: "review",
		Example: `# <sha> is the round's full sha, as munsu ls fix.login --json shows it
munsu dismiss fix.login/reviewer-2.r1 --sha <sha> -m "the loop it names is the retry the brief asks for"
munsu dismiss fix.login/reviewer-2.r1 --sha <sha> --finding F1 -m "intentional retry loop"`,
		RunE: func(c *cobra.Command, as []string) error {
			id, seat, err := task.Resolve(a.e, as[0])
			if err != nil {
				return err
			}
			r, err := task.DismissFinding(a.e, id, seat, sha, finding, reason)
			if err != nil {
				return err
			}
			a.emit(r, func(w io.Writer) {
				label := "FAIL dismissed"
				if r.Finding != "" {
					label = fmt.Sprintf("finding %s dismissed", r.Finding)
				}
				fmt.Fprintf(w, "%s %s\n", ui.Bold(id+"/"+seat), ui.Good(label))
				if r.Passed {
					fmt.Fprintf(w, "%s\n", ui.Good(fmt.Sprintf("round %d passed on %s", r.Round, r.Sha)))
				} else {
					fmt.Fprintf(w, "%s\n", ui.Dim(fmt.Sprintf("round %d still fails: %s", r.Round, strings.Join(r.Holding, ", "))))
				}
				fmt.Fprintf(w, "%s\n", ui.Dim("next: "+r.Next))
			})
			return nil
		}}
	c.Flags().StringVar(&sha, "sha", "", "the full sha the round reviewed")
	c.Flags().StringVar(&finding, "finding", "", "finding id from the reader's FAIL report to dismiss")
	c.Flags().StringVarP(&reason, "message", "m", "", "why the FAIL does not hold")
	return c
}

func (a *app) restartCmd() *cobra.Command {
	var fresh bool
	var harn string
	var pin func() (task.Pin, error)
	c := &cobra.Command{Use: "restart <id>/<seat>", Short: "Kill and respawn one seat",
		Long: "Kill and respawn the seat <seat> of task <id>: a new generation, its session resumed unless --fresh, that keeps its unread mail.", Args: a.pickArgs(1, 1), GroupID: "seat",
		Example: `munsu restart fix.login/soldier-1
munsu restart fix.login/soldier-1 --fresh
munsu restart fix.login/soldier-1 --harness claude`,
		RunE: func(c *cobra.Command, as []string) error {
			as, err := a.target(as, 1, "Restart which seat?", true, "")
			if err != nil {
				return err
			}
			p, err := pin()
			if err != nil {
				return err
			}
			if a.e.Seat != "" {
				return a.request(task.ManageReq{Kind: task.RequestManage, Verb: layout.VerbRestart, Target: as[0], Fresh: fresh, Harness: harn})
			}
			id, seat, err := task.Resolve(a.e, as[0])
			if err != nil {
				return err
			}
			if err := a.ready(); err != nil {
				return err
			}
			if err := a.spin("restarting "+id+"/"+seat, func() error { return task.RestartAt(c.Context(), a.e, id, seat, p, fresh, harn, "") }); err != nil {
				return err
			}
			a.emit(map[string]string{"restarted": id + "/" + seat}, func(w io.Writer) { fmt.Fprintf(w, "%s %s\n", ui.Bold(id+"/"+seat), ui.Good("restarted")) })
			a.next(inboxNext(id))
			return nil
		}}
	c.Flags().BoolVar(&fresh, "fresh", false, "start a new harness session")
	c.Flags().StringVar(&harn, "harness", "", "another harness from the role's list")
	pin = a.pinFlags(c)
	return c
}

// forkResult is fork --json.
type forkResult struct {
	Task        string `json:"task"`
	UUID        string `json:"uuid,omitempty"`
	Seat        string `json:"seat"`
	From        string `json:"from"`
	Tip         string `json:"tip"`
	Uncommitted int    `json:"uncommitted"`
	DryRun      bool   `json:"dry_run"`
}

func (a *app) forkCmd() *cobra.Command {
	var o task.ForkOpts
	var file string
	var pin func() (task.Pin, error)
	c := &cobra.Command{Use: "fork <id>/<seat> <new>", Short: "Start a task from a copy of a seat's conversation", Args: args(2, 2), GroupID: "task",
		Long: "Start task <new> with the project, layout and role prompts of task <id>, its seat <seat> starting from a copy of that seat's conversation on the same harness, model and effort, in its own tree and branch at the seat's latest commit. " +
			"The new task keeps the source's base, so review and delivery show the inherited commits too. Its brief is the source's unless -m or --brief gives one. The source task, its conversation, tree and branch stay as they are; uncommitted files are not carried. " +
			"The copy is taken when the new seat starts. Only the lead forks, and not while the seat is in a turn. It takes a pane writer the layout starts with, on a harness whose adapter has session_fork (claude and pi), and never queues the task.",
		Example: `munsu fork fix.login/soldier-1 fix.login-retry
munsu fork fix.login/soldier-1 fix.login-retry -m "try the other fix"
munsu fork fix.login/soldier-1 fix.login-retry --dry-run`,
		RunE: func(c *cobra.Command, as []string) error {
			o.ID = as[1]
			p, err := pin()
			if err != nil {
				return err
			}
			o.Pin, o.From = p, as[0]
			if file != "" {
				b, err := os.ReadFile(file)
				if err != nil {
					return fmt.Errorf("--brief %s: %w; pass a readable file, or the text with -m", file, errors.Unwrap(err))
				}
				o.Brief = string(b)
			}
			o.BriefGiven = file != "" || c.Flags().Changed("message")
			// A seat is refused by Fork before anything starts a watcher.
			if a.e.Seat == "" {
				id, seat, err := task.Resolve(a.e, as[0])
				if err != nil {
					return err
				}
				o.From = id + "/" + seat
				if err := a.readyOr(!o.DryRun); err != nil {
					return err
				}
			}
			var f *task.Forking
			err = a.spin(map[bool]string{true: "validating ", false: "forking "}[o.DryRun]+o.ID, func() (err error) {
				f, err = task.Fork(c.Context(), a.e, o)
				return err
			})
			if f == nil {
				return err
			}
			res := forkResult{Task: f.Task.ID, Seat: f.Seat, From: f.From, Tip: f.Tip, Uncommitted: f.Uncommitted, DryRun: o.DryRun}
			if !o.DryRun {
				res.UUID = f.Task.UUID
			}
			verb := map[bool]string{true: "would fork", false: "forked"}[o.DryRun]
			a.emit(res, func(w io.Writer) {
				fmt.Fprintf(w, "%s %s %s\n", ui.Bold(res.Task), ui.Good(verb), ui.Dim(fmt.Sprintf("from %s at %s, seat %s", res.From, res.Tip, res.Seat)))
			})
			// The task may run with a seat that did not start, which err names.
			if err == nil && !o.DryRun {
				a.next(inboxNext(res.Task))
			}
			return err
		}}
	c.Flags().StringVarP(&o.Brief, "message", "m", "", "the new task's text; default: the source's")
	c.Flags().StringVar(&file, "brief", "", "read the new task's text from a file")
	c.Flags().BoolVar(&o.DryRun, "dry-run", false, "run the checks and write nothing")
	c.MarkFlagsMutuallyExclusive("message", "brief")
	pin = a.pinFlags(c)
	return c
}

// stopResult is stop --json.
type stopResult struct {
	AlreadyStopped  bool              `json:"already_stopped"`
	Applied         []string          `json:"applied"`
	Deleted         []task.Deleted    `json:"deleted"`
	Detached        []task.Detached   `json:"detached"`
	DryRun          bool              `json:"dry_run"`
	Dropped         []task.Dropped    `json:"dropped"`
	Kept            []task.Kept       `json:"kept"`
	Notices         []plugin.Notice   `json:"notices"`
	PendingApply    []string          `json:"pending_apply"`
	Reparented      map[string]string `json:"reparented"`
	Stopped         string            `json:"stopped"`
	StoppedChildren []string          `json:"stopped_children"`
	Stuck           []string          `json:"stuck"`
	Switched        string            `json:"switched"`
	Unpassed        []string          `json:"unpassed"`
	Unread          []task.Unread     `json:"unread"`
}

func (a *app) stopCmd() *cobra.Command {
	var o task.StopOpts
	c := &cobra.Command{Use: "stop <id>", Short: "Retire a seat or a task", Long: "Retire the task <id>, or with --seat one dynamic seat of it.", Args: a.pickArgs(1, 1), GroupID: "task",
		Example: `munsu stop fix.login
# retire one dynamic seat
munsu stop fix.api --seat soldier-2
# see what a stop would stop and delete, stopping and deleting nothing
munsu stop fix.login --children stop --dry-run
# drop this task's unmerged work and uncommitted changes and stop its live children; a child's needs munsu stop <child> --discard first
munsu stop fix.login --discard --children stop`,
		RunE: func(c *cobra.Command, as []string) error {
			as, err := a.target(as, 1, "Stop which task?", false, "")
			if err != nil {
				return err
			}
			if a.e.Seat != "" {
				return a.request(task.ManageReq{Kind: task.RequestManage, Verb: layout.VerbStop, Target: as[0], Seat: o.Seat, DryRun: o.DryRun, Discard: o.Discard, Children: string(o.Children)})
			}
			r, err := task.Stop(c.Context(), a.e, as[0], o)
			if a.tty || err != nil {
				a.e.PrintNotices(r.Notices)
			}
			if err != nil {
				// The error names the child tasks the stop stopped.
				for _, l := range r.Lines(false) {
					if !l.Child {
						a.warn(strings.TrimSpace(l.Subject + " " + l.Text))
					}
				}
				return err
			}
			what := as[0]
			if o.Seat != "" {
				what += "/" + o.Seat
			}
			reparented := map[string]string{}
			maps.Copy(reparented, r.Reparented)
			res := stopResult{Stopped: what, AlreadyStopped: r.Already, Applied: nonNil(r.Applied), PendingApply: nonNil(r.Pending),
				StoppedChildren: nonNil(slices.Sorted(slices.Values(r.Stopped))), Deleted: nonNil(r.Deleted), Kept: nonNil(r.Kept),
				Reparented: reparented, Unread: nonNil(r.Unread), DryRun: o.DryRun, Notices: jsonNotices(r.Notices), Unpassed: nonNil(r.Unpassed), Stuck: nonNil(r.Stuck),
				Switched: r.Switched, Dropped: nonNil(r.Dropped), Detached: nonNil(r.Detached)}
			lines := func(w io.Writer, dry bool) {
				for _, l := range r.Lines(dry) {
					text := map[bool]func(string) string{true: ui.Warn, false: ui.Dim}[l.Warn](l.Text)
					if l.Subject != "" {
						text = ui.Bold(l.Subject) + " " + text
					}
					fmt.Fprintln(w, text)
				}
			}
			a.emit(res, func(w io.Writer) {
				if o.DryRun && !r.Already {
					fmt.Fprintf(w, "%s %s\n", ui.Bold(what), ui.Warn("would stop"))
					lines(w, true)
					fmt.Fprintf(w, "%s %s\n", ui.Dim("dry run: nothing stopped, deleted or handed off, and the cwd check runs only on the real stop; run it with"), o.Typed(as[0]))
					return
				}
				// A stop that finds its task moved by another still lists what it did before.
				if r.Already {
					fmt.Fprintf(w, "%s %s\n", ui.Bold(what), ui.Dim("already stopped"))
					if len(r.Applied) > 0 {
						fmt.Fprintln(w, ui.Dim("the pending stop apply of "+strings.Join(r.Applied, ", ")+" ran"))
					}
					if len(r.Pending) > 0 {
						fmt.Fprintf(w, "%s %s\n", ui.Warn("the stop apply of "+strings.Join(r.Pending, ", ")+" is pending, and the real stop runs it; run it with"), o.Typed(as[0]))
					}
				} else {
					fmt.Fprintf(w, "%s %s\n", ui.Bold(what), ui.Good("stopped"))
				}
				lines(w, false)
			})
			switch {
			case o.DryRun:
			case len(r.Pending) > 0:
				a.next(o.Typed(as[0]))
			case len(r.Stopped) > 0:
				a.next("munsu ls")
			default:
				a.next("munsu ls " + as[0])
			}
			return nil
		}}
	c.Flags().StringVar(&o.Seat, "seat", "", "retire one dynamic seat")
	c.Flags().BoolVar(&o.Discard, "discard", false, "drop unmerged work and writers' uncommitted changes")
	c.Flags().StringVar((*string)(&o.Children), "children", "", "with live children: stop them too, or reparent them to the root task's lead")
	c.Flags().BoolVar(&o.DryRun, "dry-run", false, "run the checks before the kills and print what would be stopped and deleted, stopping and deleting nothing; the cwd check runs only on the real stop, and a --seat dry run in a clone task fetches the hand-in branch into the primary")
	return c
}

func (a *app) attachCmd() *cobra.Command {
	return &cobra.Command{Use: "attach <id>/<seat>", Short: "Open a seat's pane", Args: a.pickArgs(1, 1), GroupID: "seat",
		Long: "Open a seat's pane in your terminal: tmux attaches your terminal to it, herdr and rex focus it. It neither holds the seat nor tells anyone. For a seat other than the lead, the watcher may still ring the pane while you type: run munsu hold <id>/<seat> first, and munsu hold --off <id>/<seat> after. <seat> may name a pane munsu observe shows, which attach opens while the process it claimed runs there.",
		Example: `munsu attach fix.login/soldier-1
munsu attach fix.login/claude`,
		RunE: func(_ *cobra.Command, as []string) error {
			as, err := a.target(as, 1, "Attach to which seat?", true, "")
			if err != nil {
				return err
			}
			id, seat, err := task.Resolve(a.e, as[0])
			if err != nil {
				return err
			}
			t, err := task.Load(a.e, id)
			if err != nil {
				return err
			}
			tag := id + "/" + seat
			at := pane.SeatAddr(tag)
			if o, err := t.Observed(seat); err == nil {
				return a.attachObserved(tag, o)
			}
			if c := t.Lead.Chat(); seat == "lead" && c != "" {
				return &refusal.Refusal{Why: "the lead of task " + id + " is chat " + c + " of the workbench, which has no pane", Step: "open it in the workbench"}
			}
			if seat == "lead" {
				if at = t.Lead; at.IsZero() {
					return fmt.Errorf("task %s has no lead pane recorded; see the task with munsu ls %s", id, id)
				}
			} else if err := t.NotSpawned(seat); err != nil {
				return err
			} else if t.Headless(seat) {
				return fmt.Errorf("seat %s runs headless and has no pane; read its run's output in %s and its stderr in %s, or see it with munsu ls %[1]s", tag, t.SeatDir(seat).HeadlessOut(), t.SeatDir(seat).HeadlessErr())
			}
			h, err := a.e.Host(t.Host)
			if err != nil {
				return err
			}
			ss := t.SeatDir(seat).Read()
			ident, noIdent := ss.Ident, ss.IdentErr != nil
			dead := func() error { return a.e.DeadSeat(t, seat, h, at, ss, a.ready) }
			if h.Can().Terminal && !a.terminal {
				noTerminal := fmt.Errorf("munsu attach on %s needs a terminal; read the seat's screen with munsu ls %s/%s, or talk to it with munsu send %[2]s/%[3]s TEXT, or run munsu attach %[2]s/%[3]s from a terminal", t.Host, id, seat)
				if seat == "lead" {
					noTerminal = fmt.Errorf("munsu attach on %s needs a terminal; run munsu attach %s/lead from one", t.Host, id)
					switch _, err := h.AttachCmd(at, ident); {
					case err == nil:
						return noTerminal
					case !errors.Is(err, pane.ErrGone):
						return err
					}
				} else {
					// Alive, starting, dead and ended are ls's states: a dead seat keeps its step
					// even when its pane stays.
					if noIdent || h.Alive(at, ident) == proc.Dead {
						return dead()
					}
					return noTerminal
				}
			}
			if err := h.Attach(at, ident); !errors.Is(err, pane.ErrGone) {
				return err
			}
			if seat == "lead" {
				return fmt.Errorf("the lead pane of task %s is gone: its process exited or its pane was closed; see the task with munsu ls %s", id, id)
			}
			return dead()
		}}
}

// attachObserved focuses observed pane tag, o, while the process it claimed runs in it.
func (a *app) attachObserved(tag string, o task.Observed) error {
	state, err := a.e.Watched(o)
	switch {
	case err != nil:
		return err
	case state == task.ObsGone:
		return fmt.Errorf("observed pane %s is gone: its pane closed or runs another process, and munsu never binds it again; drop it with munsu observe --off %[1]s", tag)
	}
	h, err := a.e.Host(o.Host)
	if err != nil {
		return err
	}
	if h.Can().Terminal && !a.terminal {
		return fmt.Errorf("munsu attach on %s needs a terminal; read the pane with munsu discover, or run munsu attach %s from a terminal", o.Host, tag)
	}
	return h.Attach(o.Pane, o.Ident)
}

func (a *app) watchCmd() *cobra.Command {
	var once bool
	c := &cobra.Command{Use: "watch", Short: "Run the watcher", Args: args(0, 0), Annotations: opens(openReport), GroupID: "admin",
		Example: `munsu watch
munsu watch --once`,
		Long: "Run the home's watcher in the foreground until SIGTERM, SIGHUP or Ctrl-C, logging to stderr. The service is the usual way to run it: munsu service install registers it with the real user's launchd or systemd --user, whatever HOME is, and its watcher logs to ~/.munsu/watch.log. Run munsu watch where no user manager should: CI, a container or a sandbox HOME. One watcher runs per home; another waits for watch.lock, and with --once runs no pass.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if a.e.Seat != "" {
				return errors.New("munsu watch runs outside a seat; the home's watcher service runs it; " + task.Step(a.e.Up(), "ask %s"))
			}
			// A watcher acts for every lead, whoever started it.
			a.caller.chat = ""
			a.env(a.e.Home, a.e.Config)
			end, err := watch.Run(cmd.Context(), a.e, once)
			if err == nil && end == watch.Held {
				holder, res := "another watcher", watchResult{}
				pid, ok, perr := beat.Holder(a.e.Home)
				if ok {
					holder, res.PID = fmt.Sprintf("watcher pid %d", pid), &pid
				}
				res.Note = holder + " holds " + a.e.Home.WatchLock() + ", so no pass ran"
				if perr != nil {
					res.Note += "; its pid is unknown: " + esc.OneLine(perr.Error())
				}
				a.emit(res, func(w io.Writer) { lipgloss.Fprintln(w, ui.Dim(res.Note)) })
				return nil
			}
			if err != nil || !a.tty {
				return err
			}
			lipgloss.Fprintln(a.out, watchEnd(end))
			return nil
		}}
	c.Flags().BoolVar(&once, "once", false, "run one pass")
	return c
}

// watchResult is watch --json of a watcher that ran no pass; PID is the holder's when watch.pid
// names it.
type watchResult struct {
	Note string `json:"note"`
	PID  *int   `json:"pid,omitempty"`
	Ran  bool   `json:"ran"`
}

func watchEnd(end watch.End) string {
	if end == watch.Ran {
		return ui.Good("watcher ran one pass")
	}
	return ui.Dim("the watcher stopped on a signal")
}

func (a *app) execSeatCmd() *cobra.Command {
	return &cobra.Command{Use: "exec-seat <task> <seat>", Hidden: true, Args: args(2, 2),
		RunE: func(_ *cobra.Command, as []string) error { return task.ExecSeat(a.e, as[0], as[1]) }}
}

// pickArgs is args(lo, hi), except that the lead on a TTY may leave out the first argument,
// the target, and pick it with target.
func (a *app) pickArgs(lo, hi int) cobra.PositionalArgs {
	return func(c *cobra.Command, as []string) error {
		if len(as) == lo-1 && a.prompt && a.caller.seat == "" {
			return nil
		}
		return args(lo, hi)(c, as)
	}
}

func (a *app) target(as []string, n int, title string, seats bool, id string) ([]string, error) {
	if len(as) == n {
		return as, nil
	}
	s, err := a.snapshot(id, "", snapshot.In{})
	if err != nil {
		return nil, err
	}
	var opts []huh.Option[string]
	for _, t := range s.Tasks {
		if !seats {
			opts = append(opts, huh.NewOption(fmt.Sprintf("%s  (%s, %s)", t.ID, t.Layout, t.Project), t.ID))
		}
		for _, sv := range t.Seats {
			if seats && sv.State != snapshot.SeatRetired {
				notes := []string{string(sv.State), snapshot.Label(a.labels(), sv.Role)}
				if sv.Hold {
					notes = append(notes, "on hold")
				}
				if sv.Held > 0 {
					notes = append(notes, fmt.Sprintf("%d held", sv.Held))
				}
				opts = append(opts, huh.NewOption(fmt.Sprintf("%s/%s  (%s)", t.ID, sv.Name, strings.Join(notes, ", ")), t.ID+"/"+sv.Name))
			}
		}
	}
	if len(opts) == 0 {
		return nil, errors.New("nothing to pick: no live task has a seat; " + snapshot.StartOne)
	}
	var v string
	err = huh.NewForm(huh.NewGroup(huh.NewSelect[string]().Title(title).Options(opts...).Value(&v))).
		WithAccessible(a.accessible).WithInput(a.in).WithOutput(a.out).Run()
	return append([]string{v}, as...), err
}

// spin runs f under a spinner on a TTY, holding the warnings f raises until it ends. f
// must read a.e inside, so it gets the held Warn. It only draws frames: a bubbletea program
// would query the terminal, and a fast f leaves the replies on the shell's line.
func (a *app) spin(title string, f func() error) error {
	if !a.tty {
		return f()
	}
	var held []string
	warnf := a.e.Warn
	a.e.Warn = func(s string) { held = append(held, s) }
	a.draw = &sync.Mutex{}
	defer func() { a.e.Warn, a.draw = warnf, nil }()
	done := make(chan error, 1)
	go func() { done <- f() }()
	sp := spinner.MiniDot
	tick := time.NewTicker(sp.FPS)
	defer tick.Stop()
	for i := 0; ; i++ {
		a.draw.Lock()
		lipgloss.Fprint(a.out, "\r"+ui.Good(sp.Frames[i%len(sp.Frames)])+" "+title)
		a.draw.Unlock()
		select {
		case err := <-done:
			fmt.Fprint(a.out, "\r\x1b[K")
			for _, s := range held {
				warnf(s)
			}
			return err
		case <-tick.C:
		}
	}
}
