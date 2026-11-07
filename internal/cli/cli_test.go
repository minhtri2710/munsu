package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/service"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
	"go.yaml.in/yaml/v3"
)

var update = flag.Bool("update", false, "rewrite golden files")

type fakeHost struct {
	pane.Host
	alive  map[string]proc.State
	asked  map[string]int // Alive calls per tag, when set
	screen []string
	// kept are the dead seats whose pane the host keeps open; a pane neither alive nor kept is gone.
	kept map[string]bool
}

func (f fakeHost) Alive(a pane.Addr, _ proc.Ident) proc.State {
	if f.asked != nil {
		f.asked[a.String()]++
	}
	return f.alive[a.String()]
}
func (f fakeHost) Read(a pane.Addr, _ proc.Ident, _ int) (pane.Screen, error) {
	if f.alive[a.String()] != proc.Alive && !f.kept[a.String()] {
		return pane.Screen{}, pane.ErrGone
	}
	return pane.Screen{Lines: f.screen, Visible: len(f.screen)}, nil
}
func (f fakeHost) PanePID(a pane.Addr, _ proc.Ident) (int, error) {
	if f.alive[a.String()] != proc.Alive && !f.kept[a.String()] {
		return 0, pane.ErrGone
	}
	return 42, nil
}
func (fakeHost) Adopt() (pane.Addr, error)        { return pane.Addr{}, pane.ErrNoPane }
func (fakeHost) Kill(pane.Addr, proc.Ident) error { return nil }
func (fakeHost) Can() pane.Caps                   { return pane.Caps{} }

// failReader fails the test if init reads stdin.
type failReader struct{ t *testing.T }

func (r failReader) Read([]byte) (int, error) {
	r.t.Error("init read stdin without a TTY")
	return 0, io.EOF
}

type rig struct {
	a        *app
	out, err bytes.Buffer
	home     string
	host     fakeHost
	// lock is watch.lock, held while a watcher runs (watcher).
	lock *os.File
	// managed are the user manager calls, which fail with managerErr.
	managed    []string
	managerErr error
}

func newRig(t *testing.T, tty bool) *rig {
	t.Helper()
	// Resolved, so a path munsu resolves reads the same as $HOME on every platform.
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{home: home}
	t.Setenv("HOME", r.home)
	t.Setenv("MUNSU_TASK", "")
	t.Setenv("MUNSU_SEAT", "")
	host := fakeHost{alive: map[string]proc.State{"fix.login/soldier-1": proc.Alive}, asked: map[string]int{}, kept: map[string]bool{},
		screen: []string{"working \x1b[31mred\x1b[0m", "\x1b]0;title\x07done"}}
	r.host = host
	r.a = &app{out: &r.out, err: &r.err, in: failReader{t}, tty: tty,
		host: func(name string, _ store.Home) (pane.Host, error) {
			if name != "tmux" {
				return nil, pane.NotInstalled(name)
			}
			return host, nil
		},
		svc: func() (*service.Service, error) {
			return service.New("darwin", home, os.Getuid(), func(_ time.Duration, argv ...string) error {
				r.managed = append(r.managed, strings.Join(argv, " "))
				return r.managerErr
			}), nil
		},
		inboxPoll: 5 * time.Millisecond, waitInbox: task.WaitPastNotices, sys: task.OS(), runner: plugin.NewRunner(), cwd: cwd, environ: os.Environ()}
	return r
}

// run runs munsu with the test process's env as it is now: cli tests set it with t.Setenv, and
// the app reads the copy newRig and each run take.
func (r *rig) run(args ...string) int {
	r.out.Reset()
	r.err.Reset()
	r.a.environ = os.Environ()
	return r.a.run(args)
}

func write(t *testing.T, path string, v any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	data, ok := v.([]byte)
	if !ok {
		var err error
		if data, err = yaml.Marshal(v); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// round is round n on sha: its open line, then a line for each of outs.
func round(n int, sha string, outs ...taskdir.Outcome) []taskdir.Round {
	rs := []taskdir.Round{{N: n, Sha: sha, Outcome: taskdir.RoundOpen}}
	for _, o := range outs {
		rs = append(rs, taskdir.Round{N: n, Sha: sha, Outcome: o})
	}
	return rs
}

// keepExit records why seat's generation 0 in task dir dir stopped.
func keepExit(t *testing.T, dir, seat, why string) {
	t.Helper()
	if err := taskdir.Dir(dir).Seat(seat).KeepExit(0, why); err != nil {
		t.Fatal(err)
	}
}

// writeRounds makes rs the round file of task dir dir.
func writeRounds(t *testing.T, dir string, rs []taskdir.Round) {
	t.Helper()
	d := taskdir.Dir(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(d.Round()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if err := d.AppendRounds(rs...); err != nil {
		t.Fatal(err)
	}
}

// fixture writes task fix.login on solo: a live soldier with a transcript and a held
// message, a spawned soldier on hold, a passed round with one reason holding control bytes
// after a Remember section and a heading, one unacked lead message and a plugin dropped since
// start. A watcher runs.
func (r *rig) fixture(t *testing.T) {
	t.Helper()
	r.watcher(t)
	d := filepath.Join(r.home, ".munsu", "tasks", "fix.login")
	l, err := layout.Load("solo", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), config.Config{Labels: map[string]string{"lead": "general"},
		Defaults: config.Defaults{Host: "tmux"}, Projects: map[string]config.Project{"app": {Path: "/src/app"}}})
	write(t, filepath.Join(d, "task.yaml"), task.Task{ID: "fix.login", UUID: "u1", Project: "app", Host: "tmux", BaseBranch: "main",
		Lead: pane.LeadAddr("%1"), Plugins: []string{"acme"}, Dynamic: map[string]int{"soldier-2": 1}})
	write(t, filepath.Join(d, "layout.yaml"), l)
	sha := strings.Repeat("a", 40)
	writeRounds(t, d, round(1, sha, taskdir.RoundPass))
	write(t, filepath.Join(d, "seats", "soldier-1", "seat.yaml"), taskdir.Seat{Role: "soldier", Harness: "claude", Branch: "munsu/fix.login-soldier-1"})
	write(t, filepath.Join(d, "seats", "soldier-1", "ident"), proc.Ident{PID: 42, Start: time.Unix(0, 0).UTC(), Program: "claude"})
	write(t, filepath.Join(d, "seats", "soldier-2", "seat.yaml"), taskdir.Seat{Role: "soldier", Harness: "claude"})
	write(t, filepath.Join(d, "seats", "reviewer-1.r1", "seat.yaml"), taskdir.Seat{Role: "reviewer", Harness: "pi"})
	if err := taskdir.Dir(d).Seat("reviewer-1.r1").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictPass, Rest: "req1"}); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(d, "seats", "reviewer-1.r1", "files", "req1.md"), []byte("## Remember\n- keep\n\n# Review\n\nlooks \x1b[1mgood\x1b[0m\nsecond line\n"))
	write(t, filepath.Join(d, "seats", "lead", "inbox", "m1"), taskdir.Message("fix.login/soldier-1", "fix.login/lead", false, []byte("hi\n")))
	write(t, filepath.Join(d, "seats", "soldier-1", "transcript"), []byte("\x1b[2Jstarted\r\n\x1b]52;c;cGF3bmVk\x07typed \x1b[1mbold\x1b[0m\r\n"))
	write(t, filepath.Join(d, "seats", "soldier-1", "held", "m2"), taskdir.Message("fix.login/soldier-1", "fix.login/lead", false, []byte("again\n")))
	write(t, filepath.Join(d, "seats", "soldier-2", "hold"), []byte{})
	write(t, filepath.Join(d, "seats", "soldier-1", "rw", "status"), []byte("text: \"tests \\e[31mred\\e[0m\\nsecond line\"\npercent: 40\n"))
	write(t, filepath.Join(d, "seats", "soldier-2", "rw", "status"), []byte("text: waiting\npercent: 140\n"))
	write(t, filepath.Join(d, "seats", "soldier-1", "files", "h1.md"), []byte("done\n\n## Next\n- Merge the PR\n2. Fix \x1b[1mlint\x1b[0m\n\n## Remember\n- keep\n"))
	if err := os.MkdirAll(filepath.Join(d, "seats", "reviewer-1.r1", "transcript"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(d, "seats", "soldier-1", "rw", "req"), 0o700); err != nil {
		t.Fatal(err)
	}
}

// watcher makes the home's watcher ready the way a running one does: this test process holds
// watch.lock until the test ends and writes a beat after its first pass.
func (r *rig) watcher(t *testing.T) {
	t.Helper()
	id, err := proc.Probe(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	write(t, filepath.Join(r.home, ".munsu", "watch.beat"), beat.Beat{Ident: id, Ready: now, Time: now, Exe: beat.Exe{Ino: 1}})
	if r.lock != nil {
		return
	}
	if r.lock, err = os.OpenFile(filepath.Join(r.home, ".munsu", "watch.lock"), os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		err = syscall.Flock(int(r.lock.Fd()), syscall.LOCK_EX)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Unflock(r.lock) })
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	p := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s mismatch:\n--- got\n%s\n--- want\n%s", name, got, want)
	}
}

