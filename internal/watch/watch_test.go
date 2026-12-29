package watch

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/testwait"
)

// fakeHost writes the ident exec-seat would write, and records rings, notifies and kills. Jobs
// call it at once, as they call a real host, so mu guards it.
type fakeHost struct {
	mu       sync.Mutex
	f        *fixture
	state    map[string]proc.State
	screen   map[string][]string
	scroll   map[string][]string // the scrollback above a tag's screen
	spawned  []string
	killed   []string
	rings    []string
	notifies []string
	notes    []string // each Notify's text
	reports  []string // each sidebar call: "<tag> <summary>|<progress>", or "needs <text>"
	report   error
	start    time.Time
	fail     string   // a tag prefix whose spawns fail
	killFail string   // a tag whose kill fails
	killMsg  string   // that kill's error, when set
	readFail string   // a tag whose screen read fails
	ringFail string   // a tag whose Ring fails
	held     string   // a tag whose Ring the host holds, as tmux does while someone types in it
	gone     []string // tags whose pane is gone, by Kill or by hand: Read answers pane.ErrGone
	dead     []string // tags whose pane reads dead, as tmux's once it reaps and drains its process
	// husk is the screen of a pane under a seat's tag whose process is not the seat's, as herdr
	// restores after its server restarts. A call whose ident is not the seat's reaches it; with
	// no husk, such a call finds no pane.
	husk    map[string][]string
	failMsg string // appended to that spawn's error
	// crash is a tag whose spawn or kill ends its goroutine once done, as a watcher crash would
	// stop it.
	crash   string
	crashed chan struct{} // closed before Goexit runs its goroutine's defers
	onNeeds func()        // runs once, inside the next ReportNeeds
	// noSidebar makes it a host with no sidebar, as tmux and rex are.
	noSidebar bool
	// onRead, onAlive and onKill run once per tag, at the start of that tag's next Read, Alive or
	// Kill, outside mu.
	onRead, onAlive, onKill map[string]func()
}

// The caller holds mu, which once frees while the hook runs.
func (h *fakeHost) once(on map[string]func(), tag string) {
	if fn := on[tag]; fn != nil {
		delete(on, tag)
		h.mu.Unlock()
		fn()
		h.mu.Lock()
	}
}

func (h *fakeHost) Spawn(a pane.Addr, cwd, _ string, argv []string) (int, error) {
	tag := a.String()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.fail != "" && strings.HasPrefix(tag, h.fail) {
		return 0, fmt.Errorf("spawn of %s failed%s", tag, h.failMsg)
	}
	h.spawned = append(h.spawned, tag)
	h.state[tag] = proc.Alive
	h.gone = slices.DeleteFunc(h.gone, func(g string) bool { return g == tag })
	h.dead = slices.DeleteFunc(h.dead, func(g string) bool { return g == tag })
	id, seat, _ := strings.Cut(tag, "/")
	err := store.WriteYAML(taskdir.Dir(h.f.e.Home.Tasks(id)).Seat(seat).Ident(), proc.Ident{PID: os.Getpid(), Start: h.start, Program: "fakeagent"})
	if tag == h.crash {
		close(h.crashed)
		runtime.Goexit()
	}
	return os.Getpid(), err
}
func (h *fakeHost) PanePID(a pane.Addr, _ proc.Ident) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if slices.Contains(h.gone, a.String()) {
		return 0, pane.ErrGone
	}
	if slices.Contains(h.dead, a.String()) {
		return 0, nil
	}
	return os.Getpid(), nil
}

