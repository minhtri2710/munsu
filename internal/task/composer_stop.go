package task

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// How long Interrupt waits for the session file to show the turn stopped, and how often it reads.
const (
	stopProof = 4 * time.Second
	stopPoll  = 200 * time.Millisecond
)

// hookSettled is how old the hook line must be at the key for Interrupt to mark it. A mark names
// a line by its bytes and time, so a later write of the same line must get another time: it
// does on any file system whose clock is finer than this.
const hookSettled = 2 * time.Second

// Composer is what the workbench's message box needs of one seat of one run. Blocked is why no
// message is queued for it, and NoStop why its turn cannot be interrupted now.
type Composer struct {
	UUID            string
	Gen             int
	Headless        bool
	Blocked, NoStop *refusal.Refusal
	Turn            Turn
	// Starting is true while a spawn holds the seat's marker. A start and a resume hold every
	// seat's, and the task flock with it, which a send would be refused.
	Starting bool
	// StaleBusy is a turn the session shows interrupted while the seat's hook still reads busy,
	// so the watcher rings no queued message into it.
	StaleBusy bool
}

// ComposerOf reads the composer of seat in the run uuid of task id.
func ComposerOf(e Env, id, seat, uuid string) (Composer, error) {
	c := Composer{UUID: uuid}
	if err := leadTerminal(e); err != nil {
		return c, err
	}
	if err := ValidateID(id); err != nil {
		return c, err
	}
	t, err := runSeat(e, id, seat, uuid)
	if err != nil {
		return c, err
	}
	s, err := t.seat(seat)
	if err != nil {
		return c, err
	}
	c.Gen, c.Headless = s.Gen, t.Headless(seat)
	if c.Starting, err = Claimed(e.Home, id, seat); err != nil {
		return c, err
	}
	if s.Retired {
		step, _ := e.DeadStep(t, seat)
		c.Blocked = &refusal.Refusal{Why: t.tag(seat) + " is retired, so nothing is queued for it", Step: step}
	}
	if c.Turn, err = TurnOf(e, id, seat); err != nil {
		return c, err
	}
	if c.Turn.State == harness.TurnInterrupted {
		data, rerr := t.SeatDir(seat).ReadBusy()
		c.StaleBusy = rerr == nil && harness.ParseBusy(data, s.Gen) == harness.Working
	}
	_, _, _, err = t.interruptible(e, seat, s)
	if err == nil && c.Turn.State != harness.TurnRunning {
		err = &refusal.Refusal{Why: "no turn of " + t.tag(seat) + " is known to be running", Step: "read its screen in the terminal"}
	}
	if err == nil {
		err = t.uninterrupted(seat, s.Gen, c.Turn.ID)
	}
	if err != nil && !errors.As(err, &c.NoStop) {
		return c, err
	}
	return c, nil
}

// interruptible is the key, host and process an interrupt of seat would use, or why it has none.
func (t *Task) interruptible(e Env, seat string, s *taskdir.Seat) ([]byte, pane.Host, proc.Ident, error) {
	no := func(why, step string) ([]byte, pane.Host, proc.Ident, error) {
		return nil, nil, proc.Ident{}, &refusal.Refusal{Why: why, Step: step}
	}
	tag := t.tag(seat)
	if t.Headless(seat) {
		return no("seat "+tag+" runs headless and takes no interrupt", "restart it with munsu restart "+tag)
	}
	a, err := harness.Load(s.Harness, e.Home.Harnesses())
	if err != nil {
		return nil, nil, proc.Ident{}, err
	}
	if a.Interrupt == "" {
		return no("munsu cannot stop a turn of "+a.Name+" from here", "press its own key in the terminal")
	}
	host, err := e.Host(t.Host)
	if err != nil {
		return nil, nil, proc.Ident{}, err
	}
	if host.Can().Type == nil {
		return no("the pane host of task "+t.ID+" cannot type into a seat's pane from here", "press the key with munsu attach "+tag)
	}
	id, err := t.ident(seat)
	if err != nil {
		return no("seat "+tag+" has not started", "wait until munsu ls "+tag+" reads it alive")
	}
	switch host.Alive(t.addr(seat), id) {
	case proc.Alive:
	case proc.Unknown:
		return no("the state of seat "+tag+" is unknown, so nothing was sent", "check it with munsu ls "+tag)
	default:
		step, _ := e.DeadStep(t, seat)
		return no("seat "+tag+" is not running: its process exited or its pane was closed", step)
	}
	return []byte(a.Interrupt), host, id, nil
}

