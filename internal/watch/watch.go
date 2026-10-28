// Package watch is the watcher (§6): it routes mail, rings doorbells, consumes hand-ins and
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
	"os/exec"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

const (
	filePoll = time.Second
	panePoll = 30 * time.Second
	// logCap is the size at which watch.log moves to watch.log.1, replacing the one before.
	logCap = 1 << 20
	// workers is how many jobs run off the pass at once. Each may wait up to a hook's 60s or on
	// git, so four leave room for other tasks while three hooks hang, and cap what the watcher
	// forks at once.
	workers = 4
)

// binaryVersion is this process's binary version, hashed once.
var binaryVersion = sync.OnceValue(task.BinaryVersion)

// sys is what the watcher reaches past its home: its clocks, the process table, the version of
// its binary, cached and as it is now on disk, a detached start of a successor, and its log.
// released runs after Run frees watch.lock (tests).
type sys struct {
	now, stamp     func() time.Time
	sleep          func(time.Duration)
	probe          func(pid int) (pane.Ident, error)
	version, fresh func() string
	detach         func(store.Home) error
	released       func()
	log            *log.Logger
}

func realSys() *sys {
	return &sys{now: time.Now, stamp: time.Now, sleep: time.Sleep, probe: pane.Probe, version: binaryVersion, fresh: task.BinaryVersion,
		detach: startDetached, released: func() {}, log: log.Default()}
}

// watcher is one watcher run's memory: doorbell ladders, done backoffs, seat generations and
// the refusals already logged. All of it is rebuilt from files after a restart. mu guards it: a
// pass holds it, and so does a job, except while it waits off it. Nothing waits on a task flock
// while it holds mu.
type watcher struct {
	mu     sync.Mutex
	e      task.Env
	sys    *sys
	log    func(string)
	logged map[string]string // each logged key, to the id of the task it is about, or ""
	bells  map[string]*bell
	undel  map[string]time.Time
	backs  map[string]*backoff
	seen   map[string]*seen
	sent   map[string][]time.Time // each seat's capped sends in the last minute
	shown  map[string]string      // each sidebar value last sent
	noted  string                 // watch.needs as last read or written
	posted time.Time              // the mtime of the last notice posted
	// view is the config.yaml bytes w.e.Config and w.e.Plugins came from; viewed is false
	// until the first pass reads them.
	view   []byte
	viewed bool
	jobs   *pool
	busy   map[string]bool // what each queued or running job acts on
	// recovered is each task id's uuid whose §5 Recovery 6 step ran; blocked, when the pass first
	// found each task's flock held in its current streak.
	recovered map[string]string
	blocked   map[string]time.Time
	// refused is each refused plugin notice logged, as logged is; rmu guards it, not mu, since
	// task code hands refusals to Env.Refused both under mu and off it.
	rmu     sync.Mutex
	refused map[string]string
}

