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
)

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
				if !w.busyWhile(pollKey(t, s), func() { w.poll(t, s, true) }) {
					w.owed[seatTag(t, s)] = true
				}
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
// an exit within 30s at once, and a full one of a seat a pane pass owes one, and of a seat whose
// needs_input flag its screen may clear, so the flag clears ScreenClear after its dialog leaves
// the screen.
func (w *watcher) young(t *task.Task, s string, ps *pass) {
	if t.Headless(s) {
		return
	}
	r, owed := w.readSeat(ps, t, s), w.owed[seatTag(t, s)]
	if errors.Is(r.err, fs.ErrNotExist) && r.st.Role != "" && !r.st.Retired && r.st.Launch != nil && r.st.Launch.Gen == r.st.Gen {
		w.job(hostJob(t.Host), pollKey(t, s), func() { w.poll(t, s, owed) })
		return
	}
	full := owed || harness.ClearsWithScreen(r.st.Attention) && r.st.AttentionHash != "" || r.err == nil && r.st.Attention == "" && w.inputDue(t, s, r.st.Gen)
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
	data, at, err := sd.BusyLine()
	// A line that may raise is read again each pass until a full poll covers it.
	if err == nil && sn.raises(harness.ParseHookState(data, gen), at, w.born) {
		return true
	}
	sn.peeked = fi.ModTime()
	return false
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

// hookState is seat s's hook state for generation gen as seen.hook weighs it, and the mtime of
// the line it was read from.
func (w *watcher) hookState(t *task.Task, s string, gen int, sn *seen) (harness.HookState, time.Time) {
	data, stamp, _ := w.seatDir(t, s).BusyLine()
	return sn.hook(harness.ParseHookState(data, gen), stamp), stamp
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
	if !w.try(k, func(t *task.Task) { kill = w.polled(t, s, full, r) }) && full {
		w.owed[tag] = true
	}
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
	if full {
		delete(w.owed, seatTag(t, s))
	}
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
			var kept bool
			kill, kept = w.exited(t, s, st, a, r)
			if kept {
				sn.gone = true
			}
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
	// The line and its time are of one file: a state read after a write since the flag is from
	// after the flag too.
	data, stamp, err := w.seatDir(t, s).BusyLine()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.once(t.ID, key{"busy", tag}, fmt.Sprintf("read the hook state of %s: %v; its screen alone tells its turns", tag, err))
	}
	hs := harness.ParseHookState(data, st.Gen)
	open, _ := a.Attention(screen, harness.Window{Ended: hs.Ended})
	shut, _ := a.Attention(screen, harness.Window{Hooked: true, Ended: hs.Ended})
	// An open window that is Ended lets every code's markers match.
	_, shows := a.Attention(screen, harness.Window{Ended: true})
	p := sn.poll(pollObs{
		hook:        hs,
		stamp:       stamp,
		screen:      screenRead{open: open, shut: shut, shows: shows, ready: a.Ready(screen), empty: a.EmptyComposer(screen), hash: screenHash(screen)},
		flag:        flag{st.Attention, st.AttentionAt, st.AttentionHash},
		start:       id.Start,
		born:        w.born,
		silentAfter: t.Layout.Watch.SilentAfter,
		noNudge:     t.Layout.Watch.NoNudge,
		acked:       func(since time.Time) bool { return w.acked(t, s, since) },
		overdue:     func() bool { return reader && w.overdue(t) },
		canSilent:   func() bool { return t.CanGoSilent(s, st, data) },
	}, w.sys.now())
	switch {
	case p.raise != "":
		sn.raised(p, w.attention(t, s, st, p.raise, screen, ""))
	case p.answered:
		w.answered(t, s, st)
	case p.absent:
		w.absent(t, s, "review_timeout")
	case p.failed:
		w.toLead(t, t.NoticeKey(task.NoticeFailed, s, st.Gen), fmt.Sprintf("seat %[1]s, generation %[2]d: its last turn ended on an API error, and munsu does nothing more. Look with munsu attach %[1]s, or relaunch it with munsu restart %[1]s.", tag, st.Gen)+task.Evidence(screen))
	case p.silent:
		w.toLead(t, t.NoticeKey(task.NoticeSilent, s, st.Gen, sn.since.Unix()), fmt.Sprintf("seat %s has been quiet since %s and is not idle; look with munsu attach %s", tag, sn.since.UTC().Format(time.RFC3339), tag))
	}
	if !p.nudge.IsZero() && w.nudge(t, s, st, sn, p.nudge) {
		sn.turn = time.Time{}
	}
	if p.stuck {
		w.toLead(t, t.NoticeKey(task.NoticeStuck, s, st.Gen), fmt.Sprintf("seat %[1]s, generation %[2]d: its start screen has not changed for over a minute and no hook state, ready marker or ack came; it may be a dialog munsu has no marker for, or a slow start. munsu presses nothing: look with munsu attach %[1]s.", tag, st.Gen))
	}
	return false
}

