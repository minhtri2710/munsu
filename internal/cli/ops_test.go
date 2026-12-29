package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/schedule"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

func TestDoctorStuckState(t *testing.T) {
	for _, tc := range []struct {
		name, cmd, kind, next string
		setup                 func(t *testing.T, r *rig)
		gone                  bool // the home does not exist, and doctor does not make it
		skipped               int  // ls names this many unloadable task records
	}{
		{name: "a watcher runs", cmd: "doctor"},
		{name: "no watcher", cmd: "doctor", kind: "no_watcher", next: unregistered, setup: func(t *testing.T, r *rig) {
			os.Remove(r.h.WatchBeat())
		}},
		{name: "no watcher, the service unresolved", cmd: "doctor", kind: "no_watcher", next: unregistered, setup: unresolvedService},
		{name: "a stale watcher of a registered service", cmd: "doctor", kind: "no_watcher", next: "munsu service restart", setup: registeredStale},
		{name: "no home", cmd: "doctor", gone: true, setup: func(t *testing.T, r *rig) {
			os.RemoveAll(r.h.Root)
		}},
		{name: "a stray file", cmd: "doctor", kind: "stray_entry", setup: func(t *testing.T, r *rig) {
			write(t, r.h.Tasks("notes.txt"), []byte("x"))
		}},
		{name: "a stray dir", cmd: "doctor", kind: "stray_entry", setup: func(t *testing.T, r *rig) {
			os.MkdirAll(r.h.Tasks("half"), 0o700)
		}},
		{name: "an empty task.yaml", cmd: "doctor", kind: "stray_entry", next: "fix or restore TASKS/crash/task.yaml; only if its seats no longer run, move TASKS/crash out of TASKS", setup: func(t *testing.T, r *rig) {
			write(t, r.h.Tasks("crash", "task.yaml"), []byte{})
		}},
		{name: "a truncated task.yaml", cmd: "doctor", kind: "stray_entry", next: "fix or restore TASKS/crash/layout.yaml; only if its seats no longer run, move TASKS/crash out of TASKS", setup: func(t *testing.T, r *rig) {
			write(t, r.h.Tasks("crash", "task.yaml"), []byte("id: crash\nuuid: d43b5f99-dd"))
		}},
		{name: "a task.yaml that is a link", cmd: "doctor", kind: "stray_entry", next: "fix what keeps munsu from reading TASKS/crash, then run the command again", setup: func(t *testing.T, r *rig) {
			write(t, filepath.Join(r.h.Root, "real.yaml"), []byte("id: crash\n"))
			os.MkdirAll(r.h.Tasks("crash"), 0o700)
			os.Symlink(filepath.Join(r.h.Root, "real.yaml"), r.h.Tasks("crash", "task.yaml"))
		}},
		{name: "a queued start that failed", cmd: "doctor", kind: "stuck_queue", next: "fix it, then run munsu start next, or drop it with munsu queue cancel next", setup: queueOf("failure: no tree")},
		{name: "a queued start behind a task that is gone", cmd: "doctor", kind: "stuck_queue", next: "drop it with munsu queue cancel next, then start it again", setup: queueOf("after: [{id: gone, uuid: u}]")},
		{name: "a workflow step that failed to start", cmd: "doctor", kind: "stuck_queue", next: "fix it, then run munsu formula retry run1 build", setup: queueOf("workflow: run1/build\n  failure: no tree")},
		{name: "a queued start that waits its turn", cmd: "doctor", setup: queueOf("after: [{id: fix.login, uuid: UUID}]")},
		{name: "a formula run whose lead reads no ring", cmd: "doctor", kind: "unread_run", next: "read its mail with munsu inbox --peek", setup: func(t *testing.T, r *rig) {
			id := task.NewUUID()
			noErr(t, os.MkdirAll(r.h.FormulaRuns(id), 0o700))
			noErr(t, task.TellRun(task.Env{Home: r.h, Config: &config.Config{}}, id, "app", "", 1, "x"))
			write(t, r.h.FormulaRuns(id, "rung"), []byte("5\n"))
		}},
		{name: "a schedule whose last fire failed", cmd: "doctor", kind: "stuck_schedule", next: "fix it, then run munsu schedule run daily", setup: scheduleOf("last_error: no harness")},
		{name: "a paused schedule whose last fire failed", cmd: "doctor", setup: func(t *testing.T, r *rig) {
			scheduleOf("last_error: no harness")(t, r)
			noErr(t, schedule.Pause(r.h, "daily", nil))
		}},
		{name: "a paused schedule that does not load", cmd: "doctor", kind: "stuck_schedule", next: "fix it, or remove it with munsu schedule rm daily", setup: func(t *testing.T, r *rig) {
			write(t, r.h.Schedules("daily.yaml"), []byte("name: daily\ncron: bad\nproject: app\nbrief: review\npaused: true\n"))
		}},
		{name: "a schedule that skipped a fire", cmd: "doctor", setup: scheduleOf("last_error: still live\nskipped: true")},
		{name: "a schedule that fired", cmd: "doctor", setup: scheduleOf("last_task: daily.1")},
		{name: "ls beside an empty task.yaml", cmd: "ls", setup: func(t *testing.T, r *rig) {
			write(t, r.h.Tasks("crash", "task.yaml"), []byte{})
		}, skipped: 1},
		{name: "ls beside a stray file", cmd: "ls", setup: func(t *testing.T, r *rig) {
			write(t, r.h.Tasks("notes.txt"), []byte("x"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			if tc.setup != nil {
				tc.setup(t, r)
			}
			code := r.run(tc.cmd)
			if _, err := os.Lstat(r.h.Root); tc.gone != errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("home after %s: %v", tc.cmd, err)
			}
			if tc.gone {
				return
			}
			var out struct {
				Tasks    []struct{ ID string }
				Skipped  []struct{ Dir string }
				Findings []task.Finding
			}
			if err := json.Unmarshal(r.out.Bytes(), &out); err != nil {
				t.Fatalf("exit %d, stdout %q: %v; %s", code, r.out.String(), err, r.err.String())
			}
			if tc.cmd == "ls" {
				if code != 0 || len(out.Tasks) != 1 || out.Tasks[0].ID != "fix.login" || len(out.Skipped) != tc.skipped {
					t.Errorf("exit %d, tasks %+v: %s", code, out.Tasks, r.err.String())
				}
				return
			}
			if tc.kind == "" {
				if code != 0 || len(out.Findings) != 0 {
					t.Errorf("exit %d, findings %+v: %s", code, out.Findings, r.err.String())
				}
				return
			}
			next := strings.ReplaceAll(tc.next, "TASKS", r.h.Tasks())
			if next == "" {
				next = "move it out of " + r.h.Tasks()
			}
			if code == 0 || len(out.Findings) != 1 || out.Findings[0].Kind != tc.kind || out.Findings[0].Next != next || !strings.Contains(r.err.String(), "doctor found 1 stuck state;") {
				t.Errorf("exit %d, findings %+v, want one %s with %q: %s", code, out.Findings, tc.kind, next, r.err.String())
			}
			// ls names a start that needs the Human, with the same step.
			var s snapshot.Snapshot
			if code := r.run("ls"); code != 0 || json.Unmarshal(r.out.Bytes(), &s) != nil {
				t.Fatalf("ls: exit %d: %s", code, r.err.String())
			}
			if named := slices.ContainsFunc(snapshot.Steps(s), func(l string) bool { return strings.HasSuffix(l, "; "+next) }); strings.HasPrefix(tc.kind, "stuck_") && !named {
				t.Errorf("ls steps %q, want one ending in %q", snapshot.Steps(s), next)
			}
		})
	}
}

// queueOf queues task next with the YAML fields given, UUID standing for fix.login's.
func queueOf(fields string) func(*testing.T, *rig) {
	return func(t *testing.T, r *rig) {
		tk, err := task.Load(task.Env{Home: r.h}, "fix.login")
		noErr(t, err)
		write(t, r.h.Queue(), []byte("- id: next\n  uuid: u1\n  project: app\n  "+strings.ReplaceAll(fields, "UUID", tk.UUID)+"\n"))
	}
}

// scheduleOf adds schedule daily, last fired with the state fields given.
func scheduleOf(state string) func(*testing.T, *rig) {
	return func(t *testing.T, r *rig) {
		write(t, r.h.Schedules("daily.yaml"), []byte("name: daily\ncron: '@daily'\nproject: app\nbrief: review\n"))
		write(t, r.h.Schedules("daily.state.yaml"), []byte(state+"\n"))
	}
}

// TestDoctorConfigMode: doctor notes a config.yaml that group or others can read, with the chmod
// that fixes it, and says nothing of one only its owner reads.
func TestDoctorConfigMode(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode os.FileMode
		note bool
	}{{"group-readable", 0o640, true}, {"owner only", 0o600, false}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			noErr(t, os.Chmod(r.h.Config(), tc.mode))
			var out struct{ Notes []string }
			if code := r.run("doctor", "--json"); code != 0 || json.Unmarshal(r.out.Bytes(), &out) != nil {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			if got := strings.Contains(strings.Join(out.Notes, "\n"), "chmod 600 "+r.h.Config()); got != tc.note {
				t.Errorf("notes %q, want a chmod step: %v", out.Notes, tc.note)
			}
		})
	}
}

