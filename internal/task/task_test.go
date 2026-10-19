package task

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
)

// fakeHost records calls. Spawn runs the real ExecSeat, whose exec is stubbed, so each
// spawn writes its ident as a live seat would.
type fakeHost struct {
	e       *Env
	state   map[string]pane.State
	spawned []string
	killed  []string
	pid     int
	lead    string
}

func (f *fakeHost) Spawn(tag, cwd string, argv []string) error {
	f.spawned = append(f.spawned, tag)
	f.state[tag] = pane.Alive
	if !slices.Equal(argv[:2], []string{"munsu", "exec-seat"}) || tag != argv[2]+"/"+argv[3] {
		return &os.PathError{Op: "spawn", Path: strings.Join(argv, " "), Err: os.ErrInvalid}
	}
	return ExecSeat(*f.e, argv[2], argv[3])
}
func (f *fakeHost) PanePID(string) (int, error)               { return f.pid, nil }
func (f *fakeHost) Alive(tag string, _ pane.Ident) pane.State { return f.state[tag] }
func (f *fakeHost) Read(string, int) ([]string, error)        { return []string{"last screen"}, nil }
func (f *fakeHost) Ring(string) error                         { return nil }
func (f *fakeHost) Notify(string, string) error               { return nil }
func (f *fakeHost) Attach(string) error                       { return nil }
func (f *fakeHost) Kill(tag string, _ pane.Ident) error {
	f.killed = append(f.killed, tag)
	f.state[tag] = pane.Dead
	return nil
}
func (f *fakeHost) Adopt() (string, error) {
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
	execs   map[string]execCall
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

const duo = `name: duo
roles:
  soldier:  {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}
  reviewer: {harness: fake, count: 2, access: read, prompt: reviewer.md}
`

func newFixture(t *testing.T) *fixture {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gc := filepath.Join(dir, "gitconfig")
	os.WriteFile(gc, []byte("[user]\n\tname = Human\n\temail = h@x\n[alias]\n\tco = checkout\n[core]\n\teditor = vi\n"), 0o600)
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
	git(t, dir, "init", "-q", "-b", "main", primary)
	os.WriteFile(filepath.Join(primary, "a.txt"), []byte("a\n"), 0o644)
	git(t, primary, "add", "a.txt")
	git(t, primary, "commit", "-q", "-m", "init")

	h := store.Home{Root: filepath.Join(dir, ".munsu")}
	for f, body := range map[string]string{"harnesses/fake.yaml": fakeHarness, "layouts/duo.yaml": duo,
		"verified.yaml": "rows:\n- {harness: fake, version: \"1.0\", provider: git-worktree, level: \"off\"}\n- {harness: fake, version: \"1.0\", provider: clone, level: \"off\"}\n"} {
		os.MkdirAll(filepath.Dir(h.Path(f)), 0o700)
		os.WriteFile(h.Path(f), []byte(body), 0o600)
	}
	c := &store.Config{Defaults: store.Defaults{Host: "fake", Layout: "duo"},
		Projects: map[string]store.Project{"p": {Path: primary, Fence: "off", FenceRoles: map[string]string{"reviewer": "off"}}}}
	f := &fixture{t: t, primary: primary, execs: map[string]execCall{}}
	f.host = &fakeHost{e: &f.e, state: map[string]pane.State{}, pid: os.Getpid(), lead: "lead:%1"}
	f.e = Env{Home: h, Config: c, Plugins: plugin.Open(h, c), Host: func(name string) (pane.Host, error) {
		if name != "fake" {
			return nil, os.ErrNotExist
		}
		return f.host, nil
	}}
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
	t.Cleanup(func() { probe, execve, identWait = pane.Probe, realExec, 10*time.Second })
	return f
}

var realExec = execve

func (f *fixture) start(id string) (*Task, error) {
	return Start(f.e, StartOpts{ID: id, Brief: "do it", Project: "p"})
}

func (f *fixture) mustStart(id string) *Task {
	f.t.Helper()
	tk, err := f.start(id)
	if err != nil {
		f.t.Fatal(err)
	}
	return tk
}

// fakePlugin installs and enables a plugin that answers each hook with <hook>.out, or ok,
// and records each hook's stdin.
func (f *fixture) fakePlugin(name, hooks string, outs map[string]string) string {
	f.t.Helper()
	dir := f.e.Home.Path("plugins", name)
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "plugin.yaml"), []byte("name: "+name+"\nexec: run\nplatforms: [darwin, linux]\nhooks: "+hooks+"\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "run"), []byte("#!/bin/sh\nd=$(dirname \"$0\")\ncat > \"$d/$2.in\"\ncat \"$d/$2.out\" 2>/dev/null || echo '{\"ok\":true}'\n"), 0o700)
	for hook, out := range outs {
		os.WriteFile(filepath.Join(dir, hook+".out"), []byte(out), 0o600)
	}
	if err := f.e.Plugins.Enable(name, ""); err != nil {
		f.t.Fatal(err)
	}
	return dir
}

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
		"fix.login":             "",
		"Fix_Login":             "for example fix.login",
		"fix-login":             "for example fix.login",
		"fix..login":            "for example fix.login",
		"fix.":                  "for example fix",
		".fix":                  "for example fix",
		"fix.lock":              "for example fix.lk",
		"a.lock.b":              "for example a.lk.b",
		strings.Repeat("a", 40): "",
		strings.Repeat("a", 41): "for example " + strings.Repeat("a", 40),
		"":                      "for example task1",
	} {
		t.Run(id, func(t *testing.T) { want(t, checkID(id), sub) })
	}
}

