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
	"net/http"
	"net/http/httptest"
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

// Text views show local time, so a fixed zone keeps what they print the same on every machine.
func init() { time.Local = time.FixedZone("", 7*3600) }

// atStart is a runner made before any test's signal.Notify, so it reads the signals the test
// binary inherited ignored.
var atStart = plugin.NewRunner()

type fakeHost struct {
	pane.Host
	alive  map[string]proc.State
	asked  map[string]int // Alive calls per tag, when set
	screen []string
	// kept are the dead seats whose pane the host keeps open; a pane neither alive nor kept is
	// gone.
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

type failReader struct{ t testing.TB }

func (r failReader) Read([]byte) (int, error) {
	r.t.Error("init read stdin without a TTY")
	return 0, io.EOF
}

type rig struct {
	a        *app
	out, err bytes.Buffer
	home     string
	h        store.Home
	host     fakeHost
	// lock is watch.lock, held while a watcher runs (watcher).
	lock *os.File
	// managed are the user manager calls, which fail with managerErr.
	managed    []string
	managerErr error
	// launched counts the background watchers a lead's command started, each made ready here.
	launched int
}

func newRig(t testing.TB, tty bool) *rig {
	t.Helper()
	// Resolved, so a path munsu resolves reads the same as $HOME on every platform.
	home, err := filepath.EvalSymlinks(t.TempDir())
	noErr(t, err)
	cwd, err := os.Getwd()
	noErr(t, err)
	h, err := store.Open([]string{"HOME=" + home})
	noErr(t, err)
	r := &rig{home: home, h: h}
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
		inboxPoll: 5 * time.Millisecond, waitInbox: task.WaitPastNotices, sys: task.OS(), runner: atStart, cwd: cwd, environ: os.Environ()}
	r.a.launchWatch = func(store.Home, []string, string) (*os.Process, <-chan error, error) {
		r.launched++
		r.lock = nil
		r.watcher(t)
		p, err := os.FindProcess(os.Getpid())
		return p, nil, err
	}
	// The machine's own agent and shell are not the fixture's.
	r.a.sys.Ancestry = func() ([]string, error) { return nil, nil }
	r.a.bgReady = 30 * time.Second
	return r
}

// launchChild makes r's background watcher a child that sleeps, which ready makes the home's ready
// watcher; once the test ends it asserts the child runs still, ready, or was ended, not.
func launchChild(t *testing.T, r *rig, ready bool) {
	noWatcher(t, r)
	r.a.bgReady = 300 * time.Millisecond
	r.a.launchWatch = func(store.Home, []string, string) (*os.Process, <-chan error, error) {
		r.launched++
		c := exec.Command("sleep", "30")
		noErr(t, c.Start())
		exited, reaped := make(chan error, 1), make(chan struct{})
		go func() { exited <- c.Wait(); close(reaped) }()
		t.Cleanup(func() {
			select {
			case <-reaped:
				if ready {
					t.Errorf("the ready watcher, pid %d, was ended", c.Process.Pid)
				}
			default:
				if !ready {
					t.Errorf("the watcher that was not ready, pid %d, runs still", c.Process.Pid)
				}
				c.Process.Kill()
				<-reaped
			}
		})
		if ready {
			id, err := proc.Probe(c.Process.Pid)
			noErr(t, err)
			now := time.Now()
			r.lock = nil
			r.watcher(t)
			write(t, r.h.WatchBeat(), beat.Beat{Ident: id, Ready: now, Time: now, Exe: beat.Exe{Ino: 1}})
		}
		return c.Process, exited, nil
	}
}

// run runs munsu with the test process's env as it is now: cli tests set it with t.Setenv, and
// the app reads the copy newRig and each run take.
func (r *rig) run(args ...string) int {
	r.out.Reset()
	r.err.Reset()
	r.a.environ = os.Environ()
	return r.a.run(args)
}

// doneRec is the dir of tasks/.done record name, listed in the index as a stop lists the record it
// moves.
func doneRec(t testing.TB, h store.Home, name string) string {
	t.Helper()
	noErr(t, task.IndexDone(task.Env{Home: h}, name))
	return h.Done(name)
}

func write(t testing.TB, path string, v any) {
	t.Helper()
	noErr(t, os.MkdirAll(filepath.Dir(path), 0o700))
	data, ok := v.([]byte)
	if !ok {
		var err error
		if data, err = yaml.Marshal(v); err != nil {
			t.Fatal(err)
		}
	}
	noErr(t, os.WriteFile(path, data, 0o600))
}

func round(n int, sha string, outs ...taskdir.Outcome) []taskdir.Round {
	rs := []taskdir.Round{{N: n, Sha: sha, Outcome: taskdir.RoundOpen}}
	for _, o := range outs {
		rs = append(rs, taskdir.Round{N: n, Sha: sha, Outcome: o})
	}
	return rs
}

func keepExit(t *testing.T, dir, seat, why string) {
	t.Helper()
	noErr(t, taskdir.Dir(dir).Seat(seat).KeepExit(0, why))
}

func writeRounds(t testing.TB, dir string, rs []taskdir.Round) {
	t.Helper()
	d := taskdir.Dir(dir)
	noErr(t, os.MkdirAll(dir, 0o700))
	if err := os.Remove(d.Round()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	noErr(t, d.AppendRounds(rs...))
}

func (r *rig) fixture(t testing.TB) {
	t.Helper()
	r.watcher(t)
	d := r.h.Tasks("fix.login")
	l, err := layout.Load("solo", t.TempDir())
	noErr(t, err)
	write(t, r.h.Config(), config.Config{Labels: map[string]string{"lead": "general"},
		Defaults: config.Defaults{Host: "tmux"}, Projects: map[string]config.Project{"app": {Path: r.home}}})
	td := taskdir.Dir(d)
	s1, s2, rv := td.Seat("soldier-1"), td.Seat("soldier-2"), td.Seat("reviewer-1.r1")
	write(t, td.TaskYAML(), task.Task{ID: "fix.login", UUID: "u1", Project: "app", Host: "tmux", BaseBranch: "main",
		Lead: pane.LeadAddr("%1"), Plugins: []string{"acme"}, Dynamic: map[string]int{"soldier-2": 1}})
	write(t, td.LayoutYAML(), l)
	write(t, td.Brief(), []byte("fix the login\n"))
	sha := strings.Repeat("a", 40)
	writeRounds(t, d, round(1, sha, taskdir.RoundPass))
	write(t, s1.SeatYAML(), taskdir.Seat{Role: "soldier", Harness: "claude", Branch: "munsu/fix.login-soldier-1"})
	write(t, s1.Ident(), proc.Ident{PID: 42, Start: time.Unix(0, 0).UTC(), Program: "claude"})
	write(t, s2.SeatYAML(), taskdir.Seat{Role: "soldier", Harness: "claude"})
	write(t, rv.SeatYAML(), taskdir.Seat{Role: "reviewer", Harness: "pi"})
	noErr(t, rv.WriteMark(taskdir.Mark{Verdict: taskdir.VerdictPass, Rest: "req1"}))
	write(t, rv.Body("req1"), []byte("## Remember\n- keep\n\n# Review\n\nlooks \x1b[1mgood\x1b[0m\nsecond line\n"))
	write(t, filepath.Join(td.Seat("lead").Inbox(), "m1"), taskdir.Message("fix.login/soldier-1", "fix.login/lead", false, []byte("hi\n")))
	write(t, s1.Transcript(), []byte("\x1b[2Jstarted\r\n\x1b]52;c;cGF3bmVk\x07typed \x1b[1mbold\x1b[0m\r\n"))
	write(t, filepath.Join(s1.Held(), "m2"), taskdir.Message("fix.login/soldier-1", "fix.login/lead", false, []byte("again\n")))
	write(t, s2.Hold(), []byte{})
	write(t, filepath.Join(d, "seats", "soldier-1", "rw", "status"), []byte("text: \"tests \\e[31mred\\e[0m\\nsecond line\"\npercent: 40\n"))
	write(t, filepath.Join(d, "seats", "soldier-2", "rw", "status"), []byte("text: waiting\npercent: 140\n"))
	write(t, s1.Body("h1"), []byte("done\n\n## Next\n- Merge the PR\n2. Fix \x1b[1mlint\x1b[0m\n\n## Remember\n- keep\n"))
	noErr(t, os.MkdirAll(rv.Transcript(), 0o700))
	noErr(t, os.MkdirAll(filepath.Join(d, "seats", "soldier-1", "rw", "req"), 0o700))
}

func (r *rig) watcher(t testing.TB) {
	t.Helper()
	id, err := proc.Probe(os.Getpid())
	noErr(t, err)
	now := time.Now()
	write(t, r.h.WatchBeat(), beat.Beat{Ident: id, Ready: now, Time: now, Exe: beat.Exe{Ino: 1}})
	if r.lock != nil {
		return
	}
	if r.lock, err = os.OpenFile(r.h.WatchLock(), os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		err = syscall.Flock(int(r.lock.Fd()), syscall.LOCK_EX)
	}
	noErr(t, err)
	t.Cleanup(func() { store.Unflock(r.lock) })
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	p := filepath.Join("testdata", name)
	if *update {
		noErr(t, os.WriteFile(p, []byte(got), 0o644))
	}
	want, err := os.ReadFile(p)
	noErr(t, err)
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
		{"ls-compact.tty.golden", true, 80, false, []string{"ls", "--compact"}},
		{"ls-compact.json.golden", false, 0, false, []string{"ls", "--compact"}},
		{"ls-observed.tty.golden", true, 80, false, []string{"ls", "fix.login"}},
		{"ls-observed.json.golden", false, 0, false, []string{"ls", "fix.login"}},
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
			if strings.HasPrefix(c.name, "ls-observed") {
				humanPanes(true)(t, r)
				// A seat may write the entry: a control sequence in it never reaches the terminal.
				p := taskdir.Dir(r.h.Tasks("fix.login")).ObservedYAML("claude")
				b, err := os.ReadFile(p)
				noErr(t, err)
				write(t, p, []byte(strings.Replace(string(b), "adapter: claude", "adapter: \"\\e[2Jclaude\"", 1)))
			}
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
		asks   bool
	}{
		{"tty prompts", true, iotest.OneByteReader(strings.NewReader("demo\n" + settingsIn(layout.Layouts.Builtins(), false, pane.Tmux, worktree.Direct, "solo"))), nil, "solo", true},
		{"no tty never prompts", false, nil, []string{"--layout", "isolated"}, "isolated", false},
		{"--json never prompts", true, nil, []string{"--json"}, config.DefaultLayout, false},
		{"--json=1 never prompts", true, nil, []string{"--json=1"}, config.DefaultLayout, false},
		{"--json as a flag's value is no --json", true, nil, []string{"--project", "--json"}, config.DefaultLayout, true},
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
			if r.a.prompt != c.asks {
				t.Errorf("prompt %v, want %v", r.a.prompt, c.asks)
			}
			cfg, err := config.Load(r.h)
			noErr(t, err)
			if cfg.Defaults.Layout != c.layout || cfg.Labels["lead"] != "general" || cfg.Defaults.Worktree != "direct" {
				t.Errorf("config %+v", cfg)
			}
			if c.in != nil && cfg.Defaults.Host != "tmux" || len(cfg.Projects) != 1 {
				t.Errorf("host %q projects %v", cfg.Defaults.Host, cfg.Projects)
			}
			if c.in != nil && cfg.Projects["demo"].Path == "" {
				t.Errorf("prompted project name not recorded: %v", cfg.Projects)
			}
			before, _ := os.ReadFile(r.h.Config())
			r.a.in, r.a.prompt = failReader{t}, false
			if code := r.run("init", "--json"); code != 0 || !strings.Contains(r.out.String(), `"changed": false`) {
				t.Errorf("re-run: exit %d %s", code, r.out.String())
			}
			if after, _ := os.ReadFile(r.h.Config()); !bytes.Equal(before, after) {
				t.Errorf("re-run changed config:\n%s\n%s", before, after)
			}
		})
	}
}

