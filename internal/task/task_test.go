package task

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
)

// fakeHost records calls. Spawn runs the real ExecSeat, whose exec is stubbed, so each
// spawn writes its ident as a live seat would. An ExecSeat that fails leaves, as on tmux, a
// dead pane whose screen holds its error, drawn wrapped at 40 columns and read whole by
// ReadJoined, with blank an empty screen, or with closes, as on herdr, no pane (a nil screen).
type fakeHost struct {
	e       *Env
	state   map[string]pane.State
	died    map[string][]string
	closes  bool
	blank   bool
	spawned []string
	killed  []string
	pid     int
	lead    string
	screen  []string
	// exits makes every spawned seat read as dead.
	exits bool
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
	// adopting runs as a start adopts the lead's pane.
	adopting func()
}

func (f *fakeHost) Spawn(tag, cwd, transcript string, argv []string) error {
	lf, err := os.Open(f.e.Home.Path("spawn.lock"))
	if err == nil {
		defer lf.Close()
		err = syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		return fmt.Errorf("spawn of %s outside spawn.lock: %v", tag, err)
	}
	if f.spawning != nil {
		f.spawning(tag)
	}
	f.spawned = append(f.spawned, tag)
	f.state[tag] = pane.Alive
	if f.exits {
		f.state[tag] = pane.Dead
	}
	if !slices.Equal(argv[:2], []string{"munsu", "exec-seat"}) || tag != argv[2]+"/"+argv[3] {
		return &os.PathError{Op: "spawn", Path: strings.Join(argv, " "), Err: os.ErrInvalid}
	}
	if t, err := Load(*f.e, argv[2]); err != nil || transcript != t.seatDir(argv[3], "transcript") {
		return fmt.Errorf("spawn of %s: transcript %q, %v", tag, transcript, err)
	}
	delete(f.died, tag)
	if f.silent {
		return nil
	}
	if err := ExecSeat(*f.e, argv[2], argv[3]); err != nil {
		f.state[tag] = pane.Dead
		f.died[tag] = nil
		if f.blank {
			f.died[tag] = []string{""}
		} else if !f.closes {
			f.died[tag] = []string{"", "  " + err.Error()}
		}
	}
	return nil
}
func (f *fakeHost) PanePID(tag string) (int, error) {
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
func (f *fakeHost) Alive(tag string, _ pane.Ident) pane.State { return f.state[tag] }
func (f *fakeHost) Read(tag string, _ int) ([]string, error) {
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
func (f *fakeHost) ReadJoined(tag string, lines int) ([]string, error) {
	if screen, ok := f.died[tag]; ok && screen != nil {
		return screen, nil
	}
	return f.Read(tag, lines)
}
func (f *fakeHost) Ring(string) error                    { return nil }
func (f *fakeHost) Notify(string, string) error          { return nil }
func (f *fakeHost) Report(string, string, string) error  { return nil }
func (f *fakeHost) ReportNeeds(string) error             { return nil }
func (f *fakeHost) Attach(string) error                  { return nil }
func (f *fakeHost) AttachCmd(tag string) (string, error) { return "fake-attach " + tag, nil }
func (f *fakeHost) Kill(tag string, id pane.Ident) error {
	if f.killErr != nil && (f.killAt == "" || f.killAt == tag) {
		return f.killErr
	}
	// As the real hosts: no pane is a no-op, and an empty ident never matches a live process.
	if st, ok := f.state[tag]; id.PID == 0 && (!ok || st == pane.Alive) {
		return map[bool]error{true: pane.ErrMismatch, false: nil}[ok]
	}
	if f.hup != 0 && id.PID == f.hup {
		syscall.Kill(-f.hup, syscall.SIGHUP)
	}
	f.killed = append(f.killed, tag)
	f.state[tag] = pane.Dead
	return nil
}
func (f *fakeHost) Adopt() (string, error) {
	if f.adopting != nil {
		f.adopting()
	}
	if f.lead == "" {
		return "", pane.ErrNoPane
	}
	return f.lead, nil
}

// execCall is one stubbed exec: the harness binary, argv and env.
type execCall struct {
	bin  string
	argv []string
	env  map[string]string
}

type fixture struct {
	t       *testing.T
	e       Env
	host    *fakeHost
	primary string
	project string
	execs   map[string]execCall
	warns   []string
	// harness, layout and pick are start --harness, --layout and the TTY pick of
	// TestStartRefusals' starts.
	harness, layout string
	pick            func([]string) (string, error)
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

// argsKey is the fingerprint verify records for args under the adapter file adapter.
func argsKey(adapter string, args ...string) string {
	a := &harness.Adapter{}
	if err := store.DecodeYAML([]byte(adapter), a); err != nil {
		panic(err)
	}
	return a.ArgsKey(args)
}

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

const fixtureGitconfig = "[user]\n\tname = Human\n\temail = h@x\n[alias]\n\tco = checkout\n[core]\n\teditor = vi\n"

// repoTemplate is the primary each fixture copies, built once: main with one commit of a.txt.
var repoTemplate string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "task-repo")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	repoTemplate = filepath.Join(dir, "repo")
	gc := filepath.Join(dir, "gitconfig")
	os.WriteFile(gc, []byte(fixtureGitconfig), 0o600)
	os.MkdirAll(repoTemplate, 0o700)
	os.WriteFile(filepath.Join(repoTemplate, "a.txt"), []byte("a\n"), 0o644)
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "a.txt"}, {"commit", "-q", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = repoTemplate, append(os.Environ(), "HOME="+dir, "GIT_CONFIG_GLOBAL="+gc, "GIT_CONFIG_NOSYSTEM=1")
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
	if err != nil {
		t.Fatal(err)
	}
	gc := filepath.Join(dir, "gitconfig")
	os.WriteFile(gc, []byte(fixtureGitconfig), 0o600)
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(bin, 0o700)
	os.WriteFile(filepath.Join(bin, "fakeagent"), []byte("#!/bin/sh\nexit 1\n"), 0o700)
	t.Setenv("HOME", dir)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("GIT_CONFIG_GLOBAL", gc)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("FOO_TOKEN", "secret")
	primary := filepath.Join(dir, "repo")
	if err := os.CopyFS(primary, os.DirFS(repoTemplate)); err != nil {
		t.Fatal(err)
	}

	h := store.Home{Root: filepath.Join(dir, ".munsu")}
	for f, body := range map[string]string{"harnesses/fake.yaml": fakeHarness, "layouts/duo.yaml": duo, "layouts/stand.yaml": stand,
		"verified.yaml": "rows:\n- {harness: fake, version: \"1.0\", provider: git-worktree, level: \"off\", args: 4938677602d0}\n- {harness: fake, version: \"1.0\", provider: clone, level: \"off\", args: 4938677602d0}\n- {harness: fake, version: \"1.0\", provider: git-worktree, level: strict, args: 4938677602d0}\n- {harness: fake, version: \"1.0\", provider: clone, level: strict, args: 4938677602d0}\n- {harness: fake, version: \"1.0\", provider: direct, level: \"off\", args: 4938677602d0}\n"} {
		os.MkdirAll(filepath.Dir(h.Path(f)), 0o700)
		os.WriteFile(h.Path(f), []byte(body), 0o600)
	}
	c := &store.Config{MaxTasks: 16, Defaults: store.Defaults{Host: "fake", Layout: "duo", Worktree: "git-worktree"},
		Projects: map[string]store.Project{"p": {Path: primary, Fence: "off", FenceRoles: map[string]string{"reviewer": "off"}}}}
	if err := store.WriteYAML(h.Path("config.yaml"), c); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, primary: primary, project: "p", execs: map[string]execCall{}}
	f.host = &fakeHost{e: &f.e, state: map[string]pane.State{}, died: map[string][]string{}, pid: os.Getpid(), lead: "lead:%1"}
	f.e = Env{Home: h, Config: c, Plugins: plugin.Open(h, c), Host: func(name string) (pane.Host, error) {
		switch name {
		case "fake":
			return f.host, nil
		case "tmux", "herdr":
			return nil, pane.NotInstalled(name)
		}
		return pane.New(name, h.Root)
	}, Warn: func(s string) { f.warns = append(f.warns, s) }, Ancestry: func() ([]string, error) { return []string{"/bin/zsh -l"}, nil }}
	boot := time.Now()
	probe = func(pid int) (pane.Ident, error) { return pane.Ident{PID: pid, Start: boot, Program: "munsu"}, nil }
	execve = func(bin string, argv, env []string) error {
		m := map[string]string{}
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			m[k] = v
		}
		f.execs[m["MUNSU_SEAT"]] = execCall{bin, argv, m}
		return nil
	}
	// A seat's pid here is the test process's own, so no group or member is signalled.
	endedGroups = nil
	killGroup = func(pid int) error { endedGroups = append(endedGroups, pid); return nil }
	procs = func() (map[int]pane.Proc, error) { return nil, nil }
	// Every seat here reads alive, so none would exit on the hangup.
	hangupWait = 0
	t.Cleanup(func() {
		probe, execve, identWait, killGroup, procs = pane.Probe, realExec, 10*time.Second, realKillGroup, pane.Procs
		hangupWait = realHangupWait
	})
	return f
}

var realExec, realKillGroup, realHangupWait = execve, killGroup, hangupWait

// endedGroups are the pids the fixture's killGroup was asked to end.
var endedGroups []int

// leadless drops the harness from duo's roles, so they run the lead's.
func (f *fixture) leadless() {
	os.WriteFile(f.e.Home.Path("layouts", "duo.yaml"), []byte(strings.ReplaceAll(duo, "harness: fake, ", "")), 0o600)
}

func (f *fixture) start(id string) (*Task, error) {
	return Start(f.e, StartOpts{ID: id, Brief: "do it", Project: f.project})
}

func (f *fixture) mustStart(id string) *Task {
	f.t.Helper()
	tk, err := f.start(id)
	if err != nil {
		f.t.Fatal(err)
	}
	return tk
}

// fakeScript answers each hook with <hook>.out, or ok, and keeps the last stdin in
// <hook>.in and every stdin in <hook>.all. Its seat_probe refuses when the seat gitconfig
// named in the context env does not exist yet.
const fakeScript = `#!/bin/sh
d=$(dirname "$0")
cat > "$d/$2.in"
cat "$d/$2.in" >> "$d/$2.all"
echo >> "$d/$2.all"
if [ "$2" = seat_probe ]; then
  g=$(sed -n 's/.*"GIT_CONFIG_GLOBAL":"\([^"]*\)".*/\1/p' "$d/$2.in")
  [ -f "$g" ] || { echo '{"refuse":"no gitconfig at probe"}'; exit 0; }
fi
cat "$d/$2.out" 2>/dev/null || echo '{"ok":true}'
`

// fakePlugin installs and enables a plugin with the manifest lines given.
func (f *fixture) fakePlugin(name, manifest string, outs map[string]string) string {
	f.t.Helper()
	dir := f.e.Home.Path("plugins", name)
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "plugin.yaml"), []byte("name: "+name+"\nexec: run\nplatforms: [darwin, linux]\n"+manifest+"\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "run"), []byte(fakeScript), 0o700)
	for hook, out := range outs {
		os.WriteFile(filepath.Join(dir, hook+".out"), []byte(out), 0o600)
	}
	if err := f.e.Plugins.Enable(name, ""); err != nil {
		f.t.Fatal(err)
	}
	return dir
}

// load sets max_load and makes the host read perCPU per CPU, or fail with err.
func (f *fixture) load(max, perCPU float64, err error) {
	f.e.Config.MaxLoad = max
	loadAvg = func() (float64, error) { return perCPU * float64(runtime.NumCPU()), err }
	f.t.Cleanup(func() { loadAvg = realLoad })
}

var realLoad = loadAvg

func want(t *testing.T, err error, sub string) {
	t.Helper()
	if sub == "" && err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sub != "" && (err == nil || !strings.Contains(err.Error(), sub)) {
		t.Fatalf("err %v, want %q", err, sub)
	}
}

