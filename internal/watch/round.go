package watch

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

// roundOf is n of a reader seat <role>-<i>.r<n>.
func roundOf(seat string) int {
	n, _ := strconv.Atoi(seat[strings.LastIndex(seat, ".r")+2:])
	return n
}

// mark records a reader's verdict line, "<verdict> <request id>" or "ABSENT <why>", in the
// open round. A line for an ended round, or after the reader's first line, is late and ignored.
func (w *watcher) mark(t *task.Task, s, line string) string {
	rd, open := t.CurrentRound()
	if !open || roundOf(s) != rd.N || exists(w.seatPath(t, s, "verdict")) {
		return "late"
	}
	if err := store.WriteFile(w.seatPath(t, s, "verdict"), []byte(line+"\n"), 0o600); err != nil {
		w.log(err.Error())
		return ""
	}
	w.tally(t, rd)
	return "ok"
}

// absent marks a reader of the open round absent, which is final.
func (w *watcher) absent(t *task.Task, s, why string) {
	w.mark(t, s, "ABSENT "+why)
}

// tally ends the round on its first outcome: the line is written once, the readers are
// killed, and the lead gets decide or stalled, the hand-in seat too on FAIL. A council waits
// for every advisor, and its lead gets council instead. The caller holds the flock.
func (w *watcher) tally(t *task.Task, rd task.Round) {
	readers := t.Readers(rd.N)
	pass, fail, in, reasons := w.count(t, readers)
	out := task.Tally(len(readers), pass, fail, in == len(readers))
	if out == task.RoundOpen || t.Layout.Council && in < len(readers) {
		return
	}
	data, err := os.ReadFile(w.path(t, "round"))
	if err == nil {
		err = store.WriteFile(w.path(t, "round"), fmt.Appendf(data, "%d %s %s\n", rd.N, rd.Sha, out), 0o600)
	}
	if err != nil {
		w.log(fmt.Sprintf("task %s round %d: %v", t.ID, rd.N, err))
		return
	}
	w.kill(t, readers...)
	hs := t.HandinSeat()
	head := fmt.Sprintf("task %s round %d on %s: %s.", t.ID, rd.N, rd.Sha, out)
	msg := head
	if out == task.RoundPass && hs != "" {
		b := t.Branch(hs)
		msg += fmt.Sprintf(" Branch %s at %s passed.\n", b, rd.Sha)
		if st, _, _ := w.seat(t, hs); st.Provider == "direct" {
			msg += fmt.Sprintf("It is already on %s in the primary. Integrate it with your own git, gh or gh-axi: push %s, then open and merge a PR if %s is not the target; munsu never pushes.", b, b, b)
		} else {
			msg += fmt.Sprintf("Integrate it with your own git, gh or gh-axi: push %s, open a PR into %s and merge it with a merge commit, not a squash or rebase; munsu never pushes.", b, t.BaseBranch)
		}
	}
	if out == task.RoundStalled && t.Layout.Council {
		msg += " To run it again, " + councilRerun(t) + "."
	} else if out == task.RoundStalled {
		msg += fmt.Sprintf(" Open a new round with munsu review %s, or stop the task with munsu stop %s.", t.ID, t.ID)
	}
	msg += "\n\n" + strings.Join(reasons, "\n\n")
	kind := "decide"
	if out == task.RoundStalled {
		kind = "stalled"
	}
	rest := strings.TrimPrefix(msg, head)
	if r, ok := strings.CutPrefix(rest, " "); ok {
		rest = "\n" + r
	}
	leadHead := head
	if out == task.RoundFail && hs != "" {
		leadHead += " The hand-in seat " + hs + " got these reasons too."
	}
	lead := leadHead + "\n" + w.tallyLine(t, readers) + rest + w.remembers(t, readers)
	if req := w.opened(t, hs, rd.Sha); req != "" {
		lead += w.remember(t, hs, req)
	}
	tail := ""
	if t.Layout.Council {
		kind, tail = "council", concluded(t)
	}
	w.toLead(t, key(kind, t.ID, rd.N), capNotice(t, lead, tail))
	if out == task.RoundFail && hs != "" {
		w.notice(box{t, hs}, key(kind, t.ID, rd.N), msg)
	}
}

