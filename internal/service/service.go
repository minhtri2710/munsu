// Package service registers a home's watcher with the OS user manager: launchd on
// macOS, systemd --user on Linux.
package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
)

const (
	// readyWait bounds install's and restart's wait for a ready watcher.
	readyWait = 30 * time.Second
	poll      = 200 * time.Millisecond
)

// Run runs argv within timeout and reports only how it exited; its output is never read.
type Run func(timeout time.Duration, argv ...string) error

// Service is the user manager of one OS user, reached only through run.
type Service struct {
	m     manager
	uid   int
	now   func() time.Time
	sleep func(time.Duration)
	exe   func() (string, error)
}

// OS is the service of this OS user: its registration dir is under the user database's home,
// never $HOME, so a fake HOME cannot hide or move it.
func OS() (*Service, error) {
	u, err := user.Current()
	if err != nil {
		return nil, fmt.Errorf("the user database has no home for this user: %w", err)
	}
	return New(runtime.GOOS, u.HomeDir, os.Getuid(), execRun), nil
}

// New is the service of uid's manager for goos, launchd on darwin and systemd elsewhere, with
// its registrations under the user's home.
func New(goos, home string, uid int, run Run) *Service {
	var m manager = systemd{run, home}
	if goos == "darwin" {
		m = launchd{run, home, uid}
	}
	return &Service{m: m, uid: uid, now: time.Now, sleep: time.Sleep, exe: os.Executable}
}

func execRun(timeout time.Duration, argv ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return exec.CommandContext(ctx, argv[0], argv[1:]...).Run()
}

// unit is what a registration says: the job's name, its argv, its env and its home.
type unit struct {
	Label string
	Home  store.Home
	Argv  []string
	// Env is sorted by key.
	Env [][2]string
}

type manager interface {
	name() string
	path(label string) string
	render(u unit) []byte
	// parse reads back a file render wrote: the argv and env, and where the file holds them the
	// label and root. It is lenient; differ accepts its answer only when render writes the file back.
	parse(data []byte) (unit, error)
	load(label, path string) error
	unload(label string) error
	// reload tells the manager a registration file is gone.
	reload() error
	// bound is whether uninstall must unload the job: loaded, or for systemd, enabled or active.
	bound(label string) bool
	stop(label string) error
	// settle returns once a stopped watcher exited, as exited, which waits up to d, reports;
	// errStuck when it did not.
	settle(label string, exited func(d time.Duration) bool) error
	start(label string) error
	loaded(label string) bool
}

// failed is a manager call that did not exit 0.
func failed(argv []string, err error) error {
	return fmt.Errorf("%s failed: %v; see munsu service status", strings.Join(argv, " "), err)
}

// Label names the service of uid for the home at root: one per uid and canonical root, so an
// alias or a symlinked HOME names the same one.
func Label(uid int, root string) string {
	sum := sha256.Sum256([]byte(strconv.Itoa(uid) + "\x00" + root))
	return "munsu.watch." + hex.EncodeToString(sum[:8])
}

// unit is h's registration: munsu's absolute path and watch, and only HOME, PATH, the
// locale, HERDR_SOCKET_PATH and REX_SERVER when set and the service's name.
func (s *Service) unit(h store.Home, environ []string) (unit, error) {
	root, err := canonical(h.Root)
	if err != nil {
		return unit{}, err
	}
	exe, err := s.exe()
	if err == nil {
		exe, err = filepath.Abs(exe)
	}
	if err != nil {
		return unit{}, err
	}
	u := unit{Label: Label(s.uid, root), Home: store.Home{Root: root}, Argv: []string{exe, "watch"}}
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		if k == "HOME" || k == "PATH" || k == "LANG" || strings.HasPrefix(k, "LC_") || k == "HERDR_SOCKET_PATH" || k == "REX_SERVER" {
			v, _ = store.LookupEnv(environ, k)
			u.Env = append(u.Env, [2]string{k, v})
		}
	}
	u.Env = append(u.Env, [2]string{beat.ServiceEnv, u.Label})
	slices.SortFunc(u.Env, func(a, b [2]string) int { return strings.Compare(a[0], b[0]) })
	u.Env = slices.CompactFunc(u.Env, func(a, b [2]string) bool { return a[0] == b[0] })
	return u, nil
}