// uninterrupted refuses a turn the journal shows the key was sent into. A harness may record
// no interrupt, so the turn still reads running, and a second key would reach an idle agent,
// where it can open a menu that takes the next doorbell.
func (t *Task) uninterrupted(seat string, gen int, turn string) error {
	evs, err := t.dir.ReadEvents(0)
	if err != nil {
		return err
	}
	for _, ev := range evs {
		if ev.Kind == taskdir.EventSeatInterrupted && ev.Seat == seat && ev.Gen == gen && ev.Turn == turn {
			return &refusal.Refusal{Why: "the interrupt key was already sent into this turn of " + t.tag(seat) + ", and it is sent once", Step: "read its screen in the terminal, and press any further key there"}
		}
	}
	return nil
}

// Interrupt presses the harness's interrupt key in seat's pane, only while generation gen of the
// run uuid is in the turn the lead saw, and reports whether the session file then shows that
// turn stopped. The journal records the key and the outcome.
func Interrupt(ctx context.Context, e Env, id, seat, uuid string, gen int, turn string) (bool, error) {
	before, err := pressInterrupt(e, id, seat, uuid, gen, turn)
	if err != nil {
		return false, err
	}
	proven := false
	for end := time.Now().Add(stopProof); ; {
		var over bool
		if proven, over = provenStopped(e, id, seat, uuid, gen, turn, before); proven || over || time.Now().After(end) || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(stopPoll):
		}
	}
	detail := "the session file did not show the turn stopped"
	if proven {
		detail = "the session file shows the turn stopped"
	}
	if err := recordOutcome(e, id, uuid, taskdir.Event{Kind: taskdir.EventSeatInterrupted, Seat: seat, Gen: gen, Turn: turn, Time: e.Sys.now(), Detail: detail}); err != nil {
		e.warn(fmt.Sprintf("the journal of task %s cannot record the outcome of the interrupt: %v", id, err))
	}
	return proven, nil
}

// hookLine is a seat's rw/busy as it stood at an interrupt's key.
type hookLine struct {
	data []byte
	at   time.Time
	// settled is a line at least hookSettled old when it was read.
	settled bool
}

// provenStopped reads, under the flock, whether seat of the run uuid, still at generation gen,
// records turn as interrupted, and then ends the busy state of that turn's hook line before.
// over is a run or generation that is gone, which proves nothing: a later one under the same id
// is not the one the key went to.
func provenStopped(e Env, id, seat, uuid string, gen int, turn string, before hookLine) (proven, over bool) {
	t, lk, err := lockRun(e, id, seat, uuid)
	if err != nil {
		return false, errors.Is(err, ErrStopped)
	}
	defer lk.Unlock()
	if s, err := t.seat(seat); err != nil || s.Gen != gen {
		return false, true
	}
	now, err := TurnOf(e, id, seat)
	if err != nil || now.ID != turn || now.State != harness.TurnInterrupted {
		return false, false
	}
	t.endBusy(e, id, seat, gen, turn, before)
	// A queued message may ring now.
	store.WakeWatch(e.Home)
	return true, false
}

// endBusy marks the hook line before as interrupted while it is settled, still stands and reads
// busy, or waiting on input. The mark is taken back if another turn has begun by then. A turn that
// begins later writes rw/busy again, which the mark does not cover.
func (t *Task) endBusy(e Env, id, seat string, gen int, turn string, before hookLine) {
	sd := t.SeatDir(seat)
	data, at, err := sd.HookLine()
	if err == nil && (!before.settled || !at.Equal(before.at) || !bytes.Equal(data, before.data)) {
		return
	}
	if err == nil && harness.ParseBusy(data, gen) == harness.Working {
		err = sd.MarkInterrupted(data, at)
		if now, terr := TurnOf(e, id, seat); err == nil && (terr != nil || now.ID != turn || now.State != harness.TurnInterrupted) {
			err = t.dir.Remove(sd.Interrupted())
		}
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		e.warn(fmt.Sprintf("seat %s is stopped but may still read busy, so a queued message may wait: %v", t.tag(seat), err))
	}
}

