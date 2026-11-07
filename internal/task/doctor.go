package task

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
)

// Finding is one stuck state munsu doctor reports, with the command to run next.
type Finding struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
	Next   string `json:"next"`
}

// Diagnose reports stuck state, and notes the pid a dead seat left running outside munsu's
// sight, and changes nothing; registered says whether the home's watcher service is
// registered. Pane hosts are only read, and not at all from a seat, whose tmux cannot reach
// munsu's pane server.
func Diagnose(e Env, registered bool) ([]Finding, []string, error) {
	ts, err := List(e)
	if err != nil {
		return nil, nil, err
	}
	fs, notes := []Finding{}, []string{}
	add := func(kind, next, format string, a ...any) {
		fs = append(fs, Finding{kind, fmt.Sprintf(format, a...), next})
	}
	probed := map[string]bool{}
	// husks reports each pane under tag that id does not prove, once per tag,
	// and says whether this call probed tag.
	husks := func(host pane.Host, tag string, id proc.Ident) bool {
		if probed[tag] {
			return false
		}
		probed[tag] = true
		if hl, ok := host.(pane.HuskLister); ok {
			hs, _ := hl.Husks(tag, id)
			for _, cmd := range hs {
				add("orphan_pane", cmd, "%s is left open and is not this seat's process; close it by hand", tag)
			}
		}
		return true
	}
	// orphan reports the pane of a seat that should have none, the one its ident proves, and
	// its husks.
	orphan := func(host pane.Host, tag string, id proc.Ident, why string) {
		if !husks(host, tag, id) {
			return
		}
		if _, err := host.PanePID(tag, id); err != nil {
			return
		}
		next, err := host.AttachCmd(tag, id)
		if err != nil {
			next = "find the pane by hand"
		}
		add("orphan_pane", next+", then close the pane", "a pane is tagged %s, but %s", tag, why)
	}
	w, b := beat.Readiness(e.Home, e.Sys.probe, time.Now())
	watching, live := w != beat.WatcherStopped && w != beat.WatcherStale, map[string]bool{}
	none := "no watcher runs"
	if w == beat.WatcherStale {
		none = fmt.Sprintf("the watcher (pid %d) last beat at %s", b.Ident.PID, b.Time.UTC().Format(time.RFC3339))
	}
	strays, err := Strays(e.Home)
	if err != nil {
		return nil, nil, err
	}
	for _, n := range strays {
		add("stray_entry", "move it out of "+e.Home.Path("tasks"), "%s is not a task, which is a dir holding task.yaml, so munsu skips it", TaskDir(e.Home, n))
	}
	if !watching && len(ts) > 0 {
		ids := make([]string, len(ts))
		for i, t := range ts {
			ids[i] = t.ID
		}
		which := "task " + ids[0] + " is"
		if len(ids) > 1 {
			which = "tasks " + strings.Join(ids, ", ") + " are"
		}
		add("no_watcher", beat.ServiceStep(w, b.Ident.PID, registered), "%s live and %s%s", which, none, waitingOnWatcher(ts))
	}
	for _, t := range ts {
		live[t.ID] = true
		start := "munsu start " + t.ID
		if !watching {
			fi, err := os.Stat(filepath.Join(t.dir, "round"))
			if r, open := t.CurrentRound(); open && err == nil && time.Since(fi.ModTime()) > t.Layout.Watch.ReviewTimeout {
				add("round_timeout", start, "round %d of task %s is open past review_timeout %s", r.N, t.ID, t.Layout.Watch.ReviewTimeout)
			}
			for _, s := range slices.Sorted(slices.Values(append(SeatNames(t.dir), "lead"))) {
				reqs, _ := filepath.Glob(filepath.Join(t.SeatDir(s).Req(), "*"))
				for _, p := range reqs {
					if _, err := os.Lstat(Answered(p)); errors.Is(err, os.ErrNotExist) {
						add("unanswered_request", start, "request %s was consumed and has no result", p)
					}
				}
			}
		}
		if s := t.HandinSeat(); s != "" {
			for _, hw := range t.HandinWaits(s) {
				notes = append(notes, hw.Line(t.tag(s)))
			}
		}
		inbox := t.SeatDir("lead").Inbox()
		if t.Parent != "" {
			inbox = ""
			if pid, ps, ok := t.ParentSeat(); ok {
				inbox = SeatAt(TaskDir(e.Home, pid), ps).Inbox()
			} else {
				r := t.badParent()
				add("bad_parent", r.step, "%s", r.why)
			}
		}
		host, err := e.Host(t.Host)
		if err != nil {
			continue
		}
		var dead []string
		var unreported [][2]string
		probed := 0
		for _, s := range t.seats() {
			st, err := t.seat(s)
			id, ierr := t.ident(s)
			if err == nil && st.Retired {
				orphan(host, t.tag(s), id, "seat "+t.tag(s)+" is retired")
			}
			_, verr := os.Lstat(t.SeatDir(s).Verdict())
			nerr := os.ErrNotExist
			if inbox != "" {
				_, nerr = os.Lstat(filepath.Join(inbox, t.NoticeKey("exit", s, st.Gen)))
			}
			if err != nil || ierr != nil || st.Retired {
				continue
			}
			husks(host, t.tag(s), id)
			probed++
			if host.Alive(t.tag(s), id) != proc.Dead {
				continue
			}
			dead = append(dead, s)
			if left, _ := e.left(t, host, s, id); left != "" {
				notes = append(notes, fmt.Sprintf("seat %s: %s", t.tag(s), left))
			}
			if st.Attention == "" && verr != nil && nerr != nil {
				what := "exited"
				if e.DeadWhy(t, s, st.Gen, id) == RunsOther {
					what = "runs another program, not the adapter's command,"
				}
				unreported = append(unreported, [2]string{s, what})
			}
		}
		// The rule of ls: two or more probed seats that all read dead are one finding, reported
		// or not, since the host cannot tell a lost pane server from seats that all exited.
		if len(dead) >= 2 && len(dead) == probed {
			add("all_seats_dead", t.AllDeadStep(dead), "every seat of task %s reads dead at once, as when munsu's pane server is gone", t.ID)
			continue
		}
		for _, u := range unreported {
			step, _ := e.DeadStep(t, u[0])
			add("dead_seat", step, "seat %s %s and was never reported", t.tag(u[0]), u[1])
		}
	}
	ents, _ := os.ReadDir(e.Home.Path("tasks", ".done"))
	for _, d := range ents {
		id, _, ok := doneName(d.Name())
		dir, t := e.Home.Path("tasks", ".done", d.Name()), Task{}
		if !ok || !d.IsDir() {
			continue
		}
		if applyOf(dir, nil) == applyPending {
			add("pending_apply", "munsu stop "+id, "stopped task %s has a pending apply in %s", id, dir)
		}
		if live[id] || store.ReadYAML(filepath.Join(dir, "task.yaml"), 1<<20, &t) != nil {
			continue
		}
		host, err := e.Host(t.Host)
		for _, s := range SeatNames(dir) {
			if err == nil {
				var ident proc.Ident
				store.ReadYAML(SeatAt(dir, s).Ident(), 1<<20, &ident)
				orphan(host, id+"/"+s, ident, "task "+id+" is stopped")
			}
		}
	}
	return fs, notes, nil
}

