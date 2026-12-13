package watch

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// headless runs headless reader s of t's open round, once per generation: with no ident it
// starts the run, which a goroutine of its own reaps, and once the run's process is gone,
// whichever watcher started it, collect reads its output once. A run that outlives the round's
// review_timeout is marked absent, and the tally then ends its group. A reader that is final, as
// one whose munsu done the round took, is neither started nor judged: its run is left to end its
// turn, so its usage is still collected, and is ended once it has run review_timeout. The
// caller holds the flock.
func (w *watcher) headless(t *task.Task, s string) {
	if !t.Headless(s) {
		return
	}
	sd := w.seatDir(t, s)
	st, err := sd.Seat()
	if err != nil || st.Retired {
		return
	}
	final := t.ReaderFinal(s, st)
	if final && st.Collected == st.Gen {
		return
	}
	id, err := sd.ReadIdent()
	e := w.e
	if why, _ := w.exitWhy(t, s, st.Gen); why != "" && !final {
		// An ended run whose count a crash cut is still counted.
		if err == nil && st.Collected < st.Gen {
			w.collect(t, s, st)
		}
		w.lapsed(t, s, "exit")
		return
	}
	switch {
	case errors.Is(err, fs.ErrNotExist) && !final && w.ctx.Err() == nil:
		var wait func() error
		w.off(func() { wait, err = task.StartHeadless(w.ctx, e, t, s) })
		if err != nil {
			w.headlessEnd(t, s, st, "it did not start: "+err.Error(), nil)
			return
		}
		go wait()
	case errors.Is(err, fs.ErrNotExist) && final:
		// A final reader with no run, as one its round ended before it started, has none to
		// collect.
		st.Collected = st.Gen
		w.saveSeat(t, s, st)
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		w.once(t.ID, key{"headless", seatTag(t, s)}, fmt.Sprintf("read the ident of headless seat %s: %v", seatTag(t, s), err))
	default:
		var state proc.State
		w.off(func() { state = t.SeatAlive(e, nil, s, id) })
		if state != proc.Dead {
			if err := t.TrimDiag(s, task.DiagLive); err != nil {
				w.once(t.ID, key{"diag", seatTag(t, s)}, fmt.Sprintf("trim the diagnostics of headless seat %s: %v", seatTag(t, s), err))
			}
		}
		switch {
		case state == proc.Dead && final:
			w.collect(t, s, st)
		case state == proc.Dead:
			w.finish(t, s, st)
		case final:
			w.linger(t, s, st.Gen, id)
		default:
			w.lapsed(t, s, "review_timeout")
		}
	}
}

// linger ends run id, of generation gen, of final headless reader s once it has run for
// review_timeout from its own start, whatever round opened since, as a job off mu and without
// the flock, as a tally's job ends its readers; a seat that moved on to another run since is
// left alone.
func (w *watcher) linger(t *task.Task, s string, gen int, id proc.Ident) {
	if w.sys.now().Sub(id.Start) < t.Layout.Watch.ReviewTimeout {
		return
	}
	w.job(t.UUID, key{"linger", seatTag(t, s)}, func() {
		st, now, err := w.seatDir(t, s).ReadSeat()
		if !w.same(t) || err != nil || st.Gen != gen || !sameRun(gen, id, st.Gen, now) {
			return
		}
		e := w.e
		w.off(func() { err = t.Kill(e, nil, s) })
		if err != nil {
			w.log(err.Error())
		}
	})
}

// collect counts the ended run of headless seat s (task.Collect), logging once a count it could
// not keep, which a later pass tries again.
func (w *watcher) collect(t *task.Task, s string, st *taskdir.Seat) (res harness.Result, data []byte, perr, err error) {
	res, data, perr, err = t.Collect(w.e, s, st)
	if err != nil {
		w.once(t.ID, key{"collect", seatTag(t, s)}, fmt.Sprintf("collect headless seat %s: %v", seatTag(t, s), err))
	}
	return res, data, perr, err
}

// finish collects the ended run of headless reader s, then takes its hand-in: a munsu done the
// run made, else a verdict that opens its reply. A run with neither ends as an exit.
func (w *watcher) finish(t *task.Task, s string, st *taskdir.Seat) {
	res, data, perr, err := w.collect(t, s, st)
	if err != nil {
		// A collect that cannot be kept is tried again, but holds up no round past its due.
		w.lapsed(t, s, "exit")
		return
	}
	if perr == nil {
		// The run's own munsu done comes first; a hand-in left pending, as one whose round
		// cannot be read, waits for a later pass.
		if w.handins(t, s); t.ReaderFinal(s, st) || w.pending(t, s) {
			return
		}
		if v, ok := taskdir.Opening(res.Text); ok {
			h := taskdir.Handin{Verdict: string(v), Body: capBody(res.Text)}
			if perr = w.taskDir(t.ID).WriteYAML(filepath.Join(w.seatDir(t, s).Handin(), task.NewUUID()), h); perr == nil {
				w.handins(t, s)
				return
			}
		}
	}
	why := "its reply opens with no verdict"
	if perr != nil {
		why = "its output cannot be read: " + perr.Error()
	}
	w.headlessEnd(t, s, st, why, t.HeadlessTail(s, data))
}

// pending reports a hand-in of seat s that waits in handin/ for an answer; a handin/ that
// cannot be read may hold one.
func (w *watcher) pending(t *task.Task, s string) bool {
	ents, err := os.ReadDir(w.seatDir(t, s).Handin())
	return err != nil && !errors.Is(err, fs.ErrNotExist) || len(ents) > 0 || exists(w.seatDir(t, s).Done())
}

// ended keeps that headless seat s's run ended, as a pane seat's exit, and tells the lead why
// with the end of its output, unless the round counts it absent now.
func (w *watcher) headlessEnd(t *task.Task, s string, st *taskdir.Seat, why string, tail []string) {
	if !w.keep(t, s, st.Gen, taskdir.ExitedOwn) || w.lapsed(t, s, "exit") {
		return
	}
	tag := seatTag(t, s)
	text := fmt.Sprintf("headless seat %s ended with no verdict: %s.", tag, why) + task.Evidence(tail) + "\n" + w.e.RestartStep(t, s, "Restart it with munsu restart "+tag)
	w.toLead(t, t.NoticeKey(task.NoticeExit, s, st.Gen), text)
}

// capBody cuts text to taskdir.MaxBody at a rune start.
func capBody(text string) string {
	if len(text) <= taskdir.MaxBody {
		return text
	}
	n := taskdir.MaxBody
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n]
}
