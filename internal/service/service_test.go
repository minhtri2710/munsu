package service

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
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
	"github.com/minhtri2710/munsu/internal/testwait"
	"github.com/minhtri2710/munsu/internal/watch"
)

const uid = 501

// home's env carries a token no registration may hold.
func home(t *testing.T) (store.Home, []string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	noErr(t, err)
	h := store.Home{Root: filepath.Join(dir, ".munsu")}
	noErr(t, os.MkdirAll(h.Root, 0o700))
	noErr(t, store.WriteYAML(h.Config(), config.Config{Defaults: config.Defaults{Host: "tmux"}}))
	return h, []string{"HOME=" + dir, "PATH=/usr/bin:/bin", "LANG=C.UTF-8", "LC_ALL=C",
		"FOO_TOKEN=secret", "TMUX=/tmp/x,1,0", "MUNSU_SEAT=soldier-1", "PATH=/opt/bin:/usr/bin",
		"HERDR_SOCKET_PATH=/tmp/h.sock", "REX_SERVER=unix:///tmp/a%20b/rex.sock", "REX_BLOCK=block:1", "REX_SESSION=session:1"}
}

// fake's systemd stop of a watcher not in ignore kills it, as TimeoutStopSec does. An unloaded job
// still reports loaded for linger more polls, and a load meanwhile fails, as launchd's does after
// a bootout.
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
	noErr(t, c.Start())
	t.Cleanup(func() { c.Process.Kill(); c.Wait() })
	var id proc.Ident
	var err error
	testwait.Until(t, 10*time.Second, 10*time.Millisecond, func() bool {
		id, err = proc.Probe(c.Process.Pid)
		return err == nil && strings.HasPrefix(id.Program, "sleep")
	}, "pid %d never probed as sleep", c.Process.Pid)
	return id
}

