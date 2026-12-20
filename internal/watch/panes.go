package watch

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// ringCount is rings in words; a rings past five fails to compile here.
var ringCount = [...]string{1: "once", 2: "twice", 3: "three times", 4: "four times", 5: "five times"}[rings]

const (
	quick  = 30 * time.Second
	reRing = 90 * time.Second
	// exitWait bounds a poll's wait, in exitStep steps, for an exiting seat process to be reaped.
	exitWait, exitStep = 2 * time.Second, 100 * time.Millisecond
	rings              = 4 // the first ring and three re-rings
	// MailCap is the messages a seat may send a minute; the rest are held until released.
	MailCap = 10
	// gcWait bounds git gc --auto, which detaches and returns at once unless gc.autoDetach is
	// false; a foreground gc of a large primary can take minutes. Run's ctx ending cuts it
	// unlogged. gcInterval throttles repeat git gc --auto calls per project root.
	gcWait     = 10 * time.Minute
	gcInterval = 10 * time.Minute
	// stuckAfter is three times the slowest start in the Human-run proof logs (claude, about 19 s).
	stuckAfter = 60 * time.Second
)

type seen struct {
	started bool // a hook state or ready marker was seen
	closed  bool // the attention window closed: started, or an ack of this generation
	gone    bool // its exit was handled
	hash    [32]byte
	since   time.Time // the screen last changed, its quiet_ignore lines aside
	// away is the first of the unbroken proven reads that show none of a needs_input flag's
	// markers on a screen other than the one it was set on, or, while the hook state is input,
	// that the adapter proves back at its empty composer under the input line of mtime awayOf.
	away, awayOf time.Time
	// input is the mtime of the input hook line a flag already covers, so a line the flag was
	// cleared past raises nothing again; over is the mtime of the input line its screen proved
	// answered, so it holds no ring; peeked is the hook state's mtime young last read; turn is
	// the mtime of the last turn end nudge weighed.
	input, over, peeked, turn time.Time
}

func (w *watcher) panes() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if at := w.paned; !at.IsZero() && w.sys.now().Sub(at) >= panePoll {
		w.once("", key{kind: "panes"}, fmt.Sprintf("the pane pass that started at %s still runs; no other starts until it ends", at.UTC().Format(time.RFC3339)))
	}
	w.job("panes", key{kind: "panes"}, func() {
		w.paned = w.sys.now()
		defer func() {
			w.paned = time.Time{}
			delete(w.logged, key{kind: "panes"})
		}()
		live, ok := w.tasks()
		if !ok {
			return
		}
		gc := map[string][]string{}
		for _, t := range live {
			for _, s := range w.seatsOf(t.ID) {
				w.busyWhile(pollKey(t, s), func() { w.poll(t, s, true) })
			}
			w.tick(t)
			p := w.e.Config.Projects[t.Project]
			gc[p.Path] = p.CacheEnv
		}
		w.job("delivery", key{kind: "delivery"}, func() {
			ctx, e, now := w.ctx, w.e, w.sys.now()
			var err error
			w.off(func() { err = task.DispatchDelivery(ctx, e, live, now) })
			if err != nil {
				w.once("", key{"delivery error", err.Error()}, "delivery: "+err.Error())
			}
		})
		now := w.sys.now()
		for dir, strip := range gc {
			if last, ok := w.gcAt[dir]; ok && now.Sub(last) < gcInterval {
				continue
			}
			w.gcAt[dir] = now
			g := w.e.Git(dir, strip)
			w.job("gc "+dir, key{"gc", dir}, func() {
				ctx := w.ctx
				var err error
				w.off(func() {
					gctx, cancel := context.WithTimeout(ctx, gcWait)
					defer cancel()
					_, err = g.Run(gctx, "gc", "--auto")
					if err != nil && errors.Is(gctx.Err(), context.DeadlineExceeded) {
						err = fmt.Errorf("git gc --auto in %s: cut after %s", dir, gcWait)
					}
				})
				if err != nil && ctx.Err() == nil {
					w.once("", key{"gc", dir}, err.Error())
				}
			})
		}
	})
}

// young queues, on every 1s pass, a poll of a seat spawned less than 30s ago, so the lead gets
// an exit within 30s at once, and a full one of a seat whose needs_input flag its screen may
// clear, so the flag clears ScreenClear after its dialog leaves the screen.
func (w *watcher) young(t *task.Task, s string, ps *pass) {
	if t.Headless(s) {
		return
	}
	r := w.readSeat(ps, t, s)
	if errors.Is(r.err, fs.ErrNotExist) && r.st.Role != "" && !r.st.Retired && r.st.Launch != nil && r.st.Launch.Gen == r.st.Gen {
		w.job(hostJob(t.Host), pollKey(t, s), func() { w.poll(t, s, false) })
		return
	}
	full := harness.ClearsWithScreen(r.st.Attention) && r.st.AttentionHash != "" || r.err == nil && r.st.Attention == "" && w.inputDue(t, s, r.st.Gen)
	if r.err == nil && (full || w.sys.now().Sub(r.id.Start) < quick) {
		w.job(hostJob(t.Host), pollKey(t, s), func() { w.poll(t, s, full) })
	}
}

// inputDue reports a hook state of generation gen that turned input since young last read it
// and that no flag covers yet, so its dialog is flagged on this pass, not the next pane pass.
func (w *watcher) inputDue(t *task.Task, s string, gen int) bool {
	sd := w.seatDir(t, s)
	fi, err := os.Lstat(sd.Busy())
	// A seat no poll has seen yet is polled by young anyway; seenOf would start its clocks.
	sn := w.seen[seenKey(seatTag(t, s), gen)]
	if err != nil || sn == nil || fi.ModTime().Equal(sn.peeked) {
		return false
	}
	data, err := sd.ReadBusy()
	// A line that may raise is read again each pass until a full poll covers it.
	if err == nil && w.raises(harness.ParseHookState(data, gen), fi, sn) {
		return true
	}
	sn.peeked = fi.ModTime()
	return false
}

// raises reports an input hook line, as fi stats it, that may raise needs_input: one no flag
// covered yet, written since this watcher started. claude writes nothing when a person denies
// a permission, so a line from before is stale as often as not; a dialog it left showing is
// still flagged by the screen's markers.
func (w *watcher) raises(hs harness.HookState, fi os.FileInfo, sn *seen) bool {
	return hs.Input && fi != nil && !fi.ModTime().Equal(sn.input) && !fi.ModTime().Before(w.born)
}

// paneRead is what a poll's host calls found off mu, for the seat generation and ident it read:
// the pane's state, its screen when it is alive and polled in full or dead and its exit is not
// handled yet, and then why it stopped.
type paneRead struct {
	gen        int
	id         proc.Ident
	state      proc.State
	read       bool
	rd         pane.Screen
	err        error
	why, other string
}

func sameRun(gen int, id proc.Ident, now int, nid proc.Ident) bool {
	return gen == now && id.PID == nid.PID && id.SameStart(nid)
}

