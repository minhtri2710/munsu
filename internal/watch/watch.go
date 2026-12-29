package watch

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"os/signal"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/schedule"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/sdk"
)

const (
	filePoll   = time.Second
	flockRetry = 15 * time.Millisecond
	panePoll   = beat.Interval
	logCap     = 1 << 20
	// workers is how many jobs run off the pass at once. Enough concurrency so headless launches
	// and hooks across many active tasks do not serialize behind a small pool.
	workers = 64
)

var idleBackoff = [...]time.Duration{filePoll, 2 * time.Second, 5 * time.Second, 15 * time.Second}

type sys struct {
	now, stamp       func() time.Time
	awake            func() time.Duration // the monotonic clock, which stops while the machine sleeps
	sleep            func(time.Duration)
	useWaker         bool
	tipWait, gitWait time.Duration
	probe            func(pid int) (proc.Ident, error)
	log              *log.Logger
	runner           *plugin.Runner
	startSchedule    schedule.Starter
}

func realSys() *sys {
	start := time.Now()
	return &sys{now: time.Now, stamp: time.Now, awake: func() time.Duration { return time.Since(start) }, sleep: time.Sleep, useWaker: true, tipWait: tipWait, gitWait: gitWait, probe: proc.Probe, log: log.Default(), runner: plugin.CallerRunner()}
}

// watcher is one watcher run's memory: doorbell ladders, done backoffs, seat generations and
// the refusals already logged. All of it is rebuilt from files after a restart. mu guards it: a
// pass holds it, and so does a job, except while it waits off it. Nothing waits on a task flock
// while it holds mu.
type watcher struct {
	mu     sync.Mutex
	ctx    context.Context
	e      task.Env
	sys    *sys
	log    func(string)
	logged map[key]string // each logged key, to the id of the task it is about, or ""
	bells  map[string]*bell
	undel  map[string]time.Time
	backs  map[string]*backoff
	// waits is each pending hand-in, by its file, whose round a budget refused.
	budgetWaits map[string]*task.BudgetWait
	seen        map[string]*seen
	leads       map[[2]string]leadQuiet // each lead pane's proven screen, by host and lead tag
	sent        map[string][]time.Time  // each seat's capped sends in the last minute
	shown       map[string]string       // each seat's sidebar value last sent, by seenKey
	needs       map[string]string       // each host's sidebar count last sent, by host
	hmu         sync.Mutex              // guards hosts and hostsNew, so the beat waits for no job that holds mu
	hosts       map[string]beat.Host    // each pane host in use, as reach last found it
	hostsNew    bool                    // hosts says something the last beat did not
	noted       string                  // watch.needs as last read or written
	posted      time.Time               // the mtime of the last notice posted or hand-in answered
	unsent      []unsent                // each notice whose write failed, in order
	naps        []nap                   // napped; wall and awake are both clocks as it last compared them
	wall        time.Time
	awake       time.Duration
	paid        map[string]paidRound // each task's round payRound moved, by task id
	// view is the config.yaml bytes w.e.Config and w.e.Plugins came from; viewed is false
	// until the first pass reads them. viewStamp/viewExist memoize config.yaml's stat so idle
	// passes skip opening and reading it when unchanged.
	view      []byte
	viewed    bool
	viewStamp store.Stamp
	viewExist bool
	memo      *memo
	jobs      *pool
	busy      map[key]bool    // what each queued or running job acts on
	owed      map[string]bool // each seat, by tag, a pane pass owes a full poll, as another poll of it ran or its flock was held
	starting  map[string]int  // in-flight headless-start jobs per task ID
	paned     time.Time       // when the running pane pass started
	born      time.Time       // when this watcher was made
	active    bool            // set during a pass when any task/seat has live work, open round, or queued mail
	// recovered is each task id's uuid whose crash-recovery step ran; blocked, when the pass first
	// found each task's flock held in its current streak.
	recovered map[string]string
	blocked   map[string]time.Time
	// uuids is each live task id's uuid as a pass last loaded it: a new uuid at the id drops what
	// the watcher kept of the task before it.
	uuids map[string]string
	// taskSnap caches each live task by its task.yaml+layout.yaml Stamps across rapid wake passes
	// (even before store.Racy settles) so a 50-100 task burst does not re-parse every unchanged
	// task's YAML on every wake. Any write to task.yaml or layout.yaml changes its Stamp.
	taskSnap map[string]memoTask
	// seatSnap caches each seat's decoded seat.yaml and ident by their Stamps across rapid wake
	// passes (even before store.Racy settles) to avoid redundant YAML decoding on every wake.
	seatSnap map[string]seatCache
	// refused is each refused plugin notice logged, as logged is; rmu guards it, not mu, since
	// task code hands refusals to Env.Refused both under mu and off it.
	rmu     sync.Mutex
	refused map[string]string
	// runEnded is set once run returns; emu guards it. A headless run outlives the watcher that
	// started it, so its reaper wakes the watcher only while that watcher runs.
	emu      sync.Mutex
	runEnded bool
}