// canonical is path p with its symlinks resolved, as it will be once created: a part of it
// that does not exist is kept as it is under its parent's canonical path.
func canonical(p string) (string, error) {
	if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) && filepath.Dir(p) != p {
		dir, err := canonical(filepath.Dir(p))
		return filepath.Join(dir, filepath.Base(p)), err
	}
	return filepath.EvalSymlinks(p)
}

// Diff is a part of a registration that differs from what install would write now: argv, an env
// key, or registration for a file that is not munsu's own. A server key (HERDR_SOCKET_PATH,
// REX_SERVER) carries both values, empty when absent; no other part does.
type Diff struct {
	Key        string `json:"key"`
	Registered string `json:"registered,omitempty"`
	Caller     string `json:"caller,omitempty"`
}

func (d Diff) String() string {
	if d.Registered == "" && d.Caller == "" {
		return d.Key
	}
	return d.Key + " registered=" + d.Registered + " caller=" + d.Caller
}

// Names lists ds for text output.
func Names(ds []Diff) string {
	s := make([]string, len(ds))
	for i, d := range ds {
		s[i] = d.String()
	}
	return strings.Join(s, ", ")
}

// Verb is what a Step has the caller do.
type Verb int

const (
	// Install installs a home with no registration; a foreground munsu watch is named too.
	Install Verb = iota
	// Reinstall installs a home that has a registration.
	Reinstall
	// Restart restarts a registered service.
	Restart
	// EndThenInstall ends a stale watcher by its pid, then installs.
	EndThenInstall
)

// Step is the step for a home's watcher that is not ready; PID is EndThenInstall's watcher.
type Step struct {
	Verb Verb
	PID  int
}

// NextStep is the step for a watcher in state that is not ready: a registered service is
// restarted, which loads the registration as it is and so keeps the servers it was installed
// with, where install would write the caller's env over it. A stale watcher with no registration,
// which install could never replace while it holds watch.lock, is ended by its pid first, by the
// caller, since munsu signals no watcher, and a stopped process takes a TERM only once
// continued; any other is installed.
func NextStep(state string, pid int, registered bool) Step {
	switch {
	case registered:
		return Step{Verb: Restart}
	case state == beat.WatcherStale:
		return Step{Verb: EndThenInstall, PID: pid}
	}
	return Step{Verb: Install}
}

// String is the step as a command. Install names a foreground munsu watch too, since install
// installs the service with the real user's manager whatever HOME is.
func (s Step) String() string {
	switch s.Verb {
	case Reinstall:
		return "munsu service install"
	case Restart:
		return "munsu service restart"
	case EndThenInstall:
		return fmt.Sprintf("end watcher pid %d yourself with kill -CONT %[1]d && kill %[1]d, then %s", s.PID, Step{Verb: Install})
	}
	return "munsu service install, or munsu watch in the foreground where no user manager should run it"
}

// Clause is the step as a clause: what it does to the service, then its command.
func (s Step) Clause() string {
	switch s.Verb {
	case Restart:
		return "restart its service with " + s.String()
	case EndThenInstall:
		return s.String()
	}
	return "install its service with " + s.String()
}

// serverKeys are the env keys that name the herdr or Rex server the watcher reaches.
var serverKeys = []string{"HERDR_SOCKET_PATH", "REX_SERVER"}

// differ names what differs between the registration file old and u, sorted by key, and whether
// every difference is a server key the registration has and u lacks or sets empty, which install would drop. A
// file render did not write byte for byte is one difference, registration.
func (s *Service) differ(old []byte, u unit) (ds []Diff, drops bool) {
	r, err := s.m.parse(old)
	if err != nil || !bytes.Equal(s.m.render(r), old) {
		return []Diff{{Key: "registration"}}, false
	}
	drops = true
	if !slices.Equal(r.Argv, u.Argv) {
		ds, drops = append(ds, Diff{Key: "argv"}), false
	}
	reg, now := map[string]string{}, map[string]string{}
	for _, kv := range r.Env {
		reg[kv[0]] = kv[1]
	}
	for _, kv := range u.Env {
		now[kv[0]] = kv[1]
	}
	keys := maps.Clone(reg)
	maps.Copy(keys, now)
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		rv, rok := reg[k]
		cv, cok := now[k]
		if slices.Contains(serverKeys, k) {
			rok, cok = rok && rv != "", cok && cv != ""
		}
		if rok && cok && rv == cv {
			continue
		}
		d := Diff{Key: k}
		if slices.Contains(serverKeys, k) {
			d.Registered, d.Caller = rv, cv
		}
		drops = drops && slices.Contains(serverKeys, k) && rok && !cok
		ds = append(ds, d)
	}
	if len(ds) == 0 {
		return []Diff{{Key: "registration"}}, false
	}
	slices.SortFunc(ds, func(a, b Diff) int { return strings.Compare(a.Key, b.Key) })
	return ds, drops
}

