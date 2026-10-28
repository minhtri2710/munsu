// Package watch is the watcher (§6): it routes mail, rings doorbells, consumes hand-ins and
// seat requests, runs review rounds and plugin hooks, and watches the panes.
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
	"os/exec"
	"path/filepath"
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
)

var (
	now      = time.Now
	sleep    = time.Sleep
	probe    = pane.Probe
	version  = sync.OnceValue(task.BinaryVersion)
	fresh    = task.BinaryVersion
	detach   = startDetached
	stamp    = time.Now
	released = func() {}
)

// watcher is one watcher run's memory: doorbell ladders, done backoffs, seat generations and
// the refusals already logged. All of it is rebuilt from files after a restart.
type watcher struct {
	e      task.Env
	log    func(string)
	logged map[string]bool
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
	later  []func()
	hooks  sync.WaitGroup
}

func newWatcher(e task.Env) *watcher {
	return &watcher{e: e, log: func(s string) { log.Print(s) }, logged: map[string]bool{}, bells: map[string]*bell{},
		undel: map[string]time.Time{}, backs: map[string]*backoff{}, seen: map[string]*seen{}, sent: map[string][]time.Time{}, shown: map[string]string{}}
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

// Run is munsu watch: it exits at once when it cannot create watch.probe, holds watch.lock,
// and polls files every 1s and panes and tick hooks every 30s. once runs one pass. Otherwise it
// returns after the first pass that began with tasks/ idle, once its notice hooks are done and
// tasks/ is still idle, or after the pass whose beat found its executable at one new version for
// the second beat in a row, once its notice hooks are done; then a successor starts when a task
// is live. Every return after it writes watch.pid removes it before it frees watch.lock, so a
// successor's pid is never removed.
func Run(e task.Env, once bool) (End, error) {
	h := e.Home
	if err := os.MkdirAll(h.Root, 0o700); err != nil {
		return Held, err
	}
	f, err := os.OpenFile(h.Path("watch.probe"), os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return Held, fmt.Errorf("the watcher cannot create %s, so it runs inside a fence: %w", h.Path("watch.probe"), err)
	}
	f.Close()
	lk, err := os.OpenFile(h.Path("watch.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return Held, err
	}
	defer lk.Close()
	if err := syscall.Flock(int(lk.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); errors.Is(err, syscall.EWOULDBLOCK) {
		return Held, nil
	} else if err != nil {
		return Held, err
	}
	id, err := probe(os.Getpid())
	if err != nil {
		return Ran, err
	}
	if err := store.WriteFile(h.Path("watch.pid"), []byte(strconv.Itoa(id.PID)+"\n"), 0o600); err != nil {
		return Ran, err
	}
	Stamp(log.Default())
	w := newWatcher(e)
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
	start := version()
	if err := store.WriteYAML(h.Path("watch.beat"), task.Beat{Ident: id, Version: start, Time: now()}); err != nil {
		return Ran, err
	}
	exe, _ := os.Executable()
	w.log(fmt.Sprintf("watcher pid %d version %s started (%s)", id.PID, start, exe))
	var next time.Time
	var moved, over string
	for first := true; ; sleep(filePoll) {
		quiet := idle(h)
		loaded := w.reload()
		t := now()
		beating := !t.Before(next)
		if beating {
			if err := store.WriteYAML(h.Path("watch.beat"), task.Beat{Ident: id, Version: start, Time: t}); err != nil {
				return Ran, err
			}
			next = t.Add(panePoll)
			v := fresh()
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
			w.hooks.Wait()
			return Ran, nil
		}
		switch {
		case over != "":
			w.log(fmt.Sprintf("%s changed: version %s -> %s; watcher pid %d hands over", exe, start, over, id.PID))
			w.hooks.Wait()
		case quiet:
			w.hooks.Wait()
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
		released()
		if idle(h) {
			return Idle, nil
		}
		if over != "" {
			return Handover, detach(h)
		}
		return Idle, detach(h)
	}
}

// reload reads config.yaml at the start of a pass and, when its bytes differ from the ones the
// view came from, replaces the config and the plugin host with ones parsed from them, so a
// `plugin enable` or `config edit` after the watcher started is acted on (§6 Watcher). A file
// that does not load is logged once per distinct error until it loads again, which is logged
// too, and the pass does nothing else: it never falls back to the old view.
func (w *watcher) reload() bool {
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
	w.e.Config, w.e.Plugins, w.view, w.viewed = c, plugin.Open(h, c), data, true
	return w.loaded()
}

// loaded logs the first pass whose config.yaml loads after one that did not, and forgets the
// errors logged, so a later break logs again even with the same error.
func (w *watcher) loaded() bool {
	n := len(w.logged)
	maps.DeleteFunc(w.logged, func(k string, _ bool) bool { return strings.HasPrefix(k, "config ") })
	if len(w.logged) < n {
		w.log("config.yaml loads again")
	}
	return true
}

func (w *watcher) unloaded(err error) bool {
	w.once("config "+err.Error(), fmt.Sprintf("config.yaml does not load: %v; the watcher acts on nothing until it does; fix it with munsu config edit --file PATH, PATH holding the whole fixed file, or with munsu config edit --editor, then run munsu check", err))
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
func Ensure(e task.Env) error {
	h := e.Home
	if e.Seat != "" {
		return nil
	}
	if err := os.MkdirAll(h.Root, 0o700); err != nil {
		return err
	}
	if running(h) {
		b, err := task.ReadBeat(h)
		if err != nil || b.Version == version() {
			return nil
		}
		got, err := probe(b.Ident.PID)
		if errors.Is(err, pane.ErrNoProcess) {
			return detach(h)
		}
		if err != nil || !got.Start.Equal(b.Ident.Start) || got.Program != b.Ident.Program {
			return fmt.Errorf("a watcher of another version holds %s, but pid %d does not match its identity; not signalled", h.Path("watch.lock"), b.Ident.PID)
		}
		if err := logTo(h, fmt.Sprintf("watcher pid %d replaced: version %s -> %s", b.Ident.PID, b.Version, version())); err != nil {
			return err
		}
		if err := syscall.Kill(b.Ident.PID, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		for end := now().Add(5 * time.Second); ; sleep(100 * time.Millisecond) {
			got, err := probe(b.Ident.PID)
			if errors.Is(err, pane.ErrNoProcess) || err == nil && (!got.Start.Equal(b.Ident.Start) || got.Program != b.Ident.Program) {
				break
			}
			if now().After(end) {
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
		if err := detach(h); err != nil {
			return err
		}
		warn(fmt.Sprintf("the watcher (pid %d) ran munsu version %s, so munsu replaced it with version %s", b.Ident.PID, b.Version, version()))
		return nil
	}
	return detach(h)
}

func running(h store.Home) bool {
	f, err := os.OpenFile(h.Path("watch.lock"), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer f.Close()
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

// once logs a refusal the first time it is seen, not on every poll.
func (w *watcher) once(key, msg string) {
	if !w.logged[key] {
		w.logged[key] = true
		w.log(msg)
	}
}

// tasks loads every live task; one that fails to load is logged once and skipped, and a
// stray is skipped silently.
func (w *watcher) tasks() []*task.Task {
	ents, _ := os.ReadDir(w.e.Home.Path("tasks"))
	var ts []*task.Task
	for _, d := range ents {
		if !task.IsTask(w.e.Home, d.Name()) {
			continue
		}
		t, err := task.Load(w.e, d.Name())
		if err != nil {
			w.once("load "+d.Name(), err.Error())
			continue
		}
		ts = append(ts, t)
	}
	return ts
}

// locked runs fn under the task flock after re-checking that the task exists, so a racing
// stop wins (§5 Writes). Work queued in w.later runs after the flock is released.
func (w *watcher) locked(id string, fn func(t *task.Task)) {
	lk, err := store.LockTasks(w.e.Home, []string{id})
	if err != nil {
		return
	}
	if t, err := task.Load(w.e, id); err == nil {
		fn(t)
	}
	lk.Unlock()
	later := w.later
	w.later = nil
	for _, f := range later {
		f()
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

func badParent(t *task.Task) error {
	return fmt.Errorf("task %s: parent %q in its task.yaml is not <task>/<seat>; fix that line, or end the task with munsu stop %[1]s", t.ID, t.Parent)
}

// leadBox is the task's lead: the root pane's inbox, or the parent seat's for a child.
func (w *watcher) leadBox(t *task.Task) (box, error) {
	if t.Parent == "" {
		return box{t, "lead"}, nil
	}
	id, s, ok := t.ParentSeat()
	if !ok {
		return box{}, badParent(t)
	}
	p, err := task.Load(w.e, id)
	return box{p, s}, err
}

// toLead sends a notice to t's lead; a lead that does not load gets none, and the log says so.
func (w *watcher) toLead(t *task.Task, k, text string) {
	lb, err := w.leadBox(t)
	if err != nil {
		w.once("notice "+k, fmt.Sprintf("notice %s: no lead gets it: %v", k, err))
		return
	}
	w.notice(lb, k, text)
}

func (w *watcher) inbox(b box) string { return w.seatPath(b.t, b.seat, "inbox") }

// notice is a core notice: post, then the notice hooks when it is first linked into the pane
// lead's inbox.
func (w *watcher) notice(b box, k, text string) {
	w.noticeIn(w.inbox(b), b, k, text)
}

// noticeIn is notice into inbox dir in, which is b's own or, for a stopped task, b's in its
// tasks/.done record.
func (w *watcher) noticeIn(in string, b box, k, text string) {
	if w.postIn(in, b, k, text) && b.seat == "lead" {
		w.remote(b.t, k, text)
	}
}

// post delivers a message from munsu into b's inbox; linking it under its key makes it
// once-only (§6 Messages). It reports whether this call linked it. Each notice's mtime is set
// from the wall clock and kept past the last one's, so an inbox, read in mtime order, keeps the
// order notices were posted in where the kernel stamps files coarser than the posts, as Linux
// does by the tick.
func (w *watcher) post(b box, k, text string) bool { return w.postIn(w.inbox(b), b, k, text) }

// postIn is post into inbox dir in.
func (w *watcher) postIn(in string, b box, k, text string) (linked bool) {
	if round, ended := b.t.EndedRound(b.seat); ended {
		w.once("notice "+k, fmt.Sprintf("notice %s to %s not posted: it belongs to ended round %d, which never runs again; the notice is not carried to a new round", k, b.addr(), round))
		return false
	}
	err := os.MkdirAll(in, 0o700)
	var f *os.File
	if err == nil {
		f, err = os.CreateTemp(filepath.Dir(in), ".tmp-*")
	}
	if err == nil {
		_, err = fmt.Fprintf(f, "from: munsu\nto: %s\n\n%s\n", b.addr(), text)
		at := stamp().Round(0)
		if !at.After(w.posted) {
			at = w.posted.Add(time.Microsecond)
		}
		w.posted = at
		if err = cmp.Or(err, f.Sync(), f.Close(), os.Chtimes(f.Name(), at, at)); err == nil {
			if err = os.Link(f.Name(), filepath.Join(in, k)); err == nil {
				linked = true
			} else if errors.Is(err, fs.ErrExist) {
				err = nil
			}
		}
		os.Remove(f.Name())
	}
	if err != nil {
		w.log(fmt.Sprintf("notice %s to %s: %v", k, b.addr(), err))
	}
	return linked
}

// remote runs the notice hooks for a notice the Human must act on, once, when it is first
// linked into the pane lead's inbox. The key names the task the notice is about, which a
// held or undelivered notice climbs from, and the seat when the kind is a seat's. They run
// off the watcher goroutine, so they log with log.Print; they fail open and are never
// replayed (§9).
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
	w.hooks.Go(func() {
		for _, r := range plugins.Run(context.Background(), active, c) {
			if r.Failed != nil {
				log.Print(r.Failed)
			} else if r.Refuse != "" {
				log.Printf("plugin %s notice %s: %s", r.Plugin, k, plugin.Strip(r.Refuse))
			}
		}
	})
}