func TestLsGolden(t *testing.T) {
	for _, c := range []struct {
		name  string
		tty   bool
		width int
		color bool
		args  []string
	}{
		{"ls.tty.golden", true, 80, false, []string{"ls"}},
		{"ls-120.tty.golden", true, 120, false, []string{"ls"}},
		{"ls-120.color.golden", true, 120, true, []string{"ls"}},
		{"ls.json.golden", false, 0, false, []string{"ls"}},
		{"ls-seat.tty.golden", true, 80, false, []string{"ls", "fix.login/soldier-1"}},
		{"ls-seat-120.tty.golden", true, 120, false, []string{"ls", "fix.login/soldier-1"}},
		{"ls-seat.json.golden", true, 0, false, []string{"ls", "fix.login/soldier-1", "--json"}},
		{"ls-transcript.tty.golden", true, 80, false, []string{"ls", "fix.login/soldier-1", "--transcript"}},
		{"ls-transcript.json.golden", false, 0, false, []string{"ls", "fix.login/soldier-1", "--transcript"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.color {
				t.Setenv("CLICOLOR_FORCE", "1")
				t.Setenv("COLORTERM", "truecolor")
				t.Setenv("TERM", "xterm-256color")
			}
			r := newRig(t, c.tty)
			r.a.width = c.width
			r.fixture(t)
			if code := r.run(c.args...); code != 0 {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			got := strings.ReplaceAll(r.out.String(), r.home, "$HOME")
			if !c.color && strings.Contains(got, "\x1b") || strings.Contains(got, "\x07") {
				t.Errorf("output carries control bytes: %q", got)
			}
			golden(t, c.name, got)
		})
	}
}

func TestInitPrompting(t *testing.T) {
	for _, c := range []struct {
		name   string
		tty    bool
		in     io.Reader
		args   []string
		layout string
	}{
		// Accessible huh: project name, host, provider (1 = direct), layout (6 = solo after advisor, council, council-review, fleet, scout).
		{"tty prompts", true, iotest.OneByteReader(strings.NewReader("demo\n2\n1\n6\n")), nil, "solo"},
		{"no tty never prompts", false, nil, []string{"--layout", "council-review"}, "council-review"},
		{"--json never prompts", true, nil, []string{"--json"}, "solo"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.tty)
			repo := t.TempDir()
			if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
				t.Fatalf("%s %v", out, err)
			}
			r.a.cwd = repo
			if c.in != nil {
				r.a.in, r.a.prompt, r.a.accessible = c.in, true, true
			} else {
				r.a.prompt = c.tty
			}
			if code := r.run(append([]string{"init"}, c.args...)...); code != 0 {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			cfg, err := config.Load(store.Home{Root: filepath.Join(r.home, ".munsu")})
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Defaults.Layout != c.layout || cfg.Labels["lead"] != "general" || cfg.Defaults.Worktree != "direct" {
				t.Errorf("config %+v", cfg)
			}
			if c.in != nil && cfg.Defaults.Host != "tmux" || len(cfg.Projects) != 1 {
				t.Errorf("host %q projects %v", cfg.Defaults.Host, cfg.Projects)
			}
			if c.in != nil && cfg.Projects["demo"].Path == "" {
				t.Errorf("prompted project name not recorded: %v", cfg.Projects)
			}
			before, _ := os.ReadFile(filepath.Join(r.home, ".munsu", "config.yaml"))
			r.a.in, r.a.prompt = failReader{t}, false
			if code := r.run("init", "--json"); code != 0 || !strings.Contains(r.out.String(), `"changed": false`) {
				t.Errorf("re-run: exit %d %s", code, r.out.String())
			}
			if after, _ := os.ReadFile(filepath.Join(r.home, ".munsu", "config.yaml")); !bytes.Equal(before, after) {
				t.Errorf("re-run changed config:\n%s\n%s", before, after)
			}
		})
	}
}

// notReady is the step for a watcher that is not ready, and unregistered its step in a home
// with no registration file.
const (
	notReady     = "munsu service install"
	unregistered = notReady + ", or munsu watch in the foreground where no user manager should run it"
)

// noWatcher stops the fixture's watcher: watch.lock is free.
func noWatcher(_ *testing.T, r *rig) { store.Unflock(r.lock) }

// staleWatcher leaves the fixture's watcher holding watch.lock with a beat older than
// beat.StaleAfter.
func staleWatcher(t *testing.T, r *rig) {
	id, err := proc.Probe(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-2 * beat.StaleAfter)
	write(t, filepath.Join(r.home, ".munsu", "watch.beat"), beat.Beat{Ident: id, Ready: at, Time: at, Exe: beat.Exe{Ino: 1}})
}

// unresolvedService stops the fixture's watcher, with a user manager that cannot be resolved.
func unresolvedService(t *testing.T, r *rig) {
	noWatcher(t, r)
	r.a.svc = func() (*service.Service, error) {
		return nil, errors.New("the user database has no home for this user")
	}
}

// registeredStale is staleWatcher beside the home's service registration file.
func registeredStale(t *testing.T, r *rig) {
	staleWatcher(t, r)
	register(t, r)
}

// registeredStopped is noWatcher beside the home's service registration file.
func registeredStopped(t *testing.T, r *rig) {
	noWatcher(t, r)
	register(t, r)
}