func TestCheckID(t *testing.T) {
	for id, sub := range map[string]string{
		"fix.login":                     "",
		"fix-login":                     "",
		"fix-login.2":                   "",
		"9":                             "",
		"Fix_Login":                     "for example fix-login",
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
		t.Run(id, func(t *testing.T) { want(t, checkID(id), sub) })
	}
}

// TestStartRefusals holds one blocking row and its nearest valid row per start refusal.
func TestStartRefusals(t *testing.T) {
	otherCommand := strings.Replace(fakeHarness, "command: [fakeagent]", "command: [otherbin]", 1)
	otherVersionCmd := strings.Replace(fakeHarness, `version_cmd: [echo, "1.0"]`, `version_cmd: [echo, "fake 1.0"]`, 1)
	for _, tc := range []struct {
		name  string
		setup func(f *fixture)
		id    string
		err   string
	}{
		{"task exists", func(f *fixture) { f.mustStart("t1") }, "t1", "task t1 exists in project p (task ids are global); resume it with munsu start t1, or pick another id"},
		{"other task exists", func(f *fixture) { f.mustStart("t2") }, "t1", ""},
		{"stray dir at the id", func(f *fixture) { os.MkdirAll(f.e.Home.Path("tasks", "t1"), 0o700) }, "t1", "tasks/t1 is not a task, so task t1 cannot start there; munsu doctor names the step"},
		{"stray file beside the id", func(f *fixture) {
			os.MkdirAll(f.e.Home.Path("tasks"), 0o700)
			os.WriteFile(f.e.Home.Path("tasks", "notes.txt"), nil, 0o600)
		}, "t1", ""},
		{"max_tasks bounds a seat's child starts, not a lead's", func(f *fixture) { f.mustStart("t2"); f.e.Config.MaxTasks = 1 }, "t1", ""},
		{"branch exists", func(f *fixture) { git(f.t, f.primary, "branch", "munsu/t1-x-1") }, "t1", "branch munsu/t1-x-1 exists"},
		{"branch of a longer id", func(f *fixture) { git(f.t, f.primary, "branch", "munsu/t10-x-1") }, "t1", ""},
		{"branch of task t1-b does not block t1", func(f *fixture) { git(f.t, f.primary, "branch", "munsu/t1-b-soldier-1") }, "t1", ""},
		{"branch of task t1 with role b does not block t1-b", func(f *fixture) { git(f.t, f.primary, "branch", "munsu/t1-b-1") }, "t1-b", ""},
		{"pending apply", func(f *fixture) {
			os.MkdirAll(f.e.Home.Path("tasks", ".done", "t1.1700000000"), 0o700)
			os.WriteFile(f.e.Home.Path("tasks", ".done", "t1.1700000000", "pending-apply.yaml"), nil, 0o600)
		}, "t1", "stopped task t1 has a pending apply"},
		{"stopped without pending apply", func(f *fixture) { os.MkdirAll(f.e.Home.Path("tasks", ".done", "t1.1700000000"), 0o700) }, "t1", ""},
		{"host missing", func(f *fixture) { f.e.Config.Defaults.Host = "tmux" }, "t1", "pane host tmux is not installed; install it, or set host with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor"},
		{"host unknown", func(f *fixture) { f.e.Config.Defaults.Host = "nope" }, "t1", `unknown pane host "nope"`},
		{"provider missing", func(f *fixture) { p := f.e.Config.Projects["p"]; p.Worktree = "nope"; f.e.Config.Projects["p"] = p }, "t1", "worktree provider nope is missing"},
		{"provider clone", func(f *fixture) { p := f.e.Config.Projects["p"]; p.Worktree = "clone"; f.e.Config.Projects["p"] = p }, "t1", ""},
		{"start hook refuses", func(f *fixture) {
			f.fakePlugin("gate", "hooks: [start]", map[string]string{"start": `{"refuse":"no forge repo"}`})
		}, "t1", "plugin gate refused start: no forge repo"},
		{"start hook ok", func(f *fixture) { f.fakePlugin("gate", "hooks: [start]", nil) }, "t1", ""},
		{"writer without fence off", func(f *fixture) { p := f.e.Config.Projects["p"]; p.Fence = ""; f.e.Config.Projects["p"] = p }, "t1", "role soldier would run unfenced with full credentials; opt in with munsu init --project p --fence off"},
		{"provider plugin without a worktree hook", func(f *fixture) {
			f.fakePlugin("gate", "hooks: [start]", nil)
			p := f.e.Config.Projects["p"]
			p.Worktree = "gate"
			f.e.Config.Projects["p"] = p
		}, "t1", "worktree provider gate is missing"},
		{"no project", func(f *fixture) { f.project = "" }, "t1", "is not inside any project; run munsu init there or pass --project"},
		{"unknown project", func(f *fixture) { f.project = "nope" }, "t1", `no project "nope" in config.yaml; pass --project`},
		{"recorded project", func(f *fixture) { f.project = "p" }, "t1", ""},
		{"recorded project whose path is gone", func(f *fixture) { os.Rename(f.primary, f.primary+".gone") }, "t1",
			"repo of project p does not exist; fix it with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor, then run the command again"},
		{"role prompt missing", func(f *fixture) {
			os.WriteFile(f.e.Home.Path("layouts", "duo.yaml"), []byte(strings.Replace(duo, "prompt: reviewer.md", "prompt: nope.md", 1)), 0o600)
		}, "t1", "role reviewer prompt"},
		{"role prompt from the layouts dir", func(f *fixture) {
			os.WriteFile(f.e.Home.Path("layouts", "mine.md"), []byte("mine"), 0o600)
			os.WriteFile(f.e.Home.Path("layouts", "duo.yaml"), []byte(strings.Replace(duo, "prompt: reviewer.md", "prompt: mine.md", 1)), 0o600)
		}, "t1", ""},
		{"harness below min_version", func(f *fixture) {
			os.WriteFile(f.e.Home.Path("harnesses", "fake.yaml"), []byte(fakeHarness+"min_version: \"9.0\"\n"), 0o600)
		}, "t1", "role reviewer: fake 1.0 is below min_version 9.0; upgrade fake"},
		{"harness at min_version", func(f *fixture) {
			os.WriteFile(f.e.Home.Path("harnesses", "fake.yaml"), []byte(fakeHarness+"min_version: \"1.0\"\n"), 0o600)
		}, "t1", ""},
		{"no live pass", func(f *fixture) { os.WriteFile(f.e.Home.Path("verified.yaml"), nil, 0o600) }, "t1", "fake has no live pass for git-worktree at level off with args, command and version_cmd fingerprint 4938677602d0; run munsu harness verify fake --layout duo --project p"},
		{"role args with no live pass", func(f *fixture) {
			os.WriteFile(f.e.Home.Path("layouts", "duo.yaml"), []byte(strings.Replace(duo, "prompt: reviewer.md", "prompt: reviewer.md, args: [--x]", 1)), 0o600)
		}, "t1", "role reviewer: fake has no live pass for git-worktree at level off with args, command and version_cmd fingerprint " + argsKey(fakeHarness, "--x") + "; run munsu harness verify fake --layout duo --project p"},
		{"role args with a live pass", func(f *fixture) {
			os.WriteFile(f.e.Home.Path("layouts", "duo.yaml"), []byte(strings.Replace(duo, "prompt: reviewer.md", "prompt: reviewer.md, args: [--x]", 1)), 0o600)
			v, _ := os.ReadFile(f.e.Home.Path("verified.yaml"))
			os.WriteFile(f.e.Home.Path("verified.yaml"), append(v, "- {harness: fake, version: \"1.0\", provider: git-worktree, level: \"off\", args: "+argsKey(fakeHarness, "--x")+"}\n"...), 0o600)
		}, "t1", ""},
		{"harness command changed since its live pass", func(f *fixture) {
			os.WriteFile(f.e.Home.Path("harnesses", "fake.yaml"), []byte(otherCommand), 0o600)
		}, "t1", "role reviewer: fake has no live pass for git-worktree at level off with args, command and version_cmd fingerprint " + argsKey(otherCommand) + "; run munsu harness verify fake --layout duo --project p"},
		{"harness version_cmd changed since its live pass", func(f *fixture) {
			os.WriteFile(f.e.Home.Path("harnesses", "fake.yaml"), []byte(otherVersionCmd), 0o600)
		}, "t1", "role reviewer: fake has no live pass for git-worktree at level off with args, command and version_cmd fingerprint " + argsKey(otherVersionCmd) + "; run munsu harness verify fake --layout duo --project p"},
		{"harness env changed since its live pass", func(f *fixture) {
			os.WriteFile(f.e.Home.Path("harnesses", "fake.yaml"), []byte(strings.Replace(fakeHarness, `FAKE_ENV: "1"`, `FAKE_ENV: "2"`, 1)), 0o600)
		}, "t1", ""},
		{"no lead harness and no terminal", func(f *fixture) { f.leadless() }, "t1",
			"munsu start runs outside any agent harness and has no terminal to ask on; pass --harness H (munsu harness list shows them)"},
		{"lead harness from an ancestor process", func(f *fixture) {
			f.leadless()
			f.e.Ancestry = func() ([]string, error) { return []string{"/bin/zsh -l", "fakeagent --session x"}, nil }
		}, "t1", ""},
		{"--harness names no adapter", func(f *fixture) { f.harness = "nope" }, "t1", `unknown harness "nope"; list adapters with munsu harness list`},
		{"--harness names an adapter", func(f *fixture) { f.harness = "fake" }, "t1", ""},
		{"config roles harness names no adapter", func(f *fixture) {
			os.WriteFile(f.e.Home.Path("layouts", "duo.yaml"), []byte(strings.Replace(duo, "reviewer: {harness: fake, ", "reviewer: {", 1)), 0o600)
			f.e.Config.Defaults.Roles = map[string]store.Role{"reviewer": {Harness: store.Names{"nope"}}}
		}, "t1", `role reviewer: unknown harness "nope"; list adapters with munsu harness list`},
		{"config roles harness names an adapter", func(f *fixture) {
			os.WriteFile(f.e.Home.Path("layouts", "duo.yaml"), []byte(strings.Replace(duo, "reviewer: {harness: fake, ", "reviewer: {", 1)), 0o600)
			f.e.Config.Defaults.Roles = map[string]store.Role{"reviewer": {Harness: store.Names{"fake"}}}
		}, "t1", ""},
		{"pick with no live pass", func(f *fixture) {
			f.leadless()
			f.pick = func(c []string) (string, error) { return c[0], nil }
			os.WriteFile(f.e.Home.Path("verified.yaml"), nil, 0o600)
		}, "t1", "no installed adapter has a live pass; run munsu harness verify <name>"},
		{"pick among live passes", func(f *fixture) {
			f.leadless()
			f.pick = func(c []string) (string, error) { return c[0], nil }
		}, "t1", ""},
		{"role model on a harness with no model key", func(f *fixture) {
			os.WriteFile(f.e.Home.Path("layouts", "duo.yaml"), []byte(strings.Replace(duo, "prompt: soldier.md", "prompt: soldier.md, model: m1", 1)), 0o600)
		}, "t1", "role soldier: harness fake has no model key"},
		{"role model on a harness with a model key", func(f *fixture) {
			os.WriteFile(f.e.Home.Path("harnesses", "fake.yaml"), []byte(fakeHarness+"model: [--model, \"{model}\"]\n"), 0o600)
			os.WriteFile(f.e.Home.Path("layouts", "duo.yaml"), []byte(strings.Replace(duo, "prompt: soldier.md", "prompt: soldier.md, model: m1", 1)), 0o600)
		}, "t1", ""},
		{"host over max_load", func(f *fixture) { f.load(1, 2, nil) }, "t1", "host_busy: load 2.00 per CPU is over max_load 1; wait for the host to quiet down, then run munsu start t1 again"},
		{"host under max_load", func(f *fixture) { f.load(1, 0.5, nil) }, "t1", ""},
		{"load unreadable with max_load set", func(f *fixture) { f.load(1, 0, errors.New("no sysctl")) }, "t1", "host_busy: the load average is unreadable (no sysctl) and max_load is 1"},
		{"load unreadable with max_load unset", func(f *fixture) { f.load(0, 0, errors.New("no sysctl")) }, "t1", ""},
		{"direct on a detached HEAD", func(f *fixture) { f.e.Config.Defaults.Worktree = ""; git(f.t, f.primary, "checkout", "-q", "--detach") }, "t1",
			"has a detached HEAD, so a direct task has no branch to work on; check out one with git -C"},
		{"direct on a branch", func(f *fixture) { f.e.Config.Defaults.Worktree = ""; git(f.t, f.primary, "switch", "-q", "-c", "feat") }, "t1", ""},
		{"direct whose path is gone", func(f *fixture) { f.e.Config.Defaults.Worktree = ""; os.Rename(f.primary, f.primary+".gone") }, "t1",
			"repo of project p does not exist; fix it with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor, then run the command again"},
		{"direct on an untracked file", func(f *fixture) {
			f.e.Config.Defaults.Worktree = ""
			os.WriteFile(filepath.Join(f.primary, "new.txt"), nil, 0o644)
		}, "t1", "has uncommitted or untracked files, which direct writers would share; commit or remove them"},
		{"direct beside an ignored file", func(f *fixture) {
			f.e.Config.Defaults.Worktree = ""
			os.WriteFile(filepath.Join(f.primary, ".git", "info", "exclude"), []byte("new.txt\n"), 0o644)
			os.WriteFile(filepath.Join(f.primary, "new.txt"), nil, 0o644)
		}, "t1", ""},
		{"direct beside a direct task", func(f *fixture) { f.e.Config.Defaults.Worktree = ""; f.mustStart("t2") }, "t1",
			"task t2 already has a direct writer in the primary"},
		{"direct beside a git-worktree task", func(f *fixture) { f.mustStart("t2"); f.e.Config.Defaults.Worktree = "" }, "t1", ""},
		{"direct beside a half-made task dir", func(f *fixture) { f.e.Config.Defaults.Worktree = ""; os.MkdirAll(f.e.Home.Path("tasks", "t2"), 0o700) }, "t1", ""},
		{"prompts file missing", func(f *fixture) {
			f.e.Config.Prompts = []store.Prompt{{File: "rules.md", Roles: []string{"reviewer"}}}
		}, "t1", ".munsu/prompts/; add it there, or drop it from prompts with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor"},
		{"--layout names no layout", func(f *fixture) { f.layout = "nosuch" }, "t1", `--layout: no layout "nosuch" in `},
		{"project layout names no layout", func(f *fixture) { p := f.e.Config.Projects["p"]; p.Layout = "nosuch"; f.e.Config.Projects["p"] = p }, "t1",
			`projects.p.layout in config.yaml: no layout "nosuch" in `},
		{"defaults layout names no layout", func(f *fixture) { f.e.Config.Defaults.Layout = "nosuch" }, "t1", `defaults.layout in config.yaml: no layout "nosuch" in `},
		{"project layout a user layout over a defaults layout that names none", func(f *fixture) {
			f.e.Config.Defaults.Layout = "nosuch"
			p := f.e.Config.Projects["p"]
			p.Layout = "duo"
			f.e.Config.Projects["p"] = p
		}, "t1", ""},
		{"prompts file present", func(f *fixture) {
			f.e.Config.Prompts = []store.Prompt{{File: "rules.md", Roles: []string{"reviewer"}}}
			os.MkdirAll(f.e.Home.Path("prompts"), 0o700)
			os.WriteFile(f.e.Home.Path("prompts", "rules.md"), []byte("rules"), 0o600)
		}, "t1", ""},
	} {
		for _, dry := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/dry=%v", tc.name, dry), func(t *testing.T) {
				f := newFixture(t)
				tc.setup(f)
				_, err := Start(f.e, StartOpts{ID: tc.id, Brief: "do it", Project: f.project, DryRun: dry, Harness: f.harness, Layout: f.layout, Pick: f.pick})
				// start hooks run on creation only, so a dry run never meets their refusal.
				wantErr := tc.err
				if dry && tc.name == "start hook refuses" {
					wantErr = ""
				}
				want(t, err, wantErr)
				// The host's own refusal reaches the Human whole, with no prefix or second step.
				if tc.name == "host missing" && err.Error() != wantErr {
					t.Fatalf("err %q, want exactly %q", err, wantErr)
				}
				if tc.name == "task exists" || tc.name == "stray dir at the id" {
					return
				}
				// A refusal or a dry run writes nothing: no task dir, tree or branch.
				_, terr := os.Lstat(f.e.Home.Path("tasks", tc.id))
				_, rerr := os.Lstat(f.e.Home.Path("trees", tc.id))
				out, _ := exec.Command("git", "-C", f.primary, "branch", "--list", "munsu/"+tc.id+"-soldier-1").Output()
				if made := terr == nil || rerr == nil || len(out) > 0; made != (wantErr == "" && !dry) {
					t.Fatalf("task dir %v, tree %v, branch %q after err %v dry %v", terr, rerr, out, err, dry)
				}
			})
		}
	}
}