func newWatcher(e task.Env, s *sys) *watcher {
	w := &watcher{e: e, sys: s, log: func(line string) { s.log.Print(line) }, logged: map[string]string{}, bells: map[string]*bell{},
		undel: map[string]time.Time{}, backs: map[string]*backoff{}, seen: map[string]*seen{}, sent: map[string][]time.Time{}, shown: map[string]string{},
		jobs: &pool{slots: make(chan struct{}, workers), queue: map[string][]func(){}}, busy: map[string]bool{}, recovered: map[string]string{}, blocked: map[string]time.Time{},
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

// job queues f, which runs holding mu, on key's queue, unless a job that acts on what is queued
// or running.
func (w *watcher) job(key, what string, f func()) {
	if what != "" {
		if w.busy[what] {
			return
		}
		w.busy[what] = true
	}
	w.jobs.Go(key, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		defer delete(w.busy, what)
		f()
	})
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
	// Idle: no task was live, so it exited.
	Idle
	// Handover: its executable changed, so it exited and a successor of the new binary started.
	Handover
)

// Run is munsu watch: it holds watch.lock and polls files every 1s and panes and tick hooks every 30s. once runs one pass. Otherwise it
// returns after the first pass that began with tasks/ idle, once its notice hooks are done and
// tasks/ is still idle, or after the pass whose beat found its executable at one new version for
// the second beat in a row, once its notice hooks are done; then a successor starts when a task
// is live. Every return after it writes watch.pid removes it before it frees watch.lock, so a
// successor's pid is never removed.
func Run(e task.Env, once bool) (End, error) { return run(e, realSys(), once) }

func run(e task.Env, s *sys, once bool) (End, error) {
	h := e.Home
	if err := os.MkdirAll(h.Root, 0o700); err != nil {
		return Held, err
	}
	lk, err := os.OpenFile(h.Path("watch.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return Held, err
	}
	defer store.Unflock(lk)
	if err := syscall.Flock(int(lk.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); errors.Is(err, syscall.EWOULDBLOCK) {
		return Held, nil
	} else if err != nil {
		return Held, err
	}
	id, err := s.probe(os.Getpid())
	if err != nil {
		return Ran, err
	}
	if err := store.WriteFile(h.Path("watch.pid"), []byte(strconv.Itoa(id.PID)+"\n"), 0o600); err != nil {
		return Ran, err
	}
	Stamp(s.log)
	w := newWatcher(e, s)
	w.e.Warn = func(s string) { w.log("warning: " + s) }
	ours := true
	unpid := func() {
		if ours {
			ours = false
			if err := os.Remove(h.Path("watch.pid")); err != nil {
				w.log(err.Error())
			}
		}
	}
	defer unpid()
	// The first beat follows only the self probe, watch.pid and the hash of the executable,
	// before the config and plugin load and the first pass, so ls and doctor, which judge the
	// watcher by its beat and take no lock, read a starting watcher as running.
	start := s.version()
	if err := store.WriteYAML(h.Path("watch.beat"), task.Beat{Ident: id, Version: start, Time: s.now()}); err != nil {
		return Ran, err
	}
	exe, _ := os.Executable()
	w.log(fmt.Sprintf("watcher pid %d version %s started (%s)", id.PID, start, exe))
	var next time.Time
	var moved, over string
	for first := true; ; s.sleep(filePoll) {
		quiet := idle(h)
		loaded := w.reload()
		t := s.now()
		beating := !t.Before(next)
		if beating {
			if err := store.WriteYAML(h.Path("watch.beat"), task.Beat{Ident: id, Version: start, Time: t}); err != nil {
				return Ran, err
			}
			next = t.Add(panePoll)
			rotate(h, s.log)
			v := s.fresh()
			if v != "" && v != start && v == moved {
				over = v
			}
			moved = v
		}
		if loaded {
			if first {
				w.recover()
				first = false
			}
			w.files()
			if beating {
				w.panes()
			}
		}
		if once {
			w.jobs.Wait()
			return Ran, nil
		}
		switch {
		case over != "":
			w.log(fmt.Sprintf("%s changed: version %s -> %s; watcher pid %d hands over", exe, start, over, id.PID))
			w.jobs.Wait()
		case quiet:
			w.jobs.Wait()
			if !idle(h) {
				continue
			}
			w.log(fmt.Sprintf("watcher pid %d exits: no task is live", id.PID))
		default:
			continue
		}
		unpid()
		if err := syscall.Flock(int(lk.Fd()), syscall.LOCK_UN); err != nil {
			return Ran, err
		}
		s.released()
		if idle(h) {
			return Idle, nil
		}
		if over != "" {
			return Handover, s.detach(h)
		}
		return Idle, s.detach(h)
	}
}

// reload reads config.yaml at the start of a pass and, when its bytes differ from the ones the
// view came from, replaces the config and the plugin host with ones parsed from them, so a
// `plugin enable` or `config edit` after the watcher started is acted on (§6 Watcher). A file
// that does not load is logged once per distinct error until it loads again, which is logged
// too, and the pass does nothing else: it never falls back to the old view.
func (w *watcher) reload() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	h := w.e.Home
	data, err := os.ReadFile(h.Path("config.yaml"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return w.unloaded(err)
	}
	if w.viewed && bytes.Equal(data, w.view) {
		return w.loaded()
	}
	c, err := store.ParseConfig(h, data)
	if err != nil {
		return w.unloaded(err)
	}
	w.e.Config, w.e.Plugins, w.view, w.viewed = c, plugin.Open(h, c, w.e.Environ), data, true
	return w.loaded()
}

// loaded logs the first pass whose config.yaml loads after one that did not, and forgets the
// errors logged, so a later break logs again even with the same error.
func (w *watcher) loaded() bool {
	n := len(w.logged)
	maps.DeleteFunc(w.logged, func(k, _ string) bool { return strings.HasPrefix(k, "config ") })
	if len(w.logged) < n {
		w.log("config.yaml loads again")
	}
	return true
}

func (w *watcher) unloaded(err error) bool {
	w.once("", "config "+err.Error(), fmt.Sprintf("config.yaml does not load: %v; the watcher acts on nothing until it does; fix it with munsu config edit --file PATH, PATH holding the whole fixed file, or with munsu config edit --editor, then run munsu check", err))
	return false
}

// idle reports that tasks/ holds no task and no dir a start holds while it writes its task.
// A task that fails to load keeps the watcher up, a stray does not, and any read error but a
// missing dir counts as live.
func idle(h store.Home) bool {
	ents, err := os.ReadDir(h.Path("tasks"))
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	return !slices.ContainsFunc(ents, func(d fs.DirEntry) bool {
		return task.IsTask(h, d.Name()) || !strings.HasPrefix(d.Name(), ".") && task.Starting(h, d.Name())
	})
}

// Ensure starts the watcher detached when none runs, and restarts one running another binary
// version (§6 Watcher). Only a caller without MUNSU_SEAT starts it.
func Ensure(e task.Env) error { return ensure(e, realSys()) }

func ensure(e task.Env, s *sys) error {
	h := e.Home
	if e.Seat != "" {
		return nil
	}
	if err := os.MkdirAll(h.Root, 0o700); err != nil {
		return err
	}
	if running(h) {
		b, err := task.ReadBeat(h)
		if err != nil || b.Version == s.version() {
			return nil
		}
		got, err := s.probe(b.Ident.PID)
		if errors.Is(err, pane.ErrNoProcess) {
			return s.detach(h)
		}
		if err != nil || !got.Start.Equal(b.Ident.Start) || got.Program != b.Ident.Program {
			return fmt.Errorf("a watcher of another version holds %s, but pid %d does not match its identity; not signalled", h.Path("watch.lock"), b.Ident.PID)
		}
		if err := logTo(h, fmt.Sprintf("watcher pid %d replaced: version %s -> %s", b.Ident.PID, b.Version, s.version())); err != nil {
			return err
		}
		if err := syscall.Kill(b.Ident.PID, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		for end := s.now().Add(5 * time.Second); ; s.sleep(100 * time.Millisecond) {
			got, err := s.probe(b.Ident.PID)
			if errors.Is(err, pane.ErrNoProcess) || err == nil && (!got.Start.Equal(b.Ident.Start) || got.Program != b.Ident.Program) {
				break
			}
			if s.now().After(end) {
				return fmt.Errorf("watcher pid %d did not exit after SIGTERM", b.Ident.PID)
			}
		}
		warn := func(s string) {
			if e.Warn != nil {
				e.Warn(s)
			}
		}
		// A watcher it handed over to may hold the lock already.
		if running(h) {
			warn(fmt.Sprintf("the watcher (pid %d) of munsu version %s has exited, and the watcher it handed over to runs", b.Ident.PID, b.Version))
			return nil
		}
		if err := s.detach(h); err != nil {
			return err
		}
		warn(fmt.Sprintf("the watcher (pid %d) ran munsu version %s, so munsu replaced it with version %s", b.Ident.PID, b.Version, s.version()))
		return nil
	}
	return s.detach(h)
}

func running(h store.Home) bool {
	f, err := os.OpenFile(h.Path("watch.lock"), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer store.Unflock(f)
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil
}

func startDetached(h store.Home) error {
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	out, err := openLog(h)
	if err != nil {
		return err
	}
	defer out.Close()
	c := exec.Command(bin, "watch")
	c.Stdout, c.Stderr, c.SysProcAttr = out, out, &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		return err
	}
	return c.Process.Release()
}

func openLog(h store.Home) (*os.File, error) {
	return os.OpenFile(h.Path("watch.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
}

// rotate moves watch.log to watch.log.1 once it holds logCap bytes, replacing the one before,
// when the watcher logs to it through l, as a detached watcher does; then l logs, and a crash
// writes, to a new watch.log.
func rotate(h store.Home, l *log.Logger) {
	p := h.Path("watch.log")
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

// logTo appends a line to watch.log in the watcher's own log format.
func logTo(h store.Home, line string) error {
	out, err := openLog(h)
	if err != nil {
		return err
	}
	Stamp(log.New(out, "", 0)).Print(line)
	return out.Close()
}

// once logs a refusal the first time it is seen, not on every poll; id is the task it is about,
// "" for none.
func (w *watcher) once(id, key, msg string) {
	if _, ok := w.logged[key]; !ok {
		w.logged[key] = id
		w.log(msg)
	}
}

// tasks loads every live task; one that fails to load is logged once and skipped, and a
// stray is skipped silently. Then the memory of a task no longer in tasks/ is dropped.
func (w *watcher) tasks() []*task.Task {
	ents, _ := os.ReadDir(w.e.Home.Path("tasks"))
	var ts []*task.Task
	live := map[string]bool{}
	for _, d := range ents {
		if !task.IsTask(w.e.Home, d.Name()) {
			continue
		}
		live[d.Name()] = true
		t, err := task.Load(w.e, d.Name())
		if err != nil {
			w.once(d.Name(), "load "+d.Name(), err.Error())
			continue
		}
		ts = append(ts, t)
	}
	gone := func(k string) bool {
		id, _, _ := strings.Cut(k, "/")
		return !live[id]
	}
	maps.DeleteFunc(w.logged, func(_, id string) bool { return id != "" && !live[id] })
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
// alone (§5 Writes). It waits for the flock off mu.
func (w *watcher) locked(k *task.Task, fn func(t *task.Task)) {
	h := w.e.Home
	var lk *store.Lock
	var err error
	w.off(func() { lk, err = store.LockTasks(h, []string{k.ID}) })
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
			w.once(k.ID, "flock "+k.ID, fmt.Sprintf("task %s: its flock has been held since %s; the watcher skips its requests, hand-ins and pane checks until it is free", k.ID, since.UTC().Format(time.RFC3339)))
		}
		return false
	}
	delete(w.blocked, k.ID)
	delete(w.logged, "flock "+k.ID)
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

func (w *watcher) path(t *task.Task, elem ...string) string {
	return w.e.Home.Path(append([]string{"tasks", t.ID}, elem...)...)
}

func (w *watcher) seatPath(t *task.Task, seat string, elem ...string) string {
	return w.path(t, append([]string{"seats", seat}, elem...)...)
}

// seatNames lists the task's seat dirs, the lead's excepted.
func (w *watcher) seatNames(t *task.Task) []string {
	ents, _ := os.ReadDir(w.path(t, "seats"))
	var s []string
	for _, d := range ents {
		if d.IsDir() && d.Name() != "lead" {
			s = append(s, d.Name())
		}
	}
	return s
}

func (w *watcher) seat(t *task.Task, s string) (*task.Seat, pane.Ident, error) {
	st, id := &task.Seat{}, pane.Ident{}
	err := store.ReadYAML(w.seatPath(t, s, "seat.yaml"), 1<<20, st)
	if err == nil {
		err = store.ReadYAML(w.seatPath(t, s, "ident"), 1<<20, &id)
	}
	return st, id, err
}

// box is an inbox: a seat's, or with seat "lead" a root task's lead.
type box struct {
	t    *task.Task
	seat string
}

func (b box) addr() string { return b.t.ID + "/" + b.seat }

// leadBox is the task's lead: the root pane's inbox, or the parent seat's for a child.
func (w *watcher) leadBox(t *task.Task) (box, error) {
	p, s, err := t.LeadBox(w.e)
	return box{p, s}, err
}

// toLead sends a notice to t's lead; a lead that does not load gets none, and the log says so.
func (w *watcher) toLead(t *task.Task, k, text string) {
	lb, err := w.leadBox(t)
	if err != nil {
		w.once(t.ID, "notice "+k, fmt.Sprintf("notice %s: no lead gets it: %v", k, err))
		return
	}
	w.notice(lb, k, text)
}

func (w *watcher) inbox(b box) string { return w.seatPath(b.t, b.seat, "inbox") }

// notice is a core notice: post, then the notice hooks when it is first linked into the pane
// lead's inbox.
func (w *watcher) notice(b box, k, text string) {
	if w.post(b, k, text) && b.seat == "lead" {
		w.remote(b.t, k, text)
	}
}

// post is task.Post into b's inbox on the watcher's clock, except into a reader of an ended round.
func (w *watcher) post(b box, k, text string) (linked bool) {
	if round, ended := b.t.EndedRound(b.seat); ended {
		w.once(b.t.ID, "notice "+k, fmt.Sprintf("notice %s to %s not posted: it belongs to ended round %d, which never runs again; the notice is not carried to a new round", k, b.addr(), round))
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
// held or undelivered notice climbs from, and the seat when the kind is a seat's. They run as a
// job that takes no mu, one at a time per task, so they log through sys.log; they fail open and
// are never replayed (§9).
func (w *watcher) remote(t *task.Task, k, text string) {
	kind, rest, _ := strings.Cut(k, "_")
	plugins := w.e.Plugins
	active := plugins.Active(t.Project)
	if len(active) == 0 || !slices.Contains([]string{"exit", "attention", "silent", "decide", "stalled", "council", "undelivered", "held", "spawn", "close"}, kind) {
		return
	}
	id, rest, _ := strings.Cut(rest, "_")
	_, rest, _ = strings.Cut(rest, "_")
	about, err := t, error(nil)
	if id != t.ID {
		about, err = task.Load(w.e, id)
	}
	seat := ""
	if err == nil && !slices.Contains([]string{"decide", "stalled", "council", "close"}, kind) {
		seat, _, _ = strings.Cut(rest, "_")
		_, err = about.Layout.SeatRole(seat)
	}
	if err != nil {
		w.log(fmt.Sprintf("notice %s: no hook runs: %v", k, err))
		return
	}
	c := plugin.Call{Hook: "notice", Event: t.UUID + "/notice/" + k, Project: t.Project,
		Context: map[string]string{"task": id, "project": about.Project, "seat": seat, "kind": kind, "key": k, "seat_text": plugin.Strip(text)}}
	w.jobs.Go("notice "+t.UUID, func() {
		for _, r := range plugins.Run(context.Background(), active, c) {
			if r.Failed != nil {
				w.sys.log.Print(r.Failed)
			} else if r.Refuse != "" {
				w.sys.log.Printf("plugin %s notice %s: %s", r.Plugin, k, plugin.Strip(r.Refuse))
			}
		}
	})
}
