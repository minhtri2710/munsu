package watch

import (
	"fmt"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
)

// TestSeatPoll drives seen.poll through poll sequences as the pane pass carries out its steps,
// with no pane, file or clock.
func TestSeatPoll(t *testing.T) {
	t.Parallel()
	born := time.Unix(1_700_000_000, 0)
	input := harness.HookState{Busy: harness.Working, Input: true}
	busy := harness.HookState{Busy: harness.Working}
	done := harness.HookState{Busy: harness.Idle, Ended: true}
	dialog := screenRead{hash: "dialog"}
	empty := screenRead{empty: true, hash: "composer"}
	at := func(s int) time.Time { return born.Add(time.Duration(s) * time.Second) }
	type step struct {
		at     int // seconds past born
		hook   harness.HookState
		stamp  int // the hook state's mtime in seconds past born, -1 for none
		screen screenRead
		silent bool // a seat CanGoSilent allows
		want   string
		clear  bool // the flag was cleared outside a poll, as by munsu restart
	}
	for _, tc := range []struct {
		row   string
		steps []step
	}{
		{"dialog A cleared by the empty composer, then dialog B at a newer mtime", []step{
			{0, input, 0, dialog, false, "raise needs_input", false},
			{1, input, 0, empty, false, "", false},
			{11, input, 0, empty, false, "answered", false},
			{12, input, 0, empty, false, "", false}, // A's line, cleared past, raises nothing again
			{13, input, 13, dialog, false, "raise needs_input", false},
			{14, input, 13, empty, false, "", false}, // B starts its own clock, not A's
			{23, input, 13, empty, false, "", false},
			{24, input, 13, empty, false, "answered", false},
		}},
		{"a flag cleared outside a poll is not raised again by its input line", []step{
			{0, input, 0, dialog, false, "raise needs_input", false},
			{1, input, 0, dialog, false, "", true},
		}},
		{"an input line a marker's flag met is not raised again once answered", []step{
			{0, busy, 0, screenRead{open: harness.NeedsInput, shut: harness.NeedsInput, shows: true, hash: "dialog"}, false, "raise needs_input", false},
			{1, input, 1, empty, false, "", false},
			{11, input, 1, empty, false, "answered", false},
			{12, input, 1, dialog, false, "", false},
		}},
		{"dialog B's line under a still empty composer does not inherit A's clock", []step{
			{0, input, 0, dialog, false, "raise needs_input", false},
			{1, input, 0, empty, false, "", false},
			{5, input, 5, empty, false, "", false},
			{11, input, 5, empty, false, "", false},
			{15, input, 5, empty, false, "answered", false},
		}},
		{"a dialog showing again restarts its clock", []step{
			{0, input, 0, dialog, false, "raise needs_input", false},
			{1, input, 0, empty, false, "", false},
			{5, input, 0, screenRead{shows: true, hash: "dialog"}, false, "", false},
			{11, input, 0, empty, false, "", false},
			{21, input, 0, empty, false, "answered", false},
		}},
		{"an input line from before the watcher raises nothing", []step{
			{0, input, -5, dialog, false, "", false},
		}},
		{"silent is held once its input line is proved over", []step{
			{0, input, 0, dialog, true, "raise needs_input", false},
			{1, input, 0, empty, true, "", false},
			{11, input, 0, empty, true, "answered", false},
			{100, input, 0, empty, true, "", false},
		}},
		{"silent after silent_after once busy", []step{
			{0, busy, 0, dialog, true, "", false},
			{100, busy, 0, dialog, true, "silent", false},
		}},
		{"a turn end is weighed for a nudge once", []step{
			{0, done, 0, dialog, false, "nudge 0", false},
			{1, done, 0, dialog, false, "", false},
			{70, done, 70, dialog, false, "nudge 70", false},
		}},
	} {
		sn, fl := &seen{since: born}, flag{}
		var got []string
		for _, s := range tc.steps {
			if s.clear {
				fl = flag{}
			}
			var stamp time.Time
			if s.stamp >= 0 {
				stamp = at(s.stamp)
			}
			p := sn.poll(pollObs{
				hook: s.hook, stamp: stamp, screen: s.screen, flag: fl, born: born, silentAfter: time.Minute,
				acked: func(time.Time) bool { return false }, overdue: func() bool { return false }, canSilent: func() bool { return s.silent },
				wrote: func(time.Time) time.Time { return time.Time{} },
			}, at(s.at))
			g := ""
			switch {
			case p.raise != "":
				sn.raised(p, true)
				fl, g = flag{p.raise, at(s.at), s.screen.hash}, "raise "+p.raise
			case p.answered:
				fl, g = flag{}, "answered"
			case p.silent:
				g = "silent"
			case !p.nudge.IsZero():
				g = fmt.Sprintf("nudge %d", int(p.nudge.Sub(born)/time.Second))
			}
			got = append(got, g)
			if g != s.want {
				t.Fatalf("%s: at %ds got %q, want %q (steps so far %q)", tc.row, s.at, g, s.want, got)
			}
		}
	}
}

