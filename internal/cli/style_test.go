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

// TestNoTask: a lead command on a task with no dir refuses with the no-task sentence in JSON
// and on a TTY; on a task that exists it gets past the task lock to a later check.
func TestNoTask(t *testing.T) {
	const noTask = "no task nosuch; start it with munsu start nosuch -m TEXT"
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
		{"spawn no task", []string{"spawn", "nosuch", "soldier"}, noTask},
		{"spawn a task", []string{"spawn", "fix.login", "nope"}, "layout solo has no role nope"},
		{"review no task", []string{"review", "nosuch"}, noTask},
		{"review a task", []string{"review", "fix.login"}, "reader role reviewer would run unfenced"},
		{"stop no task", []string{"stop", "nosuch"}, noTask},
		{"stop a task", []string{"stop", "fix.login", "--seat", "nosuch"}, "nosuch is not a seat of layout solo"},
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
}

// noTasks leaves the watcher no task to ring through the fake host.
func noTasks(t *testing.T, r *rig) {
	if err := os.RemoveAll(filepath.Join(r.home, ".munsu", "tasks")); err != nil {
		t.Fatal(err)
	}
}

func initOnce(t *testing.T, r *rig) {
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), store.Config{Labels: map[string]string{"lead": "general"},
		Defaults: store.Defaults{Host: "tmux", Worktree: "direct", Layout: "solo"}, Projects: map[string]store.Project{"app": {Path: "/src/app"}}})
}
