package watch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/redact"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// headless runs headless seat s once per generation: with no ident it starts the run, which a
// goroutine of its own reaps, and once the run's process is gone, whichever watcher started it,
// collect reads its output once. A reader's run that outlives its round's review_timeout is
// marked absent, and the tally then ends its group. A reader that is final, as one whose munsu
// done the round took, is neither started nor judged: its run is left to end its turn, so its
// usage is still collected, and is ended once it has run review_timeout. A writer's run is ended
// once it has run review_timeout, and its end is told to the lead; only a restart runs it again.
// The caller holds the flock.
func (w *watcher) headless(t *task.Task, s string, ps *pass) {
	if !t.Headless(s) {
		return
	}
	r := w.readSeat(ps, t, s)
	st, id, err := r.st, r.id, r.err
	if st == nil || st.Role == "" || st.Retired {
		return
	}
	final, reader := t.ReaderFinal(s, st), t.Layout.Roles[st.Role].Access == layout.AccessRead
	if final && st.Collected == st.Gen {
		return
	}
	e := w.e
	if uncertain, changed := t.CheckLaunch(e, s, st, err); changed {
		w.saveSeat(t, s, st)
		if uncertain {
			w.uncertainLaunch(t, s, st, reader)
			return
		}
	} else if uncertain {
		w.uncertainLaunch(t, s, st, reader)
		return
	}
	why, _ := w.exitWhy(t, s, st.Gen)
	if why != "" && !final {
		// An ended run whose count a crash cut is still counted.
		if err == nil && st.Collected < st.Gen {
			w.active = true
			w.collect(t, s, st)
		}
		if reader {
			w.lapsed(t, s, "exit")
		}
		return
	}
	switch {
	case t.RunWaits(s, st, err, why) && w.ctx.Err() == nil:
		w.active = true
		w.queueHeadlessStart(t, s)
	case errors.Is(err, fs.ErrNotExist) && final:
		// A final reader with no run, as one its round ended before it started, has none to
		// collect.
		w.active = true
		st.Collected = st.Gen
		w.saveSeat(t, s, st)
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		w.once(t.ID, key{"headless", seatTag(t, s)}, fmt.Sprintf("read the ident of headless seat %s: %v", seatTag(t, s), err))
	default:
		w.active = true
		state := t.SeatAlive(e, nil, s, id)
		if state != proc.Dead {
			if err := t.TrimDiag(s, task.DiagLive); err != nil {
				w.once(t.ID, key{"diag", seatTag(t, s)}, fmt.Sprintf("trim the diagnostics of headless seat %s: %v", seatTag(t, s), err))
			}
		}
		switch {
		case state == proc.Dead:
			w.collectDead(t, s, st.Gen, id)
		case final || !reader:
			w.linger(t, s, st.Gen, id)
		default:
			w.lapsed(t, s, "review_timeout")
		}
	}
}

// hasHeadlessRole reports whether t's layout declares any headless role.
func hasHeadlessRole(t *task.Task) bool {
	for _, r := range t.Layout.Roles {
		if r.Headless {
			return true
		}
	}
	return false
}

// fastStartHeadless scans tasks for headless seats that have no ident yet and dispatches their
// off-mu launch jobs immediately, before w.files() spends time routing, locking, and checking
// doorbells/sidebar across all other tasks. No task flock is taken here: startHeadlessOffMu
// acquires the flock and re-validates task and seat state before launching. Pre-flock seat reads
// bypass ps.seats so w.try always re-checks seat.yaml/ident under the task flock.
func (w *watcher) fastStartHeadless(ts []*task.Task, ps *pass) {
	if w.ctx.Err() != nil {
		return
	}
	for _, t := range ts {
		if w.starting[t.ID] > 0 || !hasHeadlessRole(t) {
			continue
		}
		for _, s := range w.seatNames(ps, t.ID) {
			if !t.Headless(s) {
				continue
			}
			// Cheap check: if ident already exists, this seat does not need a fast start.
			if _, err := os.Lstat(w.seatDir(t, s).Ident()); !errors.Is(err, fs.ErrNotExist) {
				continue
			}
			r := w.readSeatCached(seatTag(t, s), w.seatDir(t, s))
			st, ierr := r.st, r.err
			if st == nil || st.Role == "" || st.Retired {
				continue
			}
			if st.Launch != nil && st.Launch.Gen == st.Gen {
				continue
			}
			why, _ := w.exitWhy(t, s, st.Gen)
			if t.RunWaits(s, st, ierr, why) {
				w.active = true
				w.queueHeadlessStart(t, s)
			}
		}
	}
}