func TestDoctorExit(t *testing.T) {
	const one = "plugin doctor found 1 failed check; fix it, then run munsu plugin doctor"
	some, all := t.TempDir(), t.TempDir()
	for _, tool := range []string{"git", "ps", "lsof"} {
		p, err := exec.LookPath(tool)
		noErr(t, err)
		for _, dir := range []string{some, all} {
			if dir == all || tool != "lsof" {
				noErr(t, os.Symlink(p, filepath.Join(dir, tool)))
			}
		}
	}
	config := func(projects string) func(*testing.T, *rig) {
		return func(t *testing.T, r *rig) {
			write(t, r.h.Config(), []byte("labels: {lead: general}\ndefaults: {host: tmux}\nprojects: {"+strings.ReplaceAll(projects, "/src/app", r.home)+"}\n"))
		}
	}
	enable := func(reply string) func(*testing.T, *rig) {
		return func(t *testing.T, r *rig) {
			r.plugin(t)
			write(t, r.h.Plugins("p1", "run"), []byte("#!/bin/sh\necho '"+reply+"'\n"))
			if code := r.run("plugin", "enable", "p1"); code != 0 {
				t.Fatalf("enable: %s", r.err.String())
			}
		}
	}
	tamper := func(t *testing.T, r *rig) {
		enable(`{"ok": true}`)(t, r)
		write(t, r.h.Plugins("p1", "run"), []byte("#!/bin/sh\n# changed\necho '{\"ok\": true}'\n"))
	}
	reenable := func(t *testing.T, r *rig) {
		if code := r.run("plugin", "enable", "p1"); code != 0 {
			t.Fatalf("enable: %s", r.err.String())
		}
	}
	ignoring := func(file string) func(*testing.T, *rig) {
		return func(t *testing.T, r *rig) {
			repo := t.TempDir()
			write(t, filepath.Join(repo, ".gitignore"), []byte("*.env\n"))
			write(t, filepath.Join(repo, ".env"), []byte("TOKEN=sesame"))
			for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=t", "-c", "user.email=t@t", "-c", "core.hooksPath=/dev/null", "commit", "-q", "--allow-empty", "-m", "a"}} {
				if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v: %s", args, err, out)
				}
			}
			config("app: {path: "+repo+", copy_ignored: ["+file+"]}")(t, r)
		}
	}
	for _, c := range []struct {
		name  string
		args  []string
		path  string
		setup []func(*testing.T, *rig)
		tty   bool
		code  int
		out   string
		steps int
		error string
	}{
		{"tool missing", []string{"doctor"}, some, nil, true, 1, "→ install lsof", 1, "doctor found 1 failed check; fix it, then run munsu doctor"},
		{"tools present", []string{"doctor"}, all, nil, true, 0, "✓ lsof", 0, ""},
		{"provider unknown", []string{"doctor", "--json"}, "", []func(*testing.T, *rig){config("app: {path: /src/app, worktree: nope}")}, false, 1,
			`"fix": "munsu plugin enable nope, or set worktree with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor"`, 0, "doctor found 1 failed check;"},
		{"host not installed", []string{"doctor", "--json"}, "", []func(*testing.T, *rig){func(t *testing.T, r *rig) {
			write(t, r.h.Config(), []byte("labels: {lead: general}\ndefaults: {host: herdr}\nprojects: {app: {path: /src/app}}\n"))
		}}, false, 1, `"fix": "install herdr, or set host with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor"`, 0,
			"pane host herdr is not installed; install it, or set host with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor, then run munsu doctor"},
		{"host home too long for a tmux socket", []string{"doctor", "--json"}, "", []func(*testing.T, *rig){func(t *testing.T, r *rig) {
			bin := t.TempDir()
			noErr(t, os.WriteFile(filepath.Join(bin, "tmux"), []byte("#!/bin/sh\n"), 0o755))
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			r.a.host = func(name string, _ store.Home) (pane.Host, error) {
				return pane.New(name, store.Home{Root: "/" + strings.Repeat("h", 200)})
			}
		}}, false, 1, "set host with", 0, "home path too long"},
		{"copy_ignored of a file git ignores", []string{"doctor"}, "", []func(*testing.T, *rig){ignoring(".env")}, true, 0, "copy_ignored app", 0, ""},
		{"copy_ignored of a file that is gone", []string{"doctor"}, "", []func(*testing.T, *rig){ignoring("gone.env")}, true, 1, "gone.env: ", 1, "doctor found 1 failed check;"},
		{"provider core", []string{"doctor"}, "", []func(*testing.T, *rig){config("app: {path: /src/app, worktree: clone}")}, true, 0, "✓ ok  app  clone", 0, ""},
		{"plugin doctor fails", []string{"doctor"}, "", []func(*testing.T, *rig){enable(`{"refuse": "token missing"}`)}, true, 1,
			"→ fix it, then run munsu plugin doctor p1", 1, "doctor found 1 failed check;"},
		{"plugin doctor passes", []string{"doctor"}, "", []func(*testing.T, *rig){enable(`{"ok": true}`)}, true, 0, "✓ ok  p1  project app", 0, ""},
		{"plugin quarantined", []string{"doctor"}, "", []func(*testing.T, *rig){tamper}, true, 1,
			"→ fix it, then run munsu plugin enable p1", 1, "doctor found 1 failed check; fix it, then run munsu plugin enable p1"},
		{"plugin quarantined and a tool missing", []string{"doctor"}, some, []func(*testing.T, *rig){tamper}, true, 1,
			"→ install lsof", 2, "doctor found 2 failed checks; fix them, then run each failed check's step"},
		{"plugin quarantined, plugin doctor", []string{"plugin", "doctor"}, "", []func(*testing.T, *rig){tamper}, true, 1,
			"→ fix it, then run munsu plugin enable p1", 1, "plugin doctor found 1 failed check; fix it, then run munsu plugin enable p1"},
		{"plugin enabled again after quarantine", []string{"doctor"}, "", []func(*testing.T, *rig){tamper, reenable}, true, 0, "✓ ok  p1  project app", 0, ""},
		{"notes only", []string{"doctor"}, "", []func(*testing.T, *rig){func(t *testing.T, _ *rig) { t.Setenv("MUNSU_TASK", "fix.login"); t.Setenv("MUNSU_SEAT", "soldier-1") }},
			true, 0, "! pane checks skipped", 0, ""},
		{"project layout names no layout", []string{"doctor"}, "", []func(*testing.T, *rig){config("app: {path: /src/app, layout: nosuch}")}, true, 1,
			"→ pick one from munsu layout list and set it with munsu config edit --file", 1, "doctor found 1 failed check;"},
		{"project layout names no layout and the doctor run quarantines a plugin", []string{"doctor"}, "", []func(*testing.T, *rig){config("app: {path: /src/app, layout: nosuch}"), enable("not json")}, true, 1,
			"→ fix it, then run munsu plugin enable p1", 2, "doctor found 2 failed checks;"},
		{"project layout a built-in", []string{"doctor"}, "", []func(*testing.T, *rig){config("app: {path: /src/app, layout: squad}")}, true, 0, "✓ ok  app  direct", 0, ""},
		{"project layout a user layout", []string{"doctor"}, "", []func(*testing.T, *rig){config("app: {path: /src/app, layout: mine}"), func(t *testing.T, r *rig) {
			write(t, r.h.Layouts("mine.yaml"), []byte(mineYAML))
		}}, true, 0, "✓ ok  app  direct", 0, ""},
		{"project path gone", []string{"doctor"}, "", []func(*testing.T, *rig){config("app: {path: /src/gone}")}, true, 1,
			"project path  path /src/gone of project app does not exist", 1, "doctor found 1 failed check;"},
		{"project path gone, its provider unknown", []string{"doctor"}, "", []func(*testing.T, *rig){config("app: {path: /src/gone, worktree: nope}")}, true, 1,
			"project path  path /src/gone of project app does not exist", 1, "doctor found 1 failed check;"},
		{"plugin doctor fails in JSON", []string{"plugin", "doctor"}, "", []func(*testing.T, *rig){enable(`{"refuse": "token missing"}`)}, false, 1, `"ok": false`, 0, one},
		{"plugin doctor fails on a TTY", []string{"plugin", "doctor"}, "", []func(*testing.T, *rig){enable(`{"refuse": "token missing"}`)}, true, 1,
			"→ fix it, then run munsu plugin doctor p1", 1, one},
		{"plugin doctor fails in two projects", []string{"plugin", "doctor"}, "",
			[]func(*testing.T, *rig){config("app: {path: /src/app}, app1: {path: /src/app1}"), enable(`{"refuse": "token missing"}`)}, false, 1, `"ok": false`, 0,
			"plugin doctor found 2 failed checks; fix them, then run munsu plugin doctor"},
		{"plugin doctor passes in JSON", []string{"plugin", "doctor"}, "", []func(*testing.T, *rig){enable(`{"ok": true}`)}, false, 0, `"ok": true`, 0, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.tty)
			r.fixture(t)
			for _, f := range c.setup {
				f(t, r)
			}
			if c.path != "" {
				t.Setenv("PATH", c.path)
			}
			code := r.run(c.args...)
			out := r.out.String()
			if code != c.code || !strings.Contains(out, c.out) || strings.Count(out, "→") != c.steps || !strings.Contains(r.err.String(), c.error) || c.error == "" && r.err.Len() > 0 {
				t.Errorf("exit %d, want %d\n%s%s", code, c.code, out, r.err.String())
			}
		})
	}
}