// TestStartWaitsForCreate: a start of an id whose dir a create holds waits for that create;
// a finished one resumes, and a dir still without task.yaml is then a stray.
func TestStartWaitsForCreate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		finished bool
		err      string
	}{
		{"create finishes", true, ""},
		{"create leaves no task.yaml", false, "tasks/t1 is not a task, so task t1 cannot start there; munsu doctor names the step"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tk := f.mustStart("t1")
			yml := filepath.Join(tk.dir, "task.yaml")
			os.Rename(yml, yml+".x")
			lk, err := store.LockTasks(f.e.Home, []string{"t1"})
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				time.Sleep(300 * time.Millisecond)
				if tc.finished {
					os.Rename(yml+".x", yml)
				}
				lk.Unlock()
			}()
			_, err = Start(f.e, StartOpts{ID: "t1"})
			<-done
			want(t, err, tc.err)
		})
	}
}

// TestSpawningOnlyWhileStartSpawns: a create and a resume read Spawning through each seat spawn
// and drop it on return; a resume reads it from its lead's adoption, before it saves the task,
// and a create adopts before its task exists. A restart's spawn, under the same task flock, never
// reads it.
func TestSpawningOnlyWhileStartSpawns(t *testing.T) {
	f := newFixture(t)
	var got []string
	f.host.spawning = func(tag string) { got = append(got, fmt.Sprint(tag, " ", Spawning(f.e.Home, "t1"))) }
	f.host.adopting = func() { got = append(got, fmt.Sprint("adopt ", Spawning(f.e.Home, "t1"))) }
	f.mustStart("t1")
	after := []bool{Spawning(f.e.Home, "t1")}
	f.host.state["t1/soldier-1"] = pane.Dead
	if _, err := Start(f.e, StartOpts{ID: "t1"}); err != nil {
		t.Fatal(err)
	}
	after = append(after, Spawning(f.e.Home, "t1"))
	if err := Restart(f.e, "t1", "soldier-1", false, "", ""); err != nil {
		t.Fatal(err)
	}
	if want := []string{"adopt false", "t1/soldier-1 true", "adopt true", "t1/soldier-1 true", "t1/soldier-1 false"}; !slices.Equal(got, want) || slices.Contains(after, true) {
		t.Fatalf("spawns %q, after create and resume %v; want %q, none after", got, after, want)
	}
}

// TestReaderOptIn is the reader pair of the §2 opt-in: start, dry run or not, refuses a layout
// whose reader lacks the per-role opt-in before anything is written, never on the project's
// fence: off alone, and a round open refuses a reader whose opt-in went after the start.
func TestReaderOptIn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		roles   map[string]string
		roleOff bool
		isoOff  bool
		// dropped removes the opt-in after the start, so only the round open meets it.
		dropped bool
		err     string
	}{
		{"no per-role opt-in", nil, false, false, false, "reader role reviewer would run unfenced with full credentials; opt in with munsu init --project p --fence-role reviewer=off"},
		{"isolation plugin disabled, no per-role opt-in", nil, false, true, false, "reader role reviewer would run unfenced"},
		{"project fence_roles off", map[string]string{"reviewer": "off"}, false, false, false, ""},
		{"role fence off", nil, true, false, false, ""},
		{"opt-in dropped after the start", map[string]string{"reviewer": "off"}, false, false, true, "reader role reviewer would run unfenced"},
	} {
		for _, dry := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/dry=%v", tc.name, dry), func(t *testing.T) {
				f := newFixture(t)
				if tc.isoOff {
					f.fakePlugin("fence", isoManifest, nil)
					f.e.Plugins.Disable("fence", "")
				}
				p := f.e.Config.Projects["p"]
				p.FenceRoles = tc.roles
				f.e.Config.Projects["p"] = p
				if tc.roleOff {
					os.WriteFile(f.e.Home.Path("layouts", "duo.yaml"), []byte(strings.Replace(duo, "prompt: reviewer.md", "prompt: reviewer.md, fence: \"off\"", 1)), 0o600)
				}
				tk, err := Start(f.e, StartOpts{ID: "t1", Brief: "do it", Project: "p", DryRun: dry})
				if !tc.dropped {
					want(t, err, tc.err)
				} else if err != nil {
					t.Fatal(err)
				}
				if _, terr := os.Lstat(f.e.Home.Path("tasks", "t1")); (terr == nil) != (err == nil && !dry) {
					t.Fatalf("task dir %v after err %v dry %v", terr, err, dry)
				}
				if err != nil || dry {
					return
				}
				if tc.dropped {
					f.e.Config.Projects["p"] = store.Project{Path: f.primary, Fence: "off"}
				}
				f.work(tk)
				_, _, err = Review(f.e, "t1", "")
				want(t, err, map[bool]string{true: tc.err}[tc.dropped])
				if rs, _ := tk.Rounds(); (len(rs) == 0) != tc.dropped {
					t.Fatalf("rounds %v after %v", rs, err)
				}
			})
		}
	}
}

// TestSeatHerdrSocket: the seat env carries <tmp>/herdr.sock whatever the spawner's
// HERDR_SOCKET_PATH is, even when the adapter passes it through or sets another; the
// isolation context's SocketDirs hold the spawner socket's dir only when it is set.
func TestSeatHerdrSocket(t *testing.T) {
	tmuxDir := filepath.Join("/spawner/tmux", fmt.Sprintf("tmux-%d", os.Getuid()))
	for _, c := range []struct {
		name, spawner string
		dirs          func(tmp string) []string
	}{
		{"spawner socket set", "/spawner/herdr/herdr.sock", func(tmp string) []string { return []string{tmp, tmuxDir, "/spawner/herdr"} }},
		{"spawner socket unset", "", func(tmp string) []string { return []string{tmp, tmuxDir} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			t.Setenv("TMUX_TMPDIR", "/spawner/tmux")
			t.Setenv("HERDR_SOCKET_PATH", c.spawner)
			os.WriteFile(f.e.Home.Path("harnesses", "fake.yaml"),
				[]byte(strings.Replace(fakeHarness, "env: {", "env_pass: [HERDR_SOCKET_PATH]\nenv: {HERDR_SOCKET_PATH: /adapter/herdr.sock, ", 1)), 0o600)
			dir := f.fakePlugin("probe", "hooks: [seat_probe]", nil)
			tk := f.mustStart("t1")
			s, _ := tk.seat("soldier-1")
			if got, want := f.execs["soldier-1"].env["HERDR_SOCKET_PATH"], filepath.Join(s.Tmp, "herdr.sock"); got != want {
				t.Errorf("seat HERDR_SOCKET_PATH %q, want %q", got, want)
			}
			var probe struct{ Context plugin.IsolationContext }
			data, _ := os.ReadFile(filepath.Join(dir, "seat_probe.in"))
			json.Unmarshal(data, &probe)
			if want := c.dirs(s.Tmp); !slices.Equal(probe.Context.SocketDirs, want) {
				t.Errorf("SocketDirs %q, want %q", probe.Context.SocketDirs, want)
			}
		})
	}
}