const (
	notReady     = "munsu service install"
	unregistered = notReady + ", or munsu watch in the foreground where no user manager should run it"
)

func noWatcher(_ *testing.T, r *rig) { store.Unflock(r.lock) }

func staleWatcher(t *testing.T, r *rig) {
	id, err := proc.Probe(os.Getpid())
	noErr(t, err)
	at := time.Now().Add(-2 * beat.StaleAfter)
	write(t, r.h.WatchBeat(), beat.Beat{Ident: id, Ready: at, Time: at, Exe: beat.Exe{Ino: 1}})
}

func unresolvedService(t *testing.T, r *rig) {
	noWatcher(t, r)
	r.a.svc = func() (*service.Service, error) {
		return nil, errors.New("the user database has no home for this user")
	}
}

func registeredStale(t *testing.T, r *rig) {
	staleWatcher(t, r)
	register(t, r)
}

// humanHost is the Human's tmux server beside the seats': pane %7 runs claude, %8 a seat.
type humanHost struct {
	fakeHost
	fg map[pane.Addr]proc.Ident
}

func (h *humanHost) Can() pane.Caps {
	return pane.Caps{Panes: func() ([]pane.Pane, error) {
		return []pane.Pane{{Addr: pane.ForeignAddr("%7:/tmp/h"), ID: "%7", Where: "main:0.0", Cwd: "/src", Fg: h.fg[pane.ForeignAddr("%7:/tmp/h")]},
			{Addr: pane.ForeignAddr("%8:/tmp/h"), ID: "%8", Where: "main:0.1", Seat: true, Fg: proc.Ident{PID: 8, Program: "claude"}}}, nil
	}, Foreground: func(a pane.Addr) (proc.Ident, error) {
		if id, ok := h.fg[a]; ok {
			return id, nil
		}
		return proc.Ident{}, pane.ErrGone
	}}
}
func (*humanHost) Attach(pane.Addr, proc.Ident) error { return nil }
func (*humanHost) Read(pane.Addr, proc.Ident, int) (pane.Screen, error) {
	return pane.Screen{Lines: []string{"idle"}, Visible: 1}, nil
}

// adoptable is humanPanes(false) with pane %7 adoptable into fix.login's soldier role: claude, a
// stand-in that runs echo for its version with a live pass, keeps a record of the pane's process
// in session 5e551011-….
func adoptable(t *testing.T, r *rig) {
	humanPanes(false)(t, r)
	const sid = "5e551011-0000-4000-8000-00000000abcd"
	ad := "name: claude\nversion_cmd: [echo, \"1.0\"]\ncommand: [claude]\nsession_resume: [--resume, \"{session}\"]\nsession_store: claude\n"
	write(t, r.h.Harnesses("claude.yaml"), []byte(ad))
	a, err := harness.Load("claude", r.h.Harnesses())
	noErr(t, err)
	k := a.ArgsKey("", "", nil)
	var rows string
	for _, p := range []string{"direct", "git-worktree", "clone"} {
		rows += "- {harness: claude, version: \"1.0\", provider: " + p + ", args: " + k + "}\n"
	}
	write(t, r.h.Verified(), []byte("rows:\n"+rows))
	d := taskdir.Dir(r.h.Tasks("fix.login"))
	l, err := layout.Load("solo", t.TempDir())
	noErr(t, err)
	s := l.Roles["soldier"]
	s.Harness = config.Names{"claude"}
	l.Roles["soldier"] = s
	write(t, d.LayoutYAML(), l)
	write(t, filepath.Join(r.home, ".claude", "sessions", "7.json"), []byte(fmt.Sprintf(`{"pid":7,"sessionId":%q,"procStart":%q,"kind":"interactive"}`, sid, time.Unix(7, 0).UTC().Format("Mon Jan _2 15:04:05 2006"))))
	write(t, filepath.Join(r.home, ".claude", "projects", "-src", sid+".jsonl"), []byte("{}\n"))
}

// humanPanes makes r's tmux the Human's server too; with claim, fix.login observes pane %7 as
// claude.
func humanPanes(claim bool) func(*testing.T, *rig) {
	return func(t *testing.T, r *rig) {
		h := &humanHost{fakeHost: r.host, fg: map[pane.Addr]proc.Ident{pane.ForeignAddr("%7:/tmp/h"): {PID: 7, Start: time.Unix(7, 0), Program: "claude"}}}
		r.a.host = func(string, store.Home) (pane.Host, error) { return h, nil }
		if claim {
			if code := r.run("observe", "%7", "--task", "fix.login"); code != 0 {
				t.Fatalf("observe exit %d: %s", code, r.err.String())
			}
		}
	}
}

// goneObserved is humanPanes(true) once pane %7 runs another process.
func goneObserved(t *testing.T, r *rig) {
	humanPanes(true)(t, r)
	h, _ := r.a.host("tmux", r.h)
	h.(*humanHost).fg[pane.ForeignAddr("%7:/tmp/h")] = proc.Ident{PID: 70, Program: "zsh"}
}

func registeredStopped(t *testing.T, r *rig) {
	noWatcher(t, r)
	register(t, r)
}

func register(t *testing.T, r *rig) {
	s, _ := r.a.svc()
	reg, err := s.Registration(r.h, os.Environ())
	noErr(t, err)
	write(t, reg, []byte{})
}

func serviceAt(t *testing.T, r *rig, pid, next int, web ...func()) (string, int) {
	root, err := filepath.EvalSymlinks(r.h.Root)
	noErr(t, err)
	label := service.Label(os.Getuid(), root)
	beats := func(pid int) {
		id, err := proc.Probe(pid)
		noErr(t, err)
		at := time.Now()
		write(t, r.h.WatchBeat(), beat.Beat{Ident: id, Service: label, Ready: at, Time: at, Exe: beat.Exe{Ino: 1}})
	}
	beats(pid)
	r.a.svc = func() (*service.Service, error) {
		return service.New("darwin", r.home, os.Getuid(), func(_ time.Duration, argv ...string) error {
			switch {
			case argv[1] == "print":
				return errors.New("exit status 113")
			case argv[1] == "bootstrap" && strings.Contains(argv[3], "/munsu.web."):
				web[0]()
			case argv[1] == "bootstrap" && next != 0:
				beats(next)
			}
			return nil
		}), nil
	}
	return label, os.Getpid()
}

// webAt registers a web service whose serve is this process's parent, and after a restart this one.
func webAt(t *testing.T, r *rig) (label string, restart func()) {
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	s, err := r.a.svc()
	noErr(t, err)
	reg, err := s.Web().Registration(r.h, os.Environ())
	noErr(t, err)
	write(t, reg, []byte{})
	label = strings.TrimSuffix(filepath.Base(reg), ".plist")
	beats := func(pid int) {
		id, err := proc.Probe(pid)
		noErr(t, err)
		write(t, r.h.ServeBeat(), beat.Beat{Ident: id, Service: label, Time: time.Now(), Exe: beat.Exe{Ino: 1}, Addr: srv.Listener.Addr().String()})
	}
	beats(os.Getppid())
	return label, func() { beats(os.Getpid()) }
}

func pinOut(t *testing.T, r *rig, want string) {
	t.Cleanup(func() {
		if got := r.out.String(); got != want {
			t.Errorf("stdout %q, want %q", got, want)
		}
	})
}

func entries(t *testing.T, r *rig) []string {
	t.Helper()
	tasks, err := filepath.Glob(r.h.Tasks("*"))
	seats, err2 := filepath.Glob(filepath.Join(taskdir.Dir(r.h.Tasks("*")).Seats(), "*"))
	if err != nil || err2 != nil {
		t.Fatal(err, err2)
	}
	return append(tasks, seats...)
}