// TestCheck: each row plants one user file and wants that problem, or none; an error exits 1
// and a warning alone exits 0. Built-in layouts are never reported (squad names codex).
func TestCheck(t *testing.T) {
	const layout = "name: mine\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}\n  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md}\n"
	const fake = "name: fake\nversion_cmd: [echo, \"1.0\"]\ncommand: [fakeagent]\nisolate: {argv: [--isolate]}\n"
	const passed = "rows:\n- {harness: fake, version: \"1.0\", provider: clone}\n"
	const needs = "attention: {needs_input: [\"NEED?\"]}\n"
	standing := func(verb string) string {
		return "name: mine\nstanding: true\nroles:\n  captain: {harness: fake, count: 1, access: none, prompt: soldier.md, can_start: true, can_manage: [review, " + verb + "]}\n"
	}
	fp := (&harness.Adapter{Command: []string{"fakeagent"}, VersionCmd: []string{"echo", "1.0"}}).ArgsKey("", "", nil)
	// probe is mine with a role on plugin provider probe, and passes of fake for providers.
	probe := func(providers ...string) map[string]string {
		rows := "rows:\n"
		for _, p := range providers {
			rows += "- {harness: fake, version: \"1.0\", provider: " + p + ", args: " + fp + "}\n"
		}
		return map[string]string{"harnesses/fake.yaml": strings.Replace(fake, "isolate: {argv: [--isolate]}\n", "", 1), "verified.yaml": rows,
			"layouts/mine.yaml": "name: mine\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md, worktree: probe}\n  reviewer: {count: 1, access: read, prompt: reviewer.md}\n",
			"config.yaml":       "defaults: {roles: {scout: {harness: pi}}}\nprojects: {app: {path: /src/app, layout: scout}}\n"}
	}
	// worker is probe with passes for git-worktree and providers, its soldier on git-worktree and a
	// direct writer worker that lists harness, if any.
	worker := func(harness string, providers ...string) map[string]string {
		files := probe(append([]string{"git-worktree"}, providers...)...)
		files["layouts/mine.yaml"] = "name: mine\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md, worktree: git-worktree}\n" +
			"  worker: {" + harness + "count: 1, access: write, reports_to: soldier, prompt: soldier.md}\n  reviewer: {count: 1, access: read, prompt: reviewer.md}\n"
		return files
	}
	for _, tc := range []struct {
		name   string
		files  map[string]string
		code   int
		report string
	}{
		{"empty home", nil, 0, `"errors": [],`},
		{"valid formula", map[string]string{"formulas/flow.yaml": "name: flow\nsteps: [{id: a, brief: work}]\n"}, 0, `"errors": [],`},
		{"cyclic formula", map[string]string{"formulas/flow.yaml": "name: flow\nsteps: [{id: a, needs: [a], brief: work}]\n"}, 1, "dependency cycle"},
		{"invalid schedule", map[string]string{"schedules/daily.yaml": "name: daily\ncron: wrong\nproject: app\nbrief: review\n"}, 1, "cron"},
		{"valid schedule", map[string]string{"schedules/daily.yaml": "name: daily\ncron: '@daily'\nproject: app\nbrief: review\n", "config.yaml": "projects: {app: {path: /src/app}}\n"}, 0, `"errors": [],`},
		{"schedule project missing", map[string]string{"schedules/daily.yaml": "name: daily\ncron: '@daily'\nproject: missing\nbrief: review\n", "config.yaml": "projects: {app: {path: /src/app}}\n"}, 1, "missing"},
		{"valid layout and harness", map[string]string{"layouts/mine.yaml": layout, "harnesses/fake.yaml": fake, "verified.yaml": passed}, 0, `"warnings": []`},
		{"a needs_input adapter whose latest pass saw no hook state", map[string]string{"layouts/mine.yaml": layout, "harnesses/fake.yaml": fake + needs,
			"verified.yaml": "rows:\n- {harness: fake, version: \"1.0\", provider: clone, hookless: true}\n"}, 0, `$MUNSU_BUSY once a dialog closes, then run munsu harness verify fake"`},
		{"a needs_input adapter whose latest pass saw one", map[string]string{"layouts/mine.yaml": layout, "harnesses/fake.yaml": fake + needs,
			"verified.yaml": passed + "- {harness: fake, version: \"0.9\", provider: clone, hookless: true}\n"}, 0, `"warnings": []`},
		{"config does not parse", map[string]string{"config.yaml": "projects: [\n"}, 1, `"$HOME/.munsu/config.yaml: yaml: line 1: did not find expected node content"`},
		{"unknown config key", map[string]string{"config.yaml": "max_lode: 1\n"}, 1,
			`"errors": [` + "\n    " + `"$HOME/.munsu/config.yaml: yaml: line 1: max_lode is not a key at the top level"` + "\n  ],"},
		{"verified.yaml does not parse", map[string]string{"verified.yaml": "rows: [\n"}, 1, `"$HOME/.munsu/verified.yaml: yaml: line 1: did not find expected node content"`},
		{"invalid layout", map[string]string{"layouts/mine.yaml": strings.Replace(layout, "count: 1, access: read", "count: 0, access: read", 1),
			"harnesses/fake.yaml": fake, "verified.yaml": passed}, 1, "mine.yaml: role reviewer: count must be at least 1"},
		{"layout whose read role reads the primary", map[string]string{"layouts/mine.yaml": strings.Replace(layout, "access: read,", "access: read, worktree: direct,", 1),
			"harnesses/fake.yaml": fake, "verified.yaml": passed}, 1, "mine.yaml: role reviewer: a read role uses only clone or git-worktree, a tree of its own at its round's sha, not direct"},
		{"layout whose read role reads a clone", map[string]string{"layouts/mine.yaml": strings.Replace(layout, "access: read,", "access: read, worktree: clone,", 1),
			"harnesses/fake.yaml": fake, "verified.yaml": passed}, 0, `"errors": [],`},
		{"standing layout whose can_manage holds another verb", map[string]string{"layouts/mine.yaml": standing("merge"), "harnesses/fake.yaml": fake, "verified.yaml": passed}, 1,
			"mine.yaml: role captain: can_manage holds only review, restart and stop, not merge"},
		{"standing layout whose can_manage holds the verbs", map[string]string{"layouts/mine.yaml": standing("stop"), "harnesses/fake.yaml": fake, "verified.yaml": passed}, 0, `"errors": [],`},
		{"layout prompt missing", map[string]string{"layouts/mine.yaml": strings.Replace(layout, "prompt: reviewer.md", "prompt: nope.md", 1),
			"harnesses/fake.yaml": fake, "verified.yaml": passed}, 1, `mine.yaml: role reviewer prompt: no prompt \"nope.md\" in `},
		{"layout prompt in the layouts dir", map[string]string{"layouts/mine.yaml": strings.Replace(layout, "prompt: reviewer.md", "prompt: mine.md", 1),
			"layouts/mine.md": "mine", "harnesses/fake.yaml": fake, "verified.yaml": passed}, 0, `"errors": [],`},
		{"layout harness unknown", map[string]string{"layouts/mine.yaml": strings.ReplaceAll(layout, "harness: fake", "harness: nope")}, 1, `unknown harness \"nope\"`},
		{"harness file does not parse, and a reader runs it", map[string]string{"layouts/mine.yaml": layout, "harnesses/fake.yaml": fake + "colour: red\n"}, 1,
			`"errors": [` + "\n    " + `"$HOME/.munsu/harnesses/fake.yaml: yaml: line 5: colour is not a key at the top level"` + "\n  ],"},
		{"harness with a placeholder outside the set, and a reader runs it", map[string]string{"layouts/mine.yaml": layout, "harnesses/fake.yaml": fake + "session_new: [\"{sesion}\"]\n"}, 1,
			`"errors": [` + "\n    " + `"$HOME/.munsu/harnesses/fake.yaml: harness fake: {sesion}: unknown placeholder"` + "\n  ],"},
		{"harness without a live pass, no project", map[string]string{"harnesses/fake.yaml": fake}, 0, "harness fake has no live pass; record a project with munsu init, then run munsu check"},
		{"harness without a live pass, its project's layout runs it", map[string]string{"harnesses/fake.yaml": fake,
			"config.yaml": "projects: {app: {path: /src/app, layout: solo}}\n"}, 0,
			`"harness fake has no live pass; run munsu harness verify fake --project app"`},
		{"harness without a live pass, only another layout's role with no harness runs it", map[string]string{"harnesses/fake.yaml": strings.Replace(fake, "isolate: {argv: [--isolate]}\n", "", 1),
			"config.yaml": "projects: {app: {path: /src/app, layout: scout}}\n"}, 0, `"harness fake has no live pass; it is unused: no layout's role lists it, and no project's own layout runs it"`},
		{"harness without a live pass, another layout lists it", map[string]string{"harnesses/fake.yaml": strings.Replace(fake, "isolate: {argv: [--isolate]}\n", "", 1),
			"layouts/mine.yaml": "name: mine\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}\n  reviewer: {count: 1, access: read, prompt: reviewer.md}\n",
			"config.yaml":       "projects: {app: {path: /src/app, layout: scout}}\n"}, 0, `"harness fake has no live pass; run munsu harness verify fake --layout mine --project app"`},
		{"harness with a pass, a plugin-provider role with none", probe("git-worktree"), 0,
			`"harness fake has no live pass for probe with spawn fingerprint ` + fp + `; run munsu harness verify fake --layout mine --project app"`},
		{"harness with a pass, a plugin-provider role with one", probe("git-worktree", "probe"), 0, `"warnings": []`},
		{"harness with a pass, a role with no harness in another layout that lists it lacks one, since it takes the lead's", worker(""), 0,
			`"harness fake has no live pass for direct with spawn fingerprint ` + fp + `; run munsu harness verify fake --layout mine --project app"`},
		{"harness with a pass, a role with no harness in another layout that lists it has one", worker("", "direct"), 0, `"warnings": []`},
		{"harness with a pass, another layout's role that lists it lacks one", worker("harness: fake, "), 0,
			`"harness fake has no live pass for direct with spawn fingerprint ` + fp + `; run munsu harness verify fake --layout mine --project app"`},
		{"prompts file not a plain name", map[string]string{"config.yaml": "prompts: [{file: ../rules.md, roles: [soldier]}]\n"}, 1, `prompts[0] (../rules.md): \"../rules.md\" is not a plain file name`},
		{"prompts file missing", map[string]string{"config.yaml": "prompts: [{file: rules.md, roles: [soldier]}]\n"}, 1,
			`/.munsu/prompts/; add it there, or drop it from prompts with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor"`},
		{"prompts file present", map[string]string{"config.yaml": "prompts: [{file: rules.md, roles: [soldier]}]\n", "prompts/rules.md": "rules"}, 0, `"warnings": []`},
		{"prompts role in no layout", map[string]string{"config.yaml": "prompts: [{file: rules.md, roles: [painter]}]\n", "prompts/rules.md": "rules"}, 0, "prompts[0] (rules.md): no layout has role painter"},
		{"plugin manifest does not parse", map[string]string{"plugins/p1/plugin.yaml": "name: p1\nhook: [doctor]\n"}, 1, "plugin p1: $HOME/.munsu/plugins/p1/plugin.yaml: yaml: line 2: field hook not found in type plugin.Manifest"},
		{"plugin manifest parses", map[string]string{"plugins/p1/plugin.yaml": "name: p1\nhooks: [doctor]\n"}, 0, `"errors": [],`},
		{"plugin dir with a built-in name", map[string]string{"plugins/notify/plugin.yaml": "name: notify\nhook: [doctor]\n"}, 0,
			`"errors": [],` + "\n  " + `"warnings": [` + "\n    " + `"$HOME/.munsu/plugins/notify is ignored: notify is a built-in plugin name"`},
		{"installed plugin whose exec is missing", map[string]string{"plugins/p1/plugin.yaml": "name: p1\nexec: run\nhooks: [doctor]\n"}, 0,
			`"errors": [],` + "\n  " + `"warnings": [` + "\n    " + `"plugin p1: exec $HOME/.munsu/plugins/p1/run does not exist; fix it, then run munsu plugin enable p1"`},
		{"plugin dir with an ordinary name", map[string]string{"plugins/notifyx/plugin.yaml": "name: notifyx\nhooks: [doctor]\n"}, 0, `"errors": [],` + "\n  " + `"warnings": []`},
		{"project layout names no layout", map[string]string{"config.yaml": "projects: {app: {path: /src/app, layout: nosuch}}\n"}, 1,
			`"$HOME/.munsu/config.yaml: projects.app.layout \"nosuch\" names no built-in or user layout; pick one from munsu layout list and set it with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor"`},
		{"project layout a user layout", map[string]string{"layouts/mine.yaml": layout, "harnesses/fake.yaml": fake, "verified.yaml": passed,
			"config.yaml": "projects: {app: {path: /src/app, layout: mine}}\n"}, 0, `"errors": [],`},
		{"project path gone", map[string]string{"config.yaml": "projects: {app: {path: /src/gone}}\n"}, 0, `path /src/gone of project app does not exist; fix it with munsu config edit`},
		{"enabled plugin without its pin", map[string]string{"config.yaml": "plugins: {enabled: [p1]}\n", "plugins/p1/plugin.yaml": "name: p1\nhooks: [doctor]\n"}, 1, "plugin p1: no pin; fix it, then run munsu plugin enable p1"},
		{"profile names no harness adapter", map[string]string{"config.yaml": "profiles: {fast: {harness: nosuch, use: small edits}}\n"}, 1, `unknown harness \"nosuch\"`},
		{"profile sets a key its harness lacks", map[string]string{"harnesses/fake.yaml": fake, "verified.yaml": passed, "config.yaml": "profiles: {fast: {harness: fake, effort: low, use: small edits}}\n"}, 0, "profiles.fast: harness fake has no effort key"},
		{"profile its harness takes", map[string]string{"harnesses/fake.yaml": fake, "verified.yaml": passed, "config.yaml": "profiles: {fast: {harness: fake, use: small edits}}\n"}, 0, `"warnings": []`},
		{"formula step with no such profile", map[string]string{"formulas/flow.yaml": "name: flow\nsteps: [{id: a, profile: fast, brief: work}]\n"}, 1, `flow.yaml: step a: no profile \"fast\"`},
		{"formula step with a profile", map[string]string{"harnesses/fake.yaml": fake, "verified.yaml": passed, "config.yaml": "profiles: {fast: {harness: fake, use: small edits}}\n",
			"formulas/flow.yaml": "name: flow\nsteps: [{id: a, profile: fast, brief: work}]\n"}, 0, `"errors": []`},
		{"empty home on a TTY", nil, 0, "Next: munsu doctor"},
		{"cyclic formula on a TTY", map[string]string{"formulas/flow.yaml": "name: flow\nsteps: [{id: a, needs: [a], brief: work}]\n"}, 1, "dependency cycle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, strings.HasSuffix(tc.name, "on a TTY"))
			for f, body := range tc.files {
				write(t, filepath.Join(r.h.Root, f), []byte(strings.ReplaceAll(body, "/src/app", `"`+r.home+`"`)))
			}
			code := r.run("check")
			if out := strings.ReplaceAll(r.out.String()+r.err.String(), r.home, "$HOME"); code != tc.code || !strings.Contains(out, tc.report) || strings.Contains(out, "Next:") != strings.HasPrefix(tc.report, "Next:") {
				t.Errorf("exit %d, want %d and %q in\n%s%s", code, tc.code, tc.report, out, r.err.String())
			}
		})
	}
}

