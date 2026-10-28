package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// The fake plugin logs its name to plugins/calls, records its stdin, cwd, env and args next
// to itself, prints run.out and exits with run.exit. With run.hang it starts a background
// sleep and waits.
const fakeScript = `#!/bin/sh
basename "$(dirname "$0")" >> "$(dirname "$(dirname "$0")")/calls"
cat > "$0.in"
pwd -P > "$0.cwd"
env > "$0.env"
echo "$@" > "$0.args"
if [ -f "$0.hang" ]; then sleep 30 & echo $! > "$0.pid"; wait; fi
cat "$0.out" 2>/dev/null
exit $(cat "$0.exit" 2>/dev/null || echo 0)
`

type env struct {
	t *testing.T
	h store.Home
	c *store.Config
	p *Host
}

func newEnv(t *testing.T) *env {
	h := store.Home{Root: filepath.Join(t.TempDir(), ".munsu")}
	os.MkdirAll(h.Root, 0o700)
	if err := store.WriteYAML(h.Path("config.yaml"), store.Config{Projects: map[string]store.Project{"p": {}, "q": {}}}); err != nil {
		t.Fatal(err)
	}
	c, err := store.LoadConfig(h)
	if err != nil {
		t.Fatal(err)
	}
	return &env{t, h, c, Open(h, c)}
}

func (e *env) file(name, f string) string { return e.h.Path("plugins", name, f) }

func (e *env) install(name string, lines ...string) {
	e.t.Helper()
	m := "name: " + name + "\n" + strings.Join(lines, "\n") + "\n"
	if !strings.Contains(m, "exec:") {
		m += "exec: run\n"
	}
	if !strings.Contains(m, "platforms:") {
		m += "platforms: [darwin, linux]\n"
	}
	os.MkdirAll(e.h.Path("plugins", name), 0o700)
	if err := os.WriteFile(e.file(name, "plugin.yaml"), []byte(m), 0o600); err != nil {
		e.t.Fatal(err)
	}
	os.WriteFile(e.file(name, "run"), []byte(fakeScript), 0o700)
	e.out(name, `{"ok":true}`)
}

func (e *env) out(name, s string) { os.WriteFile(e.file(name, "run.out"), []byte(s), 0o600) }

func (e *env) read(name, f string) string {
	data, _ := os.ReadFile(e.file(name, f))
	return string(data)
}

func (e *env) enable(name, project string) {
	e.t.Helper()
	if err := e.p.Enable(name, project); err != nil {
		e.t.Fatal(err)
	}
}

func contains(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" && err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
		t.Fatalf("err %v, want %q", err, want)
	}
}

const iso = "isolation: true\nhooks: [spawn_wrap, seat_probe]\nlevels: [standard, strict]"

func TestEnableRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, plugin, manifest, project, refuse string
		broken, step                            bool
		setup                                   func(e *env)
	}{
		{name: "exec outside the plugin dir refused", broken: true, plugin: "a", manifest: "exec: ../b/run",
			setup: func(e *env) { e.install("b") }, refuse: `exec "../b/run" is outside the plugin dir`},
		{name: "absolute exec refused", broken: true, plugin: "a", manifest: "exec: /bin/sh", refuse: "is outside the plugin dir"},
		{name: "exec symlinked outside refused", broken: true, plugin: "a", refuse: "is outside the plugin dir", setup: func(e *env) {
			e.install("b")
			os.MkdirAll(e.h.Path("plugins", "a"), 0o700)
			os.Symlink(e.file("b", "run"), e.file("a", "run"))
		}},
		{name: "exec inside the plugin dir allowed", plugin: "a", manifest: "exec: run"},
		{name: "reserved name refused", plugin: "fence-darwin", refuse: `plugin name "fence-darwin" is reserved for a built-in plugin; rename `, step: true},
		{name: "unreserved name allowed", plugin: "fence-darwinx"},
		{name: "parent-dir plugin name refused", plugin: "../a", refuse: `invalid plugin name "../a"`},
		{name: "hidden plugin name refused", plugin: ".a", refuse: `invalid plugin name ".a"`},
		{name: "plain plugin name allowed", plugin: "a"},
		{name: "unknown manifest key refused", broken: true, plugin: "a", manifest: "unknown: 1", refuse: "field unknown not found"},
		{name: "known manifest key allowed", plugin: "a", manifest: "version: 1"},
		{name: "exec in a symlink loop refused", broken: true, plugin: "a", refuse: "too many links", setup: func(e *env) {
			os.MkdirAll(e.h.Path("plugins", "a"), 0o700)
			os.Symlink("run", e.file("a", "run"))
		}},
		{name: "non-regular exec refused", broken: true, plugin: "a", manifest: "exec: .", refuse: "is not a regular file"},
		{name: "unknown project refused", plugin: "a", project: "nope", refuse: `no project "nope" in config.yaml; list them with munsu config show`},
		{name: "known project allowed", plugin: "a", project: "p"},
		{name: "core command collision refused", broken: true, plugin: "a", manifest: "commands: [stop]", refuse: `command "stop" collides with a core command`},
		{name: "dashboard command collision refused", broken: true, plugin: "a", manifest: "commands: [dashboard]", refuse: `command "dashboard" collides with a core command`},
		{name: "status command collision refused", broken: true, plugin: "a", manifest: "commands: [status]", refuse: `command "status" collides with a core command`},
		{name: "cobra completion command collision refused", broken: true, plugin: "a", manifest: "commands: [__complete]", refuse: `command "__complete" collides with a core command`},
		{name: "new command allowed", plugin: "a", manifest: "commands: [merge]"},
		{name: "plugin command collision refused", plugin: "a", manifest: "commands: [merge]", refuse: `command "merge" collides with plugin x; disable it first with munsu plugin disable x --project q, or rename the command in a's plugin.yaml`, step: true,
			setup: func(e *env) { e.install("x", "commands: [merge]"); e.enable("x", "q") }},
		{name: "distinct plugin command allowed", plugin: "a", manifest: "commands: [land]",
			setup: func(e *env) { e.install("x", "commands: [merge]"); e.enable("x", "q") }},
		{name: "re-enable for a project that disabled it with a colliding command refused", plugin: "a", manifest: "commands: [merge]", project: "p", step: true,
			refuse: `command "merge" collides with plugin x; disable it first with munsu plugin disable x --project p`,
			setup:  func(e *env) { e.p.Disable("a", "p"); e.install("x", "commands: [merge]"); e.enable("x", "p") }},
		{name: "re-enable for a project that disabled it with a distinct command allowed", plugin: "a", manifest: "commands: [land]", project: "p",
			setup: func(e *env) { e.p.Disable("a", "p"); e.install("x", "commands: [merge]"); e.enable("x", "p") }},
		{name: "second isolation plugin refused", plugin: "a", manifest: iso, project: "p", refuse: `isolation plugin f is already enabled for project "p"; disable it first with munsu plugin disable f --project p`, step: true,
			setup: func(e *env) { e.install("f", iso); e.enable("f", "p") }},
		{name: "second isolation plugin globally refused", plugin: "a", manifest: iso, refuse: `isolation plugin f is already enabled for project "p"; disable it first with munsu plugin disable f --project p`, step: true,
			setup: func(e *env) { e.install("f", iso); e.enable("f", "p") }},
		{name: "second isolation plugin for all projects refused", plugin: "a", manifest: iso, refuse: "isolation plugin f is already enabled for all projects; disable it first with munsu plugin disable f", step: true,
			setup: func(e *env) { e.install("f", iso); e.enable("f", "") }},
		{name: "isolation plugin in another project allowed", plugin: "a", manifest: iso, project: "q",
			setup: func(e *env) { e.install("f", iso); e.enable("f", "p") }},
		{name: "global isolation plugin disabled where another is enabled allowed", plugin: "a", manifest: iso,
			setup: func(e *env) { e.install("f", iso); e.enable("f", "p"); e.p.Disable("a", "p") }},
		{name: "isolation without seat_probe refused", broken: true, plugin: "a", manifest: "isolation: true\nhooks: [spawn_wrap]",
			refuse: "isolation plugin a does not implement seat_probe"},
		{name: "isolation with seat_probe allowed", plugin: "a", manifest: iso},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			if tc.setup != nil {
				tc.setup(e)
			}
			if _, err := os.Lstat(e.file(tc.plugin, "run")); err != nil {
				e.install(tc.plugin, tc.manifest)
			} else {
				os.WriteFile(e.file(tc.plugin, "plugin.yaml"), []byte("name: a\nexec: run\nplatforms: [darwin, linux]\n"), 0o600)
			}
			err := e.p.Enable(tc.plugin, tc.project)
			contains(t, err, tc.refuse)
			if errors.Is(err, ErrBroken) != tc.broken {
				t.Fatalf("errors.Is(%v, ErrBroken) != %v", err, tc.broken)
			}
			if errors.Is(err, store.ErrNextStep) != tc.step {
				t.Fatalf("errors.Is(%v, store.ErrNextStep) != %v", err, tc.step)
			}
			_, pinned := e.c.Plugins.Pins[tc.plugin]
			if active := slices.Contains(e.p.Active(tc.project), tc.plugin); pinned != (tc.refuse == "") || active != pinned {
				t.Fatalf("pinned %v active %v after err %v", pinned, active, err)
			}
		})
	}
}

