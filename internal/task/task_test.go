package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/testwait"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// fakeHost records calls. Spawn runs the real ExecSeat, whose exec is stubbed, so each
// spawn writes its ident as a live seat would. An ExecSeat that fails leaves, as on tmux, a
// dead pane whose screen holds its error, drawn wrapped at 40 columns and read whole by
// ReadJoined, with blank an empty screen, or with closes, as on herdr, no pane (a nil screen).
type fakeHost struct {
	e       *Env
	state   map[string]proc.State
	died    map[string][]string
	closes  bool
	blank   bool
	spawned []string
	killed  []string
	pid     int
	lead    pane.Addr
	noLead  error
	screen  []string
	// exits makes every spawned seat read as dead.
	exits bool
	// probed are the tags whose Alive reads the ident's process, as a real host does of a pane
	// that process holds, while the pane is alive.
	probed map[string]bool
	// killErr fails every Kill, as a host command that errs, or with killAt only that pane's.
	killErr error
	killAt  string
	// hup is a pid whose group a Kill of its pane hangs up, as closing a real pane does.
	hup int
	// silent spawns seats that never run exec-seat; asked counts PanePID calls; flaky fails
	// that many PanePID calls, as a transient host error.
	silent bool
	asked  int
	flaky  int
	// spawning runs as each seat's spawn begins, while start still holds the task flock.
	spawning func(tag string)
	adopting func()
	// killing runs as a Kill begins.
	killing func(tag string)
	// husk is the tag of a pane left open whose process is not the seat's.
	husk string
	// attachPID makes AttachCmd find only the pane whose process has that pid, as herdr does.
	attachPID int
}

func (f *fakeHost) Spawn(a pane.Addr, cwd, transcript string, argv []string) (int, error) {
	tag := a.String()
	lf, err := os.Open(f.e.Home.SpawnLock())
	if err == nil {
		defer lf.Close()
		err = syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		return 0, fmt.Errorf("spawn of %s outside spawn.lock: %v", tag, err)
	}
	if f.spawning != nil {
		f.spawning(tag)
	}
	f.spawned = append(f.spawned, tag)
	f.state[tag] = proc.Alive
	if f.exits {
		f.state[tag] = proc.Dead
	}
	if !slices.Equal(argv[:2], []string{"munsu", "exec-seat"}) || tag != argv[2]+"/"+argv[3] {
		return 0, &os.PathError{Op: "spawn", Path: strings.Join(argv, " "), Err: os.ErrInvalid}
	}
	if t, err := Load(*f.e, argv[2]); err != nil || transcript != t.SeatDir(argv[3]).Transcript() {
		return 0, fmt.Errorf("spawn of %s: transcript %q, %v", tag, transcript, err)
	}
	delete(f.died, tag)
	if f.silent {
		return f.pid, nil
	}
	if err := ExecSeat(*f.e, argv[2], argv[3]); err != nil {
		f.state[tag] = proc.Dead
		f.died[tag] = nil
		if f.blank {
			f.died[tag] = []string{""}
		} else if !f.closes {
			f.died[tag] = []string{"", "  " + err.Error()}
		}
	}
	return f.pid, nil
}
func (f *fakeHost) PanePID(a pane.Addr, _ proc.Ident) (int, error) {
	tag := a.String()
	f.asked++
	if f.flaky > 0 {
		f.flaky--
		return 0, errors.New("host busy")
	}
	if screen, ok := f.died[tag]; ok && screen == nil {
		return 0, pane.ErrGone
	} else if ok {
		return 0, nil
	}
	return f.pid, nil
}
func (f *fakeHost) Alive(a pane.Addr, id proc.Ident) proc.State {
	tag := a.String()
	if f.probed[tag] && f.state[tag] == proc.Alive {
		return proc.Running(id, f.e.Sys.probe)
	}
	return f.state[tag]
}
func (f *fakeHost) Read(a pane.Addr, _ proc.Ident, _ int) (pane.Screen, error) {
	l, err := f.lines(a.String())
	return pane.Screen{Lines: l, Visible: len(l)}, err
}
func (f *fakeHost) lines(tag string) ([]string, error) {
	if screen, ok := f.died[tag]; ok && screen == nil {
		return nil, pane.ErrGone
	} else if ok {
		var drawn []string
		for _, l := range screen {
			for ; len(l) > 40; l = l[40:] {
				drawn = append(drawn, l[:40])
			}
			drawn = append(drawn, l)
		}
		return drawn, nil
	}
	if f.screen != nil {
		return f.screen, nil
	}
	return []string{"last screen"}, nil
}
func (f *fakeHost) ReadJoined(a pane.Addr, _ proc.Ident, _ int) ([]string, error) {
	if screen, ok := f.died[a.String()]; ok && screen != nil {
		return screen, nil
	}
	return f.lines(a.String())
}
func (f *fakeHost) Ring(pane.Addr, proc.Ident) error   { return nil }
func (f *fakeHost) Notify(pane.Addr, string) error     { return nil }
func (f *fakeHost) Attach(pane.Addr, proc.Ident) error { return nil }
func (f *fakeHost) AttachCmd(a pane.Addr, id proc.Ident) (string, error) {
	if f.attachPID != 0 && id.PID != f.attachPID {
		return "", pane.ErrGone
	}
	return "fake-attach " + a.String(), nil
}
func (f *fakeHost) Husks(a pane.Addr, _ proc.Ident) ([]string, error) {
	if a.String() != f.husk {
		return nil, nil
	}
	return []string{"fake-focus husk " + a.String()}, nil
}
func (f *fakeHost) Can() pane.Caps { return pane.Caps{ReadJoined: f.ReadJoined, Husks: f.Husks} }
func (f *fakeHost) Kill(a pane.Addr, id proc.Ident) error {
	tag := a.String()
	if f.killing != nil {
		f.killing(tag)
	}
	if f.killErr != nil && (f.killAt == "" || f.killAt == tag) {
		return f.killErr
	}
	// As the real hosts: no pane is a no-op, and an empty ident never matches a live process.
	if st, ok := f.state[tag]; id.PID == 0 && (!ok || st == proc.Alive) {
		return map[bool]error{true: pane.ErrMismatch, false: nil}[ok]
	}
	if f.hup != 0 && id.PID == f.hup {
		syscall.Kill(-f.hup, syscall.SIGHUP)
	}
	f.killed = append(f.killed, tag)
	f.state[tag] = proc.Dead
	return nil
}
func (f *fakeHost) Adopt() (pane.Addr, error) {
	if f.adopting != nil {
		f.adopting()
	}
	if f.noLead != nil {
		return pane.Addr{}, f.noLead
	}
	if f.lead.IsZero() {
		return pane.Addr{}, pane.ErrNoPane
	}
	return f.lead, nil
}

type execCall struct {
	bin  string
	argv []string
	env  map[string]string
}

type fixture struct {
	t           *testing.T
	e           Env
	host        *fakeHost
	primary     string
	project     string
	execs       map[string]execCall
	warns       []string
	endedGroups []int
	// harness, layout, again and pick are start --harness, --layout, the command that repeats
	// it and the TTY pick of TestStartRefusals' starts.
	harness, layout, again string
	pick                   func([]string) (string, error)
	// minVersion is a min_version line verifyHost adds to the adapter it writes.
	minVersion string
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

const fakeHarness = `name: fake
version_cmd: [echo, "1.0"]
command: [fakeagent]
session_new: [--session, "{session}"]
session_resume: [--resume, "{session}"]
isolate: {argv: [--isolate]}
prompt_arg: ["{prompt}"]
env: {FAKE_ENV: "1"}
`

// argsKey is the fingerprint verify records for a role's model, effort and args under the
// adapter file adapter.
func argsKey(adapter, model, effort string, args ...string) string {
	a := &harness.Adapter{}
	if err := store.DecodeYAML([]byte(adapter), a); err != nil {
		panic(err)
	}
	return a.ArgsKey(model, effort, args)
}

var fakeKey = argsKey(fakeHarness, "", "")

const stand = `name: stand
standing: true
roles:
  captain: {harness: fake, count: 1, access: none, prompt: soldier.md}
`

const duo = `name: duo
roles:
  soldier:  {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}
  reviewer: {harness: fake, count: 2, access: read, prompt: reviewer.md}
`

const fixtureGitconfig = "[user]\n\tname = Human\n\temail = h@x\n[alias]\n\tco = checkout\n\tq = \"!echo \\\"x\\\" \\\\ y\"\n\tml = \"!f() {\\n echo a b\\n}; f\"\n[core]\n\teditor = vi\n"

var repoTemplate string

// runner is made before any test's signal.Notify, so it reads the signals the test binary
// inherited ignored.
var runner = plugin.NewRunner()

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "task-repo")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	repoTemplate = filepath.Join(dir, "repo")
	gc := filepath.Join(dir, "gitconfig")
	os.WriteFile(gc, []byte(fixtureGitconfig), 0o400)
	// The tests' own git calls read this, and no test may change it; munsu reads each fixture's
	// Env.Environ.
	os.Setenv("HOME", dir)
	os.Setenv("GIT_CONFIG_GLOBAL", gc)
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	os.MkdirAll(repoTemplate, 0o700)
	os.WriteFile(filepath.Join(repoTemplate, "a.txt"), []byte("a\n"), 0o644)
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "a.txt"}, {"commit", "-q", "-m", "init"}} {
		cmd := exec.Command("git", args...)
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

func newFixture(t *testing.T) *fixture {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	noErr(t, err)
	gc := filepath.Join(dir, "gitconfig")
	noErr(t, os.WriteFile(gc, []byte(fixtureGitconfig), 0o600))
	bin := filepath.Join(dir, "bin")
	noErr(t, os.MkdirAll(bin, 0o700))
	noErr(t, os.WriteFile(filepath.Join(bin, "fakeagent"), []byte("#!/bin/sh\nexit 1\n"), 0o700))
	environ := slices.Concat(os.Environ(), []string{"HOME=" + dir, "PATH=" + bin + ":" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=" + gc,
		"GIT_CONFIG_NOSYSTEM=1", "CLAUDECODE=1", "FOO_TOKEN=secret", harness.ChatEnv + "=chat"})
	primary := filepath.Join(dir, "repo")
	noErr(t, os.CopyFS(primary, os.DirFS(repoTemplate)))

	h := store.Home{Root: filepath.Join(dir, ".munsu")}
	for f, body := range map[string]string{h.Harnesses("fake.yaml"): fakeHarness, h.Layouts("duo.yaml"): duo, h.Layouts("stand.yaml"): stand,
		h.Verified(): "rows:\n- {harness: fake, version: \"1.0\", provider: git-worktree, args: " + fakeKey + "}\n- {harness: fake, version: \"1.0\", provider: clone, args: " + fakeKey + "}\n- {harness: fake, version: \"1.0\", provider: direct, args: " + fakeKey + "}\n"} {
		noErr(t, os.MkdirAll(filepath.Dir(f), 0o700))
		noErr(t, os.WriteFile(f, []byte(body), 0o600))
	}
	c := &config.Config{MaxTasks: 16, Defaults: config.Defaults{Host: "fake", Layout: "duo", Worktree: "git-worktree"},
		Projects: map[string]config.Project{"p": {Path: primary}}}
	noErr(t, store.WriteYAML(h.Config(), c))
	f := &fixture{t: t, primary: primary, project: "p", execs: map[string]execCall{}}
	f.host = &fakeHost{e: &f.e, state: map[string]proc.State{}, died: map[string][]string{}, pid: os.Getpid(), lead: pane.LeadAddr("%1")}
	f.e = Env{Home: h, Config: c, Plugins: plugin.Open(h, c, environ, runner), Environ: environ, Host: func(name string) (pane.Host, error) {
		switch name {
		case "fake":
			return f.host, nil
		case "tmux", "herdr":
			return nil, pane.NotInstalled(name)
		}
		return pane.New(name, h)
	}, Warn: func(s string) { f.warns = append(f.warns, s) }, Sys: OS()}
	boot := time.Now()
	sys := f.e.Sys
	sys.Ancestry = func() ([]string, error) { return []string{"/bin/zsh -l"}, nil }
	// Every seat's pid is the test process's, which runs the harness exec'd last.
	var program atomic.Value
	program.Store("fakeagent")
	sys.probe = func(pid int) (proc.Ident, error) {
		return proc.Ident{PID: pid, Start: boot, Program: program.Load().(string)}, nil
	}
	sys.execve = func(bin string, argv, env []string) error {
		program.Store(bin)
		m := map[string]string{}
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			m[k] = v
		}
		f.execs[m["MUNSU_SEAT"]] = execCall{bin, argv, m}
		return nil
	}
	// A seat's pid here is the test process's own, so no group or member is signalled.
	sys.kill = func(pid int, _ syscall.Signal) error {
		if pid < 0 {
			f.endedGroups = append(f.endedGroups, -pid)
		}
		return nil
	}
	sys.pgid = func(pid int) (int, error) { return pid, nil }
	sys.procs = func() (map[int]proc.Proc, error) { return nil, nil }
	// Every seat here reads alive, so none would exit on the hangup.
	sys.hangupWait = 0
	sys.adoptGap = 0
	return f
}

// setenv sets k=v in the env munsu reads; the last entry for a key wins.
func (f *fixture) setenv(k, v string) {
	f.e.Environ = slices.Concat(f.e.Environ, []string{k + "=" + v})
}

func at(s *Sys, p point, fn func()) {
	prev := s.hook
	s.hook = func(q point) {
		if q != p {
			prev(q)
			return
		}
		fn()
	}
}

func once(s *Sys, p point, fn func()) {
	done := false
	at(s, p, func() {
		if !done {
			done = true
			fn()
		}
	})
}

