package watch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// gitWait bounds a tally's read of the passed branch, as callWait bounds a host call: a git that
// hangs would hold up its task's jobs.
const gitWait = 10 * time.Second

// tipWait bounds a hand-in's local fetch and tip read; one not done within it keeps the
// hand-in pending, logged.
const tipWait = time.Minute

// mark records a reader's verdict line, "<verdict> <request id>" or "ABSENT <why>", in the
// open round. A line for an ended round, for one its verdicts already decide, whose outcome line
// tally's job has yet to write, or after the reader's first line, is late and ignored. A line
// whose write fails, or whose round or verdicts cannot be read, is logged once and returns "", so
// the caller leaves it to a later pass.
func (w *watcher) mark(t *task.Task, s string, m taskdir.Mark) string {
	rd, open, err := t.ReaderRound(s)
	if err != nil {
		w.unread(t, err)
		return ""
	}
	if !open || exists(w.seatDir(t, s).Verdict()) {
		return "late"
	}
	if out, ok := w.outcome(t, rd); !ok {
		return ""
	} else if out != taskdir.RoundOpen {
		return "late"
	}
	if err := w.seatDir(t, s).WriteMark(m); err != nil {
		w.once(t.ID, key{"verdict", seatTag(t, s) + " " + m.String()}, err.Error())
		return ""
	}
	w.tally(t, rd)
	return "ok"
}

func (w *watcher) absent(t *task.Task, s, why string) {
	w.mark(t, s, taskdir.Absent(why))
}

// unread logs once that t's round file or a verdict of its round cannot be read, so the pass
// skips what needs it until a later pass reads it.
func (w *watcher) unread(t *task.Task, err error) {
	w.once(t.ID, key{"rounds", t.ID}, fmt.Sprintf("task %s: %v; its rounds wait for a pass that reads them", t.ID, err))
}

// outcome is the outcome the verdicts of round rd decide (task.Decide), taskdir.RoundOpen while
// a reader has none. ok is false, logged, while a verdict cannot be read.
func (w *watcher) outcome(t *task.Task, rd taskdir.Round) (out taskdir.Outcome, ok bool) {
	out, _, err := t.Decide(rd, false)
	if err != nil {
		w.unread(t, err)
		return "", false
	}
	return out, true
}

// votes is the verdicts of the readers of round n and how many are in; ok is false, logged, while
// one cannot be read.
func (w *watcher) votes(t *task.Task, n int) (in int, verdicts []taskdir.Mark, ok bool) {
	_, _, in, verdicts, err := t.Votes(t.Readers(n))
	if err != nil {
		w.unread(t, err)
	}
	return in, verdicts, err == nil
}

// tally queues end, the job of task t that ends the open round rd, once its verdicts decide it;
// each pass calls it, so a job that ended without the outcome line is queued again. The caller
// holds the flock.
func (w *watcher) tally(t *task.Task, rd taskdir.Round) {
	if out, ok := w.outcome(t, rd); ok && out != taskdir.RoundOpen {
		w.job(t.UUID, key{"tally", fmt.Sprintf("%s %d", t.UUID, rd.N)}, func() { w.end(t, rd) })
	}
}

