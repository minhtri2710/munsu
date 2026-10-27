package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"

	"github.com/minhtri2710/munsu/internal/store"
)

// TestNoTask: a lead command on a task with no dir refuses with the no-task sentence and its
// verb's step in JSON and on a TTY, and on a stray dir with doctor's step; on a task that exists
// it gets past the task lock to a later check.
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
		{"review a task", []string{"review", "fix.login"}, "reader role reviewer would run unfenced"},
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
				os.MkdirAll(r.tasks("half"), 0o700)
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

// TestPluginDoctorEmpty: plugin doctor that runs no check says whether no plugin is enabled,
// the named one is not, or the enabled ones have no doctor hook. p1 hooks only tick.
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
			d := filepath.Join(r.home, ".munsu", "plugins", "p1")
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), store.Config{Defaults: store.Defaults{Host: "tmux"}})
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

// reviewRepo points project app at a repo holding soldier-1's branch at a FAIL round's head,
// so munsu review fix.login reaches the round's reader opt-in.
func reviewRepo(t *testing.T, r *rig) {
	repo := t.TempDir()
	for _, a := range [][]string{{"init", "-q", "-b", "main"}, {"-c", "user.name=x", "-c", "user.email=x@x", "commit", "-q", "--allow-empty", "-m", "a"}, {"branch", "munsu/fix.login-soldier-1"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, a...)...).CombinedOutput(); err != nil {
			t.Fatal(string(out))
		}
	}
	out, _ := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	sha := strings.TrimSpace(string(out))
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), store.Config{Defaults: store.Defaults{Host: "tmux"}, Projects: map[string]store.Project{"app": {Path: repo}}})
	write(t, filepath.Join(r.home, ".munsu", "tasks", "fix.login", "round"), []byte("1 "+sha+" open\n1 "+sha+" FAIL\n"))
}

// TestStyleGolden pins the styled TTY lines of the task, seat and config commands.
func TestStyleGolden(t *testing.T) {
	t.Setenv("CLICOLOR_FORCE", "1")
	t.Setenv("COLORTERM", "truecolor")
	t.Setenv("TERM", "xterm-256color")
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, r *rig)
		args  []string
	}{
		{"release-none", nil, []string{"release", "fix.login/soldier-2"}},
		{"release-one", nil, []string{"release", "fix.login/soldier-1"}},
		{"done", reviewer, []string{"done", "PASS", "-m", "ok"}},
		{"status", seat, []string{"status", "-m", "ok"}},
		{"request", seat, []string{"spawn", "fix.login", "soldier"}},
		{"watch-held", lockWatch, []string{"watch", "--once"}},
		{"watch-once", noTasks, []string{"watch", "--once"}},
		{"init-wrote", nil, []string{"init", "--host", "tmux", "--worktree", "direct", "--layout", "solo"}},
		{"init-unchanged", initOnce, []string{"init", "--host", "tmux", "--worktree", "direct", "--layout", "solo"}},
		{"start-brief", nil, []string{"start", "t2", "--brief", "/nonexistent"}},
		{"init-plugin", nil, []string{"init", "--host", "tmux", "--worktree", "direct", "--layout", "solo", "--plugin", "nosuch"}},
		{"editor-missing", func(t *testing.T, _ *rig) { t.Setenv("VISUAL", "nosuch-editor") }, []string{"config", "edit", "--editor"}},
		{"layout-new", pinned, []string{"layout", "new", "team"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, true)
			r.fixture(t)
			t.Setenv("GIT_DIR", r.home)
			if c.setup != nil {
				c.setup(t, r)
			}
			r.run(c.args...)
			got := uuid.ReplaceAllString(r.out.String()+r.err.String(), "UUID")
			golden(t, "style-"+c.name+".golden", strings.ReplaceAll(got, r.home, "$HOME"))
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
	if err := os.MkdirAll(filepath.Join(r.home, ".munsu", "tasks", "fix.login", "seats", "reviewer-1.r1", "rw"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(r.home, ".munsu", "tasks", "fix.login", "seats", "reviewer-1.r1", "verdict")); err != nil {
		t.Fatal(err)
	}
}

func lockWatch(t *testing.T, r *rig) {
	lk, err := os.OpenFile(filepath.Join(r.home, ".munsu", "watch.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		err = syscall.Flock(int(lk.Fd()), syscall.LOCK_EX)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lk.Close() })
	write(t, filepath.Join(r.home, ".munsu", "watch.pid"), []byte("4242\n"))
}

// noTasks leaves the watcher no task to ring through the fake host.
func noTasks(t *testing.T, r *rig) {
	if err := os.RemoveAll(filepath.Join(r.home, ".munsu", "tasks")); err != nil {
		t.Fatal(err)
	}
}

// pinned gives solo's roles harnesses in config.yaml and opts project app in to run them unfenced.
func pinned(t *testing.T, r *rig) {
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), store.Config{Labels: map[string]string{"lead": "general"},
		Defaults: store.Defaults{Host: "tmux", Roles: map[string]store.Role{"soldier": {Harness: store.Names{"claude"}}, "reviewer": {Harness: store.Names{"pi"}}}},
		Projects: map[string]store.Project{"app": {Path: "/src/app", Fence: "off", FenceRoles: map[string]string{"reviewer": "off"}}}})
}

func initOnce(t *testing.T, r *rig) {
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), store.Config{Labels: map[string]string{"lead": "general"},
		Defaults: store.Defaults{Host: "tmux", Worktree: "direct", Layout: "solo"}, Projects: map[string]store.Project{"app": {Path: "/src/app"}}})
}