// noOtherHarness shadows each built-in adapter in the home with one whose version command does
// not exist, so none installed on the machine running the test counts.
func (f *fixture) noOtherHarness() {
	for _, n := range []string{"claude", "codex", "omp", "pi"} {
		body := strings.Replace(strings.Replace(fakeHarness, "name: fake", "name: "+n, 1), "[echo, \"1.0\"]", "[no-such-program]", 1)
		if err := os.WriteFile(f.e.Home.Harnesses(n+".yaml"), []byte(body), 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
}

// leadless drops the harness from duo's roles, so they run the lead's.
func (f *fixture) leadless() {
	if err := os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(strings.ReplaceAll(duo, "harness: fake, ", "")), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) start(id string) (*Task, error) {
	return Start(context.Background(), f.e, StartOpts{ID: id, Brief: "do it", Project: f.project})
}

func (f *fixture) mustStart(id string) *Task {
	f.t.Helper()
	tk, err := f.start(id)
	if err != nil {
		f.t.Fatal(err)
	}
	return tk
}

const fakeScript = `#!/bin/sh
d=$(dirname "$0")
cat > "$d/$2.in"
cat "$d/$2.in" >> "$d/$2.all"
echo >> "$d/$2.all"
cat "$d/$2.out" 2>/dev/null || echo '{"ok":true}'
`

func (f *fixture) fakePlugin(name, manifest string, outs map[string]string) string {
	f.t.Helper()
	dir := f.e.Home.Plugins(name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin.yaml"), []byte("name: "+name+"\nexec: run\nplatforms: [darwin, linux]\n"+manifest+"\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run"), []byte(fakeScript), 0o700); err != nil {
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

func (f *fixture) load(max, perCPU float64, err error) {
	f.e.Config.MaxLoad = max
	f.e.Sys.loadAvg = func() (float64, error) { return perCPU * float64(runtime.NumCPU()), err }
}

func want(t *testing.T, err error, sub string) {
	t.Helper()
	if sub == "" && err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sub == "" {
		return
	}
	rest := fmt.Sprint(err)
	for _, tok := range strings.Split(sub, "…") {
		i := strings.Index(rest, tok)
		if err == nil || i < 0 {
			t.Fatalf("err %v, want %q", err, sub)
		}
		rest = rest[i+len(tok):]
	}
}

func TestCheckID(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for id, sub := range map[string]string{
		"fix.login":                     "",
		"fix-login":                     "",
		"fix-login.2":                   "",
		"9":                             "",
		"Fix_Login":                     `task id "Fix_Login" is not valid; use 1-40 lowercase letters…for example fix-login`,
		"fix_login":                     "for example fix-login",
		"fix..login":                    "for example fix.login",
		"fix--login":                    "for example fix-login",
		"fix.-login":                    "for example fix.login",
		"fix-.login":                    "for example fix-login",
		"fix.":                          "for example fix",
		"fix-":                          "for example fix",
		".fix":                          "for example fix",
		"-fix":                          "for example fix",
		"fix.lock":                      "for example fix.lk",
		"a.lock.b":                      "for example a.lk.b",
		"fix-lock":                      "",
		"FIX.LOCK":                      "for example fix.lk",
		"a.-lock":                       "for example a.lk",
		"munsu smoke!":                  "for example munsu-smoke",
		"verify-deadbeef":               "task id verify-deadbeef is reserved for munsu harness verify; pick another id, for example verify.deadbeef",
		"verify-login":                  "",
		"verify-deadbeef0":              "",
		"verify-deadbee":                "",
		"Verify-DEADBEEF":               "for example verify.deadbeef",
		strings.Repeat("a", 40):         "",
		strings.Repeat("a", 41):         "for example " + strings.Repeat("a", 40),
		strings.Repeat("a", 38) + "-b":  "",
		strings.Repeat("a", 37) + "--b": "for example " + strings.Repeat("a", 37) + "-b",
		"":                              "for example task1",
		"---":                           "for example task1",
	} {
		t.Run(id, func(t *testing.T) {
			_, err := Start(context.Background(), f.e, StartOpts{ID: id, Brief: "do it", Project: f.project, DryRun: true})
			want(t, err, sub)
		})
	}
}

// TestStartRefusals holds one blocking row and its nearest valid row per start refusal.
func TestStartRefusals(t *testing.T) {
	t.Parallel()
	// edited writes fake.yaml as fakeHarness with old replaced by new, after its live pass.
	edited := func(old, new string) func(f *fixture) {
		return func(f *fixture) {
			if err := os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(strings.Replace(fakeHarness, old, new, 1)), 0o600); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	// keyed writes fake.yaml as fakeHarness with a key template and the soldier's key as val,
	// with live passes for the other roles and for the soldier's key at passed.
	keyed := func(key, val, passed string) func(f *fixture) {
		return func(f *fixture) {
			adapter := fakeHarness + key + ": [--" + key + ", \"{" + key + "}\"]\n"
			if err := os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(adapter), 0o600); err != nil {
				f.t.Fatal(err)
			}
			if err := os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(strings.Replace(duo, "prompt: soldier.md", "prompt: soldier.md, "+key+": "+val, 1)), 0o600); err != nil {
				f.t.Fatal(err)
			}
			model, effort := passed, ""
			if key == "effort" {
				model, effort = "", passed
			}
			v, _ := os.ReadFile(f.e.Home.Verified())
			for _, k := range []string{argsKey(adapter, "", ""), argsKey(adapter, model, effort)} {
				v = append(v, "- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+k+"}\n"...)
			}
			if err := os.WriteFile(f.e.Home.Verified(), v, 0o600); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	const noPass = "role reviewer: fake has no live pass for git-worktree with spawn fingerprint…munsu harness verify fake"
	const noSoldierPass = "role soldier: fake has no live pass for git-worktree with spawn fingerprint…munsu harness verify fake"
	type rowOn uint8
	const (
		onHeld     rowOn = 1 << iota // the id's dir is there before the start
		onHook                       // a start hook refuses, which a dry run never runs
		onExact                      // the host's refusal reaches the Human whole
		onDetached                   // the refusal names a detached HEAD
		onEnds                       // the refusal ends with its text: no step follows
		onQueued                     // a valid start waits without opening a live task
	)
	for _, tc := range []struct {
		name  string
		on    rowOn
		setup func(f *fixture)
		id    string
		err   string
	}{
		{"task exists", onHeld, func(f *fixture) { f.mustStart("t1") }, "t1", "task t1 exists in project p (task ids are global); resume it with munsu start t1, or pick another id"},
		{"other task exists", 0, func(f *fixture) { f.mustStart("t2") }, "t1", ""},
		{"stray dir at the id", onHeld, func(f *fixture) { os.MkdirAll(f.e.Home.Tasks("t1"), 0o700) }, "t1", "tasks/t1 is not a task, so task t1 cannot start there; munsu doctor names the step"},
		{"stray file beside the id", 0, func(f *fixture) {
			if err := os.MkdirAll(f.e.Home.Tasks(), 0o700); err != nil {
				f.t.Fatal(err)
			}
			if err := os.WriteFile(f.e.Home.Tasks("notes.txt"), nil, 0o600); err != nil {
				f.t.Fatal(err)
			}
		}, "t1", ""},
		{"max_tasks queues a new lead task", onQueued, func(f *fixture) { f.mustStart("t2"); f.e.Config.MaxTasks = 1 }, "t1", ""},
		{"branch exists", 0, func(f *fixture) { git(f.t, f.primary, "branch", "munsu/t1-x-1") }, "t1", "branch munsu/t1-x-1 exists"},
		{"branch of a longer id", 0, func(f *fixture) { git(f.t, f.primary, "branch", "munsu/t10-x-1") }, "t1", ""},
		{"branch of task t1-b does not block t1", 0, func(f *fixture) { git(f.t, f.primary, "branch", "munsu/t1-b-soldier-1") }, "t1", ""},
		{"branch of task t1 with role b does not block t1-b", 0, func(f *fixture) { git(f.t, f.primary, "branch", "munsu/t1-b-1") }, "t1-b", ""},
		{"pending apply", 0, func(f *fixture) {
			os.MkdirAll(f.indexDone("t1.1700000000"), 0o700)
			os.WriteFile(taskdir.Dir(f.e.Home.Done("t1.1700000000")).PendingApply(), nil, 0o600)
		}, "t1", "stopped task t1 has a pending apply"},
		{"stopped without pending apply", 0, func(f *fixture) {
			if err := os.MkdirAll(f.indexDone("t1.1700000000"), 0o700); err != nil {
				f.t.Fatal(err)
			}
		}, "t1", ""},
		{"stopped with an apply that ends before the start looks again", 0, func(f *fixture) {
			rec := taskdir.Dir(f.indexDone("t1.1700000000")).PendingApply()
			if err := os.MkdirAll(filepath.Dir(rec), 0o700); err != nil {
				f.t.Fatal(err)
			}
			if err := os.WriteFile(rec, nil, 0o600); err != nil {
				f.t.Fatal(err)
			}
			lf, err := lockFile(rec)
			if err != nil {
				f.t.Fatal(err)
			}
			once(f.e.Sys, beforeApplyWait, func() { os.Remove(rec); store.Unflock(lf) })
		}, "t1", ""},
		{"host missing", onExact, func(f *fixture) { f.e.Config.Defaults.Host = "tmux" }, "t1", "pane host tmux is not installed; install it, or set host with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor"},
		{"host unknown", 0, func(f *fixture) { f.e.Config.Defaults.Host = "nope" }, "t1", `unknown pane host "nope"; use tmux, herdr or rex`},
		{"provider missing", 0, func(f *fixture) { p := f.e.Config.Projects["p"]; p.Worktree = "nope"; f.e.Config.Projects["p"] = p }, "t1", "worktree provider nope is missing; enable its plugin or set worktree in config.yaml"},
		{"provider clone", 0, func(f *fixture) { p := f.e.Config.Projects["p"]; p.Worktree = "clone"; f.e.Config.Projects["p"] = p }, "t1", ""},
		{"start hook refuses", onHook, func(f *fixture) {
			f.fakePlugin("gate", "hooks: [start]", map[string]string{"start": `{"refuse":"no forge repo"}`})
		}, "t1", `plugin gate refused start: "no forge repo"…fix what it names, then run munsu start t1 again`},
		{"start hook crashes", onHook | onExact, func(f *fixture) {
			dir := f.fakePlugin("gate", "hooks: [start]", nil)
			os.WriteFile(filepath.Join(dir, "run"), []byte("#!/bin/sh\necho boom >&2\nexit 3\n"), 0o700)
			f.e.Plugins.Enable("gate", "", nil)
		}, "t1", "plugin gate start: exit status 3: boom; fix the plugin, which declares no doctor hook, or disable it with munsu plugin disable gate"},
		{"start hook of a plugin with a doctor hook crashes", onHook | onExact, func(f *fixture) {
			dir := f.fakePlugin("gate", "hooks: [start, doctor]", nil)
			os.WriteFile(filepath.Join(dir, "run"), []byte("#!/bin/sh\necho boom >&2\nexit 3\n"), 0o700)
			f.e.Plugins.Enable("gate", "", nil)
		}, "t1", "plugin gate start: exit status 3: boom; check the plugin with munsu plugin doctor gate, or disable it with munsu plugin disable gate"},
		{"start hook crashes after a quarantine this view still holds was lifted on disk", onHook | onExact, func(f *fixture) {
			dir := f.fakePlugin("gate", "hooks: [start]", nil)
			os.WriteFile(filepath.Join(dir, "run"), []byte("#!/bin/sh\necho boom >&2\nexit 3\n"), 0o700)
			f.e.Plugins.Enable("gate", "", nil)
			pin := f.e.Config.Plugins.Pins["gate"]
			pin.Quarantine = "output is over 1 MiB"
			f.e.Config.Plugins.Pins["gate"] = pin
		}, "t1", "plugin gate start: exit status 3: boom; fix the plugin, which declares no doctor hook, or disable it with munsu plugin disable gate"},
		{"start hook breaks the contract", onHook | onExact, func(f *fixture) {
			dir := f.fakePlugin("gate", "hooks: [start, doctor]", nil)
			os.WriteFile(filepath.Join(dir, "run"), []byte("#!/bin/sh\necho '{}'\n"), 0o700)
			f.e.Plugins.Enable("gate", "", nil)
		}, "t1", "plugin gate is quarantined: output needs exactly one of ok, refuse or retry; fix it, then run munsu plugin enable gate"},
		{"start hook ok", 0, func(f *fixture) { f.fakePlugin("gate", "hooks: [start]", nil) }, "t1", ""},
		{"provider plugin without a worktree hook", 0, func(f *fixture) {
			f.fakePlugin("gate", "hooks: [start]", nil)
			p := f.e.Config.Projects["p"]
			p.Worktree = "gate"
			f.e.Config.Projects["p"] = p
		}, "t1", "worktree provider gate is missing"},
		{"no project", 0, func(f *fixture) { f.project = "" }, "t1", "is not inside any project; cd to a git repository and run munsu init there, or pass --project"},
		{"unknown project", 0, func(f *fixture) { f.project = "nope" }, "t1", `no project "nope" in config.yaml; pass --project with a project munsu init recorded`},
		{"recorded project", 0, func(f *fixture) { f.project = "p" }, "t1", ""},
		{"recorded project whose path is gone", 0, func(f *fixture) { os.Rename(f.primary, f.primary+".gone") }, "t1",
			"repo of project p does not exist; fix it with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor, then run the command again"},
		{"role prompt missing", 0, func(f *fixture) {
			os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(strings.Replace(duo, "prompt: reviewer.md", "prompt: nope.md", 1)), 0o600)
		}, "t1", "role reviewer prompt"},
		{"role prompt from the layouts dir", 0, func(f *fixture) {
			if err := os.WriteFile(f.e.Home.Layouts("mine.md"), []byte("mine"), 0o600); err != nil {
				f.t.Fatal(err)
			}
			if err := os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(strings.Replace(duo, "prompt: reviewer.md", "prompt: mine.md", 1)), 0o600); err != nil {
				f.t.Fatal(err)
			}
		}, "t1", ""},
		{"harness below min_version", 0, func(f *fixture) {
			os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(fakeHarness+"min_version: \"9.0\"\n"), 0o600)
		}, "t1", "role reviewer: fake 1.0 is below min_version 9.0; upgrade fake"},
		{"harness at min_version", 0, func(f *fixture) {
			if err := os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(fakeHarness+"min_version: \"1.0\"\n"), 0o600); err != nil {
				f.t.Fatal(err)
			}
		}, "t1", ""},
		{"no live pass", 0, func(f *fixture) { os.WriteFile(f.e.Home.Verified(), nil, 0o600) }, "t1", "fake has no live pass for git-worktree with spawn fingerprint " + fakeKey + "; run munsu harness verify fake --layout duo --project p"},
		{"no live pass after a failed verify", 0, func(f *fixture) {
			os.WriteFile(f.e.Home.Verified(), []byte("failed:\n- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+fakeKey+", at: \"2026-11-14T06:40:01Z\", cause: \"idle: no prompt\"}\n"), 0o600)
		}, "t1", "fake has no live pass for git-worktree with spawn fingerprint " + fakeKey + "; the last verify failed at 2026-11-14T06:40:01Z: idle: no prompt; run munsu harness verify fake --layout duo --project p"},
		{"a live pass and a newer failed verify", 0, func(f *fixture) {
			v, _ := os.ReadFile(f.e.Home.Verified())
			os.WriteFile(f.e.Home.Verified(), append(v, "failed:\n- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+fakeKey+", at: \"2026-11-14T06:40:01Z\", cause: \"idle: no prompt\"}\n"...), 0o600)
		}, "t1", ""},
		{"role args with no live pass", 0, func(f *fixture) {
			os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(strings.Replace(duo, "prompt: reviewer.md", "prompt: reviewer.md, args: [--x]", 1)), 0o600)
		}, "t1", "role reviewer: fake has no live pass for git-worktree with spawn fingerprint " + argsKey(fakeHarness, "", "", "--x") + "; run munsu harness verify fake --layout duo --project p"},
		{"reader args with no live pass, reviewed on demand", 0, func(f *fixture) {
			if err := os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(strings.Replace(duo, "prompt: reviewer.md", "prompt: reviewer.md, args: [--x]", 1)+"review_on_demand: true\n"), 0o600); err != nil {
				f.t.Fatal(err)
			}
		}, "t1", ""},
		{"no live pass, the project's layout reviewed on demand", 0, func(f *fixture) {
			os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(duo+"review_on_demand: true\n"), 0o600)
			os.WriteFile(f.e.Home.Verified(), nil, 0o600)
		}, "t1", "role soldier: fake has no live pass for git-worktree with spawn fingerprint " + fakeKey + "; run munsu harness verify fake --project p"},
		{"role args with a live pass", 0, func(f *fixture) {
			if err := os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(strings.Replace(duo, "prompt: reviewer.md", "prompt: reviewer.md, args: [--x]", 1)), 0o600); err != nil {
				f.t.Fatal(err)
			}
			v, _ := os.ReadFile(f.e.Home.Verified())
			if err := os.WriteFile(f.e.Home.Verified(), append(v, "- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+argsKey(fakeHarness, "", "", "--x")+"}\n"...), 0o600); err != nil {
				f.t.Fatal(err)
			}
		}, "t1", ""},
		{"harness command changed since its live pass", 0, edited("command: [fakeagent]", "command: [otherbin]"), "t1", noPass},
		{"harness version_cmd changed since its live pass", 0, edited(`version_cmd: [echo, "1.0"]`, `version_cmd: [echo, "fake 1.0"]`), "t1", noPass},
		{"harness args added since its live pass", 0, edited("command: [fakeagent]", "command: [fakeagent]\nargs: [--trial]"), "t1", noPass},
		{"harness session_new changed since its live pass", 0, edited(`[--session, "{session}"]`, `[--new, "{session}"]`), "t1", noPass},
		{"harness isolate changed since its live pass", 0, edited("[--isolate]", "[--isolate, --bare]"), "t1", noPass},
		{"harness env changed since its live pass", 0, edited(`FAKE_ENV: "1"`, `FAKE_ENV: "2"`), "t1", noPass},
		{"harness env_pass added since its live pass", 0, edited("env: {", "env_pass: [FAKE_PASS]\nenv: {"), "t1", noPass},
		{"harness ready added since its live pass", 0, edited("prompt_arg:", "ready: [READY]\nprompt_arg:"), "t1", noPass},
		{"harness attention added since its live pass", 0, edited("prompt_arg:", "attention: {trust_gate: [TRUST]}\nprompt_arg:"), "t1", noPass},
		{"harness keys outside the fingerprint added since its live pass", 0, edited("prompt_arg:", "session_dir: \"{cfg}/sessions\"\nmodels_cmd: [echo, m1]\nefforts: [low, high]\ncomposer: {border: \"─\", herdr_empty: [\"─\"], busy: [BUSY]}\nquiet_ignore: [\"^tick\"]\nprompt_arg:"), "t1", ""},
		{"adapter with a placeholder outside the set", 0, edited(`"{session}"]`, `"{sesion}"]`), "t1",
			".munsu/harnesses/fake.yaml:…{sesion}: unknown placeholder…munsu check"},
		{"adapter with {model} outside the model key", 0, edited(`FAKE_ENV: "1"`, `FAKE_ENV: "{model}"`), "t1",
			".munsu/harnesses/fake.yaml:…{model}…model…env…munsu check"},
		{"adapter with {model} in the model key, added since its live pass", 0, edited("prompt_arg:", "model: [--model, \"{model}\"]\nprompt_arg:"), "t1", noPass},
		{"adapter with {effort} in the effort key, added since its live pass", 0, edited("prompt_arg:", "effort: [--effort, \"{effort}\"]\nprompt_arg:"), "t1", noPass},
		{"no lead harness and no terminal", 0, func(f *fixture) { f.leadless() }, "t1",
			"munsu start runs outside any agent harness and has no terminal to ask on; pass --harness H (munsu harness list shows them)"},
		{"lead harness from an ancestor process", 0, func(f *fixture) {
			f.leadless()
			f.e.Sys.Ancestry = func() ([]string, error) { return []string{"/bin/zsh -l", "fakeagent --session x"}, nil }
		}, "t1", ""},
		{"--harness names no adapter", 0, func(f *fixture) { f.harness = "nope" }, "t1", `unknown harness "nope"; list adapters with munsu harness list`},
		{"--harness names an adapter", 0, func(f *fixture) { f.harness = "fake" }, "t1", ""},
		{"config roles harness names no adapter", 0, func(f *fixture) {
			os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(strings.Replace(duo, "reviewer: {harness: fake, ", "reviewer: {", 1)), 0o600)
			f.e.Config.Defaults.Roles = map[string]config.Role{"reviewer": {Harness: config.Names{"nope"}}}
		}, "t1", `role reviewer: unknown harness "nope"; list adapters with munsu harness list`},
		{"config roles harness names an adapter", 0, func(f *fixture) {
			if err := os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(strings.Replace(duo, "reviewer: {harness: fake, ", "reviewer: {", 1)), 0o600); err != nil {
				f.t.Fatal(err)
			}
			f.e.Config.Defaults.Roles = map[string]config.Role{"reviewer": {Harness: config.Names{"fake"}}}
		}, "t1", ""},
		{"pick with no live pass", 0, func(f *fixture) {
			f.noOtherHarness()
			f.leadless()
			f.pick = func(c []string) (string, error) { return c[0], nil }
			os.WriteFile(f.e.Home.Verified(), nil, 0o600)
		}, "t1", "no installed harness has a live pass; run munsu harness verify fake --project p"},
		{"pick with two installed and no live pass", 0, func(f *fixture) {
			f.noOtherHarness()
			f.leadless()
			f.pick = func(c []string) (string, error) { return c[0], nil }
			os.WriteFile(f.e.Home.Verified(), nil, 0o600)
			os.WriteFile(f.e.Home.Harnesses("fake2.yaml"), []byte(strings.Replace(fakeHarness, "name: fake", "name: fake2", 1)), 0o600)
		}, "t1", "no installed harness has a live pass; run munsu harness verify fake --project p, or munsu harness verify fake2 --project p"},
		{"pick with the only installed harness below min_version", 0, func(f *fixture) {
			f.noOtherHarness()
			f.leadless()
			f.pick = func(c []string) (string, error) { return c[0], nil }
			os.WriteFile(f.e.Home.Verified(), nil, 0o600)
			os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(fakeHarness+"min_version: \"9.0\"\n"), 0o600)
		}, "t1", "no installed harness has a live pass; upgrade fake"},
		{"pick with no harness installed", 0, func(f *fixture) {
			f.noOtherHarness()
			f.leadless()
			f.pick = func(c []string) (string, error) { return c[0], nil }
			os.WriteFile(f.e.Home.Verified(), nil, 0o600)
			os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(strings.Replace(fakeHarness, "[echo, \"1.0\"]", "[no-such-program]", 1)), 0o600)
		}, "t1", "no harness is installed; install one that munsu knows (claude, codex, fake, omp, pi), then run munsu harness verify for it"},
		{"pick among live passes", 0, func(f *fixture) {
			f.leadless()
			f.pick = func(c []string) (string, error) { return c[0], nil }
		}, "t1", ""},
		{"role model on a harness with no model key", 0, func(f *fixture) {
			os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(strings.Replace(duo, "prompt: soldier.md", "prompt: soldier.md, model: m1", 1)), 0o600)
		}, "t1", "role soldier: harness fake has no model key"},
		{"role model on a harness with a model key and its live pass", 0, keyed("model", "m1", "m1"), "t1", ""},
		{"role model with a live pass for another model", 0, keyed("model", "m2", "m1"), "t1", noSoldierPass},
		{"role effort with its live pass", 0, keyed("effort", "high", "high"), "t1", ""},
		{"role effort with a live pass for another effort", 0, keyed("effort", "high", "low"), "t1", noSoldierPass},
		{"host over max_load", 0, func(f *fixture) { f.load(1, 2, nil); f.again = "munsu start t1 --brief 'a b.md' --wait" }, "t1",
			"host_busy: load 2.00 per CPU is over max_load 1; wait for the host to quiet down, then run munsu start t1 --brief 'a b.md' --wait"},
		{"host under max_load", 0, func(f *fixture) { f.load(1, 0.5, nil) }, "t1", ""},
		{"load unreadable with max_load set", 0, func(f *fixture) { f.load(1, 0, errors.New("no sysctl")) }, "t1", "host_busy: the load average is unreadable (no sysctl) and max_load is 1; fix it or unset max_load in config.yaml, then run munsu start"},
		{"load unreadable with max_load unset", 0, func(f *fixture) { f.load(0, 0, errors.New("no sysctl")) }, "t1", ""},
		{"direct on a detached HEAD", onDetached, func(f *fixture) { f.e.Config.Defaults.Worktree = ""; git(f.t, f.primary, "checkout", "-q", "--detach") }, "t1",
			"has a detached HEAD, so a direct task has no branch to work on; check out one with git -C"},
		{"direct on a branch", 0, func(f *fixture) { f.e.Config.Defaults.Worktree = ""; git(f.t, f.primary, "switch", "-q", "-c", "feat") }, "t1", ""},
		{"direct on a primary that is no repo", 0, func(f *fixture) { f.e.Config.Defaults.Worktree = ""; os.RemoveAll(filepath.Join(f.primary, ".git")) }, "t1",
			"of project p is not a git repository"},
		{"direct with no git on the PATH", 0, func(f *fixture) {
			f.e.Config.Defaults.Worktree = ""
			f.e.Environ = append(slices.Clone(f.e.Environ), "PATH="+filepath.Join(filepath.Dir(f.primary), "bin"))
		}, "t1", "git not found on the filtered PATH"},
		{"git-worktree on a detached HEAD", onDetached, func(f *fixture) { git(f.t, f.primary, "checkout", "-q", "--detach") }, "t1",
			"is on a detached HEAD, so the task has no base branch; check out the branch tasks should base on with git -C"},
		{"git-worktree on a detached HEAD with a base", 0, func(f *fixture) {
			git(f.t, f.primary, "checkout", "-q", "--detach")
			p := f.e.Config.Projects["p"]
			p.Base = "main"
			f.e.Config.Projects["p"] = p
		}, "t1", ""},
		{"git-worktree on a branch with no commit", 0, func(f *fixture) { git(f.t, f.primary, "symbolic-ref", "HEAD", "refs/heads/unborn") }, "t1",
			"branch unborn of project p does not exist or has no commit yet"},
		{"git-worktree on a base that names no branch", 0, func(f *fixture) {
			p := f.e.Config.Projects["p"]
			p.Base = "nosuch"
			f.e.Config.Projects["p"] = p
		}, "t1", "branch nosuch of project p does not exist or has no commit yet"},
		{"a seat branch at the base exists", 0, func(f *fixture) { git(f.t, f.primary, "branch", "munsu/t1-scout-1") }, "t1",
			"branch munsu/t1-scout-1 exists; delete it or pick another task id"},
		{"a seat branch with work exists", 0, func(f *fixture) {
			git(f.t, f.primary, "switch", "-q", "-c", "munsu/t1-scout-1")
			f.commit(f.primary, "mine.txt")
			git(f.t, f.primary, "switch", "-q", "main")
		}, "t1", "branch munsu/t1-scout-1 exists and has 1 commit past main; pick another task id, or delete it, which drops"},
		{"a seat branch with two commits exists", 0, func(f *fixture) {
			git(f.t, f.primary, "switch", "-q", "-c", "munsu/t1-scout-1")
			f.commit(f.primary, "mine.txt")
			f.commit(f.primary, "more.txt")
			git(f.t, f.primary, "switch", "-q", "main")
		}, "t1", "branch munsu/t1-scout-1 exists and has 2 commits past main"},
		{"a branch under the id that names no seat exists", 0, func(f *fixture) { git(f.t, f.primary, "branch", "munsu/t1-notes") }, "t1", ""},
		{"direct whose path is gone", 0, func(f *fixture) { f.e.Config.Defaults.Worktree = ""; os.Rename(f.primary, f.primary+".gone") }, "t1",
			"repo of project p does not exist; fix it with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor, then run the command again"},
		{"direct on an untracked file", 0, func(f *fixture) {
			f.e.Config.Defaults.Worktree = ""
			os.WriteFile(filepath.Join(f.primary, "new.txt"), nil, 0o644)
		}, "t1", "has uncommitted or untracked files, which direct writers would share; commit or remove them"},
		{"direct on an untracked file the repo's status hides", 0, func(f *fixture) {
			f.e.Config.Defaults.Worktree = ""
			git(f.t, f.primary, "config", "status.showUntrackedFiles", "no")
			os.WriteFile(filepath.Join(f.primary, "new.txt"), nil, 0o644)
		}, "t1", "has uncommitted or untracked files, which direct writers would share; commit or remove them"},
		{"direct beside an ignored file", 0, func(f *fixture) {
			f.e.Config.Defaults.Worktree = ""
			os.WriteFile(filepath.Join(f.primary, ".git", "info", "exclude"), []byte("new.txt\n"), 0o644)
			if err := os.WriteFile(filepath.Join(f.primary, "new.txt"), nil, 0o644); err != nil {
				f.t.Fatal(err)
			}
		}, "t1", ""},
		{"direct beside a direct task", 0, func(f *fixture) { f.e.Config.Defaults.Worktree = ""; f.mustStart("t2") }, "t1",
			"task t2 already has a direct writer in the primary…; stop it with munsu stop t2, or give this task's writers their own trees with worktree: git-worktree"},
		{"direct beside a git-worktree task", 0, func(f *fixture) { f.mustStart("t2"); f.e.Config.Defaults.Worktree = "" }, "t1", ""},
		{"direct beside a task record that does not parse", 0, func(f *fixture) {
			f.e.Config.Defaults.Worktree = ""
			if err := errors.Join(os.MkdirAll(f.e.Home.Tasks("t2"), 0o700), os.WriteFile(f.e.Home.Tasks("t2", "task.yaml"), nil, 0o600)); err != nil {
				f.t.Fatal(err)
			}
		}, "t1", "t2 cannot be loaded…t2/task.yaml does not parse…fix or restore"},
		{"direct beside a half-made task dir", 0, func(f *fixture) {
			f.e.Config.Defaults.Worktree = ""
			if err := os.MkdirAll(f.e.Home.Tasks("t2"), 0o700); err != nil {
				f.t.Fatal(err)
			}
		}, "t1", ""},
		{"prompts file missing", 0, func(f *fixture) {
			f.e.Config.Prompts = []config.Prompt{{File: "rules.md", Roles: []string{"reviewer"}}}
		}, "t1", "prompts file rules.md for role reviewer….munsu/prompts/; add it there, or drop it from prompts with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor"},
		{"prompts file is a symlink", 0, func(f *fixture) {
			f.e.Config.Prompts = []config.Prompt{{File: "rules.md", Roles: []string{"reviewer"}}}
			os.MkdirAll(f.e.Home.Prompts(), 0o700)
			os.Symlink("/etc/hosts", f.e.Home.Prompts("rules.md"))
		}, "t1", "prompts file rules.md for role reviewer….munsu/prompts/rules.md is a symbolic link"},
		{"prompts file named by a bare slash", 0, func(f *fixture) {
			f.e.Config.Prompts = []config.Prompt{{File: "/", Roles: []string{"reviewer"}}}
		}, "t1", `prompts file / for role reviewer…"/" is not a plain file name in …/.munsu/prompts`},
		{"--layout names no layout", 0, func(f *fixture) { f.layout = "nosuch" }, "t1", `--layout: no layout "nosuch" in `},
		{"project layout names no layout", 0, func(f *fixture) { p := f.e.Config.Projects["p"]; p.Layout = "nosuch"; f.e.Config.Projects["p"] = p }, "t1",
			`projects.p.layout in config.yaml: no layout "nosuch" in `},
		{"defaults layout names no layout", 0, func(f *fixture) { f.e.Config.Defaults.Layout = "nosuch" }, "t1", `defaults.layout in config.yaml: no layout "nosuch" in `},
		{"user layout with an unknown key", 0, func(f *fixture) {
			os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(duo+"colour: red\n"), 0o600)
		}, "t1", ".munsu/layouts/duo.yaml: yaml: line 5:…munsu check"},
		{"adapter with an unknown key", 0, func(f *fixture) {
			os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(fakeHarness+"colour: red\n"), 0o600)
		}, "t1", ".munsu/harnesses/fake.yaml: yaml: line 9:…munsu check"},
		{"user layout whose name is not its file", onEnds, func(f *fixture) {
			os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(strings.Replace(duo, "name: duo", "name: other", 1)), 0o600)
		}, "t1", `names "other"; set name: duo in it`},
		{"user layout that does not validate", 0, func(f *fixture) {
			os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(strings.Replace(duo, "count: 2", "count: 0", 1)), 0o600)
		}, "t1", "layout duo does not validate…count must be at least 1…; fix it, then run munsu check"},
		{"layout that validates until config gives a reader a harness that cannot isolate", onExact, func(f *fixture) {
			os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(strings.Replace(duo, "reviewer: {harness: fake, ", "reviewer: {", 1)), 0o600)
			os.WriteFile(f.e.Home.Harnesses("noiso.yaml"), []byte(strings.Replace(strings.Replace(fakeHarness, "name: fake", "name: noiso", 1), "isolate: {argv: [--isolate]}\n", "", 1)), 0o600)
			f.e.Config.Defaults.Roles = map[string]config.Role{"reviewer": {Harness: []string{"noiso"}}}
		}, "t1", "layout duo does not validate\nrole reviewer: harness noiso, from defaults.roles.reviewer in config.yaml, cannot isolate, which access read needs; drop it there or pick a harness that isolates"},
		{"project layout a user layout over a defaults layout that names none", 0, func(f *fixture) {
			f.e.Config.Defaults.Layout = "nosuch"
			p := f.e.Config.Projects["p"]
			p.Layout = "duo"
			f.e.Config.Projects["p"] = p
		}, "t1", ""},
		{"cap that refuses a pane layout", 0, func(f *fixture) {
			f.e.Config.Budgets.Workspace.MaxTokens = 1
		}, "t1", "workspace budget: unknown spend for unmetered pane in t1; use a headless layout"},
		{"cap on another project", 0, func(f *fixture) {
			f.e.Config.Projects["q"] = config.Project{Budget: config.Budget{MaxTokens: 1}}
		}, "t1", ""},
		{"prompts file present", 0, func(f *fixture) {
			f.e.Config.Prompts = []config.Prompt{{File: "rules.md", Roles: []string{"reviewer"}}}
			os.MkdirAll(f.e.Home.Prompts(), 0o700)
			os.WriteFile(f.e.Home.Prompts("rules.md"), []byte("rules"), 0o600)
		}, "t1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tc.setup(f)
			// The start runs on the home its dry run left.
			for _, dry := range []bool{true, false} {
				t.Run(fmt.Sprintf("dry=%v", dry), func(t *testing.T) {
					started, err := Start(context.Background(), f.e, StartOpts{ID: tc.id, Brief: "do it", Project: f.project, DryRun: dry, Harness: f.harness, Layout: f.layout, Again: f.again, Pick: f.pick})
					// start hooks run on creation only, so a dry run never meets their refusal.
					wantErr := tc.err
					if dry && tc.on&onHook != 0 {
						wantErr = ""
					}
					want(t, err, wantErr)
					if tc.on&onDetached == 0 && strings.Contains(fmt.Sprint(err), "detached HEAD") {
						t.Fatalf("err %q reads as a detached HEAD", err)
					}
					// The host's own refusal reaches the Human whole, with no prefix or second
					// step.
					if tc.on&onExact != 0 && wantErr != "" && err.Error() != wantErr {
						t.Fatalf("err %q, want exactly %q", err, wantErr)
					}
					if tc.on&onEnds != 0 && !strings.HasSuffix(err.Error(), wantErr) {
						t.Fatalf("err %q, want it to end with %q", err, wantErr)
					}
					if tc.on&onHeld != 0 {
						return
					}
					queued := tc.on&onQueued != 0
					if (started != nil && started.Queued != nil) != queued {
						t.Fatalf("want queued=%v, got %v", queued, started)
					}
					// A refusal, dry run or queue entry makes no task dir, tree or branch.
					_, terr := os.Lstat(f.e.Home.Tasks(tc.id))
					_, rerr := os.Lstat(f.e.Home.Trees(tc.id))
					out, _ := exec.Command("git", "-C", f.primary, "branch", "--list", "munsu/"+tc.id+"-soldier-1").Output()
					if made := terr == nil || rerr == nil || len(out) > 0; made != (wantErr == "" && !dry && !queued) {
						t.Fatalf("task dir %v, tree %v, branch %q after err %v dry %v", terr, rerr, out, err, dry)
					}
				})
			}
		})
	}
}

