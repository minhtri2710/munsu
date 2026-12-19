package web

import (
	"bufio"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/api"
	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// fakeHost is a pane host whose panes are processes of this test: Spawn runs sleep in a process
// group of its own and writes the seat's ident as exec-seat would, and Kill ends that group as
// closing a pane does. With unknown set every seat reads unknown, as an unreachable host does.
// Type records what is typed into each pane and View serves its screen; with noType the host
// has neither, as rex.
type fakeHost struct {
	mu      sync.Mutex
	unknown bool
	noType  bool
	panes   map[string]*exec.Cmd
	typed   map[string][]byte
	screens map[string][]string
}

func (f *fakeHost) typeIn(a pane.Addr, _ proc.Ident, input []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.panes[a.String()] == nil {
		return pane.ErrGone
	}
	f.typed[a.String()] = append(f.typed[a.String()], input...)
	return nil
}

func (f *fakeHost) view(a pane.Addr, _ proc.Ident, _ int) (pane.View, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.screens[a.String()]
	// A pane whose process ended is kept with its last screen, as tmux keeps it.
	c := f.panes[a.String()]
	dead := c == nil || syscall.Kill(c.Process.Pid, 0) != nil
	return pane.View{Lines: append([]string(nil), l...), Rows: len(l), Cols: 80, CursorY: -1, Dead: dead}, nil
}

func (f *fakeHost) typedInto(tag string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return string(f.typed[tag])
}

func (f *fakeHost) show(tag string, lines ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.screens[tag] = lines
}

func (f *fakeHost) Spawn(a pane.Addr, _, transcript string, _ []string) (int, error) {
	c := exec.Command("sleep", "300")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		return 0, err
	}
	go c.Wait()
	id, err := proc.Probe(c.Process.Pid)
	if err != nil {
		return 0, err
	}
	id.Program = "sleep"
	if err := store.WriteYAML(taskdir.SeatDir(filepath.Dir(transcript)).Ident(), id); err != nil {
		return 0, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.panes[a.String()] = c
	return c.Process.Pid, nil
}

func (f *fakeHost) pid(a pane.Addr) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.panes[a.String()]; c != nil {
		return c.Process.Pid
	}
	return 0
}

func (f *fakeHost) setUnknown(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unknown = on
}

func (f *fakeHost) PanePID(a pane.Addr, _ proc.Ident) (int, error) {
	if pid := f.pid(a); pid != 0 {
		return pid, nil
	}
	return 0, pane.ErrGone
}

func (f *fakeHost) Alive(_ pane.Addr, id proc.Ident) proc.State {
	f.mu.Lock()
	unknown := f.unknown
	f.mu.Unlock()
	if unknown {
		return proc.Unknown
	}
	return proc.Running(id, proc.Probe)
}

func (f *fakeHost) Read(pane.Addr, proc.Ident, int) (pane.Screen, error) { return pane.Screen{}, nil }
func (f *fakeHost) Ring(pane.Addr, proc.Ident) error                     { return nil }
func (f *fakeHost) Notify(pane.Addr, string) error                       { return nil }
func (f *fakeHost) Attach(pane.Addr, proc.Ident) error                   { return nil }
func (f *fakeHost) AttachCmd(a pane.Addr, _ proc.Ident) (string, error) {
	return "attach " + a.String(), nil
}
func (f *fakeHost) Adopt() (pane.Addr, error) { return pane.Addr{}, pane.ErrNoPane }
func (f *fakeHost) Can() pane.Caps {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.noType {
		return pane.Caps{}
	}
	return pane.Caps{Type: f.typeIn, View: f.view}
}

func (f *fakeHost) Kill(a pane.Addr, _ proc.Ident) error {
	if pid := f.pid(a); pid != 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	return nil
}