// end ends round rd of task k on the outcome its verdicts decide, which mark then keeps. Off mu
// and without the flock it reads the screens of the readers whose verdict has a text and, for a
// PASS, the passed branch. Then, under the flock and while rd is still the open round, it writes
// the outcome line, the commit point, once, and posts the notices. Last it kills the readers off
// mu and without the flock: a reader's name holds its round, which no later round reuses, and a
// poll leaves a reader of an ended round alone; a reader is killed only while tasks/<id> still
// holds k. A job the signal skips, or that ends without the outcome line, has written nothing,
// and a later pass, the next watcher's included, tallies the round again. A round that a hand-in
// or munsu review superseded meanwhile on that same outcome, which OpenRound wrote, only gets its
// notices, as OpenRound killed its readers; one superseded before the next watcher ran gets them
// from that watcher (silenced).
func (w *watcher) end(k *task.Task, rd taskdir.Round) {
	ctx := w.ctx
	t, ok := w.live(k)
	if !ok {
		return
	}
	readers := t.Readers(rd.N)
	_, verdicts, vok := w.votes(t, rd.N)
	out, ook := w.outcome(t, rd)
	if !vok || !ook {
		return
	}
	looks, reads := make([]func() *paneRead, len(readers)), make([]*paneRead, len(readers))
	for i, m := range verdicts {
		if m.Rest != "" && m.Verdict != taskdir.VerdictAbsent {
			looks[i] = w.glance(t, readers[i])
		}
	}
	hs, proj := t.HandinSeat(), w.e.Config.Projects[t.Project]
	b, g, ref := t.Branch(hs), w.e.Git(proj.Path, proj.CacheEnv), out == taskdir.RoundPass && hs != ""
	var tip string
	var cut error
	w.off(func() {
		for i, look := range looks {
			if look != nil {
				reads[i] = look()
			}
		}
		if ref {
			// The branch as the primary holds it, which a push from there pushes; no fetch runs
			// on the pass, and a ref that cannot be read, in gitWait too, keeps the integrate
			// step of a branch still at the sha. A job running at the signal still reads it.
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.sys.gitWait)
			defer cancel()
			var err error
			if tip, err = g.Run(rctx, "rev-parse", "--verify", "refs/heads/"+b); err != nil {
				tip, cut = "", rctx.Err()
			}
		}
	})
	if cut != nil {
		w.once(t.ID, key{"rev-parse", fmt.Sprintf("%s %d", t.ID, rd.N)}, fmt.Sprintf("task %s round %d: git rev-parse refs/heads/%s in %s: %v, so the notice keeps the integrate step of %s", t.ID, rd.N, b, proj.Path, cut, rd.Sha))
	}
	written := false
	w.locked(ctx, t, func(t *task.Task) {
		rs, err := t.Dir().Rounds()
		switch {
		case err != nil:
			w.unread(t, err)
		case len(rs) == rd.N && rs[rd.N-1].Outcome == taskdir.RoundOpen:
			written = w.ended(t, rd, out, reads, tip)
		case len(rs) > rd.N && rs[rd.N-1].Outcome == out:
			w.tell(t, rd, out, reads, tip)
		}
	})
	host, err := w.e.PaneHost(t, t.InPane(readers...))
	if !written || err != nil {
		return
	}
	e := w.e
	for i, s := range readers {
		if !w.same(t) {
			return
		}
		// A headless reader that handed in is left to end its turn, so the file pass collects
		// its run; it lingers no longer than review_timeout.
		if v := verdicts[i].Verdict; v != "" && v != taskdir.VerdictAbsent && t.Headless(s) {
			continue
		}
		w.off(func() { err = t.Kill(e, host, s) })
		if err != nil {
			w.log(err.Error())
		}
	}
}

// silenced posts the notices of a decided round of t that a restart silenced: its tally job, which
// the signal skipped, never ran before munsu review superseded it, on the outcome its verdicts
// decided. From the newest ended round back, it stops at the first whose notice is in its lead's
// inbox, or whose verdicts decided its outcome, which it tells; one superseded undecided has no
// notice, and the walk goes on past it. So a start reads one round per task, and more only after
// rounds superseded undecided. No one read the branch since a PASS (tipUnknown). The caller holds
// the flock.
func (w *watcher) silenced(t *task.Task) {
	rs, err := t.Dir().Rounds()
	if err != nil {
		w.unread(t, err)
		return
	}
	lb, err := w.leadBox(t)
	if err != nil {
		return
	}
	council, _, _, _, _ := t.CouncilNotice(w.e)
	for _, rd := range slices.Backward(rs) {
		if rd.Outcome == taskdir.RoundOpen {
			continue
		}
		k := council
		if !t.Layout.Council {
			k = t.OutcomeKey(rd.N, rd.Outcome)
		}
		if exists(filepath.Join(w.seatDir(lb.t, lb.seat).Inbox(), k.String())) {
			return
		}
		switch out, ok := w.outcome(t, rd); {
		case !ok:
			return
		case out == rd.Outcome:
			w.tell(t, rd, rd.Outcome, make([]*paneRead, len(t.Readers(rd.N))), tipUnknown)
			return
		}
	}
}

// tipUnknown is the tip of a PASS's branch that no one read since the PASS.
const tipUnknown = "unknown"

// The caller holds the flock.
func (w *watcher) ended(t *task.Task, rd taskdir.Round, out taskdir.Outcome, reads []*paneRead, tip string) bool {
	// tell reads the verdicts again; one it cannot read leaves the outcome line unwritten.
	if _, _, ok := w.votes(t, rd.N); !ok {
		return false
	}
	if err := w.taskDir(t.ID).AppendRounds(taskdir.Round{N: rd.N, Sha: rd.Sha, Outcome: out}); err != nil {
		w.once(t.ID, key{"tally", fmt.Sprintf("%s %d", t.ID, rd.N)}, fmt.Sprintf("task %s round %d: %v", t.ID, rd.N, err))
		return false
	}
	w.event(t, taskdir.Event{Kind: taskdir.EventRoundClosed, Round: rd.N, Detail: string(out)})
	w.tell(t, rd, out, reads, tip)
	return true
}