// nudge weighs seat s's turn end at end, which seen.poll passed on: while the seat owes its
// round's hand-in or verdict, it gets a reminder, or the lead a notice, as nudgeFor decides. It
// reports a turn end to weigh again: one it reminds of or nudgeFor puts off, one whose round file
// or inbox cannot be read, or one of a seat with a hold or unacked mail, or with an ack after it
// while its screen changed within nudgeGap, as codex, which writes only done, is then in its next
// turn. The reminders in its inbox, keyed by the turn end, are the record, so a watcher restart
// sends none again. Its doorbell rings behind the same guards as any mail, so it never types into
// a pane someone types in.
func (w *watcher) nudge(t *task.Task, s string, st *taskdir.Seat, sn *seen, end time.Time) (later bool) {
	round, what, err := w.owes(t, s, st)
	if err != nil {
		w.unread(t, err)
		return true
	}
	if what == "" {
		return false
	}
	// An ack of end's own mtime came before it: the seat reads its mail, then ends its turn.
	now := w.sys.now()
	quiet := now.Sub(sn.since) >= nudgeGap
	if exists(w.seatDir(t, s).Hold()) || len(w.unacked(box{t, s})) > 0 || !quiet && w.acked(t, s, end.Add(1)) {
		return true
	}
	tag := seatTag(t, s)
	ents, err := os.ReadDir(w.seatDir(t, s).Inbox())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.once(t.ID, key{"nudge", tag}, fmt.Sprintf("read the inbox of %s: %v; it gets no reminder until it can be read", tag, err))
		return true
	}
	names := make([]string, len(ents))
	for i, d := range ents {
		names[i] = d.Name()
	}
	act, sent := nudgeFor(names, t.NoticeKey(task.NoticeNudge, s).String()+"_", round, end, now, quiet && !w.acked(t, s, now.Add(1-nudgeGap)))
	switch act {
	case nudgeIdle:
		w.toLead(t, t.NoticeKey(task.NoticeNudge, s, round, "lead"), fmt.Sprintf("seat %s still owes %s for round %d after %s and has sat idle since; it may be waiting on an answer. Look with munsu attach %s.", tag, what, round, task.Count(sent, "reminder"), tag))
	case nudgeLead:
		w.toLead(t, t.NoticeKey(task.NoticeNudge, s, round, "lead"), fmt.Sprintf("seat %s ended its turn again without %s for round %d, after %d reminders; munsu sends it no more. Look with munsu attach %s.", tag, what, round, nudgeCap, tag))
	case nudgeRemind:
		step := "once your work is committed, run munsu done -m SUMMARY in your shell; writing it in your reply hands in nothing"
		if what == "a verdict" {
			step = "run munsu done PASS|FAIL|BLOCKED -m REASONS in your shell; writing it in your reply records nothing"
		}
		w.notice(box{t, s}, t.NoticeKey(task.NoticeNudge, s, round, end.UnixNano()), fmt.Sprintf("your turn ended, and task %s still has no %s from you for round %d: %s. If you are waiting on an answer, go on waiting. (reminder %d of %d)", t.ID, strings.TrimPrefix(what, "a "), round, step, sent+1, nudgeCap))
	}
	return act == nudgeLater || act == nudgeRemind
}