func (f *fakeHost) killAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.panes {
		_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", append([]string{"-C", dir, "-c", "core.hooksPath=/dev/null"}, args...)...)
	c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

type actionRig struct {
	srv   string
	h     store.Home
	host  *fakeHost
	sha   string
	watch *os.File
	logs  *strings.Builder
	// beforeLoad, once set, runs at the start of the next config load, then is cleared.
	beforeLoad *atomic.Pointer[func()]
}

// up makes the home's watcher ready, as a running munsu watch does: a fresh beat naming this
// process, with watch.lock held; down releases the lock, as a watcher that exits does.
func (r *actionRig) up(t *testing.T) {
	t.Helper()
	me, err := proc.Probe(os.Getpid())
	noErr(t, err)
	exe, err := os.Executable()
	noErr(t, err)
	x, err := beat.ExeOf(exe)
	noErr(t, err)
	now := time.Now()
	noErr(t, store.WriteYAML(r.h.WatchBeat(), beat.Beat{Ident: me, Ready: now, Time: now, Exe: x}))
	r.watch, err = store.LockFile(syscall.LOCK_EX|syscall.LOCK_NB, func() (*os.File, error) {
		return os.OpenFile(r.h.WatchLock(), os.O_CREATE|os.O_RDWR, 0o600)
	})
	noErr(t, err)
}

// uuid is the uuid of live task fix.login, "" when none is live.
func (r *actionRig) uuid(t *testing.T) string {
	t.Helper()
	tk, err := task.Load(task.Env{Home: r.h}, "fix.login")
	if err != nil {
		return ""
	}
	return tk.UUID
}

func (r *actionRig) down() {
	if r.watch != nil {
		store.Unflock(r.watch)
		r.watch = nil
	}
}

// newActionRig serves the workbench, with the API's journal stream, over a temp home whose
// config.yaml names project app, a git repo, and whose harness fake has a live pass.
func newActionRig(t *testing.T) *actionRig { return newRig(t, Config{}) }

// newRig is newActionRig with c's seat terminal timings.
func newRig(t *testing.T, c Config) *actionRig {
	t.Helper()
	h := store.Home{Root: t.TempDir()}
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	noErr(t, os.WriteFile(filepath.Join(repo, "README"), []byte("app\n"), 0o600))
	git(t, repo, "add", "README")
	git(t, repo, "commit", "-q", "-m", "init")
	sha := git(t, repo, "rev-parse", "HEAD")

	noErr(t, os.MkdirAll(h.Harnesses(), 0o700))
	noErr(t, os.WriteFile(h.Harnesses("fake.yaml"), []byte("name: fake\nversion_cmd: [sh, -c, \"echo fake 1.2.3\"]\ncommand: [fakeagent]\nisolate:\n  argv: [--isolated]\n"), 0o600))
	a, err := harness.Load("fake", h.Harnesses())
	noErr(t, err)
	v := &harness.Verified{}
	for _, p := range []string{"direct", "clone"} {
		noErr(t, v.Record(h, harness.VerifiedRow{Harness: "fake", Version: "1.2.3", Provider: p, Args: a.ArgsKey("", "", nil), Date: "2026-12-18"}))
	}
	noErr(t, os.WriteFile(h.Config(), []byte("projects:\n  app:\n    path: "+repo+"\n"), 0o600))

	host := &fakeHost{panes: map[string]*exec.Cmd{}, typed: map[string][]byte{}, screens: map[string][]string{}}
	t.Cleanup(host.killAll)
	beforeLoad := &atomic.Pointer[func()]{}
	load := func() (task.Env, error) {
		if f := beforeLoad.Swap(nil); f != nil {
			(*f)()
		}
		c, err := config.Load(h)
		if err != nil {
			return task.Env{}, err
		}
		return task.Env{Home: h, Config: c, Plugins: plugin.Open(h, c, os.Environ(), plugin.NewRunner()), Environ: os.Environ(), Sys: task.OS(),
			Host: func(string) (pane.Host, error) { return host, nil }}, nil
	}
	logs := &strings.Builder{}
	lg := log.New(logs, "", 0)
	c.Home, c.Load, c.Auth, c.Log, c.Events = h, load, func(s string) bool { return s == token }, lg, api.EventsHandler(h, lg)
	handler, err := New(c)
	noErr(t, err)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	r := &actionRig{srv: srv.URL, h: h, host: host, sha: sha, logs: logs, beforeLoad: beforeLoad}
	r.up(t)
	t.Cleanup(r.down)
	return r
}

var (
	idAttr  = regexp.MustCompile(`\sid="([^"]*)"`)
	idRef   = regexp.MustCompile(`\s(?:hx-target|hx-select|href)="#([^"]*)"`)
	plainID = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)
)

