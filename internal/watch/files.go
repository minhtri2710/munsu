package watch

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// files is the 1s pass over every live task. It routes every task's mail and makes no host call:
// it queues each as a job, of its host, or of the task for a round's tally and a hand-in's
// worker or done. A task whose flock another holds is routed and rung, and the rest of it waits
// for a pass that finds the flock free.
func (w *watcher) files() (active, contended bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.active = false
	ts, ok := w.tasks()
	if !ok {
		return false, false
	}
	w.napped()
	w.resend()
	ps := &pass{}
	// Fast-path: dispatch headless seats that are waiting to start before running serial routing,
	// per-task flock sweeps, doorbells, and sidebar updates across all other tasks.
	w.fastStartHeadless(ts, ps)
	var ready []*task.Task
	for _, t := range ts {
		if w.starting[t.ID] > 0 && !t.PaneRoles() {
			w.active = true
			continue
		}
		ready = append(ready, t)
	}
	for _, t := range ready {
		w.route(t, ps)
	}
	for _, t := range ready {
		if w.starting[t.ID] > 0 {
			w.active = true
		} else if !w.try(t, func(t *task.Task) {
			if w.recovered[t.ID] != t.UUID {
				w.recovered[t.ID] = t.UUID
				w.leftovers(t)
			}
			w.payRound(t)
			for _, s := range w.seatNames(ps, t.ID) {
				w.heldNotice(t, s)
				w.requests(t, s, ps)
				w.handins(t, s)
				w.headless(t, s, ps)
				w.young(t, s, ps)
			}
			w.exchanges(t)
			if rd, open, err := w.memo.currentRound(t, w.taskDir(t.ID)); err != nil {
				w.unread(t, err)
			} else if open {
				w.active = true
				w.tally(t, rd)
			}
		}) {
			contended = true
			w.active = true
		}
		w.doorbells(t, ps)
		w.retire(t)
	}
	w.leadPanes(ready)
	w.sidebar(ready, ps)
	_, qerr := os.Lstat(w.e.Home.Queue())
	runs, rerr := os.ReadDir(formula.ActiveRuns(w.e.Home))
	if rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
		w.active = true
		w.once("", key{"formula error", rerr.Error()}, "formula runs: "+rerr.Error())
	}
	if len(runs) > 0 {
		w.active = true
		w.job("formula advance", key{"advance", ""}, func() {
			e := w.e
			var ferr error
			var launches []formula.Launch
			// Each formula run queues what its branches selected before the queue dispatches.
			w.off(func() {
				ferr = formula.Advance(e, func(l formula.Launch) { launches = append(launches, l) })
			})
			for _, l := range launches {
				// A repair takes the task flock and restarts, so it queues apart from the gates.
				queue := l.UUID
				switch l.Kind {
				case formula.KindTask:
					queue = "repair " + l.UUID
				case formula.KindMerge:
					queue = "merge " + l.Run
				}
				w.job(queue, key{"formula gate", queue}, func() {
					env := w.e
					var gateErr error
					if l.Kind == formula.KindMerge {
						var r task.StopResult
						w.off(func() { r, gateErr = l.Merge(w.ctx, env) })
						if r.Moved != nil {
							w.afterStop(r.Moved, r)
						}
					} else {
						w.off(func() { gateErr = l.Start(w.ctx, env) })
					}
					switch {
					case gateErr == nil:
					case l.Kind == formula.KindTask || l.Kind == formula.KindMerge:
						// One of these is asked again on the next pass, so each cause is logged once.
						w.once(l.Task, key{"step error", l.UUID + gateErr.Error()}, fmt.Sprintf("formula %s step %s: %v", l.Run, l.Step, gateErr))
					default:
						w.log(fmt.Sprintf("formula %s step %s: %v", l.Run, l.Step, gateErr))
					}
				})
			}
			if ferr != nil {
				w.once("", key{"formula error", ferr.Error()}, "formula runs: "+ferr.Error())
			}
			w.dispatch()
		})
	} else if !errors.Is(qerr, fs.ErrNotExist) {
		w.active = true
		w.dispatch()
	}
	w.memo.prune()
	// An answered hand-in, or one of a stopped task, waits for nothing.
	maps.DeleteFunc(w.budgetWaits, func(p string, _ *task.BudgetWait) bool { return !exists(p) })
	return w.active || len(w.bells) > 0 || len(w.busy) > 0, contended
}