// A row with a seat runs as that seat of fix.login. A refusal's tokens are split at "…".
func TestRefusals(t *testing.T) {
	// warns are tokens of a valid row's output: a send or hand-in that only queues says so.
	warns := map[string][]string{
		"send with no ready watcher":                           {"the home's watcher is stopped, so the message waits for it; install its service with munsu service install"},
		"a seat's send beside held mail with no ready watcher": {"so the message waits for it; it moves once a watcher runs", `"held": 1`},
		"a seat's send beside held mail on a TTY":              {"may not include this one", "munsu ls counts it"},
		"send to a held seat on a TTY":                         {"is on hold", "once munsu hold fix.login/soldier-2 --off runs"},
		"a seat's hand-in with no ready watcher":               {"so the hand-in waits for it; it moves once a watcher runs"},
		"status from a seat with no ready watcher":             {"watcher is stopped", "status display waits", "once a watcher runs", `"status": true`},
		"restart with a ready watcher on a TTY":                {"fix.login/soldier-1 restarted", "Next: munsu inbox fix.login --wait --timeout 5m"},
		"send with a stale watcher":                            {"watcher is stale", "the message waits", "munsu watch"},
		"release with no ready watcher":                        {"so the released messages wait for it; install its service with munsu service install"},
		"service status in a seat":                             {"ask the lead with munsu send lead TEXT"},
		"restart with no ready watcher":                        {"started a background watcher for this home", "logging to $HOME/.munsu/watch.log", "munsu service install"},
		"restart whose background watcher is ready in time":    {"started a background watcher for this home"},
		"start with no watcher and no service":                 {"started a background watcher for this home", "new1"},
		"start --dry-run with no watcher and no service":       {"without --dry-run munsu starts one in the background", `"state": "valid"`},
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
		{"status from a seat with no ready watcher", "tmux", "soldier-1", []string{"status", "-m", "x"}, "", noWatcher},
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
		{"ls compact of a seat", "tmux", "", []string{"ls", "fix.login/soldier-1", "--compact"}, "--compact shows tasks…munsu ls fix.login --compact", nil},
		{"ls compact with a transcript", "tmux", "", []string{"ls", "fix.login", "--compact", "--transcript"}, "--compact shows tasks", nil},
		{"ls compact of a task", "tmux", "", []string{"ls", "fix.login", "--compact"}, "", nil},
		{"ls since of every task", "tmux", "", []string{"ls", "--since", "x"}, "--since reads one task…munsu ls <id> --compact", nil},
		{"ls since of a task with a cursor it did not print", "tmux", "", []string{"ls", "fix.login", "--since", "x"}, "", nil},
		{"ls spend of every task", "tmux", "", []string{"ls", "--spend"}, "--spend reads one task…munsu ls <id> --spend", nil},
		{"ls spend with compact", "tmux", "", []string{"ls", "fix.login", "--spend", "--compact"}, "--spend prints alone", nil},
		{"ls spend of a task", "tmux", "", []string{"ls", "fix.login", "--spend"}, "", nil},
		{"ls transcript of a seat without one", "tmux", "", []string{"ls", "fix.login/soldier-2", "--transcript"}, "seat fix.login/soldier-2 has no transcript", nil},
		{"ls transcript that is not a regular file", "tmux", "", []string{"ls", "fix.login/reviewer-1.r1", "--transcript"}, "transcript is not a regular file", nil},
		{"exchange trace of an unknown task", "tmux", "", []string{"exchange", "trace", "fix.logout"}, "no task fix.logout…munsu ls", nil},
		{"exchange trace of a task", "tmux", "", []string{"exchange", "trace", "fix.login"}, "", nil},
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
		{"service install in a seat", "tmux", "soldier-1", []string{"service", "install"}, "a seat cannot manage the watcher service; ask the lead…munsu send lead TEXT", nil},
		{"service restart in a seat", "tmux", "soldier-1", []string{"service", "restart"}, "a seat cannot manage the watcher service; ask the lead…munsu send lead TEXT", nil},
		{"service uninstall in a seat that reports to a seat", "tmux", "helper-1", []string{"service", "uninstall"}, "a seat cannot manage the watcher service; ask soldier-1…munsu send soldier-1 TEXT", func(t *testing.T, r *rig) {
			l, err := layout.Load("solo", t.TempDir())
			noErr(t, err)
			l.Roles["helper"] = layout.Role{Harness: config.Names{"claude"}, Count: 1, Access: layout.AccessWrite, ReportsTo: "soldier", Prompt: "soldier.md"}
			write(t, filepath.Join(r.h.Tasks("fix.login"), "layout.yaml"), l)
		}},
		{"service status in a seat", "tmux", "soldier-1", []string{"service", "status"}, "", nil},
		{"service install web in a seat", "tmux", "soldier-1", []string{"service", "install", "web"}, "a seat cannot manage the web service; ask the lead…munsu send lead TEXT", nil},
		{"service install of a service there is not", "tmux", "", []string{"service", "install", "wbe"}, "no service \\\"wbe\\\"…or name web", nil},
		{"service install from the lead", "tmux", "", []string{"service", "install"}, "", func(t *testing.T, r *rig) {
			label, self := serviceAt(t, r, os.Getpid(), 0)
			reg := filepath.Join(r.home, "Library", "LaunchAgents", label+".plist")
			pinOut(t, r, fmt.Sprintf("{\n  \"changed\": true,\n  \"manager\": \"launchd\",\n  \"pid\": %d,\n  \"registration\": %q,\n  \"service\": %q,\n  \"state\": \"ready\"\n}\n", self, reg, label))
		}},
		{"service restart from the lead", "tmux", "", []string{"service", "restart"}, "", func(t *testing.T, r *rig) {
			label, self := serviceAt(t, r, os.Getppid(), os.Getpid())
			pinOut(t, r, fmt.Sprintf("{\n  \"pid\": %d,\n  \"previous_pid\": %d,\n  \"service\": %q,\n  \"state\": \"ready\"\n}\n", self, os.Getppid(), label))
		}},
		{"service restart with the web registered", "tmux", "", []string{"service", "restart"}, "", func(t *testing.T, r *rig) {
			web, restart := webAt(t, r)
			label, self := serviceAt(t, r, os.Getppid(), os.Getpid(), restart)
			pinOut(t, r, fmt.Sprintf("{\n  \"pid\": %d,\n  \"previous_pid\": %d,\n  \"service\": %q,\n  \"state\": \"ready\",\n  \"web\": {\n    \"pid\": %[1]d,\n    \"previous_pid\": %[2]d,\n    \"service\": %[4]q,\n    \"state\": \"ready\"\n  }\n}\n", self, os.Getppid(), label, web))
		}},
		{"service status with the web registered", "tmux", "", []string{"service", "status"}, "", func(t *testing.T, r *rig) {
			serviceAt(t, r, os.Getpid(), 0)
			web, _ := webAt(t, r)
			t.Cleanup(func() {
				var st service.Status
				if err := json.Unmarshal(r.out.Bytes(), &st); err != nil || st.Watcher != "ready" || st.Web == nil || st.Web.Service != web || st.Web.PID != os.Getppid() {
					t.Errorf("status %s, %v", r.out.String(), err)
				}
			})
		}},
		{"start with no ready watcher of a registered service", "tmux", "", []string{"start", "new1", "--project", "app", "-m", "x"}, "restart its service with munsu service restart", registeredStopped},
		{"start with no watcher and no service", "tmux", "", []string{"start", "new1", "--project", "app", "-m", "x"}, "", func(t *testing.T, r *rig) {
			noWatcher(t, r)
			noErr(t, os.RemoveAll(r.h.Tasks("fix.login")))
			startable(t, r)
			r.a.host = func(string, store.Home) (pane.Host, error) { return spawnHost{h: r.h}, nil }
		}},
		{"start --dry-run with no ready watcher of a registered service", "tmux", "", []string{"start", "new1", "--project", "app", "-m", "x", "--dry-run"}, "restart its service with munsu service restart", registeredStopped},
		{"start --dry-run with no watcher and no service", "tmux", "", []string{"start", "new1", "--project", "app", "-m", "x", "--dry-run"}, "", func(t *testing.T, r *rig) {
			noWatcher(t, r)
			noErr(t, os.RemoveAll(r.h.Tasks("fix.login")))
			startable(t, r)
		}},
		{"start with a ready watcher", "tmux", "", []string{"start", "new1", "--project", "app", "-m", "x"}, "", func(t *testing.T, r *rig) {
			// fix.login's direct writer would hold the new task's primary.
			noErr(t, os.RemoveAll(r.h.Tasks("fix.login")))
			startable(t, r)
			r.a.host = func(string, store.Home) (pane.Host, error) { return spawnHost{h: r.h}, nil }
		}},
		{"start on a dirty primary repeats its flags", "tmux", "", []string{"start", "new1", "--project", "app", "-m", "fix it's login", "--layout", "solo", "--harness", "fake", "--wait", "--timeout", "1m"},
			`then run munsu start new1 --harness fake --layout solo -m 'fix it'\\''s login' --project app --timeout 1m --wait`, func(t *testing.T, r *rig) {
				noErr(t, os.RemoveAll(r.h.Tasks("fix.login")))
				write(t, filepath.Join(startable(t, r), "new.txt"), []byte{})
			}},
		{"start on a dirty primary names a multi-line -m as a brief file, on a TTY", "tmux", "", []string{"start", "new1", "--project", "app", "-m", "fix\nlogin"},
			"munsu start new1 --brief FILE --project app…FILE holding the text you gave -m", func(t *testing.T, r *rig) {
				noErr(t, os.RemoveAll(r.h.Tasks("fix.login")))
				write(t, filepath.Join(startable(t, r), "new.txt"), []byte{})
			}},
		{"spawn with a stale watcher", "tmux", "", []string{"spawn", "fix.login", "soldier"}, fmt.Sprintf("watcher is stale…end watcher pid %d…kill -CONT %[1]d && kill %[1]d, then "+notReady+"…munsu watch", os.Getpid()), staleWatcher},
		{"spawn with a stale watcher of a registered service", "tmux", "", []string{"spawn", "fix.login", "soldier"}, "watcher is stale…munsu service restart", registeredStale},
		{"spawn with no ready watcher of a registered service", "tmux", "", []string{"spawn", "fix.login", "soldier"}, "watcher is stopped, so munsu opens no seat pane; restart its service with munsu service restart", registeredStopped},
		{"spawn with no home beside a registered service", "tmux", "", []string{"spawn", "fix.login", "soldier"}, "started a background watcher…no task fix.login", func(t *testing.T, r *rig) {
			registeredStopped(t, r)
			os.RemoveAll(r.h.Root)
		}},
		{"spawn with a ready watcher", "tmux", "", []string{"spawn", "fix.login", "soldier"}, "role soldier is a read or hand-in role", nil},
		// A lead's command with no watcher running and no service registered starts one in the
		// background; a registered service is restarted by its manager, never raced.
		{"restart with no ready watcher", "tmux", "", []string{"restart", "fix.login/soldier-1"}, "", noWatcher},
		{"restart with no ready watcher of a registered service", "tmux", "", []string{"restart", "fix.login/soldier-1"}, "watcher is stopped…restart its service with munsu service restart", registeredStopped},
		{"restart whose background watcher exits", "tmux", "", []string{"restart", "fix.login/soldier-1"}, "could not start a background watcher: it exited before it was ready…read $HOME/.munsu/watch.log", func(t *testing.T, r *rig) {
			noWatcher(t, r)
			r.a.launchWatch = func(store.Home, []string, string) (*os.Process, <-chan error, error) {
				r.launched++
				exited := make(chan error, 1)
				exited <- errors.New("exit status 1")
				return &os.Process{Pid: 1}, exited, nil
			}
		}},
		// A watcher this command launched that is not ready in time is ended, never left running.
		{"restart whose background watcher is never ready", "tmux", "", []string{"restart", "fix.login/soldier-1"}, "could not start a background watcher: it was not ready within…so munsu stopped it, pid…read $HOME/.munsu/watch.log", func(t *testing.T, r *rig) {
			launchChild(t, r, false)
		}},
		{"restart whose background watcher is ready in time", "tmux", "", []string{"restart", "fix.login/soldier-1"}, "", func(t *testing.T, r *rig) {
			launchChild(t, r, true)
		}},
		{"restart with a ready watcher", "tmux", "", []string{"restart", "fix.login/soldier-1"}, "", nil},
		{"restart with a ready watcher on a TTY", "tmux", "", []string{"restart", "fix.login/soldier-1"}, "", nil},
		{"review with no ready watcher of a registered service", "tmux", "", []string{"review", "fix.login"}, "restart its service with munsu service restart", registeredStopped},
		{"review with a ready watcher", "tmux", "", []string{"review", "fix.login"}, "of project app is not a git repository", nil},
		// TestAttach's "a dead seat that saved no screen" row is its nearest valid row, with a
		// ready watcher.
		{"attach to a dead seat with no ready watcher of a registered service", "tmux", "", []string{"attach", "fix.login/soldier-2"}, "restart its service with munsu service restart", func(t *testing.T, r *rig) {
			registeredStopped(t, r)
			r.a.host = func(string, store.Home) (pane.Host, error) { return goneHost{fakeHost: r.host}, nil }
		}},
		{"discover from a seat", "tmux", "soldier-1", []string{"discover"}, "a seat cannot read the Human's panes", humanPanes(false)},
		{"discover", "tmux", "", []string{"discover", "--json"}, "", humanPanes(false)},
		{"observe a munsu seat's pane", "tmux", "", []string{"observe", "%8", "--task", "fix.login"}, "pane %8 is a munsu seat's", humanPanes(false)},
		{"observe a pane observed already", "tmux", "", []string{"observe", "%7", "--task", "fix.login"}, "observed already, as fix.login/claude", humanPanes(true)},
		{"observe without its task", "tmux", "", []string{"observe", "%7"}, "observe needs the task…--task <id>", humanPanes(false)},
		{"observe an agent pane", "tmux", "", []string{"observe", "%7", "--task", "fix.login", "--as", "mine"}, "", humanPanes(false)},
		{"send to an observed pane", "tmux", "", []string{"send", "fix.login/claude", "hi"}, "not a seat: munsu did not launch it…munsu attach fix.login/claude", humanPanes(true)},
		{"restart of an observed pane", "tmux", "", []string{"restart", "fix.login/claude"}, "not a seat: munsu did not launch it", humanPanes(true)},
		{"stop of an observed pane", "tmux", "", []string{"stop", "fix.login", "--seat", "claude"}, "not a seat: munsu did not launch it", humanPanes(true)},
		{"attach to a gone observed pane", "tmux", "", []string{"attach", "fix.login/claude"}, "fix.login/claude is gone…munsu observe --off fix.login/claude", goneObserved},
		{"attach to an observed pane", "tmux", "", []string{"attach", "fix.login/claude"}, "", humanPanes(true)},
		{"drop an observed pane", "tmux", "", []string{"observe", "--off", "fix.login/claude"}, "", humanPanes(true)},
		{"adopt without its task", "tmux", "", []string{"adopt", "%7", "--seat", "soldier-1"}, "adopt needs the task…--task <id>", humanPanes(false)},
		{"adopt with both --role and --seat", "tmux", "", []string{"adopt", "%7", "--task", "fix.login", "--role", "soldier", "--seat", "soldier-1"}, "[role seat] were all set", humanPanes(false)},
		{"adopt into a live seat", "tmux", "", []string{"adopt", "%7", "--task", "fix.login", "--seat", "soldier-1", "--dry-run"}, "seat fix.login/soldier-1 is live…munsu attach fix.login/soldier-1", adoptable},
		{"adopt into an ended seat, dry", "tmux", "", []string{"adopt", "%7", "--task", "fix.login", "--seat", "soldier-2", "--dry-run"}, "", adoptable},
		{"adopt a munsu seat's pane", "tmux", "", []string{"adopt", "%8", "--task", "fix.login", "--seat", "soldier-2", "--dry-run"}, "pane %8 is a munsu seat's", humanPanes(false)},
		{"send with no ready watcher", "tmux", "", []string{"send", "fix.login/soldier-1", "hi"}, "", noWatcher},
		{"send with a stale watcher", "tmux", "", []string{"send", "fix.login/soldier-1", "hi"}, "", staleWatcher},
		{"a seat's send beside held mail with no ready watcher", "tmux", "soldier-1", []string{"send", "lead", "hi"}, "", noWatcher},
		{"a seat's send beside held mail on a TTY", "tmux", "soldier-1", []string{"send", "lead", "hi"}, "", nil},
		{"send to a held seat on a TTY", "tmux", "", []string{"send", "fix.login/soldier-2", "hi"}, "", nil},
		{"a seat's hand-in with no ready watcher", "tmux", "soldier-1", []string{"done"}, "", func(t *testing.T, r *rig) {
			noWatcher(t, r)
			// soldier-1 hands in from a repo of its own, never the test's cwd.
			write(t, taskdir.Dir(r.h.Tasks("fix.login")).Seat("soldier-1").SeatYAML(),
				taskdir.Seat{Role: "soldier", Harness: "claude", Branch: "munsu/fix.login-soldier-1", Tree: worktree.Tree{Path: startable(t, r)}})
		}},
		{"inbox with no ready watcher", "tmux", "", []string{"inbox"}, "", noWatcher},
		{"release with no ready watcher", "tmux", "", []string{"release", "fix.login/soldier-1"}, "", noWatcher},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, strings.HasSuffix(c.name, "on a TTY"))
			r.fixture(t)
			if c.seat != "" {
				t.Setenv("MUNSU_TASK", "fix.login")
				t.Setenv("MUNSU_SEAT", c.seat)
			}
			write(t, r.h.Config(), config.Config{Defaults: config.Defaults{Host: c.host,
				Roles: map[string]config.Role{"soldier": {Harness: config.Names{"claude"}}, "reviewer": {Harness: config.Names{"pi"}}}},
				Projects: map[string]config.Project{"app": {Path: r.home}}})
			if c.setup != nil {
				c.setup(t, r)
			}
			before := entries(t, r)
			code := r.run(c.args...)
			got := strings.ReplaceAll(r.err.String(), r.home, "$HOME")
			if launches := c.refusal == "" && warns[c.name] != nil && strings.Contains(warns[c.name][0], "background watcher") || strings.Contains(c.refusal, "background watcher"); (r.launched == 1) != launches || r.launched > 1 {
				t.Errorf("%d background watchers started, want launch %v: %s", r.launched, launches, got)
			}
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
			if next := strings.Contains(got, "Next:"); next && !slices.ContainsFunc(warns[c.name], func(w string) bool { return strings.HasPrefix(w, "Next:") }) {
				t.Errorf("a Next line off a TTY, in a seat or on a refusal: %s", got)
			}
		})
	}
}

