package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

const (
	// askWait bounds one machine's whole answer to an offer or a lookup.
	askWait = 20 * time.Second
	// askAtOnce is how many machines are asked at a time.
	askAtOnce = 4
	// maxReply is the most output read from a remote munsu.
	maxReply = 1 << 20
	// maxRemote bounds the remote command, which holds the brief: Linux takes no single argument
	// of 128 KiB or more.
	maxRemote = 120 << 10
)

// The states of a candidate, and the outcomes of a dispatch that are not a run's state.
const (
	candidateEligible   = "eligible"
	candidateIneligible = "not eligible"
	outcomeStarted      = "started"
	outcomeRefused      = "refused"
	outcomeUnknown      = "unknown"
)

// candidate is one machine's answer. It is unknown, and so not eligible, when no offer was read.
type candidate struct {
	Machine string   `json:"machine"`
	State   string   `json:"state"`
	Reasons []string `json:"reasons"`
	Notes   []string `json:"notes"`
	Offer   *offer   `json:"offer,omitempty"`
}

// dispatched is what became of the one start sent. Check is the command that finds the run by its
// UUID on the machine that decides, as no record of the dispatch is kept here.
type dispatched struct {
	Task    string   `json:"task"`
	UUID    string   `json:"uuid"`
	Machine string   `json:"machine"`
	Outcome string   `json:"outcome"`
	Seats   []string `json:"seats,omitempty"`
	Blocked []string `json:"blocked,omitempty"`
	Error   string   `json:"error,omitempty"`
	Check   string   `json:"check"`
}

type dispatchOpts struct {
	id, project, brief, layout, harness, on string
	want                                    wanted
}

func (o dispatchOpts) offerArgs() []string {
	return append([]string{"offer", "--json", "--project", o.project}, o.choices()...)
}

func (o dispatchOpts) startArgs(uuid string) []string {
	return append([]string{"start", o.id, "--json", "--wait=false", "--uuid", uuid, "--project", o.project, "-m", o.brief}, o.choices()...)
}

func (o dispatchOpts) choices() (as []string) {
	if o.layout != "" {
		as = append(as, "--layout", o.layout)
	}
	if o.harness != "" {
		as = append(as, "--harness", o.harness)
	}
	return as
}

func (o dispatchOpts) check(e task.Env) error {
	if err := task.ValidateID(o.id); err != nil {
		return err
	}
	var known []string
	for _, c := range (&harness.Adapter{}).Capabilities(false) {
		known = append(known, c.Name)
	}
	for _, n := range o.want.needs {
		if !slices.Contains(known, n) {
			return fmt.Errorf("no capability %q; --need takes %s", n, strings.Join(known, ", "))
		}
	}
	switch {
	case o.project == "":
		return errors.New("a dispatch names its project, as each machine records its own; pass --project")
	case strings.TrimSpace(o.brief) == "":
		return errors.New("a dispatch starts a new task; give it a brief with -m TEXT")
	case o.want.mode != "" && o.want.mode != harness.ModePane && o.want.mode != harness.ModeHeadless:
		return fmt.Errorf("--mode is %s or %s", harness.ModePane, harness.ModeHeadless)
	case strings.ContainsRune(strings.Join(o.startArgs(""), ""), 0):
		return errors.New("a command line cannot carry a NUL byte; take it out of the text")
	case len(e.Config.Machines) == 0:
		return errors.New("config.yaml names no machines; map names to SSH hosts under its machines key")
	}
	argv := sshArgv("", o.startArgs(task.NewUUID()))
	if len(argv[len(argv)-1]) > maxRemote {
		return fmt.Errorf("the brief is too long for a remote command line, which takes %d KiB; put it in a file on the machine and run munsu machine <name> -- start %s --brief FILE", maxRemote>>10, o.id)
	}
	return nil
}