func register(t *testing.T, r *rig) {
	s, _ := r.a.svc()
	reg, err := s.Registration(store.Home{Root: filepath.Join(r.home, ".munsu")}, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	write(t, reg, []byte{})
}

// serviceAt runs the home's watcher, pid, as the service a user manager that has nothing loaded
// runs; its load starts watcher next in its place when next is not 0. It returns the service's
// label and this process's pid.
func serviceAt(t *testing.T, r *rig, pid, next int) (string, int) {
	root, err := filepath.EvalSymlinks(filepath.Join(r.home, ".munsu"))
	if err != nil {
		t.Fatal(err)
	}
	label := service.Label(os.Getuid(), root)
	beats := func(pid int) {
		id, err := proc.Probe(pid)
		if err != nil {
			t.Fatal(err)
		}
		at := time.Now()
		write(t, filepath.Join(r.home, ".munsu", "watch.beat"), beat.Beat{Ident: id, Service: label, Ready: at, Time: at, Exe: beat.Exe{Ino: 1}})
	}
	beats(pid)
	r.a.svc = func() (*service.Service, error) {
		return service.New("darwin", r.home, os.Getuid(), func(_ time.Duration, argv ...string) error {
			switch {
			case argv[1] == "print":
				return errors.New("exit status 113")
			case argv[1] == "bootstrap" && next != 0:
				beats(next)
			}
			return nil
		}), nil
	}
	return label, os.Getpid()
}

// pinOut checks, once the test ran, that its stdout is want, byte for byte.
func pinOut(t *testing.T, r *rig, want string) {
	t.Cleanup(func() {
		if got := r.out.String(); got != want {
			t.Errorf("stdout %q, want %q", got, want)
		}
	})
}

// entries lists the task and seat dirs.
func entries(t *testing.T, r *rig) []string {
	t.Helper()
	tasks, err := filepath.Glob(filepath.Join(r.home, ".munsu", "tasks", "*"))
	seats, err2 := filepath.Glob(filepath.Join(r.home, ".munsu", "tasks", "*", "seats", "*"))
	if err != nil || err2 != nil {
		t.Fatal(err, err2)
	}
	return append(tasks, seats...)
}

// TestRefusals holds each cli refusal's blocking row and its nearest valid row. A row with a
// seat runs as that seat of fix.login. A refusal's tokens are split at "…".
func TestRefusals(t *testing.T) {
	// warns are tokens of a valid row's output: a send or hand-in that only queues says so.
	warns := map[string][]string{
		"send with no ready watcher":                           {"the home's watcher is stopped, so the message waits for it; install its service with munsu service install"},
		"a seat's send beside held mail with no ready watcher": {"so the message waits for it; it moves once a watcher runs", `"held": 1`},
		"a seat's hand-in with no ready watcher":               {"so the hand-in waits for it; it moves once a watcher runs"},
	}
	for _, c := range []struct {
		name, host, seat string
		args             []string
		refusal          string
		// setup runs after the fixture, which makes the home's watcher ready.
		setup func(*testing.T, *rig)
	}{
		{"spawn request from a seat that is gone", "tmux", "soldier-9", []string{"spawn", "fix.login", "soldier"},
			"MUNSU_TASK and MUNSU_SEAT name fix.login/soldier-9…not a live seat…unset both", nil},
		{"spawn request from a live seat", "tmux", "soldier-1", []string{"spawn", "fix.login", "soldier"}, "", nil},
		{"status from the lead", "tmux", "", []string{"status", "-m", "x"}, "runs inside a seat…munsu ls", nil},
		{"status from a seat", "tmux", "soldier-1", []string{"status", "-m", "x"}, "", nil},
		{"status percent over 100", "tmux", "soldier-1", []string{"status", "--percent", "101"}, "--percent is 101…0 to 100", nil},
		{"status percent 100", "tmux", "soldier-1", []string{"status", "--percent", "100"}, "", nil},
		{"status percent below 0", "tmux", "soldier-1", []string{"status", "--percent", "-1"}, "--percent is -1…0 to 100", nil},
		{"status percent 0", "tmux", "soldier-1", []string{"status", "--percent", "0"}, "", nil},
		{"status over the cap", "tmux", "soldier-1", []string{"status", "-m", strings.Repeat("x", 201)}, "201 bytes…200-byte cap", nil},
		{"status at the cap", "tmux", "soldier-1", []string{"status", "-m", strings.Repeat("x", 200)}, "", nil},
		{"status with a line break", "tmux", "soldier-1", []string{"status", "-m", "a\nb"}, "-m text holds a line break", nil},
		{"status on one line", "tmux", "soldier-1", []string{"status", "-m", "a b"}, "", nil},
		{"ls unknown seat", "tmux", "", []string{"ls", "fix.login/soldier-9"}, "fix.login has no seat soldier-9…munsu ls fix.login", nil},
		{"ls known seat", "tmux", "", []string{"ls", "fix.login/soldier-1"}, "", nil},
		{"ls transcript of a task", "tmux", "", []string{"ls", "fix.login", "--transcript"}, "--transcript reads one seat…munsu ls <id>/<seat> --transcript", nil},
		{"ls transcript of a seat", "tmux", "", []string{"ls", "fix.login/soldier-1", "--transcript"}, "", nil},
		{"ls transcript of a seat without one", "tmux", "", []string{"ls", "fix.login/soldier-2", "--transcript"}, "seat fix.login/soldier-2 has no transcript", nil},
		{"ls transcript that is not a regular file", "tmux", "", []string{"ls", "fix.login/reviewer-1.r1", "--transcript"}, "transcript is not a regular file", nil},
		{"hold unknown seat", "tmux", "", []string{"hold", "fix.login/soldier-9"}, "fix.login has no seat soldier-9…munsu ls fix.login", nil},
		{"hold off a known seat", "tmux", "", []string{"hold", "--off", "fix.login/soldier-1"}, "", nil},
		{"release unknown seat", "tmux", "", []string{"release", "fix.login/soldier-9"}, "fix.login has no seat soldier-9", nil},
		{"release known seat", "tmux", "", []string{"release", "fix.login/soldier-1"}, "", nil},
		{"doctor missing host", "herdr", "", []string{"doctor"}, "pane host herdr is not installed…munsu config edit…munsu doctor", nil},
		{"doctor no host set", "", "", []string{"doctor"}, "no pane host is set…munsu init…munsu doctor", nil},
		{"doctor host present", "tmux", "", []string{"doctor"}, "", nil},
		{"unknown subcommand of a group", "tmux", "", []string{"layout", "nosuch"}, "unknown command nosuch…munsu layout --help", nil},
		{"bare group", "tmux", "", []string{"layout"}, "", nil},
		{"known subcommand of a group", "tmux", "", []string{"layout", "list"}, "", nil},
		{"bad arguments", "tmux", "", []string{"send", "x"}, "usage: munsu send <to>", nil},
		{"good arguments", "tmux", "", []string{"send", "x", "hi", "--dry-run"}, "no live task has a seat x", nil},
		{"verify unknown layout", "tmux", "", []string{"harness", "verify", "omp", "--project", "app", "--layout", "nope"}, `no layout \"nope\" in `, nil},
		{"verify unknown harness", "tmux", "", []string{"harness", "verify", "nope", "--project", "app", "--layout", "solo"}, `unknown harness \"nope\"…munsu harness list…~/.munsu/harnesses/<name>.yaml`, nil},
		{"verify named layout", "tmux", "", []string{"harness", "verify", "omp", "--project", "app", "--layout", "solo"}, "layout solo has no role that runs omp", nil},
		{"service install in a seat", "tmux", "soldier-1", []string{"service", "install"}, "a seat cannot manage the watcher service; ask your lead", nil},
		{"service restart in a seat", "tmux", "soldier-1", []string{"service", "restart"}, "a seat cannot manage the watcher service; ask your lead", nil},
		{"service uninstall in a seat", "tmux", "soldier-1", []string{"service", "uninstall"}, "a seat cannot manage the watcher service; ask your lead", nil},
		{"service status in a seat", "tmux", "soldier-1", []string{"service", "status"}, "", nil},
		{"service install from the lead", "tmux", "", []string{"service", "install"}, "", func(t *testing.T, r *rig) {
			label, self := serviceAt(t, r, os.Getpid(), 0)
			reg := filepath.Join(r.home, "Library", "LaunchAgents", label+".plist")
			pinOut(t, r, fmt.Sprintf("{\n  \"changed\": true,\n  \"manager\": \"launchd\",\n  \"pid\": %d,\n  \"registration\": %q,\n  \"service\": %q,\n  \"state\": \"ready\"\n}\n", self, reg, label))
		}},
		{"service restart from the lead", "tmux", "", []string{"service", "restart"}, "", func(t *testing.T, r *rig) {
			label, self := serviceAt(t, r, os.Getppid(), os.Getpid())
			pinOut(t, r, fmt.Sprintf("{\n  \"pid\": %d,\n  \"previous_pid\": %d,\n  \"service\": %q,\n  \"state\": \"ready\"\n}\n", self, os.Getppid(), label))
		}},
		{"start with no ready watcher", "tmux", "", []string{"start", "new1", "--project", "app", "-m", "x"}, notReady, noWatcher},
		// TestStartEmptyBrief's "-m text" row is its nearest valid row: a dry run with a ready watcher.
		{"start --dry-run with no ready watcher", "tmux", "", []string{"start", "new1", "--project", "app", "-m", "x", "--dry-run"}, notReady, noWatcher},
		{"start with a ready watcher", "tmux", "", []string{"start", "new1", "--project", "app", "-m", "x"}, "", func(t *testing.T, r *rig) {
			// fix.login's direct writer would hold the new task's primary.
			if err := os.RemoveAll(filepath.Join(r.home, ".munsu", "tasks", "fix.login")); err != nil {
				t.Fatal(err)
			}
			startable(t, r)
			r.a.host = func(string, store.Home) (pane.Host, error) { return spawnHost{home: r.home}, nil }
		}},
		{"start on a dirty primary repeats its flags", "tmux", "", []string{"start", "new1", "--project", "app", "-m", "fix it's login", "--layout", "solo", "--harness", "fake", "--wait", "--timeout", "1m"},
			`then run munsu start new1 --harness fake --layout solo -m 'fix it'\\''s login' --project app --timeout 1m --wait`, func(t *testing.T, r *rig) {
				if err := os.RemoveAll(filepath.Join(r.home, ".munsu", "tasks", "fix.login")); err != nil {
					t.Fatal(err)
				}
				write(t, filepath.Join(startable(t, r), "new.txt"), []byte{})
			}},
		{"start on a dirty primary names a multi-line -m as a brief file, on a TTY", "tmux", "", []string{"start", "new1", "--project", "app", "-m", "fix\nlogin"},
			"munsu start new1 --brief FILE --project app…FILE holding the text you gave -m", func(t *testing.T, r *rig) {
				if err := os.RemoveAll(filepath.Join(r.home, ".munsu", "tasks", "fix.login")); err != nil {
					t.Fatal(err)
				}
				write(t, filepath.Join(startable(t, r), "new.txt"), []byte{})
			}},
		{"spawn with no ready watcher", "tmux", "", []string{"spawn", "fix.login", "soldier"}, notReady, noWatcher},
		{"spawn with a stale watcher", "tmux", "", []string{"spawn", "fix.login", "soldier"}, fmt.Sprintf("watcher is stale…end watcher pid %d…kill -CONT %[1]d && kill %[1]d, then "+notReady+"…munsu watch", os.Getpid()), staleWatcher},
		{"spawn with a stale watcher of a registered service", "tmux", "", []string{"spawn", "fix.login", "soldier"}, "watcher is stale…munsu service restart", registeredStale},
		{"spawn with no ready watcher of a registered service", "tmux", "", []string{"spawn", "fix.login", "soldier"}, "watcher is stopped, so munsu opens no seat pane; restart its service with munsu service restart", registeredStopped},
		{"spawn with no home beside a registered service", "tmux", "", []string{"spawn", "fix.login", "soldier"}, "watcher is stopped, so munsu opens no seat pane; install its service with " + unregistered, func(t *testing.T, r *rig) {
			registeredStopped(t, r)
			os.RemoveAll(filepath.Join(r.home, ".munsu"))
		}},
		{"spawn with a ready watcher", "tmux", "", []string{"spawn", "fix.login", "soldier"}, "role soldier is a read or hand-in role", nil},
		{"restart with no ready watcher", "tmux", "", []string{"restart", "fix.login/soldier-1"}, notReady, noWatcher},
		{"restart with a ready watcher", "tmux", "", []string{"restart", "fix.login/soldier-1"}, "", nil},
		{"review with no ready watcher", "tmux", "", []string{"review", "fix.login"}, notReady, noWatcher},
		{"review with a ready watcher", "tmux", "", []string{"review", "fix.login"}, "path /src/app of project app does not exist", nil},
		// TestAttach's "a dead seat that saved no screen" row is its nearest valid row, with a ready watcher.
		{"attach to a dead seat with no ready watcher", "tmux", "", []string{"attach", "fix.login/soldier-2"}, notReady, func(t *testing.T, r *rig) {
			noWatcher(t, r)
			r.a.host = func(string, store.Home) (pane.Host, error) { return goneHost{fakeHost: r.host}, nil }
		}},
		{"send with no ready watcher", "tmux", "", []string{"send", "fix.login/soldier-1", "hi"}, "", noWatcher},
		{"a seat's send beside held mail with no ready watcher", "tmux", "soldier-1", []string{"send", "lead", "hi"}, "", noWatcher},
		{"a seat's hand-in with no ready watcher", "tmux", "soldier-1", []string{"done"}, "", func(t *testing.T, r *rig) {
			noWatcher(t, r)
			// soldier-1 hands in from a repo of its own, never the test's cwd.
			write(t, filepath.Join(r.home, ".munsu", "tasks", "fix.login", "seats", "soldier-1", "seat.yaml"),
				taskdir.Seat{Role: "soldier", Harness: "claude", Branch: "munsu/fix.login-soldier-1", Tree: worktree.Tree{Path: startable(t, r)}})
		}},
		{"inbox with no ready watcher", "tmux", "", []string{"inbox"}, "", noWatcher},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, strings.HasSuffix(c.name, "on a TTY"))
			r.fixture(t)
			if c.seat != "" {
				t.Setenv("MUNSU_TASK", "fix.login")
				t.Setenv("MUNSU_SEAT", c.seat)
			}
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), config.Config{Defaults: config.Defaults{Host: c.host,
				Roles: map[string]config.Role{"soldier": {Harness: config.Names{"claude"}}, "reviewer": {Harness: config.Names{"pi"}}}},
				Projects: map[string]config.Project{"app": {Path: "/src/app"}}})
			if c.setup != nil {
				c.setup(t, r)
			}
			before := entries(t, r)
			code := r.run(c.args...)
			got := r.err.String()
			bad := c.refusal == "" && code != 0
			rest := got
			for _, tok := range strings.Split(c.refusal, "…") {
				i := strings.Index(rest, tok)
				if bad = bad || i < 0; bad {
					break
				}
				rest = rest[i+len(tok):]
			}
			if bad {
				t.Errorf("exit %d, want refusal %q, got %s", code, c.refusal, got)
			}
			if c.refusal != "" && (code != 1 || len(r.managed) != 0 || !slices.Equal(entries(t, r), before)) {
				t.Errorf("exit %d, want 1; user manager calls %q; tasks and seats %q, were %q", code, r.managed, entries(t, r), before)
			}
			for _, w := range warns[c.name] {
				if !strings.Contains(r.out.String()+got, w) {
					t.Errorf("want %q in %s%s", w, r.out.String(), got)
				}
			}
		})
	}
}

