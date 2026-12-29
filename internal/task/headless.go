package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/redact"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// Headless reports whether seat's role runs with no pane: the watcher runs its harness's
// headless mode once per generation, and the seat hands in with munsu done as a pane seat does.
func (t *Task) Headless(seat string) bool {
	_, r, err := t.role(seat)
	return err == nil && r.Headless
}

// PaneRoles reports whether a role of t runs in a pane; InPane whether one of seats does. A
// headless seat runs as munsu's own process, which no pane host starts, reads or ends.
func (t *Task) PaneRoles() bool {
	return slices.ContainsFunc(slices.Collect(maps.Values(t.Layout.Roles)), func(r layout.Role) bool { return !r.Headless })
}

// LayoutInPane is PaneRoles of a task of project not yet made, on layout name or, with "", the
// project's own. A layout that does not load is left to the start, which refuses it.
func (e Env) LayoutInPane(project, name string) bool {
	l, err := layout.Load(cmp.Or(name, e.Config.Layout(project)), e.Home.Layouts())
	return err == nil && (&Task{Layout: l}).PaneRoles()
}

func (t *Task) InPane(seats ...string) bool {
	return slices.ContainsFunc(seats, func(s string) bool { return !t.Headless(s) })
}

// PaneHost is t's pane host when need, as PaneRoles or InPane says, else nil: seats that all run
// headless need none, so a host that is not installed or cannot be reached holds none of them up.
func (e Env) PaneHost(t *Task, need bool) (pane.Host, error) {
	if !need {
		return nil, nil
	}
	return e.Host(t.Host)
}

// Once is e for one read-only snapshot, whose seats' states share one listing of a host's panes.
// Nothing that acts on a pane takes it.
func (e Env) Once() Env {
	open, hosts := e.Host, map[string]pane.Host{}
	e.Host = func(name string) (pane.Host, error) {
		if h, ok := hosts[name]; ok {
			return h, nil
		}
		h, err := open(name)
		if err == nil {
			h = pane.Once(h)
			hosts[name] = h
		}
		return h, err
	}
	return e
}

// leadHost is the host start and resume adopt t's lead from and spawn seats in. A task whose
// roles all run headless asks for none, and its lead is inbox-only. Otherwise it is t's host,
// which need, whether the seats the caller spawns run in a pane, requires; a task whose only
// pane seats are readers munsu review opens adopts its lead when the host opens, and its review
// needs the host instead.
func (e Env) leadHost(t *Task, need bool) (pane.Host, error) {
	if !t.PaneRoles() {
		return nil, nil
	}
	host, err := e.Host(t.Host)
	if err != nil && !need {
		return nil, nil
	}
	return host, configHost(err)
}

// startsInPane reports whether a seat a start of t spawns, or a council's first reader that its
// convene does, runs in a pane.
func (t *Task) startsInPane() bool {
	return t.InPane(t.Layout.Seats()...) || t.Layout.Council && t.InPane(t.Readers(1)...)
}

// selfIdent probes the current process for recording durable launch/attempt ownership, falling
// back to a PID-only ident if probing fails.
func (e Env) selfIdent() proc.Ident {
	pid := os.Getpid()
	if id, err := e.Sys.probe(pid); err == nil {
		return id
	}
	return proc.Ident{PID: pid}
}

// RunWaits reports whether headless seat name, read as st, waits for the watcher to start its
// run: it has none this generation, identErr being its ident's read, has no active or uncertain
// Launch record for this generation, kept no reason it stopped, exited, and is neither retired nor
// final.
func (t *Task) RunWaits(name string, st *taskdir.Seat, identErr error, exited string) bool {
	if st.Gen <= 0 || st.Collected >= st.Gen {
		return false
	}
	if st.Launch != nil && st.Launch.Gen == st.Gen {
		return false
	}
	return t.Headless(name) && errors.Is(identErr, fs.ErrNotExist) && exited == "" && !st.Retired && !t.ReaderFinal(name, st)
}

