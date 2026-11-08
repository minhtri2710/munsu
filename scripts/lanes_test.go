package scripts

import (
	"cmp"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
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
// stub ssh logs "ok" for the one allowed argv and "bad" for any other. A list of "!" writes no
// list.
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

// chainStubs replace every external call chain.sh makes: the linux lane, which keeps a copy of the
// snapshot's .holder, production health, the snapshot sweep, ps, whose lstart has $LC_ALL and $TZ
// appended unless they are C and UTC0, and go, which prints its args and whether TMUX and
// REX_SESSION reach it, and whose rc each row picks per selection.
var chainStubs = map[string]string{
	"linux.sh":       "cp .holder \"$HOME/holder\"; exit ${STUB_LINUX:-0}\n",
	"bin/ps":         "[ \"$LC_ALL/$TZ\" = C/UTC0 ] && echo 'Mon Nov  2 10:00:00 2026' || echo \"Mon Nov  2 10:00:00 2026 $LC_ALL $TZ\"\n",
	"prod-health.sh": "case $1 in after*) exit ${STUB_AFTER:-0};; before*) exit ${STUB_BEFORE:-0};; esac\n",
	"snap-sweep.sh":  ":\n",
	"bin/go": `echo "go $* TMUX=${TMUX-unset} REX_SESSION=${REX_SESSION-unset}"
case $E2E_HOSTS in
tmux) exit ${STUB_TMUX:-0};;
herdr) exit ${STUB_HERDR:-0};;
rex) [ "${STUB_REX:-0}" = 0 ] && echo '--- PASS: TestRexLive (1.00s)'; [ "${STUB_REX:-0}" = nopass ] && exit 0; exit ${STUB_REX:-0};;
*) exit ${STUB_GATE:-0};;
esac
`,
}

// TestChain runs chain.sh from a copy of lanes/ whose external calls are stubs, under a temp HOME,
// LC_ALL=en_US.UTF-8 TZ=ICT-7 and on a throwaway repo: it exits non-zero whenever a lane it ran
// did, writes the e2e logs under ~/.paseo/reports/munsu/e2e/<sha7>-<tag> only when it ran e2e,
// creates nothing on usage or an unknown commit, and a run of the linux lane sees the snapshot's
// holder record as chain.sh's pid and its lstart in the C, UTC0 form. A row's args follow the
// checkout; "@" is the commit's full sha. First, each name in e2e-select.sh's lists, each ^(A|B)$,
// is a top-level test of ../e2e in exactly one of herdr, gate and rex, and a gate or rex test is
// also in skip: so a skipped test runs in its own list, and a test runs twice only as its tmux
// and herdr subtests.
func TestChain(t *testing.T) {
	t.Run("e2e selections", func(t *testing.T) {
		src, err := filepath.Glob("../e2e/*_test.go")
		tests := map[string]bool{}
		for _, f := range src {
			data, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range regexp.MustCompile(`(?m)^func (Test\w+)\(t \*testing\.T\)`).FindAllStringSubmatch(string(data), -1) {
				tests[m[1]] = true
			}
		}
		out, err2 := exec.Command("sh", "-c", `. lanes/e2e-select.sh && echo "$E2E_SKIP $E2E_HERDR $E2E_GATE $E2E_REX"`).Output()
		lists := strings.Fields(string(out))
		if err != nil || err2 != nil || len(tests) == 0 || len(lists) != 4 {
			t.Fatalf("e2e tests %v (%v); lists %q (%v)", tests, err, out, err2)
		}
		in := map[string][]string{}
		for i, l := range lists {
			body, ok := strings.CutPrefix(l, "^(")
			body, ok2 := strings.CutSuffix(body, ")$")
			if !ok || !ok2 {
				t.Fatalf("list %q is not ^(A|B)$", l)
			}
			for _, n := range strings.Split(body, "|") {
				in[n] = append(in[n], []string{"skip", "herdr", "gate", "rex"}[i])
			}
		}
		for n, l := range in {
			skip, owners := slices.Contains(l, "skip"), len(l)
			if skip {
				owners--
			}
			if !tests[n] || owners != 1 || (slices.Contains(l, "gate") || slices.Contains(l, "rex")) && !skip {
				t.Errorf("%s (a test of ../e2e: %v) is in %v; want one of herdr, gate, rex, and skip for gate and rex", n, tests[n], l)
			}
		}
	})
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
		{"tag with / is refused", "@ ../x", "", 2, []string{"usage"}, "LINUX EXIT"},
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
			for _, f := range []string{"chain.sh", "rex-verdict.sh", "e2e-select.sh", "lib.sh"} {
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
			env := append(os.Environ(), "HOME="+home, "PATH="+filepath.Join(lanes, "bin")+":"+os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "E2E_HOSTS=", "LC_ALL=en_US.UTF-8", "TZ=ICT-7", "TMUX=t", "REX_SESSION=r", r.stub)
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
			// sha.txt prints each selection's line as run: the shell takes the quotes off the
			// lists.
			for f, tok := range map[string]string{"sha.txt": "-run '/^tmux$' -skip '^(TestHerdrLive|", "tmux.log": "-run /^tmux$ -skip ^(TestHerdrLive|",
				"herdr.log": "-skip /^tmux$ -v ./e2e/ TMUX=unset REX_SESSION=r", "rex.log": "-run ^(TestRexLive)$ -v ./e2e/ TMUX=unset REX_SESSION=unset"} {
				if data, _ := os.ReadFile(filepath.Join(home, ".paseo", "reports", "munsu", "e2e", sha[:7]+"-"+cmp.Or(words[1:]...), f)); ran && !strings.Contains(string(data), tok) {
					t.Fatalf("%s %q lacks %q", f, data, tok)
				}
			}
			if rec, _ := os.ReadFile(filepath.Join(home, "holder")); strings.Contains(string(out), "LINUX EXIT") && string(rec) != strconv.Itoa(c.Process.Pid)+"\tMon Nov  2 10:00:00 2026\n" {
				t.Fatalf("snapshot holder %q, want chain.sh's pid %d and the C, UTC0 lstart", rec, c.Process.Pid)
			}
		})
	}
}