// hookState is seat s's hook state for generation gen and the mtime it was read at, stat before
// read: an input line whose dialog sn proved gone (seen.over) reads as idle, since it waits on no
// one.
func (w *watcher) hookState(t *task.Task, s string, gen int, sn *seen) (harness.HookState, time.Time) {
	var stamp time.Time
	if fi, err := os.Lstat(w.seatDir(t, s).Busy()); err == nil {
		stamp = fi.ModTime()
	}
	data, _ := w.seatDir(t, s).ReadBusy()
	hs := harness.ParseHookState(data, gen)
	if hs.Input && !stamp.IsZero() && sn != nil && stamp.Equal(sn.over) {
		hs.Busy = harness.Idle
	}
	return hs, stamp
}

// poll checks one seat's pane, its host calls off mu and without the flock; then polled acts
// on what they found under the flock, which a pass would take, and the pane polled kept is closed.
func (w *watcher) poll(k *task.Task, s string, full bool) {
	// A headless seat has no pane: the file pass runs it (headless).
	if k.Headless(s) {
		return
	}
	tag := seatTag(k, s)
	at := pane.SeatAddr(tag)
	st, id, err := w.seatDir(k, s).ReadSeat()
	host, herr := w.e.Host(k.Host)
	var r *paneRead
	if err == nil && herr == nil && !st.Retired && !k.ReaderFinal(s, st) {
		r = &paneRead{gen: st.Gen, id: id}
		// A reason that cannot be read is logged; the read decides, and exited keeps nothing.
		known, _ := w.exitWhy(k, s, st.Gen)
		gone, probe, sleep, now, ctx := w.seenOf(k, s, st.Gen).gone, w.sys.probe, w.sys.sleep, w.sys.now, w.ctx
		w.off(func() {
			r.state = host.Alive(at, id)
			// A seat exiting in its pane is read once the pane no longer holds its pid, as tmux's
			// once it has reaped the process and read its output to the end, or exitWait passes,
			// so its last output is drained; its screen is read first too, kept if the later
			// read fails, as herdr closes the pane with its process.
			// One proven exiting exited on its own, whatever its pane does in the wait, unless it
			// reads alive after it; a read that cannot tell leaves it exited.
			var early *pane.Screen
			proven := r.state == proc.Dead && !gone && exiting(host, at, id, probe)
			if proven {
				if rd, err := host.Read(at, id, task.ScreenLines); err == nil {
					early = &rd
				}
				for i, start := 0, now(); i < int(exitWait/exitStep) && now().Sub(start) < exitWait && ctx.Err() == nil; i++ {
					sleep(exitStep)
					if pid, err := host.PanePID(at, id); errors.Is(err, pane.ErrGone) || err == nil && pid != id.PID {
						break
					}
				}
				if r.state = host.Alive(at, id); r.state == proc.Unknown {
					r.state = proc.Dead
				}
			}
			if r.read = r.state == proc.Alive && full || r.state == proc.Dead && !gone; r.read {
				r.rd, r.err = host.Read(at, id, task.ScreenLines)
				if early != nil && r.err != nil && r.state == proc.Dead {
					r.rd, r.err = *early, nil
				}
			}
			if r.state == proc.Dead && !gone {
				if r.why = known; r.why == "" && proven {
					r.why = taskdir.ExitedOwn
				} else if r.why == "" {
					r.why = whyFrom(r.err, id, probe)
				}
				if r.why == taskdir.RunsOther {
					r.other = proc.Replaced(id, probe)
				}
			}
		})
	}
	kill := false
	w.try(k, func(t *task.Task) { kill = w.polled(t, s, full, r) })
	if kill {
		w.off(func() { err = host.Kill(at, id) })
		if err != nil && !errors.Is(err, pane.ErrMismatch) {
			w.once(k.ID, key{"close", tag}, fmt.Sprintf("close the exited pane of %s: %v", tag, err))
		}
	}
}