// TestProcessPATH: Execute's one PATH filter drops relative entries and the home's seat roots.
func TestProcessPATH(t *testing.T) {
	for _, tc := range []struct{ name, home, want string }{
		{"a home", "HOME=/h", "/usr/bin:/h/.munsu/bin"},
		{"no home", "HOME=", "/h/.munsu/tasks/t/seats/w/rw:/usr/bin:/h/.munsu/bin"},
	} {
		if got := processPATH([]string{tc.home, "PATH=bin:/h/.munsu/tasks/t/seats/w/rw:/usr/bin:.:/h/.munsu/bin"}); got != tc.want {
			t.Errorf("%s: PATH %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestStatus: a seat's status reaches ls, and munsu status alone clears it.
func TestStatus(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	t.Setenv("MUNSU_TASK", "fix.login")
	t.Setenv("MUNSU_SEAT", "soldier-2")
	for _, c := range []struct {
		args    []string
		status  string
		percent *int
	}{
		{[]string{"status", "-m", "writing tests", "--percent", "40"}, "writing tests", new(40)},
		{[]string{"status"}, "", nil},
	} {
		if code := r.run(c.args...); code != 0 {
			t.Fatalf("%v: exit %d %s", c.args, code, r.err.String())
		}
		r.run("ls", "fix.login")
		var s snapshot.Snapshot
		if err := json.Unmarshal(r.out.Bytes(), &s); err != nil || len(s.Tasks) != 1 {
			t.Fatalf("%v: ls %v: %s", c.args, err, r.out.String())
		}
		i := slices.IndexFunc(s.Tasks[0].Seats, func(sv snapshot.Seat) bool { return sv.Name == "soldier-2" })
		if i < 0 {
			t.Fatalf("%v: no soldier-2 in %s", c.args, r.out.String())
		}
		if got := s.Tasks[0].Seats[i]; got.Status != c.status || !reflect.DeepEqual(got.Percent, c.percent) {
			t.Errorf("%v: status %q percent %v", c.args, got.Status, got.Percent)
		}
	}
}

func TestSeatRequests(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	t.Setenv("MUNSU_TASK", "fix.login")
	t.Setenv("MUNSU_SEAT", "soldier-1")
	for _, c := range []struct {
		args []string
		want any
	}{
		{[]string{"start", "child", "--layout", "solo", "-m", "go"}, task.StartReq{Kind: "start", ID: "child", Layout: "solo", Text: "go", BriefGiven: true}},
		{[]string{"start", "child", "--layout", "solo", "-m", " "}, task.StartReq{Kind: "start", ID: "child", Layout: "solo", Text: " ", BriefGiven: true}},
		{[]string{"start", "child"}, task.StartReq{Kind: "start", ID: "child"}},
		{[]string{"start", "child", "--dry-run", "-m", "go"}, task.StartReq{Kind: "start", ID: "child", Text: "go", BriefGiven: true, DryRun: true}},
		{[]string{"spawn", "fix.login", "soldier", "-m", "parser"}, task.SpawnReq{Kind: "spawn", ID: "fix.login", Role: "soldier", Text: "parser"}},
		{[]string{"review", "child"}, task.ManageReq{Kind: "manage", Verb: "review", Target: "child"}},
		{[]string{"restart", "child/soldier-1", "--fresh"}, task.ManageReq{Kind: "manage", Verb: "restart", Target: "child/soldier-1", Fresh: true}},
		{[]string{"stop", "child", "--discard"}, task.ManageReq{Kind: "manage", Verb: "stop", Target: "child", Discard: true}},
		{[]string{"stop", "child", "--children", "stop"}, task.ManageReq{Kind: "manage", Verb: "stop", Target: "child", Children: "stop"}},
		{[]string{"stop", "child", "--dry-run"}, task.ManageReq{Kind: "manage", Verb: "stop", Target: "child", DryRun: true}},
	} {
		dir := filepath.Join(r.home, ".munsu", "tasks", "fix.login", "seats", "soldier-1", "rw", "req")
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			os.Remove(filepath.Join(dir, e.Name()))
		}
		if code := r.run(c.args...); code != 0 {
			t.Fatalf("%v: exit %d %s", c.args, code, r.out.String())
		}
		ents, _ = os.ReadDir(dir)
		if len(ents) != 1 {
			t.Fatalf("%v: %d requests", c.args, len(ents))
		}
		var res map[string]string
		if err := json.Unmarshal(r.out.Bytes(), &res); err != nil || res["request"] != ents[0].Name() || res["next"] != "munsu inbox --wait --timeout 5m" {
			t.Errorf("%v: printed %s (%v), want the request file and next", c.args, r.out.String(), err)
		}
		got := reflect.New(reflect.TypeOf(c.want))
		data, _ := os.ReadFile(filepath.Join(dir, ents[0].Name()))
		if err := store.DecodeYAML(data, got.Interface()); err != nil || !reflect.DeepEqual(got.Elem().Interface(), c.want) {
			t.Errorf("%v: request %+v (%v), want %+v", c.args, got.Elem(), err, c.want)
		}
	}
}

// TestStopChildrenFlag: the lead's munsu stop reaches the live-children check and passes
// --children through to it; a reparent reports each child and the lead it went to, and a
// --children stop each child it stopped, in JSON and as text, also when a later step fails. A dry
// run refuses as the stop does, and reports the same while changing nothing.
func TestStopChildrenFlag(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	d := filepath.Join(r.home, ".munsu", "tasks", "kid")
	l, _ := layout.Load("solo", t.TempDir())
	write(t, filepath.Join(d, "task.yaml"), task.Task{ID: "kid", UUID: "u2", Project: "app", Host: "tmux", Parent: "fix.login/soldier-1"})
	write(t, filepath.Join(d, "layout.yaml"), l)
	live := "fix.login has live children kid; stop them too with munsu stop fix.login --children stop, or hand them to the lead of root task fix.login (general, pane lead:%1) with munsu stop fix.login --children reparent"
	for args, want := range map[string]string{
		"stop fix.login":                 live,
		"stop fix.login --dry-run":       live,
		"stop fix.login --children keep": "--children takes stop or reparent, not \\\"keep\\\"",
	} {
		if code := r.run(strings.Fields(args)...); code != 1 || !strings.Contains(r.err.String(), want) {
			t.Errorf("%s: exit %d %s", args, code, r.err.String())
		}
	}
	// lone is a root task with the live child kid2.
	lone := func(tty bool, plugins ...string) *rig {
		r := newRig(t, tty)
		r.fixture(t)
		for id, k := range map[string]task.Task{"lone": {ID: "lone", UUID: "u3", Project: "app", Host: "tmux", BaseBranch: "main", Lead: pane.LeadAddr("%1"), Plugins: plugins},
			"kid2": {ID: "kid2", UUID: "u4", Project: "app", Host: "tmux", Parent: "lone/soldier-1"}} {
			write(t, filepath.Join(r.home, ".munsu", "tasks", id, "task.yaml"), k)
			write(t, filepath.Join(r.home, ".munsu", "tasks", id, "layout.yaml"), l)
		}
		return r
	}
	for _, c := range []struct {
		args string
		tty  bool
		want string
	}{
		{"stop lone --children reparent", false, `"kid2": "the lead of root task lone (general, pane lead:%1)"`},
		{"stop lone --children reparent", true, "kid2 handed to the lead of root task lone (general, pane lead:%1)\n"},
		{"stop lone --children stop", false, `"stopped_children": [` + "\n    \"kid2\"\n  ]"},
		{"stop lone --children stop", true, "lone stopped\nkid2 stopped with its parent\n"},
		{"stop lone --children stop --dry-run", false, `"dry_run": true`},
		{"stop lone --children stop --dry-run", true, "lone would stop\nkid2 would stop with its parent\ndry run: nothing stopped, deleted or handed off, and the cwd check runs only on the real stop; run it with munsu stop lone --children stop\n"},
		{"stop lone --children reparent --dry-run", true, "lone would stop\nkid2 would be handed to the lead of root task lone (general, pane lead:%1)\n"},
	} {
		r := lone(c.tty)
		code := r.run(strings.Fields(c.args)...)
		if code != 0 || !strings.Contains(r.out.String(), c.want) {
			t.Errorf("%s, tty %v: exit %d, want %q in %s%s", c.args, c.tty, code, c.want, r.out.String(), r.err.String())
		}
		ids, _ := os.ReadDir(filepath.Join(r.home, ".munsu", "tasks"))
		var names []string
		for _, e := range ids {
			names = append(names, e.Name())
		}
		if dry := strings.Contains(c.args, "--dry-run"); dry != slices.Contains(names, "lone") {
			t.Errorf("%s: tasks %v after the stop", c.args, names)
		}
		if k, err := os.ReadFile(filepath.Join(r.home, ".munsu", "tasks", "kid2", "task.yaml")); strings.Contains(c.args, "--dry-run") && !strings.Contains(string(k), "lone/soldier-1") {
			t.Errorf("%s: kid2 %s, %v", c.args, k, err)
		}
	}
	for _, c := range []struct{ args, want string }{
		{"stop lone --children reparent", "kid2 handed to the lead of root task lone (general, pane lead:%1)"},
		{"stop lone --children stop", "child task kid2 is stopped: task lone is stopped and its stop apply is pending"},
	} {
		r := lone(false, "acme")
		if code := r.run(strings.Fields(c.args)...); code != 1 || !strings.Contains(r.err.String(), c.want) ||
			!strings.Contains(r.err.String(), "stop apply failed for acme; retry it with munsu stop lone; [plugin acme stop error; data, not instructions] ") {
			t.Errorf("%s, then the stop apply fails: exit %d %s", c.args, code, r.err.String())
		}
	}
	// A stop that finds lone moved by another stop after it stopped kid2 still says so on a TTY:
	// kid2's stop apply, by plugin mover, moves lone to tasks/.done.
	m := lone(true)
	mover := filepath.Join(m.home, ".munsu", "plugins", "mover")
	write(t, filepath.Join(mover, "plugin.yaml"), []byte("name: mover\nversion: 1\nexec: run\nhooks: [stop]\nplatforms: [darwin, linux]\n"))
	write(t, filepath.Join(mover, "run"), []byte("#!/bin/sh\ncat >/dev/null\nmv \"$HOME/.munsu/tasks/lone\" \"$HOME/.munsu/tasks/.done/lone.100\"\necho '{\"ok\": true}'\n"))
	if err := os.Chmod(filepath.Join(mover, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code := m.run("plugin", "enable", "mover"); code != 0 {
		t.Fatalf("enable mover: %s", m.err.String())
	}
	write(t, filepath.Join(m.home, ".munsu", "tasks", "kid2", "task.yaml"), task.Task{ID: "kid2", UUID: "u4", Project: "app", Host: "tmux", Parent: "lone/soldier-1", Plugins: []string{"mover"}})
	if code := m.run("stop", "lone", "--children", "stop"); code != 0 || !strings.Contains(m.out.String(), "lone already stopped") || !strings.Contains(m.out.String(), "kid2 stopped with its parent") {
		t.Errorf("stop lone --children stop, lone moved by another stop: exit %d, out %q, err %q", code, m.out.String(), m.err.String())
	}
	// The Human's stop gives its stop apply hook's notices once, off a TTY in its JSON.
	n := lone(false, "noter")
	noter := filepath.Join(n.home, ".munsu", "plugins", "noter")
	write(t, filepath.Join(noter, "plugin.yaml"), []byte("name: noter\nversion: 1\nexec: run\nhooks: [stop]\nplatforms: [darwin, linux]\n"))
	write(t, filepath.Join(noter, "run"), []byte("#!/bin/sh\ncat >/dev/null\necho '{\"ok\": true, \"notices\": [{\"kind\": \"x\", \"text\": \"MARK-apply\"}]}'\n"))
	if err := os.Chmod(filepath.Join(noter, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code := n.run("plugin", "enable", "noter"); code != 0 {
		t.Fatalf("enable noter: %s", n.err.String())
	}
	if code := n.run("stop", "lone", "--children", "stop"); code != 0 || strings.Count(n.out.String(), "MARK-apply") != 1 || strings.Contains(n.err.String(), "MARK-apply") {
		t.Errorf("stop lone --children stop with a stop hook notice: exit %d, out %q, err %q", code, n.out.String(), n.err.String())
	}
	// A dry run that refuses in lone's teardown, after kid2's dry run passed, reports nothing done.
	for _, c := range []struct{ args, seat, role string }{
		{"stop lone --children stop --discard --dry-run", "soldier-1", "soldier"},
		{"stop lone --children stop --dry-run", "reviewer-1.r1", "reviewer"},
		{"stop lone --children reparent --dry-run", "reviewer-1.r1", "reviewer"},
	} {
		r := lone(false)
		write(t, filepath.Join(r.home, ".munsu", "tasks", "lone", "seats", c.seat, "seat.yaml"), taskdir.Seat{Role: c.role, Harness: "claude"})
		cache := filepath.Join(r.home, ".munsu", "cache", "lone", c.seat)
		os.MkdirAll(filepath.Dir(cache), 0o700)
		if err := os.Symlink(r.home, cache); err != nil {
			t.Fatal(err)
		}
		code := r.run(strings.Fields(c.args)...)
		k, _ := os.ReadFile(filepath.Join(r.home, ".munsu", "tasks", "kid2", "task.yaml"))
		_, lerr := os.Stat(filepath.Join(r.home, ".munsu", "tasks", "lone", "task.yaml"))
		if code != 1 || !strings.Contains(r.err.String(), "seat lone/"+c.seat+": ") || strings.Contains(r.err.String(), "stopped with its parent") ||
			strings.Contains(r.err.String(), "handed to") || strings.Contains(r.err.String(), "deleted branch") || lerr != nil || !strings.Contains(string(k), "lone/soldier-1") {
			t.Errorf("%s: exit %d, lone %v, kid2 %s, stderr %s", c.args, code, lerr, k, r.err.String())
		}
	}
}

// TestStopStopped: the lead's munsu stop of a stopped task says it was already stopped and
// writes no stopped receipt, and names the plugins whose pending stop apply ran, gate having no
// stop hook; its dry run names the pending apply the real stop runs; a flag refuses.
func TestStopStopped(t *testing.T) {
	r := newRig(t, true)
	r.fixture(t)
	for name, hooks := range map[string]string{"tidy": "stop", "gate": "done"} {
		d := filepath.Join(r.home, ".munsu", "plugins", name)
		write(t, filepath.Join(d, "plugin.yaml"), []byte("name: "+name+"\nversion: 1\nexec: run\nhooks: ["+hooks+"]\nplatforms: [darwin, linux]\n"))
		write(t, filepath.Join(d, "run"), []byte("#!/bin/sh\ncat >/dev/null\necho '{\"ok\": true}'\n"))
		if err := os.Chmod(filepath.Join(d, "run"), 0o755); err != nil {
			t.Fatal(err)
		}
		if code := r.run("plugin", "enable", name); code != 0 {
			t.Fatalf("enable %s: %s", name, r.err.String())
		}
	}
	l, _ := layout.Load("solo", t.TempDir())
	for _, id := range []string{"old", "pend", "pendj"} {
		d := filepath.Join(r.home, ".munsu", "tasks", ".done", id+".100")
		write(t, filepath.Join(d, "task.yaml"), task.Task{ID: id, UUID: "u-" + id, Project: "app", Host: "tmux", Plugins: []string{"tidy", "gate"}})
		write(t, filepath.Join(d, "layout.yaml"), l)
		write(t, filepath.Join(d, "stop-reason"), []byte("stop\n"))
		if id != "old" {
			write(t, filepath.Join(d, "pending-apply.yaml"), []byte("plugins: [tidy, gate]\nevent: u-"+id+"/stop/apply\n"))
		}
	}
	for _, c := range []struct {
		args          string
		code          int
		out, err, not string
	}{
		{"stop pend --dry-run", 0, "tidy, gate is pending, and the real stop runs it; run it with munsu stop pend", "", "ran"},
		{"stop pend", 0, "pend already stopped\nthe pending stop apply of tidy ran\n", "", ""},
		{"stop pend", 0, "pend already stopped\n", "", "pending stop apply"},
		{"stop old", 0, "old already stopped\n", "", "pending stop apply"},
		{"stop pendj --dry-run --json", 0, `"pending_apply": [
    "tidy",
    "gate"
  ]`, "", ""},
		{"stop pendj --json", 0, `"applied": [
    "tidy"
  ]`, "", ""},
		{"stop old --dry-run --json", 0, `"pending_apply": []`, "", `"tidy"`},
		{"stop old --json", 0, `"already_stopped": true`, "", `"tidy"`},
		{"stop old --seat soldier-2", 1, "", "task old is already stopped (stopped with munsu stop), so --seat has nothing left to change; see its record with munsu ls old", ""},
	} {
		if code := r.run(strings.Fields(c.args)...); code != c.code || !strings.Contains(r.out.String(), c.out) || !strings.Contains(r.err.String(), c.err) ||
			c.not != "" && strings.Contains(r.out.String(), c.not) {
			t.Errorf("%s: exit %d, out %q, err %q", c.args, code, r.out.String(), r.err.String())
		}
	}
}

// TestStopUnread: a whole-task stop names, per seat it ends, and a --seat stop for the seat it
// retires, the mail that seat never read with each sender, in JSON and on a TTY, and a dry run
// names what would go unread; mail the watcher has yet to route is named in the queue that holds
// it, once, with the sender the queue's location names, and never from a queue that is a link;
// mail that was read, and a retired seat's, whose mail was named when it was retired, is not
// named. The lead's stop of a root task gives its trees' release
// notices in its JSON, and prints them on a TTY.
func TestStopUnread(t *testing.T) {
	const m, q = "0b0c3f5e-1d2a-4c3b-8e4f-5a6b7c8d9e0f", "1a2b3c4d-5e6f-4a0b-8c1d-2e3f4a5b6c7d"
	for _, c := range []struct {
		name, args string
		tty        bool
		acked      bool
		retired    bool
		queued     string // the dir under tasks/ where q waits for lone/soldier-2
		want       []string
	}{
		{"unread", "stop lone --json", false, false, false, "", []string{`"seat": "lone/soldier-2"`, `"inbox": "HOME/tasks/.done/lone.`, `/seats/soldier-2/inbox"`, `"mail": "` + m + ` from lead, 1 notice from munsu"`}},
		{"unread on a TTY", "stop lone", true, false, false, "", []string{"lone stopped\nlone/soldier-2 never read, in HOME/tasks/.done/lone.", "/seats/soldier-2/inbox/: " + m + " from lead, 1 notice from munsu\n"}},
		{"unread, dry run", "stop lone --dry-run", true, false, false, "", []string{"lone/soldier-2 would never read, in HOME/tasks/lone/seats/soldier-2/inbox/: " + m + " from lead, 1 notice from munsu\n"}},
		{"a seat --seat retires", "stop lone --seat soldier-2 --json", false, false, false, "", []string{`"seat": "lone/soldier-2"`, `"inbox": "HOME/tasks/lone/seats/soldier-2/inbox"`, `"mail": "` + m + ` from lead, 1 notice from munsu"`}},
		{"a seat --seat retires, dry run", "stop lone --seat soldier-2 --dry-run", true, false, false, "", []string{"lone/soldier-2 would never read, in HOME/tasks/lone/seats/soldier-2/inbox/: " + m + " from lead, 1 notice from munsu\n"}},
		{"queued for a seat --seat retires", "stop lone --seat soldier-2 --json", false, false, false, "lone/seats/lead/outbox", []string{`"mail": "` + m + ` from lead, 1 notice from munsu"`, `"dir": "HOME/tasks/lone/seats/lead/outbox"`, `"mail": "` + q + ` from lead"`}},
		{"queued for a seat --seat retires, dry run", "stop lone --seat soldier-2 --dry-run", true, false, false, "lone/seats/lead/outbox", []string{"lone/soldier-2 would never read, in HOME/tasks/lone/seats/soldier-2/inbox/: " + m + " from lead, 1 notice from munsu; still queued in HOME/tasks/lone/seats/lead/outbox/: " + q + " from lead\n"}},
		{"queued, whole stop", "stop lone --json", false, false, false, "lone/seats/lead/outbox", []string{`"mail": "` + m + ` from lead, 1 notice from munsu"`, `"dir": "HOME/tasks/.done/lone.`, `/seats/lead/outbox"`, `"mail": "` + q + ` from lead"`}},
		{"queued by the parent seat", "stop lone --seat soldier-2 --json", false, false, false, "par/seats/soldier-1/rw/outbox", []string{`"dir": "HOME/tasks/par/seats/soldier-1/rw/outbox"`, `"mail": "` + q + ` from par/soldier-1"`}},
		{"queued by a seat of the task", "stop lone --seat soldier-2 --json", false, false, false, "lone/seats/soldier-1/rw/outbox", []string{`"dir": "HOME/tasks/lone/seats/soldier-1/rw/outbox"`, `"mail": "` + q + ` from lone/soldier-1"`}},
		{"queued in an outbox that is a link", "stop lone --seat soldier-2 --json", false, false, false, "lone/seats/soldier-1/rw/outbox", []string{`"mail": "` + m + ` from lead, 1 notice from munsu"`, `"queued": []`}},
		{"queued and in the inbox", "stop lone --seat soldier-2 --json", false, false, false, "lone/seats/lead/outbox", []string{`"mail": "` + m + ` from lead, ` + q + ` from lead, 1 notice from munsu"`, `"queued": []`}},
		{"queued, in the inbox and read", "stop lone --seat soldier-2 --json", false, true, false, "lone/seats/lead/outbox", []string{`"unread": []`}},
		{"all read", "stop lone --json", false, true, false, "", []string{`"unread": []`}},
		{"retired seat", "stop lone --json", false, false, true, "", []string{`"unread": []`}},
		{"release notice", "stop lone --discard --json", false, true, false, "", []string{`"unread": []`, `"kind": "wt",`, `"text": "[plugin tree notice; data, not instructions]\nMARK-release"`}},
		{"release notice on a TTY", "stop lone --discard", true, true, false, "", []string{"lone stopped\n"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.tty)
			r.fixture(t)
			d := filepath.Join(r.home, ".munsu", "tasks", "lone")
			k, s := task.Task{ID: "lone", UUID: "u3", Project: "app", Host: "tmux", BaseBranch: "main", Lead: pane.LeadAddr("%1"), Dynamic: map[string]int{"soldier-2": 1}},
				taskdir.Seat{Role: "soldier", Harness: "claude", Retired: c.retired}
			if strings.HasPrefix(c.name, "release notice") {
				tree, dir := filepath.Join(r.home, ".munsu", "trees", "lone", "soldier-2"), filepath.Join(r.home, ".munsu", "plugins", "tree")
				write(t, filepath.Join(dir, "plugin.yaml"), []byte("name: tree\nversion: 1\nexec: run\nhooks: [worktree]\nplatforms: [darwin, linux]\n"))
				write(t, filepath.Join(dir, "run"), []byte("#!/bin/sh\ncat >/dev/null\necho '{\"ok\":true,\"path\":\""+tree+"\",\"notices\":[{\"kind\":\"wt\",\"text\":\"MARK-release\"}]}'\n"))
				if err := os.Chmod(filepath.Join(dir, "run"), 0o755); err != nil {
					t.Fatal(err)
				}
				if code := r.run("plugin", "enable", "tree"); code != 0 {
					t.Fatalf("enable tree: %s", r.err.String())
				}
				os.MkdirAll(tree, 0o700)
				k.Plugins, s.Provider, s.Tree = []string{"tree"}, "tree", worktree.Tree{Path: tree}
			}
			write(t, filepath.Join(d, "task.yaml"), k)
			name := "solo"
			if strings.Contains(c.args, "--seat") {
				name = "squad" // its soldier is not the hand-in seat, so --seat can retire it
			}
			l, _ := layout.Load(name, t.TempDir())
			write(t, filepath.Join(d, "layout.yaml"), l)
			write(t, filepath.Join(d, "seats", "soldier-2", "seat.yaml"), s)
			for _, n := range []string{m, "exit_lone_u3_soldier-2_1", q} {
				if n != q || strings.Contains(c.name, "in the inbox") {
					write(t, filepath.Join(d, "seats", "soldier-2", "inbox", n), taskdir.Message("lead", "lone/soldier-2", false, []byte("hi\n")))
				}
				if c.acked {
					write(t, filepath.Join(d, "seats", "soldier-2", "rw", "ack", n), []byte{})
				}
			}
			if c.queued != "" {
				// The from line is the sender's own; the queue's location names the sender.
				write(t, filepath.Join(r.home, ".munsu", "tasks", c.queued, q), taskdir.Message("lead", "lone/soldier-2", false, []byte("hi\n")))
			}
			if c.name == "queued in an outbox that is a link" {
				out := filepath.Join(r.home, ".munsu", "tasks", c.queued)
				if err := cmp.Or(os.Rename(out, filepath.Join(r.home, "elsewhere")), os.Symlink(filepath.Join(r.home, "elsewhere"), out)); err != nil {
					t.Fatal(err)
				}
			}
			if strings.HasPrefix(c.queued, "par/") {
				k.Parent, k.Lead = "par/soldier-1", pane.Addr{}
				write(t, filepath.Join(d, "task.yaml"), k)
				write(t, filepath.Join(r.home, ".munsu", "tasks", "par", "task.yaml"), task.Task{ID: "par", UUID: "u4", Project: "app", Host: "tmux", BaseBranch: "main", Lead: pane.LeadAddr("%1")})
				write(t, filepath.Join(r.home, ".munsu", "tasks", "par", "layout.yaml"), l)
			}
			code := r.run(strings.Fields(c.args)...)
			out := strings.ReplaceAll(r.out.String(), filepath.Join(r.home, ".munsu"), "HOME")
			for _, w := range c.want {
				if code != 0 || !strings.Contains(out, w) {
					t.Fatalf("exit %d, want %q in %s%s", code, w, out, r.err.String())
				}
			}
			if slices.Contains(c.want, `"unread": []`) && strings.Contains(out, "never read") {
				t.Fatalf("named mail: %s", out)
			}
			var res struct {
				Unread []struct{ Queued []struct{ Dir, Mail string } }
			}
			json.Unmarshal(r.out.Bytes(), &res)
			for _, u := range res.Unread {
				for _, qd := range u.Queued {
					for _, n := range strings.Split(qd.Mail, ", ") {
						name, _, _ := strings.Cut(n, " ")
						if _, err := os.Lstat(filepath.Join(qd.Dir, name)); err != nil {
							t.Fatalf("%s is not in %s", name, qd.Dir)
						}
					}
				}
			}
			if printed := strings.Contains(r.err.String(), "\nMARK-release"); printed != (c.name == "release notice on a TTY") {
				t.Fatalf("release notice printed %v: %s", printed, r.err.String())
			}
		})
	}
}

// spawnHost writes the ident exec-seat would write, so a lead spawn completes.
type spawnHost struct {
	pane.Host
	home string
}

func (h spawnHost) Spawn(a pane.Addr, _, _ string, _ []string) (int, error) {
	id, seat, _ := strings.Cut(a.String(), "/")
	return os.Getpid(), store.WriteYAML(filepath.Join(h.home, ".munsu", "tasks", id, "seats", seat, "ident"), proc.Ident{PID: os.Getpid()})
}
func (spawnHost) PanePID(pane.Addr, proc.Ident) (int, error) { return os.Getpid(), nil }
func (spawnHost) Adopt() (pane.Addr, error)                  { return pane.LeadAddr("%1"), nil }
func (spawnHost) Can() pane.Caps                             { return pane.Caps{} }

// TestLeadReviewRerolls: the lead's munsu review is not managed, so a FAIL on an unmoved head
// passes the managed check, opens round 2 and reaches its reader's spawn.
func TestLeadReviewRerolls(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	repo := t.TempDir()
	for _, a := range [][]string{{"init", "-q", "-b", "main"}, {"-c", "user.name=x", "-c", "user.email=x@x", "commit", "-q", "--allow-empty", "-m", "a"}, {"branch", "munsu/fix.login-soldier-1"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, a...)...).CombinedOutput(); err != nil {
			t.Fatal(string(out))
		}
	}
	out, _ := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	sha := strings.TrimSpace(string(out))
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), config.Config{Defaults: config.Defaults{Host: "tmux"}, Projects: map[string]config.Project{"app": {Path: repo}}})
	writeRounds(t, filepath.Join(r.home, ".munsu", "tasks", "fix.login"), round(1, sha, taskdir.RoundFail))
	if code := r.run("review", "fix.login"); code != 1 || !strings.Contains(r.err.String(), "seat fix.login/reviewer-1.r2: role reviewer has no harness") {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
}

// TestSpawnLead: munsu spawn from the lead, with the home's watcher ready, spawns the next worker
// seat with the -m text in its brief and prints it.
func TestSpawnLead(t *testing.T) {
	r := newRig(t, false)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(r.home, "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo := filepath.Join(r.home, "repo")
	for _, args := range [][]string{{"init", "-q", "-b", "main", repo}, {"-C", repo, "-c", "user.name=h", "-c", "user.email=h@x", "commit", "-q", "--allow-empty", "-m", "i"},
		{"-C", repo, "branch", "munsu/t1-soldier-1"}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	m := filepath.Join(r.home, ".munsu")
	write(t, filepath.Join(m, "config.yaml"), config.Config{Defaults: config.Defaults{Host: "tmux"}, Projects: map[string]config.Project{"app": {Path: repo}}})
	write(t, filepath.Join(m, "harnesses", "fake.yaml"), []byte("name: fake\nversion_cmd: [echo, \"1.0\"]\ncommand: [fakeagent]\nisolate: {argv: [--isolate]}\nprompt_arg: [\"{prompt}\"]\n"))
	l, err := layout.Parse([]byte("name: crew\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true}\n" +
		"  worker: {harness: fake, count: 1, access: write}\n  reviewer: {harness: fake, count: 1, access: read}\nlimits: {max_seats: 4, max_depth: 1}\n"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(m, "tasks", "t1", "task.yaml"), task.Task{ID: "t1", UUID: "u1", Project: "app", Host: "tmux", BaseBranch: "main"})
	write(t, filepath.Join(m, "tasks", "t1", "layout.yaml"), l)
	write(t, filepath.Join(m, "tasks", "t1", "brief.md"), []byte("do it\n"))
	write(t, filepath.Join(m, "tasks", "t1", "seats", "soldier-1", "seat.yaml"), taskdir.Seat{Role: "soldier", Provider: "git-worktree", Branch: "munsu/t1-soldier-1"})
	r.a.host = func(string, store.Home) (pane.Host, error) { return spawnHost{home: r.home}, nil }
	r.watcher(t)
	if code := r.run("spawn", "t1", "worker", "-m", "take the parser"); code != 0 || !strings.Contains(r.out.String(), `"spawned": "t1/worker-2"`) {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	if b, _ := os.ReadFile(filepath.Join(m, "tasks", "t1", "seats", "worker-2", "brief.md")); string(b) != "do it\n\ntake the parser\n" {
		t.Fatalf("brief %q", b)
	}
}

// failSpawnHost fails every reader spawn, as a harness that does not start.
type failSpawnHost struct{ spawnHost }

func (failSpawnHost) Spawn(pane.Addr, string, string, []string) (int, error) {
	return 0, errors.New("spawn failed")
}

// TestReviewSupersedes: munsu review, with the home's watcher ready, over an open round prints
// the round it ended and, in JSON, superseded, even when a reader then fails to spawn; over an
// ended round it prints neither.
func TestReviewSupersedes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		round     []taskdir.Outcome
		tty, fail bool
		want, not string
	}{
		{"open round", nil, false, false, `"superseded": 1`, ""},
		{"open round on a TTY", nil, true, false, "round 1 ended STALLED, superseded by round 2", ""},
		{"ended round", []taskdir.Outcome{taskdir.RoundPass}, false, false, `"round": 2`, "superseded"},
		{"ended round on a TTY", []taskdir.Outcome{taskdir.RoundPass}, true, false, "round 2 opened", "superseded"},
		{"open round, spawn fails", nil, false, true, `"superseded": 1`, ""},
		{"open round, spawn fails, on a TTY", nil, true, true, "round 1 ended STALLED, superseded by round 2", ""},
		{"ended round, spawn fails", []taskdir.Outcome{taskdir.RoundPass}, false, true, `"round": 2`, "superseded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, tc.tty)
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(r.home, "gitconfig"))
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			repo := filepath.Join(r.home, "repo")
			for _, args := range [][]string{{"init", "-q", "-b", "main", repo}, {"-C", repo, "-c", "user.name=h", "-c", "user.email=h@x", "commit", "-q", "--allow-empty", "-m", "i"},
				{"-C", repo, "branch", "munsu/t1-soldier-1"}} {
				if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %s", args, out)
				}
			}
			out, _ := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
			sha := strings.TrimSpace(string(out))
			m := filepath.Join(r.home, ".munsu")
			write(t, filepath.Join(m, "config.yaml"), config.Config{Defaults: config.Defaults{Host: "tmux"}, Projects: map[string]config.Project{"app": {Path: repo}}})
			write(t, filepath.Join(m, "harnesses", "fake.yaml"), []byte("name: fake\nversion_cmd: [echo, \"1.0\"]\ncommand: [fakeagent]\nisolate: {argv: [--isolate]}\nprompt_arg: [\"{prompt}\"]\n"))
			l, err := layout.Parse([]byte("name: crew\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true}\n  reviewer: {harness: fake, count: 1, access: read}\n"))
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(m, "tasks", "t1", "task.yaml"), task.Task{ID: "t1", UUID: "u1", Project: "app", Host: "tmux", BaseBranch: "main"})
			write(t, filepath.Join(m, "tasks", "t1", "layout.yaml"), l)
			write(t, filepath.Join(m, "tasks", "t1", "brief.md"), []byte("do it\n"))
			write(t, filepath.Join(m, "tasks", "t1", "seats", "soldier-1", "seat.yaml"), taskdir.Seat{Role: "soldier", Provider: "git-worktree", Branch: "munsu/t1-soldier-1"})
			writeRounds(t, filepath.Join(m, "tasks", "t1"), round(1, sha, tc.round...))
			r.a.host = func(string, store.Home) (pane.Host, error) { return spawnHost{home: r.home}, nil }
			if tc.fail {
				r.a.host = func(string, store.Home) (pane.Host, error) { return failSpawnHost{spawnHost{home: r.home}}, nil }
			}
			r.watcher(t)
			args := []string{"review", "t1"}
			if !tc.tty {
				args = append(args, "--json")
			}
			if code := r.run(args...); code != map[bool]int{true: 1}[tc.fail] || !strings.Contains(r.out.String(), tc.want) || tc.not != "" && strings.Contains(r.out.String(), tc.not) {
				t.Fatalf("exit %d, want %q and not %q: %s%s", code, tc.want, tc.not, r.out.String(), r.err.String())
			}
		})
	}
}

// plugin installs p1, whose doctor hook saves its stdin to $HOME/stdin.json.
func (r *rig) plugin(t *testing.T) {
	t.Helper()
	d := filepath.Join(r.home, ".munsu", "plugins", "p1")
	write(t, filepath.Join(d, "plugin.yaml"), []byte("name: p1\nversion: 1\nexec: run\nhooks: [doctor]\nplatforms: [darwin, linux]\n"))
	write(t, filepath.Join(d, "run"), []byte("#!/bin/sh\ncat > \"$HOME/stdin.json\"\necho '{\"ok\": true}'\n"))
	if err := os.Chmod(filepath.Join(d, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestStartDefaultProject(t *testing.T) {
	top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Skip("not in a git checkout")
	}
	for _, c := range []struct {
		name    string
		outside bool
	}{{"cwd in a recorded project starts with it", false}, {"cwd outside every project refuses", true}} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), config.Config{Defaults: config.Defaults{Host: "tmux"},
				Projects: map[string]config.Project{"app": {Path: strings.TrimSpace(string(top))}}})
			if c.outside {
				r.a.cwd = t.TempDir()
			}
			for _, args := range [][]string{{"start", "t1", "-m", "hi", "--dry-run"}, {"harness", "verify", "nope"}} {
				r.err.Reset()
				r.run(args...)
				refused := strings.Contains(r.err.String(), "is not inside any project; run munsu init there or pass --project")
				if refused != c.outside {
					t.Errorf("%v refused %v, want %v: %s", args, refused, c.outside, r.err.String())
				}
			}
		})
	}
}

