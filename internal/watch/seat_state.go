package watch

import (
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
)

// The seat state machine: what one generation of a seat's pane has shown, and the pure steps
// that weigh a poll's or a ring's reads against it. The pane pass reads the host, the files and
// the clock, and carries out what a step returns.

const (
	// stuckAfter is three times the slowest start in the Human-run proof logs (claude, about 19 s).
	stuckAfter = 60 * time.Second
	// nudgeCap is the reminders a seat gets per round; nudgeGap is how long after the turn end one
	// names the next may come.
	nudgeCap = 2
	nudgeGap = time.Minute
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
	// the mtime of the last turn end nudge decided on, zero while it is to be weighed again.
	input, over, peeked, turn time.Time
	// wrote is the last file write the seat's tree proved, and quiet the since of the still screen
	// for which it proved none, so a tree is looked at once for each time silent is due.
	wrote, quiet time.Time
}

// show keeps h, the hash of a read's loud lines, and reports whether the screen changed.
func (sn *seen) show(h [32]byte, now time.Time) bool {
	if h == sn.hash {
		return false
	}
	sn.hash, sn.since = h, now
	return true
}

// raises reports an input hook line hs of mtime stamp that may raise needs_input: one no flag
// covered yet, written since the watcher started at born. claude writes nothing when a person
// denies a permission, so a line from before is stale as often as not; a dialog it left showing
// is still flagged by the screen's markers.
func (sn *seen) raises(hs harness.HookState, stamp, born time.Time) bool {
	return hs.Input && !stamp.IsZero() && !stamp.Equal(sn.input) && !stamp.Before(born)
}

// hook is hook state hs of mtime stamp as a ring weighs it: an input line whose dialog sn proved
// gone (seen.over) reads as idle, since it waits on no one. sn may be nil.
func (sn *seen) hook(hs harness.HookState, stamp time.Time) harness.HookState {
	if hs.Input && !stamp.IsZero() && sn != nil && stamp.Equal(sn.over) {
		hs.Busy = harness.Idle
	}
	return hs
}

// screenRead is what a full poll's screen shows, as the seat's adapter reads it.
type screenRead struct {
	open  string // the code its markers match while the attention window is open, "" for none
	shut  string // the code they match once it closed
	shows bool   // some code's markers show, as an Ended window lets every code match
	ready bool   // a ready marker shows
	empty bool   // the adapter proves its composer empty
	hash  string // screenHash of it
}

// flag is a seat's recorded attention: its code, "" for none, when it was set and the hash of
// the screen it was set on.
type flag struct {
	code string
	at   time.Time
	hash string
}

// pollObs is what a full poll of a live seat read: its hook state and that state's mtime, zero
// when there is none, its screen and flag, and the task's facts about it. The funcs read the
// seat's or task's files, so poll asks them only when their answer counts: acked, an ack written
// since a time; overdue, a reader whose open round has passed review_timeout; canSilent,
// task.CanGoSilent; wrote, when a file of the seat's own tree was last written after a time, zero
// for not proven.
type pollObs struct {
	hook        harness.HookState
	stamp       time.Time
	screen      screenRead
	flag        flag
	start       time.Time // the seat process's start
	born        time.Time // the watcher's start
	silentAfter time.Duration
	noNudge     bool
	acked       func(since time.Time) bool
	overdue     func() bool
	canSilent   func() bool
	wrote       func(after time.Time) time.Time
}

// pollStep is what a poll does: at most one of raise, answered, absent, failed and silent, then
// a nudge at a turn end and the stuck notice. hooked and input are what raised needs.
type pollStep struct {
	raise                         string // the code to flag
	answered                      bool   // the flag cleared: the seat went on past it
	absent, failed, silent, stuck bool
	nudge                         time.Time // the turn end to weigh a reminder for
	hooked                        bool      // the window was closed before this poll
	input                         time.Time // the input line a recorded raise covers
}