func (h *fakeHost) proven(tag string, id proc.Ident) bool {
	t, seat, ok := strings.Cut(tag, "/")
	var rec proc.Ident
	return !ok || store.ReadYAML(taskdir.Dir(h.f.e.Home.Tasks(t)).Seat(seat).Ident(), 1<<20, &rec) == nil && rec.PID == id.PID && rec.SameStart(id)
}
func (h *fakeHost) Alive(a pane.Addr, _ proc.Ident) proc.State {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.once(h.onAlive, a.String())
	return h.state[a.String()]
}
func (h *fakeHost) Read(a pane.Addr, id proc.Ident, _ int) (pane.Screen, error) {
	tag := a.String()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.once(h.onRead, tag)
	if !h.proven(tag, id) {
		if husk, ok := h.husk[tag]; ok {
			return pane.Screen{Lines: husk, Visible: len(husk)}, nil
		}
		return pane.Screen{}, pane.ErrGone
	}
	if h.readFail != "" && strings.HasPrefix(tag, h.readFail) {
		return pane.Screen{}, errors.New("pane unreadable")
	}
	if slices.Contains(h.gone, tag) {
		return pane.Screen{}, pane.ErrGone
	}
	return pane.Screen{Lines: append(slices.Clone(h.scroll[tag]), h.screen[tag]...), Visible: len(h.screen[tag])}, nil
}
func (h *fakeHost) Ring(a pane.Addr, id proc.Ident) error {
	tag := a.String()
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.proven(tag, id) {
		if _, ok := h.husk[tag]; !ok {
			return pane.ErrGone
		}
		tag = "husk " + tag
	}
	if tag == h.held {
		return pane.ErrHeld
	}
	if tag == h.ringFail {
		return errors.New("no ring")
	}
	h.rings = append(h.rings, tag)
	return nil
}
func (h *fakeHost) Notify(a pane.Addr, text string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.notifies, h.notes = append(h.notifies, a.String()), append(h.notes, text)
	return nil
}
func (h *fakeHost) Report(a pane.Addr, id proc.Ident, summary, progress string) error {
	tag := a.String()
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.proven(tag, id) {
		if _, ok := h.husk[tag]; !ok {
			return pane.ErrGone
		}
		tag = "husk " + tag
	}
	h.reports = append(h.reports, tag+" "+summary+"|"+progress)
	return h.report
}
func (h *fakeHost) ReportNeeds(text string) error {
	h.mu.Lock()
	h.reports = append(h.reports, "needs "+text)
	fn, err := h.onNeeds, h.report
	h.onNeeds = nil
	h.mu.Unlock()
	if fn != nil {
		fn()
	}
	return err
}
func (h *fakeHost) Can() pane.Caps {
	if h.noSidebar {
		return pane.Caps{}
	}
	return pane.Caps{Report: h.Report, ReportNeeds: h.ReportNeeds}
}
func (h *fakeHost) Attach(pane.Addr, proc.Ident) error              { return nil }
func (h *fakeHost) AttachCmd(pane.Addr, proc.Ident) (string, error) { return "", nil }
func (h *fakeHost) Adopt() (pane.Addr, error)                       { return pane.LeadAddr("%1"), nil }
func (h *fakeHost) Kill(a pane.Addr, id proc.Ident) error {
	tag := a.String()
	h.mu.Lock()
	gone := slices.Contains(h.gone, tag) || slices.Contains(h.dead, tag)
	h.mu.Unlock()
	// As tmux does, a pane whose process id runs another program or is defunct is not closed;
	// one already gone or dead needs no proof. Unlike tmux, one whose pid is reaped or reused is.
	if !gone {
		got, err := h.f.sys.probe(id.PID)
		if err == nil && got.DefunctOf(id) || proc.Replaced(id, func(int) (proc.Ident, error) { return got, err }) != "" {
			return pane.ErrMismatch
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.once(h.onKill, tag)
	if h.killFail != "" && strings.HasPrefix(tag, h.killFail) {
		return errors.New(cmp.Or(h.killMsg, "pane server \x1b[31mdown\x1b[0m\r"))
	}
	h.killed = append(h.killed, tag)
	h.state[tag] = proc.Dead
	h.gone = append(h.gone, tag)
	if tag == h.crash {
		close(h.crashed)
		runtime.Goexit()
	}
	return nil
}

type leadHost struct {
	*fakeHost
	lead             pane.LeadScreen
	readErr, ringErr error
	reads            int
	onRead           func() // runs once, at the start of the next LeadRead, outside mu
}

func (h *leadHost) Can() pane.Caps {
	c := h.fakeHost.Can()
	c.LeadRead, c.LeadRing = h.LeadRead, h.LeadRing
	return c
}

func (h *leadHost) LeadRead(pane.Addr) (pane.LeadScreen, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if fn := h.onRead; fn != nil {
		h.onRead = nil
		h.mu.Unlock()
		fn()
		h.mu.Lock()
	}
	h.reads++
	return h.lead, h.readErr
}
func (h *leadHost) LeadRing(a pane.Addr, _ pane.LeadScreen) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ringErr == nil {
		h.rings = append(h.rings, a.String())
	}
	return h.ringErr
}

const fakeHarness = `name: fake
version_cmd: [echo, "1.0"]
command: [fakeagent]
session_new: [--session, "{session}"]
session_resume: [--resume, "{session}"]
isolate: {argv: [--isolate]}
prompt_arg: ["{prompt}"]
headless: {args: [--print, --session, "{session}"], format: claude-stream-json}
ready: [READY]
attention:
  trust_gate: ["TRUST?"]
  login_required: ["LOGIN?"]
  session_not_found: [NOSESSION]
  model_unavailable: [NOMODEL]
  usage_limit: [QUOTA]
  needs_input: ["DIALOG?"]
`

var fakeKey = func() string {
	a := &harness.Adapter{}
	if err := store.DecodeYAML([]byte(fakeHarness), a); err != nil {
		panic(err)
	}
	return a.ArgsKey("", "", nil)
}()

const duo = `name: duo
roles:
  soldier:  {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}
  reviewer: {harness: fake, count: 2, access: read, prompt: reviewer.md}
`

const stand = `name: stand
standing: true
roles:
  captain: {harness: fake, count: 1, access: none, prompt: soldier.md, can_start: true, can_spawn: [captain], can_manage: [review, restart, stop]}
limits: {max_seats: 2, max_depth: 1}
children: {layouts: [duo]}
`

const trio = `name: trio
roles:
  soldier:  {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}
  helper:   {harness: fake, count: 1, access: write, reports_to: soldier, prompt: soldier.md, worktree: clone}
  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md}
`

const poll = `name: poll
roles:
  advisor: {harness: fake, count: 3, access: read, prompt: reviewer.md}
council: true
`

const fakeScript = `#!/bin/sh
d=$(dirname "$0")
cp "$HOME/.munsu/watch.pid" "$d/$2.pid" 2>/dev/null
cat >> "$d/$2.all"
echo >> "$d/$2.all"
[ -f "$d/$2.sh" ] && . "$d/$2.sh"
cat "$d/$2.out" 2>/dev/null || echo '{"ok":true}'
`

type fixture struct {
	t       testing.TB
	e       task.Env
	host    *fakeHost
	primary string
	clock   time.Time
	asleep  time.Duration // how much of clock's run the machine slept, or the clock was set by
	cmu     sync.Mutex    // guards clock while a Run's jobs read it
	logs    []string
	w       *watcher
	sys     *sys
}

func git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

const fixtureGitconfig = "[user]\n\tname = Human\n\temail = h@x\n"

var repoTemplate string

// atStart is a runner made before any test's signal.Notify, so it reads the signals the test
// binary inherited ignored.
var atStart = plugin.CallerRunner()

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "watch-repo")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	repoTemplate = filepath.Join(dir, "repo")
	gc := filepath.Join(dir, "gitconfig")
	if err := os.WriteFile(gc, []byte(fixtureGitconfig), 0o400); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	// The tests' own git calls read this, and no test may change it; munsu reads each fixture's
	// Env.Environ.
	os.Setenv("HOME", dir)
	os.Setenv("GIT_CONFIG_GLOBAL", gc)
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	os.MkdirAll(repoTemplate, 0o700)
	os.WriteFile(filepath.Join(repoTemplate, "a.txt"), []byte("a\n"), 0o644)
	// Don't let background maintenance modify the template while tests copy it.
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "a.txt"}, {"commit", "-q", "-m", "init"}} {
		cmd := exec.Command("git", append([]string{"-c", "maintenance.auto=false"}, args...)...)
		cmd.Dir = repoTemplate
		if out, err := cmd.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "git %v: %v: %s", args, err, out)
			os.RemoveAll(dir)
			os.Exit(1)
		}
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func newFixture(t testing.TB) *fixture {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	noErr(t, err)
	gc := filepath.Join(dir, "gitconfig")
	noErr(t, os.WriteFile(gc, []byte(fixtureGitconfig), 0o600))
	environ := slices.Concat(os.Environ(), []string{"HOME=" + dir, "GIT_CONFIG_GLOBAL=" + gc, "GIT_CONFIG_NOSYSTEM=1"})
	primary := filepath.Join(dir, "repo")
	noErr(t, os.CopyFS(primary, os.DirFS(repoTemplate)))
	h := store.Home{Root: filepath.Join(dir, ".munsu")}
	for f, body := range map[string]string{h.Harnesses("fake.yaml"): fakeHarness, h.Layouts("duo.yaml"): duo, h.Layouts("stand.yaml"): stand, h.Layouts("trio.yaml"): trio, h.Layouts("poll.yaml"): poll,
		h.Verified(): "rows:\n- {harness: fake, version: \"1.0\", provider: git-worktree, args: " + fakeKey + "}\n- {harness: fake, version: \"1.0\", provider: clone, args: " + fakeKey + "}\n- {harness: fake, version: \"1.0\", provider: direct, args: " + fakeKey + "}\n"} {
		noErr(t, errors.Join(os.MkdirAll(filepath.Dir(f), 0o700), os.WriteFile(f, []byte(body), 0o600)))
	}
	c := &config.Config{MaxTasks: 16, Defaults: config.Defaults{Host: "fake", Layout: "duo", Worktree: "git-worktree"},
		Projects: map[string]config.Project{"p": {Path: primary}}}
	noErr(t, store.WriteYAML(h.Config(), c))
	f := &fixture{t: t, primary: primary, clock: time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)}
	f.host = &fakeHost{f: f, state: map[string]proc.State{}, screen: map[string][]string{}, scroll: map[string][]string{}}
	f.e = task.Env{Home: h, Config: c, Plugins: plugin.Open(h, c, environ, plugin.CallerRunner()), Environ: environ, Host: func(name string) (pane.Host, error) {
		if name != "fake" {
			return nil, os.ErrNotExist
		}
		return f.host, nil
	}, Sys: task.OS(), RunHead: formula.Head}
	f.sys = realSys()
	f.sys.useWaker = false
	f.sys.now, f.sys.sleep, f.sys.log = func() time.Time { f.cmu.Lock(); defer f.cmu.Unlock(); return f.clock }, func(time.Duration) {}, log.New(os.Stderr, "", log.LstdFlags)
	epoch := f.clock
	f.sys.awake = func() time.Duration { f.cmu.Lock(); defer f.cmu.Unlock(); return f.clock.Sub(epoch) - f.asleep }
	f.w = newWatcher(context.Background(), f.e, f.sys)
	f.w.log = func(s string) { f.logs = append(f.logs, s) }
	// As run does once it returns, so a headless run that ends later wakes no watcher in a home
	// that is being removed.
	t.Cleanup(func() {
		f.w.jobs.Wait()
		f.w.emu.Lock()
		defer f.w.emu.Unlock()
		f.w.runEnded = true
	})
	return f
}

