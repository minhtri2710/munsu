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
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/api"
	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/device"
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
	mu         sync.Mutex
	unknown    bool
	noType     bool
	panes      map[string]*exec.Cmd
	typed      map[string][]byte
	screens    map[string][]string
	beforeView atomic.Pointer[func()]
	views      atomic.Int32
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
	f.views.Add(1)
	if hook := f.beforeView.Swap(nil); hook != nil {
		(*hook)()
	}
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
	// ancestry, when set, is the processes above munsu serve.
	ancestry func() ([]string, error)
	srv      string
	h        store.Home
	host     *fakeHost
	sha      string
	watch    *os.File
	logs     *strings.Builder
	// beforeLoad, once set, runs at the start of the next config load, then is cleared.
	beforeLoad *atomic.Pointer[func()]
}

// fromTree reports whether the caller is the read of the workspace's tree.
func fromTree() bool {
	pc := make([]uintptr, 16)
	frames := runtime.CallersFrames(pc[:runtime.Callers(2, pc)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, ".(*server).readTree") {
			return true
		}
		if !more {
			return false
		}
	}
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
	for _, p := range []string{"direct", "clone", "git-worktree"} {
		noErr(t, v.Record(h, harness.VerifiedRow{Harness: "fake", Version: "1.2.3", Provider: p, Args: a.ArgsKey("", "", nil), Date: "2026-12-18"}))
	}
	noErr(t, os.WriteFile(h.Config(), []byte("projects:\n  app:\n    path: "+repo+"\n"), 0o600))

	host := &fakeHost{panes: map[string]*exec.Cmd{}, typed: map[string][]byte{}, screens: map[string][]string{}}
	t.Cleanup(host.killAll)
	beforeLoad := &atomic.Pointer[func()]{}
	var r *actionRig
	load := func() (task.Env, error) {
		// A window's tree feed loads too, at times of its own; the hook is a request's.
		if f := beforeLoad.Load(); f != nil && !fromTree() && beforeLoad.CompareAndSwap(f, nil) {
			(*f)()
		}
		c, err := config.Load(h)
		if err != nil {
			return task.Env{}, err
		}
		sys := task.OS()
		if r.ancestry != nil {
			sys.Ancestry = r.ancestry
		}
		return task.Env{Home: h, Config: c, Plugins: plugin.Open(h, c, os.Environ(), plugin.NewRunner()), Environ: os.Environ(), Sys: sys,
			Host: func(string) (pane.Host, error) { return host, nil }}, nil
	}
	if c.LAN != nil {
		c.LAN.Devices = device.NewStore(h)
	}
	logs := &strings.Builder{}
	lg := log.New(logs, "", 0)
	c.Home, c.Load, c.Log, c.Events = h, load, lg, api.EventsHandler(h, lg)
	r = &actionRig{h: h, host: host, sha: sha, logs: logs, beforeLoad: beforeLoad}
	handler, err := New(c)
	noErr(t, err)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	r.srv = srv.URL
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
// task dir at each stage; the journal streamed.
func TestTaskActions(t *testing.T) {
	r := newActionRig(t)
	browser := client(t)
	same := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin"}
	hx := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin", "HX-Request": "true"}
	start := url.Values{"id": {"fix.login"}, "project": {"app"}, "brief": {"fix the login redirect"}, "harness": {"fake"}}
	uuid := func() string { return r.uuid(t) }
	const reader = "reviewer-1.r1"
	zero := strings.Repeat("0", 40)
	board := func() call { return call{"GET", "/ui/tree", nil, nil} }
	home := func() call { return call{"GET", "/tasks", nil, nil} }
	reviews := func() call { return call{"GET", "/reviews", nil, nil} }
	agents := func() call { return call{"GET", "/agents", nil, nil} }
	in := func(lane string) string { return "\"lane\":\"" + lane + "\"" }
	// run is the uuid of the run the board rows read, kept for its record once it stops.
	run := ""
	live := func() *task.Task {
		tk, err := task.Load(task.Env{Home: r.h}, "fix.login")
		noErr(t, err)
		return tk
	}
	cfg, err := os.ReadFile(r.h.Config())
	noErr(t, err)
	// gate sets the project's required checks and what checks/<sha>.yaml of the round's sha holds:
	// "" none, else the record's uuid, or "corrupt"; failed records the check failing.
	gate := func(checks bool, rec string, failed bool) func() {
		return func() {
			body := string(cfg)
			if checks {
				body += "    required_checks: [{name: unit, command: [\"true\"]}]\n"
			}
			noErr(t, os.WriteFile(r.h.Config(), []byte(body), 0o600))
			d := live().Dir()
			_ = os.Remove(d.Checks(r.sha))
			if rec == "{run}" {
				rec = run
			}
			switch rec {
			case "":
			case "corrupt":
				noErr(t, os.MkdirAll(filepath.Dir(d.Checks(r.sha)), 0o700))
				noErr(t, os.WriteFile(d.Checks(r.sha), []byte("uuid: [\n"), 0o600))
			default:
				noErr(t, d.WriteChecks(taskdir.CheckRecord{UUID: rec, Sha: r.sha, Passed: !failed, At: time.Now(),
					Results: []taskdir.CheckResult{{Name: "unit", Command: []string{"true"}, OK: !failed, ExitCode: map[bool]int{true: 1}[failed]}}}))
			}
		}
	}
	// deliver gives the run delivery plugin deliv and its record on sha, complete or not; with no
	// sha it takes the plugin off again.
	deliver := func(sha string, complete bool) func() {
		return func() {
			tk := live()
			tk.Plugins = nil
			if sha != "" {
				tk.Plugins = []string{"deliv"}
				noErr(t, os.MkdirAll(filepath.Dir(tk.Dir().Delivery("deliv")), 0o700))
				noErr(t, store.WriteYAML(tk.Dir().Delivery("deliv"), map[string]any{"sha": sha, "status": "merged into main", "complete": complete}))
			}
			noErr(t, store.WriteYAML(tk.Dir().TaskYAML(), tk))
		}
	}
	// at posts to seat soldier-1's sub path, from a page that showed uuid and gen.
	at := func(sub, uuid, gen string, more ...string) call {
		f := url.Values{"uuid": {uuid}, "gen": {gen}}
		for _, k := range more {
			f.Set(k, "1")
		}
		return call{"POST", "/tasks/fix.login/seats/soldier-1/" + sub, hx, f}
	}
	var starting *store.Lock
	pending := func() string { return filepath.Join(live().SeatDir("soldier-1").Handin(), "req-1") }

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
		{"board runs a task with no hand-in", func() { run = uuid() }, board, 200,
			[]string{"\"id\":\"fix.login\",\"uuid\":\"{run}\"", "\"live\":true", in("running"), "no hand-in yet", "1 of 1 seats alive", "\"name\":\"soldier-1\"", "\"harness\":\"fake\"", "\"state\":\"ready\"", "\"projects\":[\"app\""}, []string{in("queued")}},
		{"overview counts the run and its spend", nil, home, 200,
			[]string{"active tasks</dt><dd>1<", "active seats</dt><dd>1<", "data-spent>none metered<", "data-watcher=\"ready\""}, []string{"No live tasks"}},
		{"activity lists the run's events by its uuid", nil, func() call { return call{"GET", "/activity?task=fix.login", nil, nil} }, 200,
			[]string{"data-run=\"{run}\" data-seq=\"1\"", "task.started", "href=\"/tasks/fix.login?uuid={run}\"", "Newest events"}, []string{"data-activity=\"/activity/events"}},
		{"activity refuses a kind no journal records", nil, func() call { return call{"GET", "/activity?kind=task.exploded", nil, nil} }, 400, []string{"not an event kind"}, nil},
		{"activity refuses a page munsu did not give", nil, func() call { return call{"GET", "/activity?before=forged", nil, nil} }, 400, []string{"open the newest page"}, nil},
		{"cost counts the pane seat unmetered, not free", nil, func() call { return call{"GET", "/cost?by=seat", nil, nil} }, 200,
			[]string{"data-group=\"fix.login/soldier-1\"", "data-unmetered>1<", "not metered", "data-total-cost>none metered<", "data-run=\"{run}\"", "data-budget=\"\"", "no cap"}, []string{"data-incomplete"}},
		{"cost refuses a window it has not", nil, func() call { return call{"GET", "/cost?window=1y", nil, nil} }, 400, []string{"window"}, nil},
		{"reviews lists no run without a hand-in", nil, reviews, 200, []string{"Nothing to review", "Runs with a hand-in: 0<", "hx-get=\"/reviews\""}, []string{"data-review="}},
		{"agents lists each seat with its terminal and inbox", nil, agents, 200,
			[]string{"data-agent=\"fix.login/soldier-1\"", ">alive<", "href=\"/tasks/fix.login/seats/soldier-1/terminal\"", "href=\"/tasks/fix.login/seats/soldier-1/inbox\"", "fake", "Seats of live runs: 1<"},
			[]string{"hand-in</dt>"}},
		{"agents filters seats by harness and counts what it hides", nil, func() call { return call{"GET", "/agents?harness=other", nil, nil} }, 200,
			[]string{"Seats of live runs: 0 of 1, filtered", "No seat matches these filters", "hx-get=\"/agents?harness=other\""}, []string{"data-agent="}},
		{"reviews refuses a lane it has none of", nil, func() call { return call{"GET", "/reviews?lane=merged", nil, nil} }, 400, []string{"is not a lane", "href=\"/reviews\""}, nil},
		{"board refuses a lane it has none of", nil, func() call { return call{"GET", "/tasks?lane=merged", hx, nil} }, 400, []string{"is not a lane"}, nil},
		{"agents filters to a lane and a harness", nil, func() call { return call{"GET", "/agents?lane=running&harness=fake", hx, nil} }, 200,
			[]string{"data-agent=\"fix.login/soldier-1\"", "hx-get=\"/agents?harness=fake&amp;lane=running\""}, []string{"No seat matches"}},
		{"agents filters out another project", nil, func() call { return call{"GET", "/agents?project=web", hx, nil} }, 200,
			[]string{"No seat matches these filters"}, []string{"data-agent="}},
		{"review before a hand-in is refused", nil, func() call { return call{"POST", "/tasks/fix.login/review", hx, url.Values{"uuid": {uuid()}}} }, 409,
			[]string{">Why<", "handed nothing in", ">Next step<", "open a review round from it", "Or in a terminal", "munsu review fix.login"}, []string{">Back<"}},
		{"review that names no run is 400", nil, func() call { return call{"POST", "/tasks/fix.login/review", hx, nil} }, 400,
			[]string{"names the run"}, []string{"Round 1 opened"}},
		{"review of another run is refused", nil, func() call { return call{"POST", "/tasks/fix.login/review", hx, url.Values{"uuid": {task.NewUUID()}}} }, 409,
			[]string{"not the live run"}, []string{"Round 1 opened"}},
		{"board shows a hand-in the watcher holds as checking", func() {
			noErr(t, os.MkdirAll(filepath.Dir(pending()), 0o700))
			noErr(t, os.WriteFile(pending(), []byte("sha: "+r.sha+"\n"), 0o600))
		}, board, 200, []string{in("checking"), "the watcher checks soldier-1"}, nil},
		{"board shows a hand-in no round judged as unreviewed", func() {
			noErr(t, os.Remove(pending()))
			e := task.Env{Home: r.h, Sys: task.OS()}
			noErr(t, live().TakeHandin(e, r.sha))
		}, board, 200, []string{in("review"), "is unreviewed", "\"title\":\"Unreviewed\"", "\"needs\":[\"hand-in "}, nil},
		{"review of a hand-in opens a round", nil, func() call { return call{"POST", "/tasks/fix.login/review", hx, url.Values{"uuid": {uuid()}}} }, 200, []string{"Round 1 opened on " + short(r.sha)}, nil},
		{"board shows an open round as in review", nil, board, 200, []string{in("review"), "round 1 is open", "\"title\":\"In review\""}, nil},
		{"reviews shows the open round's exact sha and its pending reader", nil, reviews, 200,
			[]string{"data-review=\"fix.login\" data-in=\"review\"", "href=\"/tasks/fix.login/handin/" + r.sha + "?uuid={run}\"", "1 open", "1 pending", "data-gate=\"none\"", "Runs with a hand-in: 1<"}, nil},
		{"agents links a seat to its run's latest hand-in", nil, agents, 200,
			[]string{"data-agent=\"fix.login/soldier-1\"", "href=\"/tasks/fix.login/handin/" + r.sha + "?uuid={run}\"", "In review"}, nil},
		{"htmx refresh of the page is its state alone", func() {
			// The reader fails the round, as munsu done and the watcher record it.
			tk, err := task.Load(task.Env{Home: r.h}, "fix.login")
			noErr(t, err)
			noErr(t, tk.SeatDir(reader).WriteMark(taskdir.Mark{Verdict: taskdir.VerdictFail, Rest: "req-1"}))
			noErr(t, tk.Dir().AppendRounds(taskdir.Round{N: 1, Sha: r.sha, Outcome: taskdir.RoundFail}))
		}, func() call { return call{"GET", "/tasks/fix.login", map[string]string{"HX-Request": "true"}, nil} }, 200,
			[]string{"id=\"task-state\"", "data-live", "data-round=\"1\"", "FAIL", "data-reader=\"" + reader + "\"", "id=\"" + domID("dismiss", r.sha, reader) + "\"", short(r.sha), "Round 1 failed", "dismiss it"},
			[]string{"<!doctype html>", "data-events="}},
		{"a run at its max_rounds offers one more", func() {
			tk := live()
			tk.Layout.Limits.MaxRounds = 1
			noErr(t, tk.Dir().WriteYAML(tk.Dir().LayoutYAML(), tk.Layout))
		}, func() call { return call{"GET", "/tasks/fix.login", hx, nil} }, 200,
			[]string{"name=\"one-more\" value=\"" + r.sha + "\"", "Allow one more round", "rounds are used up"}, []string{"Open a review round"}},
		{"one more on another sha is refused", nil, func() call {
			return call{"POST", "/tasks/fix.login/review", hx, url.Values{"uuid": {uuid()}, "one-more": {zero}}}
		}, 409, []string{">Why<", "not " + zero}, []string{"One more round allowed"}},
		{"one more on the hand-in shown is allowed", nil, func() call {
			return call{"POST", "/tasks/fix.login/review", hx, url.Values{"uuid": {uuid()}, "one-more": {r.sha}}}
		}, 200, []string{"One more round allowed", short(r.sha)}, nil},
		{"the page offers a review again", nil, func() call { return call{"GET", "/tasks/fix.login", hx, nil} }, 200,
			[]string{"Open a review round", "Round 1 failed"}, []string{"one-more"}},
		{"dismiss that names no run is 400", nil, func() call {
			return call{"POST", "/tasks/fix.login/dismiss", hx, url.Values{"seat": {reader}, "sha": {r.sha}, "reason": {"the retry is intended"}}}
		}, 400, []string{"names the run"}, []string{"FAIL dismissed"}},
		{"dismiss of another run is refused", nil, func() call {
			return call{"POST", "/tasks/fix.login/dismiss", hx, url.Values{"seat": {reader}, "uuid": {task.NewUUID()}, "sha": {r.sha}, "reason": {"the retry is intended"}}}
		}, 409, []string{"not the live run"}, []string{"FAIL dismissed"}},
		{"a failed round leads what the run waits for", func() {
			box := live().SeatDir(taskdir.Lead).Inbox()
			noErr(t, os.MkdirAll(box, 0o700))
			noErr(t, os.WriteFile(filepath.Join(box, "m1"), taskdir.Message("fix.login/soldier-1", "fix.login/lead", false, []byte("Which index?\nThe scan is simpler.\n")), 0o600))
		}, board, 200, []string{in("changes"), "\"needs\":[\"round 1 failed on " + short(r.sha) + "\",", "\"soldier-1: Which index?\""}, []string{"simpler"}},
		{"the same newest message is not read again", func() {
			noErr(t, os.WriteFile(filepath.Join(live().SeatDir(taskdir.Lead).Inbox(), "m1"), []byte("changed"), 0o600))
		}, board, 200, []string{"\"soldier-1: Which index?\""}, nil},
		{"a newest message that does not read leaves the count", func() {
			noErr(t, os.Symlink("m1", filepath.Join(live().SeatDir(taskdir.Lead).Inbox(), "m2")))
		}, board, 200, []string{"\"2 messages to you, not acked\""}, []string{"Which index?"}},
		{"a failed read is tried again, and the line says how many wait", func() {
			m2 := filepath.Join(live().SeatDir(taskdir.Lead).Inbox(), "m2")
			noErr(t, os.Remove(m2))
			noErr(t, os.WriteFile(m2, taskdir.Message("fix.login/soldier-1", "fix.login/lead", false, []byte("Done.")), 0o600))
		}, board, 200, []string{"\"2 messages to you, the newest from soldier-1: Done.\""}, nil},
		{"dismiss on another sha is refused", nil, func() call {
			return call{"POST", "/tasks/fix.login/dismiss", hx, url.Values{"seat": {reader}, "uuid": {uuid()}, "sha": {zero}, "reason": {"the retry is intended"}}}
		}, 409, []string{">Why<", "not " + zero, ">Next step<", "offers a Dismiss form", "Or in a terminal", "dismiss on the sha it reviewed"}, nil},
		{"dismiss on the round's sha passes it", nil, func() call {
			return call{"POST", "/tasks/fix.login/dismiss", hx, url.Values{"seat": {reader}, "uuid": {uuid()}, "sha": {r.sha}, "reason": {"the retry is intended"}}}
		}, 200, []string{"FAIL dismissed", "round 1 passed on " + r.sha}, nil},
		{"page shows the dismissal and offers no second one", nil, func() call { return call{"GET", "/tasks/fix.login", nil, nil} }, 200,
			[]string{"PASS", "dismissed: the retry is intended", "Round 1 passed"}, []string{"id=\"dismiss__"}},
		{"board shows a pass with no required checks as ready", nil, board, 200, []string{in("ready"), "round 1 passed"}, nil},
		{"board keeps a pass with no checks record out of ready", gate(true, "", false), board, 200, []string{in("checking"), "required checks are missing", "have not been recorded"}, []string{in("ready")}},
		{"board keeps a pass whose checks record does not parse out of ready", gate(true, "corrupt", false), board, 200, []string{in("checking"), "required checks are unreadable"}, []string{in("ready")}},
		{"reviews shows the unreadable checks and the dismissed FAIL", nil, reviews, 200,
			[]string{"data-review=\"fix.login\" data-in=\"checking\"", "data-gate=\"unreadable\"", "1 dismissed", "1 pass"}, []string{"data-gate=\"passed\""}},
		{"board keeps a pass whose checks record is another run's out of ready", gate(true, "other-run", false), board, 200, []string{in("checking"), "required checks are stale"}, []string{in("ready")}},
		{"board keeps a pass whose checks failed out of ready", gate(true, "{run}", true), board, 200, []string{in("checking"), "required checks are failed"}, []string{in("ready")}},
		{"board shows a pass whose checks passed on its sha as ready", gate(true, "{run}", false), board, 200, []string{in("ready")}, []string{"required checks are"}},
		{"board keeps a delivery of another sha out of delivered", deliver(zero, true), board, 200, []string{in("ready"), "delivery deliv is on 0000000"}, []string{in("delivered")}},
		{"board shows a delivery of the round's sha as delivered", deliver(r.sha, true), board, 200, []string{in("delivered"), "deliv delivered it"}, nil},
		{"board shows queued starts apart from runs", func() {
			deliver("", false)()
			gate(false, "", false)()
			noErr(t, store.WriteYAML(r.h.Queue(), []map[string]any{
				{"id": "next.one", "uuid": "u-q1", "brief": "b", "layout": "solo", "project": "app", "host": "tmux", "harness": "fake"},
				{"id": "bad.one", "uuid": "u-q2", "brief": "b", "layout": "solo", "project": "app", "host": "tmux", "failure": "its seat did not spawn"},
				{"id": "then.one", "uuid": "u-q3", "brief": "b", "layout": "solo", "project": "app", "host": "tmux", "after": []map[string]string{{"id": "next.one", "uuid": "u-q1"}}},
				{"id": "stuck.one", "uuid": "u-q4", "brief": "b", "layout": "solo", "project": "app", "host": "tmux", "after": []map[string]string{{"id": "bad.one", "uuid": "u-q2"}}}}))
		}, board, 200, []string{in("ready"), in("queued"), "\"id\":\"next.one\",\"uuid\":\"\"", "\"live\":false,\"queued\":\"ready\"", "\"id\":\"bad.one\"", "\"queued\":\"failed\"", "its seat did not spawn",
			"\"state\":\"waits: next.one is queued\",\"sha\":\"\",\"needs\":[]", "\"needs\":[\"never starts by itself: bad.one is queued\"]"}, nil},
		{"overview counts the queued starts, and links those that never start by their ids", nil, home, 200, []string{"queued</dt><dd>4<", ">bad.one</a>", ">stuck.one</a>"}, []string{">then.one</a>"}},
		{"task page links each seat's page on its run", nil, func() call { return call{"GET", "/tasks/fix.login", nil, nil} }, 200,
			[]string{"href=\"/tasks/fix.login/seats/soldier-1?uuid={run}\""}, nil},
		{"seat page shows its generation, policy and capabilities", nil, func() call { return call{"GET", "/tasks/fix.login/seats/soldier-1", nil, nil} }, 200,
			[]string{"<!doctype html>", "data-gen=\"1\"", "data-session=\"1\" data-outcome=\"open\"", "pane · write", "spent</dt><dd>unknown", "requests denied</dt><dd>unknown", "data-capability=\"fork\" data-state=\"unsupported\"", "data-no-fork",
				"name=\"uuid\" value=\"{run}\"", "name=\"gen\" value=\"1\"", "hx-get=\"/tasks/fix.login/seats/soldier-1?uuid={run}\"", "Put on hold"},
			[]string{"data-held", "Release held", "fakeagent", "soldier-1/fork"}},
		{"seat page refresh is its state alone", nil, func() call { return call{"GET", "/tasks/fix.login/seats/soldier-1?uuid=" + run, hx, nil} }, 200, []string{"id=\"seat-state\""}, []string{"<!doctype html>"}},
		{"seat page of another run is 404", nil, func() call { return call{"GET", "/tasks/fix.login/seats/soldier-1?uuid=other", nil, nil} }, 404, []string{"No such task", "has no run other"}, nil},
		{"seat page of no seat is refused", nil, func() call { return call{"GET", "/tasks/fix.login/seats/nobody", nil, nil} }, 409, []string{"has no seat nobody"}, nil},
		{"hold with no generation is 400", nil, func() call { return at("hold", run, "") }, 400, []string{"no run and generation"}, nil},
		{"hold with no run is 400", nil, func() call { return at("hold", "", "1") }, 400, []string{"no run and generation"}, nil},
		{"hold from a page of another run is refused", nil, func() call { return at("hold", "other", "1") }, 409, []string{">Why<", "not run other"}, nil},
		{"hold from a page of another generation is refused", nil, func() call { return at("hold", run, "2") }, 409, []string{"generation 1 now, not 2"}, nil},
		{"refused holds left the seat off hold", nil, func() call { return call{"GET", "/tasks/fix.login/seats/soldier-1", hx, nil} }, 200, []string{"Put on hold"}, []string{"data-held"}},
		{"hold from the page puts it on", nil, func() call { return at("hold", run, "1") }, 200, []string{"soldier-1 is on hold"}, nil},
		{"seat page shows the hold and its held mail", func() {
			held := live().SeatDir("soldier-1").Held()
			noErr(t, os.MkdirAll(held, 0o700))
			noErr(t, os.WriteFile(filepath.Join(held, "m1"), taskdir.Message("fix.login/soldier-1", "fix.login/lead", false, []byte("hi\n")), 0o600))
		}, func() call { return call{"GET", "/tasks/fix.login/seats/soldier-1", hx, nil} }, 200, []string{"data-held", "Take off hold", "1 message held", "Release held messages"}, nil},
		{"hold off from the page takes it off", nil, func() call { return at("hold", run, "1", "off") }, 200, []string{"soldier-1 is off hold"}, nil},
		{"release from a page of another generation is refused", nil, func() call { return at("release", run, "2") }, 409, []string{"generation 1 now, not 2"}, nil},
		{"release from the page releases", nil, func() call { return at("release", run, "1") }, 200, []string{"released 1 held message", "the watcher delivers them"}, nil},
		{"release with none held says so", nil, func() call { return at("release", run, "1") }, 200, []string{"had no held messages"}, nil},
		{"restart unconfirmed is 400", nil, func() call { return at("restart", run, "1", "fresh") }, 400, []string{"ends the seat"}, nil},
		{"restart with the watcher down is refused", r.down, func() call { return at("restart", run, "1", "confirm", "fresh") }, 409, []string{"watcher is stopped"}, nil},
		{"restart from a page of another run is refused", func() { r.up(t) }, func() call { return at("restart", "other", "1", "confirm", "fresh") }, 409, []string{"not run other"}, nil},
		{"restart from the page starts a generation", nil, func() call { return at("restart", run, "1", "confirm", "fresh") }, 200, []string{"soldier-1 restarted"}, nil},
		{"the same restart again is refused", nil, func() call { return at("restart", run, "1", "confirm", "fresh") }, 409, []string{"generation 2 now, not 1"}, nil},
		{"seat page shows both generations", nil, func() call { return call{"GET", "/tasks/fix.login/seats/soldier-1", hx, nil} }, 200,
			[]string{"data-gen=\"2\"", "data-session=\"2\" data-outcome=\"open\"", "data-session=\"1\" data-outcome=\"replaced\""}, []string{"data-session=\"3\""}},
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
		{"board lists the stopped run by its uuid and no live card", func() { noErr(t, os.Remove(r.h.Queue())) }, func() call { return call{"GET", "/tasks", nil, nil} }, 200,
			[]string{"id=\"archive\"", "data-archived=\"fix.login\"", "href=\"/tasks/fix.login?uuid={run}\"", "stopped with munsu stop", "active tasks</dt><dd>0<"},
			[]string{"data-task=\"fix.login\""}},
		{"a run that stops during the read is listed once, as live", func() {
			dirs, err := filepath.Glob(r.h.Done("fix.login.*"))
			noErr(t, err)
			noErr(t, exec.Command("cp", "-Rp", dirs[0], r.h.Tasks("fix.login")).Run())
		}, home, 200, []string{"active tasks</dt><dd>1<"}, []string{"data-archived=\"fix.login\""}},
		{"a stopped run opened by its uuid stays on that run", func() { noErr(t, os.RemoveAll(r.h.Tasks("fix.login"))) }, func() call { return call{"GET", "/tasks/fix.login?uuid=" + run, nil, nil} }, 200,
			[]string{"pill-stopped", "read-only", "hx-get=\"/tasks/fix.login?uuid={run}\"", "href=\"/tasks/fix.login/handin/" + r.sha + "?uuid={run}\""},
			[]string{"/stop/preview", "/review\"", "action=\"/send\""}},
		{"a stopped run's seat page is read-only", nil, func() call { return call{"GET", "/tasks/fix.login/seats/soldier-1?uuid=" + run, nil, nil} }, 200,
			[]string{"read-only", "data-session=\"2\" data-outcome=\"stopped\""}, []string{"soldier-1/restart", "soldier-1/hold", "soldier-1/terminal"}},
		{"hold of a stopped run is 404", nil, func() call { return at("hold", run, "2") }, 404, []string{"No such task"}, nil},
		{"activity keeps the stopped run's events", nil, func() call { return call{"GET", "/activity?task=fix.login&kind=task.stopped", nil, nil} }, 200,
			[]string{"data-run=\"{run}\"", "task.stopped"}, []string{"No event matches"}},
		{"agents lists no seat once the run stops", nil, agents, 200, []string{"No live seat", "Seats of live runs: 0<"}, []string{"data-agent="}},
		{"a run of no such uuid is 404", nil, func() call { return call{"GET", "/tasks/fix.login?uuid=not-a-run", nil, nil} }, 404, []string{"No such task"}, nil},
		{"board refuses a page of stopped runs that is no page", nil, func() call { return call{"GET", "/tasks?stopped=-1", nil, nil} }, 400, []string{"is not a page of stopped runs"}, nil},
		{"board pages stopped runs past the last", nil, func() call { return call{"GET", "/tasks?stopped=15", nil, nil} }, 200, []string{"No stopped run here", ">Newer<"}, []string{"data-archived="}},
		{"stopped task page is its read-only record", nil, func() call { return call{"GET", "/tasks/fix.login", nil, nil} }, 200,
			[]string{"pill-stopped", "read-only", "data-round=\"1\"", "PASS"}, []string{"/stop/preview", "/review\"", "id=\"dismiss__", "class=\"next\"", "data-live", "action=\"/send\""}},
		{"a refresh while a start has the id leaves the page as it is", func() {
			noErr(t, os.Mkdir(r.h.Tasks("fix.login"), 0o700))
			lk, err := store.LockTasks(r.h, []string{"fix.login"})
			noErr(t, err)
			starting = lk
		}, func() call { return call{"GET", "/tasks/fix.login", hx, nil} }, 204, nil, []string{"No such task"}},
		{"a refresh of its inbox then does too", nil, func() call { return call{"GET", "/tasks/fix.login/inbox", hx, nil} }, 204, nil, []string{"No such task"}},
		{"the run is not known yet then", nil, func() call { return call{"GET", "/ui/runs/fix.login", nil, nil} }, 204, nil, []string{"No such task"}},
		{"a run of no such uuid is 404 then too", nil, func() call { return call{"GET", "/ui/runs/fix.login?uuid=not-a-run", nil, nil} }, 404, []string{"No such task"}, nil},
		{"a page opened while a start has the id is 404", nil, func() call { return call{"GET", "/tasks/fix.login", nil, nil} }, 404, []string{"No such task"}, nil},
		{"a refresh of an id with nothing on disk is 404", nil, func() call { return call{"GET", "/tasks/no.such", hx, nil} }, 404, []string{"No such task"}, nil},
		{"a refresh of the inbox of an id with nothing on disk is 404", nil, func() call { return call{"GET", "/tasks/no.such/inbox", hx, nil} }, 404, []string{"No such task"}, nil},
		{"stopped task's inbox says so and takes no mail", func() { starting.Unlock(); noErr(t, os.Remove(r.h.Tasks("fix.login"))) }, func() call { return call{"GET", "/tasks/fix.login/inbox", nil, nil} }, 409,
			[]string{"fix.login stopped", "takes no more mail", "Or in a terminal", "--uuid"}, []string{"action=\"/send\"", "hx-trigger=\"every"}},
		{"the refresh that learns of the stop is no refusal", nil, func() call { return call{"GET", "/tasks/fix.login/inbox", hx, nil} }, 200,
			[]string{"data-ended", "fix.login stopped", "takes no more mail"}, []string{"hx-trigger"}},
		{"a stopped run reads as one, asking for nothing", nil, func() call { return call{"GET", "/ui/runs/fix.login?uuid=" + run, nil, nil} }, 200,
			[]string{"\"live\":false", "\"lane\":\"stopped\"", "\"needs\":[]", "\"name\":\"soldier-1\"", "\"state\":\"stopped\""}, nil},
		{"a run no record has is 404 in JSON", nil, func() call { return call{"GET", "/ui/runs/fix.login?uuid=not-a-run", nil, nil} }, 404, []string{"\"kind\":\"error\"", "No such task"}, nil},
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
			w = strings.ReplaceAll(strings.ReplaceAll(w, "{uuid}", r.uuid(t)), "{run}", run)
			if !strings.Contains(low, strings.ToLower(w)) {
				t.Errorf("%s: body lacks %q", c.name, w)
			}
		}
		for _, w := range c.absent {
			if w = strings.ReplaceAll(w, "{run}", run); strings.Contains(low, strings.ToLower(w)) {
				t.Errorf("%s: body has %q", c.name, w)
			}
		}
	}

	// The journal streams through the workbench: the API's events under its admission,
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

}