// poll weighs a full poll's read o, at now, and moves sn on.
func (sn *seen) poll(o pollObs, now time.Time) pollStep {
	hs, f := o.hook, o.flag
	in := hs.Input && !o.stamp.IsZero()
	sn.started = sn.started || hs.Busy != harness.Unknown || hs.Ended || o.screen.ready
	// The poll that closes the window still matches its own screen.
	p := pollStep{hooked: sn.closed}
	if in {
		p.input = o.stamp
	}
	if !sn.closed && (sn.started || o.acked(o.start)) {
		sn.closed = true
	}
	code := o.screen.open
	if p.hooked {
		code = o.screen.shut
	}
	// A dialog the harness reported, input, is needs_input when no code shows on the screen; the
	// screen's markers and the hook raise it through the one attention path below.
	if in && f.code != "" {
		sn.input = o.stamp
	} else if code == "" && sn.raises(hs, o.stamp, o.born) {
		code = harness.NeedsInput
	}
	ok, shows := code != "", o.screen.shows
	// claude writes nothing when a person denies a permission, and a dialog no marker matches
	// changes the screen as it redraws, so while the hook state is input only the empty composer
	// proves its dialog gone, flagged or not, even on the screen the flag was set on, as a dialog
	// denied before the first read leaves. Each input line, another dialog, starts it again.
	clears := harness.ClearsWithScreen(f.code) && f.hash != "" && f.hash != o.screen.hash
	var of time.Time
	if in {
		clears = (f.code == "" || harness.ClearsWithScreen(f.code)) && o.screen.empty
		of = o.stamp
	}
	if shows || !clears || !of.Equal(sn.awayOf) {
		sn.away = time.Time{}
	}
	if !shows && clears && sn.away.IsZero() {
		sn.away, sn.awayOf = now, of
	}
	gone := !sn.away.IsZero() && now.Sub(sn.away) >= harness.ScreenClear
	if gone && in {
		sn.over = o.stamp
	}
	if f.code != "" {
		// A later input line is another dialog, not progress past this one, nor is an ack before it.
		since := f.at
		if in && o.stamp.After(since) {
			since = o.stamp
		}
		fresh := o.stamp.After(f.at) && hs.Busy != harness.Unknown && !hs.Input || o.acked(since)
		switch {
		case ok && code != f.code:
			// A code seat.yaml did not record is matched again in the same window next poll.
			p.raise = code
		case !shows && (fresh || gone):
			p.answered = true
		}
		return p
	}
	switch {
	case ok:
		p.raise = code
	case o.overdue():
		p.absent = true
	case hs.Failed:
		p.failed = true
	case o.canSilent() && !(in && o.stamp.Equal(sn.over)) && now.Sub(sn.since) >= o.silentAfter && now.Sub(sn.wrote) >= o.silentAfter:
		if !sn.quiet.Equal(sn.since) {
			if at := o.wrote(now.Add(-o.silentAfter)); !at.IsZero() {
				sn.wrote = at
				break
			}
			sn.quiet = sn.since
		}
		p.silent = true
	}
	if !ok && hs.Ended && !hs.Failed && !o.stamp.IsZero() && !o.noNudge && !o.stamp.Equal(sn.turn) {
		sn.turn, p.nudge = o.stamp, o.stamp
	}
	// The key tells it once per generation, for any access, apart from silent's case above.
	p.stuck = !ok && !sn.closed && now.Sub(sn.since) >= stuckAfter
	return p
}

// raised moves sn on once p's raise is done: a code seat.yaml recorded covers p's input line;
// one it did not leaves the window as it was, so the code matches again in it next poll.
func (sn *seen) raised(p pollStep, recorded bool) {
	switch {
	case !recorded:
		sn.closed = p.hooked
	case !p.input.IsZero():
		sn.input = p.input
	}
}

type nudgeAct int

const (
	nudgeNone  nudgeAct = iota
	nudgeLater          // weigh the same turn end again on the next full poll
	nudgeRemind
	nudgeLead
	nudgeIdle // the lead's notice of a seat that made no turn end since its last reminder
)

// nudgeFor weighs, at now, a turn end at end of a seat that owes round its hand-in or verdict,
// given the names in its inbox, its reminders among them named pre, then the round, then the turn
// end's UnixNano. A turn end another round's reminder names was weighed, as a restarted watcher
// finds after a round failed meanwhile. One this round's names waits until the seat is still, its
// screen and acks nudgeGap old, and then goes to the lead; sent counts this round's. A reminder
// comes nudgeGap past the turn end the last one names, up to nudgeCap a round, and a turn end
// sooner than that waits for it, as an idle seat makes no other; the lead's notice follows the
// first turn end past the cap, as the gap spaces only reminders.
func nudgeFor(names []string, pre string, round int, end, now time.Time, still bool) (nudgeAct, int) {
	sent, last, named := 0, time.Time{}, false
	for _, n := range names {
		rn, ns, _ := strings.Cut(strings.TrimPrefix(n, pre), "_")
		at, err := strconv.ParseInt(ns, 10, 64)
		if !strings.HasPrefix(n, pre) || err != nil {
			continue
		}
		if rn == strconv.Itoa(round) {
			sent, last = sent+1, time.Unix(0, max(at, last.UnixNano()))
			named = named || at == end.UnixNano()
		} else if at == end.UnixNano() {
			return nudgeNone, 0
		}
	}
	switch {
	case named && still:
		return nudgeIdle, sent
	case named:
		return nudgeLater, sent
	case sent >= nudgeCap:
		return nudgeLead, sent
	case sent > 0 && now.Sub(last) < nudgeGap:
		return nudgeLater, sent
	}
	return nudgeRemind, sent
}

// ringHold is how a ring of a seat with hook state hs starts: a busy seat holds it at once, as
// busy, unless steer, which passes the busy hold but never types into a dialog; then the ring
// goes on and any later guard holds it as hold.
func ringHold(hs harness.HookState, steer bool) (hold ringState, stop bool) {
	if hs.Busy != harness.Working {
		return wait, false
	}
	return busy, !steer || hs.Input
}

// ringRead is what a ring read of a seat's pane and files found past ringHold. same and again
// read the seat's files after its pane's read, so rings asks them only when their answer counts:
// same, the same run, not retired, unflagged and unheld; again, the hook state's mtime then,
// stamp being it before.
type ringRead struct {
	hook    harness.HookState // as seen.hook weighs it
	started bool              // a poll saw a hook state or ready marker
	read    bool              // its adapter loaded, its pane read and its seat had no flag
	ready   bool              // a ready marker shows
	shows   bool              // an attention code shows
	stamp   time.Time
	same    func() bool
	again   func() time.Time
}

// rings reports a seat the read proves ready for a ring, started and showing no code, that did
// not change while its pane was read. A hook line written meanwhile, as a dialog opening, is
// read on a later pass.
func (r ringRead) rings() bool {
	return r.read && (r.hook.Busy != harness.Unknown || r.ready || r.started) && !r.shows && r.same() && r.again().Equal(r.stamp)
}