func (f *fixture) start(id, layout string) *task.Task {
	f.t.Helper()
	tk, err := task.Start(context.Background(), f.e, task.StartOpts{ID: id, Brief: "do it", Project: "p", Layout: layout})
	if err != nil {
		f.t.Fatal(err)
	}
	return tk
}

func (f *fixture) key(kind, id string, parts ...any) string {
	tk := f.about(id)
	s := []string{kind, tk.ID, tk.UUID}
	for _, p := range parts {
		s = append(s, fmt.Sprint(p))
	}
	return strings.Join(s, "_")
}

func (f *fixture) nk(kind task.NoticeKind, id, seat string, rest ...any) task.NoticeKey {
	return f.about(id).NoticeKey(kind, seat, rest...)
}

func (f *fixture) about(id string) *task.Task {
	if k, err := task.Load(f.e, id); err == nil {
		return k
	}
	return &task.Task{ID: id}
}

func (f *fixture) advance(d time.Duration) {
	f.cmu.Lock()
	defer f.cmu.Unlock()
	f.clock = f.clock.Add(d)
}

// sleep moves the wall clock alone, as a machine's sleep does and as setting it does.
func (f *fixture) sleep(d time.Duration) {
	f.cmu.Lock()
	defer f.cmu.Unlock()
	f.clock, f.asleep = f.clock.Add(d), f.asleep+d
}