func TestResolveLayoutHarness(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.leadless()
	for _, tc := range []struct {
		name, above, harness, unattended, refusal string
	}{
		{"no caller harness", "/bin/sh", "", "", "munsu formula run runs outside any agent harness"},
		{"explicit override", "/bin/sh", "fake", "", ""},
		{"unattended below an agent", "fakeagent", "", "pin it", "a role names no harness…pin it"},
		{"unattended with a stored harness", "claude", "fake", "pin it", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.e.Sys.Ancestry = func() ([]string, error) { return []string{tc.above}, nil }
			o := StartOpts{Project: f.project, Layout: "duo", Harness: tc.harness, Unattended: tc.unattended}
			got, err := o.ResolveLayoutHarness(f.e, "munsu formula run", false)
			want(t, err, tc.refusal)
			if got != tc.harness {
				t.Fatalf("harness %q, want %q", got, tc.harness)
			}
		})
	}
}

// TestStartWaitsForCreate: a start of an id whose dir a create holds waits for that create;
// a finished one resumes, and a dir still without task.yaml is then a stray.
func TestStartWaitsForCreate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		finished bool
		err      string
	}{
		{"create finishes", true, ""},
		{"create leaves no task.yaml", false, "tasks/t1 is not a task, so task t1 cannot start there; munsu doctor names the step"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tk := f.mustStart("t1")
			yml := tk.dir.TaskYAML()
			noErr(t, os.Rename(yml, yml+".x"))
			lk, err := store.LockTasks(f.e.Home, []string{"t1"})
			noErr(t, err)
			done := make(chan struct{})
			go func() {
				defer close(done)
				time.Sleep(300 * time.Millisecond)
				if tc.finished {
					os.Rename(yml+".x", yml)
				}
				lk.Unlock()
			}()
			_, err = Start(context.Background(), f.e, StartOpts{ID: "t1"})
			<-done
			want(t, err, tc.err)
		})
	}
}

// TestSeatsReadStartingWhileSpawned: each path that spawns claims its seats, a round's readers
// all at once, from before the seat's state exists until it returns, and a spawn claims no seat it
// does not name. A resume claims from its lead's adoption, and a create adopts before its task
// exists; a resume and a restart claim through their kill.
func TestSeatsReadStartingWhileSpawned(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	os.WriteFile(f.e.Home.Layouts("tri.yaml"), []byte("name: tri\nroles:\n  soldier:  {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}\n  reviewer: {harness: fake, count: 2, access: read, prompt: reviewer.md}\n"), 0o600)
	var got []string
	claimed := func(what string) {
		var held []string
		for _, s := range []string{"soldier-1", "reviewer-1.r1", "reviewer-2.r1"} {
			if isClaimed(t, f.e.Home, "t1", s) {
				held = append(held, s)
			}
		}
		got = append(got, what+": "+strings.Join(held, " "))
	}
	f.host.spawning = func(tag string) { claimed("spawn " + tag) }
	f.host.adopting = func() { claimed("adopt") }
	f.host.killing = func(tag string) {
		claimed("kill " + tag)
		if note := f.e.DeadNote(tag); note != "" {
			t.Errorf("%s is told dead while it is spawned: %s", tag, note)
		}
	}
	// A direct writer makes the create take spawn.lock inside written; held here, the create waits
	// there, after the seat records exist, and the seat must already read claimed.
	f.e.Config.Defaults.Worktree = ""
	sl, err := lockFile(f.e.Home.SpawnLock())
	noErr(t, err)
	type started struct {
		tk  *Task
		err error
	}
	created := make(chan started, 1)
	go func() {
		tk, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: "do it", Project: "p", Layout: "tri"})
		created <- started{tk, err}
	}()
	testwait.Until(t, 10*time.Second, 5*time.Millisecond, func() bool { return isClaimed(t, f.e.Home, "t1", "soldier-1") }, "soldier-1 was not claimed while the create waited on spawn.lock")
	store.Unflock(sl)
	c := <-created
	if c.err != nil {
		t.Fatal(c.err)
	}
	tk := c.tk
	f.host.state["t1/soldier-1"] = proc.Dead
	if f.e.DeadNote("t1/soldier-1") == "" {
		t.Error("a dead seat no spawn holds is not told dead")
	}
	if _, err := Start(context.Background(), f.e, StartOpts{ID: "t1"}); err != nil {
		t.Fatal(err)
	}
	f.work(tk)
	if _, _, err := Review(context.Background(), f.e, "t1", ""); err != nil {
		t.Fatal(err)
	}
	noErr(t, Restart(context.Background(), f.e, "t1", "soldier-1", false, "", ""))
	claimed("after")
	const readers = "reviewer-1.r1 reviewer-2.r1"
	if want := []string{"adopt: ", "spawn t1/soldier-1: soldier-1", "adopt: soldier-1", "kill t1/soldier-1: soldier-1", "spawn t1/soldier-1: soldier-1",
		"spawn t1/reviewer-1.r1: " + readers, "spawn t1/reviewer-2.r1: " + readers,
		"kill t1/soldier-1: soldier-1", "spawn t1/soldier-1: soldier-1", "after: "}; !slices.Equal(got, want) {
		t.Fatalf("claimed %q, want %q", got, want)
	}
}

// TestComposerStarting: while a start holds the task's flock each of its seats reads starting, one
// that is up beside one still being spawned too, so the workbench offers no send that the flock
// would refuse. Once it returns, neither does and a send goes through.
func TestComposerStarting(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	noErr(t, os.WriteFile(f.e.Home.Layouts("trio.yaml"), []byte(trio), 0o600))
	uuid := NewUUID()
	read := func(seat string) (starting, busy bool) {
		c, err := ComposerOf(f.e, "t1", seat, uuid)
		noErr(t, err)
		_, err = SendAt(f.e, "t1", seat, uuid, []byte("hello"), nil, false)
		return c.Starting, err != nil && strings.Contains(err.Error(), "is busy")
	}
	var spawned []string
	f.host.spawning = func(tag string) {
		spawned = append(spawned, tag)
		for _, seat := range []string{"soldier-1", "helper-1"} {
			if starting, busy := read(seat); !starting || !busy {
				t.Errorf("%s while %s is spawned: starting %v, a send refused %v, want both", seat, tag, starting, busy)
			}
		}
	}
	_, err := Start(context.Background(), f.e, StartOpts{ID: "t1", UUID: uuid, Brief: "do it", Project: "p", Layout: "trio"})
	noErr(t, err)
	if len(spawned) != 2 {
		t.Fatalf("spawned %q, want two seats", spawned)
	}
	for _, seat := range []string{"soldier-1", "helper-1"} {
		if starting, busy := read(seat); starting || busy {
			t.Errorf("%s after the start: starting %v, a send refused %v, want neither", seat, starting, busy)
		}
	}
}

// TestSeatServerFence: the seat env carries <tmp>/herdr.sock, and Rex endpoints and a Rex
// runtime dir where no server can listen, whatever the spawner's values are, even when the
// adapter passes them through or sets others.
func TestSeatServerFence(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, herdr, rex, rexDir string }{
		{"spawner servers set", "/spawner/herdr/herdr.sock", "unix:///spawner/rex/server.sock", "/spawner/rex"},
		{"spawner servers unset", "", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.setenv("HERDR_SOCKET_PATH", c.herdr)
			f.setenv("REX_SERVER", c.rex)
			f.setenv("REX_HOME", c.rex)
			f.setenv("REX_RUNTIME_DIR", c.rexDir)
			adapter := strings.Replace(fakeHarness, "env: {", "env_pass: [HERDR_SOCKET_PATH, REX_SERVER, REX_HOME, REX_RUNTIME_DIR]\nenv: {HERDR_SOCKET_PATH: /adapter/herdr.sock, REX_SERVER: unix:///adapter/rex.sock, REX_HOME: unix:///adapter/rex.sock, REX_RUNTIME_DIR: /adapter/rex, ", 1)
			noErr(t, os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(adapter), 0o600))
			v, _ := os.ReadFile(f.e.Home.Verified())
			os.WriteFile(f.e.Home.Verified(), append(v, "- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+argsKey(adapter, "", "")+"}\n"...), 0o600)
			tk := f.mustStart("t1")
			s, _ := tk.seat("soldier-1")
			for k, want := range map[string]string{"HERDR_SOCKET_PATH": filepath.Join(s.Tmp, "herdr.sock"), "REX_SERVER": "unix:///dev/null/rex.sock", "REX_HOME": "unix:///dev/null/rex.sock",
				"REX_RUNTIME_DIR": "/dev/null/rex"} {
				if got := f.execs["soldier-1"].env[k]; got != want {
					t.Errorf("seat %s %q, want %q", k, got, want)
				}
			}
		})
	}
}

// TestStartBriefProtocol: a brief that starts with the protocol, as a council's recorded
// brief.md does, gets it once; any other brief is kept whole after it.
func TestStartBriefProtocol(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, brief, want string }{
		{"starts with the protocol", protocol + "do it", protocol + "do it\n"},
		{"does not start with it", " " + protocol + "do it", protocol + " " + protocol + "do it\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tk, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: tc.brief, Project: f.project})
			noErr(t, err)
			if b, _ := os.ReadFile(tk.dir.Brief()); string(b) != tc.want {
				t.Fatalf("brief.md %q, want %q", b, tc.want)
			}
		})
	}
}

func TestStartWritesTaskAndSpawnsWriter(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.fakePlugin("data", "hooks: [start]", nil)
	planted := f.e.Home.Trees("planted")
	noErr(t, os.MkdirAll(planted, 0o700))
	noErr(t, os.WriteFile(filepath.Join(planted, "fakeagent"), []byte("#!/bin/sh\n"), 0o700))
	f.setenv("PATH", ".:"+planted+":"+f.e.getenv("PATH"))
	tk := f.mustStart("t1")
	got, err := Load(f.e, "t1")
	noErr(t, err)
	if got.UUID != tk.UUID || got.Lead != pane.LeadAddr("%1") || got.BaseBranch != "main" || got.BaseSha != git(t, f.primary, "rev-parse", "main") ||
		!slices.Equal(got.Plugins, []string{"data"}) || got.Layout.Roles["reviewer"].Count != 2 {
		t.Fatalf("task.yaml %+v", got)
	}
	if b, _ := os.ReadFile(got.dir.TaskYAML()); !strings.Contains(string(b), "\nlead: lead:%1\n") {
		t.Fatalf("task.yaml records its lead as %q", b)
	}
	if !slices.Equal(f.host.spawned, []string{"t1/soldier-1"}) {
		t.Fatalf("spawned %v; readers spawn only at a round", f.host.spawned)
	}
	s, _ := tk.seat("soldier-1")
	if s.Branch != "munsu/t1-soldier-1" || git(t, s.Tree.Path, "rev-parse", "--abbrev-ref", "HEAD") != s.Branch {
		t.Fatalf("seat %+v", s)
	}
	x := f.execs["soldier-1"]
	if want := []string{"fakeagent", "--session", s.Session, "--isolate", firstLine}; !slices.Equal(x.argv, want) || filepath.Base(x.bin) != "fakeagent" ||
		strings.HasPrefix(x.bin, f.e.Home.Root) {
		t.Fatalf("argv %q bin %s", x.argv, x.bin)
	}
	if path := filepath.SplitList(x.env["PATH"]); slices.Contains(path, ".") || slices.Contains(path, planted) || len(path) == 0 {
		t.Fatalf("seat PATH %q keeps a relative or seat-writable entry", x.env["PATH"])
	}
	for k, v := range map[string]string{"CLAUDECODE": "", "FOO_TOKEN": "", harness.ChatEnv: "", "FAKE_ENV": "1", "MUNSU_TASK": "t1", "MUNSU_GEN": "1",
		"MUNSU_BUSY": tk.SeatDir("soldier-1").Busy(), "MUNSU_BRIEF": tk.dir.Brief(), "TMPDIR": s.Tmp, "TMUX_TMPDIR": s.Tmp,
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": tk.SeatDir("soldier-1").GitConfig(), "GIT_CONFIG_PARAMETERS": "'maintenance.auto=false'", "HOME": f.e.getenv("HOME")} {
		if x.env[k] != v {
			t.Errorf("env %s = %q, want %q", k, x.env[k], v)
		}
	}
	for k, v := range map[string]string{"user.name": "Human", "alias.co": "checkout", "alias.q": `!echo "x" \ y`, "alias.ml": "!f() {\n echo a b\n}; f", "credential.helper": "", "gc.auto": "0"} {
		if got := git(t, f.primary, "config", "-f", tk.SeatDir("soldier-1").GitConfig(), "--get", k); got != v {
			t.Errorf("gitconfig %s = %q, want %q", k, got, v)
		}
	}
	if out, _ := exec.Command("git", "config", "-f", tk.SeatDir("soldier-1").GitConfig(), "--get", "core.editor").Output(); len(out) != 0 {
		t.Errorf("gitconfig carries core.editor %q", out)
	}
}

// TestNoMaintenance: in a project whose own config has git run maintenance every time, a seat's
// commit, a chat agent's and munsu's own calls start none; the Human's commit there does.
func TestNoMaintenance(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.mustStart("t1")
	for _, kv := range [][2]string{{"maintenance.auto", "true"}, {"maintenance.autoDetach", "false"}, {"maintenance.geometric-repack.auto", "-1"}, {"gc.auto", "1"}} {
		git(t, f.primary, "config", kv[0], kv[1])
	}
	var seat []string
	for k, v := range f.execs["soldier-1"].env {
		seat = append(seat, k+"="+v)
	}
	agent := f.e
	agent.Environ = append(slices.Clone(f.e.Environ), "GIT_CONFIG_PARAMETERS='user.name=kept'")
	other := filepath.Join(t.TempDir(), "other")
	git(t, f.primary, "clone", "-q", ".", other)
	git(t, other, "commit", "-q", "--allow-empty", "-m", "other")
	commit := []string{"commit", "-q", "--allow-empty", "-m", "x"}
	for _, tc := range []struct {
		name, dir string
		env       []string // nil for munsu's own git
		args      []string
		want      bool
	}{
		{"the Human's commit", f.primary, f.e.Environ, commit, true},
		{"a seat's commit", f.e.Home.Trees("t1", "soldier-1"), seat, commit, false},
		{"a chat agent's commit", f.primary, agent.AgentEnv(), commit, false},
		{"munsu's commit", f.primary, nil, commit, false},
		{"munsu's fetch", f.primary, nil, []string{"fetch", "-q", "--no-tags", "--", other, "HEAD"}, false},
	} {
		trace := filepath.Join(t.TempDir(), "trace")
		var err error
		if tc.env == nil {
			g := f.e.Git(tc.dir, nil)
			g.Env = append(g.Env, "GIT_TRACE="+trace)
			_, err = g.Run(context.Background(), tc.args...)
		} else {
			c := exec.Command("git", tc.args...)
			c.Dir, c.Env = tc.dir, append(slices.Clone(tc.env), "GIT_TRACE="+trace)
			err = c.Run()
		}
		noErr(t, err)
		b, err := os.ReadFile(trace)
		noErr(t, err)
		if got := strings.Contains(string(b), "maintenance run"); got != tc.want {
			t.Errorf("%s started maintenance: %v, want %v", tc.name, got, tc.want)
		}
	}
	if got, _ := store.LookupEnv(agent.AgentEnv(), "GIT_CONFIG_PARAMETERS"); got != "'user.name=kept' 'maintenance.auto=false'" {
		t.Errorf("a chat agent's git settings %s lost one of the Human's or munsu's", got)
	}
}

