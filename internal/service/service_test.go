package service

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/watch"
)

const uid = 501

// home is a munsu home under a fresh dir and an env that carries a token no registration may hold.
func home(t *testing.T) (store.Home, []string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := store.Home{Root: filepath.Join(dir, ".munsu")}
	if err := os.MkdirAll(h.Root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteYAML(h.Config(), config.Config{Defaults: config.Defaults{Host: "tmux"}}); err != nil {
		t.Fatal(err)
	}
	return h, []string{"HOME=" + dir, "PATH=/usr/bin:/bin", "LANG=C.UTF-8", "LC_ALL=C",
		"FOO_TOKEN=secret", "TMUX=/tmp/x,1,0", "MUNSU_SEAT=soldier-1", "PATH=/opt/bin:/usr/bin",
		"HERDR_SOCKET_PATH=/tmp/h.sock", "REX_SERVER=unix:///tmp/a%20b/rex.sock", "REX_BLOCK=block:1", "REX_SESSION=session:1"}
}

// fake records each call and its timeout, and keeps the states a manager reports: whether the job
// is loaded and, for systemd, enabled. up and down run where the manager would start or stop the
// watcher; a call with a prefix in ignore leaves the watcher running, and otherwise systemd's stop
// kills it as TimeoutStopSec does. An unloaded job still reports loaded for linger more polls, and
// a load meanwhile fails, as launchd's does after a bootout.
type fake struct {
	calls           []string
	waits           []time.Duration
	loaded, enabled bool
	linger          int
	ignore          []string
	fail            string
	up, down        func()
}

func (m *fake) run(timeout time.Duration, argv ...string) error {
	line := strings.Join(argv, " ")
	m.calls, m.waits = append(m.calls, line), append(m.waits, timeout)
	if m.fail != "" && strings.HasPrefix(line, m.fail) {
		return errors.New("exit status 1")
	}
	verb := argv[1]
	if argv[0] == "systemctl" {
		verb = argv[2]
	}
	switch {
	case verb == "print" || verb == "is-active":
		if !m.loaded && m.linger == 0 {
			return errors.New("exit status 1")
		}
		if !m.loaded {
			m.linger--
		}
	case m.linger > 0 && (verb == "bootstrap" || verb == "enable" && argv[0] == "systemctl"):
		return errors.New("exit status 5")
	case verb == "is-enabled":
		if !m.enabled {
			return errors.New("exit status 1")
		}
	case verb == "bootstrap" || verb == "enable" && argv[0] == "systemctl":
		m.loaded, m.enabled = true, true
		m.up()
	case verb == "bootout" || verb == "disable":
		m.loaded, m.enabled = false, false
		m.down()
	case slices.ContainsFunc(m.ignore, func(p string) bool { return strings.HasPrefix(line, p) }):
	case verb == "kill" || verb == "stop":
		m.down()
	case verb == "kickstart" || verb == "start":
		m.up()
	}
	return nil
}

// watcher stands in for the service's watcher in home h: up holds watch.lock and writes a
// ready beat for an identity started from exe, down frees the lock.
type watcher struct {
	t          *testing.T
	h          store.Home
	label, exe string
	now        func() time.Time
	lk         *os.File
}

func (w *watcher) up(id proc.Ident) func() {
	return func() {
		lk, err := os.OpenFile(w.h.WatchLock(), os.O_CREATE|os.O_RDWR, 0o600)
		if err == nil {
			err = syscall.Flock(int(lk.Fd()), syscall.LOCK_EX)
		}
		now := w.now()
		b := beat.Beat{Ident: id, Service: w.label, Ready: now, Time: now}
		if err == nil {
			b.Exe, err = beat.ExeOf(w.exe)
		}
		if err == nil {
			err = store.WriteYAML(w.h.WatchBeat(), b)
		}
		if err != nil {
			w.t.Fatal(err)
		}
		w.lk = lk
	}
}

func (w *watcher) down() {
	if w.lk != nil {
		store.Unflock(w.lk)
		w.lk = nil
	}
}

func child(t *testing.T) proc.Ident {
	t.Helper()
	c := exec.Command("sleep", "60")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Process.Kill(); c.Wait() })
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		id, err := proc.Probe(c.Process.Pid)
		if err == nil && strings.HasPrefix(id.Program, "sleep") {
			return id
		}
		if time.Now().After(end) {
			t.Fatalf("pid %d never probed as sleep: %+v, %v", c.Process.Pid, id, err)
		}
	}
}