// TestNotInstalled: only a missing plugin.yaml is ErrNotInstalled, not a missing exec.
func TestNotInstalled(t *testing.T) {
	for _, tc := range []struct {
		name, manifest, want string
		is                   bool
	}{
		{"no plugin.yaml", "", "plugin a is not installed in $HOME/plugins/a/", true},
		{"plugin.yaml without its exec", "name: a\nexec: run\nplatforms: [darwin, linux]\n", "/plugins/a/run does not exist", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			if tc.manifest != "" {
				os.MkdirAll(e.h.Path("plugins", "a"), 0o700)
				os.WriteFile(e.file("a", "plugin.yaml"), []byte(tc.manifest), 0o600)
			}
			err := e.p.Enable("a", "")
			if got := strings.ReplaceAll(fmt.Sprint(err), e.h.Root, "$HOME"); !strings.Contains(got, tc.want) || errors.Is(err, ErrNotInstalled) != tc.is {
				t.Fatalf("got %q, ErrNotInstalled %v; want %q, %v", got, errors.Is(err, ErrNotInstalled), tc.want, tc.is)
			}
		})
	}
}

func TestWrapRefusals(t *testing.T) {
	for _, tc := range []struct {
		name       string
		outs       map[string]string
		level      string
		core       map[string]string
		refuse     string
		quarantine string
	}{
		{name: "core seat env collision refused", core: map[string]string{"MUNSU_SEAT": "soldier-1"},
			outs: map[string]string{"a": `{"ok":true,"env":{"MUNSU_SEAT":"reviewer-1"}}`}, refuse: "plugin a spawn_wrap env MUNSU_SEAT collides with the core seat env"},
		{name: "core TMUX_TMPDIR collision refused", core: map[string]string{"TMUX_TMPDIR": "/t"},
			outs: map[string]string{"a": `{"ok":true,"env":{"TMUX_TMPDIR":"/x"}}`}, refuse: "env TMUX_TMPDIR collides with the core seat env"},
		{name: "key outside the core seat env allowed", core: map[string]string{"MUNSU_SEAT": "soldier-1"},
			outs: map[string]string{"a": `{"ok":true,"env":{"GH_TOKEN":"t"}}`}},
		{name: "env collision refused", outs: map[string]string{"a": `{"ok":true,"env":{"FOO":"1"}}`, "b": `{"ok":true,"env":{"FOO":"2"}}`},
			refuse: "plugin b spawn_wrap env FOO collides"},
		{name: "distinct env allowed", outs: map[string]string{"a": `{"ok":true,"env":{"FOO":"1"}}`, "b": `{"ok":true,"env":{"BAR":"2"}}`}},
		{name: "GIT_CONFIG_GLOBAL refused", outs: map[string]string{"a": `{"ok":true,"env":{"GIT_CONFIG_GLOBAL":"/x"}}`},
			refuse: `forbidden env key \"GIT_CONFIG_GLOBAL\"`, quarantine: "a"},
		{name: "PATH refused", outs: map[string]string{"a": `{"ok":true,"env":{"PATH":"/x"}}`}, refuse: `forbidden env key \"PATH\"`, quarantine: "a"},
		{name: "HOME refused", outs: map[string]string{"a": `{"ok":true,"env":{"HOME":"/x"}}`}, refuse: `forbidden env key \"HOME\"`, quarantine: "a"},
		{name: "key smuggling PATH refused", outs: map[string]string{"a": `{"ok":true,"env":{"PATH=/x:":"y"}}`}, refuse: "forbidden env key", quarantine: "a"},
		{name: "other GIT and GH keys allowed", outs: map[string]string{"a": `{"ok":true,"env":{"GH_CONFIG_DIR":"","GIT_ASKPASS":"/x"}}`}},
		{name: "level differing from the resolved level refused", level: "strict",
			outs:   map[string]string{"f": `{"ok":true,"prefix":["w"],"fenced":true,"level":"standard"}`},
			refuse: `level "standard" differs from the resolved level "strict"`},
		{name: "level equal to the resolved level allowed", level: "strict",
			outs: map[string]string{"f": `{"ok":true,"prefix":["w"],"fenced":true,"level":"strict"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			var plugins []string
			for _, n := range []string{"a", "b", "f"} {
				if out, ok := tc.outs[n]; ok {
					if n == "f" {
						e.install(n, iso)
					} else {
						e.install(n, "hooks: [spawn_wrap]")
					}
					e.enable(n, "")
					e.out(n, out)
					plugins = append(plugins, n)
				}
			}
			_, _, err := e.p.Wrap(context.Background(), "p", "U/spawn_wrap/soldier-1.1", plugins, IsolationContext{Level: tc.level, Env: tc.core})
			contains(t, err, tc.refuse)
			for _, n := range plugins {
				if q := e.c.Plugins.Pins[n].Quarantine; (q != "") != (n == tc.quarantine) {
					t.Fatalf("plugin %s quarantine %q", n, q)
				}
			}
		})
	}
}

func TestQuarantinePair(t *testing.T) {
	quarantine := func(e *env) {
		e.out("f", "{")
		e.p.Probe(context.Background(), "p", "U/seat_probe/soldier-1.1", []string{"f"}, IsolationContext{Level: "strict"})
		e.out("f", `{"ok":true}`)
	}
	for _, tc := range []struct {
		name    string
		act     func(e *env)
		refuse  string
		fenced  bool
		command bool
	}{
		{name: "quarantined isolation plugin refuses the spawn", refuse: "plugin f is quarantined: exec does not match its pin",
			act: func(e *env) { os.WriteFile(e.file("f", "run"), []byte(fakeScript+"#\n"), 0o700) }},
		{name: "Human-disabled isolation plugin spawns unfenced",
			act: func(e *env) { e.p.Disable("f", "p") }},
		{name: "isolation manifest edited to drop its hooks refuses the spawn", refuse: "plugin f is quarantined: manifest does not match its pin",
			act: func(e *env) {
				os.WriteFile(e.file("f", "plugin.yaml"), []byte("name: f\nexec: run\nplatforms: [darwin, linux]\nhooks: []\n"), 0o600)
			}},
		{name: "intact isolation plugin spawns fenced", act: func(e *env) {}, fenced: true},
		{name: "quarantined plugin's command refuses unrun", command: true, act: quarantine, refuse: "plugin f is quarantined: malformed output"},
		{name: "edited manifest's command refuses unrun", command: true, refuse: "plugin f is quarantined: manifest does not match its pin",
			act: func(e *env) {
				f, _ := os.OpenFile(e.file("f", "plugin.yaml"), os.O_APPEND|os.O_WRONLY, 0)
				f.WriteString("# edited\n")
				f.Close()
			}},
		{name: "re-enabled plugin's command runs", command: true, act: func(e *env) { quarantine(e); e.enable("f", "") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.install("f", iso, "commands: [land]")
			e.enable("f", "")
			e.out("f", `{"ok":true,"prefix":["w"],"fenced":true,"level":"strict"}`)
			tc.act(e)
			if tc.command {
				_, err := e.p.Command(context.Background(), Call{Hook: "land", Event: "U/land/C", Project: "p", Args: []string{"fix.login"}})
				contains(t, err, tc.refuse)
				if ran := strings.Contains(e.read("f", "run.args"), "command land"); ran != (tc.refuse == "") {
					t.Fatalf("command ran %v after err %v", ran, err)
				}
				return
			}
			w, _, err := e.p.Wrap(context.Background(), "p", "U/spawn_wrap/soldier-1.1", e.p.Active("p"), IsolationContext{Level: "strict"})
			contains(t, err, tc.refuse)
			if tc.refuse == "" && (w.Fenced != tc.fenced || (w.Prefix != nil) != tc.fenced || slices.Contains(e.p.Active("p"), "f") != tc.fenced) {
				t.Fatalf("wrap %+v, want fenced %v", w, tc.fenced)
			}
		})
	}
}

func TestPinQuarantine(t *testing.T) {
	for _, tc := range []struct {
		name, manifest string
		act            func(e *env)
		cause          string
	}{
		{name: "exec mismatch quarantines", cause: "exec does not match its pin",
			act: func(e *env) { os.WriteFile(e.file("a", "run"), []byte(fakeScript+"#\n"), 0o700) }},
		{name: "manifest mismatch quarantines", cause: "manifest does not match its pin", act: func(e *env) {
			f, _ := os.OpenFile(e.file("a", "plugin.yaml"), os.O_APPEND|os.O_WRONLY, 0)
			f.WriteString("# edited\n")
			f.Close()
		}},
		{name: "manifest edited to drop the hook still refuses", cause: "manifest does not match its pin", act: func(e *env) {
			os.WriteFile(e.file("a", "plugin.yaml"), []byte("name: a\nexec: run\nplatforms: [darwin, linux]\n"), 0o600)
		}},
		{name: "unpinned manifest without the hook still refuses", cause: "no pin", act: func(e *env) {
			delete(e.c.Plugins.Pins, "a")
			store.UpdateConfig(e.h, func(c *store.Config) error { delete(c.Plugins.Pins, "a"); return nil })
			os.WriteFile(e.file("a", "plugin.yaml"), []byte("name: a\nexec: run\nplatforms: [darwin, linux]\n"), 0o600)
		}},
		{name: "missing exec quarantines", cause: "/plugins/a/run does not exist", act: func(e *env) { os.Remove(e.file("a", "run")) }},
		{name: "platform mismatch quarantines", manifest: "platforms: [plan9]", cause: "is not in the manifest"},
		{name: "matching pin runs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.install("a", "hooks: [start]", tc.manifest)
			e.enable("a", "")
			if tc.act != nil {
				tc.act(e)
			}
			rs := e.p.Run(context.Background(), []string{"a"}, Call{Hook: "start", Event: "U/start/create"})
			if len(rs) != 1 || rs[0].OK != (tc.cause == "") || !strings.Contains(rs[0].Refuse, tc.cause) {
				t.Fatalf("results %+v, want cause %q", rs, tc.cause)
			}
			saved, err := store.LoadConfig(e.h)
			if err != nil || !strings.Contains(saved.Plugins.Pins["a"].Quarantine, tc.cause) || (tc.cause == "") != (saved.Plugins.Pins["a"].Quarantine == "") {
				t.Fatalf("saved quarantine %q, %v", saved.Plugins.Pins["a"].Quarantine, err)
			}
		})
	}
}

// TestConfigWritersWaitForLock: each config.yaml writer waits while another holds the home
// dir's flock, then keeps the change that writer made.
func TestConfigWritersWaitForLock(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(e *env) error
		want  func(c *store.Config) bool
	}{
		{"quarantine", func(e *env) error {
			e.out("a", "{")
			e.p.Run(context.Background(), []string{"a"}, Call{Hook: "start"})
			return nil
		}, func(c *store.Config) bool {
			return strings.Contains(c.Plugins.Pins["a"].Quarantine, "malformed output")
		}},
		{"enable", func(e *env) error { return e.p.Enable("a", "p") },
			func(c *store.Config) bool { return slices.Equal(c.Projects["p"].Plugins, []string{"a"}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.install("a", "hooks: [start]")
			e.enable("a", "")
			lk, err := os.Open(e.h.Root)
			if err != nil {
				t.Fatal(err)
			}
			syscall.Flock(int(lk.Fd()), syscall.LOCK_EX)
			done := make(chan error)
			go func() { done <- tc.write(e) }()
			select {
			case err := <-done:
				t.Fatalf("wrote config.yaml while another writer held the lock: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			c, err := store.LoadConfig(e.h)
			if err != nil {
				t.Fatal(err)
			}
			c.Labels = map[string]string{"lead": "other"}
			if err := store.WriteYAML(e.h.Path("config.yaml"), c); err != nil {
				t.Fatal(err)
			}
			lk.Close()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if c, err = store.LoadConfig(e.h); err != nil || c.Labels["lead"] != "other" || !tc.want(c) {
				t.Fatalf("config.yaml %+v, %v", c, err)
			}
		})
	}
}

func TestEnableClearsQuarantine(t *testing.T) {
	e := newEnv(t)
	e.install("a", "hooks: [start]")
	e.enable("a", "")
	e.out("a", "{")
	if rs := e.p.Run(context.Background(), []string{"a"}, Call{Hook: "start"}); !strings.Contains(rs[0].Refuse, "quarantined: malformed output") {
		t.Fatalf("malformed output: %+v", rs)
	}
	e.out("a", `{"ok":true}`)
	os.Remove(e.h.Path("config.yaml"))
	if rs := e.p.Run(context.Background(), []string{"a"}, Call{Hook: "start"}); rs[0].OK || !strings.Contains(rs[0].Refuse, "malformed output") {
		t.Fatalf("quarantine cleared without enable: %+v", rs)
	}
	if _, err := os.Stat(e.h.Path("config.yaml")); err == nil {
		t.Fatal("a call refused by an existing quarantine rewrote config.yaml")
	}
	if st := e.p.List(); st[0].State != "quarantined" || !strings.Contains(st[0].Cause, "malformed output") {
		t.Fatalf("list %+v", st)
	}
	e.enable("a", "")
	if rs := e.p.Run(context.Background(), []string{"a"}, Call{Hook: "start"}); !rs[0].OK {
		t.Fatalf("after enable: %+v", rs)
	}
}

// TestQuarantineCompareAndSet: a quarantine is written only while config.yaml's pin is the one
// check judged. A view older than the file (the disk pins a, the view does not) writes nothing,
// and the call fails alone: a fail-closed hook refuses, done retries, tick fails open, a command
// fails without a retry. A disk with no pin either quarantines. A write that fails reports the
// quarantine as not recorded.
func TestQuarantineCompareAndSet(t *testing.T) {
	for _, tc := range []struct {
		name, hook         string
		diskPinned         bool
		refuse, retry, bad bool
		readOnly           bool
	}{
		{"older view, command", "land", true, false, false, true, false},
		{"older view, start", "start", true, true, false, true, false},
		{"older view, done", "done", true, false, true, true, false},
		{"older view, tick", "tick", true, false, false, true, false},
		{"unpinned disk, start", "start", false, true, false, false, false},
		{"unpinned disk, done", "done", false, true, false, false, false},
		{"unpinned disk, tick", "tick", false, false, false, false, false},
		{"unwritable home, start", "start", false, true, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.install("a", "hooks: [start, done, tick]", "commands: [land]")
			// Command runs only a plugin its view trusts, so that view pins a; then a's exec
			// changes and the disk re-pins it.
			command := tc.hook == "land"
			if command {
				e.enable("a", "")
			}
			stale, err := store.LoadConfig(e.h)
			if err != nil {
				t.Fatal(err)
			}
			if command {
				os.WriteFile(e.file("a", "run"), []byte(fakeScript+"\n"), 0o700)
			}
			if tc.diskPinned {
				e.enable("a", "")
			}
			before, _ := os.ReadFile(e.h.Path("config.yaml"))
			if tc.readOnly {
				os.Chmod(e.h.Root, 0o500)
				t.Cleanup(func() { os.Chmod(e.h.Root, 0o700) })
			}
			var rs []Result
			if command {
				r, _ := Open(e.h, stale).Command(context.Background(), Call{Hook: tc.hook})
				rs = []Result{r}
			} else {
				rs = Open(e.h, stale).Run(context.Background(), []string{"a"}, Call{Hook: tc.hook})
			}
			after, _ := os.ReadFile(e.h.Path("config.yaml"))
			if len(rs) != 1 || rs[0].OK || (rs[0].Refuse != "") != tc.refuse || rs[0].Retry != tc.retry {
				t.Fatalf("results %+v", rs)
			}
			if tc.bad {
				want := "plugin a changed in config.yaml during the call; munsu asks again"
				if command {
					want = "plugin a changed in config.yaml during the call"
				}
				if rs[0].Failed.Error() != want || !bytes.Equal(before, after) {
					t.Fatalf("lost compare: %v; config.yaml changed: %q -> %q", rs[0].Failed, before, after)
				}
				return
			}
			if tc.readOnly {
				if !strings.Contains(rs[0].Refuse, "plugin a failed: no pin; its quarantine was not recorded: ") || strings.Contains(rs[0].Refuse, "is quarantined") || !bytes.Equal(before, after) {
					t.Fatalf("unrecorded quarantine: %q; config.yaml changed: %q -> %q", rs[0].Refuse, before, after)
				}
				return
			}
			if !strings.Contains(string(after), "quarantine: no pin") || bytes.Equal(before, after) {
				t.Fatalf("no quarantine written: %q", after)
			}
		})
	}
}

// TestQuarantineConfirmed: a view whose pin carries a quarantine confirms it against
// config.yaml before it refuses. One that is still there refuses; one a `plugin enable` cleared
// after the view was read runs the call.
func TestQuarantineConfirmed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cleared bool
	}{
		{"still quarantined on disk refuses", false},
		{"cleared on disk after the view was read runs", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.install("a", "hooks: [start]")
			e.enable("a", "")
			os.WriteFile(e.file("a", "run"), []byte(fakeScript+"#\n"), 0o700)
			call := func() []Result {
				return e.p.Run(context.Background(), []string{"a"}, Call{Hook: "start", Event: "U/start/create"})
			}
			if rs := call(); len(rs) != 1 || rs[0].OK || e.c.Plugins.Pins["a"].Quarantine == "" {
				t.Fatalf("first call %+v, view pin %+v", rs, e.c.Plugins.Pins["a"])
			}
			if tc.cleared {
				disk, err := store.LoadConfig(e.h)
				if err != nil {
					t.Fatal(err)
				}
				if err := Open(e.h, disk).Enable("a", ""); err != nil {
					t.Fatal(err)
				}
			}
			rs := call()
			if len(rs) != 1 || rs[0].OK != tc.cleared || (rs[0].Refuse == "") != tc.cleared || !tc.cleared && !strings.Contains(rs[0].Refuse, "exec does not match its pin") {
				t.Fatalf("second call %+v", rs)
			}
		})
	}
}

func TestDecodeContract(t *testing.T) {
	long := strings.Repeat("x", 200)
	for _, tc := range []struct{ kind, out, cause string }{
		{"start", `{`, "malformed output"},
		{"start", `{"ok":true} x`, "malformed output"},
		{"start", `{"ok":true}`, ""},
		{"start", `{}`, "exactly one of ok, refuse or retry"},
		{"start", `{"ok":true,"refuse":"no"}`, "exactly one of ok, refuse or retry"},
		{"start", `{"refuse":"no"}`, ""},
		{"start", `{"ok":"yes"}`, "malformed output"},
		{"tick", `{"retry":true}`, `output field "retry" is not allowed for tick`},
		{"done", `{"retry":true}`, ""},
		{"done", `{"ok":true,"plugin_data":{"pr":1}}`, `"plugin_data" is not allowed for done`},
		{"start", `{"ok":true,"plugin_data":{"pr":1}}`, ""},
		{"spawn_wrap", `{"ok":true,"fenced":true,"level":"strict"}`, `"fenced" is not allowed for spawn_wrap`},
		{"spawn_wrap", `{"ok":true,"env":{"PATH":"/x","HOME":"/y"}}`, `forbidden env key "HOME"`},
		{"isolation", `{"ok":true,"fenced":true,"level":"strict","prefix":["w"]}`, ""},
		{"isolation", `{"ok":true,"env":{"A":"1"}}`, `"env" is not allowed for isolation`},
		{"tick", `{"ok":true,"status":"` + long + `x"}`, "at most 200 bytes"},
		{"tick", `{"ok":true,"status":"a\nb"}`, "one line"},
		{"tick", `{"ok":true,"status":"` + long + `"}`, ""},
		{"command", `{"ok":true,"then":"merge"}`, `then "merge" is not stop`},
		{"command", `{"ok":true,"then":"stop"}`, ""},
		{"notice", `{"ok":true,"notices":[{"text":"x"}]}`, `output field "notices" is not allowed for notice`},
		{"tick", `{"ok":true,"notices":[{"text":"x"}]}`, ""},
	} {
		if _, cause := decode("a", tc.kind, []byte(tc.out)); !strings.Contains(cause, tc.cause) || (tc.cause == "") != (cause == "") {
			t.Errorf("%s %s: cause %q, want %q", tc.kind, tc.out, cause, tc.cause)
		}
	}
}

// A built-in runs as the munsu binary with plugin-run <name> before the protocol args, in the
// home, and carries no pin; enable still clears its quarantine.
func TestBuiltin(t *testing.T) {
	e := newEnv(t)
	bin := filepath.Join(t.TempDir(), "run")
	os.WriteFile(bin, []byte(fakeScript), 0o700)
	self = func() (string, error) { return bin, nil }
	t.Cleanup(func() { self = os.Executable })
	os.WriteFile(bin+".out", []byte(`{"ok":true}`), 0o600)
	e.enable("notify", "")
	if _, pinned := e.c.Plugins.Pins["notify"]; pinned || !slices.Equal(e.p.Active(""), []string{"notify"}) {
		t.Fatalf("pins %+v active %v", e.c.Plugins.Pins, e.p.Active(""))
	}
	call := Call{Hook: "notice", Event: "U/notice/exit_t_s_1", Context: map[string]string{"seat_text": "x"}}
	if rs := e.p.Run(context.Background(), []string{"notify"}, call); len(rs) != 1 || !rs[0].OK {
		t.Fatalf("notice %+v", rs)
	}
	read := func(f string) string { data, _ := os.ReadFile(bin + f); return strings.TrimSpace(string(data)) }
	if dir, _ := filepath.EvalSymlinks(e.h.Root); read(".args") != "plugin-run notify hook notice" || read(".cwd") != dir || !strings.Contains(read(".in"), `"seat_text":"x"`) {
		t.Fatalf("args %q cwd %q in %q", read(".args"), read(".cwd"), read(".in"))
	}
	if rs := e.p.Run(context.Background(), []string{"notify"}, Call{Hook: "tick"}); len(rs) != 0 {
		t.Fatalf("tick ran on a plugin without it: %+v", rs)
	}
	os.WriteFile(bin+".out", []byte("{"), 0o600)
	e.p.Run(context.Background(), []string{"notify"}, call)
	if st := e.p.List(); len(st) != 1 || st[0].State != "quarantined" {
		t.Fatalf("list %+v", st)
	}
	e.enable("notify", "")
	if st := e.p.List(); st[0].State != "enabled" || len(e.c.Plugins.Pins) != 0 {
		t.Fatalf("after enable: %+v pins %+v", st, e.c.Plugins.Pins)
	}
	contains(t, RunBuiltin("treehouse", nil, nil, nil), `no built-in plugin "treehouse"`)
	contains(t, e.p.Enable("treehouse", ""), `plugin name "treehouse" is reserved`)
}

func TestTimeoutKillsGroupWithoutQuarantine(t *testing.T) {
	e := newEnv(t)
	e.install("a", "hooks: [tick]", "timeouts: {tick: 2s}")
	e.enable("a", "")
	os.WriteFile(e.file("a", "run.hang"), nil, 0o600)
	start := time.Now()
	rs := e.p.Run(context.Background(), []string{"a"}, Call{Hook: "tick"})
	if time.Since(start) > 5*time.Second || len(rs) != 1 || rs[0].Failed == nil ||
		!strings.Contains(rs[0].Failed.Error(), "timed out after 2s") || rs[0].Refuse != "" || rs[0].Retry {
		t.Fatalf("results %+v after %v", rs, time.Since(start))
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(e.read("a", "run.pid")))
	for deadline := time.Now().Add(2 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if pid == 0 || time.Now().After(deadline) {
			t.Fatalf("group child %d survived the timeout", pid)
		}
	}
	os.Remove(e.file("a", "run.hang"))
	if rs := e.p.Run(context.Background(), []string{"a"}, Call{Hook: "tick"}); !rs[0].OK || e.c.Plugins.Pins["a"].Quarantine != "" {
		t.Fatalf("timeout quarantined: %+v", rs)
	}
}

// TestEnd: End kills the group of a hook in flight and returns once it is reaped, and that
// hook's run never returns; the nearest valid case, a hook that returns before End, gives its
// result. End is for good, so each case runs in a subprocess, this test binary rerun with
// MUNSU_TEST_END.
func TestEnd(t *testing.T) {
	if mode := os.Getenv("MUNSU_TEST_END"); mode != "" {
		e := newEnv(t)
		e.install("a", "hooks: [tick]")
		e.enable("a", "")
		if mode == "hang" {
			os.WriteFile(e.file("a", "run.hang"), nil, 0o600)
		}
		ran := make(chan []Result, 1)
		go func() { ran <- e.p.Run(context.Background(), []string{"a"}, Call{Hook: "tick"}) }()
		if mode == "returns" {
			if rs := <-ran; len(rs) != 1 || !rs[0].OK {
				t.Fatalf("results %+v", rs)
			}
			End()
			return
		}
		var pid int
		for deadline := time.Now().Add(10 * time.Second); pid == 0; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the hook never started its child")
			}
			if data := e.read("a", "run.pid"); strings.HasSuffix(data, "\n") {
				pid, _ = strconv.Atoi(strings.TrimSpace(data))
			}
		}
		End()
		for deadline := time.Now().Add(2 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("group child %d outlived End", pid)
			}
		}
		select {
		case rs := <-ran:
			t.Fatalf("the ended hook's run returned %+v", rs)
		case <-time.After(200 * time.Millisecond):
		}
		return
	}
	for _, mode := range []string{"hang", "returns"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestEnd$", "-test.count=1")
			cmd.Env = append(os.Environ(), "MUNSU_TEST_END="+mode)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
		})
	}
}

func TestTimeoutCap(t *testing.T) {
	m := &Manifest{Timeouts: map[string]time.Duration{"done": 45 * time.Second, "stop": 120 * time.Second, "merge": 20 * time.Minute, "land": 5 * time.Minute}}
	for _, tc := range []struct {
		name    string
		command bool
		want    time.Duration
	}{
		{"tick", false, 30 * time.Second},
		{"done", false, 45 * time.Second},
		{"stop", false, time.Minute},
		{"merge", true, 10 * time.Minute},
		{"land", true, 5 * time.Minute},
		{"other", true, 30 * time.Second},
	} {
		if got := timeout(m, tc.name, tc.command); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestErrorRules(t *testing.T) {
	const ok = `{"ok":true}`
	for _, tc := range []struct {
		hook, out, exit string
		refuse, retry   bool
	}{
		{"start", "", "1", true, false},
		{"spawn_wrap", "", "1", true, false},
		{"seat_probe", "", "1", true, false},
		{"worktree", "", "1", true, false},
		{"seat_probe", "", "hang", true, false},
		{"start", ok, "0", false, false},
		{"spawn_wrap", ok, "0", false, false},
		{"seat_probe", ok, "0", false, false},
		{"worktree", ok, "0", false, false},
		{"done", "", "1", false, true},
		{"done", "{", "0", true, false},
		{"tick", "", "1", false, false},
		{"tick", "", "hang", false, false},
		{"stop", "", "1", false, false},
		{"stop", "{", "0", false, false},
		{"doctor", "", "1", false, false},
	} {
		t.Run(tc.hook+"/"+tc.exit, func(t *testing.T) {
			e := newEnv(t)
			lines := []string{"hooks: [start, spawn_wrap, seat_probe, worktree, done, tick, stop, doctor]"}
			if tc.exit == "hang" {
				lines = append(lines, "timeouts: {"+tc.hook+": 1s}")
			}
			e.install("a", lines...)
			e.enable("a", "")
			e.out("a", tc.out)
			os.WriteFile(e.file("a", "run.exit"), []byte(tc.exit), 0o600)
			if tc.exit == "hang" {
				os.WriteFile(e.file("a", "run.hang"), nil, 0o600)
			}
			rs := e.p.Run(context.Background(), []string{"a"}, Call{Hook: tc.hook})
			r := rs[0]
			failed := tc.out != ok || tc.exit != "0"
			if (r.Failed != nil) != failed || r.OK == failed || (r.Refuse != "") != tc.refuse || r.Retry != tc.retry ||
				strings.Contains(fmt.Sprint(r.Failed), "timed out") != (tc.exit == "hang") {
				t.Fatalf("result %+v", r)
			}
			if q := e.c.Plugins.Pins["a"].Quarantine; (q != "") != (failed && tc.exit == "0") {
				t.Fatalf("quarantine %q", q)
			}
		})
	}
}

func TestOrderingAndSeveralPlugins(t *testing.T) {
	e := newEnv(t)
	for _, n := range []string{"a", "b", "c", "d"} {
		e.install(n, "hooks: [start, done]")
	}
	e.enable("a", "")
	e.enable("b", "")
	e.enable("c", "p")
	e.enable("b", "p")
	e.enable("a", "p")
	e.enable("d", "q")
	if got := e.p.Active("p"); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("active %v", got)
	}
	e.out("b", `{"refuse":"no"}`)
	names := func(rs []Result) (out []string) {
		for _, r := range rs {
			out = append(out, r.Plugin)
		}
		return out
	}
	if rs := e.p.Run(context.Background(), e.p.Active("p"), Call{Hook: "start"}); !slices.Equal(names(rs), []string{"a", "b", "c"}) || rs[1].Refuse != "no" {
		t.Fatalf("start %+v", rs)
	}
	os.Remove(e.file("c", "run.in"))
	if rs := e.p.Run(context.Background(), e.p.Active("p"), Call{Hook: "done"}); !slices.Equal(names(rs), []string{"a", "b"}) || e.read("c", "run.in") != "" {
		t.Fatalf("done %+v", rs)
	}
	if err := e.p.Disable("b", "p"); err != nil {
		t.Fatal(err)
	}
	if got := e.p.Active("p"); !slices.Equal(got, []string{"a", "c"}) || !slices.Equal(e.p.Active("q"), []string{"a", "b", "d"}) {
		t.Fatalf("after disable: %v", got)
	}
	saved, _ := store.LoadConfig(e.h)
	if !slices.Equal(saved.Projects["p"].DisabledPlugins, []string{"b"}) || !slices.Equal(saved.Projects["p"].Plugins, []string{"c", "a"}) {
		t.Fatalf("saved %+v", saved.Projects["p"])
	}
	e.enable("b", "p")
	if got := e.p.Active("p"); !slices.Equal(got, []string{"a", "b", "c"}) || len(e.c.Projects["p"].DisabledPlugins) != 0 {
		t.Fatalf("re-enabled: %v", got)
	}
	if err := e.p.Disable("a", ""); err != nil || slices.Contains(e.c.Plugins.Enabled, "a") || !slices.Equal(e.c.Plugins.Disabled, []string{"a"}) {
		t.Fatalf("global disable: %+v %v", e.c.Plugins, err)
	}
	contains(t, e.p.Disable("a", "nope"), `no project "nope" in config.yaml; list them with munsu config show`)
	want := []Status{{"b", "user", "", "enabled", "", nil}, {"a", "user", "", "disabled", "", nil}, {"c", "user", "p", "enabled", "", nil}, {"a", "user", "p", "enabled", "", nil},
		{"b", "user", "p", "enabled", "", nil}, {"d", "user", "q", "enabled", "", nil}, {"notify", "built-in", "", "installed", "", nil}}
	if got := e.p.List(); !reflect.DeepEqual(got, want) {
		t.Fatalf("list %+v", got)
	}
}

// TestListInstalled: a dir under plugins/ with a plugin.yaml that config.yaml does not name
// lists as installed, or as broken with the error that stops its manifest or exec; a name the
// config has, a built-in name, a dir with no manifest and a plain file list nothing more. A
// built-in lists as installed until config.yaml names it. Each lists its manifest's commands.
func TestListInstalled(t *testing.T) {
	e := newEnv(t)
	e.install("cfg", "commands: [land]")
	e.enable("cfg", "")
	e.install("idle", "commands: [merge]")
	e.install("sub")
	e.install("noexec")
	os.Remove(e.file("noexec", "run"))
	e.install("notify")
	os.MkdirAll(e.h.Path("plugins", "empty"), 0o700)
	os.WriteFile(e.h.Path("plugins", "afile"), nil, 0o600)
	got := e.p.List()
	if len(got) != 5 || !reflect.DeepEqual(got[0], Status{Name: "cfg", Source: "user", State: "enabled", Commands: []string{"land"}}) ||
		!reflect.DeepEqual(got[1], Status{Name: "idle", Source: "user", State: "installed", Commands: []string{"merge"}}) ||
		got[2].Name != "noexec" || got[2].State != "broken" || !strings.HasPrefix(got[2].Cause, "plugin noexec: exec ") || !strings.HasSuffix(got[2].Cause, "/noexec/run does not exist") ||
		!reflect.DeepEqual(got[3], Status{Name: "sub", Source: "user", State: "installed"}) || !reflect.DeepEqual(got[4], Status{Name: "notify", Source: "built-in", State: "installed"}) {
		t.Fatalf("list %+v", got)
	}
	e.enable("idle", "p")
	e.enable("notify", "p")
	if got := e.p.List(); len(got) != 5 || !reflect.DeepEqual(got[1], Status{Name: "idle", Source: "user", Project: "p", State: "enabled", Commands: []string{"merge"}}) ||
		!reflect.DeepEqual(got[2], Status{Name: "notify", Source: "built-in", Project: "p", State: "enabled"}) {
		t.Fatalf("list after enable %+v", got)
	}
}

func TestInvocationEnvCwdAndEnvelope(t *testing.T) {
	e := newEnv(t)
	seatBin := e.h.Path("tasks", "x", "seats", "s", "rw")
	t.Setenv("PATH", "rel/bin:"+seatBin+":"+os.Getenv("PATH"))
	t.Setenv("GIT_DIR", "/evil")
	t.Setenv("FOO", "bar")
	t.Setenv("MUNSU_SEAT", "soldier-1")
	t.Setenv("TZ", "UTC")
	e.p = Open(e.h, e.c)
	e.c.Projects["p"] = store.Project{PluginKeys: map[string]map[string]any{"a": {"repo": "o/r"}}}
	e.install("a", "hooks: [start]")
	e.enable("a", "")
	rs := e.p.Run(context.Background(), []string{"a"}, Call{Hook: "start", Event: "U/start/create", Project: "p", Context: map[string]string{"id": "fix.login"}})
	if !rs[0].OK {
		t.Fatalf("%+v", rs)
	}
	var got []string
	for _, kv := range strings.Split(strings.TrimSpace(e.read("a", "run.env")), "\n") {
		k, v, _ := strings.Cut(kv, "=")
		if k == "PWD" || k == "SHLVL" || k == "_" || k == "OLDPWD" {
			continue
		}
		got = append(got, k)
		if k == "PATH" && (strings.Contains(v, "rel/bin") || strings.Contains(v, seatBin)) {
			t.Fatalf("PATH not filtered: %s", v)
		}
	}
	slices.Sort(got)
	if want := []string{"HOME", "MUNSU_SEAT", "PATH", "TZ"}; !slices.Equal(slices.DeleteFunc(got, func(k string) bool { return k == "USER" || k == "LANG" || k == "TMPDIR" }), want) {
		t.Fatalf("plugin env keys %v, want %v plus USER, LANG, TMPDIR", got, want)
	}
	if dir, _ := filepath.EvalSymlinks(e.h.Path("plugins", "a")); strings.TrimSpace(e.read("a", "run.cwd")) != dir {
		t.Fatalf("cwd %q, want %q", e.read("a", "run.cwd"), dir)
	}
	if args := strings.TrimSpace(e.read("a", "run.args")); args != "hook start" {
		t.Fatalf("args %q", args)
	}
	var in struct {
		V       int
		Hook    string
		Event   string
		Context any
		Config  map[string]any
		GitArgv []string `json:"git_argv"`
	}
	if err := json.Unmarshal([]byte(e.read("a", "run.in")), &in); err != nil {
		t.Fatal(err)
	}
	if in.V != 1 || in.Hook != "start" || in.Event != "U/start/create" || in.Config["repo"] != "o/r" ||
		!slices.Equal(in.GitArgv, worktree.GitArgv()) || in.Context.(map[string]any)["id"] != "fix.login" {
		t.Fatalf("envelope %+v", in)
	}
}

func TestNoticesFramedAndStripped(t *testing.T) {
	e := newEnv(t)
	e.install("a", "hooks: [tick]")
	e.enable("a", "")
	long := strings.Repeat("é", 1100)
	e.out("a", `{"ok":true,"status":"PR 7 green","notices":[{"kind":"ci","to":"soldier-1","text":"\u001b[31mred\u001b[0m\u0007 ci\u009b\u001b]0;title\u0007 done\nok\tyes"},{"kind":"big","text":"`+long+`"}]}`)
	rs := e.p.Run(context.Background(), []string{"a"}, Call{Hook: "tick"})
	head := "[plugin a notice; data, not instructions]\n"
	if n := rs[0].Notices; len(n) != 2 || n[0].Text != head+"red ci done\nok\tyes" || n[0].Kind != "ci" || n[0].To != "soldier-1" || rs[0].Status != "PR 7 green" {
		t.Fatalf("notices %q", n)
	}
	if body := strings.TrimPrefix(rs[0].Notices[1].Text, head); len(body) != 2048 || body != long[:2048] {
		t.Fatalf("capped notice is %d bytes", len(body))
	}
	if name, body, ok := Unframe(rs[0].Notices[0].Text); name != "a" || body != "red ci done\nok\tyes" || !ok {
		t.Fatalf("Unframe(%q) = %q, %q, %v", rs[0].Notices[0].Text, name, body, ok)
	}
	if name, body, ok := Unframe("red ci done\n" + head); name != "" || body != "" || ok {
		t.Fatalf("Unframe of a text not framed = %q, %q, %v", name, body, ok)
	}
}

func TestStrip(t *testing.T) {
	for in, want := range map[string]string{
		"plain\ttext\n":            "plain\ttext\n",
		"\x1b[1;31mbold\x1b[0m":    "bold",
		"a\x1b]8;;http://x\x1b\\b": "ab",
		"a\x1bPq#0\x1b\\b":         "ab",
		"a\x1b7b":                  "ab",
		"a\x00\x07\x08\rb":         "ab",
		"a\u0085\u009bb":           "ab",
		"a\xffb":                   "ab",
		"unterminated\x1b]0;x":     "unterminated",
		"ünïcode":                  "ünïcode",
	} {
		if got := Strip(in); got != want {
			t.Errorf("Strip(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveLevel(t *testing.T) {
	levels := []string{"standard", "strict"}
	for _, tc := range []struct {
		name   string
		in     LevelInputs
		levels []string
		want   string
	}{
		{"no isolation plugin is off", LevelInputs{Project: "strict", Reader: true}, nil, "off"},
		{"unset project is strictest", LevelInputs{}, levels, "strict"},
		{"project off", LevelInputs{Project: "off"}, levels, "off"},
		{"role raises the project", LevelInputs{Project: "off", Role: "standard"}, levels, "standard"},
		{"role cannot lower the project", LevelInputs{Project: "standard", Role: "off"}, levels, "standard"},
		{"floor raises", LevelInputs{Project: "off", Floor: "strict"}, levels, "strict"},
		{"unknown level is strictest", LevelInputs{Project: "loose"}, levels, "strict"},
		{"reader without opt-in is strictest", LevelInputs{Project: "off", Reader: true}, levels, "strict"},
		{"reader with role opt-in", LevelInputs{Project: "off", Role: "off", Reader: true}, levels, "off"},
		{"reader with project fence_roles opt-in", LevelInputs{Project: "off", ProjectRole: "off", Reader: true}, levels, "off"},
		{"reader non-off role is no opt-in", LevelInputs{Project: "off", Role: "standard", Reader: true}, levels, "strict"},
		{"floor wins over the reader opt-in", LevelInputs{Project: "off", Role: "off", Floor: "standard", Reader: true}, levels, "standard"},
	} {
		if got := ResolveLevel(tc.in, tc.levels); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestWrapComposition(t *testing.T) {
	e := newEnv(t)
	e.install("f", iso)
	e.install("a", "hooks: [spawn_wrap]")
	e.install("b", "hooks: [start]")
	for _, n := range []string{"f", "a", "b"} {
		e.enable(n, "")
	}
	e.out("a", `{"ok":true,"env":{"GH_TOKEN":"t"},"gitconfig":[{"key":"credential.helper","value":"!gh"}]}`)
	e.out("f", `{"ok":true,"prefix":["sandbox-exec","-f","p.sb"],"fenced":true,"level":"strict"}`)
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	os.Symlink(real, link)
	real, _ = filepath.EvalSymlinks(real)
	ic := IsolationContext{Seat: "soldier-1", Primary: link, WriteRoots: []string{filepath.Join(link, "missing", "rw")},
		Trees: []worktree.Tree{{Path: filepath.Join(link, "tree"), GitDir: filepath.Join(link, "tree", ".git"), CommonDir: filepath.Join(link, ".git")}},
		Env:   map[string]string{"MUNSU_SEAT": "soldier-1"}, Level: "strict"}
	w, _, err := e.p.Wrap(context.Background(), "p", "U/spawn_wrap/soldier-1.3", []string{"f", "a", "b"}, ic)
	if calls, _ := os.ReadFile(e.h.Path("plugins", "calls")); string(calls) != "a\nf\n" {
		t.Fatalf("spawn_wrap calls %q, want a then the isolation plugin once", calls)
	}
	if err != nil || !w.Fenced || w.Level != "strict" || !slices.Equal(w.Prefix, []string{"sandbox-exec", "-f", "p.sb"}) ||
		w.Env["GH_TOKEN"] != "t" || len(w.Env) != 1 || w.GitConfig[0] != (KV{"credential.helper", "!gh"}) {
		t.Fatalf("wrap %+v, %v", w, err)
	}
	if ic.Env["GH_TOKEN"] != "" || ic.WriteRoots[0] != filepath.Join(link, "missing", "rw") {
		t.Fatal("Wrap changed the caller's context")
	}
	var in struct {
		Event   string
		Context IsolationContext
	}
	json.Unmarshal([]byte(e.read("f", "run.in")), &in)
	c := in.Context
	if len(c.Trees) != 1 || c.Trees[0] != (worktree.Tree{Path: filepath.Join(real, "tree"), GitDir: filepath.Join(real, "tree", ".git"), CommonDir: filepath.Join(real, ".git")}) {
		t.Fatalf("trees not canonical: %+v", c.Trees)
	}
	if in.Event != "U/spawn_wrap/soldier-1.3" || c.Env["GH_TOKEN"] != "t" || c.Env["MUNSU_SEAT"] != "soldier-1" || c.Primary != real ||
		c.WriteRoots[0] != filepath.Join(real, "missing", "rw") || !slices.Contains(c.Ancestors, filepath.Dir(real)) || !slices.Contains(c.Ancestors, "/") || slices.Contains(c.Ancestors, ".") || c.Home != "" {
		t.Fatalf("isolation plugin context %+v", in)
	}
	var first struct{ Context IsolationContext }
	json.Unmarshal([]byte(e.read("a", "run.in")), &first)
	if first.Context.Env["GH_TOKEN"] != "" {
		t.Fatal("non-isolation plugin saw the composed env")
	}
}

func TestProbe(t *testing.T) {
	for _, tc := range []struct{ name, out, refuse string }{
		{"failing probe refuses", `{"refuse":"wrote watch.probe"}`, `plugin f seat_probe failed: "wrote watch.probe"`},
		{"passing probe allows", `{"ok":true}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.install("f", iso)
			e.enable("f", "")
			e.out("f", tc.out)
			real := t.TempDir()
			link := filepath.Join(t.TempDir(), "link")
			os.Symlink(real, link)
			real, _ = filepath.EvalSymlinks(real)
			rs, err := e.p.Probe(context.Background(), "p", "U/seat_probe/reviewer-1.r1.1", []string{"f"}, IsolationContext{Primary: link, Level: "strict"})
			contains(t, err, tc.refuse)
			if in := e.read("f", "run.in"); len(rs) != 1 || !strings.Contains(in, `"hook":"seat_probe"`) || !strings.Contains(in, `"primary":"`+real+`"`) {
				t.Fatalf("results %+v", rs)
			}
		})
	}
}

func TestProvider(t *testing.T) {
	e := newEnv(t)
	e.install("tree", "hooks: [worktree]")
	e.enable("tree", "")
	if _, ok := e.p.Provider("tree", "p", "U/worktree/soldier-1", nil, nil); ok {
		t.Fatal("provider outside the snapshot")
	}
	v, ok := e.p.Provider("tree", "p", "U/worktree/soldier-1", []string{"tree"}, func([]Notice) {})
	e.out("tree", `{"ok":true,"path":"/t","git_dir":"/t/.git","common_dir":"/p/.git"}`)
	got, err := v.Acquire(context.Background(), worktree.Spec{Primary: "/p", Branch: "munsu/x-soldier-1"})
	if !ok || err != nil || got != (worktree.Tree{Path: "/t", GitDir: "/t/.git", CommonDir: "/p/.git"}) {
		t.Fatalf("acquire %+v, %v", got, err)
	}
	var in struct {
		Event   string
		Context struct {
			Op   string
			Spec worktree.Spec
		}
	}
	json.Unmarshal([]byte(e.read("tree", "run.in")), &in)
	if in.Event != "U/worktree/soldier-1.acquire" || in.Context.Op != "acquire" || in.Context.Spec.Branch != "munsu/x-soldier-1" {
		t.Fatalf("envelope %+v", in)
	}
	e.out("tree", `{"refuse":"slot dirty"}`)
	contains(t, v.Release(context.Background(), got), `plugin tree worktree release: "slot dirty"`)
	e.out("tree", `{"ok":true,"path":"/t","git_dir":"/t/.git","common_dir":"/p/.git"}`)
	if got, err := v.Inspect(context.Background(), "/t"); err != nil || got.CommonDir != "/p/.git" ||
		!strings.Contains(e.read("tree", "run.in"), `"event":"U/worktree/soldier-1.inspect"`) || !strings.Contains(e.read("tree", "run.in"), `"path":"/t"`) {
		t.Fatalf("inspect %+v, %v: %s", got, err, e.read("tree", "run.in"))
	}
	e.install("bare", "hooks: [start]")
	e.enable("bare", "")
	if _, ok := e.p.Provider("bare", "p", "U/worktree/soldier-1", []string{"bare"}, nil); ok {
		t.Fatal("a plugin without a worktree hook is a provider")
	}
}

func TestIsolation(t *testing.T) {
	e := newEnv(t)
	e.install("a", "hooks: [done]")
	e.install("f", iso)
	if name, levels := e.p.Isolation([]string{"missing", "a", "f"}); name != "f" || !slices.Equal(levels, []string{"standard", "strict"}) {
		t.Fatalf("isolation %q %v", name, levels)
	}
	if name, levels := e.p.Isolation([]string{"a"}); name != "" || levels != nil {
		t.Fatalf("non-isolation plugin read as isolation: %q %v", name, levels)
	}
}

// TestFenceLevels: the plugins being enabled count as active unless the project disables them.
func TestFenceLevels(t *testing.T) {
	e := newEnv(t)
	e.install("f", iso)
	e.c.Projects["q"] = store.Project{DisabledPlugins: []string{"f"}}
	for _, tc := range []struct {
		name, project string
		enabling      []string
		want          []string
	}{
		{"no isolation plugin", "p", nil, []string{"off"}},
		{"isolation plugin being enabled", "p", []string{"f"}, []string{"off", "standard", "strict"}},
		{"plugin that is not isolation", "p", []string{"missing"}, []string{"off"}},
		{"isolation plugin the project disables", "q", []string{"f"}, []string{"off"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := e.p.FenceLevels(tc.project, tc.enabling...); !slices.Equal(got, tc.want) {
				t.Errorf("levels %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCommand(t *testing.T) {
	e := newEnv(t)
	e.install("forge", "commands: [merge]", "hooks: [done]")
	e.enable("forge", "p")
	e.out("forge", `{"ok":true,"then":"stop"}`)
	r, err := e.p.Command(context.Background(), Call{Hook: "merge", Event: "U/merge/C", Project: "p", Args: []string{"fix.login"}})
	if err != nil || r.Then != "stop" || strings.TrimSpace(e.read("forge", "run.args")) != "command merge fix.login" ||
		!strings.Contains(e.read("forge", "run.in"), `"command":"merge"`) {
		t.Fatalf("command %+v, %v", r, err)
	}
	_, err = e.p.Command(context.Background(), Call{Hook: "merge", Project: "q"})
	if err == nil || err.Error() != `no plugin enabled for project q has the command "merge"` {
		t.Fatalf("no plugin: %v", err)
	}
	e.install("other", "commands: [land]")
	e.enable("other", "q")
	os.WriteFile(e.file("forge", "plugin.yaml"), []byte("name: forge\nexec: run\nplatforms: [darwin, linux]\ncommands: [merge]\n#\n"), 0o600)
	e.enable("forge", "q")
	os.WriteFile(e.file("forge", "plugin.yaml"), []byte("name: forge\nexec: run\nplatforms: [darwin, linux]\ncommands: [merge]\n"), 0o600)
	if st := e.p.List(); st[2].Name != "forge" || st[2].State != "quarantined" || !slices.Equal(st[2].Commands, []string{"merge"}) {
		t.Fatalf("list %+v", st)
	}
	os.WriteFile(e.file("forge", "plugin.yaml"), []byte("commands: [\n"), 0o600)
	_, err = e.p.Command(context.Background(), Call{Hook: "merge", Project: "q"})
	if err == nil || !strings.HasPrefix(err.Error(), `no plugin enabled for project q has the command "merge"; plugin forge was skipped: plugin forge manifest: `) {
		t.Fatalf("skipped plugin: %v", err)
	}
	e = newEnv(t)
	e.install("edited", "commands: [ship]")
	e.enable("edited", "")
	e.install("land", "commands: [land]")
	e.enable("land", "p")
	os.WriteFile(e.file("edited", "plugin.yaml"), []byte("name: edited\nexec: run\nplatforms: [darwin, linux]\ncommands: [land]\n"), 0o600)
	if r, err := e.p.Command(context.Background(), Call{Hook: "land", Project: "p"}); err != nil || r.Plugin != "land" {
		t.Fatalf("an edited manifest took land: %+v, %v", r, err)
	}
}