// A long admission scan must not keep another run's gates waiting.
func (w *watcher) dispatch() {
	w.job("task queue", key{"queue", ""}, func() {
		e := w.e
		var err error
		w.off(func() { err = task.DispatchQueue(w.ctx, e) })
		if err != nil {
			w.once("", key{"queue error", err.Error()}, "task queue: "+err.Error())
		}
	})
}

// pass holds what one pass reads of a task or a seat more than once: each task's seat names,
// and each seat's seat.yaml and ident by seat tag. The first caller reads, a later one reuses
// the read; a seat that appears while the pass runs is served by the next.
type pass struct {
	names map[string][]string
	seats map[string]seatRead
}

type seatRead struct {
	st  *taskdir.Seat
	id  proc.Ident
	err error
}

type seatCache struct {
	seatAt  store.Stamp
	st      taskdir.Seat
	identAt store.Stamp
	hasID   bool
	id      proc.Ident
}

func (w *watcher) seatNames(ps *pass, id string) []string {
	if ps.names == nil {
		ps.names = map[string][]string{}
	}
	n, ok := ps.names[id]
	if !ok {
		n = w.seatsOf(id)
		ps.names[id] = n
	}
	return n
}

// seatsOf is the seats of task id; a seats dir that cannot be read is logged once, and its
// seats are left alone until it can.
func (w *watcher) seatsOf(id string) []string {
	n, err := w.taskDir(id).SeatNames()
	if err != nil {
		w.once(id, key{"seats", id}, fmt.Sprintf("%s: read its seats: %v", id, err))
	}
	return n
}

func (w *watcher) readSeat(ps *pass, t *task.Task, s string) seatRead {
	if ps.seats == nil {
		ps.seats = map[string]seatRead{}
	}
	tag := seatTag(t, s)
	r, ok := ps.seats[tag]
	if !ok {
		r = w.readSeatCached(tag, w.seatDir(t, s))
		ps.seats[tag] = r
	}
	return r
}

func (w *watcher) readSeatCached(tag string, d taskdir.SeatDir) seatRead {
	sfi, serr := os.Lstat(d.SeatYAML())
	if serr != nil || !sfi.Mode().IsRegular() {
		delete(w.seatSnap, tag)
		st, id, err := w.memo.readSeat(d)
		return seatRead{st: st, id: id, err: err}
	}
	sat := store.StampOf(sfi)
	var iat store.Stamp
	hasID := false
	if ifi, ierr := os.Lstat(d.Ident()); ierr == nil && ifi.Mode().IsRegular() {
		iat, hasID = store.StampOf(ifi), true
	} else if !errors.Is(ierr, fs.ErrNotExist) {
		delete(w.seatSnap, tag)
		st, id, err := w.memo.readSeat(d)
		return seatRead{st: st, id: id, err: err}
	}
	if c, hit := w.seatSnap[tag]; hit && c.seatAt == sat && c.hasID == hasID && (!hasID || c.identAt == iat) {
		stCopy := cloneSeat(c.st)
		if !hasID {
			return seatRead{st: &stCopy, err: fs.ErrNotExist}
		}
		return seatRead{st: &stCopy, id: c.id}
	}
	st, id, err := w.memo.readSeat(d)
	if st != nil && (err == nil || errors.Is(err, fs.ErrNotExist)) {
		w.seatSnap[tag] = seatCache{seatAt: sat, st: cloneSeat(*st), identAt: iat, hasID: err == nil && hasID, id: id}
	} else {
		delete(w.seatSnap, tag)
	}
	return seatRead{st: st, id: id, err: err}
}

func cloneSeat(st taskdir.Seat) taskdir.Seat {
	if st.Launch != nil {
		l := *st.Launch
		st.Launch = &l
	}
	if st.Usage != nil {
		u := *st.Usage
		st.Usage = &u
	}
	if st.Collecting != nil {
		cl := *st.Collecting
		st.Collecting = &cl
	}
	if st.Adopted != nil {
		ad := *st.Adopted
		st.Adopted = &ad
	}
	return st
}