func newWatcher(ctx context.Context, e task.Env, s *sys) *watcher {
	w := &watcher{ctx: ctx, e: e, sys: s, log: func(line string) { s.log.Print(line) }, logged: map[key]string{}, bells: map[string]*bell{},
		undel: map[string]time.Time{}, backs: map[string]*backoff{}, budgetWaits: map[string]*task.BudgetWait{}, seen: map[string]*seen{}, leads: map[[2]string]leadQuiet{}, sent: map[string][]time.Time{}, shown: map[string]string{}, needs: map[string]string{}, hosts: map[string]beat.Host{},
		jobs: &pool{slots: make(chan struct{}, workers), queue: map[string][]func(){}}, busy: map[key]bool{}, owed: map[string]bool{}, starting: map[string]int{}, recovered: map[string]string{}, blocked: map[string]time.Time{}, uuids: map[string]string{},
		taskSnap: map[string]memoTask{}, seatSnap: map[string]seatCache{}, refused: map[string]string{}, memo: newMemo(), born: s.now(),
		wall: s.now().Round(0), awake: s.awake(), paid: map[string]paidRound{}}
	w.e.Refused = func(t *task.Task, r task.Routed) { w.refuse(t, r, false) }
	return w
}

// kept keeps r's log past t's memory, so a retried stop apply of a stopped task logs it once.
func (w *watcher) refuse(t *task.Task, r task.Routed, kept bool) {
	id := t.ID
	if kept {
		id = ""
	}
	w.rmu.Lock()
	defer w.rmu.Unlock()
	k := t.UUID + " " + r.Class
	if _, ok := w.refused[k]; !ok {
		w.refused[k] = id
		w.log(r.Refused)
	}
}

type pool struct {
	mu    sync.Mutex
	slots chan struct{}
	queue map[string][]func()
	all   sync.WaitGroup
}

func (p *pool) Go(key string, f func()) {
	p.all.Add(1)
	p.mu.Lock()
	q, draining := p.queue[key]
	p.queue[key] = append(q, f)
	p.mu.Unlock()
	if !draining {
		go p.drain(key)
	}
}

func (p *pool) drain(key string) {
	for {
		p.mu.Lock()
		q := p.queue[key]
		if len(q) == 0 {
			delete(p.queue, key)
			p.mu.Unlock()
			return
		}
		f := q[0]
		q[0] = nil
		p.queue[key] = q[1:]
		p.mu.Unlock()
		p.slots <- struct{}{}
		f()
		<-p.slots
		p.all.Done()
	}
}

func (p *pool) Wait() { p.all.Wait() }

type key struct{ kind, of string }

func hostJob(name string) string { return "host " + name }

func pollKey(t *task.Task, s string) key { return key{"poll", seatTag(t, s)} }

func seatTag(t *task.Task, s string) string { return t.ID + "/" + s }

func seenKey(tag string, gen int) string { return fmt.Sprintf("%s.%d", tag, gen) }

// A job that starts after Run's ctx ended runs nothing, as the next watcher redoes it from disk:
// panes, gc, tick and a host's polls, rings and sidebar values run on its passes, retire once it
// finds the notice acked, a hand-in's worker or done once it finds the hand-in unanswered in
// handin/, a round's tally once it finds the round open and decided, and replay once it finds the
// Acting record. A consumed request's act or refusal, and a stopped task's ring of its record's
// lead inbox, which no watcher redoes, are queued by must instead.
func (w *watcher) job(queue string, what key, f func()) {
	if what != (key{}) {
		if w.busy[what] {
			return
		}
		w.busy[what] = true
	}
	w.jobs.Go(queue, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		defer delete(w.busy, what)
		if w.ctx.Err() == nil {
			f()
		}
	})
}

