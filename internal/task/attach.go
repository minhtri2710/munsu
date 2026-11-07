package task

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

// refusal is why, and the command to run instead. DeadStep gives its step for a state Restart
// will not revive a seat from.
type refusal struct{ why, step string }

func (r *refusal) Error() string { return r.why + "; " + r.step }

// lostReader is the refusal of a reader that cannot come back, whose step is roundStep.
type lostReader struct{ error }

func (l lostReader) Unwrap() error { return l.error }

// DeadStep is the next step for seat of t with no live pane: how to revive it, or, when Restart
// refuses it, the command that is runnable instead. It applies the state rules Restart applies.
// revives is true only when the step restarts this seat.
func (e Env) DeadStep(t *Task, seat string) (step string, revives bool) {
	err := t.restartable(seat)
	var r *refusal
	switch {
	case err == nil:
		// Restart refuses a reader outside the open round, so this one's round is open.
		if rd, ok := t.readerRound(seat); ok && t.voted(seat) {
			return fmt.Sprintf("its verdict counts in round %d, so wait for the round with munsu inbox %s --wait, or %s", rd.N, t.ID,
				e.RestartStep(t, seat, fmt.Sprintf("revive it with munsu restart %s/%s if you need it again", t.ID, seat))), true
		}
		return e.RestartStep(t, seat, fmt.Sprintf("revive it with munsu restart %s/%s", t.ID, seat)), true
	case errors.As(err, &r):
		// A retired seat refused only because max_seats is full: the step alone would not say so.
		if s, _ := t.seat(seat); s.Retired {
			return r.Error(), false
		}
		return r.step, false
	}
	return fmt.Sprintf("its state cannot be read (%v); check it with munsu ls %s/%s", err, t.ID, seat), false
}

// NewRound reports whether DeadStep's step for seat opens a new round: seat is a reader that
// cannot come back, and the layout has a hand-in seat.
func (t *Task) NewRound(seat string) bool {
	return t.HandinSeat() != "" && errors.As(t.restartable(seat), new(lostReader))
}

// AllDeadStep is the lead's step once every seat of the task reads dead at once, as when the
// pane server is gone: restart each dead writer and each reader of the open round that has not
// voted, since a new round drops the votes in, and give a new round only for a reader that does
// not come back. With only voted readers dead, the step is to wait for their round's tally.
func (t *Task) AllDeadStep(dead []string) string {
	var writers, readers []string
	gone := false
	for _, s := range dead {
		restart := fmt.Sprintf("munsu restart %s/%s", t.ID, s)
		switch _, r, err := t.role(s); {
		case err != nil || r.Access != "read":
			writers = append(writers, restart)
		case t.restartable(s) != nil:
			gone = true
		case !t.voted(s):
			readers = append(readers, restart)
		}
	}
	var steps []string
	if len(writers) > 0 {
		steps = append(steps, "restart the writers with "+strings.Join(writers, ", "))
	}
	if len(readers) > 0 {
		steps = append(steps, "restart the readers that have not voted with "+strings.Join(readers, ", "))
	}
	if gone {
		steps = append(steps, "for the readers that cannot come back, "+t.roundStep())
	}
	if r, ok := t.CurrentRound(); ok && len(steps) == 0 {
		steps = append(steps, fmt.Sprintf("the verdicts count in round %d, so wait for the round with munsu inbox %s --wait", r.N, t.ID))
	}
	return strings.Join(steps, "; ")
}

// voted reports whether the watcher recorded a verdict for reader seat.
func (t *Task) voted(seat string) bool {
	_, err := os.Lstat(t.SeatDir(seat).Verdict())
	return err == nil
}

// ReaderEnded reports whether seat is a reader of a round that has an outcome.
func (t *Task) ReaderEnded(seat string) bool {
	_, r, err := t.role(seat)
	_, open := t.readerRound(seat)
	return err == nil && r.Access == "read" && !open
}

// NotSpawned is the refusal for a seat with no seat.yaml, nil for one that has it.
func (t *Task) NotSpawned(seat string) error {
	if _, err := t.seat(seat); errors.Is(err, fs.ErrNotExist) {
		return t.unspawned(seat)
	}
	return nil
}

// restartable returns nil when the state of seat lets Restart respawn it, a *refusal when it
// does not, wrapped in a lostReader for a reader that cannot come back, and any other error
// when the state cannot be read.
func (t *Task) restartable(seat string) error {
	_, r, err := t.role(seat)
	if err != nil {
		return err
	}
	if t.ReaderEnded(seat) {
		return lostReader{&refusal{"reader " + seat + " belongs to an ended round", t.roundStep()}}
	}
	if err := t.NotSpawned(seat); err != nil {
		return err
	}
	if !slices.Contains(t.seats(), seat) {
		return t.unspawned(seat)
	}
	s, err := t.seat(seat)
	if err != nil {
		return err
	}
	// A retired dynamic seat freed its slot, so it comes back only if it fits again.
	if _, dyn := t.Dynamic[seat]; dyn && s.Retired {
		if live, err := t.full(); live != "" {
			r := err.(*refusal)
			return &refusal{r.why, fmt.Sprintf("%s, then revive it with munsu restart %s/%s", r.step, t.ID, seat)}
		} else if err != nil {
			return err
		}
	}
	if r.Access == "read" {
		v, err := store.ReadNoFollow(t.SeatDir(seat).Verdict(), 1<<10)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if w := strings.Fields(string(v)); s.Attention != "" || len(w) > 0 && (Verdict(w[0]) == VerdictBlocked || Verdict(w[0]) == VerdictAbsent) {
			return lostReader{&refusal{"reader " + seat + " is absent, and absence is final", t.roundStep()}}
		}
	}
	return nil
}

// roundStep is what a reader that cannot come back leaves the lead: a new round when the
// layout has a hand-in seat, else the end of the task.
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
	r, open := t.CurrentRound()
	if !open {
		return fmt.Sprintf("a council ends once the lead has read its notice: run munsu inbox %s, or end it now with munsu stop %[1]s", t.ID)
	}
	at := ""
	if fi, err := os.Stat(filepath.Join(t.dir, "round")); err == nil {
		at = " at " + fi.ModTime().Add(t.Layout.Watch.ReviewTimeout).UTC().Format(time.RFC3339)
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