// passSteps is a PASS notice's integrate step and the tail of its stop step for branch b at rd:
// direct when the hand-in seat works in the primary, else pinned when the notice pushes the
// passed sha.
func passSteps(t *task.Task, rd taskdir.Round, b, primary string, direct, pinned bool) (integrate, stop string) {
	pushSha := fmt.Sprintf("push %s, not the branch (git push origin %s:refs/heads/%s)", rd.Sha, rd.Sha, b)
	switch {
	case direct:
		// The seat keeps working on the branch after the notice, so even an unmoved branch may
		// carry commits no round passed by the time the lead pushes.
		if !pinned {
			integrate = fmt.Sprintf("On %s in primary %s: ", b, primary)
		} else {
			integrate = fmt.Sprintf("From primary %s: ", primary)
		}
		integrate += fmt.Sprintf("%s; munsu never pushes.", pushSha)
	case pinned:
		integrate = fmt.Sprintf("From primary %s: merge %s into %s (merge commit, no squash/rebase) or %s; munsu never pushes.", primary, rd.Sha, t.BaseBranch, pushSha)
		stop = fmt.Sprintf(" (pull %s in primary first; unpassed commits on %s need --discard or a passing round)", t.BaseBranch, b)
	default:
		integrate = fmt.Sprintf("From primary %s: merge/push %s into %s (merge commit, no squash/rebase); munsu never pushes.", primary, b, t.BaseBranch)
		stop = fmt.Sprintf(" (pull %s in primary first)", t.BaseBranch)
	}
	return integrate, stop
}