// must queues f, which runs holding mu, on queue, and runs it even after Run's ctx ended:
// a consumed request's act, whose plugin calls ctx's end does not cut, or its refusal, which the
// next watcher would answer "interrupted", and afterStop's ring of a stopped root task's lead,
// bounded by callWait.
func (w *watcher) must(queue string, f func()) {
	w.jobs.Go(queue, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		f()
	})
}

// busyWhile runs f as what's one job, or reports false when another job acts on what.
func (w *watcher) busyWhile(what key, f func()) bool {
	if w.busy[what] {
		return false
	}
	w.busy[what] = true
	defer delete(w.busy, what)
	f()
	return true
}

// off runs f, a hook, git or a seat action, without mu, so passes and other jobs go on while it
// waits. f reads no watcher memory, w.e included: the pass reloads it.
// Called while holding a task flock, it lets a pass run meanwhile that finds that flock held and
// only routes and rings that task until the flock is free.
func (w *watcher) off(f func()) {
	w.mu.Unlock()
	defer w.mu.Lock()
	f()
}

type End int

const (
	// Held: another watcher holds watch.lock, so no pass ran.
	Held End = iota
	// Ran: the one pass of once ran, or a pass failed.
	Ran
	// Stopped: ctx ended, so it stopped after its jobs.
	Stopped
)

// Run is munsu watch, which never exits on its own. Once ctx ends it finishes its pass, its
// running jobs and the acts and refusals of requests it consumed, and returns; its other queued
// jobs run nothing, leaving their work on disk for the next watcher. ctx's end cuts the plugin
// calls of its other jobs and of recover's stops; a consumed request's act runs its own to their
// end or their hook's timeout. Every return after it writes watch.pid removes it before it frees
// watch.lock, so a successor's pid is never removed.
func Run(ctx context.Context, e task.Env, once bool) (End, error) {
	return serve(ctx, e, realSys(), once)
}

func serve(ctx context.Context, e task.Env, s *sys, once bool) (End, error) {
	ctx, stop := signal.NotifyContext(ctx, s.runner.Signals()...)
	defer stop()
	return run(ctx, e, s, once)
}

func run(ctx context.Context, e task.Env, s *sys, once bool) (End, error) {
	h := e.Home
	if err := os.MkdirAll(h.Root, 0o700); err != nil {
		return Held, err
	}
	svc, _ := store.LookupEnv(e.Environ, beat.ServiceEnv)
	if svc != "" {
		if err := LogTo(h.WatchLog(), s.log); err != nil {
			return Held, err
		}
	}
	lk, err := os.OpenFile(h.WatchLock(), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return Held, err
	}
	defer store.Unflock(lk)
	s.log.SetFlags(log.LstdFlags)
	for waited := false; ; s.sleep(filePoll) {
		err := exclusive(ctx, lk, s.sleep)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return Held, err
		}
		if once || ctx.Err() != nil {
			return Held, nil
		}
		if !waited {
			waited = true
			pid := "unknown"
			if n, ok, err := beat.Holder(h); ok {
				pid = strconv.Itoa(n)
			} else if err != nil {
				pid += ": " + err.Error()
			}
			s.log.Printf("another watcher (pid %s) holds %s; this one waits for it", pid, h.WatchLock())
		}
	}
	id, err := s.probe(os.Getpid())
	if err != nil {
		return Ran, err
	}
	if err := store.WriteFile(h.WatchPID(), []byte(strconv.Itoa(id.PID)+"\n"), 0o600); err != nil {
		return Ran, err
	}
	wctx, wcancel := context.WithCancel(ctx)
	w := newWatcher(wctx, e, s)
	w.e.Warn = func(s string) { w.log("warning: " + s) }
	defer wcancel()
	defer func() {
		if err := os.Remove(h.WatchPID()); err != nil {
			w.log(err.Error())
		}
		w.emu.Lock()
		w.runEnded = true
		w.emu.Unlock()
	}()
	// Wait for all in-flight and must jobs before removing watch.pid and releasing watch.lock,
	// even on an error return such as a failed watch.beat write.
	defer w.jobs.Wait()
	// The first beat follows only the self probe and watch.pid, before the config and plugin load
	// and the first pass, so ls and doctor, which judge the watcher by its beat and take no lock,
	// read a starting watcher as starting.
	b := beat.Beat{Ident: id, Time: s.now(), Service: svc}
	exe, err := os.Executable()
	if err == nil {
		b.Exe, err = beat.ExeOf(exe)
	}
	if err != nil {
		return Ran, err
	}
	if err := store.WriteYAML(h.WatchBeat(), b); err != nil {
		return Ran, err
	}
	w.log(fmt.Sprintf("watcher pid %d started (%s)%s", id.PID, exe, map[bool]string{true: " for service " + b.Service}[b.Service != ""]))
	var wk *waker
	if s.useWaker {
		wk = newWaker(ctx, h)
		defer wk.close()
	}
	var next time.Time
	idleStep := 0
	for {
		if wk != nil {
			wk.mark()
		}
		loaded := w.reload()
		t := s.now()
		beating := !t.Before(next)
		if beating {
			next = t.Add(panePoll)
			Rotate(h.WatchLog(), s.log)
		}
		active, contended := false, false
		if loaded {
			if b.Ready.IsZero() {
				w.recover()
			}
			active, contended = w.files()
			if beating {
				w.panes()
				w.schedules()
				w.reach()
			}
		}
		hosts, fresh := w.reached()
		if ready := loaded && b.Ready.IsZero(); beating || ready || fresh {
			b.Time, b.Hosts = s.now(), hosts
			if ready {
				b.Ready = b.Time
			}
			if err := store.WriteYAML(h.WatchBeat(), b); err != nil {
				wcancel()
				return Ran, err
			}
		}
		if once {
			w.jobs.Wait()
			return Ran, nil
		}
		if ctx.Err() != nil {
			w.log(fmt.Sprintf("watcher pid %d stops: %v", id.PID, context.Cause(ctx)))
			w.jobs.Wait()
			return Stopped, nil
		}
		if wk != nil {
			if active {
				idleStep = 0
			}
			wait := idleBackoff[idleStep]
			if contended && flockRetry < wait {
				wait = flockRetry
			}
			if rem := next.Sub(s.now()); rem < wait {
				wait = rem
			}
			if wk.wait(ctx, wait) {
				idleStep = 0
			} else if !active && idleStep < len(idleBackoff)-1 {
				idleStep++
			}
		} else {
			s.sleep(filePoll)
		}
	}
}