func (a *app) dispatchCmd() *cobra.Command {
	var o dispatchOpts
	c := &cobra.Command{Use: "dispatch <id>", GroupID: "task", Args: args(1, 1),
		Short: "Compare machines for a new task, or start it on one",
		Long: "Compare the machines config.yaml names for new task <id>, or start it on one. Without --on it asks each machine for an offer and starts nothing. " +
			"With --on it asks that machine again and, if it is eligible, starts the task there once. It never picks a machine, tries another or retries.\n\n" +
			"The brief is part of the remote command line, where other users of either host may read it: put no secret in it.",
		Example: `# compare the machines; nothing starts
munsu dispatch fix.login --project app -m "fix the login redirect"
# only where the seats run headless and report their cost
munsu dispatch fix.login --project app -m "fix the login redirect" --mode headless --need cost
# start it on the one you choose
munsu dispatch fix.login --project app -m "fix the login redirect" --on builder`,
		RunE: func(c *cobra.Command, as []string) error {
			if err := a.leadOnly("dispatch a task"); err != nil {
				return err
			}
			o.id = as[0]
			if err := o.check(a.e); err != nil {
				return err
			}
			if c.Flags().Changed("on") {
				return a.dispatchOn(c.Context(), o)
			}
			var cs []candidate
			if err := a.spin("asking the machines", func() error { cs = a.askAll(c.Context(), o); return nil }); err != nil {
				return err
			}
			a.emit(cs, func(w io.Writer) {
				rows := make([][]string, len(cs))
				for i, c := range cs {
					kind := map[string]ui.Kind{candidateEligible: ui.OK, candidateIneligible: ui.Failed}
					k, ok := kind[c.State]
					if !ok {
						k = ui.Warning
					}
					rows[i] = []string{esc.OneLine(c.Machine), ui.Mark(k, c.State), strings.Join(append(slices.Clone(c.Reasons), c.Notes...), "; ")}
				}
				fmt.Fprintln(w, a.r().Table([]string{"MACHINE", "STATE", "WHY"}, rows))
				fmt.Fprintln(w, ui.Dim("offers are advisory and nothing started; choose a machine with --on NAME"))
			})
			return nil
		}}
	c.Flags().StringVarP(&o.brief, "message", "m", "", "the task text; other users of either host may read it")
	c.Flags().StringVar(&o.project, "project", "", "project name, as each machine's own config.yaml records it")
	c.Flags().StringVar(&o.layout, "layout", "", "layout name; default: the machine's for the project")
	c.Flags().StringVar(&o.harness, "harness", "", "harness for roles that set none")
	c.Flags().StringArrayVar(&o.want.needs, "need", nil, "a capability every launched role's harness must support (repeatable); see munsu harness capabilities")
	c.Flags().StringVar(&o.want.mode, "mode", "", "require the launched roles to run in this mode, pane or headless")
	c.Flags().StringVar(&o.on, "on", "", "start the task on this machine, once, if it is eligible")
	return c
}

func (a *app) askAll(ctx context.Context, o dispatchOpts) []candidate {
	names := slices.Sorted(maps.Keys(a.e.Config.Machines))
	cs, slots := make([]candidate, len(names)), make(chan struct{}, askAtOnce)
	var wg sync.WaitGroup
	for i, n := range names {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			cs[i] = a.ask(ctx, n, o)
		})
	}
	wg.Wait()
	return cs
}

func (a *app) ask(ctx context.Context, name string, o dispatchOpts) candidate {
	c := candidate{Machine: name, State: outcomeUnknown, Reasons: []string{}, Notes: []string{}}
	host, err := a.machineHost(name)
	if err != nil {
		c.State, c.Reasons = candidateIneligible, []string{err.Error()}
		return c
	}
	r := a.remote(ctx, host, o.offerArgs(), cmp.Or(a.askWait, askWait))
	if r.err != nil {
		c.Reasons = []string{"it gave no offer: " + r.why()}
		return c
	}
	var of offer
	if err := decodeRemote(r.out, &of); err != nil || of.At.IsZero() || of.Project != o.project {
		c.Reasons = []string{"its answer is not an offer for project " + o.project}
		return c
	}
	reasons, notes := of.judge(o.want)
	c.Offer, c.Reasons, c.Notes, c.State = &of, nonNil(reasons), nonNil(notes), candidateEligible
	if len(reasons) > 0 {
		c.State = candidateIneligible
	}
	return c
}

func (a *app) dispatchOn(ctx context.Context, o dispatchOpts) error {
	host, err := a.machineHost(o.on)
	if err != nil {
		return err
	}
	var c candidate
	if err := a.spin("asking "+o.on, func() error { c = a.ask(ctx, o.on, o); return nil }); err != nil {
		return err
	}
	if c.State != candidateEligible {
		return &refusal.Refusal{Why: fmt.Sprintf("machine %s is %s, so nothing was started: %s", o.on, c.State, strings.Join(c.Reasons, "; ")),
			Step: "run munsu dispatch without --on to compare the machines"}
	}
	d := dispatched{Task: o.id, UUID: task.NewUUID(), Machine: o.on}
	d.Check = fmt.Sprintf("munsu machine %s -- ls %s --uuid %s", task.ShellArg(o.on), o.id, d.UUID)
	// Said before the start: an interrupt ends this munsu, and then nothing else names the run.
	fmt.Fprintf(a.err, "starting %s on %s; if this is cut short, find out what happened with %s\n", o.id, o.on, d.Check)
	if err := a.spin("starting "+o.id+" on "+o.on, func() error { a.launch(ctx, host, o, &d); return nil }); err != nil {
		return err
	}
	a.emit(d, func(w io.Writer) {
		what := strings.Join(append(slices.Clone(d.Seats), d.Blocked...), ", ")
		fmt.Fprintln(w, ui.Bold(d.Task), d.Outcome, "on", d.Machine, ui.Dim(what))
	})
	switch {
	case d.Outcome == outcomeUnknown:
		return &refusal.Refusal{Why: fmt.Sprintf("munsu cannot tell whether %s started task %s: %s", d.Machine, d.Task, d.Error),
			Step: "before you dispatch it again anywhere, run " + d.Check + ", as a second dispatch does not stop this one"}
	case d.Error != "":
		return fmt.Errorf("task %s is %s on %s: %s", d.Task, d.Outcome, d.Machine, d.Error)
	}
	return nil
}