// owes reports the round seat s, read as st, owes what for: a hand-in writer, the round its next
// hand-in opens, while none is pending, reviewed or passed; a reader, its open round's verdict.
// what is "" for a seat that owes nothing; err is why the round files cannot be read.
func (w *watcher) owes(t *task.Task, s string, st *taskdir.Seat) (round int, what string, err error) {
	r := t.Layout.Roles[st.Role]
	// A seat a stop left alive owes nothing to a task the lead is ending.
	if w.pending(t, s) || t.StopAgain(s) != "" {
		return 0, "", nil
	}
	if r.Access == layout.AccessRead {
		rd, open, err := t.ReaderRound(s)
		if err != nil || !open || exists(w.seatDir(t, s).Verdict()) {
			return 0, "", err
		}
		return rd.N, "a verdict", nil
	}
	if !r.HandIn || r.Access != layout.AccessWrite {
		return 0, "", nil
	}
	rs, err := t.Dir().Rounds()
	if n := len(rs); err != nil || n > 0 && rs[n-1].Outcome != taskdir.RoundFail {
		return 0, "", err
	}
	if sha, err := t.Unreviewed(); err != nil || sha != "" {
		return 0, "", err
	}
	return len(rs) + 1, "a hand-in", nil
}

// lapsed marks seat s absent for why when the open round has passed review_timeout, whatever its
// pane: alive, dead or never started. absent ignores a seat that is not a reader of the open
// round, or that has a verdict.
func (w *watcher) lapsed(t *task.Task, s, why string) bool {
	if !w.overdue(t) {
		return false
	}
	w.absent(t, s, why)
	return true
}

// overdue reports t's open round past review_timeout; a round file that cannot be read, or that
// is owed the machine's sleep, is not. The caller holds the flock.
func (w *watcher) overdue(t *task.Task) bool {
	if !w.payRound(t) {
		return false
	}
	due, err := t.RoundDue()
	return err == nil && !w.sys.now().Before(due)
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
func (w *watcher) exited(t *task.Task, s string, st *taskdir.Seat, a *harness.Adapter, r *paneRead) (kill, kept bool) {
	why, ok := w.exitWhy(t, s, st.Gen)
	kept = ok
	rd, err, other := r.rd, r.err, r.other
	last := rd.Shown()
	if why == "" {
		why = r.why
		kept = kept && w.keep(t, s, st.Gen, why)
	}
	kill = kept && why != taskdir.RunsOther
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
		last = w.savedScreen(t, s, "exit")
	}
	if code, ok := a.Attention(last, harness.Window{Exited: true}); ok {
		w.attention(t, s, st, code, last, why)
		return kill, kept
	}
	if st.Attention != "" {
		st.ClearAttention()
		w.saveSeat(t, s, st)
	}
	if t.Layout.Roles[st.Role].Access == layout.AccessRead && w.lapsed(t, s, "exit") {
		return kill, kept
	}
	text := head + task.Evidence(last) + "\n" + next
	if rd, open, _ := t.ReaderRound(s); open && stop == "" && t.Layout.Roles[st.Role].Access == layout.AccessRead {
		if due, err := t.RoundDue(); err == nil {
			text += fmt.Sprintf("; unless it is restarted, round %d counts it absent at %s", rd.N, due.UTC().Format(time.RFC3339))
		}
	}
	w.toLead(t, t.NoticeKey(task.NoticeExit, s, st.Gen), text)
	return kill, kept
}

