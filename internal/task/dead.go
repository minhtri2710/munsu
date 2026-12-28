package task

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// lostReader is the refusal of a reader that cannot come back, whose step is roundStep.
type lostReader struct{ error }

func (l lostReader) Unwrap() error { return l.error }

// DeadStep is the next step for seat of t with no live pane: how to revive it, or, when Restart
// refuses it, the command that is runnable instead. It applies the state rules Restart applies.
// revives is true only when the step restarts this seat.
func (e Env) DeadStep(t *Task, seat string) (step string, revives bool) {
	// A seat whose stop failed or refused after its kills is finished by that stop again, which a restart is not.
	if cmd := t.StopAgain(seat); cmd != "" {
		return fmt.Sprintf("its stop did not finish: run %s again", cmd), false
	}
	err := t.restartable(seat)
	var r *refusal.Refusal
	switch {
	case err == nil:
		// Restart refuses a reader outside the open round, so this one's round is open.
		if rd, ok, err := t.ReaderRound(seat); err == nil && ok && t.voted(seat) {
			return fmt.Sprintf("its verdict counts in round %d, so wait for the round with munsu inbox %s --wait, or %s", rd.N, t.ID,
				e.RestartStep(t, seat, fmt.Sprintf("revive it with munsu restart %s/%s if you need it again", t.ID, seat))), true
		}
		return e.RestartStep(t, seat, fmt.Sprintf("revive it with munsu restart %s/%s", t.ID, seat)), true
	case errors.As(err, &r):
		// A retired seat refused only because max_seats is full: the step alone would not say so.
		if s, _ := t.seat(seat); s.Retired {
			return r.Error(), false
		}
		return r.Step, false
	}
	return fmt.Sprintf("its state cannot be read (%v); check it with munsu ls %s/%s", err, t.ID, seat), false
}

// ScreenLines is how many lines munsu reads of a pane: its visible screen at the bottom and the
// scrollback above it.
const ScreenLines = 200

// LastScreen is the seat's saved capture, none when it saved none; err is a last.txt that
// cannot be read.
func LastScreen(d taskdir.SeatDir) ([]string, error) {
	b, err := store.ReadNoFollow(d.Last(), 1<<20)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if saved := strings.TrimRight(string(b), "\n"); saved != "" {
		return strings.Split(saved, "\n"), nil
	}
	return nil, err
}

func Shown(lines []string) bool {
	return slices.ContainsFunc(lines, func(l string) bool { return strings.TrimSpace(l) != "" })
}

// DeadSeat is why seat of t, at at on host h and read as ss, cannot be attached once its
// process is gone: it is starting while a spawn holds the seat, else dead, with why and its step. With no ident to prove one, each pane under the seat's label is named, never
// acted on. ready is the caller's check that a watcher runs, which a revive needs.
func (e Env) DeadSeat(t *Task, seat string, h pane.Host, at pane.Addr, ss taskdir.SeatState, ready func() error) error {
	tag, noIdent := t.ID+"/"+seat, ss.IdentErr != nil
	if held, err := Claimed(e.Home, t.ID, seat); err != nil {
		return fmt.Errorf("seat %s: %w", tag, err)
	} else if held {
		return fmt.Errorf("seat %s is starting: munsu is spawning it; attach once munsu ls %[1]s reads it alive", tag)
	}
	if list := h.Can().Husks; list != nil && noIdent {
		husks, _ := list(at, ss.Ident)
		for _, cmd := range husks {
			e.Warn(fmt.Sprintf("%s is left open and is not this seat's process; close it by hand: %s", tag, cmd))
		}
	}
	why := "its process exited or its pane was closed"
	if ss.SeatErr == nil {
		switch kept, err := e.deadWhy(t, seat, ss.Seat.Gen, ss.Ident); {
		case err != nil:
			why += ", and why it stopped cannot be read: " + esc.OneLine(err.Error())
		case kept == taskdir.RunsOther:
			why = taskdir.RunsOther
		}
	}
	if err := ready(); err != nil {
		return fmt.Errorf("seat %s is dead: %s; %w", tag, why, err)
	}
	step, _ := e.DeadStep(t, seat)
	// A saved capture that cannot be read may hold why: ls names its error.
	if ls := "munsu ls " + tag; !strings.Contains(step, ls) {
		if lines, err := LastScreen(t.SeatDir(seat)); err != nil || Shown(lines) {
			step += "; or read its last screen with " + ls
		}
	}
	return fmt.Errorf("seat %s is dead: %s; %s", tag, why, step)
}

func (t *Task) NewRound(seat string) bool {
	return t.HandinSeat() != "" && errors.As(t.restartable(seat), new(lostReader))
}