// TestGitconfigText: an entry whose key has no section and name is an error naming the key, not a
// panic; the valid rows are the entries of TestStartWritesTaskAndSpawnsWriter.
func TestGitconfigText(t *testing.T) {
	for _, key := range []string{"noseparator", ".name", "user."} {
		if _, err := gitconfigText([][2]string{{key, "v"}}); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("key %q: err %v, want one naming it", key, err)
		}
	}
	d := t.TempDir()
	missing := filepath.Join(d, "nope")
	if hasGlobalGitConfig(Env{Environ: []string{"GIT_CONFIG_GLOBAL=" + missing, "HOME=" + d}}) {
		t.Fatal("hasGlobalGitConfig true for missing GIT_CONFIG_GLOBAL")
	}
	if hasGlobalGitConfig(Env{Environ: []string{"HOME=" + d}}) {
		t.Fatal("hasGlobalGitConfig true when neither ~/.gitconfig nor XDG git/config exists")
	}
	xdg := filepath.Join(d, "xdg")
	noErr(t, os.MkdirAll(filepath.Join(xdg, "git"), 0o700))
	noErr(t, os.WriteFile(filepath.Join(xdg, "git", "config"), []byte("[user]\n\tname = X\n"), 0o600))
	if !hasGlobalGitConfig(Env{Environ: []string{"HOME=" + d, "XDG_CONFIG_HOME=" + xdg}}) {
		t.Fatal("hasGlobalGitConfig false when XDG git/config exists")
	}
}

func TestExecSeatRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(f *fixture)
		err   string
	}{
		{"harness command installed", func(f *fixture) {}, ""},
		{"harness command given by a path off PATH", func(f *fixture) {
			bin := filepath.Join(filepath.Dir(f.primary), "off", "fakeagent")
			if err := os.MkdirAll(filepath.Dir(bin), 0o700); err != nil {
				f.t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(filepath.Dir(f.primary), "bin", "fakeagent"), bin); err != nil {
				f.t.Fatal(err)
			}
			if err := os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(strings.Replace(fakeHarness, "[fakeagent]", "["+bin+"]", 1)), 0o600); err != nil {
				f.t.Fatal(err)
			}
		}, ""},
		{"harness command not installed", func(f *fixture) { os.Remove(filepath.Join(filepath.Dir(f.primary), "bin", "fakeagent")) },
			"seat t1/soldier-1 cannot run fakeagent, which is not an executable on the filtered PATH; install it, then run munsu restart t1/soldier-1"},
		{"other seat refused", func(f *fixture) { f.e.Task, f.e.Seat = "t1", "reviewer-1.r1" },
			"seat t1/reviewer-1.r1 may not exec-seat t1/soldier-1"},
		{"same seat allowed", func(f *fixture) { f.e.Task, f.e.Seat = "t1", "soldier-1" }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.mustStart("t1")
			tc.setup(f)
			delete(f.execs, "soldier-1")
			err := ExecSeat(f.e, "t1", "soldier-1")
			want(t, err, tc.err)
			if _, ran := f.execs["soldier-1"]; ran != (tc.err == "") {
				t.Fatalf("exec ran %v", ran)
			}
		})
	}
}

// TestSpawnChecksIdentAgainstPanePID: a pane pid other than the ident's refuses while that
// process lives; once it has exited (a dead pane reads pid 0), reaped or not, the spawn stands,
// for the watcher to report the exit. A live pane with no ident is asked about at most every
// panePoll until identWait ends, and the refusal names the host's line to look at the pane the
// spawn made, or munsu attach when the host finds none; an ident found is checked against a
// fresh ask, so an earlier host error does not fail a seat that runs, nor one while exec-seat
// runs. A start returns once the ident's pid runs the recorded program, or, its ident written,
// when identWait ends: standing once an ask matched the pane's pid or the last ask's host did
// not fail, else with that failure.
func TestSpawnChecksIdentAgainstPanePID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, gone string
		pid        int
		silent     bool
		flaky      int
		attach     int
		err        string
	}{
		{"pane pid differs", "", 1, false, 0, 0, "ident pid…its launch is uncertain…munsu restart t1/soldier-1"},
		{"pane pid matches", "", os.Getpid(), false, 0, 0, ""},
		{"pane pid matches after a host error", "", os.Getpid(), false, 1, 0, ""},
		{"pane pid matches, exec-seat yet to exec the harness while the host fails an ask", "execing", os.Getpid(), false, 2, 0, ""},
		{"pane pid matches, exec-seat's exec outlasts identWait", "stuck", os.Getpid(), false, 0, 0, ""},
		{"exec-seat's exec outlasts identWait, the host failing every ask", "stuck", os.Getpid(), false, 1 << 30, 0, "host busy"},
		{"pane pid matches, exec-seat's process unreadable till identWait, the host failing an ask", "unreadable", os.Getpid(), false, 3, 0, ""},
		{"pane dead after host errors, the seat's process unreadable till identWait", "failing", 0, false, 2, 0, ""},
		{"seat process exited before the check", "reaped", 0, false, 0, 0, ""},
		{"seat process exited before the check, reaped as it is probed", "reaping", 0, false, 0, 0, ""},
		{"seat process exited, not yet reaped, another process in its pane", "defunct", 1, false, 0, 0, "ident pid"},
		{"live pane that writes no ident, found by the pid its spawn returned", "", os.Getpid(), true, 0, os.Getpid(),
			"seat t1/soldier-1 wrote no ident within 1.1s; look with fake-attach t1/soldier-1; its launch is uncertain…munsu restart t1/soldier-1"},
		{"live pane that writes no ident, which the host cannot find", "", os.Getpid(), true, 0, 1, "look with munsu attach t1/soldier-1; its launch is uncertain…munsu restart t1/soldier-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.host.pid, f.host.silent, f.host.flaky, f.host.attachPID = tc.pid, tc.silent, tc.flaky, tc.attach
			execWait := tc.gone == "execing" || tc.gone == "stuck" || tc.gone == "unreadable"
			if tc.silent || execWait && tc.gone != "execing" || tc.gone == "failing" {
				f.e.Sys.identWait = 1100 * time.Millisecond
			}
			waited, n := false, 0
			if tc.gone != "" {
				exec, probe := f.e.Sys.execve, f.e.Sys.probe
				f.e.Sys.execve = func(bin string, argv, env []string) error {
					probed := false
					f.e.Sys.probe = func(pid int) (proc.Ident, error) {
						if tc.gone == "reaped" || tc.gone == "reaping" && probed {
							return proc.Ident{}, proc.ErrNoProcess
						}
						if tc.gone == "failing" {
							return proc.Ident{}, errors.New("ps failed")
						}
						probed = true
						id, err := probe(pid)
						if execWait {
							// exec-seat, then procfs's reads inside an execve from another thread and
							// darwin ps's, a zombie's included, then env on its way to the harness's
							// interpreter, then the harness; stuck stays exec-seat, unreadable fails
							// after it.
							switch n++; {
							case n == 1 || tc.gone == "stuck":
								id.Program = "munsu exec-seat t1 soldier-1"
							case tc.gone == "unreadable":
								return proc.Ident{}, errors.New("ps failed")
							case n == 2:
								id.Program, id.Defunct = "[munsu] <defunct>", true
							case n == 3:
								id.Program = "[munsu]"
							case n == 4:
								id.Program = "(munsu)"
							case n == 5:
								id.Program, id.Defunct = "fakeagent <defunct>", true
							case n == 6:
								id.Program = "/usr/bin/env node /usr/local/bin/fakeagent"
							default:
								waited = tc.gone == "execing"
							}
							return id, err
						}
						id.Defunct = true
						return id, err
					}
					return exec(bin, argv, env)
				}
			}
			began := time.Now()
			_, err := f.start("t1")
			want(t, err, tc.err)
			took, full := time.Since(began), tc.gone == "stuck" || tc.gone == "unreadable" || tc.gone == "failing"
			if full && took < f.e.Sys.identWait {
				t.Fatalf("start returned in %s, after %d reads of its seat; want after identWait, %s", took, n, f.e.Sys.identWait)
			}
			if tc.gone == "execing" && (!waited || took > f.e.Sys.identWait/2) {
				t.Fatalf("start returned in %s, after %d reads of its seat; want at the harness's read", took, n)
			}
			if tc.silent && f.host.asked > 3 {
				t.Fatalf("the pane was asked about %d times in 1.1s", f.host.asked)
			}
			// A seat whose ident check failed while its harness may run has an uncertain launch,
			// which no resume replays and whose step is its restart, never a start's respawn; one
			// that started leaves no launch.
			tk, lerr := Load(f.e, "t1")
			noErr(t, lerr)
			s, lerr := tk.seat("soldier-1")
			noErr(t, lerr)
			if failed := tc.err != ""; s.HasUncertainLaunch() != failed || !failed && s.Launch != nil || failed && strings.Contains(err.Error(), "which respawns it") {
				t.Fatalf("launch %+v after %v", s.Launch, err)
			}
			if tc.silent {
				spawned := len(f.host.spawned)
				_, err = Start(context.Background(), f.e, StartOpts{ID: "t1"})
				if s, _ = tk.seat("soldier-1"); err != nil || len(f.host.spawned) != spawned || !s.HasUncertainLaunch() {
					t.Fatalf("resume of an uncertain launch: err %v, spawns %d->%d, launch %+v", err, spawned, len(f.host.spawned), s.Launch)
				}
			}
		})
	}
}

func TestReviewRounds(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.mustStart("t1")
	s, _ := tk.seat("soldier-1")
	// The change renames a file, adds one whose name holds a quote and a newline, and adds more
	// paths than the review context lists.
	odd := "we\"ird\nname.txt"
	os.WriteFile(filepath.Join(s.Tree.Path, "b.txt"), []byte("b\n"), 0o644)
	os.WriteFile(filepath.Join(s.Tree.Path, odd), []byte("odd\n"), 0o644)
	os.MkdirAll(filepath.Join(s.Tree.Path, "z"), 0o755)
	for i := range contextPaths + 2 {
		os.WriteFile(filepath.Join(s.Tree.Path, "z", fmt.Sprintf("f%03d", i)), []byte(fmt.Sprint(i)), 0o644)
	}
	git(t, s.Tree.Path, "mv", "a.txt", "renamed.txt")
	git(t, s.Tree.Path, "add", "-A")
	git(t, s.Tree.Path, "commit", "-q", "-m", "b")
	sha := git(t, s.Tree.Path, "rev-parse", "HEAD")
	task, _ := os.ReadFile(tk.dir.Brief())
	for n := 1; n <= 2; n++ {
		if got, _, err := Review(context.Background(), f.e, "t1", ""); err != nil || got != n {
			t.Fatalf("round %d: %d, %v", n, got, err)
		}
		r := fmt.Sprintf("reviewer-1.r%d", n)
		b, _ := os.ReadFile(f.execs[r].env["MUNSU_BRIEF"])
		for _, w := range []string{string(task), fmt.Sprintf("Round %d reviews %s", n, sha), "1 commit; ", `R "a.txt" -> "renamed.txt"`, strconv.Quote(odd), "5 more paths are not listed", "git diff --name-status -M " + tk.BaseSha + " " + sha} {
			if !strings.Contains(string(b), w) || f.execs[r].env["MUNSU_BRIEF"] != tk.SeatDir(r).Brief() {
				t.Fatalf("%s brief lacks %q: %s", r, w, b)
			}
		}
	}
	rs, _ := tk.dir.Rounds()
	if len(rs) != 2 || rs[0] != (taskdir.Round{N: 1, Sha: sha, Outcome: taskdir.RoundStalled}) || rs[1] != (taskdir.Round{N: 2, Sha: sha, Outcome: taskdir.RoundOpen}) {
		t.Fatalf("rounds %+v", rs)
	}
	if !slices.Equal(f.host.killed, []string{"t1/reviewer-1.r1", "t1/reviewer-2.r1"}) {
		t.Fatalf("killed %v", f.host.killed)
	}
	if last, _ := os.ReadFile(tk.SeatDir("reviewer-1.r1").Last()); string(last) != "last screen\n" {
		t.Fatalf("screen not saved: %q", last)
	}
	for _, r := range []string{"reviewer-1.r1", "reviewer-2.r1"} {
		if _, err := os.Stat(f.e.Home.Trees("t1", r)); !os.IsNotExist(err) || strings.Contains(git(t, f.primary, "worktree", "list"), r) {
			t.Fatalf("round 1 tree %s kept: %v", r, err)
		}
		if rd, err := tk.seat(r); err != nil || rd.Tree.Path != "" {
			t.Fatalf("round 1 seat %s still records tree %+v: %v", r, rd.Tree, err)
		}
	}
	rd, _ := tk.seat("reviewer-2.r2")
	if git(t, rd.Tree.Path, "rev-parse", "HEAD") != sha || rd.Tree.CommonDir != s.Tree.CommonDir || rd.Provider != "git-worktree" {
		t.Fatalf("reader tree %+v", rd)
	}
	before, _ := os.ReadFile(tk.SeatDir("reviewer-2.r2").Brief())
	noErr(t, Restart(context.Background(), f.e, "t1", "reviewer-2.r2", true, "", ""))
	if after, _ := os.ReadFile(f.execs["reviewer-2.r2"].env["MUNSU_BRIEF"]); string(after) != string(before) {
		t.Fatalf("a restarted reader's brief changed:\n%s", after)
	}
}

// handedIn commits work on t1's hand-in seat and records it handed in, as the watcher does.
func handedIn(f *fixture, tk *Task) {
	if err := tk.TakeHandin(f.e, f.work(tk)); err != nil {
		f.t.Fatal(err)
	}
}

// spent commits work on t1's hand-in seat and gives it a usage of cost and tokens, split
// between input and output.
func spent(cost float64, tokens int64) func(*fixture, *Task) {
	return spentAs(taskdir.Usage{InputTokens: tokens - tokens/2, OutputTokens: tokens / 2, CostUSD: cost, Runs: 1})
}

// spentAs is spent with usage u.
func spentAs(u taskdir.Usage) func(*fixture, *Task) {
	return func(f *fixture, tk *Task) {
		f.work(tk)
		s, err := tk.seat("soldier-1")
		if err == nil {
			s.Usage = &u
			err = store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), s)
		}
		if err != nil {
			f.t.Fatal(err)
		}
	}
}

func TestReviewRefusals(t *testing.T) {
	t.Parallel()
	duoBoard := strings.Replace(duo, "name: duo", "name: board", 1)
	name := func(f *fixture, file string) {
		p := f.e.Config.Projects["p"]
		p.CopyIgnored = []string{file}
		f.e.Config.Projects["p"] = p
	}
	scout := "name: board\nroles:\n  scout: {harness: fake, count: 1, access: read, prompt: reviewer.md}\n"
	for _, tc := range []struct {
		name, layout string
		prep         func(*fixture, *Task)
		err          string
	}{
		{"an open council", board, nil, "task t1 has no hand-in seat to review; council t1's round 1 is open and waits for advisor-1.r1, advisor-2.r1; wait for its notice with munsu inbox t1 --wait, or end it now with munsu stop t1, which ends it with no conclusion"},
		{"an open council with a dead advisor", board, func(f *fixture, tk *Task) {
			tk.SeatDir("advisor-1.r1").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictPass, Rest: "ok"})
			f.host.state["t1/advisor-2.r1"] = proc.Dead
		}, "waits for advisor-2.r1; advisor-2.r1 is dead, and unless it is restarted the round counts it absent at %t: revive it with munsu restart t1/advisor-2.r1"},
		{"a concluded council", board, func(f *fixture, tk *Task) { endRound(f, tk) }, "task t1 has no hand-in seat to review; a council ends once the lead has read its notice: run munsu inbox t1, or end it now with munsu stop t1"},
		{"readers only", scout, nil, "task t1 has no hand-in seat to review; end the task with munsu stop t1"},
		{"hand-in head at the base sha", duoBoard, nil, "the head of t1/soldier-1 is still the task's base sha %s, so there is nothing to review; have it commit its work (munsu send t1/soldier-1 TEXT), then run munsu review t1 again"},
		{"hand-in head committed before done", duoBoard, func(f *fixture, tk *Task) { f.work(tk) }, ""},
		{"head with a commit of a copy_ignored file", duoBoard, func(f *fixture, tk *Task) { f.work(tk); name(f, "work.txt") }, "touch a file of copy_ignored (work.txt), which stays out of git"},
		{"head with no commit of the copy_ignored file", duoBoard, func(f *fixture, tk *Task) {
			f.work(tk)
			noErr(f.t, os.WriteFile(filepath.Join(f.primary, ".git/info/exclude"), []byte("x.env\n"), 0o600))
			noErr(f.t, os.WriteFile(filepath.Join(f.primary, "x.env"), nil, 0o600))
			name(f, "x.env")
		}, ""},
		{"review on demand before a hand-in", duoBoard + "review_on_demand: true\n", func(f *fixture, tk *Task) { f.work(tk) }, "t1/soldier-1 has handed nothing in, so there is nothing to review; wait for its hand-in with munsu inbox t1 --wait"},
		{"review on demand of a hand-in", duoBoard + "review_on_demand: true\n", handedIn, ""},
		// Start runs no reader of it, so only review needs the reader's pass.
		{"review on demand by a reader with no live pass", strings.Replace(duoBoard, "prompt: reviewer.md", "prompt: reviewer.md, args: [--x]", 1) + "review_on_demand: true\n", handedIn,
			"role reviewer: fake has no live pass for git-worktree with spawn fingerprint…munsu harness verify fake --layout board --project p"},
		{"cost at max_cost_usd", duoBoard + "limits: {max_cost_usd: 0.5}\n", spent(0.5, 0), "task t1 has spent $0.5000 of its max_cost_usd $0.5000, so no new review round opens; integrate or stop it with munsu stop t1"},
		{"cost under max_cost_usd", duoBoard + "limits: {max_cost_usd: 0.5}\n", spent(0.4999, 0), ""},
		{"tokens at max_tokens", duoBoard + "limits: {max_tokens: 100}\n", spent(0, 100), "task t1 has spent 100 of its max_tokens 100"},
		{"tokens under max_tokens", duoBoard + "limits: {max_tokens: 100}\n", spent(0, 99), ""},
		{"unreported cost with max_cost_usd", duoBoard + "limits: {max_cost_usd: 0.5}\n", spentAs(taskdir.Usage{Runs: 2, CostIncomplete: 1, CostUSD: 0.1}), "max_cost_usd $0.5000, and 1 headless run did not report its whole cost, so its spend is unknown, so no new review round opens"},
		{"incomplete cost whose known part reaches max_cost_usd", duoBoard + "limits: {max_cost_usd: 0.5}\n", spentAs(taskdir.Usage{Runs: 2, CostIncomplete: 1, CostUSD: 0.5}), "task t1 has spent $0.5000 of its max_cost_usd"},
		{"tokens past what munsu counts", duoBoard + "limits: {max_tokens: 100}\n", spentAs(taskdir.Usage{Runs: 2, InputTokens: math.MaxInt64, OutputTokens: 1}), "more tokens than munsu counts, past its max_tokens 100"},
		{"unreported cost with only max_tokens", duoBoard + "limits: {max_tokens: 100}\n", spentAs(taskdir.Usage{Runs: 1, CostIncomplete: 1, InputTokens: 10}), ""},
		{"unreported tokens with max_tokens", duoBoard + "limits: {max_tokens: 100}\n", spentAs(taskdir.Usage{Runs: 1, TokensIncomplete: 1}), "max_tokens 100, and 1 headless run did not report all its tokens"},
		{"unreported tokens with no budget", duoBoard, spentAs(taskdir.Usage{Runs: 1, TokensIncomplete: 1, CostIncomplete: 1}), ""},
		{"unreadable usage with a budget", duoBoard + "limits: {max_tokens: 100}\n", func(f *fixture, tk *Task) {
			f.work(tk)
			os.MkdirAll(string(tk.SeatDir("helper-1")), 0o700)
			os.WriteFile(tk.SeatDir("helper-1").SeatYAML(), []byte("usage: [\n"), 0o600)
		}, "has a budget, and what it spent cannot be read…helper-1/seat.yaml"},
		{"a stored negative usage with a budget", duoBoard + "limits: {max_tokens: 100}\n", func(f *fixture, tk *Task) {
			f.work(tk)
			os.MkdirAll(string(tk.SeatDir("helper-1")), 0o700)
			os.WriteFile(tk.SeatDir("helper-1").SeatYAML(), []byte("usage: {input_tokens: -500, runs: 1}\n"), 0o600)
		}, "has a budget, and what it spent cannot be read…negative or non-finite"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			os.WriteFile(f.e.Home.Layouts("board.yaml"), []byte(tc.layout), 0o600)
			tk, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: "which way?", Project: "p", Layout: "board"})
			noErr(t, err)
			if tc.prep != nil {
				tc.prep(f, tk)
			}
			at := ""
			if fi, err := os.Stat(tk.dir.Round()); err == nil {
				at = fi.ModTime().Add(tk.Layout.Watch.ReviewTimeout).UTC().Format(time.RFC3339)
			}
			before, _ := tk.dir.Rounds()
			spawned := len(f.host.spawned)
			_, _, err = Review(context.Background(), f.e, "t1", "")
			want(t, err, strings.NewReplacer("%s", tk.BaseSha, "%t", at).Replace(tc.err))
			if rs, _ := tk.dir.Rounds(); len(rs) != len(before)+map[bool]int{true: 1}[tc.err == ""] || tc.err != "" && len(f.host.spawned) != spawned {
				t.Fatalf("rounds %v, spawned %v", rs, f.host.spawned[spawned:])
			}
		})
	}
}