// queueHeadlessStart schedules startHeadlessOffMu for seat s of task t if not already busy.
func (w *watcher) queueHeadlessStart(t *task.Task, s string) {
	tag := seatTag(t, s)
	what := key{"headless-start", tag}
	if w.busy[what] {
		return
	}
	w.busy[what] = true
	w.starting[t.ID]++
	ctx, e := w.ctx, w.e
	snap := t.Clone()
	stamps, hasStamps := taskStamps(e.Home, t.ID)
	seatDir := w.seatDir(t, s)
	w.jobs.Go("headless start "+tag, func() {
		defer func() {
			w.mu.Lock()
			delete(w.busy, what)
			w.starting[snap.ID]--
			if w.starting[snap.ID] <= 0 {
				delete(w.starting, snap.ID)
			}
			w.mu.Unlock()
		}()
		w.startHeadlessOffMu(ctx, e, snap, stamps, hasStamps, s, seatDir)
	})
}

// startHeadlessOffMu runs a headless-start job completely off w.mu so it never contends with
// w.files() for w.mu while taking the task flock, reading seat state, or launching the process.
// w.mu is acquired only if StartHeadless returns an error (to record headlessEnd).
func (w *watcher) startHeadlessOffMu(ctx context.Context, e task.Env, snap *task.Task, stamps [2]store.Stamp, hasStamps bool, s string, seatDir taskdir.SeatDir) {
	if ctx.Err() != nil {
		return
	}
	taskID, taskUUID := snap.ID, snap.UUID
	lk, err := store.TryLockTasks(e.Home, []string{taskID})
	if errors.Is(err, syscall.EWOULDBLOCK) {
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for errors.Is(err, syscall.EWOULDBLOCK) {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				lk, err = store.TryLockTasks(e.Home, []string{taskID})
			}
		}
	}
	if err != nil {
		return
	}
	defer lk.Unlock()
	if ctx.Err() != nil {
		return
	}
	t := snap
	if cur, ok := taskStamps(e.Home, taskID); !hasStamps || !ok || cur != stamps {
		loaded, lerr := task.Load(e, taskID)
		if lerr != nil || loaded.UUID != taskUUID {
			return
		}
		t = loaded
	}
	st, _, ierr := seatDir.ReadSeat()
	if st == nil || st.Role == "" || st.Retired {
		return
	}
	why, xerr := seatDir.ExitWhy(st.Gen)
	if xerr != nil {
		// What the reason holds is unknown, so no run starts over it.
		w.mu.Lock()
		w.once(t.ID, key{"exitread", seatTag(t, s)}, fmt.Sprintf("read why %s/%s stopped: %v", t.ID, s, xerr))
		w.mu.Unlock()
		return
	}
	if !t.RunWaits(s, st, ierr, why) {
		return
	}
	wait, serr := task.StartHeadless(ctx, e, t, s)
	if serr != nil {
		w.mu.Lock()
		w.headlessEnd(t, s, st, "it did not start: "+serr.Error(), nil)
		w.mu.Unlock()
		return
	}
	go func() {
		_ = wait()
		w.emu.Lock()
		defer w.emu.Unlock()
		if !w.runEnded {
			store.WakeWatch(e.Home)
		}
	}()
}

