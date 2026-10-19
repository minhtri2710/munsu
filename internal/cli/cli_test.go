package cli

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"go.yaml.in/yaml/v3"
)

var update = flag.Bool("update", false, "rewrite golden files")

type fakeHost struct {
	pane.Host
	alive  map[string]pane.State
	screen []string
}

func (f fakeHost) Alive(tag string, _ pane.Ident) pane.State { return f.alive[tag] }
func (f fakeHost) Read(string, int) ([]string, error)        { return f.screen, nil }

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
	ensured  int
}

func newRig(t *testing.T, tty bool) *rig {
	t.Helper()
	r := &rig{home: t.TempDir()}
	t.Setenv("HOME", r.home)
	t.Setenv("MUNSU_TASK", "")
	t.Setenv("MUNSU_SEAT", "")
	host := fakeHost{alive: map[string]pane.State{"fix.login/soldier-1": pane.Alive},
		screen: []string{"working \x1b[31mred\x1b[0m", "\x1b]0;title\x07done"}}
	r.a = &app{out: &r.out, err: &r.err, in: failReader{t}, tty: tty,
		host: func(name string) (pane.Host, error) {
			if name != "tmux" {
				return nil, errors.New("pane host " + name + " is not installed")
			}
			return host, nil
		},
		ensure: func(task.Env) error { r.ensured++; return nil }}
	return r
}