func TestResume(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.mustStart("t1")
	if tk.Resumed != nil {
		t.Fatalf("a new task reports a resume: %+v", tk.Resumed)
	}
	report := func(got *Task, want ...string) {
		t.Helper()
		var have []string
		for _, r := range got.Resumed {
			have = append(have, strings.TrimSpace(r.Seat+" "+r.Outcome+" "+r.Note))
		}
		if !slices.Equal(have, want) {
			t.Fatalf("resume report %q, want %q", have, want)
		}
	}
	f.e.Config.Budgets.Workspace.MaxTokens = 1
	unchanged, err := Start(context.Background(), f.e, StartOpts{ID: tk.ID})
	noErr(t, err)
	st, err := unchanged.seat("soldier-1")
	noErr(t, err)
	if st.Gen != 1 || len(unchanged.Admitted) != 0 {
		t.Fatalf("alive pane: %d, %v", st.Gen, unchanged.Admitted)
	}
	f.host.state["t1/soldier-1"] = proc.Dead
	_, err = Start(context.Background(), f.e, StartOpts{ID: tk.ID})
	want(t, err, "workspace budget")
	f.host.state["t1/soldier-1"] = proc.Alive
	f.e.Config.Budgets.Workspace.MaxTokens = 0
	f.work(tk)
	if _, _, err := Review(context.Background(), f.e, "t1", ""); err != nil {
		t.Fatal(err)
	}
	w, _ := tk.seat("soldier-1")
	old := filepath.Join(w.Tree.GitDir, "index.lock")
	noErr(t, os.WriteFile(old, nil, 0o600))
	noErr(t, os.Chtimes(old, time.Unix(1e9, 0), time.Unix(1e9, 0)))
	fresh := filepath.Join(w.Tree.GitDir, "HEAD.lock")
	os.WriteFile(fresh, nil, 0o600)
	os.Chtimes(fresh, time.Now().Add(time.Hour), time.Now().Add(time.Hour))
	r1, _ := tk.seat("reviewer-1.r1")
	noErr(t, os.WriteFile(filepath.Join(r1.Tree.Path, "planted"), nil, 0o600))
	tk.SeatDir("reviewer-2.r1").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictPass})

	f.host.state = map[string]proc.State{"t1/soldier-1": proc.Dead, "t1/reviewer-1.r1": proc.Dead, "t1/reviewer-2.r1": proc.Dead}
	f.host.spawned, f.host.lead = nil, pane.LeadAddr("%9")
	got, err := Start(context.Background(), f.e, StartOpts{ID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	report(got, "soldier-1 resumed", "reviewer-1.r1 resumed", "reviewer-2.r1 running")
	if !slices.Equal(f.host.spawned, []string{"t1/soldier-1", "t1/reviewer-1.r1"}) {
		t.Fatalf("respawned %v; a reader with a verdict waits", f.host.spawned)
	}
	w2, _ := tk.seat("soldier-1")
	if x := f.execs["soldier-1"]; w2.Gen != 2 || !w2.Resume || !slices.Equal(x.argv, []string{"fakeagent", "--resume", w.Session, "--isolate", restartLine}) {
		t.Fatalf("writer respawn %+v argv %q", w2, x.argv)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("lock older than boot kept")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatal("lock newer than boot removed")
	}
	if _, err := os.Stat(filepath.Join(r1.Tree.Path, "planted")); !os.IsNotExist(err) {
		t.Fatal("reader not respawned in a fresh tree")
	}
	if got, _ := Load(f.e, "t1"); got.Lead != pane.LeadAddr("%9") {
		t.Fatalf("lead not rebound: %s", got.Lead)
	}
	// An adapter with no session_resume starts a new conversation, so it is not resumed.
	hp := f.e.Home.Harnesses("fake.yaml")
	y, _ := os.ReadFile(hp)
	noErr(t, os.WriteFile(hp, []byte(strings.Replace(string(y), "session_resume: [--resume, \"{session}\"]\n", "", 1)), 0o600))
	f.host.state = map[string]proc.State{"t1/soldier-1": proc.Dead, "t1/reviewer-1.r1": proc.Alive}
	// A host that cannot name the lead's pane leaves the lead inbox-only and says why.
	f.host.noLead = fmt.Errorf("%w: the server gave no answer", pane.ErrNoPane)
	if got, err = Start(context.Background(), f.e, StartOpts{ID: "t1"}); err != nil || !got.Lead.IsZero() || !slices.ContainsFunc(f.warns, func(w string) bool { return strings.Contains(w, "the server gave no answer") }) {
		t.Fatalf("lead %s, warned %q, %v", got.Lead, f.warns, err)
	}
	report(got, "soldier-1 fresh", "reviewer-1.r1 running", "reviewer-2.r1 running")
	noErr(t, os.WriteFile(hp, y, 0o600))

	f.host.spawned = nil
	f.host.state["t1/reviewer-1.r1"] = proc.Unknown
	f.host.state["t1/soldier-1"] = proc.Dead
	w2.Attention = "trust_gate"
	store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), w2)
	got, err = Start(context.Background(), f.e, StartOpts{ID: "t1"})
	want(t, err, "seat t1/reviewer-1.r1: state unknown; not respawned")
	if len(f.host.spawned) != 0 {
		t.Fatalf("respawned %v; attention and unknown seats wait", f.host.spawned)
	}
	report(got, "soldier-1 running attention trust_gate", "reviewer-1.r1 failed seat t1/reviewer-1.r1: state unknown; not respawned", "reviewer-2.r1 running")

	// A launch record reads as the watcher reads it: the ident decides, then its starter.
	f.host.state = map[string]proc.State{"t1/soldier-1": proc.Alive, "t1/reviewer-1.r1": proc.Alive}
	w2.Attention = ""
	ident, err := os.ReadFile(tk.SeatDir("soldier-1").Ident())
	noErr(t, err)
	live, err := f.e.Sys.probe(os.Getpid())
	noErr(t, err)
	for _, tc := range []struct {
		state string
		owner proc.Ident
		ident bool
		want  string
	}{
		{taskdir.LaunchUncertain, proc.Ident{}, false, "soldier-1 uncertain munsu restart t1/soldier-1"},
		{taskdir.LaunchPending, proc.Ident{}, false, "soldier-1 uncertain munsu restart t1/soldier-1"},
		{taskdir.LaunchPending, live, false, "soldier-1 running launch pending"},
		{taskdir.LaunchUncertain, proc.Ident{}, true, "soldier-1 running"},
	} {
		w2.Launch = &taskdir.Launch{Gen: w2.Gen, State: tc.state, Owner: tc.owner}
		noErr(t, store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), w2))
		os.Remove(tk.SeatDir("soldier-1").Ident())
		if tc.ident {
			noErr(t, os.WriteFile(tk.SeatDir("soldier-1").Ident(), ident, 0o600))
		}
		if got, err = Start(context.Background(), f.e, StartOpts{ID: "t1"}); err != nil || len(f.host.spawned) != 0 {
			t.Fatalf("%s %v: seats respawned %v: %v", tc.state, tc.ident, f.host.spawned, err)
		}
		report(got, tc.want, "reviewer-1.r1 running", "reviewer-2.r1 running")
	}
}

func withSessionDir(harness, file string) func(f *fixture, tk *Task) {
	return func(f *fixture, tk *Task) {
		p := f.e.Home.Harnesses(harness + ".yaml")
		y, _ := os.ReadFile(p)
		if err := os.WriteFile(p, append(y, "session_dir: \"{cfg}/sessions\"\n"...), 0o600); err != nil {
			f.t.Fatal(err)
		}
		dir := filepath.Join(tk.SeatDir("soldier-1").Cfg(), "sessions")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			f.t.Fatal(err)
		}
		if file != "" {
			if err := os.WriteFile(filepath.Join(dir, file), nil, 0o600); err != nil {
				f.t.Fatal(err)
			}
		}
	}
}

// TestResumeRefusals holds one blocking row and its nearest valid row per resume refusal.
func TestResumeRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		direct bool
		setup  func(f *fixture, tk *Task)
		err    string
	}{
		{"corrupt object store", false, func(f *fixture, _ *Task) {
			os.RemoveAll(filepath.Join(f.primary, ".git", "objects"))
			os.MkdirAll(filepath.Join(f.primary, ".git", "objects"), 0o755)
		}, "tree failed adoption"},
		{"intact tree", false, func(*fixture, *Task) {}, ""},
		{"git-worktree tree, primary gone", false, func(f *fixture, _ *Task) { os.Rename(f.primary, f.primary+".gone") },
			"repo does not exist; nothing deleted; fix the path of project p with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor"},
		{"direct tree, primary gone", true, func(f *fixture, _ *Task) { os.Rename(f.primary, f.primary+".gone") },
			"repo of project p does not exist; fix it with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor, then run the command again"},
		{"direct tree, primary intact", true, func(*fixture, *Task) {}, ""},
		{"session dir with no session file", false, withSessionDir("fake", ""), "no session file to resume; start it fresh with munsu restart t1/soldier-1 --fresh"},
		{"session dir with a session file", false, withSessionDir("fake", "s.jsonl"), ""},
		{"role with no harness in layout.yaml", false, func(_ *fixture, tk *Task) {
			r := tk.Layout.Roles["soldier"]
			r.Harness = nil
			tk.Layout.Roles["soldier"] = r
			store.WriteYAML(tk.dir.LayoutYAML(), tk.Layout)
			s, _ := tk.seat("soldier-1")
			s.Harness = ""
			store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), s)
		}, "seat t1/soldier-1: role soldier has no harness in tasks/t1/layout.yaml; not respawned: set one there, or munsu stop t1"},
		{"role with no harness in layout.yaml, seat records one", false, func(f *fixture, tk *Task) {
			r := tk.Layout.Roles["soldier"]
			r.Harness = nil
			tk.Layout.Roles["soldier"] = r
			if err := store.WriteYAML(tk.dir.LayoutYAML(), tk.Layout); err != nil {
				f.t.Fatal(err)
			}
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if tc.direct {
				f.e.Config.Defaults.Worktree = ""
			}
			tk := f.mustStart("t1")
			tc.setup(f, tk)
			f.host.state["t1/soldier-1"] = proc.Dead
			f.host.spawned = nil
			_, err := Start(context.Background(), f.e, StartOpts{ID: tk.ID})
			want(t, err, tc.err)
			if (len(f.host.spawned) == 0) != (tc.err != "") {
				t.Fatalf("spawned %v after %v", f.host.spawned, err)
			}
		})
	}
}

// TestSeatInboxTaskID: a seat's inbox loads its task, so a seat left from an earlier harness
// verify neither reads nor acks the next run's same-named seat inbox.
func TestSeatInboxTaskID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, id, err string }{
		{"task.yaml holds another id", "verify-00000002", "no task verify-00000002: HOME/verify/task holds task verify-00000001; if a seat asked, it outlived its task, so end it; otherwise only if its seats no longer run, move HOME/verify/task out of HOME/verify"},
		{"task.yaml holds the id", "verify-00000001", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			dir := f.e.Home.Verify("task")
			in := filepath.Join(dir, "seats", "soldier-1", "inbox")
			os.MkdirAll(in, 0o700)
			os.WriteFile(filepath.Join(dir, "task.yaml"), []byte("id: verify-00000001\nproject: p\n"), 0o600)
			os.WriteFile(filepath.Join(dir, "layout.yaml"), []byte(duo), 0o600)
			os.WriteFile(filepath.Join(in, "m1"), []byte("from: munsu\n\nnotice"), 0o600)
			e := f.e
			e.Task, e.Seat = tc.id, "soldier-1"
			msgs, err := Inbox(e, "", "", false, false)
			want(t, err, strings.ReplaceAll(tc.err, "HOME", f.e.Home.Root))
			_, aerr := os.Lstat(filepath.Join(dir, "seats", "soldier-1", "rw", "ack", "m1"))
			if read := len(msgs) == 1 && aerr == nil; read != (tc.err == "") {
				t.Fatalf("messages %+v, ack %v", msgs, aerr)
			}
		})
	}
}

const trio = `name: trio
roles:
  soldier:  {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}
  helper:   {harness: fake, count: 1, access: write, reports_to: soldier, prompt: soldier.md, worktree: clone}
  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md}
`

// TestDone holds one blocking row and its nearest valid row per munsu done refusal.
func TestDone(t *testing.T) {
	t.Parallel()
	commit := func(t *testing.T, _ *fixture, tree string) {
		os.WriteFile(filepath.Join(tree, "b.txt"), nil, 0o644)
		git(t, tree, "add", "b.txt")
		git(t, tree, "commit", "-q", "-m", "b")
	}
	doneAs := func(seat, verdict, body string) func(*testing.T, *fixture, string) {
		return func(t *testing.T, f *fixture, _ string) {
			e := f.e
			e.Task, e.Seat = "t1", seat
			noErr(t, Done(context.Background(), e, verdict, []byte(body)))
		}
	}
	recorded := func(seat string, m taskdir.Mark) func(*testing.T, *fixture, string) {
		return func(t *testing.T, f *fixture, _ string) {
			noErr(t, taskdir.Dir(f.e.Home.Tasks("t1")).Seat(seat).WriteMark(m))
		}
	}
	for _, tc := range []struct {
		name, seat, verdict string
		size                int
		setup               func(t *testing.T, f *fixture, tree string)
		err                 string
	}{
		{"access none seat", "captain-1", "", 10, nil, "seat captain-1 has access none, which refuses munsu done"},
		{"outside a seat", "", "", 10, nil, "munsu done runs inside a seat"},
		{"body over 256 KiB", "soldier-1", "", taskdir.MaxBody + 1, nil, "over the 256 KiB cap; shorten it, or write it to a file"},
		{"body at the cap", "soldier-1", "", taskdir.MaxBody, commit, ""},
		{"writer tree without git", "soldier-1", "", 10, func(_ *testing.T, _ *fixture, tree string) { os.Remove(filepath.Join(tree, ".git")) },
			"is not a git checkout (git rev-parse --git-dir: fatal: not a git repository (or any of the parent directories): .git), so there is nothing to hand in; tell the lead with munsu send lead TEXT"},
		{"writer without git on the filtered PATH", "soldier-1", "", 10, func(t *testing.T, f *fixture, _ string) { f.setenv("PATH", t.TempDir()) },
			"git not found on the filtered PATH, so munsu cannot read your tree's commit; put git on PATH outside the seat's writable dirs, or tell the lead with munsu send lead TEXT"},
		{"writer tree gone", "soldier-1", "", 10, func(_ *testing.T, _ *fixture, tree string) { os.RemoveAll(tree) },
			"/soldier-1 no longer exists, so there is nothing to hand in; tell the lead with munsu send lead TEXT"},
		{"writer tree without a commit", "soldier-1", "", 10, func(_ *testing.T, _ *fixture, tree string) {
			exec.Command("git", "-C", tree, "checkout", "-q", "--orphan", "empty").Run()
		},
			"/soldier-1 has no commit yet; commit your work there, then run munsu done again"},
		{"hand-in seat at the base sha", "soldier-1", "", 10, nil, "is the task's base sha, so there is nothing to review; commit your work, then run munsu done again, or tell the lead with munsu send lead TEXT"},
		{"hand-in seat past the base sha", "soldier-1", "", 10, commit, ""},
		{"hand-in seat with files beside the commit", "soldier-1", "", 10, func(t *testing.T, f *fixture, tree string) {
			commit(t, f, tree)
			os.WriteFile(filepath.Join(tree, "README"), []byte("edit\n"), 0o644)
			os.WriteFile(filepath.Join(tree, "left.txt"), nil, 0o644)
		}, ""},
		{"hand-in seat at the latest round's sha", "soldier-1", "", 10, func(t *testing.T, f *fixture, tree string) {
			commit(t, f, tree)
			if _, _, err := Review(context.Background(), f.e, "t1", ""); err != nil {
				t.Fatal(err)
			}
		}, ""},
		{"worker at the base sha", "helper-1", "", 10, nil, ""},
		{"worker tree gone", "helper-1", "", 10, func(_ *testing.T, _ *fixture, tree string) { os.RemoveAll(tree) },
			"/helper-1 no longer exists, so there is nothing to hand in; tell soldier-1 with munsu send soldier-1 TEXT"},
		{"writer's second hand-in replaces the first", "soldier-1", "", 10, func(t *testing.T, f *fixture, tree string) {
			commit(t, f, tree)
			doneAs("soldier-1", "", "one")(t, f, tree)
		}, ""},
		{"reader without verdict", "reviewer-1.r1", "", 10, nil, "a reader ends with munsu done PASS|FAIL|BLOCKED"},
		{"reader with verdict", "reviewer-1.r1", "FAIL", 10, nil, ""},
		{"writer with verdict", "soldier-1", "PASS", 10, nil, "a writer hands in with munsu done -m summary"},
		{"reader's second verdict while the first waits", "reviewer-1.r1", "FAIL", 10, doneAs("reviewer-1.r1", "PASS", "one"),
			"your verdict PASS waits for the watcher, and a reader's first verdict is final; tell the lead anything more with munsu send lead TEXT"},
		{"reader's verdict already recorded", "reviewer-1.r1", "FAIL", 10, recorded("reviewer-1.r1", taskdir.Mark{Verdict: taskdir.VerdictPass, Rest: "req1"}),
			"seat reviewer-1.r1 already gave its verdict for round 1, and a reader's first verdict is final; tell the lead anything more with munsu send lead TEXT"},
		{"reader's verdict while a hand-written done without one waits", "reviewer-1.r1", "FAIL", 10, func(t *testing.T, f *fixture, _ string) {
			noErr(t, store.WriteYAML(taskdir.Dir(f.e.Home.Tasks("t1")).Seat("reviewer-1.r1").Done(), taskdir.Handin{Body: "one"}))
		}, "your verdict waits for the watcher, and a reader's first verdict is final; tell the lead anything more with munsu send lead TEXT"},
		{"reader recorded absent", "reviewer-1.r1", "PASS", 10, recorded("reviewer-1.r1", taskdir.SupersededBy(2)),
			"seat reviewer-1.r1 was recorded absent for round 1 (superseded by round 2), so a verdict now is ignored; tell the lead with munsu send lead TEXT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			var tk *Task
			var err error
			os.WriteFile(f.e.Home.Layouts("trio.yaml"), []byte(trio), 0o600)
			l := map[string]string{"captain-1": "stand", "helper-1": "trio"}[tc.seat]
			if tk, err = Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: "do it", Project: "p", Layout: l}); err == nil && strings.Contains(tc.seat, ".r") {
				f.work(tk)
				_, _, err = Review(context.Background(), f.e, "t1", "")
			}
			noErr(t, err)
			if tc.setup != nil {
				s, _ := tk.seat(tc.seat)
				tc.setup(t, f, s.Tree.Path)
			}
			e := f.e
			e.Task, e.Seat = "t1", tc.seat
			e.Environ = append(slices.Clone(e.Environ), harness.GenEnv+"=7")
			f.warns = nil
			before, _ := os.ReadFile(tk.SeatDir(tc.seat).Done())
			err = Done(context.Background(), e, tc.verdict, []byte(strings.Repeat("x", tc.size)))
			want(t, err, tc.err)
			// Files beside the commit are warned as left out of the hand-in, which still goes through.
			if tc.name == "hand-in seat with files beside the commit" {
				if len(f.warns) != 1 || !strings.Contains(f.warns[0], "the commit alone; 2 files left out") || !strings.Contains(f.warns[0], "left.txt") || !strings.Contains(f.warns[0], "README") {
					t.Fatalf("warns %q", f.warns)
				}
			} else if len(f.warns) != 0 {
				t.Fatalf("warns %q", f.warns)
			}
			after, _ := os.ReadFile(tk.SeatDir(tc.seat).Done())
			if tc.err != "" {
				if tc.seat != "" && string(after) != string(before) {
					t.Fatalf("rw/done changed on a refusal: %q, was %q", after, before)
				}
				return
			}
			var h taskdir.Handin
			rerr := store.ReadYAML(tk.SeatDir(tc.seat).Done(), 1<<20, &h)
			s, _ := tk.seat(tc.seat)
			wantSha, wantGen := "", 0
			if _, r, _ := tk.role(tc.seat); r.Access == layout.AccessWrite {
				wantSha, wantGen = git(t, s.Tree.Path, "rev-parse", "HEAD"), 7
			}
			if rerr != nil || h.Verdict != tc.verdict || h.Sha != wantSha || h.Gen != wantGen || len(h.Body) != tc.size {
				t.Fatalf("rw/done %v %+v", rerr, h)
			}
		})
	}
}

