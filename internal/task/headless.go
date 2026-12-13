package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// Headless reports whether seat's role runs with no pane: the watcher runs its harness's
// headless mode, and the seat hands in with munsu done as a pane seat does.
func (t *Task) Headless(seat string) bool {
	_, r, err := t.role(seat)
	return err == nil && r.Headless
}

// endGroup ends the process group of run pid, whose leader reap waits for: SIGTERM, then SIGKILL
// once hangupWait passes or the leader exits, for a member that outlives it; the group stays
// munsu's while its leader is unreaped, and a group with no member left takes no signal.
func endGroup(e Env, pid int, reap func() error) error {
	e.Sys.kill(-pid, syscall.SIGTERM)
	reaped := make(chan error, 1)
	go func() { reaped <- reap() }()
	select {
	case err := <-reaped:
		e.Sys.kill(-pid, syscall.SIGKILL)
		return err
	case <-time.After(e.Sys.hangupWait):
	}
	e.Sys.kill(-pid, syscall.SIGKILL)
	return <-reaped
}

// SeatAlive is seat name's state with id its ident: a headless seat's by its process alone, as
// it has no pane, and a pane seat's as its host reads it.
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
	f, err := t.dir.OpenFile(t.SeatDir(name).HeadlessOut(), os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	diag, err := t.dir.OpenFile(t.SeatDir(name).HeadlessErr(), os.O_CREATE|os.O_WRONLY|os.O_TRUNC|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		f.Close()
		return nil, err
	}
	// The run has its own descriptors once it starts.
	defer diag.Close()
	var list []string
	for k, v := range env {
		list = append(list, k+"="+v)
	}
	acp := a.Headless.Format == harness.FormatACP
	// pipes are the run's stdin and stdout ends, then munsu's: written, read.
	var pipes [4]*os.File
	closeAll := func() {
		for _, p := range append(pipes[:], f) {
			if p != nil {
				p.Close()
			}
		}
	}
	stdin, stdout := (*os.File)(nil), f
	if acp {
		if pipes[0], pipes[2], err = os.Pipe(); err == nil {
			pipes[3], pipes[1], err = os.Pipe()
		}
		if err != nil {
			closeAll()
			return nil, err
		}
		stdin, stdout = pipes[0], pipes[1]
	}
	pid, reap, err := proc.Start(argv, list, sp.Cwd, stdin, stdout, diag)
	if err != nil {
		closeAll()
		return nil, err
	}
	id, err := e.Sys.probe(pid)
	if err == nil {
		id.Program = a.Command[0]
		err = t.dir.WriteYAML(t.SeatDir(name).Ident(), id)
	}
	if err != nil {
		e.Sys.kill(-pid, syscall.SIGKILL)
		closeAll()
		reap()
		return nil, err
	}
	if !acp {
		f.Close()
		return reap, nil
	}
	pipes[0].Close()
	pipes[1].Close()
	return func() error {
		defer f.Close()
		turn, cancel := context.WithDeadline(ctx, id.Start.Add(t.Layout.Watch.ReviewTimeout))
		res, err := harness.RunACP(turn, pipes[3], pipes[2], sp.Cwd, sp.Prompt, e.Sys.hangupWait)
		cancel()
		f.Write(harness.ACPLine(res, err))
		pipes[2].Close()
		pipes[3].Close()
		// The run's exit status is that of the teardown munsu sends once the turn ends, so the
		// turn's own end is the run's.
		rerr := endGroup(e, pid, reap)
		if _, exited := proc.ExitCode(rerr); exited {
			rerr = nil
		}
		return cmp.Or(err, rerr)
	}, nil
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
	data, perr = store.ReadNoFollow(sd.HeadlessOut(), headlessCap)
	switch a, aerr := harness.Load(st.Harness, e.Home.Harnesses()); {
	case perr != nil:
	case aerr != nil:
		perr = aerr
	case a.Headless == nil:
		perr = fmt.Errorf("harness %s has no headless block", st.Harness)
	default:
		res, perr = harness.ParseHeadless(a.Headless.Format, data)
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
		if err = t.dir.WriteFile(sd.Last(), []byte(res.Text+"\n"), 0o600); err != nil {
			return res, data, perr, err
		}
	}
	if err = t.completed(e, name, st, u, perr != nil); err != nil {
		return res, data, perr, err
	}
	st.Usage = taskdir.Sum(st.Usage, &u)
	st.Collected, st.Collecting = st.Gen, nil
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
}

type SpendRun struct {
	Seat    string        `json:"seat"`
	Gen     int           `json:"gen"`
	Round   int           `json:"round,omitempty"`
	Harness string        `json:"harness"`
	Failed  bool          `json:"failed,omitempty"`
	Usage   taskdir.Usage `json:"usage"`
}

// Spend reads t's spend from its seats and its journal.
func (t *Task) Spend() (Spend, error) {
	seats, err := t.seatSpend()
	sp := Spend{Seats: seats, ByHarness: map[string]taskdir.Usage{}, ByRound: map[int]taskdir.Usage{}, Runs: []SpendRun{}}
	errs := []error{err}
	for _, u := range seats {
		sp.Total = sp.Total.Add(u)
	}
	evs, err := t.dir.ReadEvents(0)
	errs = append(errs, err)
	counted := map[string]int{}
	for _, ev := range evs {
		if ev.Kind != taskdir.EventHeadlessCompleted || ev.Usage == nil {
			continue
		}
		u := *ev.Usage
		sp.Runs = append(sp.Runs, SpendRun{Seat: ev.Seat, Gen: ev.Gen, Round: ev.Round, Harness: ev.Harness, Failed: ev.Detail == "failed", Usage: u})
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
// its generation, round, harness and usage; detail says only whether it failed.
func (t *Task) completed(e Env, name string, st *taskdir.Seat, u taskdir.Usage, failed bool) error {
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
	ev := taskdir.Event{Kind: taskdir.EventHeadlessCompleted, Seat: name, Round: n.Round, Time: e.Sys.now(), Gen: st.Gen, Harness: st.Harness, Usage: &u}
	if failed {
		ev.Detail = "failed"
	}
	_, err = t.dir.AppendEvent(ev)
	return err
}