// sidebar shows each seat's status beside its pane, and per host with a sidebar how many seats
// need the Human, down to none once a host's last task ends. Only a changed value is sent, by a
// job of its host; a failed call logs one line and is not tried again until the value changes. A
// call that fails once its seat was stopped, retired or regenerated, or its host left the config,
// logs nothing and its value counts as unsent. watch.needs names the hosts that may show a count,
// kept until a clear succeeds, so a restarted watcher clears the count on one that has no task
// left.
func (w *watcher) sidebar(ts []*task.Task, ps *pass) {
	hosts, needs, sends := map[string]pane.Caps{}, map[string]int{}, map[string][]sideValue{}
	var names []string
	if len(w.shown) == 0 && len(w.needs) == 0 {
		data, err := store.ReadNoFollow(w.e.Home.WatchNeeds(), 4<<10)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			w.once("", key{"watch.needs read", ""}, fmt.Sprintf("%v; a host it names keeps its count of seats that need you", err))
		}
		w.noted = string(data)
		names = strings.Fields(w.noted)
	}
	for name := range w.needs {
		names = append(names, name)
	}
	for _, name := range names {
		if host, err := w.e.Host(name); err == nil && host.Can().Report != nil {
			hosts[name] = host.Can()
		}
	}
	for _, t := range ts {
		// The sidebar shows pane seats alone, so a task with none asks no host.
		if !t.PaneRoles() {
			continue
		}
		host, err := w.e.Host(t.Host)
		if err != nil || host.Can().Report == nil {
			continue
		}
		c := host.Can()
		hosts[t.Host] = c
		for _, s := range w.seatNames(ps, t.ID) {
			r := w.readSeat(ps, t, s)
			st, id := r.st, r.id
			if r.err != nil || st.Retired || t.Headless(s) {
				continue
			}
			status, tag, progress := w.seatDir(t, s).ReadStatus(), seatTag(t, s), ""
			if status.Percent != nil {
				progress = fmt.Sprintf("%d%%", *status.Percent)
			}
			if st.Attention != "" {
				needs[t.Host]++
				status.Text = "needs you: " + st.Attention
			}
			w.show(sends, t.Host, sideValue{k: seenKey(tag, st.Gen), v: status.Text + "\x00" + progress, send: func() error { return c.Report(pane.SeatAddr(tag), id, status.Text, progress) }, live: func() bool {
				now, _, err := w.seatDir(t, s).ReadSeat()
				return w.same(t) && err == nil && !now.Retired && now.Gen == st.Gen
			}})
		}
	}
	var showing []string
	listed := strings.Fields(w.noted)
	for name, c := range hosts {
		text := ""
		if n := needs[name]; n > 0 {
			text = fmt.Sprintf("%d need you", n)
		}
		w.show(sends, name, sideValue{needs: true, k: name, v: text, send: func() error { return c.ReportNeeds(text) }, live: func() bool {
			_, err := w.e.Host(name)
			return err == nil
		}})
		if text != "" || slices.Contains(listed, name) {
			showing = append(showing, name)
		}
	}
	w.note(showing)
	for name, ss := range sends {
		w.job(hostJob(name), key{"sidebar", name}, func() {
			errs := make([]error, len(ss))
			w.off(func() {
				for i, s := range ss {
					errs[i] = s.send()
				}
			})
			for i, s := range ss {
				switch {
				case errs[i] != nil && !s.live():
					delete(w.lastSent(s), s.k)
				case errs[i] != nil:
					w.log(fmt.Sprintf("sidebar %s: %v", s, errs[i]))
				case s.needs && s.v == "":
					w.note(slices.DeleteFunc(strings.Fields(w.noted), func(n string) bool { return n == name }))
				}
			}
		})
	}
}

// sideValue is sidebar value v: a seat's under its seenKey k, or with needs a host's count under
// the host's name k. live reports whether its seat or host is still current.
type sideValue struct {
	needs bool
	k, v  string
	send  func() error
	live  func() bool
}

func (s sideValue) String() string {
	if s.needs {
		return "needs " + s.k
	}
	return s.k
}

// lastSent is the map of the values last sent of s's kind.
func (w *watcher) lastSent(s sideValue) map[string]string {
	if s.needs {
		return w.needs
	}
	return w.shown
}

func (w *watcher) show(sends map[string][]sideValue, host string, s sideValue) {
	if old, ok := w.lastSent(s)[s.k]; ok && old == s.v || w.busy[key{"sidebar", host}] {
		return
	}
	w.lastSent(s)[s.k] = s.v
	sends[host] = append(sends[host], s)
}

func (w *watcher) note(names []string) {
	slices.Sort(names)
	var b strings.Builder
	for _, n := range names {
		b.WriteString(n + "\n")
	}
	if s := b.String(); s != w.noted {
		if err := store.WriteFile(w.e.Home.WatchNeeds(), []byte(s), 0o600); err != nil {
			w.once("", key{kind: "watch.needs"}, err.Error())
			return
		}
		w.noted = s
	}
}

func (b began) Unwrap() error { return b.error }
