package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

func TestNoTask(t *testing.T) {
	const noTask = "no task nosuch; list the tasks with munsu ls"
	const stray = "/tasks/half is not a task; munsu doctor names the step"
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"hold no task", []string{"hold", "nosuch/soldier-1"}, noTask},
		{"hold a task", []string{"hold", "fix.login/soldier-1"}, ""},
		{"release no task", []string{"release", "nosuch/soldier-1"}, noTask},
		{"release a task", []string{"release", "fix.login/soldier-1"}, ""},
		{"restart no task", []string{"restart", "nosuch/soldier-1", "--harness", "nope"}, noTask},
		{"restart a task", []string{"restart", "fix.login/soldier-1", "--harness", "nope"}, "harness nope is not in role soldier's list"},
		{"spawn no task", []string{"spawn", "nosuch", "soldier"}, "no task nosuch; start it first with munsu start nosuch -m TEXT, then spawn into it"},
		{"spawn a task", []string{"spawn", "fix.login", "nope"}, "layout solo has no role nope, and none of its roles can be spawned: a spawned role is a write role that does not hand in"},
		{"review no task", []string{"review", "nosuch"}, noTask},
		{"review a task", []string{"review", "fix.login"}, "seat fix.login/reviewer-1.r2: role reviewer has no harness"},
		{"stop no task", []string{"stop", "nosuch"}, "no task nosuch, so there is nothing to stop; list the tasks with munsu ls"},
		{"stop --seat no task", []string{"stop", "nosuch", "--seat", "soldier-2"}, "no task nosuch, so there is nothing to stop; list the tasks with munsu ls"},
		{"stop a task", []string{"stop", "fix.login", "--seat", "nosuch"}, "nosuch is not a seat of layout solo"},
		{"stop a stray", []string{"stop", "half"}, stray},
		{"ls a stray", []string{"ls", "half"}, stray},
		{"inbox a stray", []string{"inbox", "half"}, stray},
		{"restart a stray, under its flock", []string{"restart", "half/soldier-1"}, stray},
	} {
		for _, tty := range []bool{false, true} {
			name := c.name + " json"
			if tty {
				name = c.name + " tty"
			}
			t.Run(name, func(t *testing.T) {
				r := newRig(t, tty)
				r.fixture(t)
				reviewRepo(t, r)
				os.MkdirAll(r.h.Tasks("half"), 0o700)
				want := 0
				if c.want != "" {
					want = 1
				}
				if code, got := r.run(c.args...), r.err.String(); code != want || !strings.Contains(got, c.want) {
					t.Errorf("exit %d, want %d and %q in %s", code, want, c.want, got)
				}
			})
		}
	}
}

func TestPluginDoctorEmpty(t *testing.T) {
	for _, c := range []struct {
		name   string
		enable bool
		args   []string
		want   string
	}{
		{"none enabled", false, []string{"plugin", "doctor"}, "no plugins enabled"},
		{"enabled without doctor", true, []string{"plugin", "doctor"}, "no enabled plugin has a doctor check"},
		{"named enabled without doctor", true, []string{"plugin", "doctor", "p1"}, "plugin p1 has no doctor check"},
		{"named not enabled", true, []string{"plugin", "doctor", "p9"}, "plugin p9 is not enabled"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, true)
			d := r.h.Plugins("p1")
			write(t, r.h.Config(), config.Config{Defaults: config.Defaults{Host: "tmux"}})
			write(t, filepath.Join(d, "plugin.yaml"), []byte("name: p1\nversion: 1\nexec: run\nhooks: [tick]\nplatforms: [darwin, linux]\n"))
			write(t, filepath.Join(d, "run"), []byte("#!/bin/sh\necho '{\"ok\": true}'\n"))
			if c.enable {
				if code := r.run("plugin", "enable", "p1"); code != 0 {
					t.Fatalf("enable: exit %d %s", code, r.err.String())
				}
			}
			if code, got := r.run(c.args...), r.out.String(); code != 0 || got != c.want+"\n" {
				t.Errorf("exit %d, got %q, want %q", code, got, c.want+"\n")
			}
		})
	}
}

func reviewRepo(t *testing.T, r *rig) {
	repo := t.TempDir()
	for _, a := range [][]string{{"init", "-q", "-b", "main"}, {"-c", "user.name=x", "-c", "user.email=x@x", "commit", "-q", "--allow-empty", "-m", "a"}, {"branch", "munsu/fix.login-soldier-1"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, a...)...).CombinedOutput(); err != nil {
			t.Fatal(string(out))
		}
	}
	out, _ := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	sha := strings.TrimSpace(string(out))
	write(t, r.h.Config(), config.Config{Defaults: config.Defaults{Host: "tmux"}, Projects: map[string]config.Project{"app": {Path: repo}}})
	writeRounds(t, r.h.Tasks("fix.login"), round(1, sha, taskdir.RoundFail))
}