func (w *watcher) seenOf(t *task.Task, s string, gen int) *seen {
	k := seenKey(seatTag(t, s), gen)
	if w.seen[k] == nil {
		w.seen[k] = &seen{since: w.sys.now()}
	}
	return w.seen[k]
}

func (w *watcher) kept(t *task.Task, s string, a *harness.Adapter, sn *seen, rd pane.Screen) {
	if sn.show(sha256.Sum256(fmt.Appendf(nil, "%d\n%s", rd.Visible, strings.Join(a.Loud(rd.Lines), "\n"))), w.sys.now()) {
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
	w.tellFlag(t, s, st, code, screen, exited, recorded)
	return recorded
}

// savedScreen is the screen last saved of seat s, for its notice of kind what; one that cannot be
// read is logged and shows nothing.
func (w *watcher) savedScreen(t *task.Task, s, what string) []string {
	data, err := store.ReadNoFollow(w.seatDir(t, s).Screen(), 1<<20)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.log(fmt.Sprintf("read the saved screen of %s: %v; its %s notice shows no last screen", seatTag(t, s), err, what))
	}
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

// tellFlag is attention once seat.yaml recorded the code, or could not. Told again, as by
// leftovers, it posts nothing new.
func (w *watcher) tellFlag(t *task.Task, s string, st *taskdir.Seat, code string, screen []string, exited string, recorded bool) {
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
	delete(w.seatSnap, seatTag(t, s))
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
	typed  // someone typed in its pane: the host held the ring
	dialog // an attention code shows on its idle screen
	unsure // its host cannot tell whether it runs
	unread
	unrung
	unloaded
	dead
)

// holds is, for each state a lasting hold of a seat's rings is told in, why no ring goes and
// when one will. A seat never seen ready has none: NoticeStuck tells it.
var holds = map[ringState][2]string{
	busy:     {"it stayed busy", "it is free"},
	typed:    {"someone is typing in its pane", "it is free"},
	dialog:   {"its screen looks like a dialog, where munsu types nothing", "it no longer does"},
	unsure:   {"munsu cannot tell whether it still runs", "it can"},
	unread:   {"munsu cannot read its pane", "it can"},
	unrung:   {"its host fails the ring", "one goes through"},
	unloaded: {"its harness file does not load", "it does"},
}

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
		if w.undelivered(b, "rung "+ringCount+" without an ack; munsu keeps them queued and rings the seat again only once new mail comes, a hold on it ends or the watcher restarts"+again+step, s == proc.Alive, task.NoticeUndelivered) {
			bl.rings++
		} else {
			bl.next = w.undel[b.addr()].Add(time.Hour)
		}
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
			if !w.undelivered(b, why+"; "+w.waits(b), false, task.NoticeUndelivered) {
				bl.next = w.undel[b.addr()].Add(time.Hour)
				return
			}
		}
		bl.rings = rings + 1
	default:
		// A ring ends the busy spell, and so does an ack of every mail that came before the rest if
		// the rest came after the last ring; the spell is next read when the re-ring is due, reRing
		// after a ring.
		h, held := holds[rs]
		if since, rung, start := bl.wait(); held && start.After(bl.told) && w.sys.now().Sub(start) >= t.Layout.Watch.SilentAfter {
			why, until := h[0], h[1]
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
			w.undelivered(b, why+"; munsu keeps them queued and rings the seat once "+until+", so do not send them again", true, task.NoticeUndeliveredHeld)
			bl.told = start
		}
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
		if t.Lead.IsZero() || t.Lead.Chat() != "" {
			// munsu serve, which runs a chat's agent, wakes it.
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
		return unsure
	}
	sn := w.seen[seenKey(b.addr(), st.Gen)]
	hs, stamp := w.hookState(t, b.seat, st.Gen, sn)
	// A busy seat that a guard holds still reads busy, so its hold escalates after silent_after.
	hold, stop := ringHold(hs, steer)
	if stop {
		return hold
	}
	a, err := harness.Load(st.Harness, w.e.Home.Harnesses())
	var rd pane.Screen
	var rerr error
	w.off(func() { rd, rerr = host.Read(pane.SeatAddr(b.addr()), id, 0) })
	r := ringRead{hook: hs, started: sn != nil && sn.started, read: err == nil && rerr == nil && st.Attention == "", stamp: stamp}
	if r.read {
		screen := rd.Shown()
		r.ready = a.Ready(screen)
		_, r.shows = a.Attention(screen, harness.Window{Ended: hs.Ended})
	}
	r.same = func() bool {
		now, nid, err := w.seatDir(t, b.seat).ReadSeat()
		return err == nil && sameRun(st.Gen, id, now.Gen, nid) && !now.Retired && now.Attention == "" && !exists(w.seatDir(t, b.seat).Hold())
	}
	r.again = func() time.Time {
		_, again := w.hookState(t, b.seat, st.Gen, sn)
		return again
	}
	if !r.rings() {
		switch {
		case hold != wait || st.Attention != "":
		case err != nil:
			return unloaded
		case rerr != nil:
			return unread
		case r.shows:
			return dialog
		}
		return hold
	}
	w.off(func() { err = host.Ring(pane.SeatAddr(b.addr()), id) })
	switch {
	case errors.Is(err, pane.ErrHeld):
		return typed
	case err != nil && hold == wait:
		return unrung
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

// leadMail is what one lead pane is rung for: the live root tasks led from it, and the formula runs
// that owe it a ring.
type leadMail struct {
	lead  pane.Addr
	tasks []*task.Task
	runs  []task.RunRing
	mail  [][]string // each task's unclaimed mail
}

// of names g in a log line, and id the task its line is forgotten with, "" for none.
func (g *leadMail) of() (id, of string) {
	if len(g.tasks) > 0 {
		return g.tasks[0].ID, "task " + g.tasks[0].ID
	}
	return "", "formula run " + g.runs[0].ID
}

// leadPanes queues a ring of each lead pane, none while its last one is queued or runs, behind
// the ring guards, for the mail no ring has claimed in the lead boxes of the live root tasks led
// from it and of the formula runs. It claims that mail before the ring, so a crash loses a ring and
// never doubles one. A host that cannot ring its lead gives it Notify alone. A lead that is a chat
// has no pane: munsu serve, the one owner of its process, wakes it for the same claims.
func (w *watcher) leadPanes(ts []*task.Task) {
	groups := map[[2]string]*leadMail{}
	var keys [][2]string
	group := func(host string, lead pane.Addr) *leadMail {
		k := [2]string{host, lead.String()}
		if groups[k] == nil {
			keys, groups[k] = append(keys, k), &leadMail{lead: lead}
		}
		return groups[k]
	}
	for _, t := range ts {
		if t.Parent != "" || t.Lead.IsZero() || t.Lead.Chat() != "" {
			continue
		}
		g := group(t.Host, t.Lead)
		g.tasks = append(g.tasks, t)
	}
	rings, err := task.RunRings(w.e)
	if err != nil {
		w.once("", key{"run rings", err.Error()}, err.Error())
	}
	for _, r := range rings {
		if r.Lead.Chat() != "" {
			continue
		}
		g := group(r.Host, r.Lead)
		g.runs = append(g.runs, r)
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

// leadRing is leadPanes for g, led from pane k: one read, then, once one proven screen has
// shown for quiet, every task's and run's claim, then one ring, each host call off mu. Anything
// unproven, or a task of g stopped or replaced while the pane was read, types nothing, is not
// logged, and starts the quiet time over.
func (w *watcher) leadRing(k [2]string, g *leadMail) {
	host, err := w.e.Host(k[0])
	if err != nil {
		return
	}
	if c := host.Can(); c.LeadRead == nil || c.LeadRing == nil {
		// A task's mail has its own Notify.
		if g.tasks = nil; w.leadClaim(g) {
			w.off(func() {
				err = host.Notify(g.lead, "munsu: unread messages for formula run "+g.runs[0].ID+"; run munsu inbox")
			})
			w.leadRang(g, err)
		}
		return
	}
	now := w.sys.now()
	ring, l, ok := w.leadRead(host.Can(), g)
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
	if !w.leadClaim(g) {
		return
	}
	w.off(func() { err = ring(g.lead, l) })
	if errors.Is(err, pane.ErrHeld) {
		// A run's last message has none after it to ring again.
		err = nil
		for _, r := range g.runs {
			err = cmp.Or(err, r.Unclaim(w.e))
		}
	}
	w.leadRang(g, err)
}

// leadClaim claims the mail of g, and reports whether it claimed any.
func (w *watcher) leadClaim(g *leadMail) (claimed bool) {
	for i, t := range g.tasks {
		c, err := t.ClaimLead(g.mail[i])
		if err != nil {
			w.once(t.ID, key{"lead claim", t.ID}, fmt.Sprintf("claim the lead's mail of task %s: %v", t.ID, err))
		}
		claimed = claimed || c
	}
	for _, r := range g.runs {
		err := r.Claim(w.e)
		if err != nil {
			w.once("", key{"lead claim", r.ID}, fmt.Sprintf("claim the lead's mail of formula run %s: %v", r.ID, err))
		}
		claimed = claimed || err == nil
	}
	return claimed
}

func (w *watcher) leadRang(g *leadMail, err error) {
	if id, of := g.of(); err != nil {
		w.once(id, key{"lead ring", of}, fmt.Sprintf("ring the lead's pane of %s: %v", of, err))
	}
}

// leadRead reads the pane of g, and each of its tasks' unclaimed mail; ok only when some mail is
// unclaimed and its read holds nothing back: the lead waits for input and the adapter of the agent
// there proves the composer empty.
func (w *watcher) leadRead(c pane.Caps, g *leadMail) (func(pane.Addr, pane.LeadScreen) error, pane.LeadScreen, bool) {
	unclaimed := len(g.runs) > 0
	g.mail = make([][]string, len(g.tasks))
	var err error
	for i, t := range g.tasks {
		g.mail[i], err = t.UnclaimedLead()
		w.inboxErr(box{t, taskdir.Lead}, err)
		unclaimed = unclaimed || len(g.mail[i]) > 0
	}
	if !unclaimed {
		return nil, pane.LeadScreen{}, false
	}
	var l pane.LeadScreen
	w.off(func() { l, err = c.LeadRead(g.lead) })
	if id, of := g.of(); err != nil {
		w.once(id, key{"lead read", of}, fmt.Sprintf("read the lead's pane of %s: %v", of, err))
	}
	if err != nil || l.Held != "" || slices.ContainsFunc(g.tasks, func(t *task.Task) bool { return !w.same(t) }) {
		return nil, pane.LeadScreen{}, false
	}
	return c.LeadRing, l, true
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
// goes at most once per seat per hour: one the hour holds back reports false, and is due
// again at the hour's end. NoticeUndeliveredEnded, for a seat that ended, names the
// mail as never read and where it is; it and NoticeUndeliveredHeld, for mail a seat
// no ring reaches keeps waiting, go past the hour under their own key, and held starts no hour,
// so it never hides the ladder's later word on the same mail and generation.
func (w *watcher) undelivered(b box, why string, live bool, kind task.NoticeKind) bool {
	if b.seat == taskdir.Lead {
		return true
	}
	if last, ok := w.undel[b.addr()]; kind == task.NoticeUndelivered && ok && w.sys.now().Sub(last) < time.Hour {
		return false
	}
	lb, err := w.leadBox(b.t)
	if err != nil || lb.addr() == b.addr() {
		return true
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
	return true
}