// AllDead is the seats of t that read dead at once, as when munsu's pane server is gone, which
// the host cannot tell from seats that all exited: read holds each seat dir asked, of any
// round, and AllDead is nil unless two or more read dead and every other one is a reader of an
// ended round that reads dead too. A seat that still runs proves the server is there.
func (t *Task) AllDead(read map[string]proc.State) []string {
	names, err := t.dir.SeatNames()
	if err != nil {
		return nil
	}
	var dead []string
	for _, s := range names {
		switch st, asked := read[s]; {
		case !asked || st == proc.Dead && t.ReaderEnded(s):
		case st != proc.Dead:
			return nil
		default:
			dead = append(dead, s)
		}
	}
	if len(dead) < 2 {
		return nil
	}
	return dead
}

// AllDeadStep is the lead's step once every seat of the task reads dead at once, as when the
// pane server is gone: restart each dead writer and each reader of the open round that has not
// voted, since a new round drops the votes in, and give a new round only for a reader that does
// not come back. With only voted readers dead, the step is to wait for their round's tally.
func (t *Task) AllDeadStep(dead []string) string {
	var writers, readers, finish []string
	gone := false
	for _, s := range dead {
		if cmd := t.StopAgain(s); cmd != "" {
			if !slices.Contains(finish, cmd) {
				finish = append(finish, cmd)
			}
			continue
		}
		restart := fmt.Sprintf("munsu restart %s/%s", t.ID, s)
		switch _, r, err := t.role(s); {
		case err != nil || r.Access != layout.AccessRead:
			writers = append(writers, restart)
		case t.restartable(s) != nil:
			gone = true
		case !t.voted(s):
			readers = append(readers, restart)
		}
	}
	var steps []string
	for _, cmd := range finish {
		steps = append(steps, "run "+cmd+" again to finish the stop that failed")
	}
	if len(writers) > 0 {
		steps = append(steps, "restart the writers with "+strings.Join(writers, ", "))
	}
	if len(readers) > 0 {
		steps = append(steps, "restart the readers that have not voted with "+strings.Join(readers, ", "))
	}
	if gone {
		steps = append(steps, "for the readers that cannot come back, "+t.roundStep())
	}
	switch r, ok, err := t.CurrentRound(); {
	case err != nil:
		steps = append(steps, t.unreadRounds(err))
	case ok && len(steps) == 0:
		steps = append(steps, fmt.Sprintf("the verdicts count in round %d, so wait for the round with munsu inbox %s --wait", r.N, t.ID))
	}
	return strings.Join(steps, "; ")
}

func (t *Task) voted(seat string) bool {
	_, err := os.Lstat(t.SeatDir(seat).Verdict())
	return err == nil
}

// ReaderEnded reports whether seat is a reader outside the open round. While the round file
// cannot be read no reader has ended. Only a reader's asks for the round file.
func (t *Task) ReaderEnded(seat string) bool {
	if !t.reader(seat) {
		return false
	}
	rs, err := t.dir.Rounds()
	return t.ReaderEndedIn(seat, rs, err)
}

// ReaderEndedIn is ReaderEnded with rs and rerr the round file as one read gave it, for a caller
// that asks of many seats.
func (t *Task) ReaderEndedIn(seat string, rs []taskdir.Round, rerr error) bool {
	n, _ := taskdir.ParseName(seat)
	open := len(rs) > 0 && rs[len(rs)-1].Outcome == taskdir.RoundOpen && rs[len(rs)-1].N == n.Round
	return t.reader(seat) && rerr == nil && !open
}

// reader reports whether seat is a reader of t's layout; only a reader's name carries a round.
func (t *Task) reader(seat string) bool {
	if n, ok := taskdir.ParseName(seat); !ok || n.Round == 0 {
		return false
	}
	_, r, err := t.role(seat)
	return err == nil && r.Access == layout.AccessRead
}

func (t *Task) NotSpawned(seat string) error {
	if _, err := t.seat(seat); errors.Is(err, fs.ErrNotExist) {
		return t.unspawned(seat)
	}
	return nil
}