// put writes each file, its dirs first, executable.
func put(t *testing.T, files map[string]string) {
	t.Helper()
	for f, body := range files {
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

// TestSnapSweep runs snap-sweep.sh under LC_ALL=en_US.UTF-8 TZ=ICT-7 and a temp HOME with a stub ps
// that answers every lstart with STUB_LSTART, with $LC_ALL and $TZ appended unless they are C and
// UTC0, the form chain.sh writes: a snapshot goes only when its .holder, a file in a real dir,
// names a numeric pid whose start time is not the recorded one.
func TestSnapSweep(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("snap-sweep.sh is a zsh script and this host has no zsh")
	}
	const start = "Mon Nov  2 10:00:00 2026"
	for _, r := range []struct {
		name, dir, holder, kind, lstart string
		swept                           bool
	}{
		{"holder gone", "munsu-snap.a1", "4100001\t" + start, "", "", true},
		{"holder live", "munsu-snap.a1", "4100001\t" + start, "", start, false},
		{"no holder", "munsu-snap.a1", "", "", "", false},
		{"unreadable holder", "munsu-snap.a1", "4100001\t" + start, "unreadable", "", false},
		{"pid not numeric", "munsu-snap.a1", "41x\t" + start, "", "", false},
		{"dir is a symlink", "munsu-snap.a1", "4100001\t" + start, "dirlink", "", false},
		{"holder is a symlink", "munsu-snap.a1", "4100001\t" + start, "holderlink", "", false},
		{"name with no suffix", "munsu-snap.", "4100001\t" + start, "", "", false},
	} {
		t.Run(r.name, func(t *testing.T) {
			if r.kind == "unreadable" && os.Geteuid() == 0 {
				t.Skip("root reads a mode 000 file")
			}
			var err error
			home, bin, outside := t.TempDir(), t.TempDir(), t.TempDir()
			d, real := filepath.Join(home, ".cache", r.dir), filepath.Join(home, ".cache", r.dir)
			if r.kind == "dirlink" {
				real = filepath.Join(outside, "snap")
			}
			put(t, map[string]string{filepath.Join(bin, "ps"): "#!/bin/sh\n[ \"$LC_ALL/$TZ\" = C/UTC0 ] && echo \"$STUB_LSTART\" || echo \"$STUB_LSTART $LC_ALL $TZ\"\n", filepath.Join(real, "x"): "", filepath.Join(home, ".cache", ".keep"): ""})
			if r.holder != "" {
				rec := filepath.Join(real, ".holder")
				if r.kind == "holderlink" {
					rec = filepath.Join(outside, "holder")
				}
				put(t, map[string]string{rec: r.holder + "\n"})
				if r.kind == "holderlink" {
					err = os.Symlink(rec, filepath.Join(real, ".holder"))
				}
				if r.kind == "unreadable" {
					err = os.Chmod(rec, 0)
				}
			}
			if r.kind == "dirlink" && err == nil {
				err = os.Symlink(real, d)
			}
			if err != nil {
				t.Fatal(err)
			}
			c := exec.Command(zsh, "-f", "lanes/snap-sweep.sh")
			c.Env = append(os.Environ(), "HOME="+home, "PATH="+bin+":"+os.Getenv("PATH"), "LC_ALL=en_US.UTF-8", "TZ=ICT-7", "STUB_LSTART="+r.lstart)
			out, err := c.CombinedOutput()
			_, gone := os.Lstat(d)
			_, realGone := os.Stat(filepath.Join(real, "x"))
			if code := exitCode(t, err); code != 0 || (gone != nil) != r.swept || (realGone != nil) != r.swept || r.swept != strings.Contains(string(out), "swept") {
				t.Fatalf("exit %d; %s gone %v, its content gone %v, want %v; output %q", code, d, gone != nil, realGone != nil, r.swept, out)
			}
		})
	}
}

// TestDarwinWrap runs darwin-wrap.pl sweep under a temp HOME, LC_ALL=fr_FR.UTF-8 and TZ=ICT-7 (ps
// prints another lstart under either than under C and UTC0, the form of every record), with stub
// tmux, herdr and go in ~/munsu-lanes/bin, against run dirs ~/munsu-lanes/r/<id> and temp dirs
// <DARWIN_USER_TEMP_DIR>m.<n> this test makes, with the real /bin/ps on processes it starts. A run
// whose wrapper is gone is torn down and removed; a live perl wrapper is ended first; a pid with
// the wrapper's start time that is not perl stops the sweep (exit 3). remove() takes only real dirs
// of a valid id, and teardown ends the servers of an e2e root, and runs the e2e suite's sweep, only
// when the root's owner record (the e2e suite's own format, scripts/testdata/e2e-owner.yaml) names
// a test binary under the run's TMPDIR. n is 41 and this process's pid in 8 digits, past any lane
// run's m.<pid> (macOS pids end at 99999); the sweep acts on every m.*, so the test holds a lock
// while it runs, and under it an m.41xxxxxxxx is a killed test's and removed, while any other m.*
// is a lane run's and skips it.
func TestDarwinWrap(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-wrap.pl needs getconf DARWIN_USER_TEMP_DIR")
	}
	o, err := exec.Command("/usr/bin/getconf", "DARWIN_USER_TEMP_DIR").Output()
	if err != nil {
		t.Fatal(err)
	}
	ut := strings.TrimSpace(string(o))
	lock, err := os.OpenFile(ut+"munsu-darwin-wrap-test.lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		t.Cleanup(func() { lock.Close() })
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
	}
	if err != nil {
		t.Fatal(err)
	}
	m, _ := filepath.Glob(ut + "m.*")
	for _, d := range m {
		if k, err := strconv.Atoi(strings.TrimPrefix(d, ut+"m.")); err != nil || k < 4100000000 || k > 4199999999 {
			t.Skipf("%s holds lane temp dirs %v, which a sweep would act on", ut, m)
		}
	}
	for _, d := range m {
		t.Logf("removing %s, left by a killed TestDarwinWrap", d)
		if err := os.RemoveAll(d); err != nil {
			t.Fatal(err)
		}
	}
	n := strconv.Itoa(4100000000 + os.Getpid())
	id := "abcdef1-" + n
	golden, err := os.ReadFile(filepath.Join("testdata", "e2e-owner.yaml"))
	if err != nil || !strings.Contains(string(golden), "\nprogram: /TMPDIR/") {
		t.Fatalf("testdata/e2e-owner.yaml lacks a program line under /TMPDIR/: %v", err)
	}
	lstart := func(pid int) string {
		c := exec.Command("/bin/ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
		c.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC0")
		out, err := c.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSuffix(string(out), "\n")
	}
	for _, r := range []struct {
		name, run, tmp, wrapper, root string
		want                          int
		removed                       string
	}{
		{"wrapper gone", "dir", "dir", "gone", "", 0, "run tmp"},
		{"run dir with a bad name", "bad", "", "gone", "", 0, ""},
		{"run dir is a symlink", "link", "", "gone", "", 0, ""},
		{"temp dir is a symlink", "dir", "link", "gone", "", 0, "run"},
		{"temp dir alone, its record maps back", "", "dir", "gone", "", 0, "tmp"},
		{"temp dir alone, its record names another run", "", "other", "gone", "", 0, ""},
		{"wrapper live", "dir", "dir", "perl", "", 0, "run tmp"},
		{"wrapper's pid and start, not perl", "dir", "dir", "sleep", "", 3, ""},
		{"e2e root of the run", "dir", "dir", "gone", "run", 0, "run tmp"},
		{"e2e root another process made", "dir", "dir", "gone", "other", 0, "run tmp"},
	} {
		t.Run(r.name, func(t *testing.T) {
			var err error
			home, outside := t.TempDir(), t.TempDir()
			L := filepath.Join(home, "munsu-lanes")
			runDir, tmp := filepath.Join(L, "r", id), ut+"m."+n
			if r.run == "bad" {
				runDir = filepath.Join(L, "r", "abcdef1")
			}
			put(t, map[string]string{
				filepath.Join(L, "bin", "tmux"):  "#!/bin/sh\necho \"tmux $*\" >> \"$HOME/calls\"\n",
				filepath.Join(L, "bin", "herdr"): "#!/bin/sh\necho \"herdr $HERDR_SOCKET_PATH $*\" >> \"$HOME/calls\"\n",
				filepath.Join(L, "bin", "go"):    "#!/bin/sh\necho \"go $*\" >> '" + filepath.Join(home, "calls") + "'\n",
			})
			var w, ws string
			var done chan struct{}
			switch r.wrapper {
			case "gone":
				c := exec.Command("true")
				if err := c.Run(); err != nil {
					t.Fatal(err)
				}
				w, ws = strconv.Itoa(c.Process.Pid), "Thu Jan  1 00:00:00 1970"
			default:
				c := exec.Command("sleep", "120")
				if r.wrapper == "perl" {
					c = exec.Command("/usr/bin/perl", "-e", "sleep 120")
				}
				if err := c.Start(); err != nil {
					t.Fatal(err)
				}
				done = make(chan struct{})
				go func() { c.Wait(); close(done) }()
				t.Cleanup(func() { c.Process.Kill(); <-done })
				w, ws = strconv.Itoa(c.Process.Pid), lstart(c.Process.Pid)
			}
			runReal, tmpReal := runDir, tmp
			if r.run == "link" {
				runReal = filepath.Join(outside, "run")
			}
			if r.tmp == "link" {
				tmpReal = filepath.Join(outside, "tmp")
			}
			files := map[string]string{filepath.Join(L, "r", ".keep"): ""}
			if r.run != "" {
				files[filepath.Join(runReal, "wrapper")] = w + "\t" + ws + "\n"
			}
			if r.tmp != "" {
				runner := id
				if r.tmp == "other" {
					runner = "abcdef1-4100000000"
				}
				files[filepath.Join(tmpReal, ".runner")] = w + "\t" + ws + "\t" + runner + "\n"
			}
			put(t, files)
			t.Cleanup(func() { os.RemoveAll(tmp) })
			if r.run == "link" {
				err = os.Symlink(runReal, runDir)
			}
			if r.tmp == "link" && err == nil {
				err = os.Symlink(tmpReal, tmp)
			}
			if err != nil {
				t.Fatal(err)
			}
			var socks []string
			if r.root != "" {
				before, _ := filepath.Glob("/tmp/munsu-e2e.*")
				put(t, map[string]string{filepath.Join(runReal, "e2e-before"): strings.Join(append(before, ""), "\n"), filepath.Join(runReal, "src", "e2e", "x_test.go"): ""})
				root, err := os.MkdirTemp("/tmp", "munsu-e2e.")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.RemoveAll(root) })
				for _, s := range []string{"a/tmux/lead", "a/h/.config/herdr/herdr.sock"} {
					p := filepath.Join(root, s)
					if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
						t.Fatal(err)
					}
					ln, err := net.Listen("unix", p)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { ln.Close() })
					socks = append(socks, p)
				}
				// The owner, gone, comes after dir a, which has none: the e2e suite, which may
				// sweep /tmp/munsu-e2e.* at the same time, leaves a root it cannot end whole
				// alone.
				prog := tmp
				if r.root == "other" {
					prog = "/tmp/elsewhere"
				}
				put(t, map[string]string{filepath.Join(root, "owner"): strings.Replace(string(golden), "/TMPDIR", prog, 1)})
			}
			c := exec.Command("/usr/bin/perl", "lanes/darwin-wrap.pl", "sweep")
			c.Env = append(os.Environ(), "HOME="+home, "LC_ALL=fr_FR.UTF-8", "TZ=ICT-7")
			out, err := c.CombinedOutput()
			if code := exitCode(t, err); code != r.want {
				t.Fatalf("exit %d, want %d; output %q", code, r.want, out)
			}
			switch r.wrapper {
			case "perl":
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Errorf("perl wrapper %s still runs after the sweep; output %q", w, out)
				}
			case "sleep":
				select {
				case <-done:
					t.Errorf("the sweep ended pid %s, which is not perl; output %q", w, out)
				default:
				}
				if !strings.Contains(string(out), "not signalled") {
					t.Errorf("output %q lacks \"not signalled\"", out)
				}
			}
			for _, p := range [][2]string{{"run", runDir}, {"tmp", tmp}, {"run", runReal}, {"tmp", tmpReal}} {
				made := p[0] == "run" && r.run != "" || p[0] == "tmp" && r.tmp != ""
				_, err := os.Lstat(p[1])
				if gone := err != nil; made && gone != strings.Contains(r.removed, p[0]) {
					t.Errorf("%s removed %v, want removed %q; output %q", p[1], gone, r.removed, out)
				}
			}
			calls, _ := os.ReadFile(filepath.Join(home, "calls"))
			for _, s := range append(socks, "go test -count=1 -run ^$ ./e2e/") {
				if got := strings.Contains(string(calls), s); got != (r.root == "run") {
					t.Errorf("calls %q name %s: %v, want %v", calls, s, got, !got)
				}
			}
		})
	}
}