// TestIdentity: one service per uid and canonical root, so a symlinked home names the same one.
func TestIdentity(t *testing.T) {
	t.Parallel()
	h, environ := home(t)
	link := filepath.Join(filepath.Dir(h.Root), "link")
	if err := os.Symlink(h.Root, link); err != nil {
		t.Fatal(err)
	}
	other, _ := home(t)
	label := func(uid int, h store.Home) string {
		u, err := New("darwin", t.TempDir(), uid, nil).unit(h, environ)
		if err != nil {
			t.Fatal(err)
		}
		return u.Label
	}
	got := label(uid, h)
	if !strings.HasPrefix(got, "munsu.watch.") || len(got) != len("munsu.watch.")+16 {
		t.Errorf("label %q", got)
	}
	if label(uid, store.Home{Root: link}) != got {
		t.Error("a symlinked home names another service")
	}
	if label(uid, other) == got || label(uid+1, h) == got {
		t.Error("another home or uid names the same service")
	}
	// A home not created yet names the service it has once created, and status, which changes
	// nothing, does not create it.
	fresh := store.Home{Root: filepath.Join(link, "new", ".munsu")}
	st, err := New("darwin", t.TempDir(), uid, nil).Status(fresh, environ)
	if _, lerr := os.Lstat(fresh.Root); err != nil || !errors.Is(lerr, fs.ErrNotExist) {
		t.Errorf("status of a home not created yet: %v; it made %s (%v)", err, fresh.Root, lerr)
	}
	if err := os.MkdirAll(fresh.Root, 0o700); err != nil {
		t.Fatal(err)
	}
	if label(uid, fresh) != st.Service {
		t.Error("a home not created yet names another service than once created")
	}
}

// TestRender: each manager's file, read back, runs munsu's absolute path with only the allowlisted
// env, never stops the seats' pane server with the watcher, bounds its stop at 60s and sets no
// working dir; a path with a space, %, $, ", \ and a newline reads back unchanged, and parse reads
// each file back to the unit it came from, an env value with XML specials, quote's escapes, % and $
// included.
func TestRender(t *testing.T) {
	t.Parallel()
	h, environ := home(t)
	odd := filepath.Join(filepath.Dir(h.Root), "a b%c$d\"e\\f\ng", ".munsu")
	for _, goos := range []string{"darwin", "linux"} {
		s := New(goos, t.TempDir(), uid, nil)
		u, err := s.unit(h, environ)
		if err != nil {
			t.Fatal(err)
		}
		wantEnv := map[string]string{"HOME": filepath.Dir(odd), "PATH": "/opt/bin:/usr/bin", "LANG": "C.UTF-8", "LC_ALL": "C", "MUNSU_SERVICE": u.Label,
			"HERDR_SOCKET_PATH": "/tmp/h.sock", "REX_SERVER": "unix:///tmp/a%20b/rex.sock"}
		i := slices.IndexFunc(u.Env, func(kv [2]string) bool { return kv[0] == "HOME" })
		if i < 0 || u.Env[i][1] != filepath.Dir(h.Root) {
			t.Fatalf("%s: env %q", goos, u.Env)
		}
		u.Home, u.Argv[0], u.Env[i][1] = store.Home{Root: odd}, filepath.Join(filepath.Dir(odd), "bin", "munsu"), filepath.Dir(odd)
		escapes := "a<b>&'\"\\\t\r\n%$ x"
		if goos == "linux" {
			escapes += "\x01\x7f"
		}
		u.Env, wantEnv["ODD"] = append(u.Env, [2]string{"ODD", escapes}), escapes
		if got, err := s.m.parse(s.m.render(u)); err != nil || !slices.Equal(got.Argv, u.Argv) || !slices.Equal(got.Env, u.Env) || goos == "darwin" && (got.Label != u.Label || got.Home != u.Home) {
			t.Errorf("%s: parse(render(u)) = %+v, %v; want %+v", goos, got, err, u)
		}
		f := parse(t, goos, s.m.render(u))
		if !slices.Equal(f.argv, u.Argv) || !filepath.IsAbs(f.argv[0]) {
			t.Errorf("%s: argv %q, want %q", goos, f.argv, u.Argv)
		}
		if len(f.env) != len(wantEnv) {
			t.Errorf("%s: env %v, want %v", goos, f.env, wantEnv)
		}
		for k, v := range wantEnv {
			if f.env[k] != v {
				t.Errorf("%s: env %s=%q, want %q", goos, k, f.env[k], v)
			}
		}
		want := map[string]string{"AbandonProcessGroup": "true", "ExitTimeOut": "60", "KeepAlive": "true", "RunAtLoad": "true",
			"StandardOutPath": filepath.Join(odd, "watch.log"), "StandardErrorPath": filepath.Join(odd, "watch.log"), "Label": u.Label}
		if goos == "linux" {
			want = map[string]string{"KillMode": "process", "TimeoutStopSec": "60", "Restart": "always", "Type": "simple", "WantedBy": "default.target"}
		}
		for k, v := range want {
			if f.keys[k] != v {
				t.Errorf("%s: %s = %q, want %q", goos, k, f.keys[k], v)
			}
		}
		for _, k := range []string{"WorkingDirectory", "StandardOutput"} {
			if _, ok := f.keys[k]; ok {
				t.Errorf("%s sets %s", goos, k)
			}
		}
	}
}

