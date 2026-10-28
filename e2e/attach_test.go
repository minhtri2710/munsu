package e2e

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
)

// TestAttachStdin: on tmux, attach refuses when stdin is no terminal (R-62), before it selects
// the seat's window, and attaches when stdin is a pty and stdout a pipe.
func TestAttachStdin(t *testing.T) {
	t.Parallel()
	present(t, "tmux")
	r := newRig(t, "tmux")
	for _, id := range []string{"att1", "att2"} {
		r.must("start", id, "-m", "a seat to attach to")
		r.waitFor(id+"/soldier-1 alive", 30*time.Second, func() bool {
			tk, _ := r.task(id)
			return len(tk.Seats) == 1 && tk.Seats[0].State == "alive"
		})
	}
	// Seats spawn with new-window -d, so att1's window stays current until something selects att2's.
	windowOf := func(tag string) string {
		for _, l := range strings.Split(r.tmux("-L", "munsu", "list-panes", "-a", "-F", "#{window_id} #{@munsu_seat}"), "\n") {
			if w, label, _ := strings.Cut(l, " "); label == tag {
				return w
			}
		}
		t.Fatalf("no window for %s\n%s", tag, r.evidence())
		return ""
	}
	current := func() string {
		return strings.TrimSpace(r.tmux("-L", "munsu", "display-message", "-p", "-t", "munsu:", "#{window_id}"))
	}
	first, target := windowOf("att1/soldier-1"), windowOf("att2/soldier-1")
	if current() != first {
		t.Fatalf("current window %s, want att1's %s", current(), first)
	}

	c := exec.Command(r.path("bin", "munsu"), "attach", "att2/soldier-1")
	c.Env, c.Dir = r.env, r.repo
	out, err := c.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("stdin /dev/null: %v, want exit 1\n%s", err, out)
	}
	want := "munsu attach on tmux needs a terminal; read the seat's screen with munsu ls att2/soldier-1"
	if exit.ExitCode() != 1 || !strings.Contains(string(out), want) || current() != first {
		t.Fatalf("stdin /dev/null: exit %d, window %s (att1's %s), want %q in:\n%s", exit.ExitCode(), current(), first, want, out)
	}

	bin := "'" + strings.ReplaceAll(r.path("bin", "munsu"), "'", `'\''`) + "'"
	line := fmt.Sprintf(`/bin/sh -c '{ "$0" attach "$1"; echo "munsu exit $?"; } 2>&1 | cat' %s att2/soldier-1`, bin)
	argv := []string{"-qec", line, "/dev/null"}
	if runtime.GOOS == "darwin" {
		argv = []string{"-q", "/dev/null", "/bin/sh", "-c", line}
	}
	c = exec.Command("script", argv...)
	c.Env, c.Dir = r.env, r.repo
	// An open, silent stdin: an EOF would reach the attached seat as a keystroke.
	in, hold, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	var pty bytes.Buffer
	c.Stdin, c.Stdout, c.Stderr = in, &pty, &pty
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	in.Close()
	exited := make(chan error, 1)
	go func() { exited <- c.Wait() }()
	t.Cleanup(func() { c.Process.Kill() })
	var client string
	r.waitFor("a client on the seat server", 10*time.Second, func() bool {
		client = strings.TrimSpace(r.tmux("-L", "munsu", "list-clients", "-F", "#{client_name}"))
		return client != ""
	})
	if current() != target {
		t.Fatalf("attached, window %s, want att2's %s", current(), target)
	}
	r.tmux("-L", "munsu", "detach-client", "-t", client)
	select {
	case err := <-exited:
		if err != nil || !strings.Contains(pty.String(), "munsu exit 0") {
			t.Fatalf("stdin a pty, stdout a pipe: script %v, want munsu exit 0 in:\n%s", err, pty.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("munsu attach did not exit within 10s of detach-client")
	}
}

// TestDashboardEndsHook: whether q or a closed terminal ends munsu dashboard while a key's
// action waits on a plugin hook, munsu exits and the hook is gone.
func TestDashboardEndsHook(t *testing.T) {
	t.Parallel()
	// Named as hosts names its subtests, so the tmux lane's -run '/^tmux$' runs the rows.
	t.Run("tmux", func(t *testing.T) {
		t.Parallel()
		present(t, "tmux")
		for _, tc := range []struct {
			name   string
			hangup bool
		}{{"q", false}, {"terminal closed", true}} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				r := newRig(t, "tmux")
				// Runs before newRig's end(root): it kills script, which this row starts, and munsu and
				// the hook, read from their own pid files, only while each is the process probed then.
				var c *exec.Cmd
				var held []pane.Ident
				t.Cleanup(func() {
					if c != nil && c.Process != nil {
						c.Process.Kill()
					}
					for _, id := range held {
						if state(id) == pane.Alive {
							syscall.Kill(id.PID, syscall.SIGKILL)
						}
					}
				})
				hold := func(pidFile string) pane.Ident {
					data, _ := os.ReadFile(pidFile)
					if pid, _ := strconv.Atoi(strings.TrimSpace(string(data))); pid > 0 {
						if id, err := pane.Probe(pid); err == nil {
							held = append(held, id)
							return id
						}
					}
					return pane.Ident{}
				}
				r.plugin()
				// The soldier's tree comes from the fake's worktree hook, which the restart's adoption
				// calls.
				solo, err := os.ReadFile("testdata/solo.yaml")
				if err != nil {
					t.Fatal(err)
				}
				r.write("h/.munsu/layouts/solo.yaml", strings.Replace(string(solo), "prompt: soldier.md}", "prompt: soldier.md, worktree: fake}", 1))
				r.must("harness", "verify", "fake", "--project", "app")
				r.must("start", "dash1", "-m", "a seat to restart")
				r.waitFor("dash1/soldier-1 alive", 30*time.Second, func() bool {
					tk, _ := r.task("dash1")
					return len(tk.Seats) == 1 && tk.Seats[0].State == "alive"
				})
				r.write("h/.munsu/plugins/fake/hang.worktree", "")

				quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
				line := "stty cols 120 rows 40; echo $$ > " + quote(r.path("dash.pid")) + "; exec " + quote(r.path("bin", "munsu")) + " dashboard"
				argv := []string{"-qec", line, "/dev/null"}
				if runtime.GOOS == "darwin" {
					argv = []string{"-q", "/dev/null", "/bin/sh", "-c", line}
				}
				c = exec.Command("script", argv...)
				c.Env, c.Dir = r.env, r.repo
				in, keys, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer keys.Close()
				screen, err := os.Create(r.path("dashboard.pty"))
				if err != nil {
					t.Fatal(err)
				}
				defer screen.Close()
				c.Stdin, c.Stdout, c.Stderr = in, screen, screen
				// Caught here, SIGHUP starts at its default in munsu even when this run inherited it
				// ignored.
				hup := make(chan os.Signal, 1)
				signal.Notify(hup, syscall.SIGHUP)
				defer signal.Stop(hup)
				if err := c.Start(); err != nil {
					t.Fatal(err)
				}
				in.Close()
				go c.Wait()
				shows := func(what string) func() bool {
					return func() bool {
						data, _ := os.ReadFile(r.path("dashboard.pty"))
						return bytes.Contains(data, []byte(what))
					}
				}
				r.waitFor("the dashboard showing dash1/soldier-1", 10*time.Second, shows("soldier-1"))
				dash := hold(r.path("dash.pid"))
				if dash.PID == 0 {
					t.Fatal("munsu dashboard's pid is unread or gone")
				}
				keys.WriteString("R")
				r.waitFor("the restart confirm", 10*time.Second, shows("restart dash1/soldier-1?"))
				keys.WriteString("y")
				var hook pane.Ident
				r.waitFor("the hung worktree hook's pid", 30*time.Second, func() bool {
					hook = hold(r.path("h", ".munsu", "plugins", "fake", "pid"))
					return hook.PID > 0
				})
				// Killing script closes the pty, which sends SIGHUP to munsu, its session leader.
				if tc.hangup {
					c.Process.Kill()
				} else {
					keys.WriteString("q")
				}
				for end := time.Now().Add(10 * time.Second); state(dash) != pane.Dead || state(hook) != pane.Dead; time.Sleep(50 * time.Millisecond) {
					if time.Now().After(end) {
						t.Fatalf("10s after %s, munsu dashboard %d dead: %t, the worktree hook %d dead: %t", tc.name,
							dash.PID, state(dash) == pane.Dead, hook.PID, state(hook) == pane.Dead)
					}
				}
			})
		}
	})
}