// TestStartBriefProtocol: a brief that starts with the protocol, as a council's recorded
// brief.md does, gets it once; any other brief is kept whole after it.
func TestStartBriefProtocol(t *testing.T) {
	for _, tc := range []struct{ name, brief, want string }{
		{"starts with the protocol", protocol + "do it", protocol + "do it\n"},
		{"does not start with it", " " + protocol + "do it", protocol + " " + protocol + "do it\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tk, err := Start(f.e, StartOpts{ID: "t1", Brief: tc.brief, Project: f.project})
			if err != nil {
				t.Fatal(err)
			}
			if b, _ := os.ReadFile(filepath.Join(tk.dir, "brief.md")); string(b) != tc.want {
				t.Fatalf("brief.md %q, want %q", b, tc.want)
			}
		})
	}
}

func TestStartWritesTaskAndSpawnsWriter(t *testing.T) {
	f := newFixture(t)
	dir := f.fakePlugin("data", "hooks: [start, spawn_wrap, seat_probe]", map[string]string{
		"start":      `{"ok":true,"plugin_data":{"pr":7}}`,
		"spawn_wrap": `{"ok":true,"env":{"PLUGIN_X":"1"},"gitconfig":[{"key":"url.https://x/.insteadOf","value":"git@x:"}]}`})
	// A relative entry and a seat-writable entry holding a planted harness binary.
	planted := f.e.Home.Path("trees", "planted")
	os.MkdirAll(planted, 0o700)
	os.WriteFile(filepath.Join(planted, "fakeagent"), []byte("#!/bin/sh\n"), 0o700)
	t.Setenv("PATH", ".:"+planted+":"+os.Getenv("PATH"))
	tk := f.mustStart("t1")
	got, err := Load(f.e, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if got.UUID != tk.UUID || got.Lead != "lead:%1" || got.BaseBranch != "main" || got.BaseSha != git(t, f.primary, "rev-parse", "main") ||
		!slices.Equal(got.Plugins, []string{"data"}) || got.PluginData["data"].(map[string]any)["pr"] != 7 || got.Layout.Roles["reviewer"].Count != 2 {
		t.Fatalf("task.yaml %+v", got)
	}
	brief, _ := os.ReadFile(filepath.Join(tk.dir, "brief.md"))
	if !strings.HasPrefix(string(brief), protocol) || !strings.HasSuffix(string(brief), "do it\n") {
		t.Fatalf("brief.md %q", brief)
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
	// seat_probe sees the composed env, after the seat gitconfig exists (the fake refuses
	// otherwise), and its result is recorded.
	var probeIn struct{ Context plugin.IsolationContext }
	data, _ := os.ReadFile(filepath.Join(dir, "seat_probe.in"))
	json.Unmarshal(data, &probeIn)
	if probeIn.Context.Env["PLUGIN_X"] != "1" || !slices.Equal(s.Probe, []string{"data"}) {
		t.Fatalf("seat_probe env PLUGIN_X %q, seat.yaml probe %v", probeIn.Context.Env["PLUGIN_X"], s.Probe)
	}
	for k, v := range map[string]string{"CLAUDECODE": "", "FOO_TOKEN": "", "PLUGIN_X": "1", "FAKE_ENV": "1", "MUNSU_TASK": "t1", "MUNSU_GEN": "1",
		"MUNSU_BUSY": tk.seatDir("soldier-1", "rw", "busy"), "MUNSU_BRIEF": filepath.Join(tk.dir, "brief.md"), "TMPDIR": s.Tmp, "TMUX_TMPDIR": s.Tmp,
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": tk.seatDir("soldier-1", "gitconfig"), "HOME": os.Getenv("HOME")} {
		if x.env[k] != v {
			t.Errorf("env %s = %q, want %q", k, x.env[k], v)
		}
	}
	// The core env spawn_wrap saw is exactly what exec-seat ran with, minus the plugin's keys.
	var in struct{ Context plugin.IsolationContext }
	data, _ = os.ReadFile(filepath.Join(dir, "spawn_wrap.in"))
	json.Unmarshal(data, &in)
	delete(x.env, "PLUGIN_X")
	if len(in.Context.Env) != len(x.env) {
		t.Fatalf("spawn_wrap env has %d keys, exec env %d", len(in.Context.Env), len(x.env))
	}
	for k, v := range x.env {
		if in.Context.Env[k] != v {
			t.Errorf("spawn_wrap env %s = %q, exec %q", k, in.Context.Env[k], v)
		}
	}
	for k, v := range map[string]string{"user.name": "Human", "alias.co": "checkout", "credential.helper": "", "gc.auto": "0", "url.https://x/.insteadof": "git@x:"} {
		if got := git(t, f.primary, "config", "-f", tk.seatDir("soldier-1", "gitconfig"), "--get", k); got != v {
			t.Errorf("gitconfig %s = %q, want %q", k, got, v)
		}
	}
	if out, _ := exec.Command("git", "config", "-f", tk.seatDir("soldier-1", "gitconfig"), "--get", "core.editor").Output(); len(out) != 0 {
		t.Errorf("gitconfig carries core.editor %q", out)
	}
	// A seat.yaml wrap env that names a core key never overrides the core env.
	s.Wrap.Env = map[string]string{"HOME": "/elsewhere", "PLUGIN_X": "2"}
	store.WriteYAML(tk.seatDir("soldier-1", "seat.yaml"), s)
	if err := ExecSeat(f.e, "t1", "soldier-1"); err != nil || f.execs["soldier-1"].env["HOME"] != os.Getenv("HOME") || f.execs["soldier-1"].env["PLUGIN_X"] != "2" {
		t.Fatalf("exec env %v: %v", f.execs["soldier-1"].env, err)
	}
}

func TestExecSeatRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *fixture)
		err   string
	}{
		{"watch.probe cannot be created", func(f *fixture) { os.Mkdir(f.e.Home.Path("watch.probe"), 0o700) }, "exec-seat refuses to run inside a fence: cannot create"},
		{"watch.probe exists", func(f *fixture) { os.WriteFile(f.e.Home.Path("watch.probe"), nil, 0o600) }, ""},
		{"harness command not installed", func(f *fixture) { os.Remove(filepath.Join(filepath.Dir(f.primary), "bin", "fakeagent")) },
			"seat t1/soldier-1 cannot run fakeagent, which is not an executable on the filtered PATH; install it, then run munsu restart t1/soldier-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.mustStart("t1")
			os.Remove(f.e.Home.Path("watch.probe"))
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
// process lives; once it has exited (a dead pane reads pid 0) the spawn stands, for the
// watcher to report the exit. A live pane with no ident is asked about at most every
// panePoll until identWait ends; an ident found is checked against a fresh ask, so an earlier
// host error does not fail a seat that runs.
func TestSpawnChecksIdentAgainstPanePID(t *testing.T) {
	for _, tc := range []struct {
		name         string
		pid          int
		gone, silent bool
		flaky        int
		err          string
	}{
		{"pane pid differs", 1, false, false, 0, "ident pid"},
		{"pane pid matches", os.Getpid(), false, false, 0, ""},
		{"pane pid matches after a host error", os.Getpid(), false, false, 1, ""},
		{"seat process exited before the check", 0, true, false, 0, ""},
		{"live pane that writes no ident", os.Getpid(), false, true, 0, "seat t1/soldier-1 wrote no ident within 1.1s; look with munsu attach t1/soldier-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.host.pid, f.host.silent, f.host.flaky = tc.pid, tc.silent, tc.flaky
			if tc.silent {
				identWait = 1100 * time.Millisecond
			}
			if tc.gone {
				exec := execve
				execve = func(bin string, argv, env []string) error {
					probe = func(int) (pane.Ident, error) { return pane.Ident{}, pane.ErrNoProcess }
					return exec(bin, argv, env)
				}
			}
			_, err := f.start("t1")
			want(t, err, tc.err)
			if tc.silent && f.host.asked > 3 {
				t.Fatalf("the pane was asked about %d times in 1.1s", f.host.asked)
			}
		})
	}
}

func TestReviewRounds(t *testing.T) {
	f := newFixture(t)
	dir := f.fakePlugin("deny", "hooks: [spawn_wrap]", nil)
	tk := f.mustStart("t1")
	s, _ := tk.seat("soldier-1")
	os.WriteFile(filepath.Join(s.Tree.Path, "b.txt"), []byte("b\n"), 0o644)
	git(t, s.Tree.Path, "add", "b.txt")
	git(t, s.Tree.Path, "commit", "-q", "-m", "b")
	sha := git(t, s.Tree.Path, "rev-parse", "HEAD")
	for n := 1; n <= 2; n++ {
		if got, _, err := Review(f.e, "t1", ""); err != nil || got != n {
			t.Fatalf("round %d: %d, %v", n, got, err)
		}
	}
	// The first reader of a round denies reads of every other seat, its sibling spawned after it
	// included, and of the home's secrets; never of its own seat.
	all, _ := os.ReadFile(filepath.Join(dir, "spawn_wrap.all"))
	var first plugin.IsolationContext
	for _, line := range strings.Split(string(all), "\n") {
		var in struct{ Context plugin.IsolationContext }
		if json.Unmarshal([]byte(line), &in) == nil && in.Context.Seat == "reviewer-1.r1" {
			first = in.Context
			break
		}
	}
	deny := []string{f.e.Home.Path("secrets")}
	for _, tc := range []struct {
		seat   string
		denied bool
	}{
		{"lead", true},
		{"soldier-1", true},
		{"reviewer-2.r1", true},
		{"reviewer-1.r1", false},
	} {
		for _, d := range []string{"cfg", "inbox", "work", "files"} {
			p := tk.seatDir(tc.seat, d)
			if slices.Contains(first.DenyRead, p) != tc.denied {
				t.Fatalf("reviewer-1.r1 deny_read %v: %s denied %v", first.DenyRead, p, !tc.denied)
			}
			if tc.denied {
				deny = append(deny, p)
			}
		}
	}
	if !slices.Equal(slices.Sorted(slices.Values(first.DenyRead)), slices.Sorted(slices.Values(deny))) {
		t.Fatalf("reviewer-1.r1 deny_read %v, want %v", first.DenyRead, deny)
	}
	rs, _ := tk.Rounds()
	if len(rs) != 2 || rs[0] != (Round{1, sha, "STALLED"}) || rs[1] != (Round{2, sha, ""}) {
		t.Fatalf("rounds %+v", rs)
	}
	if !slices.Equal(f.host.killed, []string{"t1/reviewer-1.r1", "t1/reviewer-2.r1"}) {
		t.Fatalf("killed %v", f.host.killed)
	}
	if last, _ := os.ReadFile(tk.seatDir("reviewer-1.r1", "last.txt")); string(last) != "last screen\n" {
		t.Fatalf("screen not saved: %q", last)
	}
	for _, r := range []string{"reviewer-1.r1", "reviewer-2.r1"} {
		if _, err := os.Stat(f.e.Home.Path("trees", "t1", r)); !os.IsNotExist(err) || strings.Contains(git(t, f.primary, "worktree", "list"), r) {
			t.Fatalf("round 1 tree %s kept: %v", r, err)
		}
	}
	rd, _ := tk.seat("reviewer-2.r2")
	if git(t, rd.Tree.Path, "rev-parse", "HEAD") != sha || rd.Tree.CommonDir != s.Tree.CommonDir || rd.Provider != "git-worktree" {
		t.Fatalf("reader tree %+v", rd)
	}
}

// TestReviewRefusals: a layout without a hand-in seat has nothing to open a round on, and the
// refusal says how its task ends: a council when the lead reads its notice. A hand-in head still
// at the base sha opens nothing; one commit past it opens a round before any done.
func TestReviewRefusals(t *testing.T) {
	scout := "name: board\nroles:\n  scout: {harness: fake, count: 1, access: read, prompt: reviewer.md}\n"
	for _, tc := range []struct {
		name, layout string
		roles        map[string]string
		work         bool
		err          string
	}{
		{"a council", board, map[string]string{"advisor": "off"}, false, "task t1 has no hand-in seat to review; a council ends once the lead has read its notice: run munsu inbox t1, or end it now with munsu stop t1"},
		{"readers only", scout, map[string]string{"scout": "off"}, false, "task t1 has no hand-in seat to review; end the task with munsu stop t1"},
		{"hand-in head at the base sha", duo, map[string]string{"reviewer": "off"}, false, "the head of t1/soldier-1 is still the task's base sha %s, so there is nothing to review; have it commit its work (munsu send t1/soldier-1 TEXT), then run munsu review t1 again"},
		{"hand-in head committed before done", duo, map[string]string{"reviewer": "off"}, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			os.WriteFile(f.e.Home.Path("layouts", "board.yaml"), []byte(tc.layout), 0o600)
			p := f.e.Config.Projects["p"]
			p.FenceRoles = tc.roles
			f.e.Config.Projects["p"] = p
			tk, err := Start(f.e, StartOpts{ID: "t1", Brief: "which way?", Project: "p", Layout: "board"})
			if err != nil {
				t.Fatal(err)
			}
			if tc.work {
				f.work(tk)
			}
			before, _ := tk.Rounds()
			spawned := len(f.host.spawned)
			_, _, err = Review(f.e, "t1", "")
			want(t, err, strings.ReplaceAll(tc.err, "%s", tk.BaseSha))
			if rs, _ := tk.Rounds(); len(rs) != len(before)+map[bool]int{true: 1}[tc.err == ""] || tc.err != "" && len(f.host.spawned) != spawned {
				t.Fatalf("rounds %v, spawned %v", rs, f.host.spawned[spawned:])
			}
		})
	}
}

