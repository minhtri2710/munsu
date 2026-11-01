package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"charm.land/bubbles/v2/spinner"
	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/minhtri2710/munsu/internal/watch"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.yaml.in/yaml/v3"
)

// startWait is how long a lead start that waits blocks for its task's first message.
const startWait = 5 * time.Minute

// startWaits reports whether a lead start waits: --wait decides when given, else a council
// layout does.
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
			v = dur(d)
		}
		switch {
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
	c := &cobra.Command{Use: "start <id>",
		Short: "Create or resume a task", Args: args(1, 1),
		RunE: func(c *cobra.Command, as []string) error {
			o.ID = as[0]
			waitSet, timeoutSet := c.Flags().Changed("wait"), c.Flags().Changed("timeout")
			seatWait := "start in a seat is a request and never waits; the doorbell rings when its result lands, or read it with munsu inbox --wait"
			switch {
			case a.e.Seat != "" && waitSet && wait:
				return errors.New(seatWait)
			case o.DryRun && waitSet && wait:
				return errors.New("--wait cannot run with --dry-run: a dry run starts nothing to wait on; drop --wait")
			case a.e.Seat != "" && timeoutSet:
				return errors.New(seatWait + " --timeout " + dur(timeout))
			case o.DryRun && timeoutSet:
				return errors.New("--timeout has nothing to bound with --dry-run; drop --timeout")
			case waitSet && !wait && timeoutSet:
				return errors.New("--timeout has nothing to bound with --wait=false; drop one of them")
			case timeout < 0:
				// The step drops --timeout, so no --wait or --timeout refusal meets it, whatever the task.
				c.Flags().Lookup("timeout").Changed = false
				return fmt.Errorf("--timeout %s is negative; run %s", dur(timeout), a.startAgain(c, as[0]))
			}
			o.Gate = func(t *task.Task) error {
				if t.Parent != "" {
					parented := fmt.Sprintf("task %s has a parent; its results land in the inbox of %s, not a box start can wait on; drop ", t.ID, plugin.Strip(t.Parent))
					switch {
					case waitSet && wait:
						return errors.New(parented + "--wait")
					case timeoutSet:
						return errors.New(parented + "--timeout")
					}
				} else if timeoutSet && !startWaits(c, wait, t.Layout) {
					return fmt.Errorf("layout %s does not wait by default; run %s", t.Layout.Name, a.startAgain(c, o.ID, "--wait"))
				}
				return nil
			}
			if file != "" {
				b, err := os.ReadFile(file)
				if err != nil {
					return fmt.Errorf("--brief %s: %w; pass a readable file, or the text with -m", file, errors.Unwrap(err))
				}
				o.Brief = string(b)
			}
			o.BriefGiven = file != "" || c.Flags().Changed("message")
			if a.e.Seat != "" {
				req := map[string]any{"kind": "start", "id": o.ID, "layout": o.Layout, "text": o.Brief, "project": o.Project, "brief_given": o.BriefGiven}
				if o.DryRun {
					req["dry_run"] = true // a seat request has no dry run: the watcher's strict decode refuses it
				}
				if o.Harness != "" {
					req["harness"] = o.Harness
				}
				return a.request(req)
			}
			o.Again = a.startAgain(c, o.ID)
			if o.Project == "" && strings.TrimSpace(o.Brief) != "" {
				o.Project, _, _ = a.repoProject()
			}
			if a.prompt {
				o.Pick = a.pick
			}
			if err := a.ready(); err != nil {
				return err
			}
			var t *task.Task
			err := a.spin(map[bool]string{true: "validating ", false: "starting "}[o.DryRun]+o.ID, func() (err error) {
				t, err = task.Start(a.e, o)
				return err
			})
			if err != nil && (t == nil || o.DryRun) {
				return err
			}
			verb := map[bool]string{true: "started", false: "resumed"}[strings.TrimSpace(o.Brief) != ""]
			if o.DryRun {
				verb = "valid"
			}
			seats := t.Spawns()
			if seats == nil {
				seats = []string{}
			}
			res := map[string]any{"task": t.ID, "layout": t.Layout.Name, "seats": seats, "state": verb}
			line := func(w io.Writer) {
				fmt.Fprintf(w, "%s %s %s %s\n", ui.Bold(t.ID), ui.Good(verb), ui.Dim("layout "+t.Layout.Name+":"), cmp.Or(strings.Join(seats, ", "), "no seats"))
			}
			if err != nil {
				// The task runs, so stdout says what started and stderr what did not.
				a.emit(res, line)
				return err
			}
			next := "munsu inbox " + t.ID + " --wait --timeout " + dur(startWait)
			nextLine := func(w io.Writer) {
				fmt.Fprintf(w, "%s %s\n", ui.Dim("results land in your inbox, never in your pane; wait with"), next)
			}
			if o.DryRun || t.Parent != "" || !startWaits(c, wait, t.Layout) {
				switch {
				case o.DryRun:
				case t.Parent != "":
					res["result_to"] = t.Parent
				default:
					res["next"] = next
				}
				a.emit(res, func(w io.Writer) {
					line(w)
					switch {
					case o.DryRun:
					case t.Parent != "":
						fmt.Fprintf(w, "%s\n", ui.Dim("results land in the inbox of "+plugin.Strip(t.Parent)+", not yours; there is nothing here to wait on"))
					default:
						nextLine(w)
					}
				})
				return nil
			}
			notice, _, _, ok := t.CouncilNotice(a.e)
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
			fresh, err := a.waitInbox(a.e, t.ID, t.UUID, false, timeout, a.inboxPoll, true, pass)
			msgs := append(notices, fresh...)
			timedOut := errors.Is(err, task.ErrNoMessage)
			if err != nil && !timedOut && len(fresh) == 0 {
				return err
			}
			if msgs == nil {
				msgs = []task.Message{}
			}
			concluded := ok && slices.ContainsFunc(msgs, func(m task.Message) bool { return filepath.Base(m.Path) == notice })
			res["messages"] = msgs
			step, held := outcomeStep(t, msgs)
			// A wait that ended in an error on a task no longer live has no inbox left to wait on.
			gone := err != nil && !timedOut && task.CheckInbox(a.e, t.ID, t.UUID) != nil
			if gone {
				next = "munsu ls " + t.ID
			}
			if !concluded && !held {
				res["next"] = next
			}
			a.emit(res, func(w io.Writer) {
				switch {
				case timedOut:
					nextLine(w)
				case concluded:
					a.inboxView(w, fresh, false)
					fmt.Fprintf(w, "%s\n", ui.Dim("the council concluded; munsu stops "+t.ID+" now"))
				case held:
					a.inboxView(w, fresh, false)
					fmt.Fprintf(w, "%s\n", ui.Dim(step))
				case gone:
					a.inboxView(w, fresh, false)
					fmt.Fprintf(w, "%s\n", ui.Dim("see its record with "+next))
				default:
					a.inboxView(w, fresh, false)
					nextLine(w)
				}
			})
			if timedOut {
				return exitError{fmt.Errorf("no message arrived within %s; run munsu inbox %s --wait to keep waiting", dur(timeout), t.ID), exitTimeout}
			}
			return err
		}}
	c.Flags().StringVarP(&o.Brief, "message", "m", "", "the task text")
	c.Flags().StringVar(&file, "brief", "", "read the task text from a file")
	c.Flags().StringVar(&o.Layout, "layout", "", "layout name")
	c.Flags().StringVar(&o.Project, "project", "", "project name from config.yaml")
	c.Flags().StringVar(&o.Harness, "harness", "", "harness for roles that set none; default: the agent running munsu")
	c.Flags().BoolVar(&o.DryRun, "dry-run", false, "validate only")
	c.Flags().BoolVar(&wait, "wait", false, "wait for the task's first message, then print and ack it; default: on for a council layout, --wait=false opts out")
	c.Flags().DurationVar(&timeout, "timeout", startWait, "with a wait, give up after this long and exit 3")
	c.MarkFlagsMutuallyExclusive("message", "brief")
	return c
}