func TestProcessPATH(t *testing.T) {
	for _, tc := range []struct{ name, home, want string }{
		{"a home", "HOME=/h", "/usr/bin:/h/.munsu/bin"},
		{"no home", "HOME=", "/h/.munsu/tasks/t/seats/w/rw:/usr/bin:/h/.munsu/bin"},
	} {
		if got := processPATH([]string{tc.home, "PATH=bin:/h/.munsu/tasks/t/seats/w/rw:/usr/bin:.:/h/.munsu/bin"}); got != tc.want {
			t.Errorf("%s: PATH %q, want %q", tc.name, got, tc.want)
		}
	}
	// Execute filters PATH before any lookup, so ls's pane host cannot resolve tmux from a
	// relative entry.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", "bin:/usr/bin")
	args, stdout := os.Args, os.Stdout
	devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	noErr(t, err)
	os.Args, os.Stdout = []string{"munsu", "ls", "--compact", "--json"}, devnull
	Execute()
	os.Args, os.Stdout = args, stdout
	devnull.Close()
	if got := os.Getenv("PATH"); got != "/usr/bin" {
		t.Errorf("ls: PATH %q", got)
	}
}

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
		dir := r.h.Tasks("fix.login", "seats", "soldier-1", "rw", "req")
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

func TestStopChildrenFlag(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	d := taskdir.Dir(r.h.Tasks("kid"))
	l, _ := layout.Load("solo", t.TempDir())
	write(t, d.TaskYAML(), task.Task{ID: "kid", UUID: "u2", Project: "app", Host: "tmux", Parent: "fix.login/soldier-1"})
	write(t, d.LayoutYAML(), l)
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
			d := taskdir.Dir(r.h.Tasks(id))
			write(t, d.TaskYAML(), k)
			write(t, d.LayoutYAML(), l)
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
		ids, _ := os.ReadDir(r.h.Tasks())
		var names []string
		for _, e := range ids {
			names = append(names, e.Name())
		}
		if dry := strings.Contains(c.args, "--dry-run"); dry != slices.Contains(names, "lone") {
			t.Errorf("%s: tasks %v after the stop", c.args, names)
		}
		// One stopped task has its record to read; several leave only the list.
		step := map[bool]string{true: "Next: munsu ls\n", false: "Next: munsu ls lone\n"}[strings.Contains(c.args, "--children stop")]
		if next := strings.HasSuffix(r.err.String(), step); next != (c.tty && !strings.Contains(c.args, "--dry-run")) || !next && strings.Contains(r.err.String(), "Next:") {
			t.Errorf("%s, tty %v: Next line %v in %q", c.args, c.tty, next, r.err.String())
		}
		if k, err := os.ReadFile(taskdir.Dir(r.h.Tasks("kid2")).TaskYAML()); strings.Contains(c.args, "--dry-run") && !strings.Contains(string(k), "lone/soldier-1") {
			t.Errorf("%s: kid2 %s, %v", c.args, k, err)
		}
	}
	for _, c := range []struct{ args, want string }{
		{"stop lone --children reparent", "kid2 handed to the lead of root task lone (general, pane lead:%1)"},
		{"stop lone --children stop", "child task kid2 is stopped: task lone is stopped and its stop apply is pending"},
	} {
		r := lone(false, "acme")
		if code := r.run(strings.Fields(c.args)...); code != 1 || !strings.Contains(r.err.String(), c.want) ||
			!strings.Contains(r.err.String(), "stop apply failed for acme; fix the plugin, run munsu plugin enable acme, then retry it with munsu stop lone; [plugin acme stop error; data, not instructions] ") {
			t.Errorf("%s, then the stop apply fails: exit %d %s", c.args, code, r.err.String())
		}
	}
	// A stop that finds lone moved by another stop after it stopped kid2 still says so on a TTY:
	// kid2's stop apply, by plugin mover, moves lone to tasks/.done.
	m := lone(true)
	mover := m.h.Plugins("mover")
	write(t, filepath.Join(mover, "plugin.yaml"), []byte("name: mover\nversion: 1\nexec: run\nhooks: [stop]\nplatforms: [darwin, linux]\n"))
	write(t, filepath.Join(mover, "run"), []byte("#!/bin/sh\ncat >/dev/null\nmkdir -p \"$HOME/.munsu/tasks/.done/.by-id/lone\" && : > \"$HOME/.munsu/tasks/.done/.by-id/lone/lone.100\" && mv \"$HOME/.munsu/tasks/lone\" \"$HOME/.munsu/tasks/.done/lone.100\"\necho '{\"ok\": true}'\n"))
	noErr(t, os.Chmod(filepath.Join(mover, "run"), 0o755))
	if code := m.run("plugin", "enable", "mover"); code != 0 {
		t.Fatalf("enable mover: %s", m.err.String())
	}
	write(t, taskdir.Dir(m.h.Tasks("kid2")).TaskYAML(), task.Task{ID: "kid2", UUID: "u4", Project: "app", Host: "tmux", Parent: "lone/soldier-1", Plugins: []string{"mover"}})
	if code := m.run("stop", "lone", "--children", "stop"); code != 0 || !strings.Contains(m.out.String(), "lone already stopped") || !strings.Contains(m.out.String(), "kid2 stopped with its parent") {
		t.Errorf("stop lone --children stop, lone moved by another stop: exit %d, out %q, err %q", code, m.out.String(), m.err.String())
	}
	n := lone(false, "noter")
	noter := n.h.Plugins("noter")
	write(t, filepath.Join(noter, "plugin.yaml"), []byte("name: noter\nversion: 1\nexec: run\nhooks: [stop]\nplatforms: [darwin, linux]\n"))
	write(t, filepath.Join(noter, "run"), []byte("#!/bin/sh\ncat >/dev/null\necho '{\"ok\": true, \"notices\": [{\"kind\": \"x\", \"text\": \"MARK-apply\"}]}'\n"))
	noErr(t, os.Chmod(filepath.Join(noter, "run"), 0o755))
	if code := n.run("plugin", "enable", "noter"); code != 0 {
		t.Fatalf("enable noter: %s", n.err.String())
	}
	if code := n.run("stop", "lone", "--children", "stop"); code != 0 || strings.Count(n.out.String(), "MARK-apply") != 1 || strings.Contains(n.err.String(), "MARK-apply") {
		t.Errorf("stop lone --children stop with a stop hook notice: exit %d, out %q, err %q", code, n.out.String(), n.err.String())
	}
	for _, c := range []struct{ args, seat, role string }{
		{"stop lone --children stop --discard --dry-run", "soldier-1", "soldier"},
		{"stop lone --children stop --dry-run", "reviewer-1.r1", "reviewer"},
		{"stop lone --children reparent --dry-run", "reviewer-1.r1", "reviewer"},
	} {
		r := lone(false)
		write(t, taskdir.Dir(r.h.Tasks("lone")).Seat(c.seat).SeatYAML(), taskdir.Seat{Role: c.role, Harness: "claude"})
		cache := r.h.Cache("lone", c.seat)
		os.MkdirAll(filepath.Dir(cache), 0o700)
		noErr(t, os.Symlink(r.home, cache))
		code := r.run(strings.Fields(c.args)...)
		k, _ := os.ReadFile(taskdir.Dir(r.h.Tasks("kid2")).TaskYAML())
		_, lerr := os.Stat(taskdir.Dir(r.h.Tasks("lone")).TaskYAML())
		if code != 1 || !strings.Contains(r.err.String(), "seat lone/"+c.seat+": ") || strings.Contains(r.err.String(), "stopped with its parent") ||
			strings.Contains(r.err.String(), "handed to") || strings.Contains(r.err.String(), "deleted branch") || lerr != nil || !strings.Contains(string(k), "lone/soldier-1") {
			t.Errorf("%s: exit %d, lone %v, kid2 %s, stderr %s", c.args, code, lerr, k, r.err.String())
		}
	}
}