// postUncertainLaunch tells the lead once per generation that seat s's launch was interrupted
// before its ident was recorded and will not be replayed automatically.
func (w *watcher) postUncertainLaunch(t *task.Task, s string, st *taskdir.Seat) {
	tag := seatTag(t, s)
	kind := "seat"
	if t.Headless(s) {
		kind = "headless seat"
	}
	text := fmt.Sprintf("%s %s, generation %d: launch was interrupted before ident was recorded; outcome is uncertain and will not be replayed automatically. Verify externally, then run munsu restart %s.", kind, tag, st.Gen, tag)
	w.toLead(t, t.NoticeKey(task.NoticeUncertain, s, st.Gen), text)
}

// uncertainLaunch tells the lead once per generation that headless seat s's launch was
// interrupted before its ident was recorded and will not be replayed automatically. For a reader,
// it allows the round to lapse past review_timeout so the round does not hang forever.
func (w *watcher) uncertainLaunch(t *task.Task, s string, st *taskdir.Seat, reader bool) {
	w.postUncertainLaunch(t, s, st)
	if reader {
		w.lapsed(t, s, "exit")
	}
}

// ranTo is now less the time the machine slept since run id started, as far as this watcher saw.
func (w *watcher) ranTo(id proc.Ident) time.Time {
	return w.sys.now().Add(-slept(id.Start, w.napped()))
}

// linger ends run id, of generation gen, of headless writer s or final headless reader s once it
// has run for review_timeout from its own start, not counting the machine's sleep, whatever round
// opened since. It acquires the task flock around the check and kill so it never races with a
// concurrent Restart or Collect; a seat that moved on to another run since is left alone.
func (w *watcher) linger(t *task.Task, s string, gen int, id proc.Ident) {
	due := func(t *task.Task) bool { return !w.ranTo(id).Before(t.RunDue(id)) }
	if !due(t) {
		return
	}
	w.job(t.UUID, key{"linger", seatTag(t, s)}, func() {
		w.locked(w.ctx, t, func(t *task.Task) {
			st, now, err := w.seatDir(t, s).ReadSeat()
			if err != nil || st.Gen != gen || !sameRun(gen, id, st.Gen, now) || !due(t) {
				return
			}
			e := w.e
			w.off(func() { err = t.Kill(e, nil, s) })
			if err != nil {
				w.log(err.Error())
			}
		})
	})
}

// collectDead offloads collecting and settling an ended headless run to a per-seat job so its
// disk writes and fsyncs run off w.mu in parallel across tasks.
func (w *watcher) collectDead(k *task.Task, s string, gen int, id proc.Ident) {
	tag := seatTag(k, s)
	what := key{"headless-collect", tag}
	if w.busy[what] {
		return
	}
	w.busy[what] = true
	w.starting[k.ID]++
	w.jobs.Go("headless collect "+tag, func() {
		w.mu.Lock()
		defer func() {
			delete(w.busy, what)
			w.starting[k.ID]--
			if w.starting[k.ID] <= 0 {
				delete(w.starting, k.ID)
			}
			w.mu.Unlock()
		}()
		if w.ctx.Err() != nil {
			return
		}
		w.locked(w.ctx, k, func(t *task.Task) {
			st, now, ierr := w.seatDir(t, s).ReadSeat()
			if ierr != nil || st == nil || st.Role == "" || st.Retired || !sameRun(gen, id, st.Gen, now) {
				return
			}
			final, reader := t.ReaderFinal(s, st), t.Layout.Roles[st.Role].Access == layout.AccessRead
			if final && st.Collected == st.Gen {
				return
			}
			switch {
			case final:
				w.collect(t, s, st)
			case !reader:
				w.written(t, s, st, now)
			default:
				w.finish(t, s, st)
			}
			if rd, open, err := w.memo.currentRound(t, w.taskDir(t.ID)); err == nil && open {
				w.tally(t, rd)
			}
		})
	})
}