// reach asks each pane host a project uses to answer, each on a queue of its own, so a slow one
// holds up neither the beat nor a poll. The beat keeps a refusal's text alone: any other error may
// hold a path, so only the log has it. A name munsu does not know is left out, which bounds the beat.
func (w *watcher) reach() {
	w.mu.Lock()
	defer w.mu.Unlock()
	used := map[string]bool{}
	for p := range w.e.Config.Projects {
		if n := w.e.Config.Host(p); slices.Contains(pane.Hosts, n) {
			used[n] = true
		}
	}
	w.hmu.Lock()
	maps.DeleteFunc(w.hosts, func(n string, _ beat.Host) bool { return !used[n] })
	w.hmu.Unlock()
	for n := range used {
		w.job("reach "+n, key{"reach", n}, func() {
			open := w.e.Host
			var err error
			w.off(func() {
				var h pane.Host
				if h, err = open(n); err == nil && h.Can().Reach != nil {
					err = h.Can().Reach()
				}
			})
			got, k := beat.Host{At: w.sys.now()}, key{"reach", n}
			if r, ok := errors.AsType[*refusal.Refusal](err); ok || err == nil {
				if ok {
					got.Why, got.Step = r.Why, r.Step
				}
				delete(w.logged, k)
			} else {
				got.Why, got.Step = "pane host "+n+" cannot be used", "read the watcher's log"
				w.once("", k, "pane host "+n+": "+err.Error())
			}
			w.hmu.Lock()
			defer w.hmu.Unlock()
			old, ok := w.hosts[n]
			w.hostsNew = w.hostsNew || !ok || old.Why != got.Why || old.Step != got.Step
			w.hosts[n] = got
		})
	}
}

// reached is what reach found, and whether the last beat lacks it.
func (w *watcher) reached() (map[string]beat.Host, bool) {
	w.hmu.Lock()
	defer w.hmu.Unlock()
	fresh := w.hostsNew
	w.hostsNew = false
	return maps.Clone(w.hosts), fresh
}