// polled acts on r, a poll's read of seat s, for an exit and, when full, for attention,
// review_timeout, a turn an API error ended, told once per generation in silence's place, and
// silence, or, for a writer whose code is set, for a later code and whether it went on past it.
// A read of another generation or process than the seat's now, or none, decides nothing. It
// reports a pane to close. The caller holds the flock.
func (w *watcher) polled(t *task.Task, s string, full bool, r *paneRead) (kill bool) {
	st, id, err := w.seatDir(t, s).ReadSeat()
	if errors.Is(err, fs.ErrNotExist) && st.Role != "" && !st.Retired {
		uncertain, changed := t.CheckLaunch(w.e, s, st, err)
		if changed {
			w.saveSeat(t, s, st)
		}
		if uncertain {
			w.postUncertainLaunch(t, s, st)
		}
		if full && st.Attention == "" {
			w.lapsed(t, s, "review_timeout")
		}
		return false
	}
	if err != nil || st.Retired {
		return false
	}
	if _, changed := t.CheckLaunch(w.e, s, st, nil); changed {
		w.saveSeat(t, s, st)
	}
	if t.ReaderFinal(s, st) {
		return false
	}
	reader := t.Layout.Roles[st.Role].Access == layout.AccessRead
	_, err = w.e.Host(t.Host)
	a, aerr := harness.Load(st.Harness, w.e.Home.Harnesses())
	if err = cmp.Or(err, aerr); err != nil {
		w.once(t.ID, pollKey(t, s), err.Error())
		return false
	}
	if r == nil || !sameRun(r.gen, r.id, st.Gen, id) {
		return false
	}
	tag, sn, state := seatTag(t, s), w.seenOf(t, s, st.Gen), r.state
	if state != proc.Alive {
		sn.away = time.Time{}
		if state == proc.Dead && !sn.gone && r.read {
			sn.gone = true
			kill = w.exited(t, s, st, a, r)
		}
		if reader && full {
			why := "review_timeout"
			if state == proc.Dead {
				why = "exit"
			}
			w.lapsed(t, s, why)
		}
		return kill
	}
	if !full {
		return false
	}
	rd := r.rd
	if r.err != nil {
		sn.away = time.Time{}
		if reader {
			w.lapsed(t, s, "review_timeout")
		}
		return false
	}
	w.kept(t, s, a, sn, rd)
	screen := rd.Shown()
	// Stat before read: a state read after a write since the flag is from after the flag too.
	fi, ferr := os.Lstat(w.seatDir(t, s).Busy())
	data, err := w.seatDir(t, s).ReadBusy()
	if err := cmp.Or(err, ferr); err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.once(t.ID, key{"busy", tag}, fmt.Sprintf("read the hook state of %s: %v; its screen alone tells its turns", tag, err))
	}
	hs := harness.ParseHookState(data, st.Gen)
	sn.started = sn.started || hs.Busy != harness.Unknown || hs.Ended || a.Ready(screen)
	// The poll that closes the window still matches its own screen.
	hooked := sn.closed
	if !sn.closed && (sn.started || w.acked(t, s, id.Start)) {
		sn.closed = true
	}
	code, ok := a.Attention(screen, harness.Window{Hooked: hooked, Ended: hs.Ended})
	// A dialog the harness reported, input, is needs_input when no code shows on the screen; the
	// screen's markers and the hook raise it through the one attention path below.
	if hs.Input && fi != nil && st.Attention != "" {
		sn.input = fi.ModTime()
	} else if !ok && w.raises(hs, fi, sn) {
		code, ok = harness.NeedsInput, true
	}
	// An open window that is Ended lets every code's markers match.
	_, shows := a.Attention(screen, harness.Window{Ended: true})
	// claude writes nothing when a person denies a permission, and a dialog no marker matches
	// changes the screen as it redraws, so while the hook state is input only the empty composer
	// proves its dialog gone, flagged or not, even on the screen the flag was set on, as a dialog
	// denied before the first read leaves. Each input line, another dialog, starts it again.
	clears := harness.ClearsWithScreen(st.Attention) && st.AttentionHash != "" && st.AttentionHash != screenHash(screen)
	var of time.Time
	if hs.Input && fi != nil {
		clears = (st.Attention == "" || harness.ClearsWithScreen(st.Attention)) && a.EmptyComposer(screen)
		of = fi.ModTime()
	}
	if shows || !clears || !of.Equal(sn.awayOf) {
		sn.away = time.Time{}
	}
	if !shows && clears && sn.away.IsZero() {
		sn.away, sn.awayOf = w.sys.now(), of
	}
	gone := !sn.away.IsZero() && w.sys.now().Sub(sn.away) >= harness.ScreenClear
	if gone && hs.Input && fi != nil {
		sn.over = fi.ModTime()
	}
	if st.Attention != "" {
		// A later input line is another dialog, not progress past this one, nor is an ack before it.
		since := st.AttentionAt
		if hs.Input && fi != nil && fi.ModTime().After(since) {
			since = fi.ModTime()
		}
		fresh := fi != nil && fi.ModTime().After(st.AttentionAt) && hs.Busy != harness.Unknown && !hs.Input || w.acked(t, s, since)
		switch {
		case ok && code != st.Attention:
			// A code seat.yaml did not record is matched again in the same window next poll.
			if !w.attention(t, s, st, code, screen, "") {
				sn.closed = hooked
			}
		case !shows && (fresh || gone):
			w.answered(t, s, st)
		}
		return false
	}
	switch {
	case ok:
		if !w.attention(t, s, st, code, screen, "") {
			sn.closed = hooked
		} else if hs.Input && fi != nil {
			sn.input = fi.ModTime()
		}
	case reader && w.lapsed(t, s, "review_timeout"):
	case hs.Failed:
		w.toLead(t, t.NoticeKey(task.NoticeFailed, s, st.Gen), fmt.Sprintf("seat %[1]s, generation %[2]d: its last turn ended on an API error, and munsu does nothing more. Look with munsu attach %[1]s, or relaunch it with munsu restart %[1]s.", tag, st.Gen)+task.Evidence(screen))
	case t.CanGoSilent(s, st, data) && !(hs.Input && fi != nil && fi.ModTime().Equal(sn.over)) && w.sys.now().Sub(sn.since) >= t.Layout.Watch.SilentAfter:
		w.toLead(t, t.NoticeKey(task.NoticeSilent, s, st.Gen, sn.since.Unix()), fmt.Sprintf("seat %s has been quiet since %s and is not idle; look with munsu attach %s", tag, sn.since.UTC().Format(time.RFC3339), tag))
	}
	if !ok && hs.Ended && !hs.Failed && fi != nil {
		w.nudge(t, s, st, sn, fi.ModTime())
	}
	// The key tells it once per generation, for any access, apart from silent's case above.
	if !ok && !sn.closed && w.sys.now().Sub(sn.since) >= stuckAfter {
		w.toLead(t, t.NoticeKey(task.NoticeStuck, s, st.Gen), fmt.Sprintf("seat %[1]s, generation %[2]d: its start screen has not changed for over a minute and no hook state, ready marker or ack came; it may be a dialog munsu has no marker for, or a slow start. munsu presses nothing: look with munsu attach %[1]s.", tag, st.Gen))
	}
	return false
}

// nudgeCap is the reminders a seat gets per round; nudgeGap is how far apart the turn ends
// they follow must be.
const (
	nudgeCap = 2
	nudgeGap = time.Minute
)

// nudge weighs seat s's turn end at end, unless it weighed it already: while the seat owes its
// round's hand-in or verdict, has no attention, hold or unacked mail, and its layout allows,
// it gets a reminder, up to nudgeCap a round on turn ends nudgeGap apart, then the lead gets
// one notice. The reminders in its inbox, keyed by the turn end, are the record, so a watcher
// restart sends none again. Its doorbell rings behind the same guards as any mail, so it never
// types into a pane someone types in.
func (w *watcher) nudge(t *task.Task, s string, st *taskdir.Seat, sn *seen, end time.Time) {
	if end.Equal(sn.turn) || t.Layout.Watch.NoNudge {
		return
	}
	sn.turn = end
	round, what, ok := w.owes(t, s, st)
	if !ok || exists(w.seatDir(t, s).Hold()) || len(w.unacked(box{t, s})) > 0 {
		return
	}
	ents, err := os.ReadDir(w.seatDir(t, s).Inbox())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.once(t.ID, key{"nudge", seatTag(t, s)}, fmt.Sprintf("read the inbox of %s: %v; it gets no reminder", seatTag(t, s), err))
		return
	}
	// A turn end any round's reminder names was weighed, as a restarted watcher finds after a
	// round failed meanwhile; sent and last count this round's.
	sent, last := 0, time.Time{}
	pre := t.NoticeKey(task.NoticeNudge, s).String() + "_"
	for _, d := range ents {
		rn, ns, _ := strings.Cut(strings.TrimPrefix(d.Name(), pre), "_")
		at, err := strconv.ParseInt(ns, 10, 64)
		if !strings.HasPrefix(d.Name(), pre) || err != nil {
			continue
		}
		if at == end.UnixNano() {
			return
		}
		if rn == strconv.Itoa(round) {
			sent, last = sent+1, time.Unix(0, max(at, last.UnixNano()))
		}
	}
	tag := seatTag(t, s)
	// The lead's notice follows the first turn end past the cap; the gap spaces only reminders.
	if sent < nudgeCap && sent > 0 && end.Sub(last) < nudgeGap {
		return
	}
	if sent >= nudgeCap {
		w.toLead(t, t.NoticeKey(task.NoticeNudge, s, round, "lead"), fmt.Sprintf("seat %s ended its turn again without %s for round %d, after %d reminders; munsu sends it no more. Look with munsu attach %s.", tag, what, round, nudgeCap, tag))
		return
	}
	step := "hand in with munsu done -m SUMMARY once your work is committed"
	if what == "a verdict" {
		step = "end with munsu done PASS|FAIL|BLOCKED -m REASONS"
	}
	w.notice(box{t, s}, t.NoticeKey(task.NoticeNudge, s, round, end.UnixNano()), fmt.Sprintf("your turn ended, and task %s still has no %s from you for round %d: %s. If you are waiting on an answer, go on waiting. (reminder %d of %d)", t.ID, strings.TrimPrefix(what, "a "), round, step, sent+1, nudgeCap))
}