type file struct {
	argv []string
	env  map[string]string
	keys map[string]string
}

// parse reads a plist or a unit back into its argv, env and other keys.
func parse(t *testing.T, goos string, data []byte) file {
	t.Helper()
	f := file{env: map[string]string{}, keys: map[string]string{}}
	if goos == "linux" {
		for l := range strings.Lines(string(data)) {
			k, v, ok := strings.Cut(strings.TrimSuffix(l, "\n"), "=")
			switch {
			case !ok:
			case k == "ExecStart":
				f.argv = words(t, v, true)
			case k == "Environment":
				ek, ev, _ := strings.Cut(words(t, v, false)[0], "=")
				f.env[ek] = ev
			default:
				f.keys[k] = v
			}
		}
		return f
	}
	d := xml.NewDecoder(strings.NewReader(string(data)))
	var path []string
	var key, text string
	for {
		tok, err := d.Token()
		if err == io.EOF {
			return f
		}
		if err != nil {
			t.Fatal(err)
		}
		switch tk := tok.(type) {
		case xml.StartElement:
			path, text = append(path, tk.Name.Local), ""
			if tk.Name.Local == "true" || tk.Name.Local == "false" {
				text = tk.Name.Local
			}
		case xml.CharData:
			text += string(tk)
		case xml.EndElement:
			path = path[:len(path)-1]
			switch {
			case tk.Name.Local == "key" && len(path) == 3:
				key = "env:" + text
			case tk.Name.Local == "key":
				key = text
			case len(path) == 3 && key == "ProgramArguments":
				f.argv = append(f.argv, text)
			case len(path) == 3 && strings.HasPrefix(key, "env:"):
				f.env[strings.TrimPrefix(key, "env:")] = text
			case len(path) == 2 && tk.Name.Local != "array" && tk.Name.Local != "dict":
				f.keys[key] = text
			}
		}
	}
}

// words splits a unit value into its double-quoted words, undoing C escapes, %% and, in an
// ExecStart, $$.
func words(t *testing.T, v string, exec bool) []string {
	t.Helper()
	var out []string
	for v != "" {
		if v[0] == ' ' {
			v = v[1:]
			continue
		}
		if v[0] != '"' {
			t.Fatalf("unquoted word in %q", v)
		}
		var b strings.Builder
		i := 1
		for ; v[i] != '"'; i++ {
			switch c := v[i]; {
			case c == '\\' && v[i+1] == 'n':
				b.WriteByte('\n')
				i++
			case c == '\\' && v[i+1] == 't':
				b.WriteByte('\t')
				i++
			case c == '\\' && v[i+1] == 'x':
				n, _ := strconv.ParseUint(v[i+2:i+4], 16, 8)
				b.WriteByte(byte(n))
				i += 3
			case c == '\\':
				b.WriteByte(v[i+1])
				i++
			case c == '%' || exec && c == '$':
				b.WriteByte(c)
				i++
			default:
				b.WriteByte(c)
			}
		}
		out, v = append(out, b.String()), v[i+1:]
	}
	return out
}

// unregistered is the step for a home with no registration file and no stale watcher.
const unregistered = "munsu service install, or munsu watch in the foreground where no user manager should run it"