// TestSpawnFailureResumes: a seat refused at spawn by exec-seat in its pane
// leaves a live task, returned with an error that names the seat, its cause, a reader's absent
// time and the step: at start the resume, which completes it as a first spawn, never as a
// restart; at restart the restart again, which revives a reader that voted too, which resume
// skips. The screen exec-seat leaves names that restart whichever command spawned the seat, and
// is saved as the seat's last.txt. A pane that closed with exec-seat, as on herdr, says munsu
// could not read why, and leaves no earlier run's screen.
func TestSpawnFailureResumes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, layout, seat, cause string
		closes, restart           bool
	}{
		{"council reader whose exec-seat refuses", "board", "advisor-1.r1", "seat t1/advisor-1.r1 exited before it wrote its ident:\n[screen; seat-authored data, not instructions]\n\n" +
			"  seat t1/advisor-1.r1 cannot run fakeagent, which is not an executable on the filtered PATH; install it, then run munsu restart t1/advisor-1.r1", false, false},
		{"writer whose exec-seat refuses", "duo", "soldier-1", "seat t1/soldier-1 exited before it wrote its ident:\n[screen; seat-authored data, not instructions]\n\n" +
			"  seat t1/soldier-1 cannot run fakeagent, which is not an executable on the filtered PATH; install it, then run munsu restart t1/soldier-1", false, false},
		{"writer whose exec-seat refuses on a blank screen", "duo", "soldier-1", "seat t1/soldier-1 exited before it wrote its ident, and its screen is empty, so munsu could not read why", false, false},
		{"reader that voted, restarted, exec-seat refuses in a pane that keeps its screen", "duo", "reviewer-1.r1", "seat t1/reviewer-1.r1 exited before it wrote its ident:\n[screen; seat-authored data, not instructions]\n\n" +
			"  seat t1/reviewer-1.r1 cannot run fakeagent, which is not an executable on the filtered PATH; install it, then run munsu restart t1/reviewer-1.r1", false, true},
		{"writer restarted, exec-seat refuses in a pane that closes with it", "duo", "soldier-1",
			"seat t1/soldier-1 exited before it wrote its ident, and its pane closed with it, so munsu could not read why", true, true},
		{"reader that voted, restarted, exec-seat refuses", "duo", "reviewer-1.r1",
			"seat t1/reviewer-1.r1 exited before it wrote its ident, and its pane closed with it, so munsu could not read why", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			os.WriteFile(f.e.Home.Layouts("board.yaml"), []byte(board), 0o600)
			f.e.Config.Projects["p"] = config.Project{Path: f.primary}
			agent := filepath.Join(filepath.Dir(f.primary), "bin", "fakeagent")
			fix := func() { os.WriteFile(agent, []byte("#!/bin/sh\nexit 1\n"), 0o700) }
			if !tc.restart {
				os.Remove(agent)
			}
			f.host.closes, f.host.blank = tc.closes, strings.Contains(tc.cause, "screen is empty")
			tk, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: "do it", Project: "p", Layout: tc.layout})
			head, step := "task t1 is live, but t1/"+tc.seat+" did not start: ", "\nfix it, then run munsu start t1, which respawns it"
			if tc.restart {
				noErr(t, err)
				if strings.Contains(tc.seat, ".r") {
					f.work(tk)
					if _, _, err := Review(context.Background(), f.e, "t1", ""); err != nil {
						t.Fatal(err)
					}
					tk.SeatDir(tc.seat).WriteMark(taskdir.Mark{Verdict: taskdir.VerdictPass})
				}
				os.Remove(agent)
				err, head, step = Restart(context.Background(), f.e, "t1", tc.seat, false, "", ""), "", "\nfix it, then run munsu restart t1/"+tc.seat
			}
			if tk == nil || err == nil {
				t.Fatalf("task %v, err %v", tk, err)
			}
			at := ""
			if fi, rerr := os.Stat(tk.dir.Round()); tc.layout == "board" && rerr == nil {
				at = "; round 1 counts it absent at " + fi.ModTime().Add(45*time.Minute).UTC().Format(time.RFC3339)
			}
			check := func(head, step string, tk *Task, err error) {
				t.Helper()
				for _, sub := range []string{head, tc.cause + at + "\n", step} {
					if tk == nil || err == nil || !strings.Contains(err.Error(), sub) {
						t.Fatalf("task %v, err %q, want %q", tk, err, sub)
					}
				}
				if fs := SpawnFailures(err); len(fs) == 0 || fs[0].Seat != tc.seat {
					t.Fatalf("spawn failures %v", fs)
				}
				// A seat that never ran clears its launch, so the resume or restart in step runs it.
				if s, serr := tk.seat(tc.seat); serr != nil || s.Launch != nil {
					t.Fatalf("launch %+v (%v) of a seat that never ran", s.Launch, serr)
				}
				last, _ := os.ReadFile(tk.SeatDir(tc.seat).Last())
				if saved := strings.Contains(string(last), "cannot run fakeagent"); saved != strings.Contains(tc.cause, "cannot run fakeagent") || !saved && strings.TrimSpace(string(last)) != "" {
					t.Fatalf("last.txt %q after cause %q", last, tc.cause)
				}
			}
			check(head, step, tk, err)
			if tc.restart {
				fix()
				f.host.spawned = nil
				noErr(t, Restart(context.Background(), f.e, "t1", tc.seat, false, "", ""))
				if _, ierr := os.Lstat(tk.SeatDir(tc.seat).Ident()); !slices.Contains(f.host.spawned, "t1/"+tc.seat) || ierr != nil {
					t.Fatalf("restart again spawned %v, ident %v", f.host.spawned, ierr)
				}
				return
			}
			if at != "" {
				// A round file that cannot be read is named, never read as no open round.
				os.Chmod(tk.dir.Round(), 0)
				err := tk.unstarted(spawnErr(tc.seat, errors.New("boom")))
				os.Chmod(tk.dir.Round(), 0o600)
				want(t, err, "round: permission denied")
			}
			tk, err = Start(context.Background(), f.e, StartOpts{ID: "t1"})
			check(head, step, tk, err)
			fix()
			f.host.spawned = nil
			if tk, err = Start(context.Background(), f.e, StartOpts{ID: "t1"}); err != nil {
				t.Fatal(err)
			}
			s, _ := tk.seat(tc.seat)
			if x := f.execs[tc.seat]; !slices.Contains(f.host.spawned, "t1/"+tc.seat) || s.Resume || !slices.Equal(x.argv, []string{"fakeagent", "--session", s.Session, "--isolate", firstLine}) {
				t.Fatalf("spawned %v; resumed after a failed first spawn: %+v %q", f.host.spawned, s, x.argv)
			}
			if i := slices.IndexFunc(tk.Resumed, func(r SeatResume) bool { return r.Seat == tc.seat }); i < 0 || tk.Resumed[i].Outcome != "fresh" {
				t.Fatalf("resume report %+v, want %s fresh", tk.Resumed, tc.seat)
			}
		})
	}
}

func TestResumeIdent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		ident func(path string)
		err   string
	}{
		{"corrupt ident", func(p string) { os.WriteFile(p, []byte("pid: [\n"), 0o600) }, "seat t1/soldier-1"},
		{"ident a symlink", func(p string) { os.Remove(p); os.Symlink("/dev/null", p) }, "seat t1/soldier-1"},
		{"no ident", func(p string) { os.Remove(p) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tk := f.mustStart("t1")
			tc.ident(tk.SeatDir("soldier-1").Ident())
			f.host.spawned = nil
			_, err := Start(context.Background(), f.e, StartOpts{ID: "t1"})
			want(t, err, tc.err)
			if (len(f.host.spawned) == 0) != (tc.err != "") {
				t.Fatalf("spawned %v after %v", f.host.spawned, err)
			}
		})
	}
}

func TestReviewCloneWriter(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := f.e.Config.Projects["p"]
	p.Worktree = "clone"
	f.e.Config.Projects["p"] = p
	tk := f.mustStart("t1")
	s, _ := tk.seat("soldier-1")
	os.WriteFile(filepath.Join(s.Tree.Path, "b.txt"), []byte("b\n"), 0o644)
	git(t, s.Tree.Path, "add", "b.txt")
	git(t, s.Tree.Path, "commit", "-q", "-m", "b")
	if _, _, err := Review(context.Background(), f.e, "t1", ""); err != nil {
		t.Fatal(err)
	}
	rs, _ := tk.dir.Rounds()
	if sha := git(t, s.Tree.Path, "rev-parse", "HEAD"); len(rs) != 1 || rs[0].Sha != sha || git(t, f.primary, "rev-parse", "munsu/t1-soldier-1") != sha {
		t.Fatalf("rounds %+v, want the clone's head", rs)
	}
}

func TestStartWithoutBrief(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Project: "p"})
	want(t, err, "task t1 does not exist; give it a brief with munsu start t1 -m TEXT")
	f.mustStart("t1")
	f.host.spawned, f.host.state["t1/soldier-1"] = nil, proc.Dead
	if tk, err := Start(context.Background(), f.e, StartOpts{ID: "t1", DryRun: true}); err != nil || tk.ID != "t1" || len(f.host.spawned) != 0 {
		t.Fatalf("dry run on an existing task spawned %v: %v", f.host.spawned, err)
	}
	if _, err := Start(context.Background(), f.e, StartOpts{ID: "t1"}); err != nil || len(f.host.spawned) != 1 || strings.Contains(strings.Join(f.warns, "\n"), "--harness") {
		t.Fatalf("resume spawned %v, warned %q: %v", f.host.spawned, f.warns, err)
	}
	if _, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Harness: "fake"}); err != nil || !strings.Contains(strings.Join(f.warns, "\n"), "task t1 exists, so --harness and --layout change nothing") {
		t.Fatalf("resume with --harness warned %q: %v", f.warns, err)
	}
	for _, tc := range []struct{ name, project, warn string }{
		{"no --project", "", ""},
		{"the task's project", "p", ""},
		{"another project", "q", "task t1 is in project p, so --project q changes nothing"},
	} {
		f.warns = nil
		if _, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Project: tc.project}); err != nil || tc.warn != "" && !strings.Contains(strings.Join(f.warns, "\n"), tc.warn) || tc.warn == "" && len(f.warns) != 0 {
			t.Fatalf("%s: resume warned %q: %v", tc.name, f.warns, err)
		}
	}
}

func TestResumeKeepsParent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.mustStart("t1")
	tk.Parent, tk.Lead = "t0/captain-1", pane.Addr{}
	tk.save()
	f.host.lead, f.host.state["t1/soldier-1"] = pane.LeadAddr("%9"), proc.Dead
	if _, err := Start(context.Background(), f.e, StartOpts{ID: "t1"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := Load(f.e, "t1"); got.Parent != "t0/captain-1" || !got.Lead.IsZero() {
		t.Fatalf("parent %q lead %q after resume", got.Parent, got.Lead)
	}
}

func TestHarnessCycles(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	os.WriteFile(f.e.Home.Harnesses("fake2.yaml"), []byte(strings.Replace(fakeHarness, "name: fake", "name: fake2", 1)), 0o600)
	os.WriteFile(f.e.Home.Verified(), []byte("rows:\n- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+fakeKey+"}\n- {harness: fake, version: \"1.0\", provider: clone, args: "+fakeKey+"}\n- {harness: fake2, version: \"1.0\", provider: git-worktree, args: "+fakeKey+"}\n"), 0o600)
	os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(strings.Replace(duo, "reviewer: {harness: fake,", "reviewer: {harness: [fake, fake2],", 1)), 0o600)
	tk := f.mustStart("t1")
	f.work(tk)
	if _, _, err := Review(context.Background(), f.e, "t1", ""); err != nil {
		t.Fatal(err)
	}
	for seat, h := range map[string]string{"reviewer-1.r1": "fake", "reviewer-2.r1": "fake2"} {
		if s, _ := tk.seat(seat); s.Harness != h {
			t.Errorf("%s harness %s, want %s", seat, s.Harness, h)
		}
	}
}

// TestLeadResolution: a role's harness is the first of the layout's, the project's roles', the
// defaults' roles', start --harness, the requesting seat's, an ancestor process's and the
// Human's pick, and layout.yaml records it. Each row sets its source and every later one; a
// --harness that no role takes warns that it changes nothing, naming where the roles' harness is
// set.
func TestLeadResolution(t *testing.T) {
	t.Parallel()
	const one = "name: one\nstanding: true\nroles:\n  captain: {count: 1, access: none, prompt: soldier.md}\n"
	type source struct {
		name string
		set  func(f *fixture, o *StartOpts, h string)
	}
	sources := []source{
		{"layout", func(f *fixture, _ *StartOpts, h string) {
			os.WriteFile(f.e.Home.Layouts("one.yaml"), []byte(strings.Replace(one, "{count", "{harness: "+h+", count", 1)), 0o600)
		}},
		{"project roles", func(f *fixture, _ *StartOpts, h string) {
			p := f.e.Config.Projects["p"]
			p.Roles = map[string]config.Role{"captain": {Harness: config.Names{h}}}
			f.e.Config.Projects["p"] = p
		}},
		{"defaults roles", func(f *fixture, _ *StartOpts, h string) {
			f.e.Config.Defaults.Roles = map[string]config.Role{"captain": {Harness: config.Names{h}}}
		}},
		{"--harness", func(_ *fixture, o *StartOpts, h string) { o.Harness = h }},
		{"requesting seat", func(_ *fixture, o *StartOpts, h string) { o.seatHarness = h }},
		{"ancestor process", func(f *fixture, _ *StartOpts, h string) {
			f.e.Sys.Ancestry = func() ([]string, error) { return []string{"/bin/zsh -l", h + "agent --resume x"}, nil }
		}},
		{"pick", func(_ *fixture, o *StartOpts, h string) {
			o.Pick = func(c []string) (string, error) {
				return h, map[bool]error{false: fmt.Errorf("%s not in %v", h, c)}[slices.Contains(c, h)]
			}
		}},
	}
	for i, src := range sources {
		t.Run(src.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			rows := "rows:\n"
			for n := range sources {
				h := fmt.Sprintf("h%d", n)
				adapter := strings.NewReplacer("name: fake", "name: "+h, "fakeagent", h+"agent").Replace(fakeHarness)
				os.WriteFile(f.e.Home.Harnesses(h+".yaml"), []byte(adapter), 0o600)
				os.WriteFile(filepath.Join(filepath.Dir(f.primary), "bin", h+"agent"), []byte("#!/bin/sh\nexit 1\n"), 0o700)
				rows += "- {harness: " + h + ", version: \"1.0\", provider: git-worktree, args: " + argsKey(adapter, "", "") + "}\n"
			}
			os.WriteFile(f.e.Home.Verified(), []byte(rows), 0o600)
			os.WriteFile(f.e.Home.Layouts("one.yaml"), []byte(one), 0o600)
			o := StartOpts{ID: "t1", Brief: "do it", Project: "p", Layout: "one"}
			for n := i; n < len(sources); n++ {
				sources[n].set(f, &o, fmt.Sprintf("h%d", n))
			}
			if _, err := Start(context.Background(), f.e, o); err != nil {
				t.Fatal(err)
			}
			tk, _ := Load(f.e, "t1")
			s, _ := tk.seat("captain-1")
			if h := fmt.Sprintf("h%d", i); !slices.Equal(tk.Layout.Roles["captain"].Harness, []string{h}) || s.Harness != h {
				t.Fatalf("layout.yaml harness %v, seat harness %s; want %s", tk.Layout.Roles["captain"].Harness, s.Harness, h)
			}
			flag := slices.IndexFunc(sources, func(s source) bool { return s.name == "--harness" })
			var want, got []string
			if from := map[string]string{"layout": "the layout", "project roles": "projects.p.roles.captain in config.yaml",
				"defaults roles": "defaults.roles.captain in config.yaml"}[src.name]; from != "" {
				want = []string{fmt.Sprintf("every role of layout one has its harness, from %s, so --harness h%d changes nothing", from, flag)}
			}
			for _, w := range f.warns {
				if strings.HasSuffix(w, "changes nothing") {
					got = append(got, w)
				}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("warnings %q, want %q", f.warns, want)
			}
		})
	}
}

func TestMissingHarnessNamesRole(t *testing.T) {
	t.Parallel()
	const one = "name: one\nstanding: true\nroles:\n  captain: {count: 1, access: none, prompt: soldier.md}\n"
	for _, tc := range []struct {
		name   string
		layout string
		set    func(f *fixture, o *StartOpts)
		err    string
		not    string
	}{
		{"--harness not installed", one, func(_ *fixture, o *StartOpts) { o.Harness = "ghost" },
			"role captain has no harness, so it runs ghost (from --harness): nosuchbin-t3 --version: exec: \"nosuchbin-t3\": executable file not found in $PATH; set harness: on the role in layout one, or pass --harness H", ""},
		{"requesting seat not installed", one, func(_ *fixture, o *StartOpts) { o.seatHarness = "ghost" },
			"role captain has no harness, so it runs ghost (from the requesting seat's harness): nosuchbin-t3 --version: ", ""},
		{"pick not installed", one, func(_ *fixture, o *StartOpts) {
			o.Pick = func([]string) (string, error) { return "ghost", nil }
		}, "role captain has no harness, so it runs ghost (from your pick): nosuchbin-t3 --version: ", ""},
		{"--harness installed", one, func(_ *fixture, o *StartOpts) { o.Harness = "fake" }, "", ""},
		{"ancestor process not installed", one, func(f *fixture, _ *StartOpts) {
			f.e.Sys.Ancestry = func() ([]string, error) { return []string{"ghostagent --resume x"}, nil }
		}, "role captain has no harness, so it runs ghost (from the agent running munsu): nosuchbin-t3 --version: ", ""},
		{"own harness not installed", strings.Replace(one, "{count", "{harness: ghost, count", 1), func(*fixture, *StartOpts) {},
			"role captain: nosuchbin-t3 --version: ", "has no harness"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			os.WriteFile(f.e.Home.Harnesses("ghost.yaml"), []byte(strings.NewReplacer("name: fake", "name: ghost", "fakeagent", "ghostagent", `[echo, "1.0"]`, "[nosuchbin-t3, --version]").Replace(fakeHarness)), 0o600)
			os.WriteFile(f.e.Home.Layouts("one.yaml"), []byte(tc.layout), 0o600)
			o := StartOpts{ID: "t1", Brief: "do it", Project: "p", Layout: "one"}
			tc.set(f, &o)
			_, err := Start(context.Background(), f.e, o)
			want(t, err, tc.err)
			if tc.not != "" && strings.Contains(err.Error(), tc.not) {
				t.Fatalf("err %v holds %q", err, tc.not)
			}
		})
	}
}

func TestCaptainRestartLine(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	os.WriteFile(f.e.Home.Layouts("stand.yaml"), []byte(strings.Replace(stand, "prompt: soldier.md", "prompt: soldier.md, can_start: true", 1)), 0o600)
	if _, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: "lead", Project: "p", Layout: "stand"}); err != nil {
		t.Fatal(err)
	}
	f.host.state["t1/captain-1"] = proc.Dead
	if _, err := Start(context.Background(), f.e, StartOpts{ID: "t1"}); err != nil {
		t.Fatal(err)
	}
	if argv := f.execs["captain-1"].argv; argv[len(argv)-1] != restartLine+startLine {
		t.Fatalf("captain restart argv %q", argv)
	}
}

func TestCacheEnv(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.setenv("GOMODCACHE", "/mc")
	f.setenv("GOPROXY", "https://proxy.example")
	p := f.e.Config.Projects["p"]
	p.CacheEnv = []string{"GOMODCACHE"}
	f.e.Config.Projects["p"] = p
	f.mustStart("t1")
	env := f.execs["soldier-1"].env
	for k, v := range map[string]string{"GOMODCACHE": f.e.Home.Cache("t1", "soldier-1", "GOMODCACHE"),
		"GOPROXY": "file:///mc/cache/download,https://proxy.example", "GOFLAGS": "-modcacherw"} {
		if env[k] != v {
			t.Errorf("env %s = %q, want %q", k, env[k], v)
		}
	}
	if fi, err := os.Stat(env["GOMODCACHE"]); err != nil || !fi.IsDir() {
		t.Fatalf("seat cache dir: %v", err)
	}
}

// TestCopyIgnored: each tree munsu makes for a seat, a reader's included, holds the files copy_ignored
// names, which never count as its work even once its branch stops ignoring them; a file that cannot be
// copied refuses the start before it makes anything, and a direct writer gets a warning.
func TestCopyIgnored(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, provider string
		names          []string
		refuse         string
	}{
		{"git-worktree", "git-worktree", []string{".env"}, ""},
		{"clone", "clone", []string{".env"}, ""},
		{"direct", "direct", []string{".env"}, ""},
		{"a file that is not there", "git-worktree", []string{".env", "gone"}, "copy_ignored of project p names a file munsu cannot copy…gone: …projects.p.copy_ignored"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			noErr(t, os.WriteFile(filepath.Join(f.primary, ".gitignore"), []byte(".env\n"), 0o644))
			git(t, f.primary, "add", ".gitignore")
			git(t, f.primary, "commit", "-qm", "ignore")
			noErr(t, os.WriteFile(filepath.Join(f.primary, ".env"), []byte("TOKEN=sesame"), 0o644))
			p := f.e.Config.Projects["p"]
			p.CopyIgnored, p.Worktree = tc.names, tc.provider
			f.e.Config.Projects["p"] = p
			before := f.snapshot()
			tk, err := f.start("t1")
			if tc.refuse != "" {
				want(t, err, tc.refuse)
				after := f.snapshot()
				for p := range after {
					if after[p] != before[p] && p != filepath.Join(f.e.Home.Root, "queue.lock") {
						t.Errorf("a refused start changed %s", p)
					}
				}
				return
			}
			noErr(t, err)
			w, err := tk.seat("soldier-1")
			noErr(t, err)
			warned := slices.ContainsFunc(f.warns, func(s string) bool { return strings.Contains(s, "copies nothing for a writer in the primary") })
			if warned != (tc.provider == "direct") {
				t.Errorf("warnings %q", f.warns)
			}
			if tc.provider == "direct" {
				return
			}
			has := func(tree string) {
				t.Helper()
				fi, err := os.Lstat(filepath.Join(tree, ".env"))
				if err != nil || fi.Mode() != 0o600 {
					t.Errorf("%s: .env %v, %v; want a private copy", tree, fi, err)
				}
			}
			has(w.Tree.Path)
			git(t, w.Tree.Path, "rm", "-q", ".gitignore")
			git(t, w.Tree.Path, "commit", "-qm", "ignore nothing")
			sha := git(t, w.Tree.Path, "rev-parse", "HEAD")
			if out := git(t, w.Tree.Path, "status", "--porcelain"); out != "?? .env" {
				t.Fatalf("the tree's status is %q, want .env untracked", out)
			}
			// As a hand-in does, which brings a clone's commit to the primary.
			tip, err := tk.Tip(context.Background(), f.e, "soldier-1")
			noErr(t, err)
			_, _, err = tk.OpenRound(context.Background(), f.e, sha)
			noErr(t, err)
			r, err := tk.seat("reviewer-1.r1")
			noErr(t, err)
			has(r.Tree.Path)
			if u := tk.uncommitted(context.Background(), f.e); len(u) != 0 {
				t.Errorf("uncommitted %+v", u)
			}
			git(t, f.primary, "merge", "-q", "--ff-only", tip)
			if _, err := Stop(context.Background(), f.e, "t1", StopOpts{}); err != nil {
				t.Errorf("a stop with only .env untracked: %v", err)
			}
			if _, err := os.Lstat(w.Tree.Path); err == nil {
				t.Errorf("the stop left %s", w.Tree.Path)
			}
		})
	}
}