func TestDoctorPrompts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		seat  string
		code  int
		out   string
	}{
		{"prompts file missing", map[string]string{}, "", 1, "rules.md is not in "},
		{"prompts file missing, for the lead", map[string]string{}, "", 1, "add the file to prompts/ or drop the entry with munsu config edit --file"},
		{"prompts file missing, in a seat", map[string]string{}, "soldier-1", 1, "tell the lead with munsu send lead TEXT"},
		{"prompts file present", map[string]string{"prompts/rules.md": "rules"}, "", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tty := tc.seat != "" || strings.Contains(tc.name, "lead")
			r := newRig(t, tty)
			if tc.seat != "" {
				t.Setenv("MUNSU_TASK", "t1")
				t.Setenv("MUNSU_SEAT", tc.seat)
			}
			write(t, r.h.Config(), []byte("defaults: {host: tmux}\nprompts: [{file: rules.md, roles: [soldier]}]\n"))
			for f, body := range tc.files {
				write(t, filepath.Join(r.h.Root, f), []byte(body))
			}
			args := []string{"doctor", "--json"}
			if tty {
				args = args[:1]
			}
			code := r.run(args...)
			if code != tc.code || !strings.Contains(r.out.String(), tc.out) || tc.out == "" && strings.Contains(r.out.String(), "prompts[0]") || strings.Contains(r.out.String(), "add it there") || tc.code == 0 && strings.Contains(r.out.String(), `"fix"`) ||
				tc.code != 0 && !tty && !strings.Contains(r.out.String(), `"fix": "add the file to prompts/`) {
				t.Errorf("exit %d, want %d and %q in\n%s%s", code, tc.code, tc.out, r.out.String(), r.err.String())
			}
		})
	}
}