func TestStopStopped(t *testing.T) {
	r := newRig(t, true)
	r.fixture(t)
	for name, hooks := range map[string]string{"tidy": "stop", "gate": "done"} {
		d := r.h.Plugins(name)
		write(t, filepath.Join(d, "plugin.yaml"), []byte("name: "+name+"\nversion: 1\nexec: run\nhooks: ["+hooks+"]\nplatforms: [darwin, linux]\n"))
		write(t, filepath.Join(d, "run"), []byte("#!/bin/sh\ncat >/dev/null\necho '{\"ok\": true}'\n"))
		noErr(t, os.Chmod(filepath.Join(d, "run"), 0o755))
		if code := r.run("plugin", "enable", name); code != 0 {
			t.Fatalf("enable %s: %s", name, r.err.String())
		}
	}
	l, _ := layout.Load("solo", t.TempDir())
	for _, id := range []string{"old", "pend", "pendj"} {
		d := taskdir.Dir(doneRec(t, r.h, id+".100"))
		write(t, d.TaskYAML(), task.Task{ID: id, UUID: "u-" + id, Project: "app", Host: "tmux", Plugins: []string{"tidy", "gate"}})
		write(t, d.LayoutYAML(), l)
		write(t, d.StopReason(), []byte("stop\n"))
		if id != "old" {
			write(t, d.PendingApply(), []byte("plugins: [tidy, gate]\nevent: u-"+id+"/stop/apply\n"))
		}
	}
	for _, c := range []struct {
		args          string
		code          int
		out, err, not string
	}{
		{"stop pend --dry-run", 0, "tidy, gate is pending, and the real stop runs it; run it with munsu stop pend", "", "ran"},
		{"stop pend", 0, "pend already stopped\nthe pending stop apply of tidy ran\n", "Next: munsu ls", ""},
		{"stop pend", 0, "pend already stopped\n", "Next: munsu ls", "pending stop apply"},
		{"stop old", 0, "old already stopped\n", "Next: munsu ls", "pending stop apply"},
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
			c.not != "" && strings.Contains(r.out.String(), c.not) || c.err == "" && strings.Contains(r.err.String(), "Next:") {
			t.Errorf("%s: exit %d, out %q, err %q", c.args, code, r.out.String(), r.err.String())
		}
	}
}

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
		{"queued by the parent seat, whose task's seats cannot be read", "stop lone --seat soldier-2 --json", false, false, false, "par/seats/soldier-1/rw/outbox", []string{`"dir": "HOME/tasks/par/seats"`, `"unreadable": "open HOME/tasks/par/seats: permission denied"`}},
		{"queued by a seat of the task", "stop lone --seat soldier-2 --json", false, false, false, "lone/seats/soldier-1/rw/outbox", []string{`"dir": "HOME/tasks/lone/seats/soldier-1/rw/outbox"`, `"mail": "` + q + ` from lone/soldier-1"`}},
		{"queued in an outbox that is a link", "stop lone --seat soldier-2 --json", false, false, false, "lone/seats/soldier-1/rw/outbox", []string{`"mail": "` + m + ` from lead, 1 notice from munsu"`, `"queued": []`}},
		{"queued in an outbox that cannot be read", "stop lone --seat soldier-2 --json", false, false, false, "lone/seats/lead/outbox", []string{`"dir": "HOME/tasks/lone/seats/lead/outbox"`, `"unreadable": "open HOME/tasks/lone/seats/lead/outbox: permission denied"`}},
		{"queued and in the inbox", "stop lone --seat soldier-2 --json", false, false, false, "lone/seats/lead/outbox", []string{`"mail": "` + m + ` from lead, ` + q + ` from lead, 1 notice from munsu"`, `"queued": []`}},
		{"queued, in the inbox and read", "stop lone --seat soldier-2 --json", false, true, false, "lone/seats/lead/outbox", []string{`"unread": []`}},
		{"all read", "stop lone --json", false, true, false, "", []string{`"unread": []`}},
		{"retired seat", "stop lone --json", false, false, true, "", []string{`"unread": []`}},
		{"release notice, files dropped", "stop lone --discard --json", false, true, false, "", []string{`"dropped": [`, `"count": 2`, `"left.txt"`, `/soldier-2"`}},
		{"release notice, files dropped, dry run", "stop lone --discard --dry-run --json", false, true, false, "", []string{`"dropped": [`, `"count": 2`, `"left.txt"`}},
		{"release notice, files dropped on a TTY", "stop lone --discard", true, true, false, "", []string{"dropped 2 files (uncommitted, untracked or ignored) with lone/soldier-2's tree", "left.txt"}},
		{"release notice, files dropped on a TTY, dry run", "stop lone --discard --dry-run", true, true, false, "", []string{"would drop 2 files (uncommitted, untracked or ignored) with lone/soldier-2's tree", "left.txt"}},
		{"release notice", "stop lone --discard --json", false, true, false, "", []string{`"unread": []`, `"dropped": []`, `"kind": "wt",`, `"text": "[plugin tree notice; data, not instructions]\nMARK-release"`}},
		{"release notice on a TTY", "stop lone --discard", true, true, false, "", []string{"lone stopped\n"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.tty)
			r.fixture(t)
			d := taskdir.Dir(r.h.Tasks("lone"))
			k, s := task.Task{ID: "lone", UUID: "u3", Project: "app", Host: "tmux", BaseBranch: "main", Lead: pane.LeadAddr("%1"), Dynamic: map[string]int{"soldier-2": 1}},
				taskdir.Seat{Role: "soldier", Harness: "claude", Retired: c.retired}
			if strings.HasPrefix(c.name, "release notice") {
				tree, dir := r.h.Trees("lone", "soldier-2"), r.h.Plugins("tree")
				write(t, filepath.Join(dir, "plugin.yaml"), []byte("name: tree\nversion: 1\nexec: run\nhooks: [worktree]\nplatforms: [darwin, linux]\n"))
				write(t, filepath.Join(dir, "run"), []byte("#!/bin/sh\ncat >/dev/null\necho '{\"ok\":true,\"path\":\""+tree+"\",\"notices\":[{\"kind\":\"wt\",\"text\":\"MARK-release\"}]}'\n"))
				noErr(t, os.Chmod(filepath.Join(dir, "run"), 0o755))
				if code := r.run("plugin", "enable", "tree"); code != 0 {
					t.Fatalf("enable tree: %s", r.err.String())
				}
				os.MkdirAll(tree, 0o700)
				if strings.Contains(c.name, "dropped") {
					if out, err := exec.Command("git", "init", "-q", tree).CombinedOutput(); err != nil {
						t.Fatalf("git init: %v\n%s", err, out)
					}
					write(t, filepath.Join(tree, "left.txt"), []byte("x"))
					write(t, filepath.Join(tree, "right.txt"), []byte("y"))
				}
				k.Plugins, s.Provider, s.Tree = []string{"tree"}, "tree", worktree.Tree{Path: tree}
			}
			write(t, d.TaskYAML(), k)
			name := "solo"
			if strings.Contains(c.args, "--seat") {
				name = "squad" // its soldier is not the hand-in seat, so --seat can retire it
			}
			l, _ := layout.Load(name, t.TempDir())
			write(t, d.LayoutYAML(), l)
			write(t, d.Seat("soldier-2").SeatYAML(), s)
			for _, n := range []string{m, "exit_lone_u3_soldier-2_1", q} {
				if n != q || strings.Contains(c.name, "in the inbox") {
					write(t, filepath.Join(d.Seat("soldier-2").Inbox(), n), taskdir.Message("lead", "lone/soldier-2", false, []byte("hi\n")))
				}
				if c.acked {
					write(t, filepath.Join(string(d), "seats", "soldier-2", "rw", "ack", n), []byte{})
				}
			}
			if c.queued != "" {
				// The from line is the sender's own; the queue's location names the sender.
				write(t, r.h.Tasks(c.queued, q), taskdir.Message("lead", "lone/soldier-2", false, []byte("hi\n")))
			}
			if c.name == "queued in an outbox that is a link" {
				out := r.h.Tasks(c.queued)
				noErr(t, cmp.Or(os.Rename(out, filepath.Join(r.home, "elsewhere")), os.Symlink(filepath.Join(r.home, "elsewhere"), out)))
			}
			if c.name == "queued in an outbox that cannot be read" {
				out := r.h.Tasks(c.queued)
				os.Chmod(out, 0)
				t.Cleanup(func() { os.Chmod(out, 0o700) })
			}
			if strings.HasPrefix(c.queued, "par/") {
				k.Parent, k.Lead = "par/soldier-1", pane.Addr{}
				write(t, d.TaskYAML(), k)
				par := taskdir.Dir(r.h.Tasks("par"))
				write(t, par.TaskYAML(), task.Task{ID: "par", UUID: "u4", Project: "app", Host: "tmux", BaseBranch: "main", Lead: pane.LeadAddr("%1")})
				write(t, par.LayoutYAML(), l)
				if strings.Contains(c.name, "cannot be read") {
					os.Chmod(par.Seats(), 0)
					t.Cleanup(func() { os.Chmod(par.Seats(), 0o700) })
				}
			}
			code := r.run(strings.Fields(c.args)...)
			out := strings.ReplaceAll(r.out.String(), r.h.Root, "HOME")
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
			if printed := strings.Contains(r.err.String(), "\nMARK-release"); printed != (c.tty && strings.HasPrefix(c.name, "release notice") && !strings.Contains(c.name, "dry run")) {
				t.Fatalf("release notice printed %v: %s", printed, r.err.String())
			}
		})
	}
}