// unspawned refuses a seat with no seat.yaml. A dynamic one was recorded by a spawn that
// failed before writing it, and start resumes it; a reader of a round not open yet is recorded
// when its round opens.
func (t *Task) unspawned(name string) error {
	if err := t.notLaunched(name); err != nil {
		return err
	}
	if _, dyn := t.Dynamic[name]; dyn {
		return &refusal.Refusal{Why: t.ID + "/" + name + " never finished spawning", Step: "resume it with munsu start " + t.ID}
	}
	if s, ok := taskdir.ParseName(name); ok && s.Round > 0 {
		n := s.Round
		rs, err := t.dir.Rounds()
		if err != nil {
			return err
		}
		if n > len(rs) && slices.Contains(t.Readers(n), name) {
			return &refusal.Refusal{Why: fmt.Sprintf("%s/%s is a reader of round %d, which has not opened", t.ID, name, n), Step: fmt.Sprintf("it spawns when round %d opens; munsu ls %s lists the open round's readers", n, t.ID)}
		}
	}
	return &refusal.Refusal{Why: t.ID + "/" + name + " is not a spawned seat", Step: "list the seats with munsu ls " + t.ID}
}

// restartable returns nil when the state of seat lets Restart respawn it, a *Refusal when it
// does not, wrapped in a lostReader for a reader that cannot come back, and any other error
// when the state cannot be read.
func (t *Task) restartable(seat string) error {
	_, r, err := t.role(seat)
	if err != nil {
		return err
	}
	if t.ReaderEnded(seat) {
		return lostReader{&refusal.Refusal{Why: "reader " + seat + " belongs to an ended round", Step: t.roundStep()}}
	}
	if err := t.NotSpawned(seat); err != nil {
		return err
	}
	seats, err := t.seats()
	if err != nil {
		return err
	}
	if !slices.Contains(seats, seat) {
		return t.unspawned(seat)
	}
	s, err := t.seat(seat)
	if err != nil {
		return err
	}
	// A retired dynamic seat freed its slot, so it comes back only if it fits again.
	if _, dyn := t.Dynamic[seat]; dyn && s.Retired {
		if live, r := t.full(); live != "" {
			return &refusal.Refusal{Why: r.Why, Step: fmt.Sprintf("%s, then revive it with munsu restart %s/%s", r.Step, t.ID, seat)}
		} else if r != nil {
			return r
		}
	}
	if r.Access == layout.AccessRead {
		m, err := t.SeatDir(seat).ReadMark()
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if s.Attention != "" || m.Verdict == taskdir.VerdictBlocked || m.Verdict == taskdir.VerdictAbsent {
			return lostReader{&refusal.Refusal{Why: "reader " + seat + " is absent, and absence is final", Step: t.roundStep()}}
		}
	}
	return nil
}

// revivable is restartable, and that no old process of seat is left running (notLeft).
func (t *Task) revivable(e Env, seat string) error {
	if err := t.restartable(seat); err != nil {
		return err
	}
	host, err := e.PaneHost(t, t.InPane(seat))
	if err != nil {
		return err
	}
	return e.notLeft(t, host, seat)
}

// unreadRounds is the step for t while its round file cannot be read, as err says.
func (t *Task) unreadRounds(err error) string {
	return fmt.Sprintf("the rounds of task %s cannot be read (%v); fix that, then check it with munsu ls %[1]s", t.ID, err)
}

// roundStep is what a reader that cannot come back leaves the lead.
func (t *Task) roundStep() string {
	if t.HandinSeat() != "" {
		return "open a new round with munsu review " + t.ID
	}
	return t.endStep(nil)
}

// endStep is how a task without a hand-in seat ends: a council when the lead reads its notice,
// which comes once its open round has every advisor's verdict or absence. dead maps each dead
// advisor of that round to its step.
func (t *Task) endStep(dead map[string]string) string {
	if !t.Layout.Council {
		return "end the task with munsu stop " + t.ID
	}
	r, open, err := t.CurrentRound()
	if err != nil {
		return t.unreadRounds(err)
	}
	if !open {
		return fmt.Sprintf("a council ends once the lead has read its notice: run munsu inbox %s, or end it now with munsu stop %[1]s", t.ID)
	}
	at := ""
	if due, err := t.RoundDue(); err == nil {
		at = " at " + due.UTC().Format(time.RFC3339)
	}
	var waits, steps []string
	for _, s := range t.Readers(r.N) {
		if t.voted(s) {
			continue
		}
		waits = append(waits, s)
		if step, ok := dead[s]; ok {
			steps = append(steps, fmt.Sprintf("%s is dead, and unless it is restarted the round counts it absent%s: %s", s, at, step))
		}
	}
	head := fmt.Sprintf("council %s's round %d is open", t.ID, r.N)
	if len(waits) > 0 {
		head += " and waits for " + strings.Join(waits, ", ")
	}
	return strings.Join(append(append([]string{head}, steps...),
		fmt.Sprintf("wait for its notice with munsu inbox %s --wait, or end it now with munsu stop %[1]s, which ends it with no conclusion", t.ID)), "; ")
}