func (r *rig) run(args ...string) int {
	r.out.Reset()
	r.err.Reset()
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

// fixture writes task fix.login on solo: a live unfenced soldier, a passed round with one
// reason holding control bytes, one unacked lead message and a plugin dropped since start.
func (r *rig) fixture(t *testing.T) {
	t.Helper()
	d := filepath.Join(r.home, ".munsu", "tasks", "fix.login")
	l, err := layout.Load("solo", "")
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), store.Config{Labels: map[string]string{"lead": "general"},
		Defaults: store.Defaults{Host: "tmux"}, Projects: map[string]store.Project{"app": {Path: "/src/app"}}})
	write(t, filepath.Join(d, "task.yaml"), task.Task{ID: "fix.login", UUID: "u1", Project: "app", Host: "tmux", BaseBranch: "main",
		Lead: "lead:%1", Plugins: []string{"acme"}})
	write(t, filepath.Join(d, "layout.yaml"), l)
	sha := strings.Repeat("a", 40)
	write(t, filepath.Join(d, "round"), []byte("1 "+sha+" open\n1 "+sha+" PASS\n"))
	write(t, filepath.Join(d, "seats", "soldier-1", "seat.yaml"), task.Seat{Role: "soldier", Harness: "claude", Wrap: plugin.Wrap{Level: "off"}})
	write(t, filepath.Join(d, "seats", "soldier-1", "ident"), pane.Ident{PID: 42, Start: time.Unix(0, 0).UTC(), Program: "claude"})
	write(t, filepath.Join(d, "seats", "reviewer-1.r1", "seat.yaml"), task.Seat{Role: "reviewer", Harness: "pi", Wrap: plugin.Wrap{Level: "off"}})
	write(t, filepath.Join(d, "seats", "reviewer-1.r1", "verdict"), []byte("PASS req1\n"))
	write(t, filepath.Join(d, "seats", "reviewer-1.r1", "files", "req1.md"), []byte("looks \x1b[1mgood\x1b[0m\nsecond line\n"))
	write(t, filepath.Join(d, "seats", "lead", "inbox", "m1"), []byte("from: fix.login/soldier-1\n\nhi\n"))
	if err := os.MkdirAll(filepath.Join(d, "seats", "soldier-1", "rw", "req"), 0o700); err != nil {
		t.Fatal(err)
	}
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
		name string
		tty  bool
		args []string
	}{
		{"ls.tty.golden", true, []string{"ls"}},
		{"ls.json.golden", false, []string{"ls"}},
		{"ls-seat.tty.golden", true, []string{"ls", "fix.login/soldier-1"}},
		{"ls-seat.json.golden", true, []string{"ls", "fix.login/soldier-1", "--json"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.tty)
			r.fixture(t)
			if code := r.run(c.args...); code != 0 {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			got := strings.ReplaceAll(r.out.String(), r.home, "$HOME")
			if strings.Contains(got, "\x1b") || strings.Contains(got, "\x07") {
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
		// Accessible huh: project name, host, provider, layout (2 = solo after council-review).
		{"tty prompts", true, iotest.OneByteReader(strings.NewReader("demo\n2\n1\n2\n")), nil, "solo"},
		{"no tty never prompts", false, nil, []string{"--layout", "council-review"}, "council-review"},
		{"--json never prompts", true, nil, []string{"--json"}, "solo"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.tty)
			if c.in != nil {
				r.a.in, r.a.prompt, r.a.accessible = c.in, true, true
			} else {
				r.a.prompt = c.tty
			}
			if code := r.run(append([]string{"init"}, c.args...)...); code != 0 {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			cfg, err := store.LoadConfig(store.Home{Root: filepath.Join(r.home, ".munsu")})
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Defaults.Layout != c.layout || cfg.Labels["lead"] != "general" || cfg.Defaults.Worktree == "" {
				t.Errorf("config %+v", cfg)
			}
			if c.in != nil && cfg.Defaults.Host != "tmux" || len(cfg.Projects) != 1 {
				t.Errorf("host %q projects %v", cfg.Defaults.Host, cfg.Projects)
			}
			if c.in != nil && cfg.Projects["demo"].Path == "" {
				t.Errorf("prompted project name not recorded: %v", cfg.Projects)
			}
			if !strings.Contains(r.out.String(), "reader opt-in") {
				t.Errorf("no reader opt-in line: %s", r.out.String())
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

// TestRefusals holds each cli refusal's blocking row and its nearest valid row.
func TestRefusals(t *testing.T) {
	for _, c := range []struct {
		name, host string
		args       []string
		refusal    string
	}{
		{"ls unknown seat", "tmux", []string{"ls", "fix.login/soldier-9"}, "task fix.login has no seat soldier-9; list its seats with munsu ls fix.login"},
		{"ls known seat", "tmux", []string{"ls", "fix.login/soldier-1"}, ""},
		{"doctor missing host", "herdr", []string{"doctor"}, "pane host herdr is missing"},
		{"doctor host present", "tmux", []string{"doctor"}, ""},
		{"bad arguments", "tmux", []string{"send", "x"}, "usage: munsu send \\u003cto\\u003e"},
		{"good arguments", "tmux", []string{"send", "x", "hi", "--dry-run"}, "no live task has a seat x"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), store.Config{Defaults: store.Defaults{Host: c.host},
				Projects: map[string]store.Project{"app": {Path: "/src/app"}}})
			code := r.run(c.args...)
			got := r.err.String()
			if c.refusal == "" && code != 0 || c.refusal != "" && !strings.Contains(got, c.refusal) {
				t.Errorf("exit %d, want refusal %q, got %s", code, c.refusal, got)
			}
		})
	}
}

func TestSeatRequests(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	t.Setenv("MUNSU_TASK", "fix.login")
	t.Setenv("MUNSU_SEAT", "soldier-1")
	for _, c := range []struct {
		args []string
		want map[string]any
	}{
		{[]string{"review", "child"}, map[string]any{"kind": "manage", "verb": "review", "target": "child"}},
		{[]string{"restart", "child/soldier-1", "--fresh"}, map[string]any{"kind": "manage", "verb": "restart", "target": "child/soldier-1", "fresh": true, "harness": ""}},
		{[]string{"stop", "child", "--discard"}, map[string]any{"kind": "manage", "verb": "stop", "target": "child", "seat": "", "discard": true}},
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
		var got map[string]any
		data, _ := os.ReadFile(filepath.Join(dir, ents[0].Name()))
		yaml.Unmarshal(data, &got)
		if len(got) != len(c.want) {
			t.Errorf("%v: request %v, want %v", c.args, got, c.want)
		}
		for k, v := range c.want {
			if got[k] != v {
				t.Errorf("%v: %s = %v, want %v", c.args, k, got[k], v)
			}
		}
	}
	if r.ensured != 0 {
		t.Errorf("a seat started the watcher %d times", r.ensured)
	}
}