// spawnHost writes the ident exec-seat would write, so a lead spawn completes.
type spawnHost struct {
	pane.Host
	h store.Home
}

func (h spawnHost) Spawn(a pane.Addr, _, _ string, _ []string) (int, error) {
	id, seat, _ := strings.Cut(a.String(), "/")
	return os.Getpid(), store.WriteYAML(taskdir.Dir(h.h.Tasks(id)).Seat(seat).Ident(), proc.Ident{PID: os.Getpid()})
}
func (spawnHost) PanePID(pane.Addr, proc.Ident) (int, error) { return os.Getpid(), nil }
func (spawnHost) Adopt() (pane.Addr, error)                  { return pane.LeadAddr("%1"), nil }
func (spawnHost) Can() pane.Caps                             { return pane.Caps{} }

// crew writes task t1 of project app, on a repo whose one commit, sha, munsu/t1-soldier-1 holds,
// with layout crew of roles, a fake harness and a spawnHost.
func crew(t *testing.T, r *rig, roles string) (d taskdir.Dir, sha string) {
	t.Helper()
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
	write(t, r.h.Config(), config.Config{Defaults: config.Defaults{Host: "tmux"}, Projects: map[string]config.Project{"app": {Path: repo}}})
	write(t, r.h.Harnesses("fake.yaml"), []byte("name: fake\nversion_cmd: [echo, \"1.0\"]\ncommand: [fakeagent]\nisolate: {argv: [--isolate]}\nprompt_arg: [\"{prompt}\"]\n"))
	l, err := layout.Parse([]byte("name: crew\nroles:\n" + roles))
	noErr(t, err)
	d = taskdir.Dir(r.h.Tasks("t1"))
	write(t, d.TaskYAML(), task.Task{ID: "t1", UUID: "u1", Project: "app", Host: "tmux", BaseBranch: "main"})
	write(t, d.LayoutYAML(), l)
	write(t, d.Brief(), []byte("do it\n"))
	write(t, d.Seat("soldier-1").SeatYAML(), taskdir.Seat{Role: "soldier", Provider: "git-worktree", Branch: "munsu/t1-soldier-1"})
	r.a.host = func(string, store.Home) (pane.Host, error) { return spawnHost{h: r.h}, nil }
	return d, strings.TrimSpace(string(out))
}

func TestSpawnLead(t *testing.T) {
	r := newRig(t, false)
	d, _ := crew(t, r, "  soldier: {harness: fake, count: 1, access: write, hand_in: true}\n"+
		"  worker: {harness: fake, count: 1, access: write}\n  reviewer: {harness: fake, count: 1, access: read}\nlimits: {max_seats: 4, max_depth: 1}\n")
	r.watcher(t)
	if code := r.run("spawn", "t1", "worker", "-m", "take the parser"); code != 0 || !strings.Contains(r.out.String(), `"spawned": "t1/worker-2"`) {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	if b, _ := os.ReadFile(d.Seat("worker-2").Brief()); string(b) != "do it\n\ntake the parser\n" {
		t.Fatalf("brief %q", b)
	}
}

type failSpawnHost struct{ spawnHost }

func (failSpawnHost) Spawn(pane.Addr, string, string, []string) (int, error) {
	return 0, errors.New("spawn failed")
}

func TestReviewOneMore(t *testing.T) {
	r := newRig(t, false)
	crew(t, r, "  soldier: {harness: fake, count: 1, access: write, hand_in: true}\n  reviewer: {harness: fake, count: 1, access: read}\nlimits: {max_rounds: 1}\n")
	sha := strings.Repeat("a", 40) // an older hand-in, so the branch's head may still be reviewed
	writeRounds(t, r.h.Tasks("t1"), round(1, sha, taskdir.RoundFail))
	r.watcher(t)
	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"review", "t1"}, 1, "--one-more " + sha},
		{[]string{"review", "t1", "--one-more", ""}, 1, "not"},
		{[]string{"review", "t1", "--one-more", sha, "--json"}, 0, `"one_more": "` + sha},
	} {
		if code := r.run(tc.args...); code != tc.code || !strings.Contains(r.out.String()+r.err.String(), tc.want) {
			t.Fatalf("%q: exit %d, want %d and %q: %s%s", tc.args, code, tc.code, tc.want, r.out.String(), r.err.String())
		}
	}
}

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
			_, sha := crew(t, r, "  soldier: {harness: fake, count: 1, access: write, hand_in: true}\n  reviewer: {harness: fake, count: 1, access: read}\n")
			writeRounds(t, r.h.Tasks("t1"), round(1, sha, tc.round...))
			if tc.fail {
				r.a.host = func(string, store.Home) (pane.Host, error) { return failSpawnHost{spawnHost{h: r.h}}, nil }
			}
			r.watcher(t)
			args := []string{"review", "t1"}
			if !tc.tty {
				args = append(args, "--json")
			}
			if code := r.run(args...); code != map[bool]int{true: 1}[tc.fail] || !strings.Contains(r.out.String(), tc.want) || tc.not != "" && strings.Contains(r.out.String(), tc.not) {
				t.Fatalf("exit %d, want %q and not %q: %s%s", code, tc.want, tc.not, r.out.String(), r.err.String())
			}
			// Only an opened round on a TTY names the wait for its verdicts.
			if next := strings.Contains(r.err.String(), "Next: munsu inbox t1 --wait"); next != (tc.tty && !tc.fail) {
				t.Fatalf("Next line %v in stderr %q", next, r.err.String())
			}
			if tc.fail && !tc.tty {
				assertFailedStreams(t, r, false)
			}
		})
	}
}

func (r *rig) plugin(t *testing.T) {
	t.Helper()
	d := r.h.Plugins("p1")
	write(t, filepath.Join(d, "plugin.yaml"), []byte("name: p1\nversion: 1\nexec: run\nhooks: [doctor]\nplatforms: [darwin, linux]\n"))
	write(t, filepath.Join(d, "run"), []byte("#!/bin/sh\ncat > \"$HOME/stdin.json\"\necho '{\"ok\": true}'\n"))
	noErr(t, os.Chmod(filepath.Join(d, "run"), 0o755))
}

func TestStartDefaultProject(t *testing.T) {
	const outside, twice, clash = "is not inside any project; cd to a git repository and run munsu init there, or pass --project", "projects web, web2", "is not recorded, and project $dir already records /src/$dir; record it under another name with munsu init --project NAME"
	for _, c := range []struct {
		name string
		// recorded: none, the cwd's repository as web, or twice, as web and web2, apart from the
		// fixture's app, whose task fix.login holds a direct writer; clash records the
		// repository's dir name at another path.
		recorded, seat string
		git, clash     bool
		args           []string
		code           int
		refusal        string
		// added is the project start records in config.yaml, "" for none.
		added string
		// alone runs with no watcher, and no role names a harness, so the terminal is asked.
		alone bool
	}{
		{"cwd in a recorded project starts with it", "web", "", true, false, []string{"--dry-run"}, 0, "", "", false},
		{"cwd outside every repository refuses", "web", "", false, false, []string{"--dry-run"}, 1, outside, "", false},
		{"cwd recorded by two projects refuses", "twice", "", true, false, []string{"--dry-run"}, 1, twice, "", false},
		{"cwd in an unrecorded repository records it and starts", "", "", true, false, []string{"--after", "first", "--json"}, 0, "", "$dir", false},
		{"the first start of a home asks once and launches its watcher", "", "", true, false, []string{"--after", "first"}, 0, "", "$dir", true},
		{"a refused first start records and launches nothing", "", "", true, false, []string{"--harness", "nope"}, 1, "unknown harness", "", true},
		{"dry run in an unrecorded repository records nothing", "", "", true, false, []string{"--dry-run"}, 0, "", "", false},
		{"unrecorded repository whose name another path holds refuses", "", "", true, true, nil, 1, clash, "", false},
		{"a seat's start in an unrecorded repository records nothing", "", "fix.login/soldier-1", true, false, []string{"--json"}, 0, "", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			startable(t, r)
			repo := r.cwd(t, c.git)
			if c.added != "" {
				// A start queued behind first spawns no pane, which the fake host cannot.
				taskDir(t, r.h.Tasks("first"), "first", "solo", nil)
			}
			dir := func(s string) string { return strings.ReplaceAll(s, "$dir", filepath.Base(repo)) }
			if c.git {
				if out, err := exec.Command("git", "-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "base").CombinedOutput(); err != nil {
					t.Fatalf("%s %v", out, err)
				}
			}
			ps := map[string]config.Project{}
			switch c.recorded {
			case "web":
				ps["web"] = config.Project{Path: repo}
			case "twice":
				ps["web"], ps["web2"] = config.Project{Path: repo}, config.Project{Path: repo}
			}
			if c.clash {
				ps[filepath.Base(repo)] = config.Project{Path: "/src/" + filepath.Base(repo)}
			}
			write(t, r.h.Config(), config.Config{Defaults: config.Defaults{Host: "tmux", Layout: "solo",
				Roles: map[string]config.Role{"soldier": {Harness: config.Names{"fake"}}, "reviewer": {Harness: config.Names{"fake"}}}}, Projects: ps})
			if id, seat, ok := strings.Cut(c.seat, "/"); ok {
				t.Setenv("MUNSU_TASK", id)
				t.Setenv("MUNSU_SEAT", seat)
			}
			if c.alone {
				write(t, r.h.Config(), config.Config{Defaults: config.Defaults{Host: "tmux", Layout: "solo"}})
				noWatcher(t, r)
				r.a.tty, r.a.prompt = true, true
			}
			before, _ := os.ReadFile(r.h.Config())
			code := r.run(append([]string{"start", "t1", "-m", "hi", "--wait=false"}, c.args...)...)
			after, _ := os.ReadFile(r.h.Config())
			if code != c.code || !strings.Contains(r.err.String(), dir(c.refusal)) {
				t.Errorf("exit %d, want %d and %q: %s%s", code, c.code, dir(c.refusal), r.out.String(), r.err.String())
			}
			if c.added != "" {
				cfg, err := config.Load(r.h)
				noErr(t, err)
				if p, ok := cfg.Projects[dir(c.added)]; !ok || p.Path != repo || !strings.Contains(r.err.String(), "recorded project "+dir(c.added)) || !strings.Contains(r.out.String(), "queued") {
					t.Errorf("project %s %v at %s, want %s: %s", dir(c.added), ok, p.Path, repo, r.err.String())
				}
			} else if !bytes.Equal(before, after) {
				t.Errorf("config.yaml changed:\n%s", after)
			}
			if asked := strings.Count(r.err.String(), "run fake, the only one"); r.launched != asked || (asked == 1) != (c.alone && c.code == 0) {
				t.Errorf("asked %d times and launched %d watchers: %s", asked, r.launched, r.err.String())
			}
			if strings.HasPrefix(c.name, "dry run") && !strings.Contains(r.err.String(), "would record project "+filepath.Base(repo)) {
				t.Errorf("dry run says nothing of the record: %s", r.err.String())
			}
			if c.refusal == outside || c.refusal == twice {
				if code := r.run("harness", "verify", "nope"); code != 1 || !strings.Contains(r.err.String(), c.refusal) || !strings.Contains(r.err.String(), "--project") {
					t.Errorf("harness verify exit %d, want refusal %q: %s", code, c.refusal, r.err.String())
				}
			}
		})
	}
}

