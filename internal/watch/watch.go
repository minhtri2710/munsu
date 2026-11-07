// Package watch is the watcher: it routes mail, rings doorbells, consumes hand-ins and
// seat requests, runs review rounds and plugin hooks, and watches the panes.
package watch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

const (
	filePoll = time.Second
	panePoll = beat.Interval
	// logCap is the size at which watch.log moves to watch.log.1, replacing the one before.
	logCap = 1 << 20
	// workers is how many jobs run off the pass at once. Each may wait up to a hook's 60s or on
	// git, so four leave room for other tasks while three hooks hang, and cap what the watcher
	// forks at once.
	workers = 4
)

// sys is what the watcher reaches past its home: its clocks, the process table, its log and the
// signals its plugin runs meet.
type sys struct {
	now, stamp func() time.Time
	sleep      func(time.Duration)
	probe      func(pid int) (proc.Ident, error)
	log        *log.Logger
	runner     *plugin.Runner
}

func realSys() *sys {
	return &sys{now: time.Now, stamp: time.Now, sleep: time.Sleep, probe: proc.Probe, log: log.Default(), runner: plugin.CallerRunner()}
}

// watcher is one watcher run's memory: doorbell ladders, done backoffs, seat generations and
// the refusals already logged. All of it is rebuilt from files after a restart. mu guards it: a
// pass holds it, and so does a job, except while it waits off it. Nothing waits on a task flock
// while it holds mu.
type watcher struct {
	mu     sync.Mutex
	ctx    context.Context // Run's, which its hooks run under
	e      task.Env
	sys    *sys
	log    func(string)
	logged map[key]string // each logged key, to the id of the task it is about, or ""
	bells  map[string]*bell
	undel  map[string]time.Time
	backs  map[string]*backoff
	seen   map[string]*seen
	leads  map[[2]string]leadQuiet // each lead pane's proven screen, by host and lead tag
	sent   map[string][]time.Time  // each seat's capped sends in the last minute
	shown  map[string]string       // each sidebar value last sent
	noted  string                  // watch.needs as last read or written
	posted time.Time               // the mtime of the last notice posted
	// view is the config.yaml bytes w.e.Config and w.e.Plugins came from; viewed is false
	// until the first pass reads them.
	view   []byte
	viewed bool
	jobs   *pool
	busy   map[key]bool // what each queued or running job acts on
	paned  time.Time    // when the running pane pass started
	// recovered is each task id's uuid whose crash-recovery step ran; blocked, when the pass first
	// found each task's flock held in its current streak.
	recovered map[string]string
	blocked   map[string]time.Time
	// refused is each refused plugin notice logged, as logged is; rmu guards it, not mu, since
	// task code hands refusals to Env.Refused both under mu and off it.
	rmu     sync.Mutex
	refused map[string]string
}

func newWatcher(ctx context.Context, e task.Env, s *sys) *watcher {
	w := &watcher{ctx: ctx, e: e, sys: s, log: func(line string) { s.log.Print(line) }, logged: map[key]string{}, bells: map[string]*bell{},
		undel: map[string]time.Time{}, backs: map[string]*backoff{}, seen: map[string]*seen{}, leads: map[[2]string]leadQuiet{}, sent: map[string][]time.Time{}, shown: map[string]string{},
		jobs: &pool{slots: make(chan struct{}, workers), queue: map[string][]func(){}}, busy: map[key]bool{}, recovered: map[string]string{}, blocked: map[string]time.Time{},
		refused: map[string]string{}}
	w.e.Refused = func(t *task.Task, r task.Routed) { w.refuse(t, r, false) }
	return w
}

// refuse logs refused plugin notice r of task t once per t's uuid and r's Class, whichever hook
// or seat request ran it; kept keeps that past t's memory, so a retried stop apply of a stopped
// task logs it once.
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