// TestGit: the git Env.Git runs comes from a PATH without relative entries and entries under a
// seat-writable root, and gets e's env without the strip variables (cache_env names).
func TestGit(t *testing.T) {
	t.Parallel()
	out, good, cwd := t.TempDir(), t.TempDir(), t.TempDir()
	h := store.Home{Root: t.TempDir()}
	seat := h.Trees("t1")
	os.MkdirAll(seat, 0o700)
	fake := "#!/bin/sh\n/usr/bin/env > \"$FAKE_OUT/env\"\n"
	evil := "#!/bin/sh\n/usr/bin/touch \"$FAKE_OUT/evil\"\n"
	for dir, script := range map[string]string{good: fake, seat: evil, cwd: evil} {
		noErr(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755))
	}
	e := Env{Home: h, Environ: []string{"FAKE_OUT=" + out, "GOMODCACHE=/human/modcache", "GOCACHE=/human/gocache", "PATH=" + seat + ":.::" + good}}
	if _, err := e.Git(cwd, []string{"GOMODCACHE"}).Run(context.Background(), "status", "--porcelain"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, "evil")); err == nil {
		t.Fatal("ran a git from a seat root or a relative PATH entry")
	}
	env, _ := os.ReadFile(filepath.Join(out, "env"))
	lines := strings.Split(string(env), "\n")
	if slices.Contains(lines, "GOMODCACHE=/human/modcache") {
		t.Fatal("cache variable GOMODCACHE reached git")
	}
	if !slices.Contains(lines, "GOCACHE=/human/gocache") || !slices.Contains(lines, "PATH="+good) {
		t.Fatalf("env lost an unlisted variable or the filtered PATH:\n%s", env)
	}
	e.Environ = []string{"PATH=" + seat}
	if _, err := e.Git("", nil).Run(context.Background(), "status"); !errors.Is(err, worktree.ErrNoGit) {
		t.Fatalf("git under a seat root: %v, want ErrNoGit", err)
	}
}

const board = `name: board
roles:
  advisor: {harness: fake, count: 2, access: read, prompt: reviewer.md}
council: true
`

func TestCouncilStart(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	os.WriteFile(f.e.Home.Layouts("board.yaml"), []byte(board), 0o600)
	var dry []string
	if d, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: "which way?", Project: "p", Layout: "board", DryRun: true}); err == nil {
		dry, _ = d.Spawns()
	}
	tk, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: "which way?", Project: "p", Layout: "board"})
	noErr(t, err)
	base := git(t, f.primary, "rev-parse", "main")
	if rs, _ := tk.dir.Rounds(); len(rs) != 1 || rs[0] != (taskdir.Round{N: 1, Sha: base, Outcome: taskdir.RoundOpen}) {
		t.Fatalf("rounds %+v", rs)
	}
	if !slices.Equal(f.host.spawned, []string{"t1/advisor-1.r1", "t1/advisor-2.r1"}) {
		t.Fatalf("spawned %v", f.host.spawned)
	}
	got, err := tk.Spawns()
	if seats := []string{"advisor-1.r1", "advisor-2.r1"}; err != nil || !slices.Equal(dry, seats) || !slices.Equal(got, seats) {
		t.Fatalf("Spawns: dry run %v, started %v; want %v", dry, got, seats)
	}
	if s, _ := tk.seat("advisor-2.r1"); git(t, s.Tree.Path, "rev-parse", "HEAD") != base || f.execs["advisor-2.r1"].env["MUNSU_BRIEF"] != tk.dir.Brief() {
		t.Fatalf("advisor tree %+v, brief %s", s.Tree, f.execs["advisor-2.r1"].env["MUNSU_BRIEF"])
	}
}

// TestCouncilResume: resume opens a council's round once, after a crash before its line,
// and respawns no reader of its ended round.
func TestCouncilResume(t *testing.T) {
	t.Parallel()
	advisors := []string{"t1/advisor-1.r1", "t1/advisor-2.r1"}
	for _, tc := range []struct {
		name    string
		setup   func(f *fixture, tk *Task)
		spawned []string
		outcome taskdir.Outcome
		seats   []string
	}{
		{"crash before the round line", func(f *fixture, tk *Task) {
			for _, d := range []string{tk.dir.Round(), tk.dir.Seats(), f.e.Home.Trees("t1")} {
				os.RemoveAll(d)
			}
		}, advisors, taskdir.RoundOpen, []string{"advisor-1.r1", "advisor-2.r1"}},
		{"open round", func(*fixture, *Task) {}, nil, taskdir.RoundOpen, []string{"advisor-1.r1", "advisor-2.r1"}},
		{"after the tally", func(f *fixture, tk *Task) {
			conclude(t, f, tk)
		}, nil, taskdir.RoundPass, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			os.WriteFile(f.e.Home.Layouts("board.yaml"), []byte(board), 0o600)
			f.e.Config.Projects["p"] = config.Project{Path: f.primary}
			tk, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: "which way?", Project: "p", Layout: "board"})
			noErr(t, err)
			tc.setup(f, tk)
			n := len(f.host.spawned)
			if _, err := Start(context.Background(), f.e, StartOpts{ID: "t1"}); err != nil {
				t.Fatal(err)
			}
			base := git(t, f.primary, "rev-parse", "main")
			if rs, _ := tk.dir.Rounds(); len(rs) != 1 || rs[0] != (taskdir.Round{N: 1, Sha: base, Outcome: tc.outcome}) {
				t.Fatalf("rounds %+v", rs)
			}
			if got := f.host.spawned[n:]; !slices.Equal(got, tc.spawned) {
				t.Fatalf("resume spawned %v, want %v", got, tc.spawned)
			}
			if got, err := tk.Spawns(); err != nil || !slices.Equal(got, tc.seats) {
				t.Fatalf("Spawns %v, want %v", got, tc.seats)
			}
		})
	}
}

func conclude(t *testing.T, f *fixture, tk *Task) {
	t.Helper()
	tk.dir.AppendRounds(taskdir.Round{N: 1, Sha: tk.BaseSha, Outcome: taskdir.RoundPass})
	for tag := range f.host.state {
		f.host.state[tag] = proc.Dead
	}
}

// TestDirectTask: by default a writer works in the primary on the branch it has checked out,
// which becomes the task's base, under its own committer identity; a reader reads a clone of its
// own with no committer identity, and neither a resume nor a fresh restart touches the primary.
func TestDirectTask(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.e.Config.Defaults.Worktree = ""
	p := f.e.Config.Projects["p"]
	p.Base = "main"
	f.e.Config.Projects["p"] = p
	git(t, f.primary, "switch", "-q", "-c", "feat")
	sha := f.commit(f.primary, "f.txt")
	tk := f.mustStart("t1")
	s, _ := tk.seat("soldier-1")
	if tk.BaseBranch != "feat" || tk.BaseSha != sha || s.Provider != "direct" || s.Tree.Path != f.primary || s.Branch != "feat" {
		t.Fatalf("base %s %s, seat %+v", tk.BaseBranch, tk.BaseSha, s)
	}
	if out := git(t, f.primary, "branch", "--list", "munsu/*"); out != "" {
		t.Fatalf("munsu branches %q", out)
	}
	env := f.execs["soldier-1"].env
	if env["GIT_AUTHOR_NAME"] != "munsu t1/soldier-1" || env["GIT_COMMITTER_NAME"] != "munsu t1/soldier-1" ||
		env["GIT_AUTHOR_EMAIL"] != "soldier-1@t1.munsu.invalid" || env["GIT_COMMITTER_EMAIL"] != "soldier-1@t1.munsu.invalid" {
		t.Fatalf("writer identity env %v", env)
	}
	if _, _, err := tk.OpenRound(context.Background(), f.e, sha); err != nil {
		t.Fatal(err)
	}
	r, _ := tk.seat("reviewer-1.r1")
	if _, ok := f.execs["reviewer-1.r1"].env["GIT_COMMITTER_EMAIL"]; ok || r.Provider != "clone" || filepath.Dir(r.Tree.Path) != tk.trees {
		t.Fatalf("reader provider %s, env %v", r.Provider, f.execs["reviewer-1.r1"].env)
	}
	os.WriteFile(filepath.Join(f.primary, "wip.txt"), []byte("wip\n"), 0o644)
	f.host.state["t1/soldier-1"] = proc.Dead
	if _, err := Start(context.Background(), f.e, StartOpts{ID: "t1"}); err != nil {
		t.Fatal(err)
	}
	noErr(t, Restart(context.Background(), f.e, "t1", "soldier-1", true, "", ""))
	if st := git(t, f.primary, "status", "--porcelain"); st != "?? wip.txt" || git(t, f.primary, "rev-parse", "HEAD") != sha {
		t.Fatalf("primary changed: status %q", st)
	}
}

// TestDirectStartRace: the shared check runs again once the task is written, so a direct task
// that appears on the primary while start runs its hooks still refuses it, and its dir goes.
func TestDirectStartRace(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, worktree, err string
		maxTasks            int
	}{
		{"direct task appears", "", "task t2 already has a direct writer in the primary", 16},
		{"git-worktree task appears", "git-worktree", "", 16},
		{"capacity fills during start", "git-worktree", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.e.Config.Defaults.Worktree = tc.worktree
			f.e.Config.MaxTasks = tc.maxTasks
			f.mustStart("t2")
			stash := filepath.Join(t.TempDir(), "t2")
			noErr(t, os.Rename(f.e.Home.Tasks("t2"), stash))
			dir := f.e.Home.Plugins("race")
			os.MkdirAll(dir, 0o700)
			os.WriteFile(filepath.Join(dir, "plugin.yaml"), []byte("name: race\nexec: run\nplatforms: [darwin, linux]\nhooks: [start]\n"), 0o600)
			os.WriteFile(filepath.Join(dir, "run"), []byte("#!/bin/sh\ncat >/dev/null\nmv "+stash+" "+f.e.Home.Tasks("t2")+"\necho '{\"ok\":true}'\n"), 0o700)
			noErr(t, f.e.Plugins.Enable("race", "", nil))
			f.e.Config.Defaults.Worktree = ""
			started, err := f.start("t1")
			want(t, err, tc.err)
			queued := started != nil && started.Queued != nil
			if queued != (tc.maxTasks == 1) {
				t.Fatalf("queued %v at max_tasks %d", queued, tc.maxTasks)
			}
			if _, terr := os.Lstat(f.e.Home.Tasks("t1")); (terr == nil) != (tc.err == "" && !queued) {
				t.Fatalf("task dir %v after err %v", terr, err)
			}
		})
	}
}

func TestQueueCycle(t *testing.T) {
	step := func(id, uuid string, after ...string) QueueTask {
		k := QueueTask{TaskRef: TaskRef{ID: id, UUID: uuid}, Brief: "x"}
		for _, a := range after {
			k.After = append(k.After, TaskRef{a, "u" + a})
		}
		return k
	}
	for _, tc := range []struct {
		name  string
		back  []TaskRef
		want  string
		batch []QueueTask
	}{
		{"cycle", []TaskRef{{"a", "ua"}}, "dependency cycle through task a", nil},
		{"chain", nil, "", nil},
		{"batch duplicate ID", nil, "task a…appears twice", []QueueTask{step("a", "ua"), step("a", "ub")}},
		{"batch distinct IDs", nil, "", []QueueTask{step("a", "ua"), step("b", "ub")}},
		{"batch unknown prerequisite", nil, "unknown prerequisite missing", []QueueTask{step("a", "ua"), step("b", "ub", "missing")}},
		{"batch known prerequisite", nil, "", []QueueTask{step("a", "ua"), step("b", "ub", "a")}},
		{"batch cycle", nil, "dependency cycle through task…remove the cycle", []QueueTask{step("a", "ua", "b"), step("b", "ub", "a")}},
		{"batch chain", nil, "", []QueueTask{step("a", "ua", "b"), step("b", "ub")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if tc.batch != nil {
				path := f.e.Home.Queue()
				original := []byte("- {id: existing, uuid: original, brief: already queued, project: p}\n")
				noErr(t, os.WriteFile(path, original, 0o600))
				want(t, EnqueueBatch(f.e, "p", "", tc.batch), tc.want)
				if tc.want != "" {
					got, err := os.ReadFile(path)
					if err != nil || string(got) != string(original) {
						t.Fatalf("queue after rejected batch: %q (%v), want %q", got, err, original)
					}
				} else {
					got, err := readQueue(f.e.Home)
					if err != nil || len(got) != len(tc.batch)+1 {
						t.Fatalf("queue after accepted batch: %v (%v), want existing task and %d new tasks", got, err, len(tc.batch))
					}
					for i, step := range tc.batch {
						if k := got[i+1]; k.ID != step.ID || k.UUID != step.UUID {
							t.Fatalf("queued task %s/%s, want %s/%s", k.ID, k.UUID, step.ID, step.UUID)
						}
					}
				}
				return
			}
			q := []queuedStart{{ID: "a", UUID: "ua", After: []TaskRef{{"b", "ub"}}}, {ID: "b", UUID: "ub", After: tc.back}}
			noErr(t, store.WriteYAML(f.e.Home.Queue(), q))
			_, err := Start(context.Background(), f.e, StartOpts{ID: "c", Brief: "x", Project: "p", After: []string{"a"}})
			want(t, err, tc.want)
		})
	}
}

// TestQueueStuck: an entry is stuck only when it is proven never to start by itself.
func TestQueueStuck(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	ref := func(id string) TaskRef {
		tk := f.mustStart(id)
		return TaskRef{id, tk.UUID}
	}
	stopped, discarded, unread, bare, live := ref("stopped"), ref("discarded"), ref("unread"), ref("bare"), ref("live")
	noErr(t, store.WriteYAML(f.e.Home.Queue(), []queuedStart{{ID: "far", UUID: "u2", After: []TaskRef{{"near", "u1"}}},
		{ID: "near", UUID: "u1", After: []TaskRef{discarded}}, {ID: "other", UUID: "u3", After: []TaskRef{stopped, unread}}}))
	for _, s := range []struct {
		id    string
		opts  StopOpts
		stuck []string
	}{{"stopped", StopOpts{}, nil}, {"unread", StopOpts{}, nil}, {"bare", StopOpts{}, nil}, {"discarded", StopOpts{Discard: true, DryRun: true}, []string{"near", "far"}},
		{"discarded", StopOpts{Discard: true}, []string{"near", "far"}}} {
		r, err := Stop(ctx, f.e, s.id, s.opts)
		if noErr(t, err); !slices.Equal(r.Stuck, s.stuck) {
			t.Fatalf("stop %s leaves %q stuck, want %q", s.id, r.Stuck, s.stuck)
		}
	}
	r, err := Stopped(f.e, "unread")
	noErr(t, err)
	noErr(t, os.Remove(r.dir.StopReason()))
	noErr(t, os.Mkdir(r.dir.StopReason(), 0o700))
	r, err = Stopped(f.e, "bare")
	noErr(t, err)
	noErr(t, os.Remove(r.dir.StopReason()))
	noErr(t, os.WriteFile(f.e.Home.Tasks("odd"), nil, 0o600))
	dep := TaskRef{"dep", "udep"}
	for _, tc := range []struct {
		name  string
		after TaskRef
		dep   queuedStart
		want  bool
	}{
		{"live", live, queuedStart{}, false},
		{"stopped", stopped, queuedStart{}, false},
		{"discarded", discarded, queuedStart{}, true},
		{"stop reason unreadable", unread, queuedStart{}, false},
		{"no stop reason", bare, queuedStart{}, true},
		{"gone", TaskRef{"gone", "u"}, queuedStart{}, true},
		{"unreadable", TaskRef{"odd", "u"}, queuedStart{}, false},
		{"behind a queued start", dep, queuedStart{}, false},
		{"behind a failed start", dep, queuedStart{Failure: "no"}, true},
		{"behind a discard", dep, queuedStart{After: []TaskRef{discarded}}, true},
		{"cycle", dep, queuedStart{After: []TaskRef{{"k", "uk"}}}, true},
	} {
		for _, normal := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s normal=%t", tc.name, normal), func(t *testing.T) {
				k := queuedStart{ID: "k", UUID: "uk", After: []TaskRef{tc.after}, NormalStop: normal}
				tc.dep.ID, tc.dep.UUID, tc.dep.NormalStop = dep.ID, dep.UUID, normal
				for _, starting := range []bool{false, true} {
					k.Starting = starting
					noErr(t, store.WriteYAML(f.e.Home.Queue(), []queuedStart{k, tc.dep}))
					q, err := Queue(f.e)
					if err != nil || len(q) != 2 || q[0].Stuck != (tc.want && !starting) {
						t.Fatalf("starting %t: %+v (%v), want stuck %t", starting, q, err, tc.want)
					}
				}
			})
		}
	}
}

func TestQueueDispatchReplay(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	live := f.mustStart("t1")
	q := []queuedStart{{ID: live.ID, UUID: live.UUID, Starting: true}, {ID: "t2", UUID: "u2"}}
	noErr(t, store.WriteYAML(f.e.Home.Queue(), q))
	want(t, CancelQueued(f.e, "t1"), "task t1 is starting")
	want(t, CancelQueued(f.e, "t2"), "")
	want(t, DispatchQueue(context.Background(), f.e), "")
	if q, err := Queue(f.e); err != nil || len(q) != 0 {
		t.Fatalf("queue after reconciling live task: %v, %v", q, err)
	}
	if _, err := LoadAs(f.e, live.ID, live.UUID); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"ancestor", "pick"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			f.mustStart("t1")
			b := strings.ReplaceAll(stand, "harness: fake, ", "")
			noErr(t, os.WriteFile(f.e.Home.Layouts("stand.yaml"), []byte(b), 0o600))
			o := StartOpts{ID: "next", Project: "p", Brief: "x", Layout: "stand", After: []string{"t1"}}
			noAncestor := func() ([]string, error) { return nil, nil }
			f.e.Sys.Ancestry = noAncestor
			if source == "ancestor" {
				f.e.Sys.Ancestry = func() ([]string, error) { return []string{"fakeagent --resume x"}, nil }
			} else {
				o.Pick = func([]string) (string, error) { return "fake", nil }
			}
			next, err := Start(ctx, f.e, o)
			if err != nil || next.Queued == nil {
				t.Fatalf("start did not queue: %v, %v", next, err)
			}
			// The agent above the watcher is no one's choice.
			f.e.Sys.Ancestry = func() ([]string, error) { return []string{"claude"}, nil }
			if _, err := Stop(ctx, f.e, "t1", StopOpts{}); err != nil {
				t.Fatal(err)
			}
			want(t, DispatchQueue(ctx, f.e), "")
			k, err := LoadAs(f.e, next.ID, next.UUID)
			if err != nil || !slices.Equal(k.Layout.Roles["captain"].Harness, config.Names{"fake"}) {
				t.Fatalf("replayed layout did not use fake: %v, %v", k, err)
			}
		})
	}
	for workflow, step := range map[string]string{"": "munsu queue cancel next and start it again with --harness H", "run1/build": "munsu formula retry run1 build"} {
		t.Run("role lost its pin "+workflow, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			// No step of a run stands.
			noErr(t, os.WriteFile(f.e.Home.Layouts("stand.yaml"), []byte(strings.NewReplacer("harness: fake, ", "", "standing: true\n", "").Replace(stand)), 0o600))
			f.e.Sys.Ancestry = func() ([]string, error) { return []string{"fakeagent --resume x"}, nil }
			noErr(t, store.WriteYAML(f.e.Home.Queue(), []queuedStart{{ID: "next", UUID: "u", Brief: "x", Project: "p", Host: f.e.Config.Host("p"), Layout: "stand", Workflow: workflow}}))
			want(t, DispatchQueue(context.Background(), f.e), step)
			if q, err := Queue(f.e); err != nil || len(q) != 1 || q[0].State != QueueFailed || IsTask(f.e.Home, "next") {
				t.Fatalf("queue %+v, %v; want next failed and not started", q, err)
			}
		})
	}
	// A step of a run starts with what its needs hand on at the end of its brief, or not at all.
	for name, needs := range map[string]error{"needs read": nil, "needs unread": errors.New("step \"a\": no task a.1")} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			asked, base := "", git(t, f.primary, "rev-parse", "HEAD")
			f.e.RunHead = func(Env, string) (RunHead, error) { return RunHead{Branch: "main", Sha: base}, nil }
			f.e.StepNeeds = func(_ context.Context, _ Env, workflow string) (string, []HandedOn, error) {
				asked = workflow
				return "\nfrom a", []HandedOn{{Step: "a", State: "done"}}, needs
			}
			noErr(t, store.WriteYAML(f.e.Home.Queue(), []queuedStart{{ID: "next", UUID: NewUUID(), Brief: "x", Project: "p", Host: f.e.Config.Host("p"), Layout: "duo", Workflow: "run1/b"}}))
			err := DispatchQueue(context.Background(), f.e)
			q, qerr := Queue(f.e)
			noErr(t, qerr)
			if needs != nil {
				if err == nil || !strings.Contains(err.Error(), "no task a.1") || len(q) != 1 || q[0].State != QueueFailed || IsTask(f.e.Home, "next") {
					t.Fatalf("%v, queue %+v; want next failed on its needs and not started", err, q)
				}
				return
			}
			noErr(t, err)
			tk, lerr := Load(f.e, "next")
			noErr(t, lerr)
			b, rerr := os.ReadFile(tk.Dir().Brief())
			noErr(t, rerr)
			if asked != "run1/b" || !strings.HasSuffix(string(b), "\n\nx\nfrom a\n") || len(tk.Handed) != 1 || tk.Handed[0].Step != "a" {
				t.Fatalf("asked %q, brief %q, handed %+v", asked, b, tk.Handed)
			}
		})
	}
	t.Run("a bare start tries a failed one again", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		ctx := context.Background()
		k := queuedStart{ID: "next", UUID: "u", Brief: "x", Project: "p", Host: f.e.Config.Host("p"), Layout: "stand", Lead: pane.LeadAddr("%9")}
		for _, tc := range []struct {
			name string
			set  func(k *queuedStart, o *StartOpts)
			err  string
		}{
			{"failed", func(k *queuedStart, _ *StartOpts) { k.Failure = "dirty" }, ""},
			{"dry run", func(k *queuedStart, o *StartOpts) { k.Failure, o.DryRun = "dirty", true }, ""},
			{"the watcher is starting it", func(k *queuedStart, _ *StartOpts) { k.Starting = true }, "next is already queued"},
			{"with a brief", func(k *queuedStart, o *StartOpts) { k.Failure, o.Brief = "dirty", "y" }, "its start failed: dirty…munsu start next"},
			{"a workflow step", func(k *queuedStart, _ *StartOpts) { k.Failure, k.Workflow = "dirty", "run1/build" }, "munsu formula retry run1 build"},
		} {
			before, o := k, StartOpts{ID: "next", Project: "p"}
			tc.set(&before, &o)
			noErr(t, store.WriteYAML(f.e.Home.Queue(), []queuedStart{before}))
			tk, err := Start(ctx, f.e, o)
			want(t, err, tc.err)
			after := before
			if tc.err == "" && !o.DryRun {
				after = k
			}
			if q, err := readQueue(f.e.Home); err != nil || !reflect.DeepEqual(q, []queuedStart{after}) || tc.err == "" && (tk.UUID != "u" || tk.Queued == nil || tk.Lead != k.Lead) {
				t.Fatalf("%s: queue %+v, %v; want %+v", tc.name, q, err, after)
			}
		}
		noErr(t, store.WriteYAML(f.e.Home.Queue(), []queuedStart{{ID: "next", UUID: "u", Brief: "x", Project: "p", Host: k.Host, Layout: "stand", Failure: "dirty"}}))
		_, err := Start(ctx, f.e, StartOpts{ID: "next"})
		noErr(t, err)
		noErr(t, DispatchQueue(ctx, f.e))
		if tk, err := LoadAs(f.e, "next", "u"); err != nil || tk == nil {
			t.Fatalf("not started again: %v, %v", tk, err)
		}
	})
	t.Run("load rises after dispatch claims the entry", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		ctx := context.Background()
		f.mustStart("t1")
		k, err := Start(ctx, f.e, StartOpts{ID: "next", Project: "p", Brief: "x", After: []string{"t1"}})
		if err != nil || k.Queued == nil || k.Lead != f.host.lead {
			t.Fatalf("start did not queue: %v, %v", k, err)
		}
		if _, err := Stop(ctx, f.e, "t1", StopOpts{}); err != nil {
			t.Fatal(err)
		}
		f.e.Config.MaxLoad = 1
		probes := 0
		f.e.Sys.loadAvg = func() (float64, error) {
			probes++
			if probes == 2 {
				return 2 * float64(runtime.NumCPU()), nil
			}
			return 0, nil
		}
		want(t, DispatchQueue(ctx, f.e), "host_busy")
		if q, err := Queue(f.e); err != nil || len(q) != 1 || q[0].State != "ready" {
			t.Fatalf("dispatch did not leave the task retryable: %v, %v", q, err)
		}
		want(t, DispatchQueue(ctx, f.e), "")
		if _, err := LoadAs(f.e, k.ID, k.UUID); err != nil {
			t.Fatal(err)
		}
	})
}