// TestStartRefusals holds one blocking row and its nearest valid row per start refusal.
func TestStartRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *fixture)
		id    string
		err   string
	}{
		{"task exists", func(f *fixture) { f.mustStart("t1") }, "t1", "task t1 exists; resume it with munsu start t1"},
		{"other task exists", func(f *fixture) { f.mustStart("t2") }, "t1", ""},
		{"branch exists", func(f *fixture) { git(f.t, f.primary, "branch", "munsu/t1-x") }, "t1", "branch munsu/t1-x exists"},
		{"branch of a longer id", func(f *fixture) { git(f.t, f.primary, "branch", "munsu/t10-x") }, "t1", ""},
		{"pending apply", func(f *fixture) {
			os.MkdirAll(f.e.Home.Path("tasks", ".done", "t1.1700000000"), 0o700)
			os.WriteFile(f.e.Home.Path("tasks", ".done", "t1.1700000000", "pending-apply.yaml"), nil, 0o600)
		}, "t1", "stopped task t1 has a pending apply"},
		{"stopped without pending apply", func(f *fixture) { os.MkdirAll(f.e.Home.Path("tasks", ".done", "t1.1700000000"), 0o700) }, "t1", ""},
		{"host missing", func(f *fixture) { f.e.Config.Defaults.Host = "tmux" }, "t1", "pane host missing"},
		{"provider missing", func(f *fixture) { p := f.e.Config.Projects["p"]; p.Worktree = "nope"; f.e.Config.Projects["p"] = p }, "t1", "worktree provider nope is missing"},
		{"provider clone", func(f *fixture) { p := f.e.Config.Projects["p"]; p.Worktree = "clone"; f.e.Config.Projects["p"] = p }, "t1", ""},
		{"start hook refuses", func(f *fixture) {
			f.fakePlugin("gate", "[start]", map[string]string{"start": `{"refuse":"no forge repo"}`})
		}, "t1", "plugin gate refused start: no forge repo"},
		{"start hook ok", func(f *fixture) { f.fakePlugin("gate", "[start]", nil) }, "t1", ""},
		{"writer without fence off", func(f *fixture) { p := f.e.Config.Projects["p"]; p.Fence = ""; f.e.Config.Projects["p"] = p }, "t1", "seat soldier-1 would run unfenced with full credentials; opt in with fence: off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tc.setup(f)
			_, err := f.start(tc.id)
			want(t, err, tc.err)
		})
	}
}

// TestReaderOptIn is the reader pair of the §2 opt-in: a reader spawns at a round only with
// the per-role opt-in, never on the project's fence: off alone.
func TestReaderOptIn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		roles   map[string]string
		roleOff bool
		err     string
	}{
		{"no per-role opt-in", nil, false, "reader reviewer-1.r1 would run unfenced with full credentials; opt in with fence_roles: {reviewer: off}"},
		{"project fence_roles off", map[string]string{"reviewer": "off"}, false, ""},
		{"role fence off", nil, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.e.Config.Projects["p"]
			p.FenceRoles = tc.roles
			f.e.Config.Projects["p"] = p
			if tc.roleOff {
				os.WriteFile(f.e.Home.Path("layouts", "duo.yaml"), []byte(strings.Replace(duo, "prompt: reviewer.md", "prompt: reviewer.md, fence: \"off\"", 1)), 0o600)
			}
			f.mustStart("t1")
			_, err := Review(f.e, "t1")
			want(t, err, tc.err)
		})
	}
}