func TestIdentity(t *testing.T) {
	t.Parallel()
	h, environ := home(t)
	link := filepath.Join(filepath.Dir(h.Root), "link")
	noErr(t, os.Symlink(h.Root, link))
	other, _ := home(t)
	label := func(uid int, h store.Home) string {
		u, err := New("darwin", t.TempDir(), uid, nil).unit(h, environ)
		noErr(t, err)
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
	fresh := store.Home{Root: filepath.Join(link, "new", ".munsu")}
	st, err := New("darwin", t.TempDir(), uid, nil).Status(fresh, environ)
	if _, lerr := os.Lstat(fresh.Root); err != nil || !errors.Is(lerr, fs.ErrNotExist) {
		t.Errorf("status of a home not created yet: %v; it made %s (%v)", err, fresh.Root, lerr)
	}
	noErr(t, os.MkdirAll(fresh.Root, 0o700))
	if label(uid, fresh) != st.Service {
		t.Error("a home not created yet names another service than once created")
	}
}

func TestRender(t *testing.T) {
	t.Parallel()
	// The watcher registrations of munsu c3837359, before a home could have a web service: a line
	// with the file's path, then its bytes.
	for goos, name := range map[string]string{"darwin": "watch.plist", "linux": "watch.service"} {
		want, err := os.ReadFile(filepath.Join("testdata", name))
		noErr(t, err)
		u := unit{Label: "munsu.watch.0123456789abcdef", Home: store.Home{Root: "/Users/a b/.munsu"}, Argv: []string{"/opt/bin/munsu", "watch"},
			Env: [][2]string{{"HOME", "/Users/a b"}, {"LANG", "C.UTF-8"}, {"MUNSU_SERVICE", "munsu.watch.0123456789abcdef"}, {"PATH", "/opt/bin:/usr/bin"}}}
		m := New(goos, "/h", uid, nil).m
		if got := m.path(u.Label) + "\n" + string(m.render(u)); got != string(want) {
			t.Errorf("%s: the watcher's registration changed:\n%s", goos, got)
		}
	}
	h, environ := home(t)
	odd := filepath.Join(filepath.Dir(h.Root), "a b%c$d\"e\\f\ng", ".munsu")
	for i := range 4 {
		goos, command, log := []string{"darwin", "linux"}[i%2], "watch", "watch.log"
		s := New(goos, t.TempDir(), uid, nil)
		if i > 1 {
			s, command, log = s.Web(), "serve", "serve.log"
		}
		u, err := s.unit(h, environ)
		noErr(t, err)
		if !slices.Equal(u.Argv[1:], []string{command}) {
			t.Errorf("%s: argv %q, want munsu %s alone", goos, u.Argv, command)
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
			"StandardOutPath": filepath.Join(odd, log), "StandardErrorPath": filepath.Join(odd, log), "Label": u.Label}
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
		noErr(t, err)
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

const unregistered = "munsu service install, or munsu watch in the foreground where no user manager should run it"

func TestLifecycle(t *testing.T) {
	t.Parallel()
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			t.Parallel()
			h, environ := home(t)
			dir := t.TempDir()
			m := &fake{}
			s := New(goos, dir, uid, m.run)
			// Off UTC, so a beat left in its zone shows.
			clock := time.Now().In(time.FixedZone("ICT", 7*60*60))
			s.now, s.sleep = func() time.Time { return clock }, func(d time.Duration) { clock = clock.Add(d) }
			bin, at := filepath.Join(t.TempDir(), "munsu"), time.Unix(1700000000, 0)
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
				noErr(t, err)
			}
			put("v1", at, false)
			s.exe = func() (string, error) { return bin, nil }
			u, err := s.unit(h, environ)
			noErr(t, err)
			self, err := proc.Probe(os.Getpid())
			noErr(t, err)
			first := child(t)
			L, P, N := u.Label, s.m.path(u.Label), "munsu-watch-"+strings.TrimPrefix(u.Label, "munsu.watch.")+".service"
			darwin := goos == "darwin"
			if !darwin && P != filepath.Join(dir, ".config", "systemd", "user", N) {
				t.Fatalf("unit file %s", P)
			}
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
			noErr(t, err)
			bound, err := strconv.Atoi(keys[pick([]string{"ExitTimeOut"}, []string{"TimeoutStopSec"})[0]])
			noErr(t, err)
			w := &watcher{t: t, h: h, label: L, exe: bin, now: s.now}
			restarted := func() {
				b, err := beat.ReadBeat(h)
				if err == nil {
					b.Exe, err = beat.ExeOf(bin)
				}
				if err == nil {
					err = store.WriteYAML(h.WatchBeat(), b)
				}
				noErr(t, err)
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
						noErr(t, os.WriteFile(p, nil, 0o600))
					}
				}, func() (any, error) { return s.Uninstall(h, environ) }, self,
					pick([]string{"launchctl print gui/501/" + L, "launchctl bootout gui/501/" + L, "launchctl print gui/501/" + L, "launchctl print gui/501/" + L, "launchctl print gui/501/" + L},
						[]string{"systemctl --user is-enabled --quiet " + N, "systemctl --user disable --now " + N, "systemctl --user is-active --quiet " + N, "systemctl --user is-active --quiet " + N, "systemctl --user is-active --quiet " + N, "systemctl --user daemon-reload"}), 0, 0},
				{"install again", nil, func() (any, error) { return s.Install(h, environ) }, first, fresh, first.PID, 0},
				{"uninstall a unit that is not running", func() { m.loaded = false; w.down() }, func() (any, error) { return s.Uninstall(h, environ) }, self,
					pick([]string{"launchctl print gui/501/" + L}, []string{"systemctl --user is-enabled --quiet " + N, "systemctl --user disable --now " + N, "systemctl --user is-active --quiet " + N, "systemctl --user daemon-reload"}), 0, 0},
				{"uninstall a file that never loaded", func() {
					noErr(t, os.WriteFile(P, nil, 0o600))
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
			reg := func(data []byte) {
				u, err := s.unit(h, environ)
				if data == nil && err == nil {
					data = s.m.render(u)
				}
				if err == nil {
					err = os.WriteFile(P, data, 0o600)
				}
				noErr(t, err)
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
					noErr(t, err)
				}, "running", "starting", "munsu service restart"},
				{"a stopped watcher beside a registration", fg.down, "failed", "stopped", "munsu service restart"},
				{"a stopped watcher beside a registration with another munsu path", func() {
					u, err := s.unit(h, environ)
					noErr(t, err)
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
				{"the caller's PATH differs", nil, set("PATH=/opt/other"), "", nil, []Diff{{Key: "PATH"}}, nil, false, false},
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
				noErr(t, err)
				if c.argv != "" {
					ru.Argv[0] = c.argv
				}
				data := s.m.render(ru)
				if c.file != nil {
					data = c.file(data)
				}
				noErr(t, os.WriteFile(P, data, 0o600))
				fg.down()
				state := "failed"
				if !c.stopped {
					fg.up(self)()
					state = "ready"
				}
				st, err := s.Status(h, ce)
				bare := st.Next == install || strings.HasPrefix(st.Next, install+";")
				quiet := !c.stopped && (len(c.want) == 0 || slices.Equal(c.want, []Diff{{Key: "PATH"}}))
				if err != nil || st.State != state || st.Current != (len(c.want) == 0) || !slices.Equal(st.Differs, c.want) || bare != c.install || (st.Next == "") != quiet || c.stopped && !c.install && !strings.HasPrefix(st.Next, "munsu service restart") {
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

func TestRefusals(t *testing.T) {
	t.Parallel()
	for _, goos := range []string{"darwin", "linux"} {
		for _, tc := range []struct {
			name, fail string
			restart    bool
			watcher    bool
			old        bool
			linger     int
			want       string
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
				noErr(t, err)
				if tc.old {
					os.MkdirAll(filepath.Dir(s.m.path(u.Label)), 0o700)
					noErr(t, os.WriteFile(s.m.path(u.Label), []byte("old"), 0o600))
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
				if data, _ := os.ReadFile(s.m.path(u.Label)); tc.old && !tc.restart && string(data) != "old" {
					t.Errorf("a failed swap left the registration %q, want the old one back", data)
				}
				if tc.want == "" {
					if w, b := beat.Readiness(h, proc.Probe, time.Now()); w != beat.WatcherReady || b.Service != u.Label {
						t.Errorf("watcher %s for service %q", w, b.Service)
					}
				}
			})
		}
	}
	t.Run("gone fails closed on WatcherUnknown", func(t *testing.T) {
		t.Parallel()
		h, _ := home(t)
		s := New("darwin", t.TempDir(), uid, func(time.Duration, ...string) error { return nil })
		label := Label(uid, h.Root)
		if !s.gone(h, label, 0) {
			t.Fatal("gone = false when watch.beat is absent (WatcherStopped)")
		}
		noErr(t, os.WriteFile(h.WatchBeat(), []byte("{"), 0o600))
		if s.gone(h, label, 0) {
			t.Fatal("gone = true when watch.beat is corrupt (WatcherUnknown), want false")
		}
	})
}

// TestWeb: the web service takes its port only when no other munsu serve of the home and no other
// program holds it, is ready only by its own answer there, leaves nothing behind when an install
// fails, and never touches the watcher's service.
func TestWeb(t *testing.T) {
	t.Parallel()
	for _, goos := range []string{"darwin", "linux"} {
		for _, tc := range []struct {
			name string
			// before runs with the port free; up is what the manager's start does.
			before func(t *testing.T, h store.Home, addr string)
			up     func(t *testing.T, h store.Home, label, addr string)
			want   string
			called bool
		}{
			{"another serve of the home runs", func(t *testing.T, h store.Home, _ string) {
				lk, err := os.OpenFile(h.ChatsLock(), os.O_CREATE|os.O_RDWR, 0o600)
				noErr(t, err)
				t.Cleanup(func() { lk.Close() })
				noErr(t, syscall.Flock(int(lk.Fd()), syscall.LOCK_EX))
			}, nil, "another munsu serve of this home…stop it…munsu service install web", false},
			{"another program has the port", func(t *testing.T, _ store.Home, addr string) { answer(t, addr) }, nil,
				"cannot listen on 127.0.0.1:…address already in use…lsof…munsu service install web", false},
			{"it never answers", nil, func(t *testing.T, h store.Home, label, addr string) { webBeat(t, h, label, addr, child(t)) },
				"web server…not ready within 30s (it is stale)…serve.log…munsu service status web", true},
			{"another program answers", nil, func(t *testing.T, h store.Home, label, addr string) {
				id := child(t)
				id.Start, id.Ticks = id.Start.Add(-time.Hour), id.Ticks-1
				webBeat(t, h, label, addr, id)
				answer(t, addr)
			}, "not ready within 30s (it is stopped)", true},
			{"it answers", nil, func(t *testing.T, h store.Home, label, addr string) {
				answer(t, addr)
				webBeat(t, h, label, addr, child(t))
			}, "", true},
		} {
			t.Run(goos+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				h, environ := home(t)
				ln, err := net.Listen("tcp4", "127.0.0.1:0")
				noErr(t, err)
				addr := ln.Addr().String()
				noErr(t, ln.Close())
				m := &fake{down: func() { os.Remove(h.ServeBeat()) }}
				watcher := New(goos, t.TempDir(), uid, m.run)
				clock := time.Now()
				watcher.now, watcher.sleep, watcher.addr = func() time.Time { return clock }, func(d time.Duration) { clock = clock.Add(d) }, addr
				s := watcher.Web()
				u, err := s.unit(h, environ)
				noErr(t, err)
				wreg, err := watcher.Registration(h, environ)
				noErr(t, err)
				noErr(t, os.MkdirAll(filepath.Dir(wreg), 0o700))
				noErr(t, os.WriteFile(wreg, []byte("the watcher's"), 0o600))
				m.up = func() { tc.up(t, h, u.Label, addr) }
				if tc.before != nil {
					tc.before(t, h, addr)
				}
				in, err := s.Install(h, environ)
				rest, ok := fmt.Sprint(err), (err == nil) == (tc.want == "")
				for _, tok := range strings.Split(tc.want, "…") {
					i := strings.Index(rest, tok)
					if ok = ok && i >= 0; !ok {
						t.Fatalf("err %v, want %q", err, tc.want)
					}
					rest = rest[i+len(tok):]
				}
				if (len(m.calls) > 0) != tc.called {
					t.Errorf("calls %q", m.calls)
				}
				if tc.want != "" {
					if m.loaded || s.Registered(h, environ) {
						t.Errorf("a failed install left loaded %v, registered %v", m.loaded, s.Registered(h, environ))
					}
				} else {
					st, err := s.Status(h, environ)
					if err != nil || st.State != "ready" || st.Watcher != "" || st.PID != in.PID || !st.Current || st.RestartNeeded || st.Next != "" {
						t.Errorf("status %+v, %v", st, err)
					}
					b, err := beat.ReadServe(h)
					noErr(t, err)
					b.Exe.Ino++
					noErr(t, store.WriteYAML(h.ServeBeat(), b))
					if st, err := s.Status(h, environ); err != nil || !st.RestartNeeded || st.Next != "munsu service restart web" {
						t.Errorf("status on a new binary %+v, %v", st, err)
					}
					if out, err := s.Uninstall(h, environ); err != nil || !out.Removed || s.Registered(h, environ) {
						t.Errorf("uninstall %+v, %v", out, err)
					}
				}
				if data, err := os.ReadFile(wreg); string(data) != "the watcher's" {
					t.Errorf("the watcher's registration reads %q, %v", data, err)
				}
				if label := Label(uid, h.Root); slices.ContainsFunc(m.calls, func(c string) bool { return strings.Contains(c, label) || strings.Contains(c, "munsu-watch-") }) {
					t.Errorf("calls name the watcher's service: %q", m.calls)
				}
			})
		}
	}
}

// answer answers HTTP at addr until the test ends.
func answer(t *testing.T, addr string) {
	ln, err := net.Listen("tcp4", addr)
	noErr(t, err)
	srv := &http.Server{Handler: http.NotFoundHandler()}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
}

func webBeat(t *testing.T, h store.Home, label, addr string, id proc.Ident) {
	exe, err := os.Executable()
	noErr(t, err)
	x, err := beat.ExeOf(exe)
	noErr(t, err)
	noErr(t, store.WriteYAML(h.ServeBeat(), beat.Beat{Ident: id, Service: label, Time: time.Now(), Exe: x, Addr: addr}))
}

func noErr(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