// Registration is the path of h's registration file.
func (s *Service) Registration(h store.Home, environ []string) (string, error) {
	u, err := s.unit(h, environ)
	if err != nil {
		return "", err
	}
	return s.m.path(u.Label), nil
}

// Registered is whether h's registration file exists, as NextStep takes it. A home with no root
// counts as unregistered, so its step is install, which creates the root. One whose registration
// cannot be resolved counts so too, and install reports why.
func (s *Service) Registered(h store.Home, environ []string) bool {
	if _, err := os.Lstat(h.Root); errors.Is(err, fs.ErrNotExist) {
		return false
	}
	reg, err := s.Registration(h, environ)
	if err != nil {
		return false
	}
	_, err = os.Lstat(reg)
	return !errors.Is(err, fs.ErrNotExist)
}

// Installed is what install did. Its fields are in key order, as the JSON output has them.
type Installed struct {
	Changed bool `json:"changed"`
	// Differs is what the replaced registration differed in; it is empty for a first install.
	Differs      []Diff `json:"differs,omitempty"`
	Manager      string `json:"manager"`
	PID          int    `json:"pid"`
	Registration string `json:"registration"`
	Service      string `json:"service"`
	// State is ready, which the watcher is once install returns.
	State string `json:"state"`
}

// Install creates h's root, writes h's registration when it differs, loads it, reloading a
// changed one once the manager has dropped its job, and waits for the service's watcher to be
// ready, a new one after a reload.
func (s *Service) Install(h store.Home, environ []string) (Installed, error) {
	if err := os.MkdirAll(h.Root, 0o700); err != nil {
		return Installed{}, err
	}
	u, err := s.unit(h, environ)
	if err != nil {
		return Installed{}, err
	}
	p, data := s.m.path(u.Label), s.m.render(u)
	old, err := store.ReadNoFollow(p, 1<<20)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Installed{}, err
	}
	exists := err == nil
	in := Installed{Service: u.Label, Manager: s.m.name(), Registration: p, Changed: !bytes.Equal(old, data), State: beat.WatcherReady}
	if in.Changed {
		if exists {
			in.Differs, _ = s.differ(old, u)
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return in, err
		}
		if err := store.WriteFile(p, data, 0o600); err != nil {
			return in, err
		}
	}
	loaded, prev := s.m.loaded(u.Label), 0
	if loaded && in.Changed {
		if _, b := beat.Readiness(h, proc.Probe, s.now()); b.Service == u.Label {
			prev = b.Ident.PID
		}
		if err := s.unload(u.Label); err != nil {
			return in, err
		}
		loaded = false
	}
	if !loaded {
		if err := s.m.load(u.Label, p); err != nil {
			return in, err
		}
	}
	b, err := s.ready(h, u.Label, prev)
	in.PID = b.Ident.PID
	return in, err
}

// Restarted is what restart did. Its fields are in key order, as the JSON output has them.
type Restarted struct {
	PID         int    `json:"pid"`
	PreviousPID int    `json:"previous_pid"`
	Service     string `json:"service"`
	// State is ready, which the next watcher is once restart returns.
	State string `json:"state"`
}