// exclusive takes lk's flock without blocking. A LOCK_SH that holds beside a refused LOCK_EX
// proves no watcher holds lk, only a transient LOCK_SH of a readiness probe or a starting
// watcher's exclusive, so it tries again shortly, until ctx ends.
func exclusive(ctx context.Context, lk *os.File, sleep func(time.Duration)) error {
	fd := int(lk.Fd())
	for {
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) || ctx.Err() != nil {
			return err
		}
		if err := syscall.Flock(fd, syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
			return err
		}
		if err := syscall.Flock(fd, syscall.LOCK_UN); err != nil {
			return err
		}
		sleep(10 * time.Millisecond)
	}
}

// reload reads config.yaml at the start of a pass and, when its bytes differ from the ones the
// view came from, replaces the config and the plugin host with ones parsed from them, so a
// `plugin enable` or `config edit` after the watcher started is acted on. A file
// that does not load is logged once per distinct error until it loads again, which is logged
// too, and the pass does nothing else: it never falls back to the old view.
func (w *watcher) reload() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	h := w.e.Home
	now := w.memo.clock()
	var st store.Stamp
	var exist, statOK bool
	if fi, err := os.Lstat(h.Config()); err == nil && fi.Mode().IsRegular() {
		st, exist, statOK = store.StampOf(fi), true, true
		if w.viewed && w.viewExist && w.viewStamp == st {
			return w.loaded()
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		exist, statOK = false, true
		if w.viewed && !w.viewExist {
			return w.loaded()
		}
	}
	data, err := config.ReadFile(h)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.viewed = false
		return w.unloaded(err)
	}
	if w.viewed && bytes.Equal(data, w.view) {
		if statOK && (!exist || st.Settled(now)) {
			w.viewStamp, w.viewExist = st, exist
		} else {
			w.viewStamp = store.Stamp{}
		}
		return w.loaded()
	}
	c, err := config.Parse(h, data)
	if err != nil {
		w.viewed = false
		return w.unloaded(err)
	}
	w.e.Config, w.e.Plugins, w.view, w.viewed = c, plugin.Open(h, c, w.e.Environ, w.sys.runner), data, true
	if statOK && (!exist || st.Settled(now)) {
		w.viewStamp, w.viewExist = st, exist
	} else {
		w.viewStamp = store.Stamp{}
	}
	return w.loaded()
}

// loaded logs the first pass whose config.yaml loads after one that did not, and forgets the
// errors logged, so a later break logs again even with the same error.
func (w *watcher) loaded() bool {
	n := len(w.logged)
	maps.DeleteFunc(w.logged, func(k key, _ string) bool { return k.kind == "config" })
	if len(w.logged) < n {
		w.log("config.yaml loads again")
	}
	return true
}

func (w *watcher) unloaded(err error) bool {
	w.once("", key{"config", err.Error()}, fmt.Sprintf("config.yaml does not load: %v; the watcher acts on nothing until it does; %s", err, task.FixConfig))
	return false
}

func openLog(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
}

// LogTo sends what l logs, and a crash, to a service's log at path.
func LogTo(path string, l *log.Logger) error {
	out, err := openLog(path)
	if err != nil {
		return err
	}
	l.SetOutput(out)
	debug.SetCrashOutput(out, debug.CrashOptions{})
	return nil
}

// Rotate moves the log at p, which l writes, to p.1 once it is over logCap.
func Rotate(p string, l *log.Logger) {
	out, ok := l.Writer().(*os.File)
	fi, err := os.Lstat(p)
	if !ok || err != nil || fi.Size() < logCap {
		return
	}
	if oi, err := out.Stat(); err != nil || !os.SameFile(oi, fi) {
		return
	}
	next, err := (*os.File)(nil), os.Rename(p, p+".1")
	if err == nil {
		next, err = openLog(p)
	}
	if err != nil {
		l.Printf("rotate %s: %v", p, err)
		return
	}
	l.SetOutput(next)
	debug.SetCrashOutput(next, debug.CrashOptions{})
	if out != os.Stderr {
		out.Close()
	}
}

// event appends ev to t's journal at the watcher's clock; a journal it cannot write is logged
// once per task and kind.
func (w *watcher) event(t *task.Task, ev taskdir.Event) {
	ev.Time = w.sys.now()
	if _, err := w.taskDir(t.ID).AppendEvent(ev); err != nil {
		w.once(t.ID, key{"event " + ev.Kind, t.ID}, fmt.Sprintf("task %s: event %s: %v", t.ID, ev.Kind, err))
	}
}

// id is the task k is about, "" for none.
func (w *watcher) once(id string, k key, msg string) {
	if _, ok := w.logged[k]; !ok {
		w.logged[k] = id
		w.log(msg)
	}
}