// CheckLaunch reconciles a seat's Launch record against its ident read ierr. When ident exists,
// the launch completed and Launch is cleared. When ident is missing and Launch is pending for
// st.Gen, probing a dead owner transitions Launch to LaunchUncertain so the run is never blindly
// replayed.
func (t *Task) CheckLaunch(e Env, name string, st *taskdir.Seat, ierr error) (uncertain, changed bool) {
	if st.Launch == nil || st.Launch.Gen != st.Gen {
		return false, false
	}
	if ierr == nil {
		st.ClearLaunch()
		return false, true
	}
	if !errors.Is(ierr, fs.ErrNotExist) {
		return false, false
	}
	if st.Launch.State == taskdir.LaunchUncertain {
		return true, false
	}
	if st.Launch.Owner.PID == 0 {
		st.Launch.State = taskdir.LaunchUncertain
		return true, true
	}
	if _, s := proc.Now(st.Launch.Owner, e.Sys.probe); s == proc.Dead {
		st.Launch.State = taskdir.LaunchUncertain
		return true, true
	}
	return false, false
}

// RunDue is when headless run id has run review_timeout from its own start: its turn ends then,
// and a final reader's run that outlives it is ended.
func (t *Task) RunDue(id proc.Ident) time.Time { return id.Start.Add(t.Layout.Watch.ReviewTimeout) }

// WriterEnd is why headless writer seat's ended run id, of generation gen, handed nothing in, as
// the lead is told it at now, less what the machine slept; "" once the watcher took a munsu done of that run, opening a round
// or naming one's sha, whose answer or round tells the lead instead. An answer is the run's only
// when it names gen: one of an earlier run is not, whenever it was written. err is why an answer
// cannot be read, which decides nothing.
func (t *Task) WriterEnd(seat string, gen int, id proc.Ident, now time.Time) (why string, err error) {
	dir := t.SeatDir(seat).AnsweredHandin()
	ents, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	why = "its run made no munsu done"
	if !now.Before(t.RunDue(id)) {
		why = "munsu ended its run once it had run review_timeout " + t.Layout.Watch.ReviewTimeout.String()
	}
	for _, d := range ents {
		var a taskdir.Answer
		switch err := store.ReadYAML(filepath.Join(dir, d.Name()), 1<<20, &a); {
		case err != nil:
			return "", err
		case a.Gen != gen:
		case a.Result == "ok" || a.Result == "duplicate":
			return "", nil
		case strings.HasPrefix(a.Result, "refused"):
			why = "munsu refused its hand-in; the refusal waits in its inbox for its next run"
		}
	}
	return why, nil
}

// ReplyHandin is the hand-in a headless reader's reply makes when its run made none with munsu
// done: the verdict that opens it, its body the reply cut to taskdir.MaxBody. A reply that opens
// with no verdict, and any other seat's, makes none.
func (t *Task) ReplyHandin(name string, res harness.Result) (taskdir.Handin, bool) {
	_, r, err := t.role(name)
	v, ok := taskdir.Opening(res.Text)
	if err != nil || r.Access != layout.AccessRead || !ok {
		return taskdir.Handin{}, false
	}
	return taskdir.Handin{Verdict: string(v), Body: capText(res.Text, taskdir.MaxBody)}, true
}

// failureCap bounds what a seat's record keeps of a failed turn's words.
const failureCap = 2 << 10

// FailedWhy says in munsu's words alone what failed run f met and what the Human does next.
func FailedWhy(f *taskdir.Failure) string {
	return "its harness reported a failed turn, " + map[string]string{
		harness.FailedLogin:   "a refused login: log in to the harness again",
		harness.FailedBilling: "a billing problem: pay or change the account",
		harness.FailedLimit:   "a rate, usage or load limit: wait until it ends",
		harness.FailedModel:   "a model it cannot use, which a restart keeps: it needs a new start with a layout or profile that names another",
		harness.FailedUnknown: "of no kind munsu knows: read its output",
	}[f.Class]
}

// SeatFailure is a seat's failed turn at generation Gen, and Why a step waits for the Human on it.
type SeatFailure struct {
	Seat string
	Gen  int
	// Class is the harness's kind of failure.
	Class string
	Why   string
}