// pool runs jobs off the pass, at most workers at once, and each key's jobs one at a time in the
// order they were queued.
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
		p.queue[key] = q[1:]
		p.mu.Unlock()
		p.slots <- struct{}{}
		q[0]()
		<-p.slots
		p.all.Done()
	}
}

// Wait returns once every job, and every job those queued, has run.
func (p *pool) Wait() { p.all.Wait() }

// key names what a job acts on, and what a once logs about: a kind, and what of.
type key struct{ kind, of string }

// hostJob is the queue key of host name's jobs.
func hostJob(name string) string { return "host " + name }

// pollKey is what a poll of seat s of t acts on.
func pollKey(t *task.Task, s string) key { return key{"poll", seatTag(t, s)} }

// seatTag is seat s of t as <task>/<seat>.
func seatTag(t *task.Task, s string) string { return t.ID + "/" + s }

// seenKey keys what the watcher keeps of generation gen of seat tag: its seen and its sidebar
// value.
func seenKey(tag string, gen int) string { return fmt.Sprintf("%s.%d", tag, gen) }

// job queues f, which runs holding mu, on queue, unless a job that acts on what is queued
// or running. A job that starts after Run's ctx ended runs nothing, as the next watcher redoes it
// from disk: panes, gc, tick and a host's polls, rings and sidebar values run on its passes,
// retire once it finds the notice acked, a hand-in's worker or done once it finds the hand-in
// unanswered in handin/, a round's tally once it finds the round open and decided, and replay
// once it finds the Acting record. A consumed request's act or refusal, and a stopped task's ring
// of its record's lead inbox, which no watcher redoes, are queued by must instead.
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

// busyWhile runs f, which acts on what, unless a job that acts on it is queued or running.
func (w *watcher) busyWhile(what key, f func()) {
	if w.busy[what] {
		return
	}
	w.busy[what] = true
	defer delete(w.busy, what)
	f()
}

// off runs f, a hook, git or a seat action, without mu, so passes and other jobs go on while it
// waits. f reads no watcher memory, w.e included: the pass reloads it.
func (w *watcher) off(f func()) {
	w.mu.Unlock()
	defer w.mu.Lock()
	f()
}

// End is why Run returned.
type End int

const (
	// Held: another watcher holds watch.lock, so no pass ran.
	Held End = iota
	// Ran: the one pass of once ran, or a pass failed.
	Ran
	// Stopped: ctx ended, so it stopped after its jobs.
	Stopped
)