// TestSeatRing covers a ring's holds: a steer passes the busy hold but never an input line that
// still counts, and a hook line written while the pane was read holds it.
func TestSeatRing(t *testing.T) {
	t.Parallel()
	stamp := time.Unix(1_700_000_000, 0)
	input := harness.HookState{Busy: harness.Working, Input: true}
	for _, tc := range []struct {
		row   string
		over  time.Time // the input line its screen proved answered
		steer bool
		again time.Time // the hook state's mtime after the pane read
		want  ringState
		rings bool
	}{
		{"steer, input line counts", time.Time{}, true, stamp, busy, false},
		{"steer, input line proved over", stamp, true, stamp, wait, true},
		{"no steer, input line proved over", stamp, false, stamp, wait, true},
		{"input line proved over, a new line mid-ring", stamp, true, stamp.Add(time.Second), wait, false},
	} {
		sn := &seen{over: tc.over}
		hs := sn.hook(input, stamp)
		hold, stop := ringHold(hs, tc.steer)
		rings := !stop && ringRead{hook: hs, read: true, stamp: stamp, same: func() bool { return true }, again: func() time.Time { return tc.again }}.rings()
		if hold != tc.want || rings != tc.rings {
			t.Fatalf("%s: hold %v rings %v, want %v %v", tc.row, hold, rings, tc.want, tc.rings)
		}
	}
}

// TestNudgeFor covers the reminder cap, the gap between turn ends and a restarted watcher.
func TestNudgeFor(t *testing.T) {
	t.Parallel()
	end := time.Unix(1_700_000_000, 0)
	const pre = "nudge_t1_u_soldier-1_"
	sent := func(round int, d time.Duration) string {
		return fmt.Sprintf("%s%d_%d", pre, round, end.Add(d).UnixNano())
	}
	for _, tc := range []struct {
		row   string
		names []string
		late  time.Duration // how long after the turn end it is weighed
		still bool
		want  nudgeAct
		n     int
	}{
		{"none sent", []string{"mail_1"}, 0, true, nudgeRemind, 0},
		{"one sent a minute ago", []string{sent(1, -time.Minute)}, 0, true, nudgeRemind, 1},
		{"one sent under a minute ago", []string{sent(1, -30*time.Second)}, 0, true, nudgeLater, 1},
		{"the same turn end once the minute is over", []string{sent(1, -30*time.Second)}, 30 * time.Second, true, nudgeRemind, 1},
		{"the cap reached", []string{sent(1, -2*time.Minute), sent(1, -time.Second)}, 0, true, nudgeLead, 2},
		{"this turn end weighed already, as a restarted watcher finds", []string{sent(2, 0)}, 0, true, nudgeNone, 0},
		{"this turn end reminded of, the seat still", []string{sent(1, 0)}, time.Minute, true, nudgeIdle, 1},
		{"this turn end reminded of, the seat not still", []string{sent(1, 0)}, time.Minute, false, nudgeLater, 1},
		{"another round's reminders", []string{sent(2, -2*time.Minute), sent(2, -time.Second)}, 0, true, nudgeRemind, 0},
	} {
		act, n := nudgeFor(tc.names, pre, 1, end, end.Add(tc.late), tc.still)
		if act != tc.want || n != tc.n {
			t.Fatalf("%s: %v %d, want %v %d", tc.row, act, n, tc.want, tc.n)
		}
	}
}