// waitingOnWatcher names, as "; waiting for it: ...", the seat hand-ins, verdicts, outbox
// messages and unconsumed requests in the files of ts that only a watcher moves on, or is empty
// when there are none.
func waitingOnWatcher(ts []*Task) string {
	var handins, verdicts, outbox, reqs int
	for _, t := range ts {
		count := func(dir string) int {
			m, _ := filepath.Glob(filepath.Join(dir, "*"))
			return len(slices.DeleteFunc(m, func(p string) bool { return strings.HasPrefix(filepath.Base(p), ".tmp-") }))
		}
		for _, s := range append(SeatNames(t.dir), "lead") {
			d := t.SeatDir(s)
			if _, err := os.Lstat(d.Done()); err == nil {
				if _, r, _ := t.role(s); r.Access == "read" {
					verdicts++
				} else {
					handins++
				}
			}
			outbox += count(d.Outbox())
			reqs += count(d.ReqIn())
		}
	}
	var parts []string
	for _, c := range []struct {
		n    int
		what string
	}{
		{handins, "seat hand-in"},
		{verdicts, "verdict"},
		{outbox, "outbox message"},
		{reqs, "request"},
	} {
		if c.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s%s", c.n, c.what, map[bool]string{true: "s"}[c.n != 1]))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "; waiting for it: " + strings.Join(parts, ", ")
}