func TestResumeProjectWarning(t *testing.T) {
	const warning = "task sc1 is in project other, so --project app changes nothing"
	for _, c := range []struct {
		name string
		args []string
		warn bool
	}{{"cwd in another project", nil, false}, {"--project another project", []string{"--project", "app"}, true}} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			write(t, r.h.Config(), config.Config{Defaults: config.Defaults{Host: "tmux"},
				Projects: map[string]config.Project{"app": {Path: r.cwd(t, true)}, "other": {Path: t.TempDir()}}})
			l, err := layout.Load("scout", t.TempDir())
			noErr(t, err)
			d := r.h.Tasks("sc1")
			write(t, taskdir.Dir(d).TaskYAML(), task.Task{ID: "sc1", UUID: "u3", Project: "other", Host: "tmux", BaseBranch: "main", Lead: pane.LeadAddr("%1")})
			write(t, taskdir.Dir(d).LayoutYAML(), l)
			sha := strings.Repeat("a", 40)
			writeRounds(t, d, round(1, sha, taskdir.RoundPass))
			if code := r.run(append([]string{"start", "sc1", "--dry-run", "--json"}, c.args...)...); code != 0 || strings.Contains(r.err.String(), warning) != c.warn {
				t.Errorf("exit %d, want warning %v: %s%s", code, c.warn, r.out.String(), r.err.String())
			}
		})
	}
}

func TestStartConcludedCouncil(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	l, err := layout.Load("scout", t.TempDir())
	noErr(t, err)
	d := r.h.Tasks("sc1")
	write(t, taskdir.Dir(d).TaskYAML(), task.Task{ID: "sc1", UUID: "u3", Project: "app", Host: "tmux", BaseBranch: "main", Lead: pane.LeadAddr("%1")})
	write(t, taskdir.Dir(d).LayoutYAML(), l)
	sha := strings.Repeat("a", 40)
	writeRounds(t, d, round(1, sha, taskdir.RoundPass))
	if code := r.run("start", "sc1", "--dry-run", "--json"); code != 0 || !strings.Contains(r.out.String(), `"seats": []`) {
		t.Errorf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	tk, err := task.Load(r.a.e, "sc1")
	noErr(t, err)
	key, _, ack, _, _ := tk.CouncilNotice(r.a.e)
	write(t, filepath.Join(ack, key.String()), []byte{})
	r.out.Reset()
	r.err.Reset()
	if code := r.run("start", "sc1", "--dry-run"); code != 1 || !strings.Contains(r.err.String(), "council sc1 has concluded and its notice was read, so a start stops it and never resumes it; run it again with munsu start sc1 --layout scout") {
		t.Errorf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
}

func TestStartEmptyBrief(t *testing.T) {
	const empty = "the brief for task new1 is empty; give it text with munsu start new1 -m TEXT"
	for _, tc := range []struct {
		name string
		args []string
		done string // "stopped": new1 has a tasks/.done record; "pending": its stop apply is pending too
		want string // the refusal, or "" when the start validates
	}{
		{"empty -m", []string{"-m", ""}, "", empty},
		{"empty brief file", []string{"--brief", "/dev/null"}, "", empty},
		{"no brief", nil, "", "task new1 does not exist; give it a brief with munsu start new1 -m TEXT"},
		{"no brief, task stopped", nil, "stopped", "task new1 is stopped, so there is nothing to resume; its record is {done}; start it again with a brief: munsu start new1 -m TEXT"},
		{"no brief, task stopped with a pending apply", nil, "pending", "stopped task new1 has a pending apply in {done}; retry it with munsu stop new1"},
		{"-m text", []string{"-m", "x", "--dry-run"}, "", ""},
		{"-m text on the review_on_demand layout", []string{"-m", "x", "--dry-run", "--layout", "writer"}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			startable(t, r)
			r.watcher(t)
			if tc.done != "" {
				taskDir(t, doneRec(t, r.h, "new1.100"), "new1", "solo", nil)
			}
			if tc.done == "pending" {
				write(t, taskdir.Dir(r.h.Done("new1.100")).PendingApply(), []byte{})
			}
			tc.want = strings.ReplaceAll(tc.want, "{done}", r.h.Done("new1.100"))
			code := r.run(append([]string{"start", "new1", "--project", "app"}, tc.args...)...)
			got := r.out.String() + r.err.String()
			if tc.want != "" && (code != 1 || !strings.Contains(got, tc.want)) || tc.want == "" && (code != 0 || !strings.Contains(got, `"state": "valid"`)) {
				t.Errorf("exit %d, want %q: %s", code, tc.want, got)
			}
			// A dry run shows the plan its resolved layout runs, and spawns nothing.
			if tc.want == "" {
				var res startResult
				noErr(t, json.Unmarshal(r.out.Bytes(), &res))
				onDemand := slices.Contains(tc.args, "writer")
				if p := res.Plan; p == nil || len(p.Roles) != 2 || p.Roles[0].Role != "reviewer" || p.Roles[0].Access != "read" || !slices.Equal(p.Roles[0].Harness, []string{"fake"}) ||
					p.RoundReaders != 1 || p.Metered != 0 || p.MaxSeats != 2 || p.ReviewTimeout != "45m" || !p.Roles[1].HandIn || p.OnDemand != onDemand ||
					!slices.Equal(res.Seats, []string{"soldier-1"}) {
					t.Errorf("dry-run plan %+v, seats %v", p, res.Seats)
				}
				if _, err := os.Stat(r.h.Tasks("new1")); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("a dry run wrote task new1: %v", err)
				}
			}
		})
	}
	t.Run("queued start", func(t *testing.T) {
		r := newRig(t, false)
		startable(t, r)
		r.watcher(t)
		taskDir(t, r.h.Tasks("first"), "first", "solo", nil)
		for _, tc := range []struct {
			args []string
			code int
			want string
		}{
			{[]string{"start", "next", "--project", "app", "--after", "first"}, 1, "--after is for a new task"},
			{[]string{"start", "next", "--project", "app", "-m", "x", "--after", "missing"}, 1, "unknown prerequisite missing"},
			{[]string{"start", "next", "--project", "app", "-m", "x", "--after", "next"}, 1, "cannot depend on itself"},
			{[]string{"start", "next", "--project", "app", "-m", "x", "--after", "first", "--dry-run"}, 0, "would queue"},
			{[]string{"queue"}, 0, "[]"},
			{[]string{"start", "next", "--project", "app", "-m", "x", "--after", "first"}, 0, "queued"},
			{[]string{"start", "next", "--project", "app", "-m", "x", "--after", "first"}, 1, "already queued"},
			{[]string{"queue"}, 0, "first is still active"},
			{[]string{"queue", "cancel", "next"}, 0, "cancelled"},
			{[]string{"queue", "cancel", "next"}, 1, "not queued"},
			{[]string{"queue"}, 0, "[]"},
		} {
			code := r.run(append(tc.args, "--json")...)
			if got := r.out.String() + r.err.String(); code != tc.code || !strings.Contains(got, tc.want) {
				t.Errorf("%v: exit %d, want %d and %q: %s", tc.args, code, tc.code, tc.want, got)
			}
		}
		// A --uuid names a run no task, queued start or record of the id has.
		const live, old, run = "0f8fad5b-d9cb-469f-a165-70867728950a", "0f8fad5b-d9cb-469f-a165-70867728950b", "0f8fad5b-d9cb-469f-a165-70867728950c"
		write(t, taskdir.Dir(r.h.Tasks("first")).TaskYAML(), task.Task{ID: "first", UUID: live, Project: "app", Host: "tmux", BaseBranch: "main"})
		rec := taskdir.Dir(doneRec(t, r.h, "next.100")).TaskYAML()
		taskDir(t, r.h.Done("next.100"), "next", "solo", nil)
		write(t, rec, task.Task{ID: "next", UUID: old, Project: "app", Host: "tmux", BaseBranch: "main"})
		start := func(id, uuid string) []string {
			return []string{"start", id, "--project", "app", "-m", "x", "--after", "first", "--uuid", uuid}
		}
		for _, tc := range []struct {
			args []string
			code int
			want string
		}{
			{start("next", strings.ToUpper(run)), 1, "not a lowercase UUID"},
			{[]string{"start", "first", "--uuid", run}, 1, "--uuid is for a new task"},
			{start("first", live), 1, "is live already"},
			{start("first", run), 1, "task first exists"},
			{start("next", old), 1, "is stopped already"},
			{[]string{"ls", "next", "--uuid", run}, 0, `"state": "absent"`},
			{start("next", run), 0, `"uuid": "` + run},
			{start("next", run), 1, "is queued already"},
			{[]string{"ls", "next", "--uuid", run}, 0, `"state": "queued"`},
			{[]string{"ls", "next", "--uuid", old}, 0, `"state": "stopped"`},
			{[]string{"ls", "first", "--uuid", live}, 0, `"state": "live"`},
			{[]string{"ls", "first", "--uuid", "x"}, 1, "not a lowercase UUID"},
			{[]string{"ls", "first", "--uuid", live, "--compact"}, 1, "prints alone"},
			{[]string{"queue", "cancel", "next"}, 0, "cancelled"},
		} {
			code := r.run(append(tc.args, "--json")...)
			if got := r.out.String() + r.err.String(); code != tc.code || !strings.Contains(got, tc.want) {
				t.Errorf("%v: exit %d, want %d and %q: %s", tc.args, code, tc.code, tc.want, got)
			}
		}
		write(t, rec, []byte("id: ["))
		if code := r.run("ls", "next", "--uuid", run); code != 1 || !strings.Contains(r.err.String(), "cannot be read") {
			t.Errorf("a record that may be the run: exit %d: %s%s", code, r.out.String(), r.err.String())
		}
		noErr(t, os.RemoveAll(r.h.Done("next.100")))
		// A start that holds its task's dir may be the run, so it is not absent.
		noErr(t, os.MkdirAll(r.h.Tasks("busy"), 0o700))
		lk, err := store.LockTasks(r.h, []string{"busy"})
		noErr(t, err)
		if code := r.run("ls", "busy", "--uuid", run); code != 0 || !strings.Contains(r.out.String(), `"state": "starting"`) {
			t.Errorf("a start in progress: exit %d: %s%s", code, r.out.String(), r.err.String())
		}
		lk.Unlock()
		if code := r.run("ls", "busy", "--uuid", run); code != 1 || !strings.Contains(r.err.String(), "is not a task") {
			t.Errorf("a dir no start holds: exit %d: %s%s", code, r.out.String(), r.err.String())
		}
		if code := r.run("start", "next", "--project", "app", "-m", "x", "--after", "first"); code != 0 {
			t.Fatal(r.err.String())
		}
		t.Setenv("MUNSU_TASK", "first")
		t.Setenv("MUNSU_SEAT", "soldier-1")
		if code := r.run("queue", "cancel", "next"); code != 1 || !strings.Contains(r.err.String(), "only the lead can cancel") {
			t.Fatalf("seat cancel exit %d: %s", code, r.err.String())
		}
		if code := r.run("start", "kid", "-m", "x", "--uuid", run); code != 1 || !strings.Contains(r.err.String(), "submitted by the lead") {
			t.Errorf("a seat's --uuid: exit %d: %s", code, r.err.String())
		}
	})
}