func TestGCDefault(t *testing.T) {
	r := newRig(t, false)
	young := "t2." + strconv.FormatInt(time.Now().Add(-29*24*time.Hour).Unix(), 10)
	for _, name := range []string{"t1.1700000000", young} {
		id, _, _ := strings.Cut(name, ".")
		write(t, taskdir.Dir(doneRec(t, r.h, name)).TaskYAML(), task.Task{ID: id})
	}
	write(t, r.h.Config(), config.Config{})
	for _, m := range []string{"m1", "m2"} {
		write(t, taskdir.Dir(r.h.Done("t1.1700000000")).Seat("lead").Inbox()+"/"+m, []byte("hi"))
	}
	// What a formula run's creation left goes too, but for one the watcher has still to drop.
	left, kept := task.NewUUID(), task.NewUUID()
	write(t, r.h.FormulaRuns(".active", kept), []byte{})
	for _, id := range []string{left, kept} {
		write(t, r.h.FormulaRuns(id, "run.lock"), []byte{})
		old := time.Now().Add(-31 * 24 * time.Hour)
		noErr(t, os.Chtimes(r.h.FormulaRuns(id), old, old))
	}
	runs := func() bool {
		_, err := os.Stat(r.h.FormulaRuns(kept))
		return err == nil && strings.Contains(r.out.String(), left) && strings.Contains(r.out.String(), "its creation did not end")
	}
	if code := r.run("gc", "--dry-run"); code != 0 || !runs() {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	if _, err := os.Stat(r.h.FormulaRuns(left)); err != nil {
		t.Fatalf("a dry run removed the run: %v", err)
	}
	if code := r.run("gc"); code != 0 || !runs() || !strings.Contains(r.out.String(), `"task": "t1"`) || !strings.Contains(r.out.String(), `"unacked": 2`) || strings.Contains(r.out.String(), `"t2"`) || strings.Contains(r.out.String(), "set_aside") {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	// An indexed tasks/.done stays where it is.
	if _, err := os.Stat(r.h.Done(young)); err != nil {
		t.Fatal(err)
	}
}

func TestGCOlder(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		err  string
		key  string
	}{
		{"days", []string{"gc", "--older", "5d"}, `--older "5d": unknown unit d; give hours, e.g. 720h`, ""},
		{"unit with a quote", []string{"gc", "--older", `5"x`}, `--older "5\"x": unknown unit "x; give hours, e.g. 720h`, ""},
		{"negative", []string{"gc", "--older", "-1h"}, `--older "-1h" is negative; pass a duration such as 720h`, ""},
		{"not a duration", []string{"gc", "--older", "abc"}, `--older "abc" is not a duration; give hours, e.g. 720h`, ""},
		{"empty", []string{"gc", "--older", ""}, `--older "" is not a duration; give hours, e.g. 720h`, ""},
		{"hours", []string{"gc", "--older", "120h"}, "", `"removed": [`},
		{"hours, dry run", []string{"gc", "--older", "120h", "--dry-run"}, "", `"would_remove": [`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			code := r.run(tc.args...)
			out := r.out.String()
			other := map[string]string{`"removed": [`: `"would_remove"`, `"would_remove": [`: `"removed"`}[tc.key]
			var e map[string]string
			json.Unmarshal(r.err.Bytes(), &e)
			if tc.err != "" && (code != 1 || e["error"] == "" || !strings.Contains(e["error"], tc.err) || out != "") ||
				tc.err == "" && (code != 0 || !strings.Contains(out, tc.key) || strings.Contains(out, other)) {
				t.Errorf("exit %d; stdout %q, stderr %q; want error %q or key %q", code, out, r.err.String(), tc.err, tc.key)
			}
		})
	}
}