func TestResume(t *testing.T) {
	f := newFixture(t)
	tk := f.mustStart("t1")
	f.work(tk)
	if _, _, err := Review(f.e, "t1", ""); err != nil {
		t.Fatal(err)
	}
	w, _ := tk.seat("soldier-1")
	old := filepath.Join(w.Tree.GitDir, "index.lock")
	os.WriteFile(old, nil, 0o600)
	os.Chtimes(old, time.Unix(1e9, 0), time.Unix(1e9, 0))
	fresh := filepath.Join(w.Tree.GitDir, "HEAD.lock")
	os.WriteFile(fresh, nil, 0o600)
	os.Chtimes(fresh, time.Now().Add(time.Hour), time.Now().Add(time.Hour))
	r1, _ := tk.seat("reviewer-1.r1")
	os.WriteFile(filepath.Join(r1.Tree.Path, "planted"), nil, 0o600)
	os.WriteFile(tk.seatDir("reviewer-2.r1", "verdict"), []byte("PASS\n"), 0o600)

	f.host.state = map[string]pane.State{"t1/soldier-1": pane.Dead, "t1/reviewer-1.r1": pane.Dead, "t1/reviewer-2.r1": pane.Dead}
	f.host.spawned, f.host.lead = nil, "lead:%9"
	if _, err := Start(f.e, StartOpts{ID: "t1"}); err != nil {
		t.Fatal(err)
	}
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
	if got, _ := Load(f.e, "t1"); got.Lead != "lead:%9" {
		t.Fatalf("lead not rebound: %s", got.Lead)
	}

	f.host.spawned = nil
	f.host.state["t1/reviewer-1.r1"] = pane.Unknown
	f.host.state["t1/soldier-1"] = pane.Dead
	w2.Attention = "trust_gate"
	store.WriteYAML(tk.seatDir("soldier-1", "seat.yaml"), w2)
	_, err := Start(f.e, StartOpts{ID: "t1"})
	want(t, err, "seat t1/reviewer-1.r1: state unknown; not respawned")
	if len(f.host.spawned) != 0 {
		t.Fatalf("respawned %v; attention and unknown seats wait", f.host.spawned)
	}

	f.host.state = map[string]pane.State{"t1/soldier-1": pane.Alive, "t1/reviewer-1.r1": pane.Alive}
	w2.Attention = ""
	store.WriteYAML(tk.seatDir("soldier-1", "seat.yaml"), w2)
	if _, err := Start(f.e, StartOpts{ID: "t1"}); err != nil || len(f.host.spawned) != 0 {
		t.Fatalf("alive seats respawned %v: %v", f.host.spawned, err)
	}
}

// withSessionDir gives harness a session_dir and makes soldier-1's session dir, holding
// file unless file is empty.
func withSessionDir(harness, file string) func(f *fixture, tk *Task) {
	return func(f *fixture, tk *Task) {
		p := f.e.Home.Path("harnesses", harness+".yaml")
		y, _ := os.ReadFile(p)
		os.WriteFile(p, append(y, "session_dir: \"{cfg}/sessions\"\n"...), 0o600)
		dir := tk.seatDir("soldier-1", "cfg", "sessions")
		os.MkdirAll(dir, 0o700)
		if file != "" {
			os.WriteFile(filepath.Join(dir, file), nil, 0o600)
		}
	}
}

