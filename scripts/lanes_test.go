package scripts

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRexVerdict(t *testing.T) {
	for _, r := range []struct {
		name, rc, log string
		want          int
		token         string
	}{
		{"pass", "0", "=== RUN   TestRexLive\n--- PASS: TestRexLive (2.89s)\nPASS\n", 0, "REX EXIT=0"},
		{"skip with go test rc 0", "0", "=== RUN   TestRexLive\n--- SKIP: TestRexLive (0.00s)\nPASS\n", 1, "did not PASS"},
		{"no test ran", "0", "testing: warning: no tests to run\nPASS\n", 1, "did not PASS"},
		{"fail", "1", "--- FAIL: TestRexLive (0.10s)\nFAIL\n", 1, "REX EXIT=1"},
	} {
		t.Run(r.name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "rex.log")
			if err := os.WriteFile(log, []byte(r.log), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command("sh", "lanes/rex-verdict.sh", r.rc, log).CombinedOutput()
			if code := exitCode(t, err); code != r.want || !strings.Contains(string(out), r.token) {
				t.Fatalf("exit %d, want %d; output %q lacks %q", code, r.want, out, r.token)
			}
		})
	}
}

func exitCode(t *testing.T, err error) int {
	t.Helper()
	if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
		return ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return 0
}

// chainStubs replace every external call chain.sh makes: the linux lane, production health, the
// snapshot sweep, and go, whose rc each row picks per selection.
var chainStubs = map[string]string{
	"linux.sh":       "exit ${STUB_LINUX:-0}\n",
	"prod-health.sh": "case $1 in after*) exit ${STUB_AFTER:-0};; esac\n",
	"snap-sweep.sh":  ":\n",
	"bin/go": `case $E2E_HOSTS in
tmux) exit ${STUB_TMUX:-0};;
herdr) exit ${STUB_HERDR:-0};;
rex) [ "${STUB_REX:-0}" = 0 ] && echo '--- PASS: TestRexLive (1.00s)'; [ "${STUB_REX:-0}" = nopass ] && exit 0; exit ${STUB_REX:-0};;
*) exit ${STUB_GATE:-0};;
esac
`,
}

// TestChain runs chain.sh from a copy of lanes/ whose external calls are stubs, under a temp HOME
// and on a throwaway repo: it exits non-zero whenever a lane it ran did.
func TestChain(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("chain.sh is a zsh script and this host has no zsh")
	}
	all := []string{"LINUX EXIT=0", "TMUX EXIT=0", "HERDR EXIT=0", "GATE EXIT=0", "REX EXIT=0"}
	for _, r := range []struct {
		name, only, stub string
		want             int
		tokens           []string
		absent           string
	}{
		{"all lanes pass", "", "STUB_LINUX=0", 0, all, ""},
		{"linux fails", "", "STUB_LINUX=1", 1, []string{"LINUX EXIT=1", "REX EXIT=0"}, ""},
		{"tmux fails", "", "STUB_TMUX=1", 1, []string{"TMUX EXIT=1", "REX EXIT=0"}, ""},
		{"herdr fails", "", "STUB_HERDR=1", 1, []string{"HERDR EXIT=1", "REX EXIT=0"}, ""},
		{"gate fails", "", "STUB_GATE=1", 1, []string{"GATE EXIT=1", "REX EXIT=0"}, ""},
		{"rex fails", "", "STUB_REX=1", 1, []string{"TMUX EXIT=0", "REX EXIT=1"}, ""},
		{"rex rc 0 without a PASS", "", "STUB_REX=nopass", 1, []string{"TMUX EXIT=0", "REX EXIT=1"}, ""},
		{"production unhealthy after", "", "STUB_AFTER=1", 8, append(all, "PROD UNHEALTHY after"), ""},
		{"e2e skips linux", "e2e", "STUB_LINUX=1", 0, all[1:], "LINUX EXIT"},
		{"linux only fails", "linux", "STUB_LINUX=1", 1, []string{"LINUX EXIT=1"}, "TMUX EXIT"},
	} {
		t.Run(r.name, func(t *testing.T) {
			dir, home, repo := t.TempDir(), t.TempDir(), t.TempDir()
			lanes := filepath.Join(dir, "lanes")
			for _, f := range []string{"chain.sh", "rex-verdict.sh"} {
				data, err := os.ReadFile(filepath.Join("lanes", f))
				if err == nil {
					err = os.MkdirAll(filepath.Join(lanes, "bin"), 0o700)
				}
				if err == nil {
					err = os.WriteFile(filepath.Join(lanes, f), data, 0o700)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			for f, body := range chainStubs {
				if err := os.WriteFile(filepath.Join(lanes, f), []byte("#!/bin/sh\n"+body), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			env := append(os.Environ(), "HOME="+home, "PATH="+filepath.Join(lanes, "bin")+":"+os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "E2E_HOSTS=", r.stub)
			git := func(args ...string) string {
				c := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
				c.Env = env
				out, err := c.Output()
				if err != nil {
					t.Fatalf("git %v: %v", args, err)
				}
				return strings.TrimSpace(string(out))
			}
			git("init", "-q")
			git("commit", "-q", "--allow-empty", "-m", "x")
			args := []string{"-f", filepath.Join(lanes, "chain.sh"), repo, git("rev-parse", "HEAD"), "t"}
			if r.only != "" {
				args = append(args, r.only)
			}
			c := exec.Command(zsh, args...)
			c.Env = env
			out, err := c.CombinedOutput()
			code := exitCode(t, err)
			if code != r.want || slices.ContainsFunc(r.tokens, func(tok string) bool { return !strings.Contains(string(out), tok) }) ||
				r.absent != "" && strings.Contains(string(out), r.absent) {
				t.Fatalf("exit %d, want %d; output %q, want %q and no %q", code, r.want, out, r.tokens, r.absent)
			}
		})
	}
}
