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
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// Finding is one stuck state munsu doctor reports, with the command to run next.
type Finding struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
	Next   string `json:"next"`
}

// Diagnose reports stuck state, and notes the pid a dead seat left running outside munsu's
// sight, and changes nothing; step is the service step for a watcher in state with beat b.
// Pane hosts are only read, and not at all from a seat, whose tmux cannot reach munsu's pane
// server.
func Diagnose(e Env, step func(state string, b beat.Beat) string) ([]Finding, []string, error) {
	e = e.Once()
	ts, bad, err := Scan(e)
	if err != nil {
		return nil, nil, err
	}
	fs, notes := []Finding{}, []string{}
	add := func(kind, next, format string, a ...any) {
		fs = append(fs, Finding{kind, fmt.Sprintf(format, a...), next})
	}
	probed := map[string]bool{}
	husks := func(host pane.Host, tag string, id proc.Ident) bool {
		if probed[tag] || host == nil {
			return false
		}
		probed[tag] = true
		if list := host.Can().Husks; list != nil {
			hs, _ := list(pane.SeatAddr(tag), id)
			for _, cmd := range hs {
				add("orphan_pane", cmd, "%s is left open and is not this seat's process; close it by hand", tag)
			}
		}
		return true
	}
	orphan := func(host pane.Host, tag string, id proc.Ident, why string) {
		if !husks(host, tag, id) {
			return
		}
		if _, err := host.PanePID(pane.SeatAddr(tag), id); err != nil {
			return
		}
		next, err := host.AttachCmd(pane.SeatAddr(tag), id)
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
	stray, err := strays(e.Home)
	if err != nil {
		return nil, nil, err
	}
	for _, n := range stray {
		add("stray_entry", "move it out of "+e.Home.Tasks(), "%s is not a task, which is a dir holding task.yaml, so munsu skips it", e.Home.Tasks(n))
	}
	for _, b := range bad {
		live[filepath.Base(b.Dir)] = true
		add("stray_entry", b.Step(), "%s cannot be loaded, so munsu skips it: %s", b.Dir, b.Why())
	}
	if !watching && len(ts) > 0 {
		ids := make([]string, len(ts))
		for i, t := range ts {
			ids[i] = t.ID
		}
		which := Plural(len(ids), "task ", "tasks ") + strings.Join(ids, ", ") + Plural(len(ids), " is", " are")
		add("no_watcher", step(w, b), "%s live and %s%s", which, none, waitingOnWatcher(ts))
	}
	for _, t := range ts {
		live[t.ID] = true
		start := "munsu start " + t.ID
		names, serr := t.dir.SeatNames()
		if serr != nil {
			add("unreadable_seats", "make "+t.dir.Seats()+" a readable dir, then run munsu doctor", "the seats of task %s are not checked: %v", t.ID, serr)
		}
		if !watching {
			due, err := t.RoundDue()
			if r, open, rerr := t.CurrentRound(); open && err == nil && rerr == nil && time.Now().After(due) {
				add("round_timeout", start, "round %d of task %s is open past review_timeout %s", r.N, t.ID, t.Layout.Watch.ReviewTimeout)
			}
			for _, s := range slices.Sorted(slices.Values(append(slices.Clone(names), taskdir.Lead))) {
				reqs, _ := filepath.Glob(filepath.Join(t.SeatDir(s).Req(), "*"))
				for _, p := range reqs {
					if _, err := os.Lstat(taskdir.Answered(p)); errors.Is(err, os.ErrNotExist) {
						add("unanswered_request", start, "request %s was consumed and has no result", p)
					}
				}
			}
		}
		if s := t.HandinSeat(); s != "" && serr == nil {
			ws, werr := t.HandinWaits(s)
			for _, hw := range ws {
				notes = append(notes, hw.Line(t.tag(s)))
			}
			if werr != nil {
				add("unreadable_handin", "fix or remove what it names, then run munsu doctor", "the hand-in waits of seat %s are not checked: %s", t.tag(s), esc.OneLine(werr.Error()))
			}
		}
		inbox := t.SeatDir(taskdir.Lead).Inbox()
		if t.Parent != "" {
			inbox = ""
			if pid, ps, ok := t.parentSeat(); ok {
				inbox = placeOf(e.Home, pid).dir.Seat(ps).Inbox()
			} else {
				r := t.badParent()
				add("bad_parent", r.Step, "%s", r.Why)
			}
		}
		host, err := e.PaneHost(t, t.PaneRoles())
		if err != nil {
			continue
		}
		var unreported [][2]string
		read := map[string]proc.State{}
		seats, err := t.seats()
		if err != nil {
			add("unreadable_rounds", "munsu ls "+t.ID, "the round file of task %s cannot be read, so its readers are not checked: %v", t.ID, err)
		}
		for _, s := range seats {
			st, err := t.seat(s)
			id, ierr := t.ident(s)
			if err == nil && st.Retired {
				orphan(host, t.tag(s), id, "seat "+t.tag(s)+" is retired")
			}
			if err == nil && !st.Retired && errors.Is(ierr, os.ErrNotExist) {
				if st.HasUncertainLaunch() || (st.Launch != nil && st.Launch.Gen == st.Gen && deadOwner(e, st.Launch.Owner)) {
					add("uncertain_launch", "verify externally, then run munsu restart "+t.tag(s), "seat %s generation %d has an uncertain launch outcome", t.tag(s), st.Gen)
				}
			}
			_, verr := os.Lstat(t.SeatDir(s).Verdict())
			nerr := os.ErrNotExist
			if inbox != "" {
				_, nerr = os.Lstat(filepath.Join(inbox, t.NoticeKey(NoticeExit, s, st.Gen).String()))
			}
			if err != nil || ierr != nil || st.Retired {
				continue
			}
			husks(host, t.tag(s), id)
			if read[s] = t.SeatAlive(e, host, s, id); read[s] != proc.Dead {
				continue
			}
			if left, _ := e.left(t, host, s, id); left != "" {
				notes = append(notes, fmt.Sprintf("seat %s: %s", t.tag(s), left))
			}
			if st.Attention == "" && verr != nil && nerr != nil {
				what := "exited"
				why, werr := e.deadWhy(t, s, st.Gen, id)
				if werr != nil {
					add("unreadable_exit", "fix or remove "+t.SeatDir(s).Exit()+", then run munsu doctor", "why seat %s stopped cannot be read: %s", t.tag(s), esc.OneLine(werr.Error()))
				}
				if why == taskdir.RunsOther {
					what = "runs another program, not the adapter's command,"
				}
				unreported = append(unreported, [2]string{s, what})
			}
		}
		// The readers of the ended rounds are asked too: one that still runs is no lost server.
		for _, s := range names {
			if _, asked := read[s]; asked {
				continue
			}
			st, err := t.seat(s)
			id, ierr := t.ident(s)
			if err == nil && ierr == nil && !st.Retired {
				read[s] = t.SeatAlive(e, host, s, id)
			}
		}
		if dead := t.AllDead(read); dead != nil {
			add("all_seats_dead", t.AllDeadStep(dead), "every seat of task %s reads dead at once, as when munsu's pane server is gone", t.ID)
			continue
		}
		for _, u := range unreported {
			step, _ := e.DeadStep(t, u[0])
			if t.StopAgain(u[0]) != "" {
				add("dead_seat", step, "the stop of seat %s did not finish", t.tag(u[0]))
				continue
			}
			add("dead_seat", step, "seat %s %s and was never reported", t.tag(u[0]), u[1])
		}
		checkDelivery(e, t.ID, t.dir, add)
	}
	recs, err := doneAll(e)
	if err != nil {
		step := "make " + e.Home.Done() + " a readable dir, then run munsu doctor"
		if r := (*refusal.Refusal)(nil); errors.As(err, &r) {
			err, step = errors.New(r.Why), r.Step
		}
		add("unreadable_done", step, "the stopped tasks in %s are not checked: %v", e.Home.Done(), err)
	}
	for _, r := range recs {
		id, dir, t := r.id, taskdir.Dir(e.Home.Done(r.name)), Task{}
		if fi, err := os.Lstat(string(dir) + trashSuffix); err == nil && fi.IsDir() {
			add("gc_leftover", "munsu gc", "%s%s is left by a gc that could not delete it", dir, trashSuffix)
		}
		if fi, err := os.Lstat(string(dir)); err != nil || !fi.IsDir() {
			continue
		}
		if applyOf(string(dir), nil) == applyPending {
			add("pending_apply", "munsu stop "+id, "stopped task %s has a pending apply in %s", id, dir)
		}
		checkDelivery(e, id, dir, add)
		if live[id] || store.ReadYAML(dir.TaskYAML(), 1<<20, &t) != nil {
			continue
		}
		host, err := e.Host(t.Host)
		names, serr := dir.SeatNames()
		if serr != nil {
			add("unreadable_seats", "make "+dir.Seats()+" a readable dir, then run munsu doctor", "the seats of stopped task %s are not checked for open panes: %v", id, serr)
		}
		for _, s := range names {
			if err == nil {
				ident, _ := dir.Seat(s).ReadIdent()
				orphan(host, id+"/"+s, ident, "task "+id+" is stopped")
			}
		}
	}
	return fs, notes, nil
}

func deadOwner(e Env, owner proc.Ident) bool {
	if owner.PID == 0 {
		return true
	}
	_, s := proc.Now(owner, e.Sys.probe)
	return s == proc.Dead
}

func checkDelivery(e Env, id string, dir taskdir.Dir, add func(kind, next, format string, a ...any)) {
	ents, err := os.ReadDir(filepath.Join(string(dir), "delivery"))
	if err != nil {
		return
	}
	for _, ent := range ents {
		name, ok := strings.CutSuffix(ent.Name(), ".yaml")
		if !ok || ent.IsDir() {
			continue
		}
		st, err := readDelivery(dir, name)
		if err != nil {
			continue
		}
		p := dir.Delivery(name)
		if st.Uncertain || (st.InFlight != nil && deadOwner(e, *st.InFlight)) {
			add("uncertain_delivery", "verify externally, then clear uncertain in "+p+" to retry", "delivery plugin %s for task %s has an uncertain outcome", name, id)
		}
	}
}

func countFiles(dir string) int {
	m, _ := filepath.Glob(filepath.Join(dir, "*"))
	return len(slices.DeleteFunc(m, func(p string) bool { return taskdir.IsTemp(filepath.Base(p)) }))
}

// OutboxWaiting counts the messages in t's outboxes, which only a watcher routes into inboxes;
// err is a seats dir it cannot read, whose seats' outboxes it does not count.
func (t *Task) OutboxWaiting() (n int, err error) {
	names, err := t.dir.SeatNames()
	for _, o := range t.Outboxes(names) {
		n += countFiles(o.Dir)
	}
	return n, err
}

// waitingOnWatcher names, as "; waiting for it: ...", the seat hand-ins, verdicts, outbox
// messages and unconsumed requests in the files of ts that only a watcher moves on, or is empty
// when there are none.
func waitingOnWatcher(ts []*Task) string {
	var handins, verdicts, outbox, reqs int
	var unread []string
	for _, t := range ts {
		names, err := t.dir.AllSeatNames()
		if err != nil {
			unread = append(unread, fmt.Sprintf("maybe more in task %s's seats, which cannot be read: %v", t.ID, err))
		}
		for _, s := range names {
			d := t.SeatDir(s)
			if _, err := os.Lstat(d.Done()); err == nil {
				if _, r, _ := t.role(s); r.Access == layout.AccessRead {
					verdicts++
				} else {
					handins++
				}
			}
			outbox += countFiles(d.Outbox())
			reqs += countFiles(d.ReqIn())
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
			parts = append(parts, Count(c.n, c.what))
		}
	}
	parts = append(parts, unread...)
	if len(parts) == 0 {
		return ""
	}
	return "; waiting for it: " + strings.Join(parts, ", ")
}
