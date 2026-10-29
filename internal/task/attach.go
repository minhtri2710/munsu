package task

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/store"
)

// refusal is why, and the command to run instead. DeadStep gives its step for a state Restart
// will not revive a seat from.
type refusal struct{ why, step string }

func (r *refusal) Error() string { return r.why + "; " + r.step }

// DeadStep is the next step for seat of t with no live pane: how to revive it, or, when Restart
// refuses it, the command that is runnable instead. It applies the state rules Restart applies.
// revives is true only when the step restarts this seat.
func (e Env) DeadStep(t *Task, seat string) (step string, revives bool) {
	err := t.restartable(seat)
	var r *refusal
	switch {
	case err == nil:
		step := fmt.Sprintf("revive it with munsu restart %s/%s", t.ID, seat)
		st, serr := t.seat(seat)
		if id, ierr := t.ident(seat); serr == nil && ierr == nil && e.DeadWhy(t, seat, st.Gen, id) == RunsOther {
			step += ", " + RestartCloses
		}
		if _, r, _ := t.role(seat); r.Access == "read" {
			step += ", or " + t.roundStep()
		}
		return step, true
	case errors.As(err, &r):
		// A retired seat refused only because max_seats is full: the step alone would not say so.
		if s, _ := t.seat(seat); s.Retired {
			return r.Error(), false
		}
		return r.step, false
	}
	return fmt.Sprintf("its state cannot be read (%v); check it with munsu ls %s/%s", err, t.ID, seat), false
}

// AllDeadStep is the lead's step once every seat of the task reads dead at once, as when the
// pane server is gone: restart each dead writer, and give the readers a new round, since a reader
// of an ended round does not come back.
func (t *Task) AllDeadStep(dead []string) string {
	var writers []string
	readers := false
	for _, s := range dead {
		if _, r, err := t.role(s); err == nil && r.Access == "read" {
			readers = true
		} else {
			writers = append(writers, fmt.Sprintf("munsu restart %s/%s", t.ID, s))
		}
	}
	var steps []string
	if len(writers) > 0 {
		steps = append(steps, "restart the writers with "+strings.Join(writers, ", "))
	}
	if readers {
		steps = append(steps, "for the readers, "+t.roundStep())
	}
	return strings.Join(steps, "; ")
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
// does not, and any other error when the state cannot be read.
func (t *Task) restartable(seat string) error {
	_, r, err := t.role(seat)
	if err != nil {
		return err
	}
	if t.ReaderEnded(seat) {
		return &refusal{"reader " + seat + " belongs to an ended round", t.roundStep()}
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
		v, err := store.ReadNoFollow(t.seatDir(seat, "verdict"), 1<<10)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if w := strings.Fields(string(v)); s.Attention != "" || len(w) > 0 && (w[0] == "BLOCKED" || w[0] == "ABSENT") {
			return &refusal{"reader " + seat + " is absent, and absence is final", t.roundStep()}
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
	return t.endStep()
}

// endStep is how a task without a hand-in seat ends: a council when the lead reads its notice.
func (t *Task) endStep() string {
	if t.Layout.Council {
		return fmt.Sprintf("a council ends once the lead has read its notice: run munsu inbox %s, or end it now with munsu stop %[1]s", t.ID)
	}
	return "end the task with munsu stop " + t.ID
}
