package task

import (
	"cmp"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// simKind is how a seat of a simulated teardown stands at its close.
type simKind int

const (
	// simNormal: its pane runs its process, which leads its group.
	simNormal simKind = iota
	// simGone: its process exited before the stop, so it has no group to read.
	simGone
	// simForeign: its pane runs another process, so it is left open and nothing of the seat is
	// signalled.
	simForeign
	// simRefused: its close fails.
	simRefused
	// simInit: its ident names pid 1, which leads the group of every process.
	simInit
	// simMember: its process and members run in group simElsewhere, which it does not lead.
	simMember
)

const simElsewhere = 50

// simEvent is what a process of the simulated table does at a tick of the hangup wait.
type simEvent int

const (
	simExit    simEvent = iota // it exits and is reaped
	simDefunct                 // it exits and is not reaped
	simReap                    // a defunct one is reaped
	simFork                    // it forks a child into its group
	simExec                    // it execs another program
	simLeave                   // it moves to a group of its own
	simReuse                   // its pid, free and leading no group, names a new process of its program leading its own
)

var simEventNames = []string{"exit", "defunct", "reap", "fork", "exec", "leave", "reuse"}

type simEv struct {
	tick int
	kind simEvent
	pid  int
}

func (e simEv) String() string { return fmt.Sprintf("%d:%s:%d", e.tick, simEventNames[e.kind], e.pid) }

// simCase is one schedule: the two seats' kinds and group sizes, their leaders included; the
// procs read and the kill that fail, from 1, or 0; and the events, applied as each tick's sleep
// ends.
type simCase struct {
	kinds              [2]simKind
	members            [2]int
	failRead, failKill int
	evs                []simEv
}

func (c simCase) String() string {
	return fmt.Sprintf("kinds %v members %v failRead %d failKill %d events %v", c.kinds, c.members, c.failRead, c.failKill, c.evs)
}

// The simulated seats, in name order, and their leaders' pids; a seat's members take the pids
// after its leader's, and forks take pids from 300.
var (
	simNames   = [2]string{"reviewer-1.r1", "soldier-1"}
	simLeaders = [2]int{100, 200}
)

const simAgent, simWorker = "agent", "worker"

// leader is seat i's recorded pid.
func (c simCase) leader(i int) int {
	if c.kinds[i] == simInit {
		return 1
	}
	return simLeaders[i]
}

func (c simCase) ident(i int) proc.Ident {
	l := c.leader(i)
	return proc.Ident{PID: l, Start: time.Unix(int64(1_000_000+l), 0), Program: simAgent}
}

// program is what a process at pid runs at the start, and what one that reuses it runs.
func simProgram(pid int) string {
	if pid%100 == 0 || pid == 1 {
		return simAgent
	}
	return simWorker
}

// procSim is a process table and clock that kill and endGroups run against, checking every signal
// against what the seats' proofs and snapshots allow when it is sent.
type procSim struct {
	c       simCase
	ps      map[int]proc.Proc
	born    int
	tick    int
	now     time.Time
	slept   time.Duration
	reads   int
	nkills  int
	failed  int
	calls   []string
	snap    [2][]proc.Ident
	emptied [2]bool
	kills   []int
	bad     []string
}

func newSim(c simCase) *procSim {
	s := &procSim{c: c, ps: map[int]proc.Proc{}, now: time.Unix(5_000_000, 0)}
	for i := range simLeaders {
		l := c.leader(i)
		for m := range c.members[i] {
			if m == 0 && c.kinds[i] == simGone {
				continue
			}
			pid := simLeaders[i] + m
			if m == 0 {
				pid = l
			}
			pgid := l
			if c.kinds[i] == simMember {
				pgid = simElsewhere
			}
			s.ps[pid] = proc.Proc{Ident: proc.Ident{PID: pid, Start: time.Unix(int64(1_000_000+pid), 0), Program: simProgram(pid)}, PGID: pgid}
		}
	}
	return s
}

func (s *procSim) fail(format string, a ...any) { s.bad = append(s.bad, fmt.Sprintf(format, a...)) }

func (s *procSim) probe(pid int) (proc.Ident, error) {
	if p, ok := s.ps[pid]; ok {
		return p.Ident, nil
	}
	return proc.Ident{}, proc.ErrNoProcess
}

func (s *procSim) procs() (map[int]proc.Proc, error) {
	if s.reads++; s.reads == s.c.failRead {
		s.failed++
		return nil, errors.New("ps failed")
	}
	ps := make(map[int]proc.Proc, len(s.ps))
	for k, p := range s.ps {
		ps[k] = p
	}
	return ps, nil
}

func (s *procSim) pgid(pid int) (int, error) {
	if p, ok := s.ps[pid]; ok {
		return p.PGID, nil
	}
	return 0, syscall.ESRCH
}

func (s *procSim) sleep(d time.Duration) {
	s.slept, s.now, s.tick = s.slept+d, s.now.Add(d), s.tick+1
	for _, e := range s.c.evs {
		if e.tick == s.tick {
			s.apply(e.kind, e.pid)
		}
	}
	for i := range simLeaders {
		s.emptied[i] = s.emptied[i] || s.empty(i)
	}
}

func (s *procSim) apply(e simEvent, pid int) {
	p, ok := s.ps[pid]
	live := ok && !p.Defunct
	fresh := func(pid int, program string, pgid int) {
		s.born++
		s.ps[pid] = proc.Proc{Ident: proc.Ident{PID: pid, Start: time.Unix(int64(2_000_000+s.born), 0), Program: program}, PGID: pgid}
	}
	switch {
	case e == simExit && live, e == simReap && ok && p.Defunct:
		delete(s.ps, pid)
	case e == simDefunct && live:
		p.Defunct, p.Program = true, "<defunct>"
		s.ps[pid] = p
	case e == simFork && live:
		fresh(300+s.born, p.Program, p.PGID)
	case e == simExec && live:
		p.Program = "other"
		s.ps[pid] = p
	case e == simLeave && live:
		p.PGID = pid
		s.ps[pid] = p
	case e == simReuse && !ok && !s.leads(pid):
		fresh(pid, simProgram(pid), pid)
	}
}

// leads is whether a process, a defunct one included, is in the group pid.
func (s *procSim) leads(pid int) bool {
	for _, p := range s.ps {
		if p.PGID == pid {
			return true
		}
	}
	return false
}

// same is whether the process at id's pid is id's, by its start.
func (s *procSim) same(id proc.Ident) (proc.Proc, bool) {
	p, ok := s.ps[id.PID]
	return p, ok && p.SameStart(id)
}

// empty is whether nothing seat i's proof or snapshot names still runs, a defunct process
// included.
func (s *procSim) empty(i int) bool {
	if _, ok := s.same(s.c.ident(i)); ok && s.c.kinds[i] != simGone {
		return false
	}
	for _, m := range s.snap[i] {
		if _, ok := s.same(m); ok {
			return false
		}
	}
	return true
}

// residual is what of seat i a full end leaves running: its proven leader, or a snapshot member
// still in its group or still running its program.
func (s *procSim) residual(i int) []int {
	var left []int
	l := s.c.leader(i)
	if p, ok := s.same(s.c.ident(i)); ok && s.c.kinds[i] != simGone && !p.Defunct && p.Program == simAgent && p.PGID == l {
		left = append(left, l)
	}
	for _, m := range s.snap[i] {
		if p, ok := s.same(m); ok && !p.Defunct && m.PID != l && (p.PGID == l || p.Program == m.Program) {
			left = append(left, m.PID)
		}
	}
	return left
}

func (s *procSim) closed(i int) bool {
	return slices.Contains(s.calls, simNames[i]) && s.c.kinds[i] != simRefused
}

// kill checks S1 to S4 for a signal as it is sent, then applies it, or fails as the schedule
// has it.
func (s *procSim) kill(pid int, _ syscall.Signal) error {
	s.kills = append(s.kills, pid)
	s.check(pid)
	if s.nkills++; s.nkills == s.c.failKill {
		s.failed++
		return syscall.EPERM
	}
	hit := false
	for k, p := range s.ps {
		if pid < 0 && p.PGID == -pid || k == pid {
			if hit = true; !p.Defunct {
				delete(s.ps, k)
			}
		}
	}
	if !hit {
		return syscall.ESRCH
	}
	return nil
}

func (s *procSim) check(pid int) {
	q := max(pid, -pid)
	if q <= 1 {
		s.fail("S1: kill(%d)", pid)
		return
	}
	// A pid signal that finds no process, as one the seat's group kill just ended, signals nothing.
	if _, ok := s.ps[pid]; pid > 0 && !ok {
		return
	}
	for i := range simLeaders {
		l := s.c.leader(i)
		at := slices.IndexFunc(s.snap[i], func(m proc.Ident) bool { return m.PID == pid })
		if pid < 0 && l != q || pid > 0 && at < 0 {
			continue
		}
		if k := s.c.kinds[i]; k == simForeign || !s.closed(i) {
			s.fail("S3: kill(%d) of seat %s, kind %d, closes %v", pid, simNames[i], k, s.calls)
		}
		if s.emptied[i] || s.empty(i) {
			s.fail("S4: kill(%d) of seat %s, whose group emptied in the hangup wait", pid, simNames[i])
		}
		if pid > 0 {
			if p, ok := s.same(s.snap[i][at]); !ok || p.Program != s.snap[i][at].Program {
				s.fail("S2: kill(%d), which no longer runs its snapshot's start and program", pid)
			}
			return
		}
		p, ok := s.same(s.c.ident(i))
		lead := ok && s.c.kinds[i] != simGone && p.Program == simAgent && p.PGID == q
		held := slices.ContainsFunc(s.snap[i], func(m proc.Ident) bool { p, ok := s.same(m); return ok && p.PGID == q })
		if !lead && !held {
			s.fail("S1: kill(%d) of a group its seat's leader does not lead and no member holds", pid)
		}
		return
	}
	s.fail("S1/S2: kill(%d) names no seat's group or snapshot member", pid)
}

// procSimHost is the fixture's host with the seats' closes as the schedule has them; it reads no
// screen, so a close writes no file.
type procSimHost struct {
	*fakeHost
	s *procSim
}

func (h *procSimHost) seat(a pane.Addr) int {
	return slices.Index(simNames[:], strings.TrimPrefix(a.String(), "t1/"))
}

func (h *procSimHost) Alive(a pane.Addr, id proc.Ident) proc.State {
	if h.s.c.kinds[h.seat(a)] == simForeign {
		return proc.Dead
	}
	return h.fakeHost.Alive(a, id)
}

func (h *procSimHost) Read(pane.Addr, proc.Ident, int) (pane.Screen, error) {
	return pane.Screen{}, pane.ErrGone
}

func (h *procSimHost) Kill(a pane.Addr, id proc.Ident) error {
	i := h.seat(a)
	h.s.calls = append(h.s.calls, simNames[i])
	if h.s.c.kinds[i] != simGone {
		for _, p := range h.s.ps {
			if p.PGID == h.s.c.leader(i) {
				h.s.snap[i] = append(h.s.snap[i], p.Ident)
			}
		}
	}
	switch h.s.c.kinds[i] {
	case simRefused:
		return errors.New("close failed")
	case simForeign:
		return pane.ErrMismatch
	}
	return h.fakeHost.Kill(a, id)
}

// simWorld is one task of two seats, whose idents name a schedule's leaders, run against a sim.
type simWorld struct {
	f      *fixture
	tk     *Task
	s      *procSim
	idents [2]proc.Ident
}

func newSimWorld(t *testing.T) *simWorld {
	f := newFixture(t)
	w := &simWorld{f: f, tk: f.mustStart("t1")}
	for _, n := range simNames {
		noErr(t, os.MkdirAll(filepath.Dir(w.tk.SeatDir(n).Ident()), 0o700))
	}
	sys := f.e.Sys
	sys.probe = func(pid int) (proc.Ident, error) { return w.s.probe(pid) }
	sys.procs = func() (map[int]proc.Proc, error) { return w.s.procs() }
	sys.pgid = func(pid int) (int, error) { return w.s.pgid(pid) }
	sys.kill = func(pid int, sig syscall.Signal) error { return w.s.kill(pid, sig) }
	sys.now = func() time.Time { return w.s.now }
	sys.sleep = func(d time.Duration) { w.s.sleep(d) }
	sys.hangupWait = 4 * hangupTick
	return w
}

// run kills both seats on schedule c, checks L1, L2 and B1 on the outcome, and returns the procSim
// with every violation in its bad, and kill's results.
func (w *simWorld) run(c simCase) (*procSim, int, []string, error) {
	s := newSim(c)
	for i, n := range simNames {
		if id := c.ident(i); id != w.idents[i] {
			if err := w.tk.dir.WriteYAML(w.tk.SeatDir(n).Ident(), id); err != nil {
				s.fail("write ident: %v", err)
				return s, 0, nil, nil
			}
			w.idents[i] = id
		}
	}
	w.s, w.f.warns, w.f.host.killed = s, nil, nil
	w.f.host.probed = map[string]bool{}
	for _, n := range simNames {
		w.f.host.state["t1/"+n], w.f.host.probed["t1/"+n] = proc.Alive, true
	}
	n, unended, err := w.tk.kill(w.f.e, &procSimHost{w.f.host, s}, simNames[:]...)

	// L2: one snapshot read per proven seat, then its close, in name order, none after a refusal.
	reads, refused, wantN := 0, false, 0
	var calls []string
	for i, name := range simNames {
		if c.kinds[i] != simGone {
			if reads++; reads == c.failRead {
				break
			}
		}
		calls = append(calls, name)
		if refused = c.kinds[i] == simRefused; refused {
			break
		}
		wantN++
	}
	if n != wantN || !slices.Equal(s.calls, calls) {
		s.fail("L2: kill counted %d closed with closes %v, want %d with %v", n, s.calls, wantN, calls)
	}
	// L1: every closed seat ended, finished, is foreign, is warned of as pid 1, or is unended with
	// a failure of its own.
	if len(unended) > s.failed || len(unended) > 0 && !strings.Contains(fmt.Sprint(err), "seat t1/"+unended[0]+": ") {
		s.fail("L1: unended %v with %d failures: %v", unended, s.failed, err)
	}
	for i, name := range simNames[:min(n, 2)] {
		warned := c.kinds[i] == simInit && slices.ContainsFunc(w.f.warns, func(m string) bool {
			return strings.Contains(m, "seat t1/"+name+": pid 1 ")
		})
		if left := s.residual(i); c.kinds[i] != simForeign && !warned && !slices.Contains(unended, name) && len(left) > 0 {
			s.fail("L1: seat %s neither ended nor unended, %v left", name, left)
		}
	}
	if (err == nil) != (s.failed == 0 && !refused) {
		s.fail("L1: err %v with %d failures, refused %v", err, s.failed, refused)
	}
	// B1: each wait ends one tick past hangupWait at most, and only a failed read starts another.
	waits := 1
	if c.failRead > 0 && s.reads >= c.failRead {
		waits++
	}
	if limit := time.Duration(waits) * (w.f.e.Sys.hangupWait + hangupTick); s.slept > limit {
		s.fail("B1: waited %s, over %s", s.slept, limit)
	}
	return s, n, unended, err
}

// TestGroupSim: kill and endGroups, run on a simulated process table and clock, signal a group
// only through a pid over 1 that its proof shows leading it or a snapshot member still holds
// (S1), a member only while it keeps its snapshot's start and program (S2), nothing of a foreign
// seat or one never closed (S3), and nothing of a group that emptied in the hangup wait (S4);
// every closed seat ends, finishes, is foreign or is unended by a failure of its own (L1); kill
// counts the panes it closed, closing none past a refusal (L2); and each failed read adds at
// most one hangup wait (B1). The rows are the cases TestCloseEndsSeatGroup needs no kernel for;
// every schedule of up to one event, then of two on fixed seats, and a seeded walk follow.
func TestGroupSim(t *testing.T) {
	t.Parallel()
	w := newSimWorld(t)
	check := func(t *testing.T, w *simWorld, c simCase) (*procSim, int, []string, error) {
		t.Helper()
		s, n, unended, err := w.run(c)
		if len(s.bad) > 0 {
			t.Fatalf("%v: kills %v, closes %v, unended %v, err %v:\n%s", c, s.kills, s.calls, unended, err, strings.Join(s.bad, "\n"))
		}
		return s, n, unended, err
	}
	two := [2]int{1, 1}
	for _, tc := range []struct {
		name  string
		c     simCase
		err   string
		kills []int
		// stop: tokens of a stop's refusal for the outcome.
		stop string
	}{
		{name: "the members' pids name other processes", c: simCase{kinds: [2]simKind{simGone, simNormal}, members: [2]int{1, 2}, evs: []simEv{{1, simExit, 200}, {1, simExit, 201}, {1, simReuse, 201}, {1, simReuse, 200}}}},
		{name: "the close fails", c: simCase{kinds: [2]simKind{simGone, simRefused}, members: [2]int{1, 2}}, err: "close failed"},
		{name: "the read before the close fails", c: simCase{kinds: [2]simKind{simGone, simNormal}, members: [2]int{1, 2}, failRead: 1}, err: "seat t1/soldier-1: ps failed"},
		{name: "the read after the close fails", c: simCase{kinds: [2]simKind{simGone, simNormal}, members: [2]int{1, 2}, failRead: 2}, err: "seat t1/soldier-1: ps failed"},
		{name: "the shared wait's read fails at the first of two seats", c: simCase{members: two, failRead: 3}, err: "seat t1/reviewer-1.r1: ps failed", kills: []int{-200, 200},
			stop: "t1/soldier-1 is stopped…the stop of t1/reviewer-1.r1 failed after its pane closed"},
		{name: "the seat exits slowly on the hangup", c: simCase{kinds: [2]simKind{simGone, simNormal}, members: [2]int{1, 1}, evs: []simEv{{4, simExit, 200}}}},
		{name: "the seat ignores the hangup", c: simCase{members: two}, kills: []int{-100, 100, -200, 200}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, n, unended, err := check(t, w, tc.c)
			want(t, err, tc.err)
			if !slices.Equal(s.kills, tc.kills) {
				t.Fatalf("kills %v, want %v", s.kills, tc.kills)
			}
			if tc.stop != "" {
				ss := map[string]*taskdir.Seat{simNames[0]: {}, simNames[1]: {}}
				want(t, w.tk.unkilled(StopOpts{}, ss, n, unended, err), tc.stop)
			}
		})
	}
	kinds := []simKind{simNormal, simGone, simForeign, simRefused, simInit, simMember}
	// events lists every event at each tick on each pid seats of ma and mb members hold, or the
	// first fork takes.
	events := func(ma, mb int) []simEv {
		var evs []simEv
		pids := []int{300}
		for m := range max(ma, mb) {
			pids = append(pids, 100+m, 200+m)
		}
		for tick := 1; tick <= 4; tick++ {
			for k := range simEvent(len(simEventNames)) {
				for _, pid := range pids {
					if pid%100 < ma && pid < 200 || pid%100 < mb && pid >= 200 && pid < 300 || pid == 300 {
						evs = append(evs, simEv{tick, k, pid})
					}
				}
			}
		}
		return evs
	}
	for _, a := range kinds {
		for _, b := range kinds {
			t.Run(fmt.Sprintf("one event, kinds %d %d", a, b), func(t *testing.T) {
				t.Parallel()
				w := newSimWorld(t)
				for ma := 1; ma <= 3; ma++ {
					for mb := 1; mb <= 2; mb++ {
						for fk := 1; fk <= 3; fk++ {
							check(t, w, simCase{kinds: [2]simKind{a, b}, members: [2]int{ma, mb}, failKill: fk})
						}
						for fr := 0; fr <= 5; fr++ {
							c := simCase{kinds: [2]simKind{a, b}, members: [2]int{ma, mb}, failRead: fr}
							check(t, w, c)
							for _, e := range events(ma, mb) {
								c.evs = []simEv{e}
								check(t, w, c)
							}
						}
					}
				}
			})
		}
	}
	evs := events(3, 2)
	for part := range 4 {
		t.Run(fmt.Sprintf("two events, part %d", part), func(t *testing.T) {
			t.Parallel()
			w := newSimWorld(t)
			for i := part; i < len(evs); i += 4 {
				for _, e2 := range evs[i:] {
					check(t, w, simCase{members: [2]int{3, 2}, evs: []simEv{evs[i], e2}})
				}
			}
		})
	}
	t.Run("walk", func(t *testing.T) {
		t.Parallel()
		w := newSimWorld(t)
		r := rand.New(rand.NewPCG(1, 2))
		cs := make([]simCase, 3000)
		for i := range cs {
			c := simCase{kinds: [2]simKind{kinds[r.IntN(len(kinds))], kinds[r.IntN(len(kinds))]}, members: [2]int{1 + r.IntN(3), 1 + r.IntN(3)}, failRead: r.IntN(8), failKill: r.IntN(6)}
			for range r.IntN(5) {
				c.evs = append(c.evs, simEv{1 + r.IntN(4), simEvent(r.IntN(len(simEventNames))), []int{100, 101, 102, 200, 201, 202, 300, 301}[r.IntN(8)]})
			}
			slices.SortStableFunc(c.evs, func(x, y simEv) int { return x.tick - y.tick })
			cs[i] = c
		}
		// Cases run grouped by the idents they record, so each group writes them once.
		slices.SortStableFunc(cs, func(x, y simCase) int {
			return cmp.Compare(x.ident(0).PID*2+x.ident(1).PID, y.ident(0).PID*2+y.ident(1).PID)
		})
		for _, c := range cs {
			check(t, w, c)
		}
	})
}