func TestFailedExitStdout(t *testing.T) {
	for _, tc := range []struct {
		name  string
		args  []string
		code  int
		out   string
		empty bool
		not   string // stdout must not hold this
	}{
		{"gc with a negative --older", []string{"gc", "--older", "-1s"}, 1, "", true, ""},
		{"gc with a valid --older", []string{"gc", "--older", "1s"}, 0, `"dry_run": false`, false, ""},
		{"inbox of an unknown task", []string{"inbox", "nosuch", "--json"}, 1, "", true, ""},
		{"inbox of a known task", []string{"inbox", "fix.login", "--json"}, 0, `"from": "fix.login/soldier-1"`, false, ""},
		{"inbox --wait of an unknown task", []string{"inbox", "nosuch", "--wait", "--timeout", "1s", "--json"}, 1, "", true, ""},
		{"inbox --wait of a known task", []string{"inbox", "fix.login", "--wait", "--timeout", "1s", "--json"}, 0, `"from": "fix.login/soldier-1"`, false, ""},
		{"check with an error keeps its report", []string{"check"}, 1, `"errors": [`, false, ""},
		{"gc that fails part way lists only what it removed", []string{"gc", "--older", "1s"}, 1, `"task": "fix.docs"`, false, `"unacked": 1`},
		{"gc that fails with only a leftover to finish still lists it", []string{"gc", "--older", "100000h"}, 1, `"left": `, false, ""},
		{"gc that finishes the leftovers of a killed run", []string{"gc", "--older", "1s"}, 0, `"note": "left by an earlier gc"`, false, ""},
		{"gc that cannot delete what it moved out lists it, fails naming the leftover, and retries once its cause is fixed", []string{"gc", "--older", "1s"}, 1, `"unacked": 1`, false, ""},
		{"gc that cannot delete what it moved out says so in text", []string{"gc", "--older", "1s"}, 1, "still on disk", false, "removed too"},
		{"review whose project is no git repository", []string{"review", "fix.login", "--json"}, 1, "", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := strings.HasSuffix(tc.name, "in text")
			r := newRig(t, text)
			r.a.width = 200 // wide enough that a panel wraps none of the tokens asserted below
			r.fixture(t)
			if strings.HasPrefix(tc.name, "check") {
				write(t, r.h.Config(), []byte("max_lode: 1\n"))
			}
			if strings.HasPrefix(tc.name, "gc that") {
				// gc visits fix.docs before fix.login, which holds one unacked lead mail. With an
				// undeletable leftover on its trash name the move out of .done fails and touches nothing;
				// a read-only dir in it makes the delete after the move fail.
				if os.Geteuid() == 0 {
					t.Skip("root removes a read-only dir")
				}
				for _, name := range []string{"fix.docs.1700000100", "fix.login.1700000000"} {
					id, _, _ := strings.Cut(name, ".1")
					write(t, taskdir.Dir(doneRec(t, r.h, name)).TaskYAML(), task.Task{ID: id})
				}
				mail := filepath.Join(r.h.Done("fix.login.1700000000"), "seats", "lead", "inbox", "m1")
				write(t, mail, []byte("x"))
				locked := filepath.Join(r.h.Done("fix.login.1700000000"), "locked")
				if !strings.HasPrefix(tc.name, "gc that finishes") {
					write(t, filepath.Join(locked, "f"), []byte("x"))
					os.Chmod(locked, 0o500)
				}
				unlock := func() {
					os.Chmod(locked, 0o700)
					os.Chmod(filepath.Join(r.h.Done("fix.login.1700000000.gc"), "locked"), 0o700)
				}
				t.Cleanup(unlock)
				if strings.HasPrefix(tc.name, "gc that fails") {
					stale := filepath.Join(r.h.Done("fix.login.1700000000.gc"), "locked")
					write(t, filepath.Join(stale, "f"), []byte("x"))
					os.Chmod(stale, 0o500)
				}
				if strings.HasPrefix(tc.name, "gc that finishes") {
					// killed has two mails and its task.yaml, a count no other record here holds; nogo lost its task.yaml.
					doneRec(t, r.h, "killed.1700000200")
					write(t, taskdir.Dir(r.h.Done("killed.1700000200.gc")).TaskYAML(), task.Task{ID: "killed"})
					for _, m := range []string{"m1", "m2"} {
						write(t, filepath.Join(r.h.Done("killed.1700000200.gc"), "seats", "lead", "inbox", m), []byte("x"))
					}
					doneRec(t, r.h, "nogo.1700000300")
					write(t, filepath.Join(r.h.Done("nogo.1700000300.gc"), "f"), []byte("x"))
					write(t, taskdir.Dir(doneRec(t, r.h, "fix.docs.1700000500")).TaskYAML(), task.Task{ID: "fix.docs"})
				}
				defer func() {
					failed := strings.HasPrefix(tc.name, "gc that fails")
					_, gone := os.Stat(r.h.Done("fix.docs.1700000100"))
					_, kept := os.Stat(mail)
					only := strings.Contains(tc.name, "only a leftover")
					if (gone == nil) != only || (kept == nil) != failed {
						t.Errorf("fix.docs left: %v, fix.login mail left: %v, want %v and %v", gone == nil, kept == nil, only, failed)
					}
				}()
				if strings.HasPrefix(tc.name, "gc that cannot") {
					defer func() {
						if !strings.Contains(r.err.String(), "fix.login.1700000000.gc") || !strings.Contains(r.err.String(), "fix what it names, then run munsu gc again") {
							t.Errorf("stderr does not name the leftover and the step: %s", r.err.String())
						}
						if !strings.Contains(r.err.String(), "locked/f") {
							t.Errorf("stderr does not name the path that was refused: %s", r.err.String())
						}
						if left := `"left": ` + strconv.Quote(r.h.Done("fix.login.1700000000.gc")); !text && !strings.Contains(r.out.String(), left) {
							t.Errorf("stdout does not say the record is left on disk (%s): %s", left, r.out.String())
						}
						unlock()
						r.out.Reset()
						r.err.Reset()
						if code := r.run(tc.args...); code != 0 {
							t.Errorf("the retry exits %d: %s%s", code, r.out.String(), r.err.String())
						}
						if _, err := os.Stat(r.h.Done("fix.login.1700000000.gc")); err == nil {
							t.Error("the retry left fix.login.1700000000.gc")
						}
					}()
				}
			}
			if strings.HasPrefix(tc.name, "gc that finishes") {
				r.a.tty = true
				if r.run("gc", "--older", "1s", "--dry-run"); !strings.Contains(r.out.String(), "unacked lead mail unknown") {
					t.Errorf("the text of a leftover with no readable count does not say unknown: %q", r.out.String())
				}
				if out := r.out.String(); !strings.Contains(out, "killed (left by an earlier gc)") || !strings.Contains(out, "fix.docs stopped 2023-11-14T22:15:00Z") || !strings.Contains(out, "fix.docs stopped 2023-11-14T22:21:40Z") {
					t.Errorf("the text names neither a leftover's note nor the stop time of each record of one id: %q", out)
				}
				r.a.tty = false
				r.out.Reset()
				r.err.Reset()
			}
			code := r.run(tc.args...)
			if code != tc.code || tc.empty && r.out.Len() != 0 || !strings.Contains(r.out.String(), tc.out) || tc.not != "" && strings.Contains(r.out.String(), tc.not) {
				t.Errorf("exit %d, want %d; stdout %q (want empty %v, containing %q, without %q); stderr %s", code, tc.code, r.out.String(), tc.empty, tc.out, tc.not, r.err.String())
			}
			if tc.code != 0 {
				if !text {
					assertFailedStreams(t, r, tc.empty)
				}
			}
			if strings.HasPrefix(tc.name, "gc that finishes") {
				if k := `"task": "killed",` + "\n      " + `"at": "2023-11-14T22:16:40Z",` + "\n      " + `"note": "left by an earlier gc",` + "\n      " + `"unacked": 2`; !strings.Contains(r.out.String(), k) || !strings.Contains(r.out.String(), "task.yaml is gone") || !strings.Contains(r.out.String(), `"unacked": null`) {
					t.Errorf("stdout does not list both leftovers with their counts: %q", r.out.String())
				}
				if ents, _ := filepath.Glob(r.h.Done("*.gc")); len(ents) != 0 {
					t.Errorf("leftovers kept: %v", ents)
				}
			}
		})
	}
}