func TestStyleGolden(t *testing.T) {
	t.Setenv("CLICOLOR_FORCE", "1")
	t.Setenv("COLORTERM", "truecolor")
	t.Setenv("TERM", "xterm-256color")
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, r *rig)
		args  []string
		code  int
		want  []string
	}{
		{"release-none", nil, []string{"release", "fix.login/soldier-2"}, 0, []string{"fix.login/soldier-2", "no held messages"}},
		{"release-one", nil, []string{"release", "fix.login/soldier-1"}, 0, []string{"fix.login/soldier-1", "released", "1 held message"}},
		{"done", reviewer, []string{"done", "PASS", "-m", "ok"}, 0, []string{"handed in"}},
		{"status", seat, []string{"status", "-m", "ok"}, 0, nil},
		{"request", seat, []string{"spawn", "fix.login", "soldier"}, 0, []string{"request", "UUID.yaml", "sent", "munsu inbox --wait"}},
		{"watch-held", lockWatch, []string{"watch", "--once"}, 0, []string{"watcher pid 4242", "watch.lock", "no pass ran"}},
		{"watch-once", noTasks, []string{"watch", "--once"}, 0, []string{"watcher ran one pass"}},
		{"init-wrote", nil, []string{"init", "--host", "tmux", "--worktree", "direct", "--layout", "solo"}, 0, nil},
		{"init-unchanged", initOnce, []string{"init", "--host", "tmux", "--worktree", "direct", "--layout", "solo"}, 0, []string{"config", "$HOME/.munsu/config.yaml", "nothing changed", "munsu service install"}},
		{"start-brief", nil, []string{"start", "t2", "--brief", "/nonexistent"}, 1, nil},
		{"init-plugin", nil, []string{"init", "--host", "tmux", "--worktree", "direct", "--layout", "solo", "--plugin", "nosuch"}, 1, []string{"ERROR", "plugin nosuch is not installed", "munsu plugin enable nosuch", "munsu init --help"}},
		{"editor-missing", func(t *testing.T, _ *rig) { t.Setenv("VISUAL", "nosuch-editor") }, []string{"config", "edit", "--editor"}, 1, []string{"ERROR", "editor nosuch-editor is not installed", "munsu config edit --help"}},
		{"layout-new", pinned, []string{"layout", "new", "team"}, 0, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, true)
			r.fixture(t)
			t.Setenv("GIT_DIR", r.home)
			if c.setup != nil {
				c.setup(t, r)
			}
			code := r.run(c.args...)
			got := uuid.ReplaceAllString(strings.ReplaceAll(r.out.String()+r.err.String(), r.home, "$HOME"), "UUID")
			if code != c.code {
				t.Errorf("exit %d, want %d: %s", code, c.code, got)
			}
			if c.want == nil {
				golden(t, "style-"+c.name+".golden", got)
				return
			}
			if !strings.Contains(got, "\x1b[") {
				t.Errorf("output carries no ANSI style: %q", got)
			}
			for _, k := range c.want {
				if !strings.Contains(got, k) {
					t.Errorf("output lacks %q: %q", k, got)
				}
			}
		})
	}
}

var uuid = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

func seat(t *testing.T, _ *rig) {
	t.Setenv("MUNSU_TASK", "fix.login")
	t.Setenv("MUNSU_SEAT", "soldier-1")
}

func reviewer(t *testing.T, r *rig) {
	t.Setenv("MUNSU_TASK", "fix.login")
	t.Setenv("MUNSU_SEAT", "reviewer-1.r1")
	if err := os.MkdirAll(r.h.Tasks("fix.login", "seats", "reviewer-1.r1", "rw"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(taskdir.Dir(r.h.Tasks("fix.login")).Seat("reviewer-1.r1").Verdict()); err != nil {
		t.Fatal(err)
	}
}

func lockWatch(t *testing.T, r *rig) {
	write(t, r.h.WatchPID(), []byte("4242\n"))
}

func noTasks(t *testing.T, r *rig) {
	store.Unflock(r.lock)
	if err := os.RemoveAll(r.h.Tasks()); err != nil {
		t.Fatal(err)
	}
}

func pinned(t *testing.T, r *rig) {
	write(t, r.h.Config(), config.Config{Labels: map[string]string{"lead": "general"},
		Defaults: config.Defaults{Host: "tmux", Roles: map[string]config.Role{"soldier": {Harness: config.Names{"claude"}}, "reviewer": {Harness: config.Names{"pi"}}}},
		Projects: map[string]config.Project{"app": {Path: "/src/app"}}})
}

func initOnce(t *testing.T, r *rig) {
	write(t, r.h.Config(), config.Config{Labels: map[string]string{"lead": "general"},
		Defaults: config.Defaults{Host: "tmux", Worktree: "direct", Layout: "solo"}, Projects: map[string]config.Project{"app": {Path: "/src/app"}}})
}