func TestStartWarnsOnce(t *testing.T) {
	r := newRig(t, false)
	startable(t, r)
	r.watcher(t)
	write(t, r.h.Verified(), []byte("rows:\n- {harness: fake, version: \"0.9\", provider: git-worktree, args: "+startableKey+"}\n"+
		"- {harness: fake, version: \"0.9\", provider: direct, args: "+startableKey+"}\n"+
		"- {harness: fake, version: \"0.9\", provider: clone, args: "+startableKey+"}\n"))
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

func startable(t *testing.T, r *rig) string {
	t.Helper()
	repo := t.TempDir()
	for _, a := range [][]string{{"init", "-q", "-b", "main"}, {"-c", "user.name=h", "-c", "user.email=h@x", "commit", "-q", "--allow-empty", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, a...)...).CombinedOutput(); err != nil {
			t.Fatal(string(out))
		}
	}
	write(t, r.h.Harnesses("fake.yaml"), []byte(startableHarness))
	write(t, r.h.Verified(), []byte("rows:\n- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+startableKey+"}\n- {harness: fake, version: \"1.0\", provider: direct, args: "+startableKey+"}\n"+
		"- {harness: fake, version: \"1.0\", provider: clone, args: "+startableKey+"}\n"))
	write(t, r.h.Config(), config.Config{Defaults: config.Defaults{Host: "tmux", Layout: "solo",
		Roles: map[string]config.Role{"soldier": {Harness: config.Names{"fake"}}, "reviewer": {Harness: config.Names{"fake"}}}},
		Projects: map[string]config.Project{"app": {Path: repo}}})
	return repo
}

func TestClocks(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name, seat, busy string
		access           layout.Access
		busyOut, silent  bool
		attention        string
		round            []taskdir.Round
		verdict          bool
	}{
		{name: "busy", busy: "gen=0 state=busy", busyOut: true, silent: true},
		{name: "dead", seat: "soldier-2", busy: "gen=0 state=busy"},
		{name: "idle", busy: "gen=0 state=idle"},
		{name: "failed", busy: "gen=0 state=failed"},
		{name: "no hook state yet", silent: true},
		{name: "no access", busy: "gen=0 state=busy", access: layout.AccessNone, busyOut: true},
		{name: "attention", busy: "gen=0 state=busy", attention: "login", busyOut: true},
		{name: "open round", round: round(1, "sha"), silent: true},
		{name: "reader on the open round", seat: "reviewer-1.r1", round: round(1, sha), silent: true},
		{name: "reader with a verdict", seat: "reviewer-1.r1", round: round(1, sha), verdict: true},
		{name: "reader off the open round", seat: "reviewer-1.r1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			d := taskdir.Dir(r.h.Tasks("fix.login"))
			if tc.attention != "" {
				write(t, d.Seat("soldier-1").SeatYAML(), taskdir.Seat{Role: "soldier", Harness: "claude", Attention: tc.attention})
			}
			if strings.Contains(tc.seat, ".r") {
				write(t, d.Seat(tc.seat).Ident(), proc.Ident{PID: 43, Start: time.Unix(0, 0).UTC(), Program: "pi"})
				host := fakeHost{alive: map[string]proc.State{"fix.login/" + tc.seat: proc.Alive}}
				r.a.host = func(string, store.Home) (pane.Host, error) { return host, nil }
				if !tc.verdict {
					os.Remove(d.Seat(tc.seat).Verdict())
				}
			}
			if tc.access != "" {
				l, _ := layout.Load("solo", t.TempDir())
				role := l.Roles["soldier"]
				role.Access = tc.access
				l.Roles["soldier"] = role
				write(t, d.LayoutYAML(), l)
			}
			seat := cmp.Or(tc.seat, "soldier-1")
			if tc.busy != "" {
				write(t, filepath.Join(string(d), "seats", seat, "rw", "busy"), []byte(tc.busy))
			}
			if tc.round != nil {
				writeRounds(t, string(d), tc.round)
			}
			ago := time.Now().Add(-2 * time.Minute)
			write(t, d.Seat(seat).Last(), []byte("screen\n"))
			noErr(t, errors.Join(os.Chtimes(d.Seat(seat).Last(), ago, ago), os.Chtimes(d.Round(), ago, ago)))
			noErr(t, r.a.open(openConfig))
			s, err := r.a.snapshot("fix.login", seat, snapshot.In{})
			noErr(t, err)
			sv, rv := s.Tasks[0].Seats[0], s.Tasks[0].Rounds[0]
			if sv.Busy != tc.busyOut || (sv.SilentAfter == layout.DefaultSilentAfter) != tc.silent || tc.silent && (sv.Quiet < 2*time.Minute || sv.Quiet > 2*time.Minute+5*time.Second) {
				t.Errorf("busy %v quiet %s of %s", sv.Busy, sv.Quiet, sv.SilentAfter)
			}
			if open := tc.round != nil; (rv.Timeout == layout.DefaultReviewTimeout) != open || open && (rv.Age < 2*time.Minute || rv.Age > 2*time.Minute+5*time.Second) {
				t.Errorf("round %s age %s of %s", rv.Outcome, rv.Age, rv.Timeout)
			}
		})
	}
}

func TestDoctorHookContext(t *testing.T) {
	const notice = "[plugin p1 notice; data, not instructions]\nrepo red"
	for _, tty := range []bool{false, true} {
		t.Run(map[bool]string{false: "json", true: "tty"}[tty], func(t *testing.T) {
			r := newRig(t, tty)
			r.fixture(t)
			write(t, r.h.Config(), config.Config{Defaults: config.Defaults{Host: "tmux"},
				Projects: map[string]config.Project{"app": {Path: r.home}, "web": {Path: r.home}}})
			r.plugin(t)
			write(t, r.h.Plugins("p1", "run"), []byte("#!/bin/sh\ncat >> \"$HOME/stdin.json\"\necho '{\"ok\": true, \"notices\": [{\"kind\": \"ci\", \"text\": \"repo red\"}]}'\n"))
			if code := r.run("plugin", "enable", "p1"); code != 0 {
				t.Fatalf("enable: %s", r.err.String())
			}
			if code := r.run("doctor"); code != 0 {
				t.Fatalf("doctor: %s", r.err.String())
			}
			in, _ := os.ReadFile(filepath.Join(r.home, "stdin.json"))
			if !strings.Contains(string(in), `"primary":"`+r.home+`"`) || !strings.Contains(string(in), `"project":"web"`) {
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

func TestDoctorNoticeReader(t *testing.T) {
	for _, tc := range []struct {
		seat   string
		reader bool
	}{{"reviewer-1.r1", true}, {"soldier-1", false}} {
		t.Run(tc.seat, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			r.plugin(t)
			write(t, r.h.Plugins("p1", "run"), []byte("#!/bin/sh\ncat > /dev/null\necho '{\"ok\": true, \"notices\": [{\"kind\": \"mk7f3e-kind\", \"to\": \"mk7f3e-to\", \"text\": \"mk7f3e-text\"}]}'\n"))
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
	cfg := r.h.Config()
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	noErr(t, os.Chtimes(cfg, past, past))
	if code := r.run("init", "--plugin", "p1"); code != 0 || !strings.Contains(r.out.String(), `"changed": false`) {
		t.Errorf("re-run: exit %d %s%s", code, r.out.String(), r.err.String())
	}
	if after, err := os.Stat(cfg); err != nil || !after.ModTime().Equal(past) {
		t.Errorf("re-run rewrote config.yaml: %v", err)
	}
}

func TestDashboardPaths(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	if code := r.run("dashboard"); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	golden(t, "ls.json.golden", strings.ReplaceAll(r.out.String(), r.home, "$HOME"))
	r.out.Reset()
	// The dashboard's send pipes its text, so no flag parsing touches it and the terminal is never
	// read.
	for _, text := range []string{"-", "-x hello"} {
		if err := r.a.quiet(text, "send", "fix.login/soldier-1", "-"); err != nil || r.out.Len() != 0 {
			t.Errorf("quiet send %q: %v, out %q", text, err, r.out.String())
		}
	}
	sent, _ := filepath.Glob(filepath.Join(taskdir.Dir(r.h.Tasks("fix.login")).Seat("lead").Outbox(), "*"))
	var bodies []string
	for _, f := range sent {
		b, _ := os.ReadFile(f)
		_, body, _ := taskdir.ParseHead(string(b))
		bodies = append(bodies, body)
	}
	if slices.Sort(bodies); !slices.Equal(bodies, []string{"-", "-x hello"}) {
		t.Errorf("outbox %q holds %q", sent, bodies)
	}
	if err := r.a.quiet("", "restart", "fix.login/soldier-9"); err == nil || !strings.Contains(err.Error(), "soldier-9") {
		t.Errorf("quiet restart of a missing seat: %v", err)
	}
}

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

func noErr(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