// tasks loads every live task and forgets what the watcher holds of any other. ok is false, and
// nothing is forgotten, when tasks/ exists but cannot be read; the caller skips its pass.
func (w *watcher) tasks() (ts []*task.Task, ok bool) {
	ents, err := os.ReadDir(w.e.Home.Tasks())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.once("", key{"tasks", ""}, fmt.Sprintf("%v; the watcher skips its passes until it can read it", err))
		return nil, false
	}
	delete(w.logged, key{"tasks", ""})
	live := map[string]bool{}
	for _, d := range ents {
		name := d.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if dt := d.Type(); dt != 0 {
			if !dt.IsDir() {
				continue
			}
		} else if fi, err := os.Lstat(w.e.Home.Tasks(name)); err != nil || !fi.IsDir() {
			continue
		}
		if at, ok := taskStamps(w.e.Home, name); ok {
			live[name] = true
			if old, hit := w.taskSnap[name]; hit && old.at == at {
				ts = append(ts, old.t.Clone())
				continue
			}
			t, err := w.memo.load(w.e, name)
			if err != nil {
				delete(w.taskSnap, name)
				w.once(name, key{"load", name}, err.Error())
				continue
			}
			w.taskSnap[name] = memoTask{at: at, t: t.Clone()}
			ts = append(ts, t)
			continue
		}
		if !task.IsTask(w.e.Home, name) {
			continue
		}
		live[name] = true
		t, err := w.loadTask(name)
		if err != nil {
			w.once(name, key{"load", name}, err.Error())
			continue
		}
		ts = append(ts, t)
	}
	maps.DeleteFunc(w.uuids, func(id, _ string) bool { return !live[id] })
	maps.DeleteFunc(w.taskSnap, func(id string, _ memoTask) bool { return !live[id] })
	for _, t := range ts {
		if u, ok := w.uuids[t.ID]; ok && u != t.UUID {
			live[t.ID] = false
		}
		w.uuids[t.ID] = t.UUID
	}
	gone := func(k string) bool {
		id, _, _ := strings.Cut(k, "/")
		return !live[id]
	}
	maps.DeleteFunc(w.logged, func(_ key, id string) bool { return id != "" && !live[id] })
	w.rmu.Lock()
	maps.DeleteFunc(w.refused, func(_, id string) bool { return id != "" && !live[id] })
	w.rmu.Unlock()
	maps.DeleteFunc(w.seen, func(k string, _ *seen) bool { return gone(k) })
	maps.DeleteFunc(w.owed, func(k string, _ bool) bool { return gone(k) })
	maps.DeleteFunc(w.undel, func(k string, _ time.Time) bool { return gone(k) })
	maps.DeleteFunc(w.sent, func(k string, _ []time.Time) bool { return gone(k) })
	maps.DeleteFunc(w.recovered, func(k, _ string) bool { return gone(k) })
	maps.DeleteFunc(w.paid, func(k string, _ paidRound) bool { return gone(k) })
	maps.DeleteFunc(w.blocked, func(k string, _ time.Time) bool { return gone(k) })
	maps.DeleteFunc(w.shown, func(k, _ string) bool { return gone(k) })
	maps.DeleteFunc(w.bells, func(k string, _ *bell) bool { return gone(k) })
	maps.DeleteFunc(w.seatSnap, func(k string, _ seatCache) bool { return gone(k) })
	return ts, true
}

// locked, for a job, runs fn under the task flock after re-checking that tasks/<id> still
// holds k, the task the caller loaded, so a racing stop wins and a later task at the id is left
// alone. It takes a free flock under mu, so a pass's try never finds it held by a job waiting
// for mu, and waits for a held one off mu.
func (w *watcher) locked(ctx context.Context, k *task.Task, fn func(t *task.Task)) {
	h := w.e.Home
	if ctx.Err() != nil {
		return
	}
	lk, err := store.TryLockTasks(h, []string{k.ID})
	if errors.Is(err, syscall.EWOULDBLOCK) {
		w.off(func() {
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for errors.Is(err, syscall.EWOULDBLOCK) {
				select {
				case <-ctx.Done():
					err = ctx.Err()
				case <-tick.C:
					lk, err = store.TryLockTasks(h, []string{k.ID})
				}
			}
		})
	}
	if err == nil {
		if ctx.Err() != nil {
			lk.Unlock()
			return
		}
		w.under(lk, k, fn)
	}
}