// owes reports the round seat s, read as st, owes what for: a hand-in writer, the round its next
// hand-in opens, while none is pending, reviewed or passed; a reader, its open round's verdict.
// A round file that cannot be read owes nothing.
func (w *watcher) owes(t *task.Task, s string, st *taskdir.Seat) (round int, what string, ok bool) {
	r := t.Layout.Roles[st.Role]
	// A seat a stop left alive owes nothing to a task the lead is ending.
	if w.pending(t, s) || t.StopAgain(s) != "" {
		return 0, "", false
	}
	if r.Access == layout.AccessRead {
		rd, open, err := t.ReaderRound(s)
		return rd.N, "a verdict", err == nil && open && !exists(w.seatDir(t, s).Verdict())
	}
	if !r.HandIn || r.Access != layout.AccessWrite {
		return 0, "", false
	}
	rs, err := t.Dir().Rounds()
	if err != nil {
		return 0, "", false
	}
	if n := len(rs); n > 0 && rs[n-1].Outcome != taskdir.RoundFail {
		return 0, "", false
	}
	if sha, err := t.Unreviewed(); err != nil || sha != "" {
		return 0, "", false
	}
	return len(rs) + 1, "a hand-in", true
}

// lapsed marks seat s absent for why when the open round has passed review_timeout, whatever its
// pane: alive, dead or never started. absent ignores a seat that is not a reader of the open
// round, or that has a verdict.
func (w *watcher) lapsed(t *task.Task, s, why string) bool {
	due, err := t.RoundDue()
	if err != nil || w.sys.now().Before(due) {
		return false
	}
	w.absent(t, s, why)
	return true
}

// exited handles a seat whose process is gone, as r read it. A pane the host kept, as tmux
// does, means the seat exited on its own: the screen is saved from it. A pane that is gone was
// closed, by hand or by a host that closes it with its process, as herdr does: the last saved
// screen stands in. The markers match once more: a code goes through attention. Otherwise a code
// a live poll set is cleared, and the lead gets exit, for a reader as for a writer, and restarts
// it, unless a reader's round has passed review_timeout, which makes it absent at once and
// leaves no restart to offer. Then it reports the pane the host kept to close, but never one
// whose pid runs another program, which only a command that ends the seat closes, once the
// reason is kept in seats/<s>/exit, so a restarted watcher, which finds the pane it closed gone,
// still gives the one the lead was told. A reason that could not be kept leaves the pane open,
// so a later read still finds it kept.
func (w *watcher) exited(t *task.Task, s string, st *taskdir.Seat, a *harness.Adapter, r *paneRead) (kill bool) {
	why, kept := w.exitWhy(t, s, st.Gen)
	rd, err, other := r.rd, r.err, r.other
	last := rd.Shown()
	if why == "" {
		why = r.why
		kept = kept && w.keep(t, s, st.Gen, why)
	}
	head, next := fmt.Sprintf("seat %s/%s exited on its own.", t.ID, s), fmt.Sprintf("Restart it with munsu restart %s/%s", t.ID, s)
	switch why {
	case taskdir.PaneGone:
		head = fmt.Sprintf("the pane of seat %s/%s is gone.", t.ID, s)
	case taskdir.RunsOther:
		head = fmt.Sprintf("seat %s/%s no longer runs its harness: %s; %s.", t.ID, s, cmp.Or(other, taskdir.RunsOther), task.CommandRule)
	}
	stop := t.StopAgain(s)
	if stop != "" {
		next = fmt.Sprintf("Its stop did not finish: run %s again", stop)
	} else {
		next = w.e.RestartStep(t, s, next)
	}
	if err == nil && len(rd.Lines) > 0 {
		w.save(t, s, rd)
	} else {
		data, err := store.ReadNoFollow(w.seatDir(t, s).Screen(), 1<<20)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			w.log(fmt.Sprintf("read the saved screen of %s: %v; its exit notice shows no last screen", seatTag(t, s), err))
		}
		last = strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	}
	if code, ok := a.Attention(last, harness.Window{Exited: true}); ok {
		w.attention(t, s, st, code, last, why)
		return kept
	}
	if st.Attention != "" {
		st.ClearAttention()
		w.saveSeat(t, s, st)
	}
	if t.Layout.Roles[st.Role].Access == layout.AccessRead && w.lapsed(t, s, "exit") {
		return kept
	}
	text := head + task.Evidence(last) + "\n" + next
	if rd, open, _ := t.ReaderRound(s); open && stop == "" && t.Layout.Roles[st.Role].Access == layout.AccessRead {
		if due, err := t.RoundDue(); err == nil {
			text += fmt.Sprintf("; unless it is restarted, round %d counts it absent at %s", rd.N, due.UTC().Format(time.RFC3339))
		}
	}
	w.toLead(t, t.NoticeKey(task.NoticeExit, s, st.Gen), text)
	return kept
}

func (w *watcher) seenOf(t *task.Task, s string, gen int) *seen {
	k := seenKey(seatTag(t, s), gen)
	if w.seen[k] == nil {
		w.seen[k] = &seen{since: w.sys.now()}
	}
	return w.seen[k]
}

func (w *watcher) kept(t *task.Task, s string, a *harness.Adapter, sn *seen, rd pane.Screen) {
	if h := sha256.Sum256(fmt.Appendf(nil, "%d\n%s", rd.Visible, strings.Join(a.Loud(rd.Lines), "\n"))); h != sn.hash {
		sn.hash, sn.since = h, w.sys.now()
		w.save(t, s, rd)
	}
}

// save keeps a read of seat s's pane: its lines in last.txt, and its screen, which the exit of
// a pane that is gone matches, in screen.txt.
func (w *watcher) save(t *task.Task, s string, rd pane.Screen) {
	w.taskDir(t.ID).WriteFile(w.seatDir(t, s).Last(), []byte(strings.Join(rd.Lines, "\n")+"\n"), 0o600)
	w.taskDir(t.ID).WriteFile(w.seatDir(t, s).Screen(), []byte(strings.Join(rd.Shown(), "\n")+"\n"), 0o600)
}