// tell posts the notices of round rd's outcome out: the lead gets decide or stalled, the hand-in
// seat too on FAIL, and on a child's PASS the root task's lead too; a council's lead gets council
// instead. Their keys hold the round, so a second tell posts nothing. reads are the readers'
// screens, and tip the hand-in branch as a PASS found it in the primary, "" when unread, which
// reads as unmoved; with tipUnknown the notice pushes the passed sha, as for a moved branch, and
// names no tip. A verdict it cannot read, logged, posts nothing. The caller holds the flock.
func (w *watcher) tell(t *task.Task, rd taskdir.Round, out taskdir.Outcome, reads []*paneRead, tip string) {
	readers := t.Readers(rd.N)
	in, verdicts, ok := w.votes(t, rd.N)
	if !ok {
		return
	}
	reasons, screens := w.reasons(t, readers, verdicts, reads)
	hs := t.HandinSeat()
	head := fmt.Sprintf("task %s round %d on %s: %s.", t.ID, rd.N, rd.Sha, out)
	msg, passed := head, ""
	if out == taskdir.RoundPass && hs != "" {
		b, moved := t.Branch(hs), tip != "" && tip != rd.Sha && tip != tipUnknown
		passed = fmt.Sprintf("Branch %s at %s passed.", b, rd.Sha)
		if moved {
			passed = fmt.Sprintf("Branch %s passed at %s but is now at %s, not the passed sha.", b, rd.Sha, tip)
		}
		msg += " " + passed + "\n"
	}
	if run, step, ok := strings.Cut(t.Workflow, "/"); ok && out == taskdir.RoundPass && hs != "" {
		msg += fmt.Sprintf("munsu merges it into the branch of run %s once every gate of step %s passes, then stops the task: do neither yourself. See munsu formula status %s.", run, step, run)
	} else if out == taskdir.RoundPass && hs != "" {
		b, primary, moved := t.Branch(hs), w.e.Config.Projects[t.Project].Path, tip != "" && tip != rd.Sha && tip != tipUnknown
		pinned := moved || tip == tipUnknown
		st, _, _ := w.seatDir(t, hs).ReadSeat()
		integrate, stop := passSteps(t, rd, b, primary, st.Caps().InPrimary, pinned)
		if t.Parent == "" && rd.Sha != t.BaseSha && slices.Contains(t.Plugins, "github-delivery") &&
			slices.Contains(w.e.Plugins.ActiveForHook(t.Project, hook.Delivery), "github-delivery") {
			msg += fmt.Sprintf("The GitHub delivery plugin opens a PR for the reviewed commit. See its PR and CI status with munsu ls %s; review and merge it yourself.", t.ID)
		} else {
			msg += integrate
		}
		if moved {
			msg += fmt.Sprintf(" To have a round pass the new head instead, run munsu review %s.", t.ID)
		}
		msg += fmt.Sprintf(" After merge: munsu stop %s", t.ID) + stop
		msg += "."
	}
	if out == taskdir.RoundStalled && t.Layout.Council {
		msg += " To run it again, run " + t.CouncilRerun() + "."
	} else if out == taskdir.RoundStalled {
		msg += fmt.Sprintf(" Open a new round with munsu review %s, or stop the task with munsu stop %s.", t.ID, t.ID)
	}
	msg += "\n\n" + strings.Join(reasons, "\n\n")
	rest := strings.TrimPrefix(msg, head)
	if r, ok := strings.CutPrefix(rest, " "); ok {
		rest = "\n" + r
	}
	leadHead, next := head, fmt.Sprintf(" Wait: munsu inbox %s --wait.", t.ID)
	if out == taskdir.RoundFail && hs != "" && t.Headless(hs) {
		// A headless writer reads its inbox only when a run starts, which only a restart does.
		leadHead += " " + hs + " (headless) has reasons in inbox."
		next = fmt.Sprintf(" Restart: munsu restart %s/%s.", t.ID, hs)
	} else if out == taskdir.RoundFail && hs != "" {
		leadHead += " " + hs + " got reasons."
	}
	tallied := tallyLine(t.Layout.Council, readers, in, verdicts)
	body := "\n" + tallied + rest + w.remembers(t, readers, verdicts)
	if req := w.opened(t, hs, rd.Sha); req != "" {
		body += w.remember(t, hs, req)
	}
	body += screens
	k, tail := t.OutcomeKey(rd.N, out), ""
	if t.Layout.Council {
		k, _, _, _, _ = t.CouncilNotice(w.e)
		tail = concluded(t)
	}
	if lb, err := w.leadBox(t); err == nil && lb.seat != taskdir.Lead {
		w.notice(lb, k, capNotice(t, seatOutcome(lb, t, out, passed, leadHead+"\n"+tallied, reasons)+screens, tail))
		if out == taskdir.RoundPass && hs != "" {
			if root, err := t.Root(w.e); err != nil {
				w.once(t.ID, key{"notice", k.String()}, fmt.Sprintf("notice %s: no root lead gets it: %v", k, err))
			} else {
				w.notice(box{root, taskdir.Lead}, k, capNotice(t, head+" Its lead "+t.Parent+" got this result too."+body, ""))
			}
		}
	} else {
		if out == taskdir.RoundFail && hs != "" {
			// Only the lead dismisses, so a seat that leads a child task gets no such step.
			if err := t.RoundsUp(); err != nil {
				leadHead += " " + err.Error() + "."
			}
			leadHead += next + fmt.Sprintf(" Dismiss: munsu dismiss %s/<reader> --sha %s -m REASON.", t.ID, rd.Sha)
		}
		w.toLead(t, k, capNotice(t, leadHead+body, tail))
	}
	if out == taskdir.RoundFail && hs != "" {
		w.notice(box{t, hs}, t.OutcomeKey(rd.N, out), msg+screens)
	}
}

// seatOutcome is a round's outcome as the seat that leads a child task gets it: no integrate
// step and no ## Remember, only steps the seat's role can run. The root
// task's lead gets a PASS in its own form and integrates it. passed is the PASS's branch line.
func seatOutcome(lb box, t *task.Task, out taskdir.Outcome, passed, head string, reasons []string) string {
	role, _ := lb.t.Layout.SeatRole(lb.seat)
	r, up := lb.t.Layout.Roles[role], lb.t.Layout.Up(lb.seat)
	msg := head
	switch {
	case out == taskdir.RoundPass && t.HandinSeat() != "":
		msg += fmt.Sprintf("\n%s The root task's lead integrates it, and munsu sent it this result; %s.", passed, task.Step(up, "report to %s"))
	case out == taskdir.RoundStalled && t.Layout.Council && r.CanStart:
		msg += "\nTo run it again, run " + t.CouncilRerun() + "."
	case out == taskdir.RoundStalled && t.Layout.Council:
		msg += "\nTo run it again, " + task.Step(up, "ask %s") + "."
	case out == taskdir.RoundStalled && slices.Contains(r.CanManage, layout.VerbReview):
		msg += fmt.Sprintf("\nOpen a new round with munsu review %s, or %s.", t.ID, task.Step(up, "ask %s to stop the task"))
	case out == taskdir.RoundStalled:
		msg += "\n" + task.Step(up, "Ask %s to open a new round or stop the task") + "."
	}
	return msg + "\n\n" + strings.Join(reasons, "\n\n")
}