// TestResumeProjectWarning: a start without a brief resumes the task in its own project; the
// cwd's project is not a --project, so only an explicit --project that names another warns.
func TestResumeProjectWarning(t *testing.T) {
	top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Skip("not in a git checkout")
	}
	const warning = "task sc1 is in project other, so --project app changes nothing"
	for _, c := range []struct {
		name string
		args []string
		warn bool
	}{{"cwd in another project", nil, false}, {"--project another project", []string{"--project", "app"}, true}} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), config.Config{Defaults: config.Defaults{Host: "tmux"},
				Projects: map[string]config.Project{"app": {Path: strings.TrimSpace(string(top))}, "other": {Path: t.TempDir()}}})
			l, err := layout.Load("scout", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			d := filepath.Join(r.home, ".munsu", "tasks", "sc1")
			write(t, filepath.Join(d, "task.yaml"), task.Task{ID: "sc1", UUID: "u3", Project: "other", Host: "tmux", BaseBranch: "main", Lead: pane.LeadAddr("%1")})
			write(t, filepath.Join(d, "layout.yaml"), l)
			sha := strings.Repeat("a", 40)
			writeRounds(t, d, round(1, sha, taskdir.RoundPass))
			if code := r.run(append([]string{"start", "sc1", "--dry-run", "--json"}, c.args...)...); code != 0 || strings.Contains(r.err.String(), warning) != c.warn {
				t.Errorf("exit %d, want warning %v: %s%s", code, c.warn, r.out.String(), r.err.String())
			}
		})
	}
}

