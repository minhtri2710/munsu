package watch

import (
	"fmt"
	"time"

	"github.com/minhtri2710/munsu/internal/task"
)

// nap is time the wall clock gained on the monotonic one, as while the machine slept or when the
// clock was set forward, seen at at. review_timeout does not count it.
type nap struct {
	at   time.Time
	gain time.Duration
}

// paidRound is the round of a task whose start was moved on by the first n naps.
type paidRound struct {
	uuid     string
	round, n int
}

// napped is every nap this watcher saw, a new one once the gains since the last sum to over a
// minute. A clock set back adds none.
func (w *watcher) napped() []nap {
	now, awake := w.sys.now().Round(0), w.sys.awake()
	gain := now.Sub(w.wall) - (awake - w.awake)
	if gain > time.Minute {
		w.naps = append(w.naps, nap{now, gain})
	}
	if gain.Abs() > time.Minute {
		w.wall, w.awake = now, awake
	}
	return w.naps
}

// slept is how much of the time since from ns took, none of a nap over before from.
func slept(from time.Time, ns []nap) (d time.Duration) {
	for _, n := range ns {
		d += max(0, min(n.gain, n.at.Sub(from.Add(d))))
	}
	return d
}

// payRound moves the start of t's open round on by the naps since it, once each, so whoever
// reads it, a later watcher too, counts the time awake. It reports whether none is owed: one it
// cannot write is owed still. The caller holds the flock.
func (w *watcher) payRound(t *task.Task) bool {
	ns := w.napped()
	if len(ns) == 0 {
		return true
	}
	rd, open, err := t.CurrentRound()
	if err != nil || !open {
		return err == nil
	}
	p := w.paid[t.ID]
	if p.uuid != t.UUID || p.round != rd.N {
		p = paidRound{uuid: t.UUID, round: rd.N}
	}
	if p.n == len(ns) {
		return true
	}
	at, err := t.Dir().RoundOpened()
	if err == nil {
		if d := slept(at, ns[p.n:]); d > 0 {
			err = t.Dir().MoveRoundOpened(at.Add(d))
		}
	}
	if err != nil {
		w.once(t.ID, key{"slept", t.ID}, fmt.Sprintf("task %s round %d: count the machine's sleep: %v; review_timeout waits until it is", t.ID, rd.N, err))
		return false
	}
	p.n = len(ns)
	w.paid[t.ID] = p
	return true
}