// launch sends the start once and sets d to what became of it. A start result means it started or
// queued, whatever the exit status. Without one the run is looked up once by its UUID, and only
// munsu's own error with no such run there is a refusal.
func (a *app) launch(ctx context.Context, host string, o dispatchOpts, d *dispatched) {
	r := a.remote(ctx, host, o.startArgs(d.UUID), cmp.Or(a.dispatchWait, startWait))
	if r.err != nil {
		d.Error = r.why()
	}
	var res struct {
		Task, UUID, State string
		Seats, Blocked    []string
	}
	if decodeRemote(r.out, &res) == nil && res.Task == d.Task && res.UUID == d.UUID && (res.State == outcomeStarted || res.State == task.RunQueued) {
		d.Outcome, d.Seats, d.Blocked = res.State, res.Seats, res.Blocked
		return
	}
	d.Error = cmp.Or(d.Error, "its answer is not a start result")
	d.Outcome = outcomeUnknown
	look := a.remote(ctx, host, []string{"ls", d.Task, "--json", "--uuid", d.UUID}, cmp.Or(a.askWait, askWait))
	var run task.FoundRun
	if look.err != nil {
		d.Error += "; the lookup failed: " + look.why()
		return
	}
	if decodeRemote(look.out, &run) != nil || run.ID != d.Task || run.UUID != d.UUID {
		d.Error += "; the lookup's answer is not a run"
		return
	}
	_, refused := r.munsuError()
	switch run.State {
	case task.RunLive:
		d.Outcome = outcomeStarted
	case task.RunQueued, task.RunFailed, task.RunStopped:
		d.Outcome = run.State
	case task.RunAbsent:
		if refused {
			d.Outcome = outcomeRefused
		} else {
			d.Error += "; no such run was there just after"
		}
	default:
		d.Error += "; the lookup found it " + run.State
	}
}

// reply is what a remote munsu wrote and how its ssh ended.
type reply struct {
	out, stderr []byte
	err         error
}

// remote runs munsu with args on host and waits at most wait.
func (a *app) remote(ctx context.Context, host string, args []string, wait time.Duration) (r reply) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	r.err = heldStdin(func(in *os.File) (err error) {
		r.out, r.stderr, err = proc.Capture(ctx, sshArgv(host, args), a.environ, in, maxReply, time.Second)
		return err
	})
	if r.err != nil && ctx.Err() != nil {
		r.err = fmt.Errorf("no answer within %s", ui.Dur(wait))
	}
	return r
}

// munsuError is the error the remote munsu itself ended with: the JSON object that ends its
// stderr, on an exit status that is neither ssh's 255 nor a shell's.
func (r reply) munsuError() (string, bool) {
	if code, ok := proc.ExitCode(r.err); !ok || code <= 0 || code >= 126 {
		return "", false
	}
	i := bytes.LastIndex(append([]byte("\n"), r.stderr...), []byte("\n{\n"))
	if i < 0 {
		return "", false
	}
	var e struct{ Error string }
	if err := decodeRemote(r.stderr[i:], &e); err != nil || e.Error == "" {
		return "", false
	}
	return e.Error, true
}

func (r reply) why() string {
	if s, ok := r.munsuError(); ok {
		return s
	}
	if s := cleanRemote(string(r.stderr)); s != "" {
		return r.err.Error() + ": " + esc.Ends(s, 200, 200)
	}
	return r.err.Error()
}

// cleanRemote is remote text on one line with no control or text-direction character.
func cleanRemote(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return -1
		}
		return r
	}, esc.OneLine(s))
}

// decodeRemote decodes the one JSON object data holds into v, each string through cleanRemote.
func decodeRemote(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("more than one JSON value")
	}
	var clean func(any) any
	clean = func(x any) any {
		switch x := x.(type) {
		case string:
			return cleanRemote(x)
		case []any:
			for i := range x {
				x[i] = clean(x[i])
			}
		case map[string]any:
			out := make(map[string]any, len(x))
			for k, e := range x {
				out[cleanRemote(k)] = clean(e)
			}
			return out
		}
		return x
	}
	b, err := json.Marshal(clean(m))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