// collect counts the ended run of headless seat s (task.Collect), logging once a count it could
// not keep, which a later pass tries again.
func (w *watcher) collect(t *task.Task, s string, st *taskdir.Seat) (res harness.Result, data []byte, perr, err error) {
	res, data, perr, err = t.Collect(w.e, s, st)
	delete(w.seatSnap, seatTag(t, s))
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
		if h, ok := t.ReplyHandin(s, res); ok {
			hp := filepath.Join(w.seatDir(t, s).Handin(), task.NewUUID())
			if perr = w.taskDir(t.ID).WriteYAML(hp, h); perr == nil {
				w.handins(t, s)
				return
			}
		}
	}
	why := "its reply opens with no verdict"
	if f := st.Failed(); f != nil {
		why = task.FailedWhy(f)
	} else if perr != nil {
		why = "its output cannot be read: " + perr.Error()
	}
	w.headlessEnd(t, s, st, why, t.HeadlessTail(s, data))
}

// written collects the ended run id of headless writer s, then takes the hand-in its munsu done
// made; the run's reply hands in nothing. Once none is pending, the end is kept, and the lead
// told why the run handed nothing in (task.WriterEnd), unless it did. An answer that cannot be
// read keeps nothing, and a later pass reads it again, as it tries again a collect not kept.
func (w *watcher) written(t *task.Task, s string, st *taskdir.Seat, id proc.Ident) {
	_, data, _, err := w.collect(t, s, st)
	if err != nil {
		return
	}
	if w.handins(t, s); w.pending(t, s) {
		return
	}
	why, err := t.WriterEnd(s, st.Gen, id, w.ranTo(id))
	switch {
	case err != nil:
		w.once(t.ID, key{"answered", seatTag(t, s)}, fmt.Sprintf("%s: read its hand-in answers: %v", seatTag(t, s), err))
	case why == "":
		w.keep(t, s, st.Gen, taskdir.ExitedOwn)
	default:
		if f := st.Failed(); f != nil {
			why += "; " + task.FailedWhy(f)
		}
		w.headlessEnd(t, s, st, why, t.HeadlessTail(s, data))
	}
}

// pending reports a hand-in of seat s that waits in handin/ for an answer; a handin/ that
// cannot be read may hold one.
func (w *watcher) pending(t *task.Task, s string) bool {
	ents, err := os.ReadDir(w.seatDir(t, s).Handin())
	return err != nil && !errors.Is(err, fs.ErrNotExist) || len(ents) > 0 || exists(w.seatDir(t, s).Done())
}

// headlessEnd tells the lead why headless seat s's run ended, with the end of its output or, for
// a failed turn, the words of its harness, then keeps the end, as a pane seat's exit: an end
// whose notice is not written yet is not kept, so a later pass, or the next watcher, tells it. A reader the round counts absent now is only kept.
func (w *watcher) headlessEnd(t *task.Task, s string, st *taskdir.Seat, why string, tail []string) {
	reader := t.Layout.Roles[st.Role].Access == layout.AccessRead
	if reader && w.overdue(t) {
		if w.keep(t, s, st.Gen, taskdir.ExitedOwn) {
			w.lapsed(t, s, "exit")
		}
		return
	}
	tag, what := seatTag(t, s), "verdict"
	if !reader {
		what = "hand-in"
	}
	if f := st.Failed(); f != nil {
		tail = strings.Split(f.Text, "\n")
	}
	text := fmt.Sprintf("headless seat %s ended with no %s: %s.", tag, what, why) + redact.Screen(tail) + "\n" + w.e.RestartStep(t, s, "Restart it with munsu restart "+tag)
	k := t.NoticeKey(task.NoticeExit, s, st.Gen)
	w.toLead(t, k, text)
	if lb, err := w.leadBox(t); err != nil || !w.unposted(lb, k) {
		w.keep(t, s, st.Gen, taskdir.ExitedOwn)
	}
}