// outcomeStep reports whether msgs hold the outcome notice of t's latest such round, that round
// is the task's latest, and it passed or stalled, so that waiting on the inbox helps no more;
// step names what the lead does instead. A FAIL goes back to the hand-in seat, which hands in
// again, and a later round is already under way, so neither counts.
func outcomeStep(t *task.Task, msgs []task.Message) (step string, ok bool) {
	rs, _ := t.Rounds()
	var held task.Round
	for _, r := range rs {
		if slices.ContainsFunc(msgs, func(m task.Message) bool {
			b := filepath.Base(m.Path)
			return b == t.NoticeKey("decide", r.N) || b == t.NoticeKey("stalled", r.N)
		}) {
			held = r
		}
	}
	if held.N != len(rs) {
		return "", false
	}
	switch held.Outcome {
	case string(task.RoundPass):
		return fmt.Sprintf("round %d passed; integrate the passed sha %s as the notice says, then munsu stop %s", held.N, held.Sha, t.ID), true
	case string(task.RoundStalled):
		return fmt.Sprintf("round %d stalled; open a new round with munsu review %s, or munsu stop %s", held.N, t.ID, t.ID), true
	}
	return "", false
}

// pick asks the Human for the harness of the roles that set none, pausing the spinner it runs under.
func (a *app) pick(choices []string) (string, error) {
	if a.draw != nil {
		a.draw.Lock()
		defer a.draw.Unlock()
		fmt.Fprint(a.out, "\r\x1b[K")
	}
	var h string
	err := a.form(huh.NewSelect[string]().Title("Harness for the roles that set none").Options(huh.NewOptions(choices...)...).Value(&h))
	return h, err
}