func TestStartWritesTaskAndSpawnsWriter(t *testing.T) {
	f := newFixture(t)
	dir := f.fakePlugin("data", "[start, spawn_wrap]", map[string]string{
		"start":      `{"ok":true,"plugin_data":{"pr":7}}`,
		"spawn_wrap": `{"ok":true,"env":{"PLUGIN_X":"1"},"gitconfig":[{"key":"url.https://x/.insteadOf","value":"git@x:"}]}`})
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
	if want := []string{"fakeagent", "--session", s.Session, "--isolate", firstLine}; !slices.Equal(x.argv, want) || filepath.Base(x.bin) != "fakeagent" {
		t.Fatalf("argv %q bin %s", x.argv, x.bin)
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
	data, _ := os.ReadFile(filepath.Join(dir, "spawn_wrap.in"))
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
	writeYAML(tk.seatDir("soldier-1", "seat.yaml"), s)
	if err := ExecSeat(f.e, "t1", "soldier-1"); err != nil || f.execs["soldier-1"].env["HOME"] != os.Getenv("HOME") || f.execs["soldier-1"].env["PLUGIN_X"] != "2" {
		t.Fatalf("exec env %v: %v", f.execs["soldier-1"].env, err)
	}
}

func TestExecSeatRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		probe func(path string)
		err   string
	}{
		{"watch.probe cannot be created", func(p string) { os.Mkdir(p, 0o700) }, "exec-seat refuses to run inside a fence: cannot create"},
		{"watch.probe exists", func(p string) { os.WriteFile(p, nil, 0o600) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.mustStart("t1")
			os.Remove(f.e.Home.Path("watch.probe"))
			tc.probe(f.e.Home.Path("watch.probe"))
			delete(f.execs, "soldier-1")
			err := ExecSeat(f.e, "t1", "soldier-1")
			want(t, err, tc.err)
			if _, ran := f.execs["soldier-1"]; ran != (tc.err == "") {
				t.Fatalf("exec ran %v", ran)
			}
		})
	}
}

func TestSpawnChecksIdentAgainstPanePID(t *testing.T) {
	for _, tc := range []struct {
		name string
		pid  int
		err  string
	}{
		{"pane pid differs", 1, "ident pid"},
		{"pane pid matches", os.Getpid(), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.host.pid = tc.pid
			_, err := f.start("t1")
			want(t, err, tc.err)
		})
	}
}

func TestReviewRounds(t *testing.T) {
	f := newFixture(t)
	tk := f.mustStart("t1")
	s, _ := tk.seat("soldier-1")
	os.WriteFile(filepath.Join(s.Tree.Path, "b.txt"), []byte("b\n"), 0o644)
	git(t, s.Tree.Path, "add", "b.txt")
	git(t, s.Tree.Path, "commit", "-q", "-m", "b")
	sha := git(t, s.Tree.Path, "rev-parse", "HEAD")
	for n := 1; n <= 2; n++ {
		if got, err := Review(f.e, "t1"); err != nil || got != n {
			t.Fatalf("round %d: %d, %v", n, got, err)
		}
	}
	rs, _ := tk.Rounds()
	if len(rs) != 2 || rs[1] != (Round{2, sha, ""}) {
		t.Fatalf("rounds %+v", rs)
	}
	if !slices.Equal(f.host.killed, []string{"t1/reviewer-1.r1", "t1/reviewer-2.r1"}) {
		t.Fatalf("killed %v", f.host.killed)
	}
	if last, _ := os.ReadFile(tk.seatDir("reviewer-1.r1", "last.txt")); string(last) != "last screen\n" {
		t.Fatalf("screen not saved: %q", last)
	}
	for _, r := range []string{"reviewer-1.r1", "reviewer-2.r1"} {
		if _, err := os.Stat(f.e.Home.Path("trees", "t1", r)); !os.IsNotExist(err) {
			t.Fatalf("round 1 clone %s kept: %v", r, err)
		}
	}
	rd, _ := tk.seat("reviewer-2.r2")
	if git(t, rd.Tree.Path, "rev-parse", "HEAD") != sha || rd.Tree.CommonDir == s.Tree.CommonDir || rd.Provider != "clone" {
		t.Fatalf("reader tree %+v", rd)
	}
}