// stopped moves task id's dir into tasks/.done in one rename, listed first, as munsu stop does.
func (f *fixture) stopped(id string) {
	f.t.Helper()
	done := f.record(taskdir.RecordName(id, 1700000000))
	if err := os.Rename(f.path(id), done); err != nil {
		f.t.Fatal(err)
	}
}

// record is the dir of tasks/.done record name, listed in the index as a stop lists the record
// it moves.
func (f *fixture) record(name string) string {
	f.t.Helper()
	noErr(f.t, task.IndexDone(f.e, name))
	return f.e.Home.Done(name)
}

// setenv sets k=v in the env munsu reads, the watcher's included; the last entry for a key wins.
func (f *fixture) setenv(k, v string) {
	f.e.Environ = slices.Concat(f.e.Environ, []string{k + "=" + v})
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	f.w.e.Environ = f.e.Environ
}

func (f *fixture) seatEnv(id, seat string) task.Env {
	e := f.e
	e.Task, e.Seat = id, seat
	return e
}

func (f *fixture) path(elem ...string) string {
	return f.e.Home.Tasks(elem...)
}

func (f *fixture) dir(id string) taskdir.Dir       { return taskdir.Dir(f.e.Home.Tasks(id)) }
func (f *fixture) sd(id, s string) taskdir.SeatDir { return f.dir(id).Seat(s) }
func (f *fixture) read(p string) string            { data, _ := os.ReadFile(p); return string(data) }

