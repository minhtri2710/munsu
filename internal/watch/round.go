package watch

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

type Outcome string

const (
	Open    Outcome = ""
	Pass    Outcome = "PASS"
	Fail    Outcome = "FAIL"
	Stalled Outcome = "STALLED"
)

// Tally is the §3 majority rule over n readers: PASS when P > N/2, FAIL when
// F >= N - floor(N/2), STALLED when neither holds and every reader is in.
func Tally(n, pass, fail int, allIn bool) Outcome {
	switch {
	case 2*pass > n:
		return Pass
	case fail >= n-n/2:
		return Fail
	case allIn:
		return Stalled
	}
	return Open
}

func current(t *task.Task) (task.Round, bool) {
	rs, _ := t.Rounds()
	if len(rs) == 0 || rs[len(rs)-1].Outcome != "" {
		return task.Round{}, false
	}
	return rs[len(rs)-1], true
}

// roundOf is n of a reader seat <role>-<i>.r<n>.
func roundOf(seat string) int {
	n, _ := strconv.Atoi(seat[strings.LastIndex(seat, ".r")+2:])
	return n
}

// verdict records a reader's verdict in the open round. A verdict for an ended round, or
// after the reader's absence, is late and ignored.
func (w *watcher) verdict(t *task.Task, s, req, v string) string {
	rd, open := current(t)
	if _, err := os.Lstat(w.seatPath(t, s, "verdict")); !open || roundOf(s) != rd.N || !errors.Is(err, fs.ErrNotExist) {
		return "late"
	}
	if err := store.WriteFile(w.seatPath(t, s, "verdict"), []byte(v+" "+req+"\n"), 0o600); err != nil {
		w.log(err.Error())
		return ""
	}
	w.tally(t, rd)
	return "ok"
}

// absent marks a reader of the open round absent, which is final.
func (w *watcher) absent(t *task.Task, s, why string) {
	rd, open := current(t)
	if _, err := os.Lstat(w.seatPath(t, s, "verdict")); !open || roundOf(s) != rd.N || !errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err := store.WriteFile(w.seatPath(t, s, "verdict"), []byte("ABSENT "+why+"\n"), 0o600); err != nil {
		w.log(err.Error())
		return
	}
	w.tally(t, rd)
}

// tally ends the round on its first outcome: the line is written once, the readers are
// killed, and the lead gets decide or stalled, the hand-in seat too on FAIL. The caller
// holds the flock.
func (w *watcher) tally(t *task.Task, rd task.Round) {
	readers := t.Readers(rd.N)
	pass, fail, in := 0, 0, 0
	var reasons []string
	for _, r := range readers {
		v, _ := store.ReadNoFollow(w.seatPath(t, r, "verdict"), 1<<10)
		f := strings.Fields(string(v))
		if len(f) == 0 {
			continue
		}
		in++
		switch f[0] {
		case "PASS":
			pass++
		case "FAIL":
			fail++
		}
		if f[0] == "ABSENT" || len(f) < 2 {
			reasons = append(reasons, r+": "+strings.Join(f, " "))
		} else {
			reasons = append(reasons, r+": "+f[0]+"\n"+w.preview(t, r, f[1]))
		}
	}
	out := Tally(len(readers), pass, fail, in == len(readers))
	if out == Open {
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
	if host, err := w.e.Host(t.Host); err == nil {
		for _, r := range readers {
			if err := t.Kill(host, r); err != nil {
				w.log(err.Error())
			}
		}
	}
	hs := t.HandinSeat()
	msg := fmt.Sprintf("task %s round %d on %s: %s.", t.ID, rd.N, rd.Sha, out)
	if out == Pass && hs != "" {
		msg += fmt.Sprintf(" Branch munsu/%s-%s at %s passed; the Human integrates it by hand.", t.ID, hs, rd.Sha)
	}
	msg += "\n\n" + strings.Join(reasons, "\n\n")
	kind := "decide"
	if out == Stalled {
		kind = "stalled"
	}
	if lb, err := w.leadBox(t); err == nil {
		w.notice(lb, key(kind, t.ID, rd.N), msg)
	}
	if out == Fail && hs != "" {
		w.notice(box{t, hs}, key(kind, t.ID, rd.N), msg)
	}
}