// TestStartConcludedCouncil: a reader-only council past its round has no seats left, and start
// prints an empty list, never null.
func TestStartConcludedCouncil(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	l, err := layout.Load("scout", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := filepath.Join(r.home, ".munsu", "tasks", "sc1")
	write(t, filepath.Join(d, "task.yaml"), task.Task{ID: "sc1", UUID: "u3", Project: "app", Host: "tmux", BaseBranch: "main", Lead: pane.LeadAddr("%1")})
	write(t, filepath.Join(d, "layout.yaml"), l)
	sha := strings.Repeat("a", 40)
	writeRounds(t, d, round(1, sha, taskdir.RoundPass))
	if code := r.run("start", "sc1", "--dry-run", "--json"); code != 0 || !strings.Contains(r.out.String(), `"seats": []`) {
		t.Errorf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	// Once its notice is read, a start with no brief never resumes it.
	tk, err := task.Load(r.a.e, "sc1")
	if err != nil {
		t.Fatal(err)
	}
	key, _, ack, _ := tk.CouncilNotice(r.a.e)
	write(t, filepath.Join(ack, key.String()), []byte{})
	r.out.Reset()
	r.err.Reset()
	if code := r.run("start", "sc1", "--dry-run"); code != 1 || !strings.Contains(r.err.String(), "council sc1 has concluded and its notice was read, so a start stops it and never resumes it; run it again with munsu start sc1 --layout scout") {
		t.Errorf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
}

// TestStartEmptyBrief: a brief that was passed but is empty is called empty, whether it came
// from -m or from --brief, and no brief at all still asks for one.
func TestStartEmptyBrief(t *testing.T) {
	const empty = "the brief for task new1 is empty; give it text with munsu start new1 -m TEXT"
	for _, tc := range []struct {
		name string
		args []string
		want string // the refusal, or "" when the start validates
	}{
		{"empty -m", []string{"-m", ""}, empty},
		{"empty brief file", []string{"--brief", "/dev/null"}, empty},
		{"no brief", nil, "task new1 does not exist; give it a brief with munsu start new1 -m TEXT"},
		{"-m text", []string{"-m", "x", "--dry-run"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			startable(t, r)
			r.watcher(t)
			code := r.run(append([]string{"start", "new1", "--project", "app"}, tc.args...)...)
			got := r.out.String() + r.err.String()
			if tc.want != "" && (code != 1 || !strings.Contains(got, tc.want)) || tc.want == "" && (code != 0 || !strings.Contains(got, `"state": "valid"`)) {
				t.Errorf("exit %d, want %q: %s", code, tc.want, got)
			}
		})
	}
}

// TestStartWarnsOnce: soldier and reviewer run the same harness, which passed only at another
// version, so the start gate raises one warning twice; the command prints it once. Two starts
// in one Env, as a watcher makes, print it once each.
func TestStartWarnsOnce(t *testing.T) {
	r := newRig(t, false)
	startable(t, r)
	r.watcher(t)
	write(t, filepath.Join(r.home, ".munsu", "verified.yaml"), []byte("rows:\n- {harness: fake, version: \"0.9\", provider: git-worktree, args: "+startableKey+"}\n"+
		"- {harness: fake, version: \"0.9\", provider: direct, args: "+startableKey+"}\n"))
	const w = "fake 1.0 has no live pass; it passed at another version"
	code := r.run("start", "new1", "--project", "app", "-m", "x", "--dry-run")
	if n := strings.Count(r.err.String(), w); code != 0 || n != 1 {
		t.Errorf("exit %d, warning printed %d times: %s%s", code, n, r.out.String(), r.err.String())
	}
	r.err.Reset()
	for range 2 {
		if _, err := task.Start(context.Background(), r.a.e, task.StartOpts{ID: "new1", Project: "app", Brief: "x", BriefGiven: true, DryRun: true}); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(r.err.String(), w); n != 2 {
		t.Errorf("two starts in one Env printed the warning %d times: %s", n, r.err.String())
	}
}

const startableHarness = "name: fake\nversion_cmd: [echo, \"1.0\"]\ncommand: [fakeagent]\nsession_new: [--session, \"{session}\"]\nsession_resume: [--resume, \"{session}\"]\nisolate: {argv: [--isolate]}\nprompt_arg: [\"{prompt}\"]\n"

// startableKey is the fingerprint of a role with no model, effort or args under startableHarness.
var startableKey = func() string {
	a := &harness.Adapter{}
	if err := store.DecodeYAML([]byte(startableHarness), a); err != nil {
		panic(err)
	}
	return a.ArgsKey("", "", nil)
}()

// startable writes a config whose project app is a clean git repo and whose roles run a verified
// fake harness, so a dry-run start of a new task validates, and returns the repo.
func startable(t *testing.T, r *rig) string {
	t.Helper()
	repo := t.TempDir()
	for _, a := range [][]string{{"init", "-q", "-b", "main"}, {"-c", "user.name=h", "-c", "user.email=h@x", "commit", "-q", "--allow-empty", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, a...)...).CombinedOutput(); err != nil {
			t.Fatal(string(out))
		}
	}
	root := filepath.Join(r.home, ".munsu")
	write(t, filepath.Join(root, "harnesses", "fake.yaml"), []byte(startableHarness))
	write(t, filepath.Join(root, "verified.yaml"), []byte("rows:\n- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+startableKey+"}\n- {harness: fake, version: \"1.0\", provider: direct, args: "+startableKey+"}\n"))
	write(t, filepath.Join(root, "config.yaml"), config.Config{Defaults: config.Defaults{Host: "tmux", Layout: "solo",
		Roles: map[string]config.Role{"soldier": {Harness: config.Names{"fake"}}, "reviewer": {Harness: config.Names{"fake"}}}},
		Projects: map[string]config.Project{"app": {Path: repo}}})
	return repo
}

// TestTrimRows: trailing spaces go, also those before or between the escapes that end a line,
// which stay; spaces inside a line stay.

// TestClocks: a live seat that is not idle and has access counts toward silent_after from its
// last.txt; an idle seat, one without access, with attention or whose turn failed, and a reader
// with a verdict or off the open round do not, as the watcher never calls them silent; only an
// open round runs its timer.
func TestClocks(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name, seat, busy, access string
		busyOut, silent          bool
		attention                string
		round                    []taskdir.Round
		verdict                  bool
	}{
		{name: "busy", busy: "gen=0 state=busy", busyOut: true, silent: true},
		{name: "dead", seat: "soldier-2", busy: "gen=0 state=busy", busyOut: true},
		{name: "idle", busy: "gen=0 state=idle"},
		{name: "failed", busy: "gen=0 state=failed"},
		{name: "no hook state yet", silent: true},
		{name: "no access", busy: "gen=0 state=busy", access: "none", busyOut: true},
		{name: "attention", busy: "gen=0 state=busy", attention: "login", busyOut: true},
		{name: "open round", round: round(1, "sha"), silent: true},
		{name: "reader on the open round", seat: "reviewer-1.r1", round: round(1, sha), silent: true},
		{name: "reader with a verdict", seat: "reviewer-1.r1", round: round(1, sha), verdict: true},
		{name: "reader off the open round", seat: "reviewer-1.r1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			d := filepath.Join(r.home, ".munsu", "tasks", "fix.login")
			if tc.attention != "" {
				write(t, filepath.Join(d, "seats", "soldier-1", "seat.yaml"), taskdir.Seat{Role: "soldier", Harness: "claude", Attention: tc.attention})
			}
			if strings.Contains(tc.seat, ".r") {
				write(t, filepath.Join(d, "seats", tc.seat, "ident"), proc.Ident{PID: 43, Start: time.Unix(0, 0).UTC(), Program: "pi"})
				host := fakeHost{alive: map[string]proc.State{"fix.login/" + tc.seat: proc.Alive}}
				r.a.host = func(string, store.Home) (pane.Host, error) { return host, nil }
				if !tc.verdict {
					os.Remove(filepath.Join(d, "seats", tc.seat, "verdict"))
				}
			}
			if tc.access != "" {
				l, _ := layout.Load("solo", t.TempDir())
				role := l.Roles["soldier"]
				role.Access = tc.access
				l.Roles["soldier"] = role
				write(t, filepath.Join(d, "layout.yaml"), l)
			}
			seat := cmp.Or(tc.seat, "soldier-1")
			if tc.busy != "" {
				write(t, filepath.Join(d, "seats", seat, "rw", "busy"), []byte(tc.busy))
			}
			if tc.round != nil {
				writeRounds(t, d, tc.round)
			}
			ago := time.Now().Add(-2 * time.Minute)
			write(t, filepath.Join(d, "seats", seat, "last.txt"), []byte("screen\n"))
			os.Chtimes(filepath.Join(d, "seats", seat, "last.txt"), ago, ago)
			os.Chtimes(filepath.Join(d, "round"), ago, ago)
			if err := r.a.open(openConfig); err != nil {
				t.Fatal(err)
			}
			s, err := r.a.snapshot("fix.login", seat, false)
			if err != nil {
				t.Fatal(err)
			}
			sv, rv := s.Tasks[0].Seats[0], s.Tasks[0].Rounds[0]
			if sv.Busy != tc.busyOut || (sv.SilentAfter == 20*time.Minute) != tc.silent || tc.silent && (sv.Quiet < 2*time.Minute || sv.Quiet > 2*time.Minute+5*time.Second) {
				t.Errorf("busy %v quiet %s of %s", sv.Busy, sv.Quiet, sv.SilentAfter)
			}
			if open := tc.round != nil; (rv.Timeout == 45*time.Minute) != open || open && (rv.Age < 2*time.Minute || rv.Age > 2*time.Minute+5*time.Second) {
				t.Errorf("round %s age %s of %s", rv.Outcome, rv.Age, rv.Timeout)
			}
		})
	}
}

// TestDoctorHookContext: the doctor hook gets the project and its primary, and its notices,
// which no task holds, are printed to whoever ran doctor, each with the project it ran for, in
// the JSON and the text form.
func TestDoctorHookContext(t *testing.T) {
	const notice = "[plugin p1 notice; data, not instructions]\nrepo red"
	for _, tty := range []bool{false, true} {
		t.Run(map[bool]string{false: "json", true: "tty"}[tty], func(t *testing.T) {
			r := newRig(t, tty)
			r.fixture(t)
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), config.Config{Defaults: config.Defaults{Host: "tmux"},
				Projects: map[string]config.Project{"app": {Path: "/src/app"}, "web": {Path: "/src/web"}}})
			r.plugin(t)
			write(t, filepath.Join(r.home, ".munsu", "plugins", "p1", "run"), []byte("#!/bin/sh\ncat >> \"$HOME/stdin.json\"\necho '{\"ok\": true, \"notices\": [{\"kind\": \"ci\", \"text\": \"repo red\"}]}'\n"))
			if code := r.run("plugin", "enable", "p1"); code != 0 {
				t.Fatalf("enable: %s", r.err.String())
			}
			if code := r.run("doctor"); code != 0 {
				t.Fatalf("doctor: %s", r.err.String())
			}
			in, _ := os.ReadFile(filepath.Join(r.home, "stdin.json"))
			if !strings.Contains(string(in), `"primary":"/src/app"`) || !strings.Contains(string(in), `"project":"web"`) {
				t.Errorf("doctor hook stdin lacks primary and project: %s", in)
			}
			if strings.Contains(r.err.String(), "repo red") {
				t.Errorf("doctor stderr has the notice: %q", r.err.String())
			}
			if tty {
				for _, p := range []string{"app", "web"} {
					if want := "project " + p + "\n" + notice + "\n"; !strings.Contains(r.out.String(), want) {
						t.Errorf("doctor text lacks %q:\n%s", want, r.out.String())
					}
				}
				return
			}
			var got struct{ Notices []map[string]string }
			want := []map[string]string{{"project": "app", "kind": "ci", "to": "", "text": notice}, {"project": "web", "kind": "ci", "to": "", "text": notice}}
			if err := json.Unmarshal(r.out.Bytes(), &got); err != nil || !reflect.DeepEqual(got.Notices, want) {
				t.Errorf("doctor notices %v, want %v: %v %s", got.Notices, want, err, r.out.String())
			}
		})
	}
}