// TestLinux runs linux.sh and darwin.sh with stub ssh, ps, cat and sleep first on PATH under a temp
// HOME, from a copy of lanes/ inside a throwaway repo. The stub ssh plays beos-max: colima ci
// (start waits while $HOME/hold.start exists, stop while $HOME/hold.stop does), `docker ps` listing
// $HOME/containers, `docker rm -f`, vm.loadavg ($HOME/load, else 1.00) and the lane run, whose rc
// is STUB_RUN and whose lane script it keeps in $HOME/lane.sh; the stub ps answers from
// $HOME/ps.tab ("pid field= value" lines), else the real ps, and appends $LC_ALL and $TZ to an
// lstart unless they are C and UTC0; the stub cat of darwin's lock holder notes "rel holds the
// mutex" and waits while $HOME/hold.rel exists; the stub sleep, while $HOME/nap exists, runs it
// instead of sleeping. With $HOME/hold.sweep or $HOME/hold.run the stub ssh of darwin's sweep or
// remote run notes it runs and runs until a TERM, which it notes as "ssh ended". Every row runs
// with LC_ALL=en_US.UTF-8 TZ=ICT-7.
// A sweep row (run "") runs `linux.sh --sweep` with ci up and one colima-ci holder or one
// container; the e2e row runs `linux.sh <sha> e2e`; a slot record fills both slots, or for a
// darwin row is its lock holder. A row whose kind has an at token runs the script for the
// commit, TERMs its process group, or with own the script alone, once the token is in the log
// and drops the hold; a nap row's nap frees the wait after its first check. A darwin row's log
// is its output, and the run dir starts with a first run's runner.log, which is kept, as is the
// live holder's lock, only while the run waits for the lock. A chain row runs linux.sh green for
// the commit, then `chain.sh <repo> <sha> t linux` with STUB_RUN=run, and checks the log keeps
// the first run before the second's start line; run 3 starts the second with ci up and no lock
// holder, so it ABORTs. tokens are in the log in order after its last start line, which holds one
// EXIT line, and no row leaves a mutex behind. A darwin TERM during the sweep or the remote run
// leaves .stop, which ends that step, and its EXIT line follows the step's end.
func TestLinux(t *testing.T) {
	real := map[string]string{}
	for _, n := range []string{"ps", "cat", "sleep"} {
		p, err := exec.LookPath(n)
		if err != nil {
			t.Skipf("the lanes need %s and this host has none", n)
		}
		real[n] = p
	}
	const st, st2 = "Mon Nov  2 10:00:00 2026", "Tue Nov  3 11:00:00 2026"
	const box = "munsu-linux-abc1234-4100001"
	for _, r := range []struct {
		name, holder, slot, ps, container, run string
		want                                   int
		tokens                                 []string
		absent                                 string
	}{
		{"container of a held slot", "", "4100001\t" + st, "4100001 lstart= " + st + "\n4100001 comm= zsh\n", box, "", 0, []string{"colima stopped"}, "docker rm"},
		{"container whose runner is gone", "", "", "", box, "", 0, []string{"orphan container " + box, "docker rm " + box}, ""},
		{"container of a live shell in no slot", "", "", "4100001 lstart= " + st + "\n4100001 comm= zsh\n", box, "", 0, []string{"docker rm " + box}, ""},
		{"container whose slot records another start", "", "4100001\t" + st, "4100001 lstart= " + st2 + "\n4100001 comm= zsh\n", box, "", 0, []string{"docker rm " + box}, ""},
		{"TERM while waiting for a slot", "", "4100001\t" + st, "4100001 lstart= " + st + "\n", "", "term", 143, []string{"both munsu-linux slots held", "LINUX EXIT=143"}, "slot 1 of 2"},
		{"TERM during the final release", "", "", "", "", "release", 0, []string{"colima stopped", "LINUX EXIT=0"}, "INTERRUPTED"},
		{"TERM during colima start", "", "", "", "", "start", 143, []string{"colima start ci", "LINUX EXIT=143"}, "run (bound"},
		{"colima lock of another owner, then freed", "", "", "", "", "lockwait", 0, []string{"lock held by: stuck: x; waiting", "colima start ci", "LINUX EXIT=0"}, "ABORT"},
		{"load over 20, then under", "", "", "", "", "load", 0, []string{"over 20; waiting", "load at start (1 5 15 min): 1.00 1.00 1.00", "LINUX EXIT=0"}, "starting anyway"},
		{"darwin lock of a live holder", "", "4100001\t" + st, "4100001 lstart= " + st + "\n", "", "darwin", 143, []string{"lock held by '4100001 " + st, "DARWIN EXIT=143"}, "reclaiming"},
		{"darwin lock of a gone holder", "", "4100001\t" + st, "", "", "darwin", 5, []string{"reclaiming", "DARWIN EXIT=5"}, "lock held by"},
		{"darwin TERM inside the final release", "", "", "", "", "darwinrel", 143, []string{"rel holds the mutex", "DARWIN EXIT=143"}, ""},
		{"darwin TERM during the sweep", "", "", "", "", "darwinsweep", 143, []string{"sweep running", "INTERRUPTED", "ssh ended", "DARWIN EXIT=143"}, "swept"},
		{"darwin TERM during the remote run", "", "", "", "", "darwinrun", 143, []string{"remote running", "INTERRUPTED", "ssh ended", "DARWIN EXIT=143"}, "no result came back"},
		{"darwin load over 20, then under", "", "", "", "", "darwinload", 5, []string{"over 20; waiting", "load at start (1 5 15 min): 1.00 1.00 1.00", "DARWIN EXIT=5"}, "starting anyway"},
		{"holder of a live shell", "4100002", "", "4100002 comm= zsh\n", "", "", 0, []string{"live holders 4100002"}, "colima stopped"},
		{"holder that is no shell", "4100002", "", "4100002 comm= sleep\n", "", "", 0, []string{"colima stopped"}, "live holders"},
		{"rerun of a green sha fails", "", "", "", "", "1", 1, []string{"LINUX EXIT=1"}, "LINUX EXIT=0"},
		{"rerun of a green sha passes", "", "", "", "", "0", 0, []string{"LINUX EXIT=0"}, "LINUX EXIT=1"},
		{"e2e mode", "", "", "", "", "e2e", 0, []string{"=== linux.sh e2e run", "LINUX EXIT=0"}, "ABORT"},
		{"rerun of a green sha aborts", "", "", "", "", "3", 1, []string{"ABORT: ci on beos-max", "LINUX EXIT=3"}, "LINUX EXIT=0"},
	} {
		t.Run(r.name, func(t *testing.T) {
			kind := map[string]struct {
				at, hold, nap string
				own           bool
			}{
				"term":        {"; waiting", "", "", false},
				"release":     {"(last holder)", "stop", "", false},
				"start":       {"colima start ci", "start", "", false},
				"darwin":      {"; waiting", "", "", false},
				"darwinrel":   {"rel holds the mutex", "rel", "", false},
				"darwinsweep": {"sweep running", "sweep", "", true},
				"darwinrun":   {"remote running", "run", "", true},
				"lockwait":    {"", "", `rm -rf "$HOME/.paseo/locks/colima-ci"`, false},
				"load":        {"", "", `rm -f "$HOME/load"`, false},
				"darwinload":  {"", "", `rm -f "$HOME/load"`, false},
			}[r.run]
			_, nerr := strconv.Atoi(r.run)
			chain, darwin := nerr == nil, strings.HasPrefix(r.run, "darwin")
			zsh, err := exec.LookPath("zsh")
			if chain && err != nil {
				t.Skip("chain.sh is a zsh script and this host has no zsh")
			}
			home, bin, repo := t.TempDir(), t.TempDir(), t.TempDir()
			lanes, locks := filepath.Join(repo, "lanes"), filepath.Join(home, ".paseo", "locks")
			files := map[string]string{
				filepath.Join(home, "ps.tab"):     r.ps,
				filepath.Join(home, "containers"): r.container,
				filepath.Join(bin, "ps"): "#!/bin/sh\nv=$(awk -v f=\"$2\" -v p=\"$4\" '$1 == p && $2 == f { sub(/^[^ ]+ [^ ]+ /, \"\"); print }' \"$HOME/ps.tab\")\n" +
					"[ \"$2\" != lstart= ] || [ \"$LC_ALL/$TZ\" = C/UTC0 ] || v=${v:+\"$v $LC_ALL $TZ\"}\n" +
					"[ -n \"$v\" ] && { printf '%s\\n' \"$v\"; exit 0; }\nexec " + real["ps"] + " \"$@\"\n",
				filepath.Join(bin, "cat"): "#!/bin/sh\ncase $1 in */munsu-darwin/holder) [ -f \"$HOME/hold.rel\" ] && echo 'rel holds the mutex' >> \"$HOME/out\"\n" +
					"  while [ -f \"$HOME/hold.rel\" ]; do sleep 0.1; done;; esac\nexec " + real["cat"] + " \"$@\"\n",
				filepath.Join(bin, "sleep"): "#!/bin/sh\n[ -f \"$HOME/nap\" ] || exec " + real["sleep"] + " \"$@\"\n. \"$HOME/nap\"\n",
				filepath.Join(bin, "ssh"): `#!/bin/sh
for a; do c=$a; done
case $c in
*'colima list'*) [ -f "$HOME/ci.up" ] && echo 'ci Running' || echo 'ci Stopped';;
*'colima start'*) while [ -f "$HOME/hold.start" ]; do sleep 0.1; done; : > "$HOME/ci.up";;
*'colima stop'*) while [ -f "$HOME/hold.stop" ]; do sleep 0.1; done; rm -f "$HOME/ci.up"; echo 'colima stopped';;
*'ps -a --filter'*) cat "$HOME/containers";;
*' run --rm '*) cat > /dev/null; r=${c#*echo }; printf '%s\n' "${r%% |*}" | base64 -d > "$HOME/lane.sh"; echo 'LANE1 OK'; exit "${STUB_RUN:-0}";;
*' rm -f '*) n=${c#* rm -f }; echo "docker rm ${n%%"'"*}";;
*vm.loadavg*) cat "$HOME/load" 2>/dev/null || echo '{ 1.00 1.00 1.00 }';;
*' sweep') if [ -f "$HOME/hold.sweep" ]; then trap 'echo "ssh ended" >> "$HOME/out"; exit 143' TERM; echo 'sweep running' >> "$HOME/out"; while :; do sleep 0.1; done; fi;;
*' all '*) if [ -f "$HOME/hold.run" ]; then cat > /dev/null; trap 'echo "ssh ended" >> "$HOME/out"; exit 143' TERM; echo 'remote running' >> "$HOME/out"; while :; do sleep 0.1; done; fi;;
esac
`,
			}
			for _, f := range []string{"linux.sh", "chain.sh", "snap-sweep.sh", "darwin.sh", "darwin-wrap.pl", "darwin-body.sh", "e2e-select.sh", "lib.sh"} {
				data, err := os.ReadFile(filepath.Join("lanes", f))
				if err != nil {
					t.Fatal(err)
				}
				files[filepath.Join(lanes, f)] = string(data)
			}
			if r.run == "" {
				lk := filepath.Join(locks, "colima-ci")
				files[filepath.Join(lk, "owner")] = "ci shared holders\n"
				files[filepath.Join(home, "ci.up")] = ""
				if r.holder != "" {
					files[filepath.Join(lk, "holders", r.holder)] = ""
				} else if err := os.MkdirAll(filepath.Join(lk, "holders"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if darwin && r.slot != "" {
				files[filepath.Join(locks, "munsu-darwin", "holder")] = r.slot + "\n"
			} else if r.slot != "" {
				for _, i := range []string{"1", "2"} {
					files[filepath.Join(locks, "munsu-linux-slots", i, "holder")] = r.slot + "\n"
				}
			}
			if kind.hold != "" {
				files[filepath.Join(home, "hold."+kind.hold)] = ""
			}
			if kind.nap != "" {
				files[filepath.Join(home, "nap")] = kind.nap
			}
			if r.run == "lockwait" {
				files[filepath.Join(locks, "colima-ci", "owner")] = "stuck: x\n"
			}
			if strings.HasSuffix(r.run, "load") {
				files[filepath.Join(home, "load")] = "{ 25.00 25.00 25.00 }\n"
			}
			put(t, files)
			env := append(os.Environ(), "HOME="+home, "PATH="+bin+":"+os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "STUB_RUN=0", "LC_ALL=en_US.UTF-8", "TZ=ICT-7")
			git := exec.Command("sh", "-c", "git init -q && git -c user.name=t -c user.email=t@t -c commit.gpgsign=false commit -q --allow-empty -m x && git rev-parse HEAD")
			git.Dir, git.Env = repo, env
			o, err := git.Output()
			if err != nil {
				t.Fatal(err)
			}
			sha := strings.TrimSpace(string(o))
			c := exec.Command("sh", filepath.Join(lanes, "linux.sh"), "--sweep")
			log, start := filepath.Join(home, ".paseo", "reports", "munsu", "linux", "sweep.log"), "=== linux.sh "
			run := filepath.Join(home, ".paseo", "reports", "munsu", "remote-lanes", sha[:7]+"-remote")
			if darwin {
				c = exec.Command("sh", filepath.Join(lanes, "darwin.sh"), sha)
				log, start = filepath.Join(home, "out"), ""
				put(t, map[string]string{filepath.Join(run, "runner.log"): "first run\n"})
				f, err := os.OpenFile(log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				c.Stdout, c.Stderr = f, f
			} else if r.run == "e2e" {
				c = exec.Command("sh", filepath.Join(lanes, "linux.sh"), sha, "e2e")
				log = filepath.Join(home, ".paseo", "reports", "munsu", "linux", sha[:7]+"-e2e.log")
			} else if r.run != "" {
				c = exec.Command("sh", filepath.Join(lanes, "linux.sh"), sha)
				log = filepath.Join(home, ".paseo", "reports", "munsu", "linux", sha[:7]+".log")
			}
			c.Env = env
			if chain {
				if out, err := c.CombinedOutput(); exitCode(t, err) != 0 {
					t.Fatalf("first run: %v %s", err, out)
				}
				if r.run == "3" {
					put(t, map[string]string{filepath.Join(home, "ci.up"): ""})
				}
				c = exec.Command(zsh, "-f", filepath.Join(lanes, "chain.sh"), repo, sha, "t", "linux")
				c.Env = append(env, "STUB_RUN="+r.run)
			}
			var out []byte
			if kind.at != "" {
				c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				if err := c.Start(); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- c.Wait() }()
				for i, termed := 0, false; ; i++ {
					select {
					case err = <-done:
					default:
						data, _ := os.ReadFile(log)
						if i == 400 {
							syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
							<-done
							t.Fatalf("no exit in 20s; log %q", data)
						}
						if !termed && strings.Contains(string(data), kind.at) {
							termed = true
							if err := syscall.Kill(map[bool]int{false: -c.Process.Pid, true: c.Process.Pid}[kind.own], syscall.SIGTERM); err != nil {
								t.Fatal(err)
							}
							os.Remove(filepath.Join(home, "hold."+kind.hold))
						}
						time.Sleep(50 * time.Millisecond)
						continue
					}
					break
				}
			} else if darwin {
				err = c.Run()
			} else {
				out, err = c.CombinedOutput()
			}
			code := exitCode(t, err)
			data, _ := os.ReadFile(log)
			i := strings.LastIndex(string(data), start)
			if start == "" {
				i = 0
			}
			last := string(data)[max(i, 0):]
			rest, ordered := last, true
			for _, tok := range r.tokens {
				j := strings.Index(rest, tok)
				ordered = ordered && j >= 0
				rest = rest[max(j, 0):]
			}
			if code != r.want || i < 0 || !ordered || r.absent != "" && strings.Contains(last, r.absent) ||
				strings.Count(last, " EXIT=") != 1 {
				t.Fatalf("exit %d, want %d; output %q; log after its last start line %q, want %q, one EXIT and no %q", code, r.want, out, last, r.tokens, r.absent)
			}
			for _, m := range []string{"colima-ci.mutex", "munsu-darwin.mutex"} {
				if _, err := os.Stat(filepath.Join(locks, m)); err == nil {
					t.Fatalf("%s is left held; log %q", m, last)
				}
			}
			if darwin {
				rl, _ := os.ReadFile(filepath.Join(run, "runner.log"))
				h, _ := os.ReadFile(filepath.Join(locks, "munsu-darwin", "holder"))
				ents, _ := os.ReadDir(run)
				kept := r.run == "darwin" && r.want == 143
				_, serr := os.Stat(filepath.Join(run, ".stop"))
				marked := serr == nil
				if kept != (string(rl) == "first run\n" && len(ents) == 1 && string(h) == r.slot+"\n") || !kept && !strings.Contains(string(rl), "sha "+sha+" part") || marked != kind.own {
					t.Fatalf("runner.log %q, %d files in the run dir, lock holder %q, .stop left %v: want the first run's log alone and the live holder's lock only while the run waited, and .stop only from a TERM during a step on beos-max", rl, len(ents), h, marked)
				}
			}
			lane, _ := os.ReadFile(filepath.Join(home, "lane.sh"))
			if r.run == "e2e" && slices.ContainsFunc([]string{"&& unset HERDR_ENV ", " TMUX TMUX_PANE NO_COLOR && { E2E_HOSTS=tmux go test ", "-run '/^tmux$' -skip '^(TestHerdrLive|", "; go test -count=1 -p 2 -timeout 5m -run '^(TestSessionDiff|"},
				func(tok string) bool { return !strings.Contains(string(lane), tok) }) {
				t.Fatalf("the container's lane script %q lacks the unset list or the tmux and gate lines", lane)
			}
			if chain && (!strings.Contains(string(out), "LINUX EXIT="+r.run) || strings.Count(string(data), "=== linux.sh unit run, sha "+sha) != 2 || !strings.Contains(string(data)[:i], "LINUX EXIT=0")) {
				t.Fatalf("chain output %q; log %q, want the first run's LINUX EXIT=0 before the second run's start line", out, data)
			}
		})
	}
}