// unsafeIDs are the element ids in body, and the ids its hx-target, hx-select and in-page links
// name, that "#"+id does not select as written (a seat's dot reads as a class there, so htmx's
// lookup misses), and any id body holds twice.
func unsafeIDs(body string) []string {
	var bad []string
	seen := map[string]bool{}
	for _, m := range idAttr.FindAllStringSubmatch(body, -1) {
		if !plainID.MatchString(m[1]) || seen[m[1]] {
			bad = append(bad, m[1])
		}
		seen[m[1]] = true
	}
	for _, m := range idRef.FindAllStringSubmatch(body, -1) {
		if !plainID.MatchString(m[1]) {
			bad = append(bad, "#"+m[1])
		}
	}
	return bad
}

// TestTaskActions drives a task through the workbench as an operator would, each action calling
// the task function the CLI calls: for start, review, dismiss and both halves of stop a refusal
// row (409, its Why and Next step shown) and the nearest valid row; the task page from the real
// task dir at each stage; the journal streamed behind the session; every new route behind sign-in.
func TestTaskActions(t *testing.T) {
	r := newActionRig(t)
	browser := client(t)
	same := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin"}
	hx := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin", "HX-Request": "true"}
	if res, _ := do(t, browser, r.srv, call{"POST", "/login", same, url.Values{"token": {token}}}); res.StatusCode != 303 {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
	start := url.Values{"id": {"fix.login"}, "project": {"app"}, "brief": {"fix the login redirect"}, "harness": {"fake"}}
	uuid := func() string { return r.uuid(t) }
	const reader = "reviewer-1.r1"
	zero := strings.Repeat("0", 40)

	for _, c := range []struct {
		name   string
		before func()
		in     func() call
		code   int
		want   []string
		absent []string
	}{
		{"start without a brief is 400", nil, func() call {
			return call{"POST", "/tasks", hx, url.Values{"id": {"fix.login"}, "project": {"app"}}}
		}, 400, []string{"outcome-error", "brief"}, nil},
		{"start with the watcher down is refused", r.down, func() call { return call{"POST", "/tasks", hx, start} }, 409,
			[]string{"outcome-refused", ">Why<", "watcher is stopped", ">Next step<", "munsu watch"}, nil},
		{"start with the watcher ready starts", func() { r.up(t) }, func() call { return call{"POST", "/tasks", hx, start} }, 201,
			[]string{"Started fix.login", "href=\"/tasks/fix.login\""}, []string{">Back<"}},
		{"start of a live id is refused, as a page without htmx", nil, func() call { return call{"POST", "/tasks", same, start} }, 409,
			[]string{"<!doctype html>", ">Why<", "task fix.login exists", ">Next step<", "open fix.login to work on it", "href=\"/tasks/fix.login\"", "Or in a terminal", "munsu start fix.login"}, []string{">Back<"}},
		{"task page shows the seat", nil, func() call { return call{"GET", "/tasks/fix.login", nil, nil} }, 200,
			[]string{"data-seat=\"soldier-1\"", "alive", "fake", "direct", "main", "No review round yet", "data-events=", "/review", "/stop/preview", "class=\"next\"", "No hand-in yet"}, nil},
		{"review before a hand-in is refused", nil, func() call { return call{"POST", "/tasks/fix.login/review", hx, nil} }, 409,
			[]string{">Why<", "handed nothing in", ">Next step<", "open a review round from it", "Or in a terminal", "munsu review fix.login"}, []string{">Back<"}},
		{"review of a hand-in opens a round", func() {
			e := task.Env{Home: r.h, Sys: task.OS()}
			tk, err := task.Load(e, "fix.login")
			noErr(t, err)
			noErr(t, tk.TakeHandin(e, r.sha))
		}, func() call { return call{"POST", "/tasks/fix.login/review", hx, nil} }, 200, []string{"Round 1 opened"}, nil},
		{"htmx refresh of the page is its state alone", func() {
			// The reader fails the round, as munsu done and the watcher record it.
			tk, err := task.Load(task.Env{Home: r.h}, "fix.login")
			noErr(t, err)
			noErr(t, tk.SeatDir(reader).WriteMark(taskdir.Mark{Verdict: taskdir.VerdictFail, Rest: "req-1"}))
			noErr(t, tk.Dir().AppendRounds(taskdir.Round{N: 1, Sha: r.sha, Outcome: taskdir.RoundFail}))
		}, func() call { return call{"GET", "/tasks/fix.login", map[string]string{"HX-Request": "true"}, nil} }, 200,
			[]string{"id=\"task-state\"", "data-live", "data-round=\"1\"", "FAIL", "data-reader=\"" + reader + "\"", "id=\"" + domID("dismiss", r.sha, reader) + "\"", short(r.sha), "Round 1 failed", "dismiss it"},
			[]string{"<!doctype html>", "data-events="}},
		{"dismiss on another sha is refused", nil, func() call {
			return call{"POST", "/tasks/fix.login/dismiss", hx, url.Values{"seat": {reader}, "sha": {zero}, "reason": {"the retry is intended"}}}
		}, 409, []string{">Why<", "not " + zero, ">Next step<", "offers a Dismiss form", "Or in a terminal", "dismiss on the sha it reviewed"}, nil},
		{"dismiss on the round's sha passes it", nil, func() call {
			return call{"POST", "/tasks/fix.login/dismiss", hx, url.Values{"seat": {reader}, "sha": {r.sha}, "reason": {"the retry is intended"}}}
		}, 200, []string{"FAIL dismissed", "round 1 passed on " + r.sha}, nil},
		{"page shows the dismissal and offers no second one", nil, func() call { return call{"GET", "/tasks/fix.login", nil, nil} }, 200,
			[]string{"PASS", "dismissed: the retry is intended", "Round 1 passed"}, []string{"id=\"dismiss__"}},
		{"stop preview while a seat reads unknown is refused", func() { r.host.setUnknown(true) }, func() call {
			return call{"POST", "/tasks/fix.login/stop/preview", hx, url.Values{}}
		}, 409, []string{">Why<", "identity unknown", ">Next step<", "munsu attach"}, nil},
		{"stop preview names what the stop does", func() { r.host.setUnknown(false) }, func() call {
			return call{"POST", "/tasks/fix.login/stop/preview", hx, url.Values{}}
		}, 200, []string{"fix.login would stop", "action=\"/tasks/fix.login/stop\"", "name=\"uuid\" value=\"{uuid}\""}, nil},
		{"stop of another run is refused", nil, func() call {
			return call{"POST", "/tasks/fix.login/stop", hx, url.Values{"uuid": {"not-this-run"}}}
		}, 409, []string{">Why<", "another run", ">Next step<", "preview the stop again"}, nil},
		{"stop while a seat reads unknown is refused", func() { r.host.setUnknown(true) }, func() call {
			return call{"POST", "/tasks/fix.login/stop", hx, url.Values{"uuid": {uuid()}}}
		}, 409, []string{">Why<", "identity unknown", ">Next step<"}, nil},
		{"stop of the previewed run stops it", func() { r.host.setUnknown(false) }, func() call {
			return call{"POST", "/tasks/fix.login/stop", hx, url.Values{"uuid": {uuid()}}}
		}, 200, []string{"fix.login stopped"}, nil},
		{"stopped task page is its read-only record", nil, func() call { return call{"GET", "/tasks/fix.login", nil, nil} }, 200,
			[]string{"pill-stopped", "read-only", "data-round=\"1\"", "PASS"}, []string{"/stop/preview", "/review\"", "id=\"dismiss__", "class=\"next\"", "data-live", "action=\"/send\""}},
		{"stopped task's inbox says so and takes no mail", nil, func() call { return call{"GET", "/tasks/fix.login/inbox", nil, nil} }, 409,
			[]string{"fix.login stopped", "takes no more mail", "Or in a terminal", "lead mail is in"}, []string{"action=\"/send\"", "hx-trigger=\"every"}},
		{"unknown task is 404", nil, func() call { return call{"GET", "/tasks/no.such", nil, nil} }, 404, []string{"No such task"}, nil},
	} {
		if c.before != nil {
			c.before()
		}
		res, body := do(t, browser, r.srv, c.in())
		if res.StatusCode != c.code {
			t.Errorf("%s: status %d, want %d: %s", c.name, res.StatusCode, c.code, body)
			continue
		}
		if bad := unsafeIDs(body); len(bad) > 0 {
			t.Errorf("%s: ids or targets htmx cannot look up: %v", c.name, bad)
		}
		low := strings.ToLower(body)
		for _, w := range c.want {
			w = strings.ReplaceAll(w, "{uuid}", r.uuid(t))
			if !strings.Contains(low, strings.ToLower(w)) {
				t.Errorf("%s: body lacks %q", c.name, w)
			}
		}
		for _, w := range c.absent {
			if strings.Contains(low, strings.ToLower(w)) {
				t.Errorf("%s: body has %q", c.name, w)
			}
		}
	}
	if strings.Contains(r.logs.String(), token) {
		t.Error("logs hold the token")
	}

	// The journal streams through the session: the API's events under the workbench's sign-in,
	// ending once the stopped run's task.stopped is sent.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", r.srv+"/tasks/fix.login/events?follow=1", nil)
	noErr(t, err)
	req.Header.Set("Accept", "text/event-stream")
	res, err := browser.Do(req)
	noErr(t, err)
	defer res.Body.Close()
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("events: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	var kinds []string
	for sc := bufio.NewScanner(res.Body); sc.Scan(); {
		if k, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
			kinds = append(kinds, k)
		}
	}
	for _, k := range []string{taskdir.EventTaskStarted, taskdir.EventRoundOpened, taskdir.EventFailDismissed, taskdir.EventTaskStopped} {
		if !strings.Contains(strings.Join(kinds, " "), k) {
			t.Errorf("events stream lacks %s: %v", k, kinds)
		}
	}

	// Every route the actions added is behind sign-in.
	anon := client(t)
	for _, in := range []call{
		{"POST", "/tasks", same, start},
		{"GET", "/tasks/fix.login", map[string]string{"HX-Request": "true"}, nil},
		{"POST", "/tasks/fix.login/stop/preview", same, url.Values{}},
		{"POST", "/tasks/fix.login/stop", same, url.Values{"uuid": {"x"}}},
		{"POST", "/tasks/fix.login/review", same, nil},
		{"POST", "/tasks/fix.login/dismiss", same, url.Values{"seat": {reader}}},
		{"GET", "/tasks/fix.login/events?follow=1", map[string]string{"Accept": "text/event-stream"}, nil},
	} {
		if res, _ := do(t, anon, r.srv, in); res.StatusCode != 401 {
			t.Errorf("%s %s without a session: %d, want 401", in.method, in.path, res.StatusCode)
		}
	}
	if res, _ := do(t, anon, r.srv, call{"GET", "/tasks/fix.login", map[string]string{"Sec-Fetch-Mode": "navigate"}, nil}); res.StatusCode != 303 {
		t.Errorf("task page without a session: %d, want 303 to sign-in", res.StatusCode)
	}
}