// Restarts is whether starting the seat again can end the failure: it keeps its model, so not
// one it cannot use.
func (f *SeatFailure) Restarts() bool { return f.Class != harness.FailedModel }

// StepFailure is the failed turn of a headless seat whose hand-in, or verdict in the open round,
// run ref still lacks, with what the Human does about it; nil for none. Why is munsu's words, and
// the provider's only for a failure of no known kind.
func StepFailure(e Env, ref TaskRef) (*SeatFailure, error) {
	t, err := LoadAs(e, ref.ID, ref.UUID)
	if err != nil {
		return nil, err
	}
	seats, err := t.seats()
	for _, name := range seats {
		st, serr := t.seat(name)
		if serr != nil || st.Retired || st.Failed() == nil {
			continue
		}
		role := t.Layout.Roles[st.Role]
		// Until its end is kept, what the run handed in may not be read yet.
		ended, xerr := t.SeatDir(name).ExitWhy(st.Gen)
		if err = cmp.Or(err, xerr); ended == "" || !role.HandIn && role.Access != layout.AccessRead || t.ReaderFinal(name, st) {
			continue
		}
		if role.HandIn {
			if why, werr := t.WriterEnd(name, st.Gen, proc.Ident{}, time.Time{}); why == "" {
				err = cmp.Or(err, werr)
				continue
			}
		}
		f, tag := st.Failed(), t.ID+"/"+name
		why := tag + ": " + FailedWhy(f)
		if run, step, ok := strings.Cut(t.Workflow, "/"); ok && f.Class == harness.FailedModel {
			// A profile is for the write roles only.
			do, flag := "", " --profile P, a profile of config.yaml,"
			if role.Access == layout.AccessRead {
				do, flag = "name another model in its layout, then ", ""
			}
			why += fmt.Sprintf(": %smunsu formula retry %s %s --attempt %s%s starts a new attempt and keeps this one's branch", do, run, ShellArg(step), t.UUID, flag)
		} else {
			why += "; then munsu restart " + tag
		}
		if f.Class == harness.FailedUnknown {
			why += ". It said: " + capText(esc.OneLine(f.Text), 300)
		}
		return &SeatFailure{Seat: name, Gen: f.Gen, Class: f.Class, Why: why}, nil
	}
	return nil, err
}

// capText cuts text to n bytes at a rune start.
func capText(text string, n int) string {
	if len(text) <= n {
		return text
	}
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n]
}

// SeatAlive is seat name's state with id its ident: a headless seat's by its process alone, as
// it has no pane, and a pane seat's as its host reads it, unknown with no host.
func (t *Task) SeatAlive(e Env, host pane.Host, name string, id proc.Ident) proc.State {
	// A run that execs another program, as a launcher does, is still the run.
	if t.Headless(name) {
		got, err := e.Sys.probe(id.PID)
		if err == nil && got.DefunctOf(id) {
			return proc.Dead
		}
		_, s := proc.Now(id, func(int) (proc.Ident, error) { return got, err })
		return s
	}
	if host == nil {
		return proc.Unknown
	}
	return host.Alive(t.addr(name), id)
}