// Restart stops the service's watcher, as its manager settles the stop, and starts the next; a
// registration the manager has not loaded is loaded as it is. The next watcher must be ready
// within readyWait.
func (s *Service) Restart(h store.Home, environ []string) (Restarted, error) {
	u, err := s.unit(h, environ)
	if err != nil {
		return Restarted{}, err
	}
	r := Restarted{Service: u.Label, State: beat.WatcherReady}
	_, b := beat.Readiness(h, proc.Probe, s.now())
	if b.Service == u.Label {
		r.PreviousPID = b.Ident.PID
	}
	if !s.m.loaded(u.Label) {
		if err := s.m.load(u.Label, s.m.path(u.Label)); err != nil {
			return r, err
		}
	} else if err := s.stopStart(h, u.Label, r.PreviousPID); err != nil {
		return r, err
	}
	b, err = s.ready(h, u.Label, r.PreviousPID)
	r.PID = b.Ident.PID
	return r, err
}

// stopStart stops the loaded service's watcher pid old, waits as its manager settles the stop,
// and starts the next. A stop that fails with no watcher running, as launchd's kill of a
// crash-looping job with no process does, still starts the next.
func (s *Service) stopStart(h store.Home, label string, old int) error {
	gone := func() bool { return s.gone(h, label, old) }
	if err := s.m.stop(label); err != nil && !gone() {
		return err
	}
	switch err := s.m.settle(label, func(d time.Duration) bool { return s.wait(d, gone) == nil }); {
	case errors.Is(err, errStuck):
		return fmt.Errorf("watcher pid %d of service %s did not exit after its stop; see munsu service status", old, label)
	case err != nil:
		return err
	}
	return s.m.start(label)
}

// Uninstalled is what uninstall did.
type Uninstalled struct {
	Service      string `json:"service"`
	Registration string `json:"registration"`
	Removed      bool   `json:"removed"`
}

// Uninstall unloads the service, waits for the manager to drop its job and its watcher to exit,
// and removes its registration. It touches nothing in the home: no task, pane, queue or config.
func (s *Service) Uninstall(h store.Home, environ []string) (Uninstalled, error) {
	u, err := s.unit(h, environ)
	if err != nil {
		return Uninstalled{}, err
	}
	out := Uninstalled{Service: u.Label, Registration: s.m.path(u.Label)}
	if s.m.bound(u.Label) {
		if err := s.unload(u.Label); err != nil {
			return out, err
		}
	}
	if err := s.wait(exitWait, func() bool { return s.gone(h, u.Label, 0) }); err != nil {
		return out, fmt.Errorf("the watcher of service %s did not exit within %s; see munsu service status", u.Label, exitWait)
	}
	err = os.Remove(out.Registration)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.Removed = true
	return out, s.m.reload()
}

// Status is the service of a home as status reports it.
type Status struct {
	Service      string `json:"service"`
	Manager      string `json:"manager"`
	Registration string `json:"registration"`
	Registered   bool   `json:"registered"`
	Loaded       bool   `json:"loaded"`
	// State is unregistered, registered (not loaded), failed (loaded, with no live watcher of
	// its own), running (not ready yet), ready or stale.
	State string `json:"state"`
	// Watcher is the home's watcher's readiness, whatever runs it; PID and Beat are set while one
	// runs.
	Watcher string    `json:"watcher"`
	PID     int       `json:"pid,omitempty"`
	Beat    time.Time `json:"beat,omitzero"`
	// Current is whether the registration is what install would write now.
	Current bool `json:"current"`
	// Differs is what it differs in when it is not.
	Differs []Diff `json:"differs,omitempty"`
	// RestartNeeded is whether munsu's executable is another file than the one the watcher
	// started from.
	RestartNeeded bool   `json:"restart_needed"`
	Next          string `json:"next,omitempty"`
}