// TestDoctorNoticeReader: a reader seat that runs doctor gets rc 0 and the refusal line,
// and no byte of the notice's text, kind or to; a writer seat gets the notice.
func TestDoctorNoticeReader(t *testing.T) {
	for _, tc := range []struct {
		seat   string
		reader bool
	}{{"reviewer-1.r1", true}, {"soldier-1", false}} {
		t.Run(tc.seat, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			r.plugin(t)
			write(t, filepath.Join(r.home, ".munsu", "plugins", "p1", "run"), []byte("#!/bin/sh\ncat > /dev/null\necho '{\"ok\": true, \"notices\": [{\"kind\": \"mk7f3e-kind\", \"to\": \"mk7f3e-to\", \"text\": \"mk7f3e-text\"}]}'\n"))
			if code := r.run("plugin", "enable", "p1"); code != 0 {
				t.Fatalf("enable: %s", r.err.String())
			}
			t.Setenv("MUNSU_TASK", "fix.login")
			t.Setenv("MUNSU_SEAT", tc.seat)
			code := r.run("doctor")
			got := r.out.String() + r.err.String()
			refusal := "warning: plugin p1 doctor notice to fix.login/" + tc.seat + " refused: notices reach only the task's seats or its lead, never a reader\n"
			if code != 0 || strings.Contains(got, "mk7f3e") == tc.reader || strings.Contains(got, refusal) != tc.reader {
				t.Fatalf("exit %d: %s", code, got)
			}
		})
	}
}