func (f *fixture) seat(id, s string) *taskdir.Seat {
	st, err := f.sd(id, s).Seat()
	if err != nil {
		f.t.Fatal(err)
	}
	return st
}

// commitLocal hands in for a seat of a project whose copy_ignored names .env, with a commit that adds
// it and one that removes it when add is set, and returns the seat.
func (f *fixture) commitLocal(id, seat string, add bool) string {
	p := f.e.Config.Projects["p"]
	p.CopyIgnored = []string{".env"}
	f.e.Config.Projects["p"] = p
	noErr(f.t, store.WriteYAML(f.e.Home.Config(), f.e.Config))
	noErr(f.t, os.WriteFile(filepath.Join(f.primary, ".git/info/exclude"), []byte(".env\n"), 0o600))
	tree := f.seat(id, seat).Tree.Path
	for _, dir := range []string{f.primary, tree} {
		noErr(f.t, os.WriteFile(filepath.Join(dir, ".env"), []byte("TOKEN=sesame"), 0o600))
	}
	if add {
		git(f.t, tree, "add", "-f", ".env")
		git(f.t, tree, "commit", "-q", "-m", "env")
		git(f.t, tree, "rm", "-q", ".env")
	}
	f.handInAs(id, seat)
	return seat
}

func (f *fixture) handIn(id string) string { return f.handInAs(id, "soldier-1") }