func (w *watcher) try(k *task.Task, fn func(t *task.Task)) bool {
	lk, err := store.TryLockTasks(w.e.Home, []string{k.ID})
	if errors.Is(err, syscall.EWOULDBLOCK) {
		since, ok := w.blocked[k.ID]
		if !ok {
			since = w.sys.now()
			w.blocked[k.ID] = since
		}
		if w.sys.now().Sub(since) >= panePoll {
			w.once(k.ID, key{"flock", k.ID}, fmt.Sprintf("task %s: its flock has been held since %s; the watcher skips its requests, hand-ins and pane checks until it is free", k.ID, since.UTC().Format(time.RFC3339)))
		}
		return false
	}
	delete(w.blocked, k.ID)
	delete(w.logged, key{"flock", k.ID})
	if err == nil {
		w.under(lk, k, fn)
	}
	return true
}

func (w *watcher) under(lk *store.Lock, k *task.Task, fn func(t *task.Task)) {
	defer lk.Unlock()
	if t, ok := w.live(k); ok {
		fn(t)
	}
}

// taskStamps returns the current Stamps of task id's task.yaml and layout.yaml.
func taskStamps(h store.Home, id string) ([2]store.Stamp, bool) {
	d := task.DirOf(h, id)
	var at [2]store.Stamp
	for i, p := range []string{d.TaskYAML(), d.LayoutYAML()} {
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() {
			return [2]store.Stamp{}, false
		}
		at[i] = store.StampOf(fi)
	}
	return at, true
}

// loadTask loads task id, reusing w.taskSnap while task.yaml and layout.yaml keep their Stamps.
// Unlike w.memo.load, taskSnap does not wait for store.Racy to settle because task.yaml and
// layout.yaml are written atomically via rename (new inode/mtime/ctime) and are immutable during
// task startup bursts.
func (w *watcher) loadTask(id string) (*task.Task, error) {
	at, ok := taskStamps(w.e.Home, id)
	if !ok {
		delete(w.taskSnap, id)
		return w.memo.load(w.e, id)
	}
	if old, hit := w.taskSnap[id]; hit && old.at == at {
		return old.t.Clone(), nil
	}
	t, err := w.memo.load(w.e, id)
	if err == nil {
		w.taskSnap[id] = memoTask{at: at, t: t.Clone()}
	} else {
		delete(w.taskSnap, id)
	}
	return t, err
}

// live is task k as tasks/<id> holds it now; ok is false once a stop or a later task at the id
// replaced it.
func (w *watcher) live(k *task.Task) (t *task.Task, ok bool) {
	t, err := w.loadTask(k.ID)
	return t, err == nil && t.UUID == k.UUID
}

func (w *watcher) same(k *task.Task) bool {
	_, ok := w.live(k)
	return ok
}

func (w *watcher) taskDir(id string) taskdir.Dir { return taskdir.Dir(w.e.Home.Tasks(id)) }

// seatDir is seat s's dir under tasks/<t.ID>, never under t's own dir, which a verify task or a
// moved record changes.
func (w *watcher) seatDir(t *task.Task, s string) taskdir.SeatDir {
	return w.taskDir(t.ID).Seat(s)
}

// box is an inbox: a seat's, or with seat "lead" a root task's lead.
type box struct {
	t    *task.Task
	seat string
}

func (b box) addr() string { return seatTag(b.t, b.seat) }

func (w *watcher) leadBox(t *task.Task) (box, error) {
	p, s, err := t.LeadBox(w.e)
	return box{p, s}, err
}

func (w *watcher) toLead(t *task.Task, k task.NoticeKey, text string) {
	lb, err := w.leadBox(t)
	if err != nil {
		w.once(t.ID, key{"notice", k.String()}, fmt.Sprintf("notice %s: no lead gets it: %v", k, err))
		return
	}
	w.notice(lb, k, text)
}

func (w *watcher) notice(b box, k task.NoticeKey, text string) {
	if w.post(b, k, text) && b.seat == taskdir.Lead {
		w.remote(b.t, k, text)
	}
}

// unsent is a notice post could not write, which each file pass tries again (resend).
type unsent struct {
	b    box
	k    task.NoticeKey
	text string
}

func (w *watcher) unposted(b box, k task.NoticeKey) bool {
	return slices.ContainsFunc(w.unsent, func(u unsent) bool { return u.b.t.UUID == b.t.UUID && u.b.seat == b.seat && u.k.String() == k.String() })
}