// Status reads h's service: its registration, whether the manager has it loaded and its
// watcher's readiness. It changes nothing.
func (s *Service) Status(h store.Home, environ []string) (Status, error) {
	u, err := s.unit(h, environ)
	if err != nil {
		return Status{}, err
	}
	st := Status{Service: u.Label, Manager: s.m.name(), Registration: s.m.path(u.Label), State: "unregistered"}
	data, err := store.ReadNoFollow(st.Registration, 1<<20)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return st, err
	}
	st.Registered, st.Current = err == nil, err == nil && bytes.Equal(data, s.m.render(u))
	var drops bool
	if st.Registered && !st.Current {
		st.Differs, drops = s.differ(data, u)
	}
	st.Loaded = st.Registered && s.m.loaded(u.Label)
	w, b := beat.Readiness(h, proc.Probe, s.now())
	st.Watcher = w
	if w == beat.WatcherStarting || w == beat.WatcherReady || w == beat.WatcherStale {
		st.PID, st.Beat = b.Ident.PID, b.Time.UTC()
	}
	switch {
	case !st.Registered:
	case !st.Loaded:
		st.State = "registered"
	case b.Service != u.Label || w == beat.WatcherStopped || w == beat.WatcherUnknown:
		st.State = "failed"
	case w == beat.WatcherStarting:
		st.State = "running"
	default:
		st.State = w
	}
	if st.State == "running" || st.State == beat.WatcherReady || st.State == beat.WatcherStale {
		x, err := beat.ExeOf(u.Argv[0])
		st.RestartNeeded = err != nil || x != b.Exe
	}
	switch {
	case w != beat.WatcherReady:
		// A registration that differs by more than dropped servers may be what keeps the watcher
		// down, and restart loads it as it is, so install is named for a watcher that is not stale.
		if w != beat.WatcherStale && len(st.Differs) > 0 && !drops {
			st.Next = Step{Verb: Reinstall}.String()
		} else {
			st.Next = NextStep(w, b.Ident.PID, st.Registered).String()
		}
		if len(st.Differs) > 0 {
			st.Next += "; the registration differs: " + Names(st.Differs)
		}
	case st.State == "unregistered":
		st.Next = Step{Verb: Install}.String()
	case st.State == "registered" || st.State == "failed" || !st.Current:
		st.Next = Step{Verb: Reinstall}.String()
		if drops {
			pairs := make([]string, len(st.Differs))
			for i, d := range st.Differs {
				pairs[i] = d.Key + "=" + d.Registered
			}
			st.Next = "use a shell with " + strings.Join(pairs, " and ") + "; this one would drop it from the registration"
		}
	case st.RestartNeeded:
		st.Next = Step{Verb: Restart}.String()
	}
	return st, nil
}

// unload unloads the service and waits for the manager to drop its job: launchd's bootout returns
// before the job has exited, and a bootstrap meanwhile fails.
func (s *Service) unload(label string) error {
	if err := s.m.unload(label); err != nil {
		return err
	}
	if err := s.wait(exitWait, func() bool { return !s.m.loaded(label) }); err != nil {
		return fmt.Errorf("%s still had service %s loaded %s after its unload; see munsu service status", s.m.name(), label, exitWait)
	}
	return nil
}

// ready waits for the service's ready watcher, one other than pid old when old is not 0.
func (s *Service) ready(h store.Home, label string, old int) (beat.Beat, error) {
	var w string
	var b beat.Beat
	err := s.wait(readyWait, func() bool {
		w, b = beat.Readiness(h, proc.Probe, s.now())
		return w == beat.WatcherReady && b.Service == label && (old == 0 || b.Ident.PID != old)
	})
	if err == nil {
		return b, nil
	}
	if old != 0 && b.Service == label && b.Ident.PID == old {
		return b, fmt.Errorf("no new watcher of service %s was ready within %s: pid %d, the one before, still runs; see munsu service status", label, readyWait, old)
	}
	if b.Service != label && w != beat.WatcherStopped && w != beat.WatcherUnknown {
		return b, fmt.Errorf("the watcher of service %s was not ready within %s: watcher pid %d, which no service runs, holds %s; stop it, then see munsu service status", label, readyWait, b.Ident.PID, h.WatchLock())
	}
	return b, fmt.Errorf("the watcher of service %s was not ready within %s (it is %s); see munsu service status", label, readyWait, w)
}

// gone is whether no watcher of the service runs, or only one other than pid old when old is
// not 0.
func (s *Service) gone(h store.Home, label string, old int) bool {
	w, b := beat.Readiness(h, proc.Probe, s.now())
	return w == beat.WatcherStopped || b.Service != label || old != 0 && b.Ident.PID != old
}

// wait polls ok until it holds or d passes.
func (s *Service) wait(d time.Duration, ok func() bool) error {
	for end := s.now().Add(d); !ok(); s.sleep(poll) {
		if s.now().After(end) {
			return errors.New("timed out")
		}
	}
	return nil
}