func (f *fixture) handInAs(id, seat string) string { return f.handInWith(id, seat, "summary of "+seat) }

func (f *fixture) handInWith(id, seat, body string) string {
	f.t.Helper()
	tree := f.seat(id, seat).Tree.Path
	os.WriteFile(filepath.Join(tree, "b.txt"), []byte(f.clock.String()), 0o644)
	git(f.t, tree, "add", "b.txt")
	git(f.t, tree, "commit", "-q", "-m", "b")
	if err := task.Done(context.Background(), f.seatEnv(id, seat), "", []byte(body)); err != nil {
		f.t.Fatal(err)
	}
	return git(f.t, tree, "rev-parse", "HEAD")
}

func (f *fixture) asSeat(id, seat string, args ...string) {
	f.t.Helper()
	tk, err := task.Load(f.e, id)
	if err != nil {
		f.t.Fatal(err)
	}
	n, e := tk.Identity(seat)
	git(f.t, f.primary, append([]string{"-c", "user.name=" + n, "-c", "user.email=" + e}, args...)...)
}

func (f *fixture) side() {
	f.t.Helper()
	git(f.t, f.primary, "switch", "-q", "-c", "side")
	os.WriteFile(filepath.Join(f.primary, "c.txt"), nil, 0o644)
	git(f.t, f.primary, "add", "c.txt")
	git(f.t, f.primary, "commit", "-q", "-m", "c")
	git(f.t, f.primary, "switch", "-q", "main")
}

func (f *fixture) vote(id, seat, v string) {
	f.t.Helper()
	if err := task.Done(context.Background(), f.seatEnv(id, seat), v, []byte("reasons of "+seat)); err != nil {
		f.t.Fatal(err)
	}
}

// writeDone writes rw/done as a seat may by hand, past what munsu done accepts: a second
// verdict, which the watcher ignores as late.
func (f *fixture) writeDone(id, seat string, h taskdir.Handin) {
	f.t.Helper()
	if err := store.WriteYAML(f.sd(id, seat).Done(), h); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) inbox(id, seat string) []string {
	ents, _ := os.ReadDir(f.sd(id, seat).Inbox())
	var n []string
	for _, d := range ents {
		n = append(n, d.Name())
	}
	return n
}

func (f *fixture) notice(id, name string, want, not []string) {
	f.t.Helper()
	n := f.read(filepath.Join(f.sd(id, taskdir.Lead).Inbox(), name))
	for _, w := range want {
		if !strings.Contains(n, w) {
			f.t.Fatalf("notice lacks %q: %q", w, n)
		}
	}
	for _, w := range not {
		if strings.Contains(n, w) {
			f.t.Fatalf("notice has %q: %q", w, n)
		}
	}
}

func execs(f *fixture, seat string) {
	f.t.Helper()
	id, err := f.sd("t1", seat).ReadIdent()
	if err != nil {
		f.t.Fatal(err)
	}
	f.sys.probe = func(pid int) (proc.Ident, error) {
		return proc.Ident{PID: pid, Start: id.Start, Program: "/bin/other --flag"}, nil
	}
}