// request writes a seat request for the watcher to validate and act on.
func (a *app) request(req map[string]any) error {
	data, err := yaml.Marshal(req)
	if err != nil {
		return err
	}
	name := task.NewUUID() + ".yaml"
	err = store.WriteFile(a.e.Home.Path("tasks", a.e.Task, "seats", a.e.Seat, "rw", "req", name), data, 0o600)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("MUNSU_TASK and MUNSU_SEAT name %s/%s, which is not a live seat; run this in a live seat's pane, or unset both to run it as the lead",
			plugin.Strip(a.e.Task), plugin.Strip(a.e.Seat))
	}
	if err != nil {
		return err
	}
	next := "munsu inbox --wait --timeout 5m"
	a.emit(map[string]string{"request": name, "next": next}, func(w io.Writer) {
		fmt.Fprintf(w, "%s %s %s%s\n", ui.Dim("request"), ui.Bold(name), ui.Good("sent"), ui.Dim("; the result lands in your inbox: "+next))
	})
	return nil
}

// ready refuses a lead call that would open a seat's pane while the home's watcher is not
// ready.
func (a *app) ready() error {
	if w, b := task.Readiness(a.e, time.Now()); w != task.WatcherReady {
		return fmt.Errorf("the home's watcher is %s, so munsu opens no seat pane; %s", w, stepClause(a.serviceStep(w, b)))
	}
	return nil
}

// serviceStep is task.ServiceStep for a watcher in state w, beat b, and this home's registration.
func (a *app) serviceStep(w string, b task.Beat) string {
	return task.ServiceStep(w, b.Ident.PID, a.registered())
}

// queued warns, as what waits, when the home's watcher is not ready, so what a command queued
// waits for it: the lead with the service step that makes it ready, a seat, which can run none,
// with what follows.
func (a *app) queued(what string) {
	w, b := task.Readiness(a.e, time.Now())
	if w == task.WatcherReady {
		return
	}
	step := "it moves once a watcher runs"
	if a.e.Seat == "" {
		step = stepClause(a.serviceStep(w, b))
	}
	a.warn(fmt.Sprintf("the home's watcher is %s, so %s for it; %s", w, what, step))
}

// registered is whether the file munsu service would own for this home exists. A home that does
// not exist has none, and its root is not created to find out. A service that cannot be resolved
// has none either, so the step is install, which reports why.
func (a *app) registered() bool {
	if _, err := os.Lstat(a.e.Home.Root); errors.Is(err, fs.ErrNotExist) {
		return false
	}
	s, err := a.svc()
	var reg string
	if err == nil {
		reg, err = s.Registration(a.e)
	}
	if err != nil {
		return false
	}
	_, err = os.Lstat(reg)
	return !errors.Is(err, fs.ErrNotExist)
}

// stepClause names a step of task.ServiceStep as a clause.
func stepClause(step string) string {
	if rest, ok := strings.CutPrefix(step, "munsu service "); ok {
		verb, _, _ := strings.Cut(rest, ",")
		return verb + " its service with " + step
	}
	return step
}