func initGitRepoForTest(t *testing.T, dir string) string {
	t.Helper()
	run := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-b", "main")
	write(t, filepath.Join(dir, "a.txt"), []byte("v1\n"))
	run("add", "a.txt")
	run("commit", "-m", "init")
	write(t, filepath.Join(dir, "a.txt"), []byte("v2\n"))
	run("add", "a.txt")
	run("commit", "-m", "v2")
	return run("rev-parse", "HEAD")
}

func TestDismissFindingCLI(t *testing.T) {
	sha := strings.Repeat("a", 40)
	badSha := strings.Repeat("b", 40)
	for _, tc := range []struct {
		name, seat string
		args       []string
		code       int
		want       string
	}{
		{"evidence for another sha", "", []string{"evidence", "fix.login", "--sha", badSha}, 1, "not a hand-in"},
		{"evidence for review", "", []string{"evidence", "fix.login", "--sha", sha}, 0, "reviewer-1/F1/"},
		{"seat refused", "soldier-1", []string{"dismiss", "fix.login/reviewer-1.r1", "--sha", sha, "--finding", "F1", "-m", "ok"}, 1, "only the lead dismisses a FAIL"},
		{"missing reason refused", "", []string{"dismiss", "fix.login/reviewer-1.r1", "--sha", sha, "--finding", "F1"}, 1, "needs a reason"},
		{"wrong sha refused", "", []string{"dismiss", "fix.login/reviewer-1.r1", "--sha", badSha, "--finding", "F1", "-m", "ok"}, 1, "reviewed " + sha},
		{"unknown finding refused", "", []string{"dismiss", "fix.login/reviewer-1.r1", "--sha", sha, "--finding", "F9", "-m", "ok"}, 1, "does not report finding F9"},
		{"valid finding dismissal", "", []string{"dismiss", "fix.login/reviewer-1.r1", "--sha", sha, "--finding", "F1", "-m", "intentional"}, 0, `"finding": "F1"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			d := r.h.Tasks("fix.login")
			td := taskdir.Dir(d)
			rv := td.Seat("reviewer-1.r1")
			writeRounds(t, d, round(1, sha, taskdir.RoundFail))
			noErr(t, rv.WriteMark(taskdir.Mark{Verdict: taskdir.VerdictFail, Rest: "req1"}))
			write(t, rv.Body("req1"), []byte("# Review\n- [F1] first\x1b[2J<script>bad()</script>\n- [F2] second\n"))
			if tc.seat != "" {
				t.Setenv("MUNSU_TASK", "fix.login")
				t.Setenv("MUNSU_SEAT", tc.seat)
			}
			r.a.tty = tc.args[0] == "evidence"
			code := r.run(tc.args...)
			got := r.out.String() + r.err.String()
			if tc.args[0] == "evidence" && tc.code == 0 && (!strings.Contains(got, "<script>bad()") || strings.Contains(got, "\x1b[2J")) {
				t.Errorf("unsafe output %q", got)
			}
			if code != tc.code || !strings.Contains(got, tc.want) {
				t.Errorf("exit %d, want %d and %q in %s", code, tc.code, tc.want, got)
			}
		})
	}
}

func TestCheckTaskCLI(t *testing.T) {
	for _, tc := range []struct {
		name, seat string
		checks     []config.RequiredCheck
		args       func(sha string) []string
		code       int
		want       string
	}{
		{"--sha without --task refused", "", nil, func(sha string) []string { return []string{"check", "--sha", sha} }, 1, "--sha requires --task"},
		{"seat refused", "soldier-1", nil, func(string) []string { return []string{"check", "--task", "fix.login"} }, 1, "only the lead runs required checks"},
		{"lead runs passing check", "", []config.RequiredCheck{{Name: "ok", Command: []string{"true"}}}, func(string) []string { return []string{"check", "--task", "fix.login"} }, 0, `"passed": true`},
		{"lead runs passing check on a TTY", "", []config.RequiredCheck{{Name: "ok", Command: []string{"true"}}}, func(string) []string { return []string{"check", "--task", "fix.login"} }, 0, "Next: munsu review fix.login"},
		{"lead runs failing check on a TTY", "", []config.RequiredCheck{{Name: "fail", Command: []string{"false"}}}, func(string) []string { return []string{"check", "--task", "fix.login"} }, 1, "FAILED"},
		{"lead runs failing check", "", []config.RequiredCheck{{Name: "fail", Command: []string{"false"}}}, func(sha string) []string { return []string{"check", "--task", "fix.login", "--sha", sha} }, 1, `"passed": false`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, strings.HasSuffix(tc.name, "on a TTY"))
			r.fixture(t)
			repo := t.TempDir()
			sha := initGitRepoForTest(t, repo)
			write(t, r.h.Config(), config.Config{
				Defaults: config.Defaults{Host: "tmux"},
				Projects: map[string]config.Project{"app": {Path: repo, RequiredChecks: tc.checks}},
			})
			writeRounds(t, r.h.Tasks("fix.login"), round(1, sha, taskdir.RoundPass))
			if tc.seat != "" {
				t.Setenv("MUNSU_TASK", "fix.login")
				t.Setenv("MUNSU_SEAT", tc.seat)
			}
			code := r.run(tc.args(sha)...)
			got := r.out.String() + r.err.String()
			if code != tc.code || !strings.Contains(got, tc.want) || strings.Contains(got, "Next:") != strings.HasPrefix(tc.want, "Next:") {
				t.Errorf("exit %d, want %d and %q in %s", code, tc.code, tc.want, got)
			}
		})
	}
}

func TestDeliveryRetryCLI(t *testing.T) {
	for _, tc := range []struct {
		name, seat string
		outcome    taskdir.Outcome
		checks     []config.RequiredCheck
		args       []string
		code       int
		want       string
	}{
		{"seat refused", "soldier-1", taskdir.RoundPass, nil, []string{"delivery", "retry", "fix.login", "--plugin", "deliv"}, 1, "only the lead retries delivery"},
		{"unpassed round refused", "", taskdir.RoundFail, nil, []string{"delivery", "retry", "fix.login", "--plugin", "deliv"}, 1, "not a passed review"},
		{"missing required checks refused", "", taskdir.RoundPass, []config.RequiredCheck{{Name: "ok", Command: []string{"true"}}}, []string{"delivery", "retry", "fix.login", "--plugin", "deliv"}, 1, "required checks have not been recorded"},
		{"auto-selects sole delivery plugin and retries", "", taskdir.RoundPass, nil, []string{"delivery", "retry", "fix.login"}, 0, `"status": "pushed"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			repo := t.TempDir()
			sha := initGitRepoForTest(t, repo)
			write(t, r.h.Plugins("deliv", "plugin.yaml"), []byte("name: deliv\nexec: run\nhooks: [delivery]\nplatforms: [darwin, linux]\n"))
			write(t, r.h.Plugins("deliv", "run"), []byte("#!/bin/sh\necho '{\"ok\":true,\"status\":\"pushed\",\"complete\":true}'\n"))
			noErr(t, os.Chmod(r.h.Plugins("deliv", "run"), 0o700))
			write(t, r.h.Config(), config.Config{
				Defaults: config.Defaults{Host: "tmux"},
				Projects: map[string]config.Project{"app": {Path: repo, RequiredChecks: tc.checks}},
			})
			if code := r.run("plugin", "enable", "deliv"); code != 0 {
				t.Fatalf("enable deliv: exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			r.out.Reset()
			r.err.Reset()
			td := taskdir.Dir(r.h.Tasks("fix.login"))
			write(t, td.TaskYAML(), task.Task{ID: "fix.login", UUID: "u1", Project: "app", Host: "tmux", BaseBranch: "main", Plugins: []string{"deliv"}})
			writeRounds(t, r.h.Tasks("fix.login"), round(1, sha, tc.outcome))
			if tc.seat != "" {
				t.Setenv("MUNSU_TASK", "fix.login")
				t.Setenv("MUNSU_SEAT", tc.seat)
			}
			code := r.run(tc.args...)
			got := r.out.String() + r.err.String()
			if code != tc.code || !strings.Contains(got, tc.want) {
				t.Errorf("exit %d, want %d and %q in %s", code, tc.code, tc.want, got)
			}
		})
	}
}

func TestSeatAuthorityAndRequestTraversalRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, task, seat string
		args             []string
		code             int
		want             string
		linked           bool
	}{
		{"gc refused in seat", "fix.login", "soldier-1", []string{"gc"}, 1, "only the lead can run munsu gc", false},
		{"gc allowed for lead", "", "", []string{"gc"}, 0, `"removed": []`, false},
		{"config edit refused in seat", "fix.login", "soldier-1", []string{"config", "edit", "--file", "-"}, 1, "only the lead can edit config.yaml", false},
		{"config show allowed in seat", "fix.login", "soldier-1", []string{"config", "show"}, 0, `"defaults"`, false},
		{"init refused in seat", "fix.login", "soldier-1", []string{"init"}, 1, "only the lead can run munsu init", false},
		{"plugin enable refused in seat", "fix.login", "soldier-1", []string{"plugin", "enable", "notify"}, 1, "only the lead can enable a plugin", false},
		{"plugin list allowed in seat", "fix.login", "soldier-1", []string{"plugin", "list"}, 0, "git-delivery", false},
		{"layout rm refused in seat", "fix.login", "soldier-1", []string{"layout", "rm", "mine"}, 1, "only the lead can remove a layout", false},
		{"layout list allowed in seat", "fix.login", "soldier-1", []string{"layout", "list"}, 0, "solo", false},
		{"layout new refused in seat", "fix.login", "soldier-1", []string{"layout", "new", "mine"}, 1, "only the lead can create a layout", false},
		{"layout new allowed for lead", "", "", []string{"layout", "new", "mine"}, 0, "mine", false},
		{"layout edit refused in seat", "fix.login", "soldier-1", []string{"layout", "edit", "solo", "--file", "-"}, 1, "only the lead can edit a layout", false},
		{"schedule pause refused in seat", "fix.login", "soldier-1", []string{"schedule", "pause", "daily"}, 1, "only the lead can schedule pause", false},
		{"schedule pause from the lead reaches the schedules", "", "", []string{"schedule", "pause", "daily"}, 1, "schedules: no such file", false},
		{"plugin disable refused in seat", "fix.login", "soldier-1", []string{"plugin", "disable", "notify"}, 1, "only the lead can disable a plugin", false},
		{"device list refused in seat", "fix.login", "soldier-1", []string{"device", "list"}, 1, "a seat cannot manage paired devices", false},
		{"device list allowed for lead", "", "", []string{"device", "list"}, 0, "[]", false},
		{"request traversal in MUNSU_TASK refused", "../escape", "soldier-1", []string{"spawn", "fix.login", "soldier"}, 1, "not a valid task id", false},
		{"request traversal in MUNSU_SEAT refused", "fix.login", "../escape", []string{"spawn", "fix.login", "soldier"}, 1, "not a valid seat name", false},
		{"valid seat request writes inside task dir", "fix.login", "soldier-1", []string{"spawn", "fix.login", "soldier"}, 0, `"request":`, false},
		{"request dir that is a link in the task refused", "fix.login", "soldier-1", []string{"spawn", "fix.login", "soldier"}, 1, "rw/req is a link", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			if tc.linked {
				in := r.h.Tasks("fix.login", "seats", "soldier-1", "rw", "req")
				noErr(t, errors.Join(os.MkdirAll(r.h.Tasks("fix.login", "elsewhere"), 0o700), os.RemoveAll(in), os.Symlink("../../../elsewhere", in)))
				t.Cleanup(func() {
					if left, _ := os.ReadDir(r.h.Tasks("fix.login", "elsewhere")); len(left) != 0 {
						t.Errorf("a request landed where the link led: %v", left)
					}
				})
			}
			t.Setenv("MUNSU_TASK", tc.task)
			t.Setenv("MUNSU_SEAT", tc.seat)
			code := r.run(tc.args...)
			got := r.out.String() + r.err.String()
			if code != tc.code || !strings.Contains(got, tc.want) {
				t.Errorf("exit %d, want %d and %q in %s", code, tc.code, tc.want, got)
			}
			// A seat's request wakes the watcher, which may be idling past its one-second step.
			if _, err := os.Stat(r.h.WatchWake()); (err == nil) != (tc.want == `"request":`) {
				t.Errorf("watch.wake after %s: %v", tc.name, err)
			}
		})
	}
}