// resend posts the unsent notices again, dropping one whose live task is gone or replaced and
// keeping one whose task cannot be read.
func (w *watcher) resend() {
	us := w.unsent
	w.unsent = nil
	for _, u := range us {
		d := w.taskDir(u.b.t.ID)
		t, err := w.loadTask(u.b.t.ID)
		switch {
		case u.b.t.Dir() != d, err == nil && t.UUID == u.b.t.UUID:
			w.notice(u.b, u.k, u.text)
		case err != nil && exists(string(d)):
			w.unsent = append(w.unsent, u)
		}
	}
	w.active = w.active || len(w.unsent) > 0
}

func (w *watcher) post(b box, k task.NoticeKey, text string) (linked bool) {
	if round, ended := b.t.EndedRound(b.seat); ended {
		w.once(b.t.ID, key{"notice", k.String()}, fmt.Sprintf("notice %s to %s not posted: it belongs to ended round %d, which never runs again; the notice is not carried to a new round", k, b.addr(), round))
		return false
	}
	linked, err := b.t.Post(b.seat, k, text, w.sys.stamp(), &w.posted)
	if err != nil {
		w.once(b.t.ID, key{"notice", b.addr() + " " + k.String()}, fmt.Sprintf("notice %s to %s: %v", k, b.addr(), err))
		if !errors.Is(err, fs.ErrNotExist) && !w.unposted(b, k) {
			w.unsent = append(w.unsent, unsent{b, k, text})
		}
	}
	return linked
}

// remote runs the notice hooks for a notice the Human must act on, once, when it is first
// linked into the pane lead's inbox. The key names the task the notice is about, which a
// held or undelivered notice climbs from, live or in the record its stop left, and the seat when
// the kind is a seat's. They run as a job that takes no mu, one at a time per task, so they log
// through sys.log; they fail open. Its marker, hooks/<key> in t's dir holding the text, is
// written as the job is queued, never making that dir, and removed once the hooks end any way
// but cut by ctx's end, before or while they run; the next watcher's recover runs a marked
// notice's hooks again.
func (w *watcher) remote(t *task.Task, k task.NoticeKey, text string) {
	mark := t.Dir().Hook(k.String())
	ctx, e, plugins := w.ctx, w.e, w.e.Plugins
	active := plugins.Active(t.Project)
	if len(active) == 0 || !k.Kind.Hooks() {
		t.Dir().Remove(mark)
		task.SyncDoneHookIndex(e, t.Dir())
		return
	}
	about, err := t, error(nil)
	if k.ID != t.ID {
		about, err = task.LoadAs(w.e, k.ID, k.UUID)
	}
	seat := ""
	if err == nil && k.Kind.Seated() {
		seat = k.Seat
		_, err = about.Layout.SeatRole(seat)
	}
	if err != nil {
		w.log(fmt.Sprintf("notice %s: no hook runs: %v", k, err))
		t.Dir().Remove(mark)
		task.SyncDoneHookIndex(e, t.Dir())
		return
	}
	c := plugin.Call{Hook: hook.Notice, Event: hook.Notice.Event(t.UUID, k.String()), Project: t.Project,
		Context: sdk.NoticeContext{Task: k.ID, Project: about.Project, Seat: seat, Kind: k.Kind.String(), Key: k.String(), NeedsHuman: k.Kind.NeedsHuman(),
			SeatText: esc.Strip(text)}}
	err = cmp.Or(t.Dir().Mkdir(t.Dir().Hooks()), t.Dir().WriteFile(mark, []byte(text), 0o600))
	if err != nil {
		w.log(fmt.Sprintf("notice %s: a restart does not run its hooks again: %v", k, err))
	} else {
		task.SyncDoneHookIndex(e, t.Dir())
	}
	w.jobs.Go("notice "+t.UUID, func() {
		if ctx.Err() != nil {
			return
		}
		cut := false
		for _, r := range plugins.Run(ctx, active, c) {
			cut = cut || ctx.Err() != nil && r.Failed != nil
			if r.Failed != nil {
				w.sys.log.Print(r.Failed)
			} else if r.Refuse != "" {
				w.sys.log.Printf("plugin %s notice %s: %s", r.Plugin, k, r.Refuse)
			}
		}
		if !cut {
			t.Dir().Remove(mark)
			task.SyncDoneHookIndex(e, t.Dir())
		}
	})
}