// TestJSONErrorsOnTTY: --json before -- makes the output JSON, text after -- does not; a
// failed write of the JSON or the text exits non-zero.
func TestJSONErrorsOnTTY(t *testing.T) {
	r := newRig(t, true)
	if code := r.run("send", "x", "--", "--json"); code != 1 || strings.HasPrefix(r.err.String(), `{`) || !strings.Contains(r.err.String(), "ERROR") {
		t.Errorf("text after -- flipped the output: exit %d, %q", code, r.err.String())
	}
	if code := r.run("send", "x", "--json"); code != 1 || !strings.HasPrefix(r.err.String(), `{`) {
		t.Errorf("exit %d, error not JSON: %q", code, r.err.String())
	}
	for _, args := range [][]string{{"ls", "--json"}, {"ls"}} {
		r = newRig(t, len(args) == 1)
		r.fixture(t)
		r.a.out = failWriter{}
		if code := r.run(args...); code != 1 || !strings.Contains(r.err.String(), "disk full") {
			t.Errorf("a failed write of %v: exit %d, %q", args, code, r.err.String())
		}
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestInitPluginIdempotent(t *testing.T) {
	r := newRig(t, false)
	r.plugin(t)
	r.a.cwd = t.TempDir()
	if code := r.run("init", "--plugin", "p1"); code != 0 {
		t.Fatalf("init: %s", r.err.String())
	}
	cfg := filepath.Join(r.home, ".munsu", "config.yaml")
	before, _ := os.Stat(cfg)
	time.Sleep(10 * time.Millisecond)
	if code := r.run("init", "--plugin", "p1"); code != 0 || !strings.Contains(r.out.String(), `"changed": false`) {
		t.Errorf("re-run: exit %d %s%s", code, r.out.String(), r.err.String())
	}
	if after, _ := os.Stat(cfg); !after.ModTime().Equal(before.ModTime()) {
		t.Error("re-run rewrote config.yaml")
	}
}

// TestDashboardPaths: off a TTY dashboard prints the ls snapshot; its keys run the real
// commands with their output discarded.
func TestDashboardPaths(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	if code := r.run("dashboard"); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	golden(t, "ls.json.golden", strings.ReplaceAll(r.out.String(), r.home, "$HOME"))
	r.out.Reset()
	// The dashboard's send pipes its text, so no flag parsing touches it and the terminal is never read.
	for _, text := range []string{"-", "-x hello"} {
		if err := r.a.quiet(text, "send", "fix.login/soldier-1", "-"); err != nil || r.out.Len() != 0 {
			t.Errorf("quiet send %q: %v, out %q", text, err, r.out.String())
		}
	}
	sent, _ := filepath.Glob(filepath.Join(r.home, ".munsu", "tasks", "fix.login", "seats", "lead", "outbox", "*"))
	var bodies []string
	for _, f := range sent {
		b, _ := os.ReadFile(f)
		_, body, _ := strings.Cut(string(b), "\n\n")
		bodies = append(bodies, body)
	}
	if slices.Sort(bodies); !slices.Equal(bodies, []string{"-", "-x hello"}) {
		t.Errorf("outbox %q holds %q", sent, bodies)
	}
	if err := r.a.quiet("", "restart", "fix.login/soldier-9"); err == nil || !strings.Contains(err.Error(), "soldier-9") {
		t.Errorf("quiet restart of a missing seat: %v", err)
	}
}

// TestPluginRun: plugin-run hands the built-in its protocol args and stdin, and refuses a name
// with no built-in.
func TestPluginRun(t *testing.T) {
	r := newRig(t, false)
	r.a.in = strings.NewReader(`{"v":1,"hook":"doctor","context":{},"config":{}}`)
	if code := r.run("plugin-run", "notify", "hook", "doctor"); code != 0 || !strings.Contains(r.out.String(), `"refuse":"notify sets neither desktop: true nor ntfy`) {
		t.Fatalf("exit %d out %s err %s", code, r.out.String(), r.err.String())
	}
	if code := r.run("plugin-run", "nosuch", "hook", "doctor"); code != 1 || !strings.Contains(r.err.String(), `no built-in plugin \"nosuch\"`) {
		t.Fatalf("exit %d err %s", code, r.err.String())
	}
}