// attention is the attention-code path: the seat's attention is set and the lead gets the
// evidence; munsu never restarts it. exited is why a seat that matched at exit stopped, "" for
// a live one. It reports whether seat.yaml recorded the code.
func (w *watcher) attention(t *task.Task, s string, st *taskdir.Seat, code string, screen []string, exited string) bool {
	st.SetAttention(code, w.sys.now(), screenHash(screen))
	recorded := w.saveSeat(t, s, st)
	tag := seatTag(t, s)
	head, restart := fmt.Sprintf("seat %s is blocked: %s shows %s.", tag, st.Harness, code), "munsu restart "+tag
	switch exited {
	case "":
	case taskdir.PaneGone:
		head = fmt.Sprintf("the pane of seat %s is gone; %s last showed %s.", tag, st.Harness, code)
	case taskdir.RunsOther:
		head = fmt.Sprintf("seat %s no longer runs %s, which last showed %s.", tag, st.Harness, code)
	default:
		head = fmt.Sprintf("seat %s exited while %s showed %s.", tag, st.Harness, code)
	}
	fresh := harness.Fresh(code)
	if fresh {
		restart += " --fresh"
	}
	next := "Jump to it with munsu attach " + tag + ", then run " + restart + "."
	// A waiting doorbell rings once the flag clears; a hold keeps it out while the Human types.
	answer := "Hold it with munsu hold " + tag + ", answer it in its pane: munsu attach " + tag + ", then munsu hold --off " + tag
	relaunch := harness.Relaunch(code, st.Harness)
	if relaunch != "" {
		relaunch = fmt.Sprintf("Its pane cannot answer %s. %s, run %s", code, relaunch, restart)
		if recorded {
			relaunch += ", which clears its flag"
		}
		if len(t.Layout.Roles[st.Role].Harness) > 1 {
			relaunch += "; or switch it now to another harness of its role with " + restart + " --harness H"
		}
	}
	switch {
	case exited != "":
		next = w.e.RestartStep(t, s, "Run "+restart) + "."
	case relaunch != "":
		next = relaunch + "."
	case !fresh && recorded:
		next = answer + ". munsu clears its flag and tells you once the seat goes on; run " + restart + " only if it exits or you want it relaunched."
	case !fresh:
		next = answer + "; run " + restart + " only if it exits or you want it relaunched."
	}
	if !recorded && exited == "" {
		next = "munsu could not record " + code + " (see the watcher log). " + next
	}
	read := t.Layout.Roles[st.Role].Access == layout.AccessRead
	if read {
		next = s + " is now absent, and absence is final."
	}
	if read && code == harness.TrustGate {
		next += " " + w.trustStep(t, s, st)
	}
	// A recorded live code's key is its incident. One seat.yaml cannot record is retried each
	// poll, so it is told once per generation and code. A generation exits once, so a restarted
	// watcher that handles the exit again links the same key.
	k := t.NoticeKey(task.NoticeAttention, s, st.Gen, st.AttentionAt.UnixNano())
	switch {
	case exited != "":
		k = t.NoticeKey(task.NoticeAttentionExited, s, st.Gen)
	case !recorded:
		k = t.NoticeKey(task.NoticeAttentionUnrecorded, s, st.Gen, code)
	}
	w.toLead(t, k, head+task.Evidence(screen)+"\n"+next)
	if read {
		w.absent(t, s, "attention_required "+code)
	}
	return recorded
}

func (w *watcher) answered(t *task.Task, s string, st *taskdir.Seat) {
	code, at := st.Attention, st.AttentionAt
	st.ClearAttention()
	if !w.saveSeat(t, s, st) {
		return
	}
	w.toLead(t, t.NoticeKey(task.NoticeAnswered, s, st.Gen, at.UnixNano()), fmt.Sprintf("seat %s/%s went on past %s; munsu cleared its flag.", t.ID, s, code))
}

// trustStep is the Human's way past reader s's trust gate. A git-worktree reader shares the
// primary's repo root, so trusting the primary once covers every later reader of it. A clone is
// its own root, so its role must move to git-worktree, which only a task started after the
// layout edit picks up, since a task keeps the layout it started with. A council has no round
// to review again, so it is stopped and started again.
func (w *watcher) trustStep(t *task.Task, s string, st *taskdir.Seat) string {
	primary := w.e.Config.Projects[t.Project].Path
	trust := fmt.Sprintf("run %s once in %s and accept", st.Harness, primary)
	rerun := "munsu review " + t.ID
	if t.Layout.Council {
		rerun = "end this council with munsu stop " + t.ID + " and start it again with " + t.CouncilRerun()
	}
	if !st.Caps().Fetch {
		return fmt.Sprintf("To pass the trust gate, %s, then %s.", trust, rerun)
	}
	step := fmt.Sprintf("%s runs in a clone, its own repo root, so trusting %s does not cover it: give role %s worktree: git-worktree with munsu layout edit %s --file PATH, PATH holding the whole new layout, or with --editor, %s", s, primary, st.Role, t.Layout.Name, trust)
	if t.Layout.Council {
		return step + ", then " + rerun + "."
	}
	return fmt.Sprintf("%s; the edit reaches tasks started after it, and task %s keeps the layout it started with.", step, t.ID)
}

func screenHash(screen []string) string {
	h := sha256.Sum256([]byte(strings.Join(screen, "\n")))
	return hex.EncodeToString(h[:])
}

// acked reports an ack written since the seat's process started, so an earlier
// generation's acks never close this one's window.
func (w *watcher) acked(t *task.Task, s string, since time.Time) bool {
	ents, err := os.ReadDir(w.seatDir(t, s).Ack())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.once(t.ID, key{"ack", seatTag(t, s)}, fmt.Sprintf("read the acks of %s: %v; no ack closes its window", seatTag(t, s), err))
	}
	for _, d := range ents {
		if fi, err := d.Info(); err == nil && !fi.ModTime().Before(since) {
			return true
		}
	}
	return false
}

func (w *watcher) saveSeat(t *task.Task, s string, st *taskdir.Seat) bool {
	if err := w.taskDir(t.ID).WriteYAML(w.seatDir(t, s).SeatYAML(), st); err != nil {
		w.log(err.Error())
		return false
	}
	return true
}

// tick runs a live task's tick hooks as a job, none while the last one still runs; they fail
// open and are never replayed.
func (w *watcher) tick(t *task.Task) {
	if len(t.Plugins) == 0 {
		return
	}
	ctx, plugins, c := w.ctx, w.e.Plugins, plugin.Call{Hook: hook.Tick, Event: hook.Tick.Event(t.UUID, fmt.Sprint(w.sys.now().Unix())), Project: t.Project, Context: t.TickContext(w.e)}
	w.job(t.UUID, key{"tick", t.UUID}, func() {
		var rs []plugin.Result
		w.off(func() { rs = plugins.Run(ctx, t.Plugins, c) })
		w.locked(ctx, t, func(t *task.Task) { w.ticked(t, rs) })
	})
}

// The caller holds the flock.
func (w *watcher) ticked(t *task.Task, rs []plugin.Result) {
	for _, r := range rs {
		if r.Failed != nil {
			w.log(r.Failed.Error())
		}
		if r.Status != "" {
			p := w.taskDir(t.ID).Status(r.Plugin)
			w.taskDir(t.ID).Mkdir(filepath.Dir(p))
			w.taskDir(t.ID).WriteFile(p, []byte(r.Status+"\n"), 0o600)
		}
		w.pluginNotices(t, r.Notices)
	}
}

func (w *watcher) pluginNotices(t *task.Task, ns []plugin.Notice) {
	for _, n := range t.Route(w.e, ns) {
		if n.Refused != "" {
			w.refuse(t, n, false)
		} else {
			w.post(box{n.To, n.Seat}, n.Key, n.Text)
		}
	}
}