func (a *app) spawnCmd() *cobra.Command {
	var msg string
	c := &cobra.Command{Use: "spawn <id> <role>", Short: "Add a seat", Args: args(2, 2),
		RunE: func(_ *cobra.Command, as []string) error {
			if a.e.Seat != "" {
				return a.request(map[string]any{"kind": "spawn", "id": as[0], "role": as[1], "text": msg})
			}
			if err := a.ready(); err != nil {
				return err
			}
			var seat string
			err := a.spin("spawning "+as[1]+" in "+as[0], func() (err error) {
				seat, err = task.Spawn(a.e, as[0], as[1], msg, "lead", "")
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

func (a *app) sendCmd() *cobra.Command {
	var dry, steer bool
	c := &cobra.Command{Use: "send <to> <text|->", Short: "Send a message, or explain a route", Args: a.pickArgs(2, 2), Annotations: map[string]string{configOptional: configWarns},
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
				// A lone address is the target with the text forgotten, never the text; an
				// ambiguous bare seat is picked from its hits first.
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
					body, err = io.ReadAll(io.LimitReader(a.in, task.MaxBody+1))
				}
			}
			if err != nil {
				return err
			}
			why, err := task.Send(a.e, as[0], body, dry, steer)
			if err != nil {
				return err
			}
			res, note, held := map[string]any{"to": as[0], "route": why, "sent": !dry}, "", ""
			if !dry {
				if note = a.e.DeadNote(as[0]); note != "" {
					res["note"] = note
				}
				a.queued("the message waits")
				// The cap counts in the watcher, so a seat's send knows only what it holds now.
				if a.e.Seat != "" {
					if hs, _ := os.ReadDir(a.e.Home.Path("tasks", a.e.Task, "seats", a.e.Seat, "held")); len(hs) > 0 {
						res["held"] = len(hs)
						held = fmt.Sprintf("the mail cap holds %d of your messages until the lead releases them, and holds this one too if it is over the cap", len(hs))
					}
				}
			}
			a.emit(res, func(w io.Writer) {
				if dry {
					fmt.Fprintf(w, "%s %s\n", ui.Dim("route to "+as[0]+":"), why)
				} else {
					fmt.Fprintf(w, "%s to %s\n", ui.Good("sent"), ui.Bold(as[0]))
				}
				if note != "" {
					fmt.Fprintln(w, ui.Dim(note))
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

// inboxWait is how long inbox --wait blocks by default.
const inboxWait = 10 * time.Minute

// exitTimeout is the exit code of inbox --wait when nothing arrived; other errors exit 1.
const exitTimeout = 3

// exitError carries a distinct exit code through run.
type exitError struct {
	error
	code int
}

func (e exitError) Unwrap() error { return e.error }

func (a *app) inboxCmd() *cobra.Command {
	var all, wait bool
	var timeout time.Duration
	c := &cobra.Command{Use: "inbox [<id>]", Short: "Print and ack messages", Args: args(0, 1), Annotations: map[string]string{configOptional: configWarns},
		RunE: func(c *cobra.Command, as []string) error {
			id := strings.Join(as, "")
			// A seat's inbox ignores the id, so its steps never echo one.
			again := "munsu inbox"
			if id != "" && a.e.Seat == "" {
				again += " " + id
			}
			if all {
				again += " --all"
			}
			if !wait && c.Flags().Changed("timeout") {
				if err := task.CheckInbox(a.e, id, ""); err != nil {
					return fmt.Errorf("--timeout only applies with --wait; %w", err)
				}
				if timeout < 0 {
					timeout = inboxWait // a negative --timeout is refused, so the step carries the default
				}
				return fmt.Errorf("--timeout only applies with --wait; run %s --wait --timeout %s", again, dur(timeout))
			}
			if timeout < 0 {
				return fmt.Errorf("--timeout %s is negative; run %s --wait --timeout %s", dur(timeout), again, dur(inboxWait))
			}
			var msgs []task.Message
			var err error
			if wait {
				if a.e.Seat == "" && task.CheckInbox(a.e, id, "") == nil {
					a.queued("hand-ins and seat mail wait")
				}
				msgs, err = task.WaitInbox(a.e, id, "", all, timeout, a.inboxPoll, false, nil)
				if errors.Is(err, task.ErrNoMessage) {
					return exitError{fmt.Errorf("no message arrived within %s; run %s --wait again to keep waiting", timeout, again), exitTimeout}
				}
			} else {
				msgs, err = task.Inbox(a.e, id, all)
			}
			if err != nil && len(msgs) == 0 {
				return err
			}
			if msgs == nil {
				msgs = []task.Message{}
			}
			a.emit(msgs, func(w io.Writer) { a.inboxView(w, msgs, a.e.Seat == "" && id == "") })
			return err
		}}
	c.Flags().BoolVar(&all, "all", false, "include acked messages")
	c.Flags().BoolVar(&wait, "wait", false, "block until a message is unacked, then print and ack")
	c.Flags().DurationVar(&timeout, "timeout", inboxWait, "with --wait, give up after this long and exit 3")
	return c
}

// inboxView prints msgs as inbox does, under a header counting them; with tasks set, each title
// names its message's task.
func (a *app) inboxView(w io.Writer, msgs []task.Message, tasks bool) {
	r := a.r()
	out := []string{r.Header("inbox", count(len(msgs), "message")), ""}
	for _, m := range msgs {
		logical := strings.Split(m.Text, "\n")
		logical[len(logical)-1] = ui.Tilde(logical[len(logical)-1])
		// A line wider than the panel is left out of the body and put back whole in its row:
		// every other body line fits, so row 1+j of the panel, under its title row, is line j.
		var lines []string
		wide := map[int]string{}
		for i, l := range logical {
			for _, wl := range strings.Split(ui.WrapWords(l, r.W-4), "\n") {
				if i == 0 || i == len(logical)-1 {
					wl = ui.Dim(wl)
				}
				if lipgloss.Width(wl) > r.W-4 {
					wide[len(lines)], wl = wl, ""
				}
				lines = append(lines, wl)
			}
		}
		title := "from " + plugin.Strip(m.From)
		if tasks {
			title += ", task " + m.Task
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
	c := &cobra.Command{Use: "done [PASS|FAIL|BLOCKED]", Short: "Hand in, or end with a verdict", Args: args(0, 1), Annotations: map[string]string{configOptional: configWarns},
		RunE: func(_ *cobra.Command, as []string) error {
			if err := task.Done(a.e, strings.Join(as, ""), []byte(msg)); err != nil {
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
	c := &cobra.Command{Use: "status", Short: "Report your seat's progress in one line", Args: args(0, 0), Annotations: map[string]string{configOptional: configWarns},
		RunE: func(c *cobra.Command, _ []string) error {
			var p *int
			if c.Flags().Changed("percent") {
				p = &pct
			}
			if err := task.Status(a.e, msg, p); err != nil {
				return err
			}
			a.emit(map[string]bool{"status": true}, func(w io.Writer) { fmt.Fprintln(w, ui.Good("status recorded")+ui.Dim("; munsu ls shows it")) })
			return nil
		}}
	c.Flags().StringVarP(&msg, "message", "m", "", "what the seat is doing, one line")
	c.Flags().IntVar(&pct, "percent", 0, "how far along, 0 to 100")
	return c
}

func (a *app) reviewCmd() *cobra.Command {
	return &cobra.Command{Use: "review <id>", Short: "Open a new round on the hand-in head", Args: a.pickArgs(1, 1),
		RunE: func(_ *cobra.Command, as []string) error {
			as, err := a.target(as, 1, "Open a round on which task?", false, "")
			if err != nil {
				return err
			}
			if a.e.Seat != "" {
				return a.request(map[string]any{"kind": "manage", "verb": "review", "target": as[0]})
			}
			if err := a.ready(); err != nil {
				return err
			}
			var n int
			var sup task.Round
			err = a.spin("opening a round on "+as[0], func() (err error) {
				n, sup, err = task.Review(a.e, as[0], "")
				return err
			})
			if err != nil && n == 0 {
				return err
			}
			res := map[string]any{"task": as[0], "round": n}
			if sup.N > 0 {
				res["superseded"] = sup.N
			}
			a.emit(res, func(w io.Writer) {
				fmt.Fprintf(w, "%s round %d %s\n", ui.Bold(as[0]), n, ui.Good("opened"))
				if sup.N > 0 {
					fmt.Fprintf(w, "%s\n", ui.Dim(fmt.Sprintf("round %d ended %s, superseded by round %d", sup.N, sup.Outcome, n)))
				}
			})
			return err
		}}
}

func (a *app) restartCmd() *cobra.Command {
	var fresh bool
	var harn string
	c := &cobra.Command{Use: "restart <id>/<seat>", Short: "Kill and respawn one seat", Args: a.pickArgs(1, 1),
		RunE: func(_ *cobra.Command, as []string) error {
			as, err := a.target(as, 1, "Restart which seat?", true, "")
			if err != nil {
				return err
			}
			if a.e.Seat != "" {
				return a.request(map[string]any{"kind": "manage", "verb": "restart", "target": as[0], "fresh": fresh, "harness": harn})
			}
			id, seat, err := task.Resolve(a.e, as[0])
			if err != nil {
				return err
			}
			if err := a.ready(); err != nil {
				return err
			}
			if err := a.spin("restarting "+id+"/"+seat, func() error { return task.Restart(a.e, id, seat, fresh, harn, "") }); err != nil {
				return err
			}
			a.emit(map[string]string{"restarted": id + "/" + seat}, func(w io.Writer) { fmt.Fprintf(w, "%s %s\n", ui.Bold(id+"/"+seat), ui.Good("restarted")) })
			return nil
		}}
	c.Flags().BoolVar(&fresh, "fresh", false, "start a new harness session")
	c.Flags().StringVar(&harn, "harness", "", "another harness from the role's list")
	return c
}

func (a *app) stopCmd() *cobra.Command {
	var o task.StopOpts
	c := &cobra.Command{Use: "stop <id>", Short: "Retire a seat or a task", Args: a.pickArgs(1, 1),
		RunE: func(_ *cobra.Command, as []string) error {
			as, err := a.target(as, 1, "Stop which task?", false, "")
			if err != nil {
				return err
			}
			if a.e.Seat != "" {
				req := map[string]any{"kind": "manage", "verb": "stop", "target": as[0], "seat": o.Seat}
				// Never manageable: sent only so the watcher refuses them with the lead's step.
				if o.Discard {
					req["discard"] = true
				}
				if o.Children != "" {
					req["children"] = o.Children
				}
				if o.DryRun {
					req["dry_run"] = true // a seat request has no dry run: the watcher's strict decode refuses it
				}
				return a.request(req)
			}
			r, err := task.Stop(a.e, as[0], o)
			if a.tty || err != nil {
				a.e.PrintNotices(r.Notices)
			}
			kids := slices.Sorted(slices.Values(r.Stopped))
			if err != nil {
				for _, b := range r.Branches() {
					a.warn(b)
				}
				for _, k := range slices.Sorted(maps.Keys(r.Reparented)) {
					a.warn(k + " handed to " + r.Reparented[k])
				}
				for _, u := range r.Unread {
					a.warn(u.String())
				}
				return err
			}
			what := as[0]
			if o.Seat != "" {
				what += "/" + o.Seat
			}
			reparented := map[string]string{}
			maps.Copy(reparented, r.Reparented)
			res := map[string]any{"stopped": what, "already_stopped": r.Already, "applied": append([]string{}, r.Applied...), "pending_apply": append([]string{}, r.Pending...),
				"stopped_children": append([]string{}, kids...), "deleted": append([]task.Deleted{}, r.Deleted...), "kept": append([]task.Kept{}, r.Kept...),
				"reparented": reparented, "unread": append([]task.Unread{}, r.Unread...), "dry_run": o.DryRun, "notices": jsonNotices(r.Notices), "unpassed": append([]string{}, r.Unpassed...), "switched": r.Switched}
			a.emit(res, func(w io.Writer) {
				if o.DryRun && !r.Already {
					fmt.Fprintf(w, "%s %s\n", ui.Bold(what), ui.Warn("would stop"))
					for _, k := range kids {
						fmt.Fprintf(w, "%s %s\n", ui.Bold(k), ui.Dim("would stop with its parent"))
					}
					for _, d := range r.Deleted {
						fmt.Fprintln(w, ui.Dim(fmt.Sprintf("would delete branch %s at %s in %s", d.Branch, d.Sha, d.Repo)))
					}
					for _, k := range r.Kept {
						fmt.Fprintln(w, ui.Dim(fmt.Sprintf("would keep branch %s at %s in %s: %s's tree is on it, and a stop deletes only the branches munsu made", k.Branch, k.Sha, k.Repo, k.Seat)))
					}
					for _, k := range slices.Sorted(maps.Keys(reparented)) {
						fmt.Fprintf(w, "%s %s\n", ui.Bold(k), ui.Dim("would be handed to "+reparented[k]))
					}
					for _, u := range r.Unread {
						fmt.Fprintln(w, ui.Warn(u.Would()))
					}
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
				for _, k := range kids {
					fmt.Fprintf(w, "%s %s\n", ui.Bold(k), ui.Dim("stopped with its parent"))
				}
				for _, b := range r.Branches() {
					fmt.Fprintln(w, ui.Dim(b))
				}
				if r.Switched != "" {
					fmt.Fprintln(w, ui.Dim(r.Switched))
				}
				for _, k := range slices.Sorted(maps.Keys(reparented)) {
					fmt.Fprintf(w, "%s %s\n", ui.Bold(k), ui.Dim("handed to "+reparented[k]))
				}
				for _, u := range r.Unread {
					fmt.Fprintln(w, ui.Warn(u.String()))
				}
			})
			return nil
		}}
	c.Flags().StringVar(&o.Seat, "seat", "", "retire one dynamic seat")
	c.Flags().BoolVar(&o.Discard, "discard", false, "drop unmerged work and writers' uncommitted changes")
	c.Flags().StringVar(&o.Children, "children", "", "with live children: stop them too, or reparent them to the root task's lead")
	c.Flags().BoolVar(&o.DryRun, "dry-run", false, "run the checks before the kills and print what would be stopped and deleted, stopping and deleting nothing; the cwd check runs only on the real stop, and a --seat dry run in a clone task fetches the hand-in branch into the primary")
	return c
}

func (a *app) attachCmd() *cobra.Command {
	return &cobra.Command{Use: "attach <id>/<seat>", Short: "Take over a seat", Args: a.pickArgs(1, 1),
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
			h, err := a.e.Host(t.Host)
			if err != nil {
				return err
			}
			tag := id + "/" + seat
			if seat == "lead" {
				if tag = t.Lead; tag == "" {
					return fmt.Errorf("task %s has no lead pane recorded; see the task with munsu ls %s", id, id)
				}
			} else if err := t.NotSpawned(seat); err != nil {
				return err
			}
			var ident pane.Ident
			noIdent := store.ReadYAML(a.e.Home.Path("tasks", id, "seats", seat, "ident"), 1<<20, &ident) != nil
			dead := func() error {
				if noIdent && task.Spawning(a.e.Home, id) {
					return fmt.Errorf("seat %s is starting: munsu start has not spawned it yet; attach once munsu ls %[1]s reads it alive", tag)
				}
				// With no ident to prove one, each pane under the seat's label is named, never acted on.
				if hl, ok := h.(pane.HuskLister); ok && noIdent {
					husks, _ := hl.Husks(tag, ident)
					for _, cmd := range husks {
						a.warn(fmt.Sprintf("%s is left open and is not this seat's process; close it by hand: %s", tag, cmd))
					}
				}
				why := "its process exited or its pane was closed"
				var st task.Seat
				if store.ReadYAML(a.e.Home.Path("tasks", id, "seats", seat, "seat.yaml"), 1<<20, &st) == nil && a.e.DeadWhy(t, seat, st.Gen, ident) == task.RunsOther {
					why = task.RunsOther
				}
				if err := a.ready(); err != nil {
					return fmt.Errorf("seat %s is dead: %s; %w", tag, why, err)
				}
				step, _ := a.e.DeadStep(t, seat)
				ls := "munsu ls " + tag
				if lines, _ := screen(a.e.Home.Path("tasks", id, "seats", seat), tag, "dead", nil); !strings.Contains(step, ls) && len(lines) > 0 {
					step += "; or read its last screen with " + ls
				}
				return fmt.Errorf("seat %s is dead: %s; %s", tag, why, step)
			}
			if _, ok := h.(pane.TerminalAttacher); ok && !a.terminal {
				noTerminal := fmt.Errorf("munsu attach on %s needs a terminal; read the seat's screen with munsu ls %s/%s, or talk to it with munsu send %[2]s/%[3]s TEXT, or run munsu attach %[2]s/%[3]s from a terminal", t.Host, id, seat)
				if seat == "lead" {
					noTerminal = fmt.Errorf("munsu attach on %s needs a terminal; run munsu attach %s/lead from one", t.Host, id)
					// A lead pane that is gone keeps its message below.
					switch _, err := h.AttachCmd(tag, ident); {
					case err == nil:
						return noTerminal
					case !errors.Is(err, pane.ErrGone):
						return err
					}
				} else {
					// Alive, starting, dead and ended are ls's states: a dead seat keeps its step even when its pane stays.
					if noIdent || h.Alive(tag, ident) == pane.Dead {
						return dead()
					}
					return noTerminal
				}
			}
			if err := h.Attach(tag, ident); !errors.Is(err, pane.ErrGone) {
				return err
			}
			if seat == "lead" {
				return fmt.Errorf("the lead pane of task %s is gone: its process exited or its pane was closed; see the task with munsu ls %s", id, id)
			}
			return dead()
		}}
}

func (a *app) watchCmd() *cobra.Command {
	var once bool
	c := &cobra.Command{Use: "watch", Short: "Run the watcher", Args: args(0, 0), Annotations: map[string]string{configOptional: configReports},
		Long: "Run the home's watcher in the foreground until SIGTERM or Ctrl-C, logging to stderr. The service is the usual way to run it: munsu service install registers it with the real user's launchd or systemd --user, whatever HOME is, and its watcher logs to ~/.munsu/watch.log. Run munsu watch where no user manager should: CI, a container or a sandbox HOME. One watcher runs per home; another waits for watch.lock, and with --once runs no pass.",
		RunE: func(*cobra.Command, []string) error {
			if a.e.Seat != "" {
				return errors.New("munsu watch runs outside a seat; the home's watcher service runs it; " + task.Step(a.e.Up(), "ask %s"))
			}
			if a.getenv("MUNSU_SERVICE") != "" {
				if err := watch.LogTo(a.e.Home, log.Default()); err != nil {
					return err
				}
			}
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
			defer stop()
			end, err := watch.Run(ctx, a.e, once)
			if err == nil && end == watch.Held {
				holder, res := "another watcher", map[string]any{"ran": false}
				b, _ := store.ReadNoFollow(a.e.Home.Path("watch.pid"), 64)
				if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
					holder, res["pid"] = fmt.Sprintf("watcher pid %d", pid), pid
				}
				note := holder + " holds " + a.e.Home.Path("watch.lock") + ", so no pass ran"
				res["note"] = note
				a.emit(res, func(w io.Writer) { lipgloss.Fprintln(w, ui.Dim(note)) })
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

// watchEnd is the TTY line for why a foreground munsu watch returned.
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
// the target, and pick it with target (E4).
func (a *app) pickArgs(lo, hi int) cobra.PositionalArgs {
	return func(c *cobra.Command, as []string) error {
		if len(as) == lo-1 && a.prompt && a.getenv("MUNSU_SEAT") == "" {
			return nil
		}
		return args(lo, hi)(c, as)
	}
}

// target returns as with its first argument, picking a live task, or with seats a live seat of
// task id or of any task, when pickArgs let it be left out.
func (a *app) target(as []string, n int, title string, seats bool, id string) ([]string, error) {
	if len(as) == n {
		return as, nil
	}
	s, err := a.snapshot(id, "")
	if err != nil {
		return nil, err
	}
	var opts []huh.Option[string]
	for _, t := range s.Tasks {
		if !seats {
			opts = append(opts, huh.NewOption(fmt.Sprintf("%s  (%s, %s)", t.ID, t.Layout, t.Project), t.ID))
		}
		for _, sv := range t.Seats {
			if seats && sv.State != "retired" {
				notes := []string{sv.State, a.label(sv.Role)}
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
		return nil, errors.New("nothing to pick: no live task has a seat; start one with munsu start <id> -m TEXT")
	}
	var v string
	err = huh.NewForm(huh.NewGroup(huh.NewSelect[string]().Title(title).Options(opts...).Value(&v))).
		WithAccessible(a.accessible).WithInput(a.in).WithOutput(a.out).Run()
	return append([]string{v}, as...), err
}

// spin runs f under a spinner on a TTY, holding the warnings f raises until it ends (E5). f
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