// Run is munsu watch, which never exits on its own: it holds watch.lock and polls
// files every 1s and panes and tick hooks every 30s. once runs one pass, or none while another
// holds watch.lock; otherwise it waits for that lock. Once ctx ends it finishes its pass, its
// running jobs and the acts and refusals of requests it consumed, and returns; its other queued
// jobs run nothing, leaving their work on disk for the next watcher. ctx's end cuts the plugin
// calls of its other jobs and of recover's stops; a consumed request's act runs its own to their
// end or their hook's timeout. It takes its plugin runner's Signals itself, each ending ctx. Every return
// after it writes watch.pid removes it before it frees watch.lock, so a successor's pid is never
// removed. It creates the home's root first. The watcher a service runs, named in e's env, then
// logs to watch.log, as does a crash.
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
		if err := logTo(h, s.log); err != nil {
			return Held, err
		}
	}
	lk, err := os.OpenFile(h.WatchLock(), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return Held, err
	}
	defer store.Unflock(lk)
	Stamp(s.log)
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
			if n, ok := beat.Holder(h); ok {
				pid = strconv.Itoa(n)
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
	w := newWatcher(ctx, e, s)
	w.e.Warn = func(s string) { w.log("warning: " + s) }
	defer func() {
		if err := os.Remove(h.WatchPID()); err != nil {
			w.log(err.Error())
		}
	}()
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
	var next time.Time
	for {
		loaded := w.reload()
		t := s.now()
		beating := !t.Before(next)
		if beating {
			next = t.Add(panePoll)
			rotate(h, s.log)
		}
		if loaded {
			if b.Ready.IsZero() {
				w.recover()
			}
			w.files()
			if beating {
				w.panes()
			}
		}
		// The beat after the first pass on a loaded config.yaml marks the watcher ready.
		if ready := loaded && b.Ready.IsZero(); beating || ready {
			b.Time = s.now()
			if ready {
				b.Ready = b.Time
			}
			if err := store.WriteYAML(h.WatchBeat(), b); err != nil {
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
		s.sleep(filePoll)
	}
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
	data, err := os.ReadFile(h.Config())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return w.unloaded(err)
	}
	if w.viewed && bytes.Equal(data, w.view) {
		return w.loaded()
	}
	c, err := config.Parse(h, data)
	if err != nil {
		return w.unloaded(err)
	}
	w.e.Config, w.e.Plugins, w.view, w.viewed = c, plugin.Open(h, c, w.e.Environ, w.sys.runner), data, true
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
	w.once("", key{"config", err.Error()}, fmt.Sprintf("config.yaml does not load: %v; the watcher acts on nothing until it does; fix it with munsu config edit --file PATH, PATH holding the whole fixed file, or with munsu config edit --editor, then run munsu check", err))
	return false
}

func openLog(h store.Home) (*os.File, error) {
	return os.OpenFile(h.WatchLog(), os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
}

// logTo points l, and a crash, at watch.log, where the watcher a service runs logs.
func logTo(h store.Home, l *log.Logger) error {
	out, err := openLog(h)
	if err != nil {
		return err
	}
	l.SetOutput(out)
	debug.SetCrashOutput(out, debug.CrashOptions{})
	return nil
}

// rotate moves watch.log to watch.log.1 once it holds logCap bytes, replacing the one before,
// when the watcher logs to it through l, as a service's watcher does; then l logs, and a crash
// writes, to a new watch.log.
func rotate(h store.Home, l *log.Logger) {
	p := h.WatchLog()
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
		next, err = openLog(h)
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

// Stamp sets l to write watch.log lines, stamped in UTC like the notices, and returns it.
func Stamp(l *log.Logger) *log.Logger {
	l.SetFlags(log.LstdFlags | log.LUTC)
	return l
}

// once logs a refusal the first time it is seen, not on every poll; id is the task it is about,
// "" for none.
func (w *watcher) once(id string, k key, msg string) {
	if _, ok := w.logged[k]; !ok {
		w.logged[k] = id
		w.log(msg)
	}
}

// tasks loads every live task; one that fails to load is logged once and skipped, and a
// stray is skipped silently. Then the memory of a task no longer in tasks/ is dropped.
func (w *watcher) tasks() []*task.Task {
	ents, _ := os.ReadDir(w.e.Home.Tasks())
	var ts []*task.Task
	live := map[string]bool{}
	for _, d := range ents {
		if !task.IsTask(w.e.Home, d.Name()) {
			continue
		}
		live[d.Name()] = true
		t, err := task.Load(w.e, d.Name())
		if err != nil {
			w.once(d.Name(), key{"load", d.Name()}, err.Error())
			continue
		}
		ts = append(ts, t)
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
	maps.DeleteFunc(w.undel, func(k string, _ time.Time) bool { return gone(k) })
	maps.DeleteFunc(w.sent, func(k string, _ []time.Time) bool { return gone(k) })
	maps.DeleteFunc(w.recovered, func(k, _ string) bool { return gone(k) })
	maps.DeleteFunc(w.blocked, func(k string, _ time.Time) bool { return gone(k) })
	return ts
}

// locked, for a job, runs fn under the task flock after re-checking that tasks/<id> still
// holds k, the task the caller loaded, so a racing stop wins and a later task at the id is left
// alone. It takes a free flock under mu, so a pass's try never finds it held by a job waiting
// for mu, and waits for a held one off mu.
func (w *watcher) locked(k *task.Task, fn func(t *task.Task)) {
	h := w.e.Home
	lk, err := store.TryLockTasks(h, []string{k.ID})
	if errors.Is(err, syscall.EWOULDBLOCK) {
		w.off(func() { lk, err = store.LockTasks(h, []string{k.ID}) })
	}
	if err == nil {
		w.under(lk, k, fn)
	}
}

// try, for the pass, is locked without the wait: while another holds k's flock it runs
// nothing and returns false, so a later pass takes k. A task held for a whole pane poll is
// logged once per streak.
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
	if t, err := task.Load(w.e, k.ID); err == nil && t.UUID == k.UUID {
		fn(t)
	}
}

// same reports that tasks/<id> still holds k, which a stop or a later task at the id ends.
func (w *watcher) same(k *task.Task) bool {
	t, err := task.Load(w.e, k.ID)
	return err == nil && t.UUID == k.UUID
}

// taskDir is tasks/<id> in the watcher's home.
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

// leadBox is the task's lead: the root pane's inbox, or the parent seat's for a child.
func (w *watcher) leadBox(t *task.Task) (box, error) {
	p, s, err := t.LeadBox(w.e)
	return box{p, s}, err
}

// toLead sends a notice to t's lead; a lead that does not load gets none, and the log says so.
func (w *watcher) toLead(t *task.Task, k task.NoticeKey, text string) {
	lb, err := w.leadBox(t)
	if err != nil {
		w.once(t.ID, key{"notice", k.String()}, fmt.Sprintf("notice %s: no lead gets it: %v", k, err))
		return
	}
	w.notice(lb, k, text)
}

// notice is a core notice: post, then the notice hooks when it is first linked into the pane
// lead's inbox.
func (w *watcher) notice(b box, k task.NoticeKey, text string) {
	if w.post(b, k, text) && b.seat == "lead" {
		w.remote(b.t, k, text)
	}
}

// post is task.Post into b's inbox on the watcher's clock, except into a reader of an ended round.
func (w *watcher) post(b box, k task.NoticeKey, text string) (linked bool) {
	if round, ended := b.t.EndedRound(b.seat); ended {
		w.once(b.t.ID, key{"notice", k.String()}, fmt.Sprintf("notice %s to %s not posted: it belongs to ended round %d, which never runs again; the notice is not carried to a new round", k, b.addr(), round))
		return false
	}
	linked, err := b.t.Post(b.seat, k, text, w.sys.stamp(), &w.posted)
	if err != nil {
		w.log(fmt.Sprintf("notice %s to %s: %v", k, b.addr(), err))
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
	ctx, plugins := w.ctx, w.e.Plugins
	active := plugins.Active(t.Project)
	if len(active) == 0 || !k.Kind.Hooks() {
		os.Remove(mark)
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
		os.Remove(mark)
		return
	}
	c := plugin.Call{Hook: hook.Notice, Event: hook.Notice.Event(t.UUID, k.String()), Project: t.Project,
		Context: map[string]string{"task": k.ID, "project": about.Project, "seat": seat, "kind": k.Kind.String(), "key": k.String(), "seat_text": esc.Strip(text)}}
	if err = os.Mkdir(t.Dir().Hooks(), 0o700); err == nil || errors.Is(err, fs.ErrExist) {
		err = store.WriteFile(mark, []byte(text), 0o600)
	}
	if err != nil {
		w.log(fmt.Sprintf("notice %s: a restart does not run its hooks again: %v", k, err))
	}
	w.jobs.Go("notice "+t.UUID, func() {
		cut := false
		for _, r := range plugins.Run(ctx, active, c) {
			cut = cut || ctx.Err() != nil && errors.Is(r.Failed, context.Canceled)
			if r.Failed != nil {
				w.sys.log.Print(r.Failed)
			} else if r.Refuse != "" {
				w.sys.log.Printf("plugin %s notice %s: %s", r.Plugin, k, esc.Strip(r.Refuse))
			}
		}
		if !cut {
			os.Remove(mark)
		}
	})
}