type bell struct {
	mail       []string // the unacked mail it rings for
	rings, gen int
	ended      bool // the lead was told which mail the ended seat never read
	steer      bool // its first ring passes the busy hold
	next       time.Time
	waits      map[string]*waiting // each unacked mail's wait
	rang       time.Time           // the seat's last ring
	told       time.Time           // the start of the busy spell the lead was told of
}

type waiting struct {
	seen time.Time
	rung int
}

// wait is when the oldest waiting mail came, the rings it got, and the busy spell's start: the
// later of that and the seat's last ring. A ring rings for all waiting mail, so the oldest got
// most.
func (bl *bell) wait() (since time.Time, rung int, start time.Time) {
	for _, m := range bl.waits {
		if since.IsZero() || m.seen.Before(since) {
			since = m.seen
		}
		rung = max(rung, m.rung)
	}
	if bl.rang.After(since) {
		return since, rung, bl.rang
	}
	return since, rung, since
}

type ringState int

const (
	wait ringState = iota
	rang
	busy
	typed // someone typed in its pane: the host held the ring
	dead
)

func (w *watcher) doorbells(t *task.Task, ps *pass) {
	var boxes []box
	if t.Parent == "" {
		boxes = append(boxes, box{t, taskdir.Lead})
	}
	// A headless seat reads no mail: it runs one turn with no pane to ring.
	for _, s := range w.seatNames(ps, t.ID) {
		if !t.Headless(s) {
			boxes = append(boxes, box{t, s})
		}
	}
	for _, b := range boxes {
		switch {
		case w.busy[key{"ring", b.addr()}]:
		case len(w.unacked(b)) == 0:
			delete(w.bells, b.addr())
		default:
			w.job(hostJob(t.Host), key{"ring", b.addr()}, func() { w.doorbell(b) })
		}
	}
}

// unacked is b.t.UnackedMail of b's seat, read again only once its inbox or ack dir changes.
func (w *watcher) unacked(b box) []string {
	mail, err := w.memo.unacked(b.t, b.seat, w.seatDir(b.t, b.seat))
	w.inboxErr(b, err)
	return mail
}

// inboxErr logs once that b's inbox cannot be read, err, until a read of it succeeds; its mail
// may be more than the watcher rings for.
func (w *watcher) inboxErr(b box, err error) {
	k := key{"inbox", b.addr()}
	if err == nil {
		delete(w.logged, k)
		return
	}
	w.once(b.t.ID, k, fmt.Sprintf("the inbox of %s cannot be read, so it may hold more mail than is rung for: %v", b.addr(), err))
}

// doorbell walks the doorbell ladder of inbox b, its host calls off mu; a step whose task
// stopped or was replaced while a host call ran acts on nothing.
// A held seat's live pane is never rung, and its ladder starts over when the hold
// ends, when new mail lands, and when the seat runs again under a new generation. A seat that
// ends with unacked mail tells the lead which mail it never read.
func (w *watcher) doorbell(b box) {
	t := b.t
	mail, err := b.t.UnackedMail(b.seat)
	w.inboxErr(b, err)
	bl := w.bells[b.addr()]
	if len(mail) == 0 || w.held(b) || !w.same(t) {
		delete(w.bells, b.addr())
		return
	}
	st, _, _ := w.seatDir(b.t, b.seat).ReadSeat()
	// New mail starts the ladder over, also when an ack since the last pass kept the count.
	// It steers for steer mail new to it, or for a steer the ladder it replaces neither rang
	// nor escalated, while that mail is unacked. While the ladder it replaces still rings, the
	// waits carry over; the rings start over, as the new mail has not been rung. New mail after
	// a stopped ladder begins a new wait, as munsu stopped waiting to ring the seat.
	if bl == nil || st.Gen != bl.gen {
		bl = &bell{gen: st.Gen, steer: b.t.Steered(b.seat, mail), waits: map[string]*waiting{}}
		w.bells[b.addr()] = bl
	} else if fresh := slices.DeleteFunc(slices.Clone(mail), func(m string) bool { return slices.Contains(bl.mail, m) }); len(fresh) > 0 {
		if bl.steer && bl.rings == 0 {
			fresh = mail
		}
		if bl.rings > rings {
			bl = &bell{gen: st.Gen, waits: map[string]*waiting{}}
			w.bells[b.addr()] = bl
		}
		bl.rings, bl.ended, bl.next, bl.steer = 0, false, time.Time{}, b.t.Steered(b.seat, fresh)
	}
	for m := range bl.waits {
		if !slices.Contains(mail, m) {
			delete(bl.waits, m)
		}
	}
	for _, m := range mail {
		if bl.waits[m] == nil {
			bl.waits[m] = &waiting{seen: w.sys.now()}
		}
	}
	bl.mail = mail
	if why := ended(b, st); why != "" {
		if !bl.ended {
			w.undelivered(b, why, false, task.NoticeUndeliveredEnded)
			bl.ended = true
		}
		return
	}
	if w.sys.now().Before(bl.next) || bl.rings > rings {
		return
	}
	if bl.rings == rings {
		_, _, _, s := w.alive(b)
		if !w.same(t) {
			return
		}
		step, revives := w.e.DeadStep(b.t, b.seat)
		again := "; "
		switch {
		case revives:
			step = w.e.RestartStep(b.t, b.seat, "if it is hung, restart it with munsu restart "+b.addr()) + ": a new generation, resuming its session unless --fresh, that keeps its unread mail and is rung for it once it runs"
			again = ", so do not send them again; "
		case b.t.NewRound(b.seat):
			again = "; its mail is not carried to a new round, so send it again to the new round's reader; "
		}
		w.undelivered(b, "rung "+ringCount+" without an ack; munsu keeps them queued and rings the seat again only once new mail comes, a hold on it ends or the watcher restarts"+again+step, s == proc.Alive, task.NoticeUndelivered)
		bl.rings++
		return
	}
	rs := w.ring(b, bl.rings == 0 && bl.steer)
	if !w.same(t) {
		return
	}
	switch rs {
	case rang:
		bl.rings++
		bl.next = w.sys.now().Add(reRing)
		bl.rang = w.sys.now()
		for _, m := range bl.waits {
			m.rung++
		}
	case dead:
		if b.seat != taskdir.Lead {
			why, ok := w.gone(b, st.Gen)
			if !ok {
				return
			}
			w.undelivered(b, why+"; "+w.waits(b), false, task.NoticeUndelivered)
		}
		bl.rings = rings + 1
	case busy, typed:
		// A ring ends the busy spell, and so does an ack of every mail that came before the rest if
		// the rest came after the last ring; the spell is next read when the re-ring is due, reRing
		// after a ring.
		if since, rung, start := bl.wait(); start.After(bl.told) && w.sys.now().Sub(start) >= t.Layout.Watch.SilentAfter {
			why := "it stayed busy"
			if rs == typed {
				why = "someone is typing in its pane"
			}
			waited := w.sys.now().Sub(since).Round(time.Second).String()
			if rung == 0 {
				why += ", and munsu has waited to ring it for " + waited
			} else {
				times := "once"
				if rung > 1 {
					times = fmt.Sprintf("%d times", rung)
				}
				why += "; it was rung " + times + " without an ack, and its oldest mail has waited " + waited
			}
			w.undelivered(b, why+"; munsu keeps them queued and rings the seat once it is free, so do not send them again", true, task.NoticeUndeliveredHeld)
			bl.told = start
		}
		fallthrough
	default:
		bl.next = w.sys.now().Add(panePoll)
	}
}