// opened is the hand-in seat's request whose answered hand-in opened a round on sha, or "" when
// none did, as for a round munsu review opened. A dir of answered hand-ins that cannot be read is
// logged once and gives "".
func (w *watcher) opened(t *task.Task, s, sha string) string {
	dir := w.seatDir(t, s).AnsweredHandin()
	ents, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.once(t.ID, key{"opened", seatTag(t, s)}, fmt.Sprintf("read the answered hand-ins of %s/%s: %v; the round's notice leaves out its ## %s", t.ID, s, err, task.RememberSection))
	}
	for _, d := range ents {
		var h taskdir.Answer
		if store.ReadYAML(filepath.Join(dir, d.Name()), 1<<20, &h) == nil && h.Sha == sha && h.Result == "ok" {
			return d.Name()
		}
	}
	return ""
}

func concluded(t *task.Task) string {
	return fmt.Sprintf("\n\nThe council has concluded; munsu stops %s once this notice is read.", t.ID)
}

// retire stops a council once its council notice is acked, as its task's job, so its stop
// hooks and kills hold up no pass. A refused stop is logged once and tried again on a later
// pass.
func (w *watcher) retire(t *task.Task) {
	if !t.Layout.Council {
		return
	}
	w.job(t.UUID, key{"retire", t.UUID}, func() {
		ctx, e := w.ctx, w.e
		var r task.StopResult
		var err error
		w.off(func() { r, err = t.Retire(ctx, e) })
		if err != nil {
			w.once(t.ID, key{"retire", t.ID}, fmt.Sprintf("council %s: %v", t.ID, err))
		}
		w.afterStop(t, r)
	})
}

// reasons is each reader's verdict with a preview of its text, and screens the tail of each
// reader whose verdict has a text, from its read in reads, made before the readers are killed.
func (w *watcher) reasons(t *task.Task, readers []string, verdicts []taskdir.Mark, reads []*paneRead) (reasons []string, screens string) {
	for i, m := range verdicts {
		if m.Verdict == "" {
			continue
		}
		if m.Verdict == taskdir.VerdictAbsent || m.Rest == "" {
			reasons = append(reasons, readers[i]+": "+m.String())
		} else {
			reasons = append(reasons, readers[i]+": "+string(m.Verdict)+"\n"+w.preview(t, readers[i], m.Rest))
			if s := w.tail(t, readers[i], reads[i]); s != "" {
				screens += "\n\n" + readers[i] + ":" + s
			}
		}
	}
	return reasons, screens
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return !errors.Is(err, fs.ErrNotExist)
}

func capNotice(t *task.Task, head, tail string) string {
	note := fmt.Sprintf("\n\n[cut at the %d KiB message cap; the rest is in munsu ls %s]", taskdir.MaxBody>>10, t.ID)
	if len(head)+len(tail) <= taskdir.MaxBody {
		return head + tail
	}
	n := taskdir.MaxBody - len(note) - len(tail)
	for n > 0 && !utf8.RuneStart(head[n]) {
		n--
	}
	return head[:n] + note + tail
}

func tallyLine(council bool, readers []string, in int, verdicts []taskdir.Mark) string {
	n := map[taskdir.Verdict]int{}
	for _, m := range verdicts {
		if m.Verdict != "" {
			n[m.Verdict]++
		}
	}
	line := fmt.Sprintf("tally: PASS %d, FAIL %d, BLOCKED %d, ABSENT %d", n[taskdir.VerdictPass], n[taskdir.VerdictFail], n[taskdir.VerdictBlocked], n[taskdir.VerdictAbsent])
	if in < len(readers) {
		line += fmt.Sprintf(", pending %d", len(readers)-in)
	}
	if !council {
		return line + fmt.Sprintf(" (N=%d)", len(readers))
	}
	pass, fail := task.Thresholds(len(readers))
	return line + fmt.Sprintf(" (N=%d; PASS>=%d, FAIL>=%d)", len(readers), pass, fail)
}
