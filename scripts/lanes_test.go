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

// TestProdHealth runs prod-health.sh with stub ssh, df and du first on PATH under a temp HOME. The
// stub ssh logs "ok" for the one allowed argv and "bad" for any other. A list of "!" writes no list.
func TestProdHealth(t *testing.T) {
	const up = "jay-app Up 20 minutes (healthy)\napex-prod-gateway Up 20 minutes (healthy)\napex-prod-app Up 21 minutes (healthy)\n"
	for _, r := range []struct {
		name, list, out, rc, free string
		want                      int
		tokens                    []string
	}{
		{"all healthy", "", up + "jay-db Up 22 minutes (healthy)", "0", "100", 0, []string{"jay-app=healthy", "jay-db=healthy", "apex-prod-app=healthy", "disk_free=100GiB"}},
		{"ssh times out", "", "", "142", "100", 8, []string{"blocked", "timed out after 30s"}},
		{"free 14 GiB", "", up + "jay-db Up 22 minutes (healthy)", "0", "14", 1, []string{"disk_free=14GiB", "blocked", "disk low"}},
		{"free 15 GiB", "", up + "jay-db Up 22 minutes (healthy)", "0", "15", 0, []string{"jay-db=healthy", "disk_free=15GiB"}},
		{"list missing", "!", up, "0", "100", 2, []string{"blocked", "no production container list"}},
		{"list empty", "# none\n\n", up, "0", "100", 2, []string{"blocked", "names no container"}},
		{"list of one name", "jay-app\n", up, "0", "100", 0, []string{"jay-app=healthy", "disk_free=100GiB"}},
		{"bad container name", "jay/app\n", up, "0", "100", 2, []string{"blocked", "not a container name"}},
		{"good container name", "jay.app_2-x\n", "jay.app_2-x Up 1 hour (healthy)", "0", "100", 0, []string{"jay.app_2-x=healthy"}},
		{"unhealthy", "", up + "jay-db Up 22 minutes (unhealthy)", "0", "100", 1, []string{"jay-app=healthy", "jay-db=unhealthy"}},
		{"starting", "", up + "jay-db Up 5 seconds (health: starting)", "0", "100", 1, []string{"jay-db=starting"}},
		{"exited", "", up + "jay-db Exited (1) 3 minutes ago", "0", "100", 1, []string{"jay-db=exited"}},
		{"missing", "", up, "0", "100", 1, []string{"jay-app=healthy", "jay-db=missing"}},
		{"no healthcheck up", "jay-app\ncloudflared # no healthcheck\n", up + "cloudflared Up 21 minutes", "0", "100", 0, []string{"jay-app=healthy", "cloudflared=up"}},
		{"unlisted unhealthy", "", "jay-app Up 1 hour (healthy)\napex-prod-gateway Up 1 hour (unhealthy)\napex-prod-app Up 1 hour (healthy)\njay-db Up 1 hour (healthy)", "0", "100", 0, []string{"jay-db=healthy"}},
		{"ssh fails", "", "ssh: connect to host prod-vm port 22: Connection refused", "255", "100", 8, []string{"blocked", "exited 255", "Connection refused"}},
		{"gate refuses", "", "refused: verb not allowed", "1", "100", 8, []string{"blocked", "exited 1", "refused"}},
		{"empty output", "", "", "0", "100", 8, []string{"blocked", "no 'name status' line"}},
		{"duplicate listed name", "", up + "jay-db Up 22 minutes (unhealthy)\njay-db Up 22 minutes (healthy)", "0", "100", 1, []string{"jay-app=healthy", "jay-db=duplicate"}},
		{"df prints no count", "", up + "jay-db Up 22 minutes (healthy)", "0", "", 1, []string{"jay-db=healthy", "disk_free=?", "blocked"}},
		{"list names two on a line", "jay-app jay-db\n", up, "0", "100", 2, []string{"blocked", "more than one"}},
	} {
		t.Run(r.name, func(t *testing.T) {
			home, bin := t.TempDir(), t.TempDir()
			list := r.list
			if list == "" {
				list = "# prod\njay-app\njay-db\n\napex-prod-app\n"
			}
			if err := os.MkdirAll(filepath.Join(home, ".config", "munsu-lanes"), 0o700); err != nil {
				t.Fatal(err)
			}
			files := map[string]string{
				filepath.Join(home, ".config", "munsu-lanes", "prod-containers"): list,
				filepath.Join(bin, "du"): "#!/bin/sh\n",
				filepath.Join(bin, "ssh"): "#!/bin/sh\n[ \"$(printf '<%s>' \"$@\")\" = '<-o><BatchMode=yes><-o><ConnectTimeout=10><prod-vm><status>' ] || { echo bad >> \"$HOME/ssh.log\"; exit 99; }\n" +
					"echo ok >> \"$HOME/ssh.log\"\nprintf '%s' \"$STUB_OUT\"\nexit $STUB_RC\n",
				filepath.Join(bin, "df"): "#!/bin/sh\necho 'Filesystem 1G-blocks Used Available'\n[ -z \"$STUB_FREE\" ] || echo \"/dev/disk3s5 460 360 $STUB_FREE\"\n",
			}
			if list == "!" {
				delete(files, filepath.Join(home, ".config", "munsu-lanes", "prod-containers"))
			}
			for f, body := range files {
				if err := os.WriteFile(f, []byte(body), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			c := exec.Command("sh", "lanes/prod-health.sh", "t")
			c.Env = append(os.Environ(), "HOME="+home, "PATH="+bin+":"+os.Getenv("PATH"), "STUB_OUT="+r.out, "STUB_RC="+r.rc, "STUB_FREE="+r.free)
			out, err := c.CombinedOutput()
			calls, _ := os.ReadFile(filepath.Join(home, "ssh.log"))
			wantCalls := "ok\n"
			if r.want == 2 {
				wantCalls = ""
			}
			code := exitCode(t, err)
			if code != r.want || string(calls) != wantCalls || slices.ContainsFunc(r.tokens, func(tok string) bool { return !strings.Contains(string(out), tok) }) {
				t.Fatalf("exit %d, want %d; ssh calls %q, want %q; output %q, want %q", code, r.want, calls, wantCalls, out, r.tokens)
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
	"prod-health.sh": "case $1 in after*) exit ${STUB_AFTER:-0};; before*) exit ${STUB_BEFORE:-0};; esac\n",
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
// and on a throwaway repo: it exits non-zero whenever a lane it ran did, writes the e2e logs under
// ~/.paseo/reports/munsu/e2e/<sha7>-<tag> only when it ran e2e, and creates nothing on usage or an
// unknown commit. A row's args follow the checkout; "@" is the commit's full sha.
func TestChain(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("chain.sh is a zsh script and this host has no zsh")
	}
	all := []string{"LINUX EXIT=0", "TMUX EXIT=0", "HERDR EXIT=0", "GATE EXIT=0", "REX EXIT=0"}
	for _, r := range []struct {
		name, args, stub string
		want             int
		tokens           []string
		absent           string
	}{
		{"all lanes pass", "@ t", "STUB_BEFORE=0", 0, all, ""},
		{"production unhealthy before e2e", "@ t", "STUB_BEFORE=1", 8, []string{"LINUX EXIT=0", "PROD UNHEALTHY before e2e"}, "TMUX EXIT"},
		{"sha the checkout lacks", "0123456789abcdef0123456789abcdef01234567 t", "", 9, []string{"NO SUCH COMMIT"}, "LINUX EXIT"},
		{"tag with / or .. is refused", "@ ../x", "", 2, []string{"usage"}, "LINUX EXIT"},
		{"tag of letters and digits", "@ d22", "", 0, all, ""},
		{"two args", "@", "", 2, []string{"usage"}, "LINUX EXIT"},
		{"five args", "@ t e2e x", "", 2, []string{"usage"}, "LINUX EXIT"},
		{"linux fails", "@ t", "STUB_LINUX=1", 1, []string{"LINUX EXIT=1", "REX EXIT=0"}, ""},
		{"tmux fails", "@ t", "STUB_TMUX=1", 1, []string{"TMUX EXIT=1", "REX EXIT=0"}, ""},
		{"herdr fails", "@ t", "STUB_HERDR=1", 1, []string{"HERDR EXIT=1", "REX EXIT=0"}, ""},
		{"gate fails", "@ t", "STUB_GATE=1", 1, []string{"GATE EXIT=1", "REX EXIT=0"}, ""},
		{"rex fails", "@ t", "STUB_REX=1", 1, []string{"TMUX EXIT=0", "REX EXIT=1"}, ""},
		{"rex rc 0 without a PASS", "@ t", "STUB_REX=nopass", 1, []string{"TMUX EXIT=0", "REX EXIT=1"}, ""},
		{"production unhealthy after", "@ t", "STUB_AFTER=1", 8, append(all, "PROD UNHEALTHY after"), ""},
		{"e2e skips linux", "@ t e2e", "STUB_LINUX=1", 0, all[1:], "LINUX EXIT"},
		{"linux only fails", "@ t linux", "STUB_LINUX=1", 1, []string{"LINUX EXIT=1"}, "TMUX EXIT"},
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
			sha, words := git("rev-parse", "HEAD"), strings.Fields(r.args)
			if words[0] == "@" {
				words[0] = sha
			}
			c := exec.Command(zsh, append([]string{"-f", filepath.Join(lanes, "chain.sh"), repo}, words...)...)
			c.Env = env
			out, err := c.CombinedOutput()
			code := exitCode(t, err)
			if code != r.want || slices.ContainsFunc(r.tokens, func(tok string) bool { return !strings.Contains(string(out), tok) }) ||
				r.absent != "" && strings.Contains(string(out), r.absent) {
				t.Fatalf("exit %d, want %d; output %q, want %q and no %q", code, r.want, out, r.tokens, r.absent)
			}
			made, _ := os.ReadDir(home)
			_, paseo := os.Stat(filepath.Join(home, ".paseo"))
			ran := strings.Contains(string(out), "TMUX EXIT")
			if (paseo == nil) != ran || (code == 2 || code == 9) && len(made) != 0 {
				t.Fatalf("home holds %v (.paseo: %v) after a run that ran e2e %v", made, paseo, ran)
			}
			if ran {
				if _, err := os.Stat(filepath.Join(home, ".paseo", "reports", "munsu", "e2e", sha[:7]+"-"+words[1], "tmux.log")); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