// opened is the hand-in seat's request whose hand-in opened a round on sha, or "" when none
// did, as for a round munsu review opened.
func (w *watcher) opened(t *task.Task, s, sha string) string {
	ents, _ := os.ReadDir(w.seatPath(t, s, "handin"))
	for _, d := range ents {
		var h handin
		if store.ReadYAML(w.seatPath(t, s, "handin", d.Name()), 1<<20, &h) == nil && h.Sha == sha && h.Result == "ok" {
			return d.Name()
		}
	}
	return ""
}

func concluded(t *task.Task) string {
	return fmt.Sprintf("\n\nThe council has concluded; munsu stops %s once this notice is read.", t.ID)
}

// retire stops a council once its council notice is acked: a council ends with stop (§4), and
// its result must reach the lead before the task moves to tasks/.done. A refused stop is
// logged once and tried again on the next pass.
func (w *watcher) retire(t *task.Task) {
	name, _, ack, ok := t.CouncilNotice(w.e)
	if !ok {
		return
	}
	if _, err := os.Lstat(filepath.Join(ack, name)); err != nil {
		return
	}
	if _, _, err := task.Stop(w.e, t.ID, task.StopOpts{By: "council"}); err != nil {
		w.once("retire "+t.ID, fmt.Sprintf("council %s: %v", t.ID, err))
	}
}

func (w *watcher) kill(t *task.Task, seats ...string) {
	if host, err := w.e.Host(t.Host); err == nil {
		for _, s := range seats {
			if err := t.Kill(w.e, host, s); err != nil {
				w.log(err.Error())
			}
		}
	}
}

// count reads the readers' verdicts: the PASS and FAIL counts, how many are in, and each
// reason with a preview of its text.
func (w *watcher) count(t *task.Task, readers []string) (pass, fail, in int, reasons []string) {
	pass, fail, in, verdicts := t.Votes(readers)
	for i, f := range verdicts {
		if len(f) == 0 {
			continue
		}
		if f[0] == "ABSENT" || len(f) < 2 {
			reasons = append(reasons, readers[i]+": "+strings.Join(f, " "))
		} else {
			reasons = append(reasons, readers[i]+": "+f[0]+"\n"+w.preview(t, readers[i], f[1]))
		}
	}
	return pass, fail, in, reasons
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return !errors.Is(err, fs.ErrNotExist)
}

// capNotice joins head and tail, cutting head to keep the notice inside the message cap and
// saying so, with where the rest is.
func capNotice(t *task.Task, head, tail string) string {
	note := fmt.Sprintf("\n\n[cut at the %d KiB message cap; the rest is in munsu ls %s]", task.MaxBody>>10, t.ID)
	if len(head)+len(tail) <= task.MaxBody {
		return head + tail
	}
	n := task.MaxBody - len(note) - len(tail)
	for n > 0 && !utf8.RuneStart(head[n]) {
		n--
	}
	return head[:n] + note + tail
}

// tallyLine is the §3 majority rule applied to readers: the count of each verdict, N, and the
// PASS and FAIL thresholds.
func (w *watcher) tallyLine(t *task.Task, readers []string) string {
	_, _, in, verdicts := t.Votes(readers)
	n := map[string]int{}
	for _, f := range verdicts {
		if len(f) > 0 {
			n[f[0]]++
		}
	}
	line := fmt.Sprintf("tally: PASS %d, FAIL %d, BLOCKED %d, ABSENT %d", n["PASS"], n["FAIL"], n["BLOCKED"], n["ABSENT"])
	if in < len(readers) {
		line += fmt.Sprintf(", no verdict %d", len(readers)-in)
	}
	return line + fmt.Sprintf(" of N=%d; PASS needs %d of %d, FAIL needs %d", len(readers), len(readers)/2+1, len(readers), len(readers)-len(readers)/2)
}