func ended(b box, st *taskdir.Seat) string {
	if round, ok := b.t.EndedRound(b.seat); ok {
		return fmt.Sprintf("it belongs to ended round %d, which never runs again; its mail is not carried to a new round, so send it again to the new round's reader", round)
	}
	if st.Retired {
		return "it is retired"
	}
	return ""
}

// gone is why seat b's process is gone: as its exit notice said, or, before its exit is
// handled, as its pane reads, off mu; that first read decides for the generation, so the exit
// notice gives the same reason. It is false, deciding nothing, while another holds b's task
// flock, for a task stopped or replaced, and for a seat retired or run again since the caller
// read it, as a stop that killed its pane retires it.
func (w *watcher) gone(b box, gen int) (string, bool) {
	kept, readable := w.exitWhy(b.t, b.seat, gen)
	if kept != "" {
		return kept, true
	}
	_, id, _ := w.seatDir(b.t, b.seat).ReadSeat()
	host, err := w.e.Host(b.t.Host)
	why, stale, probe := "", true, w.sys.probe
	w.off(func() {
		if err == nil {
			_, err = host.Read(pane.SeatAddr(b.addr()), id, 1)
		}
		why = whyFrom(err, id, probe)
	})
	ok := w.try(b.t, func(t *task.Task) {
		if st, _, _ := w.seatDir(t, b.seat).ReadSeat(); !st.Retired && st.Gen == gen {
			stale = false
			if readable {
				w.keep(t, b.seat, gen, why)
			}
		}
	})
	return why, ok && !stale
}

// exitWhy is the reason kept for seat s of t in generation gen, "" before one. A reason that
// cannot be read is logged once and gives "" with readable false: what it holds is unknown, so
// the caller keeps no other over it.
func (w *watcher) exitWhy(t *task.Task, s string, gen int) (why string, readable bool) {
	why, err := w.memo.exitWhy(t.SeatDir(s), gen)
	if err != nil {
		w.once(t.ID, key{"exitread", seatTag(t, s)}, fmt.Sprintf("read why %s/%s stopped: %v", t.ID, s, err))
	}
	return why, err == nil
}

// The caller holds the flock.
func (w *watcher) keep(t *task.Task, s string, gen int, why string) bool {
	if err := w.seatDir(t, s).KeepExit(gen, why); err != nil {
		w.once(t.ID, key{"exit", seatTag(t, s)}, fmt.Sprintf("record why %s/%s stopped: %v", t.ID, s, err))
		return false
	}
	return true
}

// exiting reports a seat process that is exiting, exited and not yet reaped, or reaped, while its
// pane still holds its pid, as tmux's does till it has read the pane's output to the end.
func exiting(host pane.Host, at pane.Addr, id proc.Ident, probe func(int) (proc.Ident, error)) bool {
	if id.PID == 0 {
		return false
	}
	if got, err := probe(id.PID); !errors.Is(err, proc.ErrNoProcess) && (err != nil || !got.DefunctOf(id)) {
		return false
	}
	pid, err := host.PanePID(at, id)
	return err == nil && pid == id.PID
}

func whyFrom(err error, id proc.Ident, probe func(int) (proc.Ident, error)) string {
	switch {
	case errors.Is(err, pane.ErrGone):
		return taskdir.PaneGone
	case proc.Replaced(id, probe) != "":
		return taskdir.RunsOther
	}
	return taskdir.ExitedOwn
}

func (w *watcher) waits(b box) string {
	step, revives := w.e.DeadStep(b.t, b.seat)
	if revives {
		return fmt.Sprintf("it waits in %s/ and is rung once the seat runs again: %s", w.seatDir(b.t, b.seat).Inbox(), step)
	}
	return fmt.Sprintf("it waits in %s/, and the seat does not come back, so you are told which of it was never read once the seat ends: %s", w.seatDir(b.t, b.seat).Inbox(), step)
}

// held reports a seat on hold whose pane is neither dead nor retired; those still escalate
// at once.
func (w *watcher) held(b box) bool {
	if _, err := os.Lstat(w.seatDir(b.t, b.seat).Hold()); err != nil {
		return false
	}
	_, st, _, s := w.alive(b)
	return !st.Retired && s != proc.Dead
}

// ring rings b's pane behind the ring guards, and, unless steer, only while its hook state
// is not busy, its host calls off mu. The lead's ladder is Notify; leadPanes rings its pane. A
// seat whose generation, process, hold or flag changed while its pane was read is not rung.
func (w *watcher) ring(b box, steer bool) ringState {
	t := b.t
	if b.seat == taskdir.Lead {
		if t.Lead.IsZero() {
			return wait
		}
		host, err := w.e.Host(t.Host)
		if err != nil {
			return wait
		}
		w.off(func() { err = host.Notify(t.Lead, "munsu: unread messages for task "+t.ID+"; run munsu inbox") })
		if err != nil {
			return dead
		}
		return rang
	}
	host, st, id, s := w.alive(b)
	switch {
	case s == proc.Dead:
		return dead
	case s == proc.Unknown:
		return wait
	}
	sn := w.seen[seenKey(b.addr(), st.Gen)]
	hs, stamp := w.hookState(t, b.seat, st.Gen, sn)
	// A busy seat that a guard holds still reads busy, so its hold escalates after silent_after.
	// A dialog waits on a person, so even a steer never types into it.
	hold := wait
	if hs.Busy == harness.Working {
		if !steer || hs.Input {
			return busy
		}
		hold = busy
	}
	a, err := harness.Load(st.Harness, w.e.Home.Harnesses())
	var rd pane.Screen
	var rerr error
	w.off(func() { rd, rerr = host.Read(pane.SeatAddr(b.addr()), id, 0) })
	screen := rd.Shown()
	if err != nil || rerr != nil || st.Attention != "" {
		return hold
	}
	if !(hs.Busy != harness.Unknown || a.Ready(screen) || sn != nil && sn.started) {
		return hold
	}
	if _, ok := a.Attention(screen, harness.Window{Ended: hs.Ended}); ok {
		return hold
	}
	if now, nid, err := w.seatDir(t, b.seat).ReadSeat(); err != nil || !sameRun(st.Gen, id, now.Gen, nid) || now.Retired || now.Attention != "" || exists(w.seatDir(t, b.seat).Hold()) {
		return hold
	}
	// A hook line written while the pane was read, as a dialog opening, is read on a later pass.
	if _, again := w.hookState(t, b.seat, st.Gen, sn); !again.Equal(stamp) {
		return hold
	}
	w.off(func() { err = host.Ring(pane.SeatAddr(b.addr()), id) })
	switch {
	case errors.Is(err, pane.ErrHeld):
		return typed
	case err != nil:
		return hold
	}
	return rang
}