// TestLifecycle: what each command asks of each manager, step by step: status needs a restart
// once munsu's executable is another file than its watcher's, by inode, size or mtime, never by
// the watcher's start time; a restart kills a watcher that ignores SIGTERM through launchd, never
// through systemd and fails on one its stop leaves; every call that waits for the watcher to
// start is bounded past the rendered ThrottleInterval or RestartSec, which a start can wait out,
// and every call that waits for the watcher to exit past the rendered ExitTimeOut or TimeoutStopSec;
// uninstall unloads an enabled unit that is not running, only removes a file that never loaded,
// and removes only its own registration, never a task, the config or another home's; status
// reports the watcher's readiness apart from the registration, a foreground watcher's too, its
// beat in UTC, and for a watcher not ready the step every command names: restart only for a
// stale one beside a registration file, loaded and current or not; restart loads a registration
// the manager has not; an install that reloads a changed registration loads it, and an uninstall
// removes it, only once the manager reports the old job gone; status and install name what the
// registration differs in, by key, with both values for a server key, and status names no install
// for a registration that only has a server key the caller lacks.
func TestLifecycle(t *testing.T) {
	t.Parallel()
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			t.Parallel()
			h, environ := home(t)
			dir := t.TempDir()
			m := &fake{}
			s := New(goos, dir, uid, m.run)
			clock := time.Now().In(time.FixedZone("ICT", 7*60*60)) // off UTC, so a beat left in its zone shows
			s.now, s.sleep = func() time.Time { return clock }, func(d time.Duration) { clock = clock.Add(d) }
			bin, at := filepath.Join(t.TempDir(), "munsu"), time.Unix(1700000000, 0)
			// put writes bin, in place or moved over it, with mtime at.
			put := func(data string, at time.Time, moved bool) {
				p := bin
				if moved {
					p += ".new"
				}
				err := os.WriteFile(p, []byte(data), 0o700)
				if err == nil {
					err = os.Chtimes(p, at, at)
				}
				if err == nil {
					err = os.Rename(p, bin)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			put("v1", at, false)
			s.exe = func() (string, error) { return bin, nil }
			u, err := s.unit(h, environ)
			if err != nil {
				t.Fatal(err)
			}
			self, err := proc.Probe(os.Getpid())
			if err != nil {
				t.Fatal(err)
			}
			first := child(t)
			L, P, N := u.Label, s.m.path(u.Label), "munsu-watch-"+strings.TrimPrefix(u.Label, "munsu.watch.")+".service"
			darwin := goos == "darwin"
			pick := func(d, l []string) []string {
				if darwin {
					return d
				}
				return l
			}
			fresh := pick([]string{"launchctl print gui/501/" + L, "launchctl enable gui/501/" + L, "launchctl bootstrap gui/501 " + P},
				[]string{"systemctl --user is-active --quiet " + N, "systemctl --user daemon-reload", "systemctl --user enable --now " + N})
			loaded := pick([]string{"launchctl print gui/501/" + L}, []string{"systemctl --user is-active --quiet " + N})
			starts := pick([]string{"launchctl kickstart gui/501/" + L}, []string{"systemctl --user start " + N, "systemctl --user enable --now " + N})
			stops := pick([]string{"launchctl bootout gui/501/" + L}, []string{"systemctl --user disable --now " + N, "systemctl --user stop " + N})
			keys := parse(t, goos, s.m.render(u)).keys
			throttle, err := strconv.Atoi(keys[pick([]string{"ThrottleInterval"}, []string{"RestartSec"})[0]])
			if err != nil {
				t.Fatal(err)
			}
			bound, err := strconv.Atoi(keys[pick([]string{"ExitTimeOut"}, []string{"TimeoutStopSec"})[0]])
			if err != nil {
				t.Fatal(err)
			}
			w := &watcher{t: t, h: h, label: L, exe: bin, now: s.now}
			// restarted records bin as a watcher that started from it now does.
			restarted := func() {
				b, err := beat.ReadBeat(h)
				if err == nil {
					b.Exe, err = beat.ExeOf(bin)
				}
				if err == nil {
					err = store.WriteYAML(h.WatchBeat(), b)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			status := func(need bool) func() (any, error) {
				return func() (any, error) {
					st, err := s.Status(h, environ)
					if err == nil && st.RestartNeeded != need {
						err = fmt.Errorf("restart needed %v, want %v", st.RestartNeeded, need)
					}
					return st, err
				}
			}
			m.down = w.down
			t.Cleanup(w.down)
			// set and del change an env: set appends pairs, del drops every pair of the keys.
			set := func(kv ...string) func([]string) []string {
				return func(env []string) []string { return append(slices.Clone(env), kv...) }
			}
			del := func(keys ...string) func([]string) []string {
				return func(env []string) []string {
					return slices.DeleteFunc(slices.Clone(env), func(kv string) bool { k, _, _ := strings.Cut(kv, "="); return slices.Contains(keys, k) })
				}
			}
			const rex, rex2, herdr = "unix:///tmp/a%20b/rex.sock", "unix:///tmp/b.sock", "/tmp/h.sock"
			reload := pick([]string{"launchctl print gui/501/" + L, "launchctl bootout gui/501/" + L, "launchctl print gui/501/" + L, "launchctl print gui/501/" + L, "launchctl print gui/501/" + L, "launchctl enable gui/501/" + L, "launchctl bootstrap gui/501 " + P},
				[]string{"systemctl --user is-active --quiet " + N, "systemctl --user disable --now " + N, "systemctl --user is-active --quiet " + N, "systemctl --user is-active --quiet " + N, "systemctl --user is-active --quiet " + N, "systemctl --user daemon-reload", "systemctl --user enable --now " + N})
			// differs is what each install replaced, by step name.
			differs := map[string][]Diff{
				"install after PATH moved":         {{Key: "PATH"}},
				"install after REX_SERVER changed": {{Key: "REX_SERVER", Registered: rex, Caller: rex2}},
				"install after REX_SERVER dropped": {{Key: "REX_SERVER", Registered: rex2}},
			}
			other := s.m.path(Label(uid, "/elsewhere/.munsu"))
			kept := []string{other, h.Tasks("t1", "task.yaml"), h.Config()}
			for _, step := range []struct {
				name     string
				before   func()
				do       func() (any, error)
				up       proc.Ident
				want     []string
				pid, was int
			}{
				{"install", nil, func() (any, error) { return s.Install(h, environ) }, first, fresh, first.PID, 0},
				{"install unchanged", nil, func() (any, error) { return s.Install(h, environ) }, first, loaded, first.PID, 0},
				{"install after PATH moved", func() { m.linger = 2 }, func() (any, error) { environ = set("PATH=/usr/bin")(environ); return s.Install(h, environ) }, self, reload, self.PID, 0},
				{"install after REX_SERVER changed", func() { m.linger = 2 }, func() (any, error) { environ = set("REX_SERVER=" + rex2)(environ); return s.Install(h, environ) }, first, reload, first.PID, 0},
				{"install after REX_SERVER dropped", func() { m.linger = 2 }, func() (any, error) { environ = del("REX_SERVER")(environ); return s.Install(h, environ) }, self, reload, self.PID, 0},
				{"restart", nil, func() (any, error) { return s.Restart(h, environ) }, first,
					append(slices.Clone(loaded), pick([]string{"launchctl kill SIGTERM gui/501/" + L, "launchctl kickstart gui/501/" + L}, []string{"systemctl --user stop " + N, "systemctl --user start " + N})...),
					first.PID, self.PID},
				{"restart a watcher that ignores SIGTERM", func() { m.ignore = []string{"launchctl kill SIGTERM"} }, func() (any, error) { return s.Restart(h, environ) }, self,
					append(slices.Clone(loaded), pick([]string{"launchctl kill SIGTERM gui/501/" + L, "launchctl kill SIGKILL gui/501/" + L, "launchctl kickstart gui/501/" + L},
						[]string{"systemctl --user stop " + N, "systemctl --user start " + N})...),
					self.PID, first.PID},
				{"status", nil, status(false), self, loaded, self.PID, 0},
				{"status after a binary is moved over it", func() { put("v1", at, true) }, status(true), self, loaded, self.PID, 0},
				{"status after it is rewritten in place", func() { restarted(); put("v1.1", at, false) }, status(true), self, loaded, self.PID, 0},
				{"status after its mtime moved", func() { restarted(); put("v1.1", at.Add(time.Nanosecond), false) }, status(true), self, loaded, self.PID, 0},
				{"status on a binary whose mtime is after its watcher's start", func() { put("v1.1", self.Start.Add(2*time.Second), false); restarted() }, status(false), self, loaded, self.PID, 0},
				{"restart a watcher its stop leaves", func() { m.ignore = []string{"launchctl kill", "systemctl --user stop"} }, func() (any, error) {
					if _, err := s.Restart(h, environ); err == nil || !strings.Contains(err.Error(), "did not exit") || !strings.Contains(err.Error(), "munsu service status") {
						return nil, fmt.Errorf("restart: %v", err)
					}
					return nil, nil
				}, self, append(slices.Clone(loaded), pick([]string{"launchctl kill SIGTERM gui/501/" + L, "launchctl kill SIGKILL gui/501/" + L}, []string{"systemctl --user stop " + N})...), 0, 0},
				{"restart a loaded job whose watcher is down and whose stop fails", func() { w.down(); m.fail = pick([]string{"launchctl kill"}, []string{"systemctl --user stop"})[0] }, func() (any, error) { return s.Restart(h, environ) }, first,
					append(slices.Clone(loaded), pick([]string{"launchctl kill SIGTERM gui/501/" + L, "launchctl kickstart gui/501/" + L}, []string{"systemctl --user stop " + N, "systemctl --user start " + N})...),
					first.PID, self.PID},
				{"restart a registration the manager has not loaded", func() { m.fail, m.loaded = "", false; w.down() }, func() (any, error) { return s.Restart(h, environ) }, self,
					pick([]string{"launchctl print gui/501/" + L, "launchctl enable gui/501/" + L, "launchctl bootstrap gui/501 " + P},
						[]string{"systemctl --user is-active --quiet " + N, "systemctl --user daemon-reload", "systemctl --user enable --now " + N}),
					self.PID, first.PID},
				{"uninstall", func() {
					m.linger = 2
					for _, p := range kept[:2] {
						os.MkdirAll(filepath.Dir(p), 0o700)
						if err := os.WriteFile(p, nil, 0o600); err != nil {
							t.Fatal(err)
						}
					}
				}, func() (any, error) { return s.Uninstall(h, environ) }, self,
					pick([]string{"launchctl print gui/501/" + L, "launchctl bootout gui/501/" + L, "launchctl print gui/501/" + L, "launchctl print gui/501/" + L, "launchctl print gui/501/" + L},
						[]string{"systemctl --user is-enabled --quiet " + N, "systemctl --user disable --now " + N, "systemctl --user is-active --quiet " + N, "systemctl --user is-active --quiet " + N, "systemctl --user is-active --quiet " + N, "systemctl --user daemon-reload"}), 0, 0},
				{"install again", nil, func() (any, error) { return s.Install(h, environ) }, first, fresh, first.PID, 0},
				{"uninstall a unit that is not running", func() { m.loaded = false; w.down() }, func() (any, error) { return s.Uninstall(h, environ) }, self,
					pick([]string{"launchctl print gui/501/" + L}, []string{"systemctl --user is-enabled --quiet " + N, "systemctl --user disable --now " + N, "systemctl --user is-active --quiet " + N, "systemctl --user daemon-reload"}), 0, 0},
				{"uninstall a file that never loaded", func() {
					if err := os.WriteFile(P, nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}, func() (any, error) { return s.Uninstall(h, environ) }, self,
					pick([]string{"launchctl print gui/501/" + L}, []string{"systemctl --user is-enabled --quiet " + N, "systemctl --user is-active --quiet " + N, "systemctl --user daemon-reload"}), 0, 0},
			} {
				if step.before != nil {
					step.before()
				}
				m.calls, m.waits, m.up = nil, nil, w.up(step.up)
				got, err := step.do()
				if err != nil || !slices.Equal(m.calls, step.want) {
					t.Fatalf("%s: %v\ncalls %q\nwant  %q", step.name, err, m.calls, step.want)
				}
				for i, c := range m.calls {
					if slices.Contains(starts, c) && m.waits[i] <= time.Duration(throttle)*time.Second {
						t.Errorf("%s: %s within %s, not past the %ds throttle", step.name, c, m.waits[i], throttle)
					}
					if slices.Contains(stops, c) && m.waits[i] <= time.Duration(bound)*time.Second {
						t.Errorf("%s: %s within %s, not past the %ds stop bound", step.name, c, m.waits[i], bound)
					}
				}
				switch r := got.(type) {
				case Installed:
					if r.PID != step.pid || r.Changed != (step.name != "install unchanged") || !slices.Equal(r.Differs, differs[step.name]) {
						t.Errorf("%s: %+v", step.name, r)
					}
				case Restarted:
					if r.PID != step.pid || r.PreviousPID != step.was {
						t.Errorf("%s: %+v", step.name, r)
					}
				case Status:
					if r.State != "ready" || r.Watcher != "ready" || !r.Current || !r.Loaded || r.PID != step.pid || r.Next != map[bool]string{true: "munsu service restart"}[r.RestartNeeded] {
						t.Errorf("%s: %+v", step.name, r)
					}
				case Uninstalled:
					if _, err := os.Lstat(P); !r.Removed || err == nil {
						t.Errorf("%s: %+v left %s", step.name, r, P)
					}
					for _, p := range kept {
						if _, err := os.Lstat(p); err != nil {
							t.Errorf("%s removed %s", step.name, p)
						}
					}
				}
			}
			fg := &watcher{t: t, h: h, exe: bin, now: s.now}
			t.Cleanup(fg.down)
			// reg writes the registration file: what install would write now, or data.
			reg := func(data []byte) {
				u, err := s.unit(h, environ)
				if data == nil && err == nil {
					data = s.m.render(u)
				}
				if err == nil {
					err = os.WriteFile(P, data, 0o600)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			for _, c := range []struct {
				name                 string
				before               func()
				state, watcher, next string
			}{
				{"after uninstall", nil, "unregistered", "stopped", unregistered},
				{"a foreground watcher after uninstall", fg.up(self), "unregistered", "ready", unregistered},
				{"a stale foreground watcher", func() { clock = clock.Add(beat.StaleAfter + time.Second) }, "unregistered", "stale", fmt.Sprintf("end watcher pid %d yourself with kill -CONT %[1]d && kill %[1]d, then %s", self.PID, unregistered)},
				{"a stale watcher beside an unloaded registration", func() { reg(nil) }, "registered", "stale", "munsu service restart"},
				{"the service's stale watcher", func() {
					reg(nil)
					m.loaded, fg.label = true, L
					fg.down()
					fg.up(self)()
					clock = clock.Add(beat.StaleAfter + time.Second)
				}, "stale", "stale", "munsu service restart"},
				{"the service's stale watcher beside a changed registration", func() { reg([]byte("old")) }, "stale", "stale", "munsu service restart; the registration differs: registration"},
				{"the service's starting watcher", func() {
					reg(nil)
					b, err := beat.ReadBeat(h)
					b.Ready, b.Time = time.Time{}, clock
					if err == nil {
						err = store.WriteYAML(h.WatchBeat(), b)
					}
					if err != nil {
						t.Fatal(err)
					}
				}, "running", "starting", "munsu service restart"},
				{"a stopped watcher beside a registration", fg.down, "failed", "stopped", "munsu service restart"},
				{"a stopped watcher beside a registration with another munsu path", func() {
					u, err := s.unit(h, environ)
					if err != nil {
						t.Fatal(err)
					}
					u.Argv[0] = "/other/munsu"
					reg(s.m.render(u))
				}, "failed", "stopped", "munsu service install; the registration differs: argv"},
			} {
				if c.before != nil {
					c.before()
				}
				st, err := s.Status(h, environ)
				running := c.watcher != "stopped"
				if err != nil || st.State != c.state || st.Watcher != c.watcher || st.Next != c.next || (st.PID == self.PID) != running || running && st.Beat.Location() != time.UTC {
					t.Errorf("%s: %+v %v", c.name, st, err)
				}
			}
			// A ready or stopped watcher of the service beside a registration written from one env and read
			// from another: reg and caller change the env both start from, which has both servers. A stopped
			// watcher gets restart named, with what differs, unless the registration differs by more than
			// dropped servers, which gets install named with what differs.
			m.loaded, fg.label = true, L
			base := set("REX_SERVER=" + rex)(environ)
			install := "munsu service install"
			for _, c := range []struct {
				name        string
				reg, caller func([]string) []string
				argv        string
				file        func([]byte) []byte
				want        []Diff
				next        []string
				install     bool
				stopped     bool
			}{
				{"the caller has the same servers", nil, nil, "", nil, nil, nil, false, false},
				{"the caller lacks REX_SERVER", nil, del("REX_SERVER"), "", nil, []Diff{{"REX_SERVER", rex, ""}}, []string{"REX_SERVER=" + rex}, false, false},
				{"the caller lacks both servers", nil, del("REX_SERVER", "HERDR_SOCKET_PATH"), "", nil, []Diff{{"HERDR_SOCKET_PATH", herdr, ""}, {"REX_SERVER", rex, ""}}, []string{"HERDR_SOCKET_PATH=" + herdr, "REX_SERVER=" + rex}, false, false},
				{"the caller's PATH differs", nil, set("PATH=/opt/other"), "", nil, []Diff{{Key: "PATH"}}, nil, true, false},
				{"the caller's PATH differs and it lacks REX_SERVER", nil, func(env []string) []string { return del("REX_SERVER")(set("PATH=/opt/other")(env)) }, "", nil, []Diff{{Key: "PATH"}, {"REX_SERVER", rex, ""}}, nil, true, false},
				{"the caller changes REX_SERVER", nil, set("REX_SERVER=" + rex2), "", nil, []Diff{{"REX_SERVER", rex, rex2}}, nil, true, false},
				{"the caller adds REX_SERVER", del("REX_SERVER"), nil, "", nil, []Diff{{"REX_SERVER", "", rex}}, nil, true, false},
				{"munsu's path differs", nil, nil, "/other/munsu", nil, []Diff{{Key: "argv"}}, nil, true, false},
				{"the file is not munsu's", nil, nil, "", func([]byte) []byte { return []byte("old") }, []Diff{{Key: "registration"}}, nil, true, false},
				{"the file is munsu's with a trailing byte", nil, nil, "", func(b []byte) []byte { return append(b, 'x') }, []Diff{{Key: "registration"}}, nil, true, false},
				{"the caller sets REX_SERVER empty", nil, set("REX_SERVER="), "", nil, []Diff{{"REX_SERVER", rex, ""}}, []string{"REX_SERVER=" + rex}, false, false},
				{"stopped, the caller lacks REX_SERVER", nil, del("REX_SERVER"), "", nil, []Diff{{"REX_SERVER", rex, ""}}, []string{"REX_SERVER registered=" + rex}, false, true},
				{"stopped, the caller's PATH differs", nil, set("PATH=/opt/other"), "", nil, []Diff{{Key: "PATH"}}, []string{"PATH"}, true, true},
				{"stopped, nothing differs", nil, nil, "", nil, nil, nil, false, true},
			} {
				re, ce := base, base
				if c.reg != nil {
					re = c.reg(base)
				}
				if c.caller != nil {
					ce = c.caller(base)
				}
				ru, err := s.unit(h, re)
				if err != nil {
					t.Fatal(err)
				}
				if c.argv != "" {
					ru.Argv[0] = c.argv
				}
				data := s.m.render(ru)
				if c.file != nil {
					data = c.file(data)
				}
				if err := os.WriteFile(P, data, 0o600); err != nil {
					t.Fatal(err)
				}
				fg.down()
				state := "failed"
				if !c.stopped {
					fg.up(self)()
					state = "ready"
				}
				st, err := s.Status(h, ce)
				bare := st.Next == install || strings.HasPrefix(st.Next, install+";")
				if err != nil || st.State != state || st.Current != (len(c.want) == 0) || !slices.Equal(st.Differs, c.want) || bare != c.install || (st.Next == "") != (len(c.want) == 0 && !c.stopped) || c.stopped && !c.install && !strings.HasPrefix(st.Next, "munsu service restart") {
					t.Errorf("%s: %+v %v", c.name, st, err)
				}
				for _, tok := range c.next {
					if !strings.Contains(st.Next, tok) {
						t.Errorf("%s: next %q lacks %q", c.name, st.Next, tok)
					}
				}
				if !c.install && strings.Contains(st.Next, install) {
					t.Errorf("%s: next %q names install", c.name, st.Next)
				}
			}
		})
	}
}

// TestRefusals: install and restart fail on a manager call that fails, on a
// changed registration's job the manager still has loaded 65s after its unload and on a watcher
// not ready within 30s, each naming munsu service status, and the nearest valid case, a manager
// that runs a real watcher, installs.
func TestRefusals(t *testing.T) {
	t.Parallel()
	for _, goos := range []string{"darwin", "linux"} {
		for _, tc := range []struct {
			// fail is the manager call that fails, which the refusal names.
			name, fail string
			restart    bool
			watcher    bool
			// old is a loaded, changed registration whose ready watcher outlives its bootout.
			old bool
			// linger is how many polls its job stays loaded after its unload.
			linger int
			// want's tokens are split at "…".
			want string
		}{
			{"install: the manager call fails", map[string]string{"darwin": "launchctl bootstrap", "linux": "systemctl --user enable"}[goos], false, false, false, 0, "failed: exit status 1…munsu service status"},
			{"restart: the manager call fails", map[string]string{"darwin": "launchctl kickstart", "linux": "systemctl --user start"}[goos], true, false, false, 0, "failed: exit status 1…munsu service status"},
			{"restart: the stop fails while its watcher runs", map[string]string{"darwin": "launchctl kill", "linux": "systemctl --user stop"}[goos], true, false, true, 0, "failed: exit status 1…munsu service status"},
			{"install: the old job stays loaded after its unload", "", false, false, true, 1000, "loaded 1m5s…munsu service status"},
			{"install: no ready watcher within 30s", "", false, false, false, 0, "not ready within 30s…stopped…munsu service status"},
			{"restart: no ready watcher within 30s", "", true, false, false, 0, "not ready within 30s…stopped…munsu service status"},
			{"install: a changed registration's old watcher still runs", "", false, false, true, 0, "no new watcher…the one before…munsu service status"},
			{"install: the manager runs a watcher", "", false, true, false, 0, ""},
		} {
			t.Run(goos+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				h, environ := home(t)
				m := &fake{fail: tc.fail, loaded: tc.restart, linger: tc.linger, up: func() {}, down: func() {}}
				s := New(goos, t.TempDir(), uid, m.run)
				clock := time.Now()
				if !tc.watcher {
					s.now, s.sleep = func() time.Time { return clock }, func(d time.Duration) { clock = clock.Add(d) }
				}
				u, err := s.unit(h, environ)
				if err != nil {
					t.Fatal(err)
				}
				if tc.old {
					os.MkdirAll(filepath.Dir(s.m.path(u.Label)), 0o700)
					if err := os.WriteFile(s.m.path(u.Label), []byte("old"), 0o600); err != nil {
						t.Fatal(err)
					}
					w := &watcher{t: t, h: h, label: u.Label, exe: u.Argv[0], now: s.now}
					w.up(child(t))()
					t.Cleanup(w.down)
					m.loaded = true
				}
				if tc.watcher {
					ctx, cancel := context.WithCancel(context.Background())
					ended := make(chan struct{})
					m.up = func() {
						we := task.Env{Home: h, Sys: task.OS(), Environ: append(slices.Clone(environ), "MUNSU_SERVICE="+u.Label), Host: func(string) (pane.Host, error) { return nil, os.ErrNotExist }}
						go func() { defer close(ended); watch.Run(ctx, we, false) }()
					}
					t.Cleanup(func() { cancel(); <-ended })
				}
				if tc.restart {
					_, err = s.Restart(h, environ)
				} else {
					_, err = s.Install(h, environ)
				}
				bad := (tc.want == "") != (err == nil)
				rest := fmt.Sprint(err)
				for _, tok := range append([]string{tc.fail}, strings.Split(tc.want, "…")...) {
					i := strings.Index(rest, tok)
					if bad = bad || i < 0; bad {
						break
					}
					rest = rest[i+len(tok):]
				}
				if bad {
					t.Fatalf("err %v, want %q from %q", err, tc.want, tc.fail)
				}
				if tc.want == "" {
					if w, b := beat.Readiness(h, proc.Probe, time.Now()); w != beat.WatcherReady || b.Service != u.Label {
						t.Errorf("watcher %s for service %q", w, b.Service)
					}
				}
			})
		}
	}
}
