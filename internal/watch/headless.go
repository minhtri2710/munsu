package watch

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// headlessCap is the most of a headless run's output the watcher reads.
const headlessCap = 8 << 20

// headless runs headless reader s of t's open round, once per generation: with no ident it
// starts the run, which a goroutine of its own reaps, and once the run's process is gone,
// whichever watcher started it, finish reads its output. A run that outlives the round's
// review_timeout is marked absent, and the tally then ends its group. The caller holds the flock.
func (w *watcher) headless(t *task.Task, s string) {
	if !t.Headless(s) {
		return
	}
	sd := w.seatDir(t, s)
	st, err := sd.Seat()
	if err != nil || st.Retired || t.ReaderFinal(s, st) {
		return
	}
	if why, _ := w.exitWhy(t, s, st.Gen); why != "" {
		w.lapsed(t, s, "exit")
		return
	}
	id, err := sd.ReadIdent()
	e := w.e
	switch {
	case errors.Is(err, fs.ErrNotExist) && w.ctx.Err() == nil:
		var wait func() error
		w.off(func() { wait, err = task.StartHeadless(e, t, s) })
		if err != nil {
			w.headlessEnd(t, s, st, "it did not start: "+err.Error(), nil)
			return
		}
		go wait()
	case err != nil:
		w.once(t.ID, key{"headless", seatTag(t, s)}, fmt.Sprintf("read the ident of headless seat %s: %v", seatTag(t, s), err))
	default:
		var state proc.State
		w.off(func() { state = t.SeatAlive(e, nil, s, id) })
		if state == proc.Dead {
			w.finish(t, s, st)
		} else {
			w.lapsed(t, s, "review_timeout")
		}
	}
}

// finish reads the ended run of headless seat s: its usage goes to seat.yaml and its reply to
// last.txt, and a munsu done the run made, else a verdict that opens its reply, is its hand-in.
// A run with neither ends as an exit.
func (w *watcher) finish(t *task.Task, s string, st *taskdir.Seat) {
	sd := w.seatDir(t, s)
	data, err := store.ReadNoFollow(sd.HeadlessOut(), headlessCap)
	a, aerr := harness.Load(st.Harness, w.e.Home.Harnesses())
	var res harness.Result
	switch {
	case err != nil:
	case aerr != nil:
		err = aerr
	case a.Headless == nil:
		err = fmt.Errorf("harness %s has no headless block", st.Harness)
	default:
		res, err = harness.ParseHeadless(a.Headless.Format, data)
	}
	if err == nil {
		if u := (taskdir.Usage{InputTokens: res.Usage.InputTokens, OutputTokens: res.Usage.OutputTokens, CostUSD: res.Usage.CostUSD}); st.Usage == nil || *st.Usage != u {
			st.Usage = &u
			w.saveSeat(t, s, st)
			w.taskDir(t.ID).WriteFile(sd.Last(), []byte(res.Text+"\n"), 0o600)
			w.event(t, taskdir.Event{Kind: taskdir.EventHeadlessCompleted, Seat: s,
				Detail: fmt.Sprintf("input_tokens=%d output_tokens=%d cost_usd=%g", u.InputTokens, u.OutputTokens, u.CostUSD)})
		}
		// The run's own munsu done comes first; a hand-in left pending, as one whose round
		// cannot be read, waits for a later pass.
		if w.handins(t, s); t.ReaderFinal(s, st) || w.pending(t, s) {
			return
		}
		if v, ok := opening(res.Text); ok {
			h := taskdir.Handin{Verdict: string(v), Body: capBody(res.Text)}
			if err = w.taskDir(t.ID).WriteYAML(filepath.Join(sd.Handin(), task.NewUUID()), h); err == nil {
				w.handins(t, s)
				return
			}
		}
	}
	why := "its reply opens with no verdict"
	if err != nil {
		why = "its output cannot be read: " + err.Error()
	}
	w.headlessEnd(t, s, st, why, strings.Split(strings.TrimRight(string(data), "\n"), "\n"))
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

// opening is the verdict text opens with, its first word past markdown marks and punctuation.
func opening(text string) (taskdir.Verdict, bool) {
	f := strings.Fields(strings.TrimLeft(text, "#*_` \t\n"))
	if len(f) == 0 {
		return "", false
	}
	v := taskdir.Verdict(strings.TrimRight(f[0], "*_`:.,;-"))
	return v, slices.Contains(taskdir.Verdicts, v)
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