// TestStartDirRace: a task dir that appears while start runs its checks is refused as an
// existing task, not as a write error. A child sees it under its parent's flock, so its start
// hooks do not run.
func TestStartDirRace(t *testing.T) {
	t.Parallel()
	for _, child := range []bool{false, true} {
		t.Run(fmt.Sprint("child=", child), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			o := StartOpts{ID: "t1", Brief: "do it", Project: f.project, Gate: func(*Task) error {
				return os.MkdirAll(f.e.Home.Tasks("t1"), 0o700)
			}}
			var err error
			if child {
				f.boss("children: {layouts: [duo]}\n")
				hook := filepath.Join(f.fakePlugin("gate", "hooks: [start]", nil), "start.in")
				o.Project, o.Layout = "", "duo"
				_, err = Child(context.Background(), f.e, "boss/captain-1", o)
				if _, serr := os.Stat(hook); serr == nil {
					t.Fatal("the start hook ran")
				}
			} else {
				_, err = Start(context.Background(), f.e, o)
			}
			want(t, err, "task t1 exists (task ids are global); resume it with munsu start t1, or pick another id")
		})
	}
}

// TestSeatClaimFails: a start whose seat claim fails takes back its own dir and frees the id,
// also when an entry in it cannot be removed, which leaves a hidden dir still marked as the
// start's; a dir that replaced its own before the claim is not its own, and stays.
func TestSeatClaimFails(t *testing.T) {
	t.Parallel()
	for _, tc := range []string{"claim fails", "an entry cannot be removed", "dir replaced"} {
		t.Run(tc, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			t1 := f.e.Home.Tasks("t1")
			t.Cleanup(func() {
				filepath.WalkDir(f.e.Home.Tasks(), func(p string, d fs.DirEntry, err error) error {
					if err == nil && d.IsDir() {
						os.Chmod(p, 0o700)
					}
					return nil
				})
			})
			at(f.e.Sys, beforeSeatClaim, func() {
				switch tc {
				case "an entry cannot be removed":
					noErr(t, errors.Join(os.MkdirAll(filepath.Join(t1, "stuck"), 0o700), os.WriteFile(filepath.Join(t1, "stuck", "x"), nil, 0o600), os.Chmod(filepath.Join(t1, "stuck"), 0o500)))
				case "dir replaced":
					noErr(t, errors.Join(os.Rename(t1, f.e.Home.Tasks(".moved")), os.Mkdir(t1, 0o700), os.WriteFile(filepath.Join(t1, "keep"), nil, 0o600)))
				}
				os.WriteFile(filepath.Join(t1, "spawning"), nil, 0o600)
			})
			_, err := f.start("t1")
			want(t, err, "spawning")
			if tc == "dir replaced" {
				if left, _ := os.ReadDir(t1); len(left) != 2 {
					t.Fatalf("tasks/t1 holds %v, want the replacement kept", left)
				}
				return
			}
			if _, err := os.Lstat(t1); !os.IsNotExist(err) {
				t.Fatalf("tasks/t1: %v, want none", err)
			}
			hidden, _ := filepath.Glob(f.e.Home.Tasks(".start.t1.*", creatingMarker))
			if (len(hidden) == 1) != (tc == "an entry cannot be removed") {
				t.Fatalf("marked hidden dirs %v", hidden)
			}
			f.e.Sys.hook = func(point) {}
			f.mustStart("t1")
		})
	}
}

// TestStartInterrupted: a start killed while its start hook runs leaves no task dir, so the
// rerun starts, and a killed child leaves its parent free to stop; a SIGINT or SIGHUP also ends
// the hook's processes, and munsu dies of a signal that lands as late as the reap of a hook that
// timed out. The nearest valid cases, a start whose hook returns, also past a SIGHUP munsu
// inherited ignored as under nohup, leave the task. The start runs in a subprocess, this test
// binary rerun with MUNSU_TEST_START_HOME, on the parent's home.
func TestStartInterrupted(t *testing.T) {
	const children = "children: {layouts: [duo]}\n"
	if home := os.Getenv("MUNSU_TEST_START_HOME"); home != "" {
		f := newFixture(t)
		f.e.Home = store.Home{Root: home}
		c, err := config.Load(f.e.Home)
		noErr(t, err)
		f.e.Config, f.e.Plugins = c, plugin.Open(f.e.Home, c, f.e.Environ, runner)
		if by := os.Getenv("MUNSU_TEST_START_BY"); by != "" {
			_, err = Child(context.Background(), f.e, by, StartOpts{ID: "c1", Brief: "child work", Layout: "duo"})
		} else {
			_, err = f.start("c1")
		}
		noErr(t, err)
		return
	}
	for _, tc := range []struct {
		name               string
		child, late, nohup bool
		sig                syscall.Signal
	}{
		{"root killed in its start hook", false, false, false, syscall.SIGKILL},
		{"root interrupted in its start hook", false, false, false, syscall.SIGINT},
		{"root hung up in its start hook", false, false, false, syscall.SIGHUP},
		{"root terminated after its start hook timed out", false, true, false, syscall.SIGTERM},
		{"root start hook returns", false, false, false, 0},
		{"root start hook returns past an ignored SIGHUP", false, false, true, syscall.SIGHUP},
		{"child killed in its start hook", true, false, false, syscall.SIGKILL},
		{"child start hook returns", true, false, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			by := ""
			if tc.child {
				f.boss(children)
				by = "boss/captain-1"
			}
			// The hook blocks while block exists, in its own group, after it writes its pid: for
			// 30s, or under nohup until block is gone. A late hook times out at 1s and first forks
			// a process into its own session that holds its stdout for 3s, so its reap takes the
			// whole WaitDelay.
			dir := f.e.Home.Plugins("gate")
			os.MkdirAll(dir, 0o700)
			manifest, escape, wait := "name: gate\nexec: run\nplatforms: [darwin, linux]\nhooks: [start]\n", "", "exec sleep 30"
			if tc.late {
				manifest += "timeouts: {start: 1s}\n"
				escape = "/usr/bin/perl -e 'use POSIX; if (fork() == 0) { POSIX::setsid(); sleep 3; exit 0 }'; "
			}
			if tc.nohup {
				wait = "while [ -f \"$d/block\" ]; do sleep 0.1; done"
			}
			os.WriteFile(filepath.Join(dir, "plugin.yaml"), []byte(manifest), 0o600)
			os.WriteFile(filepath.Join(dir, "run"), []byte("#!/bin/sh\nd=$(dirname \"$0\")\ncat >/dev/null\nif [ -f \"$d/block\" ]; then "+escape+"echo $$ > \"$d/pid.tmp\"; mv \"$d/pid.tmp\" \"$d/pid\"; "+wait+"; fi\necho '{\"ok\":true}'\n"), 0o700)
			noErr(t, f.e.Plugins.Enable("gate", "", nil))
			if tc.sig != 0 {
				noErr(t, os.WriteFile(filepath.Join(dir, "block"), nil, 0o600))
			}
			// Caught here, SIGINT and SIGHUP start at their default in the subprocess even when
			// this test inherited them ignored; nohup then ignores SIGHUP again.
			sigs := make(chan os.Signal, 1)
			signal.Notify(sigs, os.Interrupt, syscall.SIGHUP)
			defer signal.Stop(sigs)
			argv := []string{os.Args[0], "-test.run=^TestStartInterrupted$", "-test.count=1"}
			if tc.nohup {
				argv = append([]string{"nohup"}, argv...)
			}
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Env = append(os.Environ(), "MUNSU_TEST_START_HOME="+f.e.Home.Root, "MUNSU_TEST_START_BY="+by, "TMPDIR="+t.TempDir())
			var out strings.Builder
			cmd.Stdout, cmd.Stderr = &out, &out
			noErr(t, cmd.Start())
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			defer func() {
				cmd.Process.Kill()
				if pid, err := os.ReadFile(filepath.Join(dir, "pid")); err == nil {
					if n, err := strconv.Atoi(strings.TrimSpace(string(pid))); err == nil {
						syscall.Kill(-n, syscall.SIGKILL)
					}
				}
			}()
			deadline := time.After(time.Minute)
			if tc.sig != 0 {
				pid, tick := filepath.Join(dir, "pid"), time.NewTicker(20*time.Millisecond)
				defer tick.Stop()
				for _, err := os.Stat(pid); err != nil; _, err = os.Stat(pid) {
					select {
					case err := <-done:
						t.Fatalf("the start ended before its hook blocked: %v\n%s", err, out.String())
					case <-deadline:
						t.Fatal("the start hook never ran")
					case <-tick.C:
					}
				}
				data, _ := os.ReadFile(pid)
				hook, _ := strconv.Atoi(strings.TrimSpace(string(data)))
				for tc.late && syscall.Kill(hook, 0) == nil {
					select {
					case err := <-done:
						t.Fatalf("the start ended before its hook timed out: %v\n%s", err, out.String())
					case <-deadline:
						t.Fatal("the start hook never timed out")
					case <-tick.C:
					}
				}
				cmd.Process.Signal(tc.sig)
				if tc.nohup {
					os.Remove(filepath.Join(dir, "block"))
				}
			}
			dies := tc.sig != 0 && !tc.nohup
			select {
			case err := <-done:
				if !dies && err != nil {
					t.Fatalf("the start failed: %v\n%s", err, out.String())
				}
				if ws := cmd.ProcessState.Sys().(syscall.WaitStatus); dies && (!ws.Signaled() || ws.Signal() != tc.sig) {
					t.Fatalf("the start did not die of %v: %v\n%s", tc.sig, err, out.String())
				}
			case <-deadline:
				t.Fatal("the start did not end")
			}
			if dies && (tc.sig == syscall.SIGINT || tc.sig == syscall.SIGHUP) {
				data, _ := os.ReadFile(filepath.Join(dir, "pid"))
				pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
				testwait.Gone(t, 5*time.Second, pid, "the start hook %d outlived the %v", pid, tc.sig)
			}
			if !dies {
				if !IsTask(f.e.Home, "c1") {
					t.Fatalf("task c1 was not written\n%s", out.String())
				}
				return
			}
			if _, err := os.Lstat(f.e.Home.Tasks("c1")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a killed start left tasks/c1: %v", err)
			}
			os.Remove(filepath.Join(dir, "block"))
			if !tc.child {
				if _, err := f.start("c1"); err != nil {
					t.Fatalf("the rerun refused: %v", err)
				}
				return
			}
			// The killed start's hook still runs sleep 30, so a parent flock leaked into it holds
			// the rerun and the parent's stop past this bound.
			rerun := make(chan error, 1)
			go func() {
				if _, err := Child(context.Background(), f.e, by, StartOpts{ID: "c1", Brief: "child work", Layout: "duo"}); err != nil {
					rerun <- fmt.Errorf("the rerun refused: %w", err)
					return
				}
				if _, err := Stop(context.Background(), f.e, "boss", StopOpts{Children: "stop", Discard: true}); err != nil {
					rerun <- fmt.Errorf("the parent's stop refused: %w", err)
					return
				}
				rerun <- nil
			}()
			select {
			case err := <-rerun:
				noErr(t, err)
			case <-time.After(10 * time.Second):
				t.Fatal("the rerun and the parent's stop took over 10s: the killed start's hook holds the parent's flock")
			}
		})
	}
}

// TestStartGate: a refusing Gate sees the resolved layout and stops a new start or a resume
// before it writes or spawns; the nearest valid case, a Gate that accepts, goes through. A new
// start over a council whose notice was read gates the task it creates, a root on its own
// layout, before the council's retire writes, and each refusal of the create, with err set,
// leaves that council as it was too.
func TestStartGate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// watcher stops the council during the start's checks, as the watcher's pass may.
		resume, council, refuse, watcher bool
		setup                            func(f *fixture)
		err                              string
	}{
		{"new task refused", false, false, true, false, nil, ""},
		{"new task accepted", false, false, false, false, nil, ""},
		{"resume refused", true, false, true, false, nil, ""},
		{"resume accepted", true, false, false, false, nil, ""},
		{"re-create of a read council with a parent refused", false, true, true, false, nil, ""},
		{"re-create of a read council with a parent accepted", false, true, false, false, nil, ""},
		{"re-create of a read council with a pending apply", false, true, false, false, func(f *fixture) {
			f.stoppedDir("t1.1700000000", "t1", "pending-apply.yaml")
		}, "stopped task t1 has a pending apply"},
		{"re-create of a read council over max_load", false, true, false, false, func(f *fixture) { f.load(1, 2, nil) }, "host_busy"},
		{"re-create of a read council in no project", false, true, false, false, func(f *fixture) { f.project = "nope" }, `no project "nope"`},
		{"re-create of a read council on an unknown host", false, true, false, false, func(f *fixture) { f.e.Config.Defaults.Host = "nope" }, `unknown pane host "nope"`},
		{"re-create of a read council with an unknown --harness", false, true, false, false, func(f *fixture) { f.harness = "nope" }, `unknown harness "nope"`},
		{"re-create of a read council, which recorded a seat of the new writer's name, as a direct task on an untracked file", false, true, false, false, func(f *fixture) {
			f.e.Config.Defaults.Worktree = ""
			os.WriteFile(filepath.Join(f.primary, "new.txt"), nil, 0o644)
			if err := os.MkdirAll(string(taskdir.Dir(f.e.Home.Tasks("t1")).Seat("soldier-1")), 0o700); err != nil {
				f.t.Fatal(err)
			}
			if err := store.WriteYAML(taskdir.Dir(f.e.Home.Tasks("t1")).Seat("soldier-1").SeatYAML(), taskdir.Seat{Role: "advisor", Provider: "git-worktree"}); err != nil {
				f.t.Fatal(err)
			}
		}, "has uncommitted or untracked files"},
		{"re-create of a read council the watcher stops during the checks, its stop apply left pending", false, true, false, true, func(f *fixture) {
			f.fakePlugin("forge", "hooks: [stop]", map[string]string{"stop": `{"refuse":"remote down"}`})
			k, _ := Load(f.e, "t1")
			k.Plugins = append(k.Plugins, "forge")
			k.save()
		}, "stopped task t1 has a pending apply"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if tc.resume {
				f.mustStart("t1")
				f.host.state["t1/soldier-1"] = proc.Dead
			}
			var old *Task
			if tc.council {
				os.WriteFile(f.e.Home.Layouts("board.yaml"), []byte(board), 0o600)
				var err error
				if old, err = Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: "advise", Project: f.project, Layout: "board"}); err != nil {
					t.Fatal(err)
				}
				f.round(old, old.BaseSha, "PASS")
				old.Parent = "boss/captain-1"
				ack := taskdir.Dir(f.e.Home.Tasks("boss")).Seat("captain-1").Ack()
				noErr(t, errors.Join(old.save(), os.MkdirAll(ack, 0o700), os.WriteFile(filepath.Join(ack, old.NoticeKey(NoticeCouncil, "", 1).String()), nil, 0o600)))
			}
			if tc.setup != nil {
				tc.setup(f)
			}
			spawned, stopped := len(f.host.spawned), len(f.stopped("t1"))
			var saw, parent string
			locked := false
			o := StartOpts{ID: "t1", Project: f.project, Harness: f.harness, Gate: func(gt *Task) error {
				if fd, err := syscall.Open(f.e.Home.Tasks("t1"), syscall.O_RDONLY|syscall.O_DIRECTORY, 0); err == nil {
					locked = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB) == syscall.EWOULDBLOCK
					syscall.Close(fd)
				}
				if tc.watcher {
					old.Retire(context.Background(), f.e)
				}
				if saw, parent = gt.Layout.Name, gt.Parent; tc.refuse {
					return errors.New("gate says no")
				}
				return nil
			}}
			if !tc.resume {
				o.Brief = "do it"
			}
			_, err := Start(context.Background(), f.e, o)
			_, terr := os.Lstat(f.e.Home.Tasks("t1"))
			switch {
			case tc.refuse || tc.err != "":
				want(t, err, cmp.Or(tc.err, "gate says no"))
				if len(f.host.spawned) != spawned || (terr == nil) != (tc.resume || tc.council && !tc.watcher) {
					t.Fatalf("refused start spawned %v, task dir %v", f.host.spawned[spawned:], terr)
				}
				if tc.watcher && len(f.stopped("t1")) != stopped+1 {
					t.Fatalf("records %v, want the watcher's stop alone", f.stopped("t1"))
				}
				if k, err := Load(f.e, "t1"); tc.council && !tc.watcher && (err != nil || k.UUID != old.UUID || len(f.stopped("t1")) != stopped) {
					t.Fatalf("the refused start retired the council: %+v, %v, records %v", k, err, f.stopped("t1"))
				}
			default:
				want(t, err, "")
				if len(f.host.spawned) == spawned {
					t.Fatalf("accepted start spawned nothing")
				}
			}
			if tc.err == "" && (saw == "" || tc.council && (saw == "board" || parent != "")) {
				t.Fatalf("the gate saw layout %q, parent %q", saw, parent)
			}
			if locked != tc.resume {
				t.Fatalf("gate ran with the task flock held = %v, want %v", locked, tc.resume)
			}
		})
	}
}

func noErr(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestStartProfile(t *testing.T) {
	t.Parallel()
	const modeled = fakeHarness + "model: [--model, \"{model}\"]\n"
	for _, tc := range []struct {
		name, adapter, profile string
		passed, queue          bool
		err                    string
	}{
		{"write role runs the profile", modeled, "fast", true, false, ""},
		{"no live pass as the profile", modeled, "fast", false, false, "role soldier: fake has no live pass…munsu harness verify fake…--profile fast"},
		{"profile not in config", modeled, "slow", true, false, `no profile "slow" in config.yaml`},
		{"harness with no model key", fakeHarness, "fast", true, false, "role soldier…fake…model"},
		{"queued start keeps the profile", modeled, "fast", true, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			f.e.Config.Profiles = map[string]config.Profile{"fast": {Harness: "fake", Model: "pm", Use: "small edits"}}
			noErr(t, os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(tc.adapter), 0o600))
			v, _ := os.ReadFile(f.e.Home.Verified())
			models := []string{""}
			if tc.passed {
				models = append(models, "pm")
			}
			for _, model := range models {
				v = append(v, "- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+argsKey(tc.adapter, model, "")+"}\n"...)
			}
			noErr(t, os.WriteFile(f.e.Home.Verified(), v, 0o600))
			if tc.queue {
				f.mustStart("t0")
				f.e.Config.MaxTasks = 1
			}
			k, err := Start(ctx, f.e, StartOpts{ID: "t1", Brief: "do it", Project: f.project, Profile: tc.profile})
			want(t, err, tc.err)
			if tc.err != "" {
				return
			}
			if tc.queue {
				if k.Queued == nil {
					t.Fatalf("start did not queue: %+v", k)
				}
				if _, err := Stop(ctx, f.e, "t0", StopOpts{}); err != nil {
					t.Fatal(err)
				}
				want(t, DispatchQueue(ctx, f.e), "")
			}
			k, err = Load(f.e, "t1")
			noErr(t, err)
			if w, r := k.Layout.Roles["soldier"], k.Layout.Roles["reviewer"]; k.Profile != "fast" || w.Model != "pm" || r.Model != "" {
				t.Errorf("profile %q, soldier model %q, reviewer model %q; want fast, pm and none", k.Profile, w.Model, r.Model)
			}
		})
	}
}