func (f *fixture) plugin(name, hooks string, outs map[string]string) string {
	f.t.Helper()
	dir := f.e.Home.Plugins(name)
	if err := errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(filepath.Join(dir, "plugin.yaml"), []byte("name: "+name+"\nexec: run\nplatforms: [darwin, linux]\nhooks: ["+hooks+"]\n"), 0o600),
		os.WriteFile(filepath.Join(dir, "run"), []byte(fakeScript), 0o700)); err != nil {
		f.t.Fatal(err)
	}
	for hook, out := range outs {
		if err := os.WriteFile(filepath.Join(dir, hook+".out"), []byte(out), 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	if err := f.e.Plugins.Enable(name, "", nil); err != nil {
		f.t.Fatal(err)
	}
	return dir
}

func (f *fixture) handins(id, s string) []string {
	var rs []string
	for _, dir := range []string{f.sd(id, s).AnsweredHandin(), f.sd(id, s).Handin()} {
		ents, _ := os.ReadDir(dir)
		for _, d := range ents {
			var h taskdir.Answer
			store.ReadYAML(filepath.Join(dir, d.Name()), 1<<20, &h)
			rs = append(rs, h.Result)
		}
	}
	return rs
}

func (f *fixture) files() {
	f.w.files()
	f.w.jobs.Wait()
}

func (f *fixture) panes() {
	f.w.panes()
	f.w.jobs.Wait()
}

func (f *fixture) child() {
	f.start("boss", "stand")
	for id, parent := range map[string]string{"kid": "boss/captain-1", "gk": "kid/soldier-1"} {
		f.start(id, "")
		var tk task.Task
		store.ReadYAML(f.dir(id).TaskYAML(), 1<<20, &tk)
		tk.Lead, tk.Parent = pane.Addr{}, parent
		if err := store.WriteYAML(f.dir(id).TaskYAML(), &tk); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *fixture) unload(id string) func() {
	return func() {
		good, _ := os.ReadFile(f.dir(id).TaskYAML())
		os.WriteFile(filepath.Join(f.e.Home.Root, id+".yaml"), good, 0o600)
		os.WriteFile(f.dir(id).TaskYAML(), []byte("{\n"), 0o600)
	}
}

const (
	m1 = "11111111-1111-4111-8111-111111111111"
	m2 = "22222222-2222-4222-8222-222222222222"
	m3 = "33333333-3333-4333-8333-333333333333"
	m4 = "44444444-4444-4444-8444-444444444444"
	m5 = "55555555-5555-4555-8555-555555555555"
	m6 = "66666666-6666-4666-8666-666666666666"
	m7 = "77777777-7777-4777-8777-777777777777"
	m8 = "88888888-8888-4888-8888-888888888888"
)

func (f *fixture) unacked(id, seat string) []string {
	f.t.Helper()
	mail, err := f.load(id).UnackedMail(seat)
	if err != nil {
		f.t.Fatal(err)
	}
	return mail
}

func (f *fixture) waits(id, seat string) []taskdir.HandinWait {
	f.t.Helper()
	ws, err := f.load(id).HandinWaits(seat)
	if err != nil {
		f.t.Fatal(err)
	}
	return ws
}

func (f *fixture) load(id string) *task.Task {
	f.t.Helper()
	tk, err := task.Load(f.e, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return tk
}

func (f *fixture) pass() bool {
	f.t.Helper()
	ok := f.w.reload()
	if ok {
		f.files()
	}
	return ok
}

// stale gives the watcher the older config before, as a watcher started before
// `munsu plugin enable` has it.
func (f *fixture) stale(before *config.Config) {
	f.w.e.Config, f.w.e.Plugins = before, plugin.Open(f.e.Home, before, f.e.Environ, f.sys.runner)
}

// padded is good with a trailing comment that makes it n bytes.
func padded(good []byte, n int) []byte {
	return append(append(append(slices.Clip(good), '#'), bytes.Repeat([]byte("x"), n-len(good)-2)...), '\n')
}

// BenchmarkFiles times one watcher file pass over tasks tasks of seats write seats each, warm:
// idle, with nothing to route, and mail-active, after each seat posts its lead a message.
func BenchmarkFiles(b *testing.B) {
	for _, tasks := range []int{1, 8} {
		for _, seats := range []int{2, 8} {
			f := newFixture(b)
			ly := fmt.Sprintf("name: bench\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}\n  helper: {harness: fake, count: %d, access: write, prompt: soldier.md}\n  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md}\n", seats-1)
			noErr(b, os.WriteFile(f.e.Home.Layouts("bench.yaml"), []byte(ly), 0o600))
			var from []task.Env
			for i := range tasks {
				id := fmt.Sprintf("t%d", i)
				f.start(id, "bench")
				from = append(from, f.seatEnv(id, "soldier-1"))
				for j := range seats - 1 {
					from = append(from, f.seatEnv(id, fmt.Sprintf("helper-%d", j+1)))
				}
			}
			f.files()
			b.Run(fmt.Sprintf("tasks=%d/seats=%d/idle", tasks, seats), func(b *testing.B) {
				for b.Loop() {
					f.files()
				}
			})
			b.Run(fmt.Sprintf("tasks=%d/seats=%d/mail", tasks, seats), func(b *testing.B) {
				for b.Loop() {
					b.StopTimer()
					for _, e := range from {
						if _, err := task.Send(e, "lead", []byte("progress"), false, false); err != nil {
							b.Fatal(err)
						}
					}
					b.StartTimer()
					f.files()
				}
			})
		}
	}
}

func noErr(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestActiveRunRead(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, blocked := range []bool{false, true} {
		if blocked {
			path := formula.ActiveRuns(f.e.Home)
			noErr(t, os.MkdirAll(filepath.Dir(path), 0o700))
			noErr(t, os.WriteFile(path, nil, 0o600))
		}
		active, _ := f.w.files()
		f.w.jobs.Wait()
		if active != blocked || strings.Contains(strings.Join(f.logs, " "), "formula runs:") != blocked {
			t.Fatalf("unreadable=%t active=%t logs=%v", blocked, active, f.logs)
		}
	}
}

// A blocked dispatch must not occupy the job that advances another workflow.
func TestGatesDuringDispatch(t *testing.T) {
	f := newFixture(t)
	h := f.e.Home
	p := f.e.Config.Projects["p"]
	p.RequiredChecks = []config.RequiredCheck{{Name: "ready", Command: []string{"test", "-f", "a.txt"}}}
	f.e.Config.Projects["p"] = p
	noErr(t, os.MkdirAll(h.Formulas(), 0700))
	noErr(t, os.WriteFile(h.Formulas("build.yaml"), []byte("name: build\nsteps:\n  - {id: write, layout: duo, brief: work}\n  - {id: ci, kind: check, of: write, trigger: true}\n"), 0600))
	r, err := formula.Instantiate(f.e, "build", nil, formula.RunOptions{StartOpts: task.StartOpts{Project: "p"}})
	noErr(t, err)
	f.files()
	tk, err := task.Load(f.e, r.Steps[0].Task)
	noErr(t, err)
	next, err := formula.Instantiate(f.e, "build", nil, formula.RunOptions{StartOpts: task.StartOpts{Project: "p"}})
	noErr(t, err)
	lock, err := store.LockFile(syscall.LOCK_EX, func() (*os.File, error) { return os.OpenFile(h.SpawnLock(), os.O_RDWR, 0600) })
	noErr(t, err)
	defer store.Unflock(lock)
	f.w.files()
	testwait.Until(t, 20*time.Second, 10*time.Millisecond, func() bool {
		q, err := task.Queue(f.e)
		return err == nil && len(q) == 1 && q[0].ID == next.Steps[0].Task && q[0].State == task.QueueStarting
	}, "second workflow did not start dispatch")
	noErr(t, tk.Dir().WriteHandedIn(tk.BaseSha))
	f.w.files()
	testwait.Until(t, 20*time.Second, 10*time.Millisecond, func() bool { return tk.Gate(f.e, tk.BaseSha).State == task.GatePassed }, "ready gate waited for unrelated start")
}