// StartHeadless runs headless seat name's harness once, its own process group, in the seat's
// tree with the seat's env, its stdout to the seat's headless.out and its stderr to
// headless.err, both files rather than pipes so the run outlives the watcher that started it,
// and writes its ident. An ACP harness's stdin and stdout are the protocol instead: wait runs the
// turn as its client and writes the turn's end to headless.out while the run lives, so a pass
// that finds the run gone reads it, then closes the run's stdin and ends its group, as the turn
// is all it runs for, and returns the turn's error. Otherwise wait's error is the run's exit. The turn ends at review_timeout from the run's start, or once ctx ends; its group
// then gets hangupWait to exit on SIGTERM before SIGKILL. The caller holds the task's flock and
// reaps the run with wait.
func StartHeadless(ctx context.Context, e Env, t *Task, name string) (wait func() error, err error) {
	s, err := t.seat(name)
	if err != nil {
		return nil, err
	}
	if t.capped(e, name) && (s.Gen <= 0 || t.Admitted[name] != s.Gen) {
		return nil, budgetStop("seat "+t.tag(name), "generation was not admitted", "run munsu restart "+t.tag(name))
	}
	a, err := harness.Load(s.Harness, e.Home.Harnesses())
	if err != nil {
		return nil, err
	}
	sp := t.harnessSpawn(name, s)
	env, err := t.seatEnv(e, name, s, a, sp)
	if err != nil {
		return nil, err
	}
	argv, err := a.Argv(sp)
	if err != nil {
		return nil, err
	}
	if argv[0], err = store.LookPath(argv[0], env["PATH"]); err != nil {
		return nil, &refusal.Refusal{Why: fmt.Sprintf("seat %s cannot run %s, which is not an executable on the filtered PATH", t.tag(name), a.Command[0]), Step: "install it, then run munsu restart " + t.tag(name)}
	}
	sd := t.SeatDir(name)
	rt, err := t.dir.Root()
	if err != nil {
		return nil, err
	}
	defer rt.Close()
	s.Launch = &taskdir.Launch{Gen: s.Gen, At: e.Sys.now().UTC(), Owner: e.selfIdent(), State: taskdir.LaunchPending}
	if err := writeYAMLAtNoSync(rt, t.dir, sd.SeatYAML(), s); err != nil {
		return nil, err
	}
	clearLaunch := func() {
		s.ClearLaunch()
		_ = writeYAMLAtNoSync(rt, t.dir, sd.SeatYAML(), s)
	}
	f, err := openFileAt(rt, t.dir, sd.HeadlessOut(), os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		clearLaunch()
		return nil, err
	}
	diag, err := openFileAt(rt, t.dir, sd.HeadlessErr(), os.O_CREATE|os.O_WRONLY|os.O_TRUNC|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		f.Close()
		clearLaunch()
		return nil, err
	}
	// The run has its own descriptors once it starts.
	defer diag.Close()
	list := make([]string, 0, len(env))
	for k, v := range env {
		list = append(list, k+"="+v)
	}
	started := false
	wait, err = a.StartHeadlessProcess(ctx, harness.HeadlessRun{
		Argv:       argv,
		Env:        list,
		Cwd:        sp.Cwd,
		Prompt:     sp.Prompt,
		Out:        f,
		Diag:       diag,
		RunDue:     t.RunDue,
		Probe:      e.Sys.probe,
		Kill:       e.Sys.kill,
		HangupWait: e.Sys.hangupWait,
		OnStarted: func(int) {
			started = true
		},
		OnIdent: func(id proc.Ident) error {
			if err := writeYAMLAtNoSync(rt, t.dir, sd.Ident(), id); err != nil {
				return err
			}
			prev := s.Launch
			s.ClearLaunch()
			if err := writeYAMLAtNoSync(rt, t.dir, sd.SeatYAML(), s); err != nil {
				s.Launch = prev
				return err
			}
			return nil
		},
	})
	if err != nil {
		if started {
			if s.Launch != nil {
				s.Launch.State = taskdir.LaunchUncertain
				_ = writeYAMLAt(rt, t.dir, sd.SeatYAML(), s)
			}
		} else {
			clearLaunch()
		}
		return nil, err
	}
	return wait, nil
}

// headlessCap is the most of a headless run's output a collect reads.
const headlessCap = 8 << 20

// A headless run's headless.err is cut to its last DiagKeep bytes once it is over DiagCap, at the
// collect of an ended run, or over DiagLive, by a watcher pass that finds the run alive.
const DiagCap, DiagLive, DiagKeep = 1 << 20, 8 << 20, 64 << 10