// TestResumeRefusals holds one blocking row and its nearest valid row per resume refusal. A
// refusal spawns nothing.
func TestResumeRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *fixture, tk *Task)
		err   string
	}{
		{"corrupt object store", func(f *fixture, _ *Task) {
			os.RemoveAll(filepath.Join(f.primary, ".git", "objects"))
			os.MkdirAll(filepath.Join(f.primary, ".git", "objects"), 0o755)
		}, "tree failed adoption"},
		{"intact tree", func(*fixture, *Task) {}, ""},
		{"git-worktree tree, primary gone", func(f *fixture, _ *Task) { os.Rename(f.primary, f.primary+".gone") },
			"repo does not exist; nothing deleted; fix the path of project p with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor"},
		{"direct tree, primary gone", func(f *fixture, _ *Task) { os.Rename(f.primary, f.primary+".gone") },
			"repo of project p does not exist; fix it with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor, then run the command again"},
		{"direct tree, primary intact", func(*fixture, *Task) {}, ""},
		{"session dir with no session file", withSessionDir("fake", ""), "no session file to resume; start it fresh with munsu restart t1/soldier-1 --fresh"},
		{"session dir with a session file", withSessionDir("fake", "s.jsonl"), ""},
		{"role with no harness in layout.yaml", func(_ *fixture, tk *Task) {
			r := tk.Layout.Roles["soldier"]
			r.Harness = nil
			tk.Layout.Roles["soldier"] = r
			store.WriteYAML(filepath.Join(tk.dir, "layout.yaml"), tk.Layout)
			s, _ := tk.seat("soldier-1")
			s.Harness = ""
			store.WriteYAML(tk.seatDir("soldier-1", "seat.yaml"), s)
		}, "seat t1/soldier-1: role soldier has no harness in tasks/t1/layout.yaml; not respawned: set one there, or munsu stop t1"},
		{"role with no harness in layout.yaml, seat records one", func(_ *fixture, tk *Task) {
			r := tk.Layout.Roles["soldier"]
			r.Harness = nil
			tk.Layout.Roles["soldier"] = r
			store.WriteYAML(filepath.Join(tk.dir, "layout.yaml"), tk.Layout)
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if strings.HasPrefix(tc.name, "direct") {
				f.e.Config.Defaults.Worktree = ""
			}
			tk := f.mustStart("t1")
			tc.setup(f, tk)
			f.host.state["t1/soldier-1"] = pane.Dead
			f.host.spawned = nil
			_, err := Start(f.e, StartOpts{ID: tk.ID})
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
	for _, tc := range []struct{ name, id, err string }{
		{"task.yaml holds another id", "verify-00000002", "no task verify-00000002: HOME/verify/task holds task verify-00000001; the seat that asked outlived its task, so end it"},
		{"task.yaml holds the id", "verify-00000001", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			dir := f.e.Home.Path("verify", "task")
			in := filepath.Join(dir, "seats", "soldier-1", "inbox")
			os.MkdirAll(in, 0o700)
			os.WriteFile(filepath.Join(dir, "task.yaml"), []byte("id: verify-00000001\nproject: p\n"), 0o600)
			os.WriteFile(filepath.Join(dir, "layout.yaml"), []byte(duo), 0o600)
			os.WriteFile(filepath.Join(in, "m1"), []byte("from: munsu\n\nnotice"), 0o600)
			e := f.e
			e.Task, e.Seat = tc.id, "soldier-1"
			msgs, err := Inbox(e, "", false)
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

// TestDone holds one blocking row and its nearest valid row per munsu done refusal: the
// hand-in seat at the base sha, and a read seat's second verdict.
func TestDone(t *testing.T) {
	commit := func(t *testing.T, _ *fixture, tree string) {
		os.WriteFile(filepath.Join(tree, "b.txt"), nil, 0o644)
		git(t, tree, "add", "b.txt")
		git(t, tree, "commit", "-q", "-m", "b")
	}
	doneAs := func(seat, verdict, body string) func(*testing.T, *fixture, string) {
		return func(t *testing.T, f *fixture, _ string) {
			e := f.e
			e.Task, e.Seat = "t1", seat
			if err := Done(e, verdict, []byte(body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	recorded := func(seat, line string) func(*testing.T, *fixture, string) {
		return func(t *testing.T, f *fixture, _ string) {
			if err := os.WriteFile(f.e.Home.Path("tasks", "t1", "seats", seat, "verdict"), []byte(line), 0o600); err != nil {
				t.Fatal(err)
			}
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
		{"body over 256 KiB", "soldier-1", "", MaxBody + 1, nil, "over the 256 KiB cap; shorten it, or write it to a file"},
		{"body at the cap", "soldier-1", "", MaxBody, commit, ""},
		{"writer tree without git", "soldier-1", "", 10, func(_ *testing.T, _ *fixture, tree string) { os.Remove(filepath.Join(tree, ".git")) },
			"is not a git checkout (git rev-parse --git-dir: fatal: not a git repository (or any of the parent directories): .git), so there is nothing to hand in; tell the lead with munsu send lead TEXT"},
		{"writer without git on the filtered PATH", "soldier-1", "", 10, func(t *testing.T, _ *fixture, _ string) { t.Setenv("PATH", t.TempDir()) },
			"git not found on the filtered PATH, so munsu cannot read your tree's commit; put git on PATH outside the seat's writable dirs, or tell the lead with munsu send lead TEXT"},
		{"writer tree gone", "soldier-1", "", 10, func(_ *testing.T, _ *fixture, tree string) { os.RemoveAll(tree) },
			"/soldier-1 no longer exists, so there is nothing to hand in; tell the lead with munsu send lead TEXT"},
		{"writer tree without a commit", "soldier-1", "", 10, func(_ *testing.T, _ *fixture, tree string) {
			exec.Command("git", "-C", tree, "checkout", "-q", "--orphan", "empty").Run()
		},
			"/soldier-1 has no commit yet; commit your work there, then run munsu done again"},
		{"hand-in seat at the base sha", "soldier-1", "", 10, nil, "is the task's base sha, so there is nothing to review; commit your work, then run munsu done again, or tell the lead with munsu send lead TEXT"},
		{"hand-in seat past the base sha", "soldier-1", "", 10, commit, ""},
		{"hand-in seat at the latest round's sha", "soldier-1", "", 10, func(t *testing.T, f *fixture, tree string) {
			commit(t, f, tree)
			if _, _, err := Review(f.e, "t1", ""); err != nil {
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
		{"reader's verdict already recorded", "reviewer-1.r1", "FAIL", 10, recorded("reviewer-1.r1", "PASS req1\n"),
			"seat reviewer-1.r1 already gave its verdict for round 1, and a reader's first verdict is final; tell the lead anything more with munsu send lead TEXT"},
		{"reader's verdict while a hand-written done without one waits", "reviewer-1.r1", "FAIL", 10, func(t *testing.T, f *fixture, _ string) {
			if err := store.WriteYAML(f.e.Home.Path("tasks", "t1", "seats", "reviewer-1.r1", "rw", "done"), Handin{Body: "one"}); err != nil {
				t.Fatal(err)
			}
		}, "your verdict waits for the watcher, and a reader's first verdict is final; tell the lead anything more with munsu send lead TEXT"},
		{"reader recorded absent", "reviewer-1.r1", "PASS", 10, recorded("reviewer-1.r1", "ABSENT superseded by round 2\n"),
			"seat reviewer-1.r1 was recorded absent for round 1 (superseded by round 2), so a verdict now is ignored; tell the lead with munsu send lead TEXT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			var tk *Task
			var err error
			os.WriteFile(f.e.Home.Path("layouts", "trio.yaml"), []byte(trio), 0o600)
			layout := map[string]string{"captain-1": "stand", "helper-1": "trio"}[tc.seat]
			if tk, err = Start(f.e, StartOpts{ID: "t1", Brief: "do it", Project: "p", Layout: layout}); err == nil && strings.Contains(tc.seat, ".r") {
				f.work(tk)
				_, _, err = Review(f.e, "t1", "")
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.setup != nil {
				s, _ := tk.seat(tc.seat)
				tc.setup(t, f, s.Tree.Path)
			}
			e := f.e
			e.Task, e.Seat = "t1", tc.seat
			before, _ := os.ReadFile(tk.seatDir(tc.seat, "rw", "done"))
			err = Done(e, tc.verdict, []byte(strings.Repeat("x", tc.size)))
			want(t, err, tc.err)
			after, _ := os.ReadFile(tk.seatDir(tc.seat, "rw", "done"))
			if tc.err != "" {
				if tc.seat != "" && string(after) != string(before) {
					t.Fatalf("rw/done changed on a refusal: %q, was %q", after, before)
				}
				return
			}
			var h Handin
			rerr := store.ReadYAML(tk.seatDir(tc.seat, "rw", "done"), 1<<20, &h)
			s, _ := tk.seat(tc.seat)
			wantSha := ""
			if _, r, _ := tk.role(tc.seat); r.Access == "write" {
				wantSha = git(t, s.Tree.Path, "rev-parse", "HEAD")
			}
			if rerr != nil || h.Verdict != tc.verdict || h.Sha != wantSha || len(h.Body) != tc.size {
				t.Fatalf("rw/done %v %+v", rerr, h)
			}
		})
	}
}

func TestRounds(t *testing.T) {
	f := newFixture(t)
	tk := f.mustStart("t1")
	os.WriteFile(filepath.Join(tk.dir, "round"), []byte("1 aa open\n1 aa FAIL\n1 aa PASS\n3 cc open\n2 bb open\n2 bb STALLED\n3 cc open\n"), 0o600)
	rs, _ := tk.Rounds()
	if want := []Round{{1, "aa", "FAIL"}, {2, "bb", "STALLED"}, {3, "cc", ""}}; !slices.Equal(rs, want) {
		t.Fatalf("rounds %+v", rs)
	}
	if r, ok := tk.CurrentRound(); !ok || r.N != 3 {
		t.Fatalf("open round %+v %v", r, ok)
	}
}

const isoManifest = "isolation: true\nhooks: [spawn_wrap, seat_probe]\nlevels: [standard, strict]"

// TestIsolationOptIn is the quarantine pair plus the §9 level: a Human-disabled isolation
// plugin is the writers' opt-in, a quarantined one refuses, and an active one gets its level.
func TestIsolationOptIn(t *testing.T) {
	for _, tc := range []struct {
		name, fence string
		setup       func(f *fixture)
		err, warn   string
	}{
		{"isolation plugin quarantined", "", func(f *fixture) {
			dir := f.fakePlugin("fence", isoManifest, nil)
			os.WriteFile(filepath.Join(dir, "run"), []byte(fakeScript+"# changed\n"), 0o700)
		}, "plugin fence spawn_wrap refused", ""},
		{"isolation plugin disabled by the Human", "", func(f *fixture) {
			f.fakePlugin("fence", isoManifest, nil)
			f.e.Plugins.Disable("fence", "")
		}, "", "seat t1/soldier-1 runs unfenced, full credentials"},
		{"isolation plugin disabled for the project", "", func(f *fixture) {
			f.fakePlugin("fence", isoManifest, nil)
			f.e.Plugins.Disable("fence", "p")
		}, "", "runs unfenced, full credentials"},
		{"non-isolation plugin disabled", "", func(f *fixture) {
			f.fakePlugin("gate", "hooks: [start]", nil)
			f.e.Plugins.Disable("gate", "")
		}, "role soldier would run unfenced", ""},
		{"active isolation plugin at the project's level", "strict", func(f *fixture) {
			f.fakePlugin("fence", isoManifest, map[string]string{"spawn_wrap": `{"ok":true,"prefix":["sandbox"],"fenced":true,"level":"strict"}`})
		}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			os.WriteFile(filepath.Join(filepath.Dir(f.primary), "bin", "sandbox"), []byte("#!/bin/sh\n"), 0o700)
			p := f.e.Config.Projects["p"]
			p.Fence = tc.fence
			f.e.Config.Projects["p"] = p
			tc.setup(f)
			_, err := f.start("t1")
			want(t, err, tc.err)
			if got := strings.Join(f.warns, "\n"); !strings.Contains(got, tc.warn) || tc.warn == "" && strings.Contains(got, "unfenced") {
				t.Fatalf("warnings %q, want %q", got, tc.warn)
			}
			if tc.fence == "strict" {
				if x := f.execs["soldier-1"]; len(x.argv) == 0 || x.argv[0] != "sandbox" || filepath.Base(x.bin) != "sandbox" {
					t.Fatalf("wrap prefix not applied: %q %s", x.argv, x.bin)
				}
			}
		})
	}
}

// TestSpawnFailureResumes: a seat refused at spawn, by a plugin or by exec-seat in its pane,
// leaves a live task, returned with an error that names the seat, its cause, a reader's absent
// time and the step: at start the resume, which completes it as a first spawn, never as a
// restart; at restart the restart again, which revives a reader that voted too, which resume
// skips. The screen exec-seat leaves names that restart whichever command spawned the seat, and
// is saved as the seat's last.txt. A pane that closed with exec-seat, as on herdr, says munsu
// could not read why, and leaves no earlier run's screen.
func TestSpawnFailureResumes(t *testing.T) {
	const probed = "keychain open"
	for _, tc := range []struct {
		name, layout, seat, cause string
		closes, restart           bool
	}{
		{"writer", "duo", "soldier-1", strconv.Quote(probed), false, false},
		{"council reader", "board", "advisor-1.r1", strconv.Quote(probed), false, false},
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
			f := newFixture(t)
			os.WriteFile(f.e.Home.Path("layouts", "board.yaml"), []byte(board), 0o600)
			f.e.Config.Projects["p"] = store.Project{Path: f.primary, Fence: "off", FenceRoles: map[string]string{"reviewer": "off", "advisor": "off"}}
			agent := filepath.Join(filepath.Dir(f.primary), "bin", "fakeagent")
			fix := func() { os.WriteFile(agent, []byte("#!/bin/sh\nexit 1\n"), 0o700) }
			if tc.cause == strconv.Quote(probed) {
				dir := f.fakePlugin("probe", "hooks: [seat_probe]", map[string]string{"seat_probe": `{"refuse":"` + probed + `"}`})
				fix = func() { os.Remove(filepath.Join(dir, "seat_probe.out")) }
			} else if !tc.restart {
				os.Remove(agent)
			}
			f.host.closes, f.host.blank = tc.closes, strings.Contains(tc.cause, "screen is empty")
			tk, err := Start(f.e, StartOpts{ID: "t1", Brief: "do it", Project: "p", Layout: tc.layout})
			head, step := "task t1 is live, but t1/"+tc.seat+" did not start: ", "\nfix it, then run munsu start t1, which respawns it"
			if tc.restart {
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(tc.seat, ".r") {
					f.work(tk)
					if _, _, err := Review(f.e, "t1", ""); err != nil {
						t.Fatal(err)
					}
					os.WriteFile(tk.seatDir(tc.seat, "verdict"), []byte("PASS\n"), 0o600)
				}
				os.Remove(agent)
				err, head, step = Restart(f.e, "t1", tc.seat, false, "", ""), "", "\nfix it, then run munsu restart t1/"+tc.seat
			}
			if tk == nil || err == nil {
				t.Fatalf("task %v, err %v", tk, err)
			}
			at := ""
			if fi, rerr := os.Stat(filepath.Join(tk.dir, "round")); tc.layout == "board" && rerr == nil {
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
				last, _ := os.ReadFile(tk.seatDir(tc.seat, "last.txt"))
				if saved := strings.Contains(string(last), "cannot run fakeagent"); saved != strings.Contains(tc.cause, "cannot run fakeagent") || !saved && strings.TrimSpace(string(last)) != "" {
					t.Fatalf("last.txt %q after cause %q", last, tc.cause)
				}
			}
			check(head, step, tk, err)
			if tc.restart {
				fix()
				f.host.spawned = nil
				if err := Restart(f.e, "t1", tc.seat, false, "", ""); err != nil {
					t.Fatal(err)
				}
				if _, ierr := os.Lstat(tk.seatDir(tc.seat, "ident")); !slices.Contains(f.host.spawned, "t1/"+tc.seat) || ierr != nil {
					t.Fatalf("restart again spawned %v, ident %v", f.host.spawned, ierr)
				}
				return
			}
			tk, err = Start(f.e, StartOpts{ID: "t1"})
			check(head, step, tk, err)
			fix()
			f.host.spawned = nil
			if tk, err = Start(f.e, StartOpts{ID: "t1"}); err != nil {
				t.Fatal(err)
			}
			s, _ := tk.seat(tc.seat)
			if x := f.execs[tc.seat]; !slices.Contains(f.host.spawned, "t1/"+tc.seat) || s.Resume || !slices.Equal(x.argv, []string{"fakeagent", "--session", s.Session, "--isolate", firstLine}) {
				t.Fatalf("spawned %v; resumed after a failed first spawn: %+v %q", f.host.spawned, s, x.argv)
			}
		})
	}
}

func TestResumeIdent(t *testing.T) {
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
			f := newFixture(t)
			tk := f.mustStart("t1")
			tc.ident(tk.seatDir("soldier-1", "ident"))
			f.host.spawned = nil
			_, err := Start(f.e, StartOpts{ID: "t1"})
			want(t, err, tc.err)
			if (len(f.host.spawned) == 0) != (tc.err != "") {
				t.Fatalf("spawned %v after %v", f.host.spawned, err)
			}
		})
	}
}

func TestReviewCloneWriter(t *testing.T) {
	f := newFixture(t)
	p := f.e.Config.Projects["p"]
	p.Worktree = "clone"
	f.e.Config.Projects["p"] = p
	tk := f.mustStart("t1")
	s, _ := tk.seat("soldier-1")
	os.WriteFile(filepath.Join(s.Tree.Path, "b.txt"), []byte("b\n"), 0o644)
	git(t, s.Tree.Path, "add", "b.txt")
	git(t, s.Tree.Path, "commit", "-q", "-m", "b")
	if _, _, err := Review(f.e, "t1", ""); err != nil {
		t.Fatal(err)
	}
	rs, _ := tk.Rounds()
	if sha := git(t, s.Tree.Path, "rev-parse", "HEAD"); len(rs) != 1 || rs[0].Sha != sha || git(t, f.primary, "rev-parse", "munsu/t1-soldier-1") != sha {
		t.Fatalf("rounds %+v, want the clone's head", rs)
	}
}

func TestVerifyWarnsOnOtherVersion(t *testing.T) {
	f := newFixture(t)
	os.WriteFile(f.e.Home.Path("verified.yaml"), []byte("rows:\n- {harness: fake, version: \"0.9\", provider: git-worktree, level: \"off\", args: 4938677602d0}\n- {harness: fake, version: \"0.9\", provider: clone, level: \"off\", args: 4938677602d0}\n"), 0o600)
	f.mustStart("t1")
	if !strings.Contains(strings.Join(f.warns, "\n"), "fake 1.0 has no live pass; it passed at another version") {
		t.Fatalf("warnings %q", f.warns)
	}
}

// TestStartWithoutBrief: an id with no task needs a brief, an existing task resumes, and a
// dry run on it only loads.
func TestStartWithoutBrief(t *testing.T) {
	f := newFixture(t)
	_, err := Start(f.e, StartOpts{ID: "t1", Project: "p"})
	want(t, err, "task t1 does not exist; give it a brief with munsu start t1 -m TEXT")
	f.mustStart("t1")
	f.host.spawned, f.host.state["t1/soldier-1"] = nil, pane.Dead
	if tk, err := Start(f.e, StartOpts{ID: "t1", DryRun: true}); err != nil || tk.ID != "t1" || len(f.host.spawned) != 0 {
		t.Fatalf("dry run on an existing task spawned %v: %v", f.host.spawned, err)
	}
	if _, err := Start(f.e, StartOpts{ID: "t1"}); err != nil || len(f.host.spawned) != 1 || strings.Contains(strings.Join(f.warns, "\n"), "--harness") {
		t.Fatalf("resume spawned %v, warned %q: %v", f.host.spawned, f.warns, err)
	}
	if _, err := Start(f.e, StartOpts{ID: "t1", Harness: "fake"}); err != nil || !strings.Contains(strings.Join(f.warns, "\n"), "task t1 exists, so --harness and --layout change nothing") {
		t.Fatalf("resume with --harness warned %q: %v", f.warns, err)
	}
	for _, tc := range []struct{ name, project, warn string }{
		{"no --project", "", ""},
		{"the task's project", "p", ""},
		{"another project", "q", "task t1 is in project p, so --project q changes nothing"},
	} {
		f.warns = nil
		if _, err := Start(f.e, StartOpts{ID: "t1", Project: tc.project}); err != nil || tc.warn != "" && !strings.Contains(strings.Join(f.warns, "\n"), tc.warn) || tc.warn == "" && len(f.warns) != 0 {
			t.Fatalf("%s: resume warned %q: %v", tc.name, f.warns, err)
		}
	}
}

func TestResumeKeepsParent(t *testing.T) {
	f := newFixture(t)
	tk := f.mustStart("t1")
	tk.Parent, tk.Lead = "t0/captain-1", ""
	tk.save()
	f.host.lead, f.host.state["t1/soldier-1"] = "lead:%9", pane.Dead
	if _, err := Start(f.e, StartOpts{ID: "t1"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := Load(f.e, "t1"); got.Parent != "t0/captain-1" || got.Lead != "" {
		t.Fatalf("parent %q lead %q after resume", got.Parent, got.Lead)
	}
}

func TestHarnessCycles(t *testing.T) {
	f := newFixture(t)
	os.WriteFile(f.e.Home.Path("harnesses", "fake2.yaml"), []byte(strings.Replace(fakeHarness, "name: fake", "name: fake2", 1)), 0o600)
	os.WriteFile(f.e.Home.Path("verified.yaml"), []byte("rows:\n- {harness: fake, version: \"1.0\", provider: git-worktree, level: \"off\", args: 4938677602d0}\n- {harness: fake, version: \"1.0\", provider: clone, level: \"off\", args: 4938677602d0}\n- {harness: fake2, version: \"1.0\", provider: git-worktree, level: \"off\", args: 4938677602d0}\n"), 0o600)
	os.WriteFile(f.e.Home.Path("layouts", "duo.yaml"), []byte(strings.Replace(duo, "reviewer: {harness: fake,", "reviewer: {harness: [fake, fake2],", 1)), 0o600)
	tk := f.mustStart("t1")
	f.work(tk)
	if _, _, err := Review(f.e, "t1", ""); err != nil {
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
// --harness that no role takes warns that it changes nothing, naming where the roles' harness is set.
func TestLeadResolution(t *testing.T) {
	const one = "name: one\nstanding: true\nroles:\n  captain: {count: 1, access: none, prompt: soldier.md}\n"
	type source struct {
		name string
		set  func(f *fixture, o *StartOpts, h string)
	}
	sources := []source{
		{"layout", func(f *fixture, _ *StartOpts, h string) {
			os.WriteFile(f.e.Home.Path("layouts", "one.yaml"), []byte(strings.Replace(one, "{count", "{harness: "+h+", count", 1)), 0o600)
		}},
		{"project roles", func(f *fixture, _ *StartOpts, h string) {
			p := f.e.Config.Projects["p"]
			p.Roles = map[string]store.Role{"captain": {Harness: store.Names{h}}}
			f.e.Config.Projects["p"] = p
		}},
		{"defaults roles", func(f *fixture, _ *StartOpts, h string) {
			f.e.Config.Defaults.Roles = map[string]store.Role{"captain": {Harness: store.Names{h}}}
		}},
		{"--harness", func(_ *fixture, o *StartOpts, h string) { o.Harness = h }},
		{"requesting seat", func(_ *fixture, o *StartOpts, h string) { o.seatHarness = h }},
		{"ancestor process", func(f *fixture, _ *StartOpts, h string) {
			f.e.Ancestry = func() ([]string, error) { return []string{"/bin/zsh -l", h + "agent --resume x"}, nil }
		}},
		{"pick", func(_ *fixture, o *StartOpts, h string) {
			o.Pick = func(c []string) (string, error) {
				return h, map[bool]error{false: fmt.Errorf("%s not in %v", h, c)}[slices.Contains(c, h)]
			}
		}},
	}
	for i, src := range sources {
		t.Run(src.name, func(t *testing.T) {
			f := newFixture(t)
			rows := "rows:\n"
			for n := range sources {
				h := fmt.Sprintf("h%d", n)
				adapter := strings.NewReplacer("name: fake", "name: "+h, "fakeagent", h+"agent").Replace(fakeHarness)
				os.WriteFile(f.e.Home.Path("harnesses", h+".yaml"), []byte(adapter), 0o600)
				os.WriteFile(filepath.Join(filepath.Dir(f.primary), "bin", h+"agent"), []byte("#!/bin/sh\nexit 1\n"), 0o700)
				rows += "- {harness: " + h + ", version: \"1.0\", provider: git-worktree, level: \"off\", args: " + argsKey(adapter) + "}\n"
			}
			os.WriteFile(f.e.Home.Path("verified.yaml"), []byte(rows), 0o600)
			os.WriteFile(f.e.Home.Path("layouts", "one.yaml"), []byte(one), 0o600)
			o := StartOpts{ID: "t1", Brief: "do it", Project: "p", Layout: "one"}
			for n := i; n < len(sources); n++ {
				sources[n].set(f, &o, fmt.Sprintf("h%d", n))
			}
			if _, err := Start(f.e, o); err != nil {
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

// TestMissingHarnessNamesRole: a harness that is not installed fails start naming the role; a
// role that took the harness from a fallback also names it, its source and the fix, and a role
// with its own harness names neither.
func TestMissingHarnessNamesRole(t *testing.T) {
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
			f.e.Ancestry = func() ([]string, error) { return []string{"ghostagent --resume x"}, nil }
		}, "role captain has no harness, so it runs ghost (from the agent running munsu): nosuchbin-t3 --version: ", ""},
		{"own harness not installed", strings.Replace(one, "{count", "{harness: ghost, count", 1), func(*fixture, *StartOpts) {},
			"role captain: nosuchbin-t3 --version: ", "has no harness"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			os.WriteFile(f.e.Home.Path("harnesses", "ghost.yaml"), []byte(strings.NewReplacer("name: fake", "name: ghost", "fakeagent", "ghostagent", `[echo, "1.0"]`, "[nosuchbin-t3, --version]").Replace(fakeHarness)), 0o600)
			os.WriteFile(f.e.Home.Path("layouts", "one.yaml"), []byte(tc.layout), 0o600)
			o := StartOpts{ID: "t1", Brief: "do it", Project: "p", Layout: "one"}
			tc.set(f, &o)
			_, err := Start(f.e, o)
			want(t, err, tc.err)
			if tc.not != "" && strings.Contains(err.Error(), tc.not) {
				t.Fatalf("err %v holds %q", err, tc.not)
			}
		})
	}
}

// TestCaptainRestartLine: a can_start seat's restart line tells it to run munsu ls first.
func TestCaptainRestartLine(t *testing.T) {
	f := newFixture(t)
	os.WriteFile(f.e.Home.Path("layouts", "stand.yaml"), []byte(strings.Replace(stand, "prompt: soldier.md", "prompt: soldier.md, can_start: true", 1)), 0o600)
	if _, err := Start(f.e, StartOpts{ID: "t1", Brief: "lead", Project: "p", Layout: "stand"}); err != nil {
		t.Fatal(err)
	}
	f.host.state["t1/captain-1"] = pane.Dead
	if _, err := Start(f.e, StartOpts{ID: "t1"}); err != nil {
		t.Fatal(err)
	}
	if argv := f.execs["captain-1"].argv; argv[len(argv)-1] != restartLine+startLine {
		t.Fatalf("captain restart argv %q", argv)
	}
}

func TestCacheEnv(t *testing.T) {
	f := newFixture(t)
	t.Setenv("GOMODCACHE", "/mc")
	t.Setenv("GOPROXY", "https://proxy.example")
	p := f.e.Config.Projects["p"]
	p.CacheEnv = []string{"GOMODCACHE"}
	f.e.Config.Projects["p"] = p
	f.mustStart("t1")
	env := f.execs["soldier-1"].env
	for k, v := range map[string]string{"GOMODCACHE": f.e.Home.Path("cache", "t1", "soldier-1", "GOMODCACHE"),
		"GOPROXY": "file:///mc/cache/download,https://proxy.example", "GOFLAGS": "-modcacherw"} {
		if env[k] != v {
			t.Errorf("env %s = %q, want %q", k, env[k], v)
		}
	}
	if fi, err := os.Stat(env["GOMODCACHE"]); err != nil || !fi.IsDir() {
		t.Fatalf("seat cache dir: %v", err)
	}
}

const board = `name: board
roles:
  advisor: {harness: fake, count: 2, access: read, prompt: reviewer.md}
council: true
`

// TestCouncilStart: a council opens round 1 on the base sha at start and spawns only the
// advisors; the advisors need the reader opt-in before anything is written.
func TestCouncilStart(t *testing.T) {
	for _, tc := range []struct {
		name  string
		roles map[string]string
		err   string
	}{
		{"advisor without opt-in", nil, "reader role advisor would run unfenced with full credentials; opt in with munsu init --project p --fence-role advisor=off"},
		{"advisors opted in", map[string]string{"advisor": "off"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			os.WriteFile(f.e.Home.Path("layouts", "board.yaml"), []byte(board), 0o600)
			p := f.e.Config.Projects["p"]
			p.FenceRoles = tc.roles
			f.e.Config.Projects["p"] = p
			var dry []string
			if d, err := Start(f.e, StartOpts{ID: "t1", Brief: "which way?", Project: "p", Layout: "board", DryRun: true}); err == nil {
				dry = d.Spawns()
			}
			tk, err := Start(f.e, StartOpts{ID: "t1", Brief: "which way?", Project: "p", Layout: "board"})
			want(t, err, tc.err)
			if tc.err != "" {
				if _, err := os.Lstat(f.e.Home.Path("tasks", "t1")); !os.IsNotExist(err) {
					t.Fatalf("task dir written on a refusal: %v", err)
				}
				return
			}
			base := git(t, f.primary, "rev-parse", "main")
			if rs, _ := tk.Rounds(); len(rs) != 1 || rs[0] != (Round{1, base, ""}) {
				t.Fatalf("rounds %+v", rs)
			}
			if !slices.Equal(f.host.spawned, []string{"t1/advisor-1.r1", "t1/advisor-2.r1"}) {
				t.Fatalf("spawned %v", f.host.spawned)
			}
			if seats := []string{"advisor-1.r1", "advisor-2.r1"}; !slices.Equal(dry, seats) || !slices.Equal(tk.Spawns(), seats) {
				t.Fatalf("Spawns: dry run %v, started %v; want %v", dry, tk.Spawns(), seats)
			}
			if s, _ := tk.seat("advisor-2.r1"); git(t, s.Tree.Path, "rev-parse", "HEAD") != base {
				t.Fatalf("advisor tree %+v", s.Tree)
			}
		})
	}
}

// TestCouncilResume: resume opens a council's round once, after a crash before its line,
// and respawns no reader of its ended round.
func TestCouncilResume(t *testing.T) {
	advisors := []string{"t1/advisor-1.r1", "t1/advisor-2.r1"}
	for _, tc := range []struct {
		name    string
		setup   func(f *fixture, tk *Task)
		spawned []string
		outcome string
		seats   []string
	}{
		{"crash before the round line", func(f *fixture, tk *Task) {
			for _, d := range []string{filepath.Join(tk.dir, "round"), filepath.Join(tk.dir, "seats"), f.e.Home.Path("trees", "t1")} {
				os.RemoveAll(d)
			}
		}, advisors, "", []string{"advisor-1.r1", "advisor-2.r1"}},
		{"open round", func(*fixture, *Task) {}, nil, "", []string{"advisor-1.r1", "advisor-2.r1"}},
		{"after the tally", func(f *fixture, tk *Task) {
			conclude(t, f, tk)
		}, nil, "PASS", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			os.WriteFile(f.e.Home.Path("layouts", "board.yaml"), []byte(board), 0o600)
			f.e.Config.Projects["p"] = store.Project{Path: f.primary, Fence: "off", FenceRoles: map[string]string{"advisor": "off"}}
			tk, err := Start(f.e, StartOpts{ID: "t1", Brief: "which way?", Project: "p", Layout: "board"})
			if err != nil {
				t.Fatal(err)
			}
			tc.setup(f, tk)
			n := len(f.host.spawned)
			if _, err := Start(f.e, StartOpts{ID: "t1"}); err != nil {
				t.Fatal(err)
			}
			base := git(t, f.primary, "rev-parse", "main")
			if rs, _ := tk.Rounds(); len(rs) != 1 || rs[0] != (Round{1, base, tc.outcome}) {
				t.Fatalf("rounds %+v", rs)
			}
			if got := f.host.spawned[n:]; !slices.Equal(got, tc.spawned) {
				t.Fatalf("resume spawned %v, want %v", got, tc.spawned)
			}
			if got := tk.Spawns(); !slices.Equal(got, tc.seats) {
				t.Fatalf("Spawns %v, want %v", got, tc.seats)
			}
		})
	}
}

// conclude ends the advisors' round and leaves every seat dead.
func conclude(t *testing.T, f *fixture, tk *Task) {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(tk.dir, "round"))
	os.WriteFile(filepath.Join(tk.dir, "round"), fmt.Appendf(data, "1 %s PASS\n", tk.BaseSha), 0o600)
	for tag := range f.host.state {
		f.host.state[tag] = pane.Dead
	}
}

// TestDirectTask: by default a writer works in the primary on the branch it has checked out,
// which becomes the task's base, under its own committer identity; a reader keeps its own tree,
// and neither a resume nor a fresh restart touches the primary.
func TestDirectTask(t *testing.T) {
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
	if _, _, err := tk.OpenRound(f.e, sha); err != nil {
		t.Fatal(err)
	}
	r, _ := tk.seat("reviewer-1.r1")
	if _, ok := f.execs["reviewer-1.r1"].env["GIT_COMMITTER_EMAIL"]; ok || r.Provider != "git-worktree" {
		t.Fatalf("reader provider %s, env %v", r.Provider, f.execs["reviewer-1.r1"].env)
	}
	os.WriteFile(filepath.Join(f.primary, "wip.txt"), []byte("wip\n"), 0o644)
	f.host.state["t1/soldier-1"] = pane.Dead
	if _, err := Start(f.e, StartOpts{ID: "t1"}); err != nil {
		t.Fatal(err)
	}
	if err := Restart(f.e, "t1", "soldier-1", true, "", ""); err != nil {
		t.Fatal(err)
	}
	if st := git(t, f.primary, "status", "--porcelain"); st != "?? wip.txt" || git(t, f.primary, "rev-parse", "HEAD") != sha {
		t.Fatalf("primary changed: status %q", st)
	}
}

// TestDirectStartRace: the shared check runs again once the task is written, so a direct task
// that appears on the primary while start runs its hooks still refuses it, and its dir goes.
func TestDirectStartRace(t *testing.T) {
	for _, tc := range []struct {
		name, worktree, err string
	}{
		{"direct task appears", "", "task t2 already has a direct writer in the primary"},
		{"git-worktree task appears", "git-worktree", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.e.Config.Defaults.Worktree = tc.worktree
			f.mustStart("t2")
			stash := filepath.Join(t.TempDir(), "t2")
			if err := os.Rename(f.e.Home.Path("tasks", "t2"), stash); err != nil {
				t.Fatal(err)
			}
			dir := f.e.Home.Path("plugins", "race")
			os.MkdirAll(dir, 0o700)
			os.WriteFile(filepath.Join(dir, "plugin.yaml"), []byte("name: race\nexec: run\nplatforms: [darwin, linux]\nhooks: [start]\n"), 0o600)
			os.WriteFile(filepath.Join(dir, "run"), []byte("#!/bin/sh\ncat >/dev/null\nmv "+stash+" "+f.e.Home.Path("tasks", "t2")+"\necho '{\"ok\":true}'\n"), 0o700)
			if err := f.e.Plugins.Enable("race", ""); err != nil {
				t.Fatal(err)
			}
			f.e.Config.Defaults.Worktree = ""
			_, err := f.start("t1")
			want(t, err, tc.err)
			if _, terr := os.Lstat(f.e.Home.Path("tasks", "t1")); (terr == nil) != (tc.err == "") {
				t.Fatalf("task dir %v after err %v", terr, err)
			}
		})
	}
}

// TestStartDirRace: a task dir that appears while start runs its checks is refused as an
// existing task, not as a write error. A child sees it under its parent's flock, so its start
// hooks do not run.
func TestStartDirRace(t *testing.T) {
	for _, child := range []bool{false, true} {
		t.Run(fmt.Sprint("child=", child), func(t *testing.T) {
			f := newFixture(t)
			o := StartOpts{ID: "t1", Brief: "do it", Project: f.project, Gate: func(*Task) error {
				return os.MkdirAll(f.e.Home.Path("tasks", "t1"), 0o700)
			}}
			var err error
			if child {
				f.boss("children: {layouts: [duo]}\n")
				hook := filepath.Join(f.fakePlugin("gate", "hooks: [start]", nil), "start.in")
				o.Project, o.Layout = "", "duo"
				_, err = Child(f.e, "boss/captain-1", o)
				if _, serr := os.Stat(hook); serr == nil {
					t.Fatal("the start hook ran")
				}
			} else {
				_, err = Start(f.e, o)
			}
			want(t, err, "task t1 exists (task ids are global); resume it with munsu start t1, or pick another id")
		})
	}
}

// TestStartLockFails: a create whose start.lock cannot be taken leaves no task dir.
func TestStartLockFails(t *testing.T) {
	f := newFixture(t)
	beforeStartLock = func() { os.Mkdir(f.e.Home.Path("tasks", "t1", "start.lock"), 0o700) }
	t.Cleanup(func() { beforeStartLock = func() {} })
	_, err := f.start("t1")
	want(t, err, "start.lock")
	if _, err := os.Lstat(f.e.Home.Path("tasks", "t1")); !os.IsNotExist(err) {
		t.Fatalf("tasks/t1: %v, want none", err)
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
		c, err := store.LoadConfig(f.e.Home)
		if err != nil {
			t.Fatal(err)
		}
		f.e.Config, f.e.Plugins = c, plugin.Open(f.e.Home, c)
		if by := os.Getenv("MUNSU_TEST_START_BY"); by != "" {
			_, err = Child(f.e, by, StartOpts{ID: "c1", Brief: "child work", Layout: "duo"})
		} else {
			_, err = f.start("c1")
		}
		if err != nil {
			t.Fatal(err)
		}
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
			// The hook blocks while block exists, in its own group, after it writes its pid: for 30s,
			// or under nohup until block is gone. A late hook times out at 1s and first forks a
			// process into its own session that holds its stdout for 3s, so its reap takes the whole
			// WaitDelay.
			dir := f.e.Home.Path("plugins", "gate")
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
			if err := f.e.Plugins.Enable("gate", ""); err != nil {
				t.Fatal(err)
			}
			if tc.sig != 0 {
				os.WriteFile(filepath.Join(dir, "block"), nil, 0o600)
			}
			// Caught here, SIGINT and SIGHUP start at their default in the subprocess even when this
			// test inherited them ignored; nohup then ignores SIGHUP again.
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
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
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
				for end := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
					if time.Now().After(end) {
						t.Fatalf("the start hook %d outlived the %v", pid, tc.sig)
					}
				}
			}
			if !dies {
				if !IsTask(f.e.Home, "c1") {
					t.Fatalf("task c1 was not written\n%s", out.String())
				}
				return
			}
			if _, err := os.Lstat(f.e.Home.Path("tasks", "c1")); !errors.Is(err, os.ErrNotExist) {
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
				if _, err := Child(f.e, by, StartOpts{ID: "c1", Brief: "child work", Layout: "duo"}); err != nil {
					rerun <- fmt.Errorf("the rerun refused: %w", err)
					return
				}
				if _, err := Stop(f.e, "boss", StopOpts{Children: "stop", Discard: true}); err != nil {
					rerun <- fmt.Errorf("the parent's stop refused: %w", err)
					return
				}
				rerun <- nil
			}()
			select {
			case err := <-rerun:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the rerun and the parent's stop took over 10s: the killed start's hook holds the parent's flock")
			}
		})
	}
}

// TestStartGate: a refusing Gate sees the resolved layout and stops a new start or a resume
// before it writes or spawns; the nearest valid case, a Gate that accepts, goes through.
func TestStartGate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resume bool
		refuse bool
	}{
		{"new task refused", false, true},
		{"new task accepted", false, false},
		{"resume refused", true, true},
		{"resume accepted", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if tc.resume {
				f.mustStart("t1")
				f.host.state["t1/soldier-1"] = pane.Dead
			}
			spawned := len(f.host.spawned)
			var saw string
			locked := false
			o := StartOpts{ID: "t1", Project: f.project, Gate: func(gt *Task) error {
				if fd, err := syscall.Open(f.e.Home.Path("tasks", "t1"), syscall.O_RDONLY|syscall.O_DIRECTORY, 0); err == nil {
					locked = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB) == syscall.EWOULDBLOCK
					syscall.Close(fd)
				}
				if saw = gt.Layout.Name; tc.refuse {
					return errors.New("gate says no")
				}
				return nil
			}}
			if !tc.resume {
				o.Brief = "do it"
			}
			_, err := Start(f.e, o)
			_, terr := os.Lstat(f.e.Home.Path("tasks", "t1"))
			switch {
			case tc.refuse:
				want(t, err, "gate says no")
				if len(f.host.spawned) != spawned || (terr == nil) != tc.resume {
					t.Fatalf("refused start spawned %v, task dir %v", f.host.spawned[spawned:], terr)
				}
			default:
				want(t, err, "")
				if len(f.host.spawned) == spawned {
					t.Fatalf("accepted start spawned nothing")
				}
			}
			if saw == "" {
				t.Fatal("the gate never saw a layout")
			}
			if locked != tc.resume {
				t.Fatalf("gate ran with the task flock held = %v, want %v", locked, tc.resume)
			}
		})
	}
}