func TestResume(t *testing.T) {
	f := newFixture(t)
	tk := f.mustStart("t1")
	if _, err := Review(f.e, "t1"); err != nil {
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
		t.Fatal("reader not respawned in a fresh clone")
	}
	if got, _ := Load(f.e, "t1"); got.Lead != "lead:%9" {
		t.Fatalf("lead not rebound: %s", got.Lead)
	}

	f.host.spawned = nil
	f.host.state["t1/reviewer-1.r1"] = pane.Unknown
	f.host.state["t1/soldier-1"] = pane.Dead
	w2.Attention = "trust_gate"
	writeYAML(tk.seatDir("soldier-1", "seat.yaml"), w2)
	_, err := Start(f.e, StartOpts{ID: "t1"})
	want(t, err, "seat t1/reviewer-1.r1: state unknown; not respawned")
	if len(f.host.spawned) != 0 {
		t.Fatalf("respawned %v; attention and unknown seats wait", f.host.spawned)
	}

	f.host.state = map[string]pane.State{"t1/soldier-1": pane.Alive, "t1/reviewer-1.r1": pane.Alive}
	w2.Attention = ""
	writeYAML(tk.seatDir("soldier-1", "seat.yaml"), w2)
	if _, err := Start(f.e, StartOpts{ID: "t1"}); err != nil || len(f.host.spawned) != 0 {
		t.Fatalf("alive seats respawned %v: %v", f.host.spawned, err)
	}
}

func TestResumeRefusesBrokenWriterTree(t *testing.T) {
	for _, tc := range []struct {
		name    string
		corrupt bool
		err     string
	}{
		{"corrupt object store", true, "tree failed adoption"},
		{"intact tree", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tk := f.mustStart("t1")
			if tc.corrupt {
				os.RemoveAll(filepath.Join(f.primary, ".git", "objects"))
				os.MkdirAll(filepath.Join(f.primary, ".git", "objects"), 0o755)
			}
			f.host.state["t1/soldier-1"] = pane.Dead
			_, err := Start(f.e, StartOpts{ID: tk.ID})
			want(t, err, tc.err)
		})
	}
}

func TestDone(t *testing.T) {
	for _, tc := range []struct {
		name, seat, verdict string
		size                int
		err                 string
	}{
		{"body over 256 KiB", "soldier-1", "", maxBody + 1, "over the 256 KiB cap; shorten it, or write it to a file"},
		{"body at the cap", "soldier-1", "", maxBody, ""},
		{"reader without verdict", "reviewer-1.r1", "", 10, "a reader ends with munsu done PASS|FAIL|BLOCKED"},
		{"reader with verdict", "reviewer-1.r1", "FAIL", 10, ""},
		{"writer with verdict", "soldier-1", "PASS", 10, "a writer hands in with munsu done -m summary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tk := f.mustStart("t1")
			if _, err := Review(f.e, "t1"); err != nil {
				t.Fatal(err)
			}
			e := f.e
			e.Task, e.Seat = "t1", tc.seat
			err := Done(e, tc.verdict, []byte(strings.Repeat("x", tc.size)))
			want(t, err, tc.err)
			var h Handin
			rerr := readYAML(tk.seatDir(tc.seat, "rw", "done"), &h)
			if tc.err != "" {
				if rerr == nil {
					t.Fatal("rw/done written on a refusal")
				}
				return
			}
			s, _ := tk.seat(tc.seat)
			wantSha := ""
			if tc.verdict == "" {
				wantSha = git(t, s.Tree.Path, "rev-parse", "HEAD")
			}
			if rerr != nil || h.Verdict != tc.verdict || h.Sha != wantSha || len(h.Body) != tc.size {
				t.Fatalf("rw/done %v %+v", rerr, h.Verdict)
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
	if r, ok := tk.openRound(); !ok || r.N != 3 {
		t.Fatalf("open round %+v %v", r, ok)
	}
}