func TestOpsGolden(t *testing.T) {
	for _, c := range []struct {
		name  string
		width int
		args  []string
	}{
		{"check-80.tty.golden", 80, []string{"check"}},
		{"gc-dry-run-80.tty.golden", 80, []string{"gc", "--dry-run", "--older", "24h"}},
		{"gc-80.tty.golden", 80, []string{"gc", "--older", "24h"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, true)
			r.a.width = c.width
			write(t, r.h.Config(), []byte(map[bool]string{true: "max_lode: 1\n", false: "{}\n"}[c.args[0] == "check"]))
			write(t, r.h.Harnesses("fake.yaml"), []byte("name: fake\nversion_cmd: [echo, \"1.0\"]\ncommand: [fakeagent]\nisolate: {argv: [--isolate]}\n"))
			for _, name := range []string{"fix.login.1700000000", "fix.docs.1700000100"} {
				id, _, _ := strings.Cut(name, ".1")
				write(t, taskdir.Dir(doneRec(t, r.h, name)).TaskYAML(), task.Task{ID: id})
			}
			write(t, taskdir.Dir(r.h.Done("fix.login.1700000000")).Seat("lead").Inbox()+"/m1", []byte("hi"))
			code := r.run(c.args...)
			if code != map[bool]int{true: 1}[c.args[0] == "check"] {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			if c.args[0] == "gc" && strings.Contains(r.out.String(), "would be removed too") != (c.args[1] == "--dry-run") {
				t.Errorf("the mail line does not follow gc's verb:\n%s", r.out.String())
			}
			golden(t, c.name, strings.ReplaceAll(r.out.String(), r.home, "$HOME"))
		})
	}
}

// assertFailedStreams: after a failed run stdout is empty or one JSON value, and stderr holds the error.
func assertFailedStreams(t *testing.T, r *rig, emptyOut bool) {
	t.Helper()
	var v, e map[string]any
	dec := json.NewDecoder(bytes.NewReader(r.out.Bytes()))
	if !emptyOut && (dec.Decode(&v) != nil || dec.More()) {
		t.Errorf("stdout is not one JSON value: %q", r.out.String())
	}
	if json.Unmarshal(r.err.Bytes(), &e) != nil || e["error"] == nil {
		t.Errorf("stderr holds no error: %q", r.err.String())
	}
}