// recordOutcome appends ev to the journal of the run uuid of task id, live or stopped, and to no
// other run's.
func recordOutcome(e Env, id, uuid string, ev taskdir.Event) error {
	lk, err := store.LockTasks(e.Home, []string{id})
	if err != nil {
		return err
	}
	defer lk.Unlock()
	t, err := load(e, id, true)
	switch {
	case err == nil && t.UUID == uuid:
		_, err = t.dir.AppendEvent(ev)
		return err
	case err != nil && !errors.As(err, new(*store.NoTask)):
		return err
	}
	r, err := StoppedAs(e, id, uuid)
	if err != nil || r == nil {
		return cmp.Or(err, fmt.Errorf("that run of task %s has no record", id))
	}
	_, err = r.dir.AppendEvent(ev)
	return err
}

func pressInterrupt(e Env, id, seat, uuid string, gen int, turn string) (before hookLine, _ error) {
	// The flock keeps a restart or stop out through the key, as Terminal.Type does.
	t, lk, err := lockRun(e, id, seat, uuid)
	if err != nil {
		return before, err
	}
	defer lk.Unlock()
	s, err := t.seat(seat)
	if err != nil {
		return before, err
	}
	tag := t.tag(seat)
	if s.Gen != gen {
		return before, &refusal.Refusal{Why: "seat " + tag + " restarted, so nothing was sent", Step: "reload the page", Cause: ErrRestarted}
	}
	key, host, ident, err := t.interruptible(e, seat, s)
	if err != nil {
		return before, err
	}
	// The hold keeps the watcher from ringing into the key.
	mark := []byte(workbenchHold + " " + rand.Text() + "\n")
	held, err := t.holdLocked(seat, true, mark)
	if err != nil {
		return before, err
	}
	if held {
		defer func() {
			if _, err := t.holdLocked(seat, false, mark); err != nil {
				e.warn(fmt.Sprintf("seat %s stays on hold: %v; take it off with munsu hold %[1]s --off", tag, err))
			}
		}()
	}
	// Last, so the turn has the least time to change before the key.
	now, err := TurnOf(e, id, seat)
	if err != nil {
		return before, err
	}
	if turn == "" || now.ID != turn || now.State != harness.TurnRunning {
		return before, &refusal.Refusal{Why: "the turn you saw of " + tag + " is not the one running, so nothing was sent", Step: "look at the conversation before stopping again"}
	}
	if err := t.uninterrupted(seat, gen, turn); err != nil {
		return before, err
	}
	// Written before the key, so a key is never sent twice, by a second request or a new serve.
	if _, err := t.dir.AppendEvent(taskdir.Event{Kind: taskdir.EventSeatInterrupted, Seat: seat, Gen: gen, Turn: turn, Time: e.Sys.now(), Detail: "the workbench sent the harness's interrupt key"}); err != nil {
		return before, fmt.Errorf("the journal of task %s cannot record the interrupt, so nothing was sent: %w", id, err)
	}
	// A line that cannot be read now is one endBusy does not mark.
	before.data, before.at, _ = t.SeatDir(seat).HookLine()
	before.settled = time.Since(before.at) >= hookSettled
	if err := host.Can().Type(t.addr(seat), ident, key); err != nil {
		return before, fmt.Errorf("the interrupt key of seat %s may not have arrived: %w", tag, err)
	}
	return before, nil
}

// SeatNames are the seats of the run uuid of task id a message from seat could name: each other
// spawned one whose name holds q.
func SeatNames(e Env, id, seat, uuid, q string) ([]string, error) {
	t, lk, err := lockRun(e, id, seat, uuid)
	if err != nil {
		return nil, err
	}
	defer lk.Unlock()
	all, err := t.Spawns()
	if err != nil {
		return nil, err
	}
	q = strings.ToLower(q)
	return slices.DeleteFunc(all, func(s string) bool {
		return s == seat || !strings.Contains(strings.ToLower(s), q) || t.NotSpawned(s) != nil
	}), nil
}