// TrimDiag cuts headless seat name's headless.err, once it is over over bytes, to its last
// DiagKeep bytes after a line saying how much was cut. The run appends, so what a live run writes
// after the cut lands after it, and only a write between the read and the cut is lost; an ended
// run writes nothing, so its cut loses nothing it keeps.
func (t *Task) TrimDiag(name string, over int64) error {
	f, err := t.dir.OpenFile(t.SeatDir(name).HeadlessErr(), os.O_RDWR|os.O_APPEND|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= over {
		return err
	}
	tail := make([]byte, DiagKeep)
	if _, err = f.ReadAt(tail, fi.Size()-DiagKeep); err != nil {
		return err
	}
	if err = f.Truncate(0); err == nil {
		_, err = f.Write(append(fmt.Appendf(nil, "[munsu cut the first %d bytes]\n", fi.Size()-DiagKeep), tail...))
	}
	return err
}

// HeadlessTail is the end of headless seat name's run as a notice shows it, which Evidence cuts
// and redacts: the end of its diagnostics, else of out, its output.
func (t *Task) HeadlessTail(name string, out []byte) []string {
	b, _, err := store.Tail(t.SeatDir(name).HeadlessErr(), 16<<10)
	if err != nil || strings.TrimSpace(string(b)) == "" {
		b = out
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

// Collect counts the ended run of generation st.Gen of headless seat name into st, once: it
// adds what the run reported to st.Usage, a part not reported whole counted as such, writes its reply to
// last.txt and appends its headless.completed event, which names the generation. The event is
// looked for only past the journal offset st.Collecting kept before the append, so a collect
// that a crash cut before seat.yaml took the count appends no second event, and the count and
// Collected are one write, so none is counted twice. A run whose output cannot be read or
// parses to no result, perr, is counted with what it reported; err is why the count could not
// be kept, which a later collect tries again. A generation counted already gives its output
// with no write. The caller holds the task flock.
func (t *Task) Collect(e Env, name string, st *taskdir.Seat) (res harness.Result, data []byte, perr, err error) {
	sd := t.SeatDir(name)
	if err = t.TrimDiag(name, DiagCap); err != nil {
		return res, data, perr, err
	}
	data, perr = t.dir.ReadFile(sd.HeadlessOut(), headlessCap)
	switch a, aerr := harness.Load(st.Harness, e.Home.Harnesses()); {
	case perr != nil:
	case aerr != nil:
		perr = aerr
	case !a.SupportsHeadless():
		perr = fmt.Errorf("harness %s has no headless block", st.Harness)
	default:
		res, perr = harness.ParseHeadless(a.HeadlessFormat(), data)
	}
	if st.Collected >= st.Gen {
		return res, data, perr, nil
	}
	if c := st.Collecting; c == nil || c.Gen != st.Gen {
		var off int64
		if off, err = t.dir.EventsSize(); err != nil {
			return res, data, perr, err
		}
		st.Collecting = &taskdir.Collecting{Gen: st.Gen, Offset: off}
		if err = t.dir.WriteYAML(sd.SeatYAML(), st); err != nil {
			return res, data, perr, err
		}
	}
	u := runUsage(res.Usage)
	if perr == nil {
		if err = t.dir.WriteFileNoSync(sd.Last(), []byte(res.Text+"\n"), 0o600); err != nil {
			return res, data, perr, err
		}
	}
	if err = t.completed(e, name, st, u, res.Denied, perr != nil); err != nil {
		return res, data, perr, err
	}
	st.Usage = taskdir.Sum(st.Usage, &u)
	st.Collected, st.Collecting = st.Gen, nil
	if f, ok := errors.AsType[harness.RunFailed](perr); ok {
		st.Failure = &taskdir.Failure{Gen: st.Gen, Class: f.Class(), Text: capText(redact.Text(esc.Strip(f.Error())), failureCap)}
	}
	return res, data, perr, t.dir.WriteYAML(sd.SeatYAML(), st)
}

// Spend is what a task's headless runs spent, from their records: Runs is each counted run as
// its headless.completed event recorded it, ByHarness and ByRound sum them, and Seats is each
// seat's total as seat.yaml counts it, the one the budget reads. A seat whose events sum to less
// than its total, as for runs counted before the journal held usage, has the rest in
// Unattributed; a run not yet counted is in its seat's Uncollected.
type Spend struct {
	Total        taskdir.Usage            `json:"total"`
	Seats        map[string]taskdir.Usage `json:"seats"`
	ByHarness    map[string]taskdir.Usage `json:"by_harness"`
	ByRound      map[int]taskdir.Usage    `json:"by_round"`
	Runs         []SpendRun               `json:"runs"`
	Unattributed map[string]int           `json:"unattributed,omitempty"`
	// Unmetered are the seats that run in a pane, whose spend munsu does not meter: unknown, not
	// zero. Unreadable are the seats whose seat.yaml or ident cannot be read, left out of Total.
	Unmetered  []string `json:"unmetered,omitempty"`
	Unreadable []string `json:"unreadable,omitempty"`
}

type SpendRun struct {
	Seat    string        `json:"seat"`
	Gen     int           `json:"gen"`
	Round   int           `json:"round,omitempty"`
	Harness string        `json:"harness"`
	Failed  bool          `json:"failed,omitempty"`
	Time    time.Time     `json:"time"`
	Usage   taskdir.Usage `json:"usage"`
}

// Spend reads t's spend from its seats and its journal.
func (t *Task) Spend() (Spend, error) {
	costs, err := t.seatCosts()
	sp := Spend{Seats: map[string]taskdir.Usage{}, ByHarness: map[string]taskdir.Usage{}, ByRound: map[int]taskdir.Usage{}, Runs: []SpendRun{}}
	errs := []error{err}
	for _, c := range costs {
		switch {
		case c.Err != nil:
			sp.Unreadable = append(sp.Unreadable, c.Name)
		case c.Spent != nil:
			sp.Seats[c.Name] = *c.Spent
			sp.Total = sp.Total.Add(*c.Spent)
		case !c.Headless:
			sp.Unmetered = append(sp.Unmetered, c.Name)
		}
	}
	evs, err := t.dir.ReadEvents(0)
	errs = append(errs, err)
	counted := map[string]int{}
	for _, ev := range evs {
		if ev.Kind != taskdir.EventHeadlessCompleted || ev.Usage == nil {
			continue
		}
		u := *ev.Usage
		sp.Runs = append(sp.Runs, SpendRun{Seat: ev.Seat, Gen: ev.Gen, Round: ev.Round, Harness: ev.Harness, Failed: ev.Detail == "failed", Time: ev.Time, Usage: u})
		sp.ByHarness[ev.Harness] = sp.ByHarness[ev.Harness].Add(u)
		sp.ByRound[ev.Round] = sp.ByRound[ev.Round].Add(u)
		counted[ev.Seat] += u.Runs
	}
	for s, u := range sp.Seats {
		if n := u.Runs - counted[s]; n > 0 {
			if sp.Unattributed == nil {
				sp.Unattributed = map[string]int{}
			}
			sp.Unattributed[s] = n
		}
	}
	return sp, errors.Join(errs...)
}

// runUsage is one run's usage as a seat counts it: what it reported, and whether that is whole.
func runUsage(r harness.Usage) taskdir.Usage {
	u := taskdir.Usage{InputTokens: r.InputTokens, OutputTokens: r.OutputTokens, CostUSD: r.CostUSD, Runs: 1}
	if !r.Tokens {
		u.TokensIncomplete = 1
	}
	if !r.Cost {
		u.CostIncomplete = 1
	}
	return u
}

// completed appends the headless.completed event of generation st.Gen of seat name, its usage u,
// unless one is past the offset st.Collecting kept. The event is the run's structured record:
// its generation, round, harness, usage and denied requests; detail says only whether it failed.
func (t *Task) completed(e Env, name string, st *taskdir.Seat, u taskdir.Usage, denied *int, failed bool) error {
	p, err := t.dir.EventPage(st.Collecting.Offset, 0, 0)
	if err != nil {
		return err
	}
	for _, ev := range p.Events {
		if ev.Kind == taskdir.EventHeadlessCompleted && ev.Seat == name && ev.Gen == st.Gen {
			return nil
		}
	}
	n, _ := taskdir.ParseName(name)
	ev := taskdir.Event{Kind: taskdir.EventHeadlessCompleted, Seat: name, Round: n.Round, Time: e.Sys.now(), Gen: st.Gen, Harness: st.Harness, Usage: &u, Denied: denied}
	if failed {
		ev.Detail = "failed"
	}
	_, err = t.dir.AppendEvent(ev)
	return err
}