type leadQuiet struct {
	hash  [sha256.Size]byte
	since time.Time
}

// quiet is how long a lead pane shows one proven screen before its ring.
const quiet = 10 * time.Second

// leadPanes queues a ring of each lead pane, none while its last one is queued or runs, behind
// the ring guards, for the mail no ring has claimed in the lead boxes of the live root tasks led
// from it. It claims that mail before the ring, so a crash loses a ring and never doubles one. A
// host that cannot ring its lead gives it Notify alone.
func (w *watcher) leadPanes(ts []*task.Task) {
	groups := map[[2]string][]*task.Task{}
	var keys [][2]string
	for _, t := range ts {
		if t.Parent != "" || t.Lead.IsZero() {
			continue
		}
		k := [2]string{t.Host, t.Lead.String()}
		if groups[k] == nil {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], t)
	}
	for _, k := range keys {
		g := groups[k]
		w.job(hostJob(k[0]), key{"lead", k[0] + " " + k[1]}, func() { w.leadRing(k, g) })
	}
	for k := range w.leads {
		if groups[k] == nil {
			delete(w.leads, k)
		}
	}
}

// leadRing is leadPanes for tasks g, led from pane k: one read, then, once one proven screen has
// shown for quiet, every task's claim, then one ring, each host call off mu. Anything unproven,
// or a task of g stopped or replaced while the pane was read, types nothing, is not logged, and
// starts the quiet time over.
func (w *watcher) leadRing(k [2]string, g []*task.Task) {
	t, now := g[0], w.sys.now()
	ring, l, mail, ok := w.leadRead(g)
	if !ok {
		delete(w.leads, k)
		return
	}
	h := sha256.Sum256([]byte(strings.Join(l.Lines, "\n")))
	if q, ok := w.leads[k]; !ok || q.hash != h {
		w.leads[k] = leadQuiet{h, now}
		return
	} else if now.Sub(q.since) < quiet {
		return
	}
	delete(w.leads, k)
	claimed := false
	for i, t := range g {
		c, err := t.ClaimLead(mail[i])
		if err != nil {
			w.once(t.ID, key{"lead claim", t.ID}, fmt.Sprintf("claim the lead's mail of task %s: %v", t.ID, err))
		}
		claimed = claimed || c
	}
	if !claimed {
		return
	}
	var err error
	w.off(func() { err = ring(t.Lead, l) })
	if err != nil && !errors.Is(err, pane.ErrHeld) {
		w.once(t.ID, key{"lead ring", t.ID}, fmt.Sprintf("ring the lead's pane of task %s: %v", t.ID, err))
	}
}

// leadRead reads the pane of tasks g with each task's unclaimed mail; ok only when some mail is
// unclaimed, the host can ring its lead, and its read holds nothing back: the lead waits for
// input and the adapter of the agent there proves the composer empty.
func (w *watcher) leadRead(g []*task.Task) (func(pane.Addr, pane.LeadScreen) error, pane.LeadScreen, [][]string, bool) {
	t := g[0]
	host, err := w.e.Host(t.Host)
	if err != nil {
		return nil, pane.LeadScreen{}, nil, false
	}
	c := host.Can()
	if c.LeadRead == nil || c.LeadRing == nil {
		return nil, pane.LeadScreen{}, nil, false
	}
	mail, unclaimed := make([][]string, len(g)), false
	for i, t := range g {
		mail[i], err = t.UnclaimedLead()
		w.inboxErr(box{t, taskdir.Lead}, err)
		unclaimed = unclaimed || len(mail[i]) > 0
	}
	if !unclaimed {
		return nil, pane.LeadScreen{}, nil, false
	}
	var l pane.LeadScreen
	w.off(func() { l, err = c.LeadRead(t.Lead) })
	if err != nil {
		w.once(t.ID, key{"lead read", t.ID}, fmt.Sprintf("read the lead's pane of task %s: %v", t.ID, err))
	}
	if err != nil || l.Held != "" || slices.ContainsFunc(g, func(t *task.Task) bool { return !w.same(t) }) {
		return nil, pane.LeadScreen{}, nil, false
	}
	return c.LeadRing, l, mail, true
}

func (w *watcher) alive(b box) (pane.Host, *taskdir.Seat, proc.Ident, proc.State) {
	st, id, err := w.seatDir(b.t, b.seat).ReadSeat()
	if err != nil || st.Retired {
		return nil, st, id, proc.Unknown
	}
	host, err := w.e.Host(b.t.Host)
	if err != nil {
		return nil, st, id, proc.Unknown
	}
	s := proc.Unknown
	w.off(func() { s = host.Alive(pane.SeatAddr(b.addr()), id) })
	return host, st, id, s
}

// undelivered escalates b's unacked mail to its task's lead, up the tree, never back to the
// same seat, naming that mail and its senders. The ladder's last word, kind NoticeUndelivered,
// goes at most once per seat per hour. NoticeUndeliveredEnded, for a seat that ended, names the
// mail as never read and where it is; it and NoticeUndeliveredHeld, for mail a busy or
// typed-in seat keeps waiting, go past the hour under their own key, and held starts no hour,
// so it never hides the ladder's later word on the same mail and generation.
func (w *watcher) undelivered(b box, why string, live bool, kind task.NoticeKind) {
	if last, ok := w.undel[b.addr()]; b.seat == taskdir.Lead || kind == task.NoticeUndelivered && ok && w.sys.now().Sub(last) < time.Hour {
		return
	}
	lb, err := w.leadBox(b.t)
	if err != nil || lb.addr() == b.addr() {
		return
	}
	if kind != task.NoticeUndeliveredHeld {
		w.undel[b.addr()] = w.sys.now()
	}
	mail, err := b.t.UnackedMail(b.seat)
	w.inboxErr(b, err)
	names := task.UnreadMail(w.seatDir(b.t, b.seat).Inbox(), mail)
	why = strings.TrimSuffix(why, ".")
	msg := fmt.Sprintf("messages to %s are undelivered: %s. Unread: %s.", b.addr(), why, names)
	if kind == task.NoticeUndeliveredEnded {
		msg = fmt.Sprintf("messages to %s are undelivered: %s. Never read, in %s/: %s.", b.addr(), why, w.seatDir(b.t, b.seat).Inbox(), names)
	}
	if live {
		msg += " Look with munsu ls " + b.addr()
	}
	// The key comes from the mail itself, so a restarted watcher links the same one and runs
	// no notice hook again; "held" adds its busy spell's start, so each spell gets its notice.
	st, _, _ := w.seatDir(b.t, b.seat).ReadSeat()
	sum := sha256.Sum256([]byte(strings.Join(mail, "\n")))
	rest := []any{st.Gen, hex.EncodeToString(sum[:6])}
	if kind == task.NoticeUndeliveredHeld {
		_, _, start := w.bells[b.addr()].wait()
		rest = append(rest, start.UnixNano())
	}
	w.notice(lb, b.t.NoticeKey(kind, b.seat, rest...), msg)
}
