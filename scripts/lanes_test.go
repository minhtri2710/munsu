package scripts

import (
	"errors"
	"fmt"
	"io"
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

const pollEvery, laneTimeout = 50 * time.Millisecond, 20 * time.Second

// waitTerm polls a lane script every pollEvery until done yields its exit, calling term once the
// first time read reports its marker; after laneTimeout it kills the script and fails with read's
// evidence.
func waitTerm(t *testing.T, done <-chan error, read func() (evidence string, hit bool), term func() error, kill func()) error {
	t.Helper()
	for i, termed := 0, false; ; i++ {
		select {
		case err := <-done:
			return err
		default:
		}
		evidence, hit := read()
		if i == int(laneTimeout/pollEvery) {
			kill()
			<-done
			t.Fatalf("no exit in %s; %s", laneTimeout, evidence)
		}
		if !termed && hit {
			termed = true
			noErr(t, term())
		}
		time.Sleep(pollEvery)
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

// put writes each file, its dirs first, executable.
func put(t *testing.T, files map[string]string) {
	t.Helper()
	for f, body := range files {
		noErr(t, os.MkdirAll(filepath.Dir(f), 0o700))
		noErr(t, os.WriteFile(f, []byte(body), 0o700))
	}
}

var testFunc, hostsCall, presentCall = regexp.MustCompile(`^(Test\w+)\(t \*testing\.T\)`), regexp.MustCompile(`\bhosts\(\s*\w+\s*,`), regexp.MustCompile(`\bpresent\(t, "(herdr|rex)"\)`)

// TestE2ESelect checks that each name in e2e-select.sh's lists, each ^(A|B)$, is a top-level test of
// ../e2e in exactly one of herdr, gate and rex, and that a gate or rex test is also in skip: so a
// skipped test runs in its own list, and a test runs twice only as its tmux and herdr subtests.
// A test that runs on both hosts through hosts() is in herdr and not in skip, so both its subtests
// run, and only such a test is, so no other runs whole in both lanes; only a call in the test's
// own body is seen, not one through a helper. A test that calls present(t, "herdr") or
// present(t, "rex") in its own body is owned by that list, and each test of session_test.go by
// gate: so a new herdr, rex or gate test fails here until it is in its list and in skip.
func TestE2ESelect(t *testing.T) {
	src, err := filepath.Glob("../e2e/*_test.go")
	tests, both, owner := map[string]bool{}, map[string]bool{}, map[string]string{}
	for _, f := range src {
		data, err := os.ReadFile(f)
		noErr(t, err)
		for _, fn := range strings.Split(string(data), "\nfunc ")[1:] {
			fn, _, _ = strings.Cut(fn, "\n}\n")
			if m := testFunc.FindStringSubmatch(fn); m != nil {
				tests[m[1]], both[m[1]] = true, hostsCall.MatchString(fn)
				if p := presentCall.FindStringSubmatch(fn); p != nil {
					owner[m[1]] = p[1]
				} else if filepath.Base(f) == "session_test.go" {
					owner[m[1]] = "gate"
				}
			}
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
	for n, o := range owner {
		if !slices.Contains(in[n], o) || !slices.Contains(in[n], "skip") {
			t.Errorf("%s is a %s test but is in %v; add it to the %s list and to skip in e2e-select.sh", n, o, in[n], o)
		}
	}
	for n, b := range both {
		if slices.Contains(in[n], "gate") || slices.Contains(in[n], "rex") {
			continue
		}
		if herdr := slices.Contains(in[n], "herdr") && !slices.Contains(in[n], "skip"); b != herdr {
			t.Errorf("%s runs on both hosts through hosts(): %v, but is in %v; want herdr and not skip just when it does", n, b, in[n])
		}
	}
}

// laneRepo makes a throwaway git repo holding the lane scripts under scripts/lanes and an e2e dir,
// commits them, and returns the repo and the commit's full sha.
func laneRepo(t *testing.T, env []string) (repo, sha string) {
	t.Helper()
	repo = t.TempDir()
	ents, err := os.ReadDir("lanes")
	noErr(t, err)
	files := map[string]string{filepath.Join(repo, "e2e", "x_test.go"): "package e2e\n"}
	for _, e := range ents {
		data, err := os.ReadFile(filepath.Join("lanes", e.Name()))
		noErr(t, err)
		files[filepath.Join(repo, "scripts", "lanes", e.Name())] = string(data)
	}
	put(t, files)
	git := exec.Command("sh", "-c", "git init -q && git add -A && git -c user.name=t -c user.email=t@t commit -q -m x && git rev-parse HEAD")
	git.Dir, git.Env = repo, env
	o, err := git.Output()
	noErr(t, err)
	return repo, strings.TrimSpace(string(o))
}

// stubGo stands for go, and its log line for each go test shows the env the body gave it. go env
// prints a name, go build and vet exit STUB_BUILD, go test -json (lane 2) exits STUB_MAC, the
// latency run passes its test and exits STUB_LATENCY (none: passes no test and exits 0), the e2e
// suite's sweep (-run ^$) is only logged, the rex selection passes TestRexLive and exits STUB_REX
// (none: passes no test and exits 0), and an e2e selection exits STUB_TMUX, STUB_HERDR or
// STUB_GATE by its E2E_HOSTS. STUB_ROOT makes the tmux selection leave an e2e root with an owner
// record (golden $STUB_GOLDEN with /TMPDIR set to this run's TMPDIR, or for "other" to
// /tmp/elsewhere), a socket per server and TestRexLive's rex wrapper, which logs its call, for
// "link" a symlink to it, or for "binlink" in a symlinked bin; STUB_HOLD makes it ignore TERM and,
// as one process that leaves nothing behind, poll TMPDIR until fd 3, the test's pipe, closes or
// its group is killed, then exit STUB_TMUX. It refuses to hold with no fd 3.
const stubGo = `#!/bin/sh
case $1 in
env) echo "/stub/$2"; exit 0;;
version) echo "go version stub"; exit 0;;
list) echo example.com/p; exit 0;;
build|vet) exit ${STUB_BUILD:-0};;
esac
echo "go $* HOME=${HOME##*/.cache/} TMUX=${TMUX-unset} HERDR_ENV=${HERDR_ENV-unset} NO_COLOR=${NO_COLOR-unset} HERDR_CONFIG_PATH=${HERDR_CONFIG_PATH-unset} REX_BLOCK=${REX_BLOCK-unset} E2E_HOSTS=${E2E_HOSTS-unset}" >> "$STUB_LOG"
case " $* " in
*" -run ^TestHeadlessBurstAckToActLatency$ "*) [ "${STUB_LATENCY-}" = none ] && exit 0; echo '{"Action":"pass","Test":"TestHeadlessBurstAckToActLatency"}'; exit ${STUB_LATENCY:-0};;
*' -json '*) exit ${STUB_MAC:-0};;
*" -run ^$ "*) [ "${STUB_ROOT-}" != other ] && rm -rf $(sed -n 's/^root //p' "$STUB_LOG"); [ "${STUB_ROOT-}" = fail ] && exit 7; exit 0;;
*" -run ^(TestRexLive)$ "*) [ "${STUB_REX-}" = none ] && exit 0; echo '--- PASS: TestRexLive (0.00s)'; exit ${STUB_REX:-0};;
esac
case $E2E_HOSTS in
tmux)
  if [ -n "${STUB_ROOT-}" ]; then
    r=$(mktemp -d /tmp/munsu-e2e.XXXXXX); echo "root $r" >> "$STUB_LOG"
    mkdir -p "$r/a/tmux" "$r/a/h/.config/herdr" "$r/a/bin"
    w=$r/a/bin/rex; [ "$STUB_ROOT" = link ] && w=$r/a/bin/real && ln -s real "$r/a/bin/rex"
    [ "$STUB_ROOT" = binlink ] && mv "$r/a/bin" "$r/a/realbin" && ln -s realbin "$r/a/bin" && w=$r/a/realbin/rex
    { echo '#!/bin/sh'; echo 'echo "rexwrap $*" >> "$STUB_LOG"'; } > "$w"; chmod +x "$w"
    for s in "$r/a/tmux/lead" "$r/a/h/.config/herdr/herdr.sock" "$r/a/s.sock"; do perl -MSocket -e 'socket(S, PF_UNIX, SOCK_STREAM, 0); bind(S, sockaddr_un($ARGV[0])) or die' "$s"; done
    d=$TMPDIR; [ "$STUB_ROOT" = other ] && d=/tmp/elsewhere
    sed "s|/TMPDIR|$d|" "$STUB_GOLDEN" > "$r/owner"
  fi
  if [ -n "${STUB_HOLD-}" ]; then
    trap '' TERM; echo held >> "$STUB_LOG"
    exec perl -e 'sub note { open(my $l, ">>", $ENV{STUB_LOG}); print $l "$_[0]\n" }
      open(my $p, "<&=", 3) or do { note("no owner pipe"); exit 9 }; my $r = ""; vec($r, 3, 1) = 1;
      while (1) { -d $ENV{TMPDIR} or note("tmpdir gone while running"); my $x = $r;
        next unless select($x, undef, undef, 0.1) > 0; last unless sysread($p, my $b, 1) }
      exit($ENV{STUB_TMUX} // 0)'
  fi
  exit ${STUB_TMUX:-0};;
herdr) exit ${STUB_HERDR:-0};;
*) exit ${STUB_GATE:-0};;
esac
`

// rexApp is the rex darwin.sh takes when none is on PATH.
const rexApp = "/Applications/Rex.app/Contents/Helpers/Rex Server.rex/Contents/MacOS/rex"

// TestDarwin runs darwin.sh from a copy of lanes/ in a throwaway repo, under a temp HOME,
// LC_ALL=en_US.UTF-8 TZ=ICT-7 and TMUX, HERDR_ENV, REX_BLOCK and NO_COLOR set, with stub go (stubGo), tmux,
// herdr and rex first on PATH; a "bare" row drops the named stubs and has PATH hold only the stub dir and the
// system dirs. A row's args follow darwin.sh, "@" is the commit's sha. A lane that
// fails makes it exit 1; no row runs rex; the body sees none of the four set and a HOME in the run
// dir; the run dir and TMPDIR are gone after every exit. The lock: a live holder (a sleep) makes
// the run wait and a TERM there leaves the holder, the lock and the first run's runner.log alone; a
// gone holder is reclaimed. A TERM during the body ends its process group. darwin.sh gets fd 3, the
// read end of a pipe only the test writes, as a lane run started by a test would: a test that dies
// during the body closes it, and the run ends on its own, the held stub with it. darwin.sh also
// gets fd 4, the write end of a pipe the test reads: EOF on it once the run exits proves that no
// process still holds fd 4, so the held stub, which keeps it open until it exits, is gone; it says
// nothing of a process that closed fd 4 first. An e2e root whose owner
// record names this run's TMPDIR has its servers killed and the e2e suite's sweep run; one another
// process made is left alone.
func TestDarwin(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin.sh needs getconf DARWIN_USER_TEMP_DIR")
	}
	o, err := exec.Command("getconf", "DARWIN_USER_TEMP_DIR").Output()
	noErr(t, err)
	ut := strings.TrimSpace(string(o))
	golden, err := filepath.Abs(filepath.Join("testdata", "e2e-owner.yaml"))
	noErr(t, err)
	green := []string{"LANE1 EXIT=0", "LATENCY EXIT=0", "LANE2 EXIT=0", "TMUX EXIT=0", "HERDR EXIT=0", "GATE EXIT=0", "REX EXIT=0", "DARWIN EXIT=0"}
	for _, r := range []struct {
		name, args, stub, kind string
		want                   int
		tokens                 []string
		absent                 string
	}{
		{"all lanes pass", "@ all t", "", "", 0, green, "TMUX=1"},
		{"mac only", "@ mac t", "", "", 0, append([]string{"staticcheck GOOS=host ./...", "staticcheck GOOS=linux ./...", "-skip ^TestHeadlessBurstAckToActLatency$ example.com/p", "-run ^TestHeadlessBurstAckToActLatency$ ./internal/watch"}, green[:3]...), "TMUX EXIT"},
		{"e2e only", "@ e2e t", "", "", 0, green[3:], "LANE1"},
		{"e2e with tmux and herdr missing", "@ e2e t", "", "bare tmux herdr", 2, []string{"missing on PATH: tmux herdr"}, "DARWIN EXIT"},
		{"mac only with tmux missing", "@ mac t", "", "bare tmux", 2, []string{"missing on PATH: tmux"}, "DARWIN EXIT"},
		{"mac only with shellcheck and staticcheck missing", "@ mac t", "", "bare shellcheck staticcheck", 2, []string{"missing on PATH: shellcheck staticcheck"}, "DARWIN EXIT"},
		{"e2e only with shellcheck and staticcheck missing", "@ e2e t", "", "bare shellcheck staticcheck", 0, green[3:], "missing on PATH"},
		{"mac only with another shellcheck version", "@ mac t", "STUB_SCV=0.11.0", "", 2, []string{"shellcheck 0.11.0", "want 0.12.0"}, "DARWIN EXIT"},
		{"e2e only with another shellcheck version", "@ e2e t", "STUB_SCV=0.11.0", "", 0, green[3:], "want 0.12.0"},
		{"mac only with another staticcheck version", "@ mac t", "STUB_STV=2026.1 (0.7.0)", "", 2, []string{"staticcheck 2026.1 (0.7.0)", "want 2026.2.2 (0.8.2)"}, "DARWIN EXIT"},
		{"e2e only with another staticcheck version", "@ e2e t", "STUB_STV=2026.1 (0.7.0)", "", 0, green[3:], "want 2026.2.2"},
		{"mac only with herdr and rex missing", "@ mac t", "", "bare herdr rex", 0, green[:3], "Rex.app"},
		{"rex only in Rex.app", "@ e2e t", "", "bare rex", 0, append([]string{"using /Applications/Rex.app/"}, green[3:]...), "missing on PATH"},
		{"part the script lacks", "@ rex t", "", "", 2, []string{"usage"}, "DARWIN EXIT"},
		{"tag with / is refused", "@ all ../x", "", "", 2, []string{"tag:"}, "DARWIN EXIT"},
		{"tag of letters and digits", "@ all d22", "", "", 0, green, ""},
		{"sha the checkout lacks", "0123456789abcdef0123456789abcdef01234567 all t", "", "", 2, []string{"usage"}, "DARWIN EXIT"},
		{"lane 1 fails", "@ all t", "STUB_BUILD=1", "", 1, []string{"LANE1 EXIT=1", "GATE EXIT=0", "DARWIN EXIT=1"}, ""},
		{"shellcheck fails lane 1", "@ mac t", "STUB_SC=1", "", 1, []string{"LANE1 EXIT=1", "DARWIN EXIT=1"}, "LANE1 EXIT=0"},
		{"staticcheck fails lane 1", "@ mac t", "STUB_ST=1", "", 1, []string{"LANE1 EXIT=1", "DARWIN EXIT=1"}, "LANE1 EXIT=0"},
		{"lane 2 fails", "@ all t", "STUB_MAC=1", "", 1, []string{"LANE2 EXIT=1", "GATE EXIT=0"}, ""},
		{"latency fails", "@ mac t", "STUB_LATENCY=1", "", 1, []string{"LATENCY EXIT=1", "LANE2 EXIT=0", "DARWIN EXIT=1"}, ""},
		{"latency run that passes no test", "@ mac t", "STUB_LATENCY=none", "", 1, []string{"LATENCY EXIT=3", "LANE2 EXIT=0", "DARWIN EXIT=1"}, "LATENCY EXIT=0"},
		{"tmux fails", "@ all t", "STUB_TMUX=1", "", 1, []string{"TMUX EXIT=1", "HERDR EXIT=0"}, ""},
		{"herdr fails", "@ all t", "STUB_HERDR=1", "", 1, []string{"HERDR EXIT=1", "GATE EXIT=0"}, ""},
		{"gate fails", "@ all t", "STUB_GATE=1", "", 1, []string{"GATE EXIT=1", "REX EXIT=0", "DARWIN EXIT=1"}, ""},
		{"rex fails", "@ all t", "STUB_REX=1", "", 1, []string{"GATE EXIT=0", "REX EXIT=1", "DARWIN EXIT=1"}, ""},
		{"rex selection that passes no test", "@ e2e t", "STUB_REX=none", "", 1, []string{"GATE EXIT=0", "REX EXIT=3", "DARWIN EXIT=1"}, "REX EXIT=0"},
		{"sha whose lib.sh has no rex selection", "@ e2e t", "", "norex", 1, []string{"GATE EXIT=0", "REX EXIT=2", "DARWIN EXIT=1"}, "REX EXIT=0"},
		{"live lock holder, TERM while waiting", "@ all t", "", "livelock", 143, []string{"lock held by", "DARWIN EXIT=143"}, "reclaiming"},
		{"gone lock holder", "@ all t", "", "gonelock", 0, append([]string{"reclaiming", "sweeping"}, green...), "lock held by"},
		{"TERM during the body", "@ all t", "STUB_HOLD=1", "hold", 143, []string{"INTERRUPTED", "DARWIN EXIT=143"}, "gone while running"},
		{"the test dies during the body", "@ all t", "STUB_HOLD=1", "orphan", 0, []string{"TMUX EXIT=0", "DARWIN EXIT=0"}, "INTERRUPTED"},
		{"e2e root of the run", "@ all t", "STUB_ROOT=run", "root", 0, []string{"/a/tmux/lead kill-server", "/a/h/.config/herdr/herdr.sock server stop", "/a/s.sock --autostart=false server stop", "e2e sweep of", "no e2e root left"}, ""},
		{"e2e sweep fails", "@ all t", "STUB_ROOT=fail", "root", 0, []string{"e2e sweep of", "rc=7", "no e2e root left"}, ""},
		{"rex wrapper that is a symlink", "@ all t", "STUB_ROOT=link", "root", 0, []string{"/a/s.sock: no wrapper of this user", "not stopped here", "no e2e root left"}, "rexwrap"},
		{"rex wrapper in a symlinked bin", "@ all t", "STUB_ROOT=binlink", "root", 0, []string{"/a/s.sock: no wrapper of this user", "not stopped here", "no e2e root left"}, "rexwrap"},
		{"e2e root another process made", "@ all t", "STUB_ROOT=other", "root", 0, []string{"no e2e root left"}, "server on"},
	} {
		t.Run(r.name, func(t *testing.T) {
			home, bin := t.TempDir(), t.TempDir()
			locks, calls := filepath.Join(home, ".cache", "munsu-lanes", "locks"), filepath.Join(home, "calls")
			put(t, map[string]string{
				filepath.Join(bin, "go"):          stubGo,
				filepath.Join(bin, "tmux"):        "#!/bin/sh\necho \"tmux $*\" >> \"$STUB_LOG\"\n",
				filepath.Join(bin, "herdr"):       "#!/bin/sh\necho \"herdr $HERDR_SOCKET_PATH $*\" >> \"$STUB_LOG\"\n",
				filepath.Join(bin, "rex"):         "#!/bin/sh\necho \"rex $*\" >> \"$STUB_LOG\"\n",
				filepath.Join(bin, "uptime"):      "#!/bin/sh\necho stub-uptime\n",
				filepath.Join(bin, "shellcheck"):  "#!/bin/sh\n[ \"$1\" = --version ] && { printf 'ShellCheck\\nversion: %s\\n' \"${STUB_SCV:-0.12.0}\"; exit 0; }\necho \"shellcheck $*\"\nexit ${STUB_SC:-0}\n",
				filepath.Join(bin, "staticcheck"): "#!/bin/sh\n[ \"$1\" = -version ] && { echo \"staticcheck ${STUB_STV:-2026.2.2 (0.8.2)}\"; exit 0; }\necho \"staticcheck GOOS=${GOOS:-host} $*\" >> \"$STUB_LOG\"\nexit ${STUB_ST:-0}\n",
			})
			env := append(os.Environ(), "HOME="+home, "PATH="+bin+":"+os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "LC_ALL=en_US.UTF-8", "TZ=ICT-7",
				"TMUX=1", "HERDR_ENV=1", "HERDR_CONFIG_PATH=/x", "REX_BLOCK=block:x", "NO_COLOR=1", "STUB_LOG="+calls, "STUB_GOLDEN="+golden)
			if r.stub != "" {
				env = append(env, r.stub)
			}
			if k, ok := strings.CutPrefix(r.kind, "bare "); ok {
				if _, err := os.Stat(rexApp); k == "rex" && err != nil {
					t.Skip("no Rex.app on this host")
				}
				for _, x := range strings.Fields(k) {
					os.Remove(filepath.Join(bin, x))
				}
				env = append(env, "PATH="+bin+":/usr/bin:/bin:/usr/sbin:/sbin")
			}
			var swept []string
			var kept string
			repo, sha := laneRepo(t, env)
			if r.kind == "norex" {
				git := exec.Command("sh", "-c", `sed -i.bak '/^	rex)/d' scripts/lanes/lib.sh && rm scripts/lanes/lib.sh.bak && git -c user.name=t -c user.email=t@t commit -qam norex && git rev-parse HEAD`)
				git.Dir, git.Env = repo, env
				o, err := git.Output()
				noErr(t, err)
				sha = strings.TrimSpace(string(o))
			}
			run := filepath.Join(home, ".cache", "munsu-lanes", "reports", "darwin", sha[:7]+"-"+strings.Fields(r.args)[2])
			put(t, map[string]string{filepath.Join(run, "runner.log"): "first run\n"})
			if r.kind == "livelock" || r.kind == "gonelock" {
				holder := exec.Command("sleep", "120")
				if r.kind == "gonelock" {
					holder = exec.Command("true")
				}
				noErr(t, holder.Start())
				pid := strconv.Itoa(holder.Process.Pid)
				lstart := "Thu Jan  1 00:00:00 1970"
				if r.kind == "livelock" {
					t.Cleanup(func() { holder.Process.Kill(); holder.Wait() })
					ps := exec.Command("ps", "-o", "lstart=", "-p", pid)
					ps.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC0")
					out, err := ps.Output()
					noErr(t, err)
					lstart = strings.TrimSuffix(string(out), "\n")
				} else if err := holder.Wait(); err != nil {
					t.Fatal(err)
				}
				put(t, map[string]string{filepath.Join(locks, "munsu-darwin", "holder"): pid + "\t" + lstart + "\n"})
				if r.kind == "gonelock" {
					// Run dirs and a TMPDIR an earlier run left: its runner is gone, or (the pid
					// reused) has another start time, or is this test, still alive.
					self := strconv.Itoa(os.Getpid())
					ps := exec.Command("ps", "-o", "lstart=", "-p", self)
					ps.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC0")
					out, err := ps.Output()
					noErr(t, err)
					left := map[string]string{"abcdef1-" + pid: lstart, "abcdef2-" + pid: "Fri Jan  2 00:00:00 1970", "abcdef3-" + self: strings.TrimSuffix(string(out), "\n")}
					for name, ls := range left {
						put(t, map[string]string{filepath.Join(home, ".cache", "munsu-lanes", name, ".holder"): name[8:] + "\t" + ls + "\n"})
					}
					swept = []string{filepath.Join(home, ".cache", "munsu-lanes", "abcdef1-"+pid), filepath.Join(home, ".cache", "munsu-lanes", "abcdef2-"+pid), ut + "m." + pid}
					kept = filepath.Join(home, ".cache", "munsu-lanes", "abcdef3-"+self)
					noErr(t, os.MkdirAll(swept[2], 0o700))
					t.Cleanup(func() { os.RemoveAll(swept[2]) })
				}
			}
			f, err := os.Create(filepath.Join(home, "out"))
			noErr(t, err)
			defer f.Close()
			c := exec.Command("sh", append([]string{filepath.Join(repo, "scripts", "lanes", "darwin.sh")}, strings.Fields(strings.ReplaceAll(r.args, "@", sha))...)...)
			pr, pw, err := os.Pipe()
			noErr(t, err)
			t.Cleanup(func() { pw.Close() })
			lr, lw, err := os.Pipe()
			noErr(t, err)
			defer lr.Close()
			c.Env, c.Stdout, c.Stderr, c.ExtraFiles = env, f, f, []*os.File{pr, lw}
			err = c.Start()
			pr.Close()
			lw.Close()
			noErr(t, err)
			done := make(chan error, 1)
			go func() { done <- c.Wait() }()
			at := map[string]string{"livelock": "; waiting", "hold": "held\n", "orphan": "held\n"}[r.kind]
			term := func() error { return c.Process.Signal(syscall.SIGTERM) }
			if r.kind == "orphan" {
				term = pw.Close
			}
			err = waitTerm(t, done, func() (string, bool) {
				data, _ := os.ReadFile(f.Name())
				log, _ := os.ReadFile(calls)
				return fmt.Sprintf("output %q, calls %q", data, log), at != "" && strings.Contains(string(data)+string(log), at)
			}, term, func() { c.Process.Kill() })
			data, _ := os.ReadFile(f.Name())
			log, _ := os.ReadFile(calls)
			got := string(data) + string(log)
			code := exitCode(t, err)
			if code != r.want || slices.ContainsFunc(r.tokens, func(tok string) bool { return !strings.Contains(got, tok) }) ||
				r.absent != "" && strings.Contains(got, r.absent) || strings.Count(string(data), "DARWIN EXIT=") > 1 || strings.Contains(string(log), "rex ") {
				t.Fatalf("exit %d, want %d; output %q; calls %q, want %q and no %q or rex", code, r.want, data, log, r.tokens, r.absent)
			}
			for _, l := range strings.Split(string(log), "\n") {
				if rest, ok := strings.CutPrefix(l, "root "); ok {
					os.RemoveAll(rest)
				}
			}
			// darwin.sh has exited, so its GUARD's TERM and KILL are already sent; 10 s bounds how long
			// a holder of fd 4 may hang after that, and is not tied to the GUARD's grace.
			lr.SetReadDeadline(time.Now().Add(10 * time.Second))
			if n, err := lr.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
				t.Errorf("a process of the run still holds fd 4 after it exited: read %d, %v", n, err)
			}
			for _, d := range []string{filepath.Join(home, ".cache", "munsu-lanes", sha[:7]+"-"+strconv.Itoa(c.Process.Pid)), ut + "m." + strconv.Itoa(c.Process.Pid)} {
				if _, err := os.Lstat(d); r.want != 2 && err == nil {
					t.Errorf("%s is left after the run", d)
				}
			}
			if _, err := os.Stat(filepath.Join(locks, "munsu-darwin.mutex")); err == nil {
				t.Errorf("the mutex is left held")
			}
			for _, d := range swept {
				if _, err := os.Lstat(d); err == nil {
					t.Errorf("%s of a gone runner is left", d)
				}
			}
			if _, err := os.Lstat(kept); kept != "" && err != nil {
				t.Errorf("%s of a live runner is gone", kept)
			}
			rl, _ := os.ReadFile(filepath.Join(run, "runner.log"))
			if kept := string(rl) == "first run\n"; kept != (r.kind == "livelock" || r.want == 2) {
				t.Errorf("runner.log %q: the first run's log is kept only while the run waits for the lock or refuses to start", rl)
			}
			if h, _ := os.ReadFile(filepath.Join(locks, "munsu-darwin", "holder")); (len(h) != 0) != (r.kind == "livelock") {
				t.Errorf("lock holder %q left, want it only for another run's live holder", h)
			}
			if r.name == "all lanes pass" {
				lines := strings.Split(strings.TrimSpace(string(data)), "\n")
				i := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, " sha "+sha) })
				if i < 0 || i+3 > len(lines) || !strings.HasSuffix(lines[i+1], " load: stub-uptime") || !strings.HasSuffix(lines[len(lines)-2], " load: stub-uptime") || !strings.Contains(lines[len(lines)-1], "DARWIN EXIT=0") {
					t.Errorf("output %q: want a load line after the sha line and one before the EXIT line", data)
				}
			}
			if r.name == "all lanes pass" && (!strings.Contains(string(log), "TMUX=unset HERDR_ENV=unset NO_COLOR=unset HERDR_CONFIG_PATH=unset REX_BLOCK=unset") || !strings.Contains(string(log), "HOME=munsu-lanes/"+sha[:7]) ||
				!slices.ContainsFunc(strings.Split(string(log), "\n"), func(l string) bool {
					return strings.Contains(l, "-run ^(TestRexLive)$") && strings.HasSuffix(l, " E2E_HOSTS=rex")
				})) {
				t.Errorf("calls %q lack the unset env or the run dir HOME", log)
			}
		})
	}
}

// TestLinux runs linux.sh with stub colima, docker, ps and sleep first on PATH under a temp HOME, from
// a copy of lanes/ inside a throwaway repo. The stub colima keeps the profile's state in
// $HOME/ci.state (no file: no profile; start waits while $HOME/hold.start exists, stop while
// $HOME/hold.stop does, or until fd 9, the read end of a pipe only the test writes, closes, as
// when the test dies, in one process that signals none; it refuses to hold with no fd 9); the stub docker insists on `--context colima-ci`, lists $HOME/containers for
// `ps -a`, and keeps the lane script of `run` in $HOME/lane.sh with rc STUB_RUN; the stub ps answers
// from $HOME/ps.tab ("pid field= value" lines), else the real ps, and appends $LC_ALL and $TZ to an
// lstart unless they are C and UTC0; the stub sleep, while $HOME/nap exists, runs it instead of
// sleeping. Every row runs with LC_ALL=en_US.UTF-8 TZ=ICT-7.
// A sweep row (run "") runs `linux.sh --sweep` with ci up and one colima-ci holder or one
// container; the e2e row runs `linux.sh <sha> e2e`; a slot record fills both slots. A row whose kind
// has an at token runs the script, TERMs its process group once the token is in the log and drops
// the hold; a nap row's nap frees the wait after its first check. A new profile is created with the
// shared sizes and a stopped one is started plainly; ci up with no lock holder aborts. tokens are in
// the log in order after its last start line, which holds one EXIT line, and no row leaves a mutex
// behind.
func TestLinux(t *testing.T) {
	real := map[string]string{}
	for _, n := range []string{"ps", "sleep"} {
		p, err := exec.LookPath(n)
		if err != nil {
			t.Skipf("the lanes need %s and this host has none", n)
		}
		real[n] = p
	}
	const st, st2 = "Mon Nov  2 10:00:00 2026", "Tue Nov  3 11:00:00 2026"
	const box = "munsu-linux-abc1234-4100001"
	const create, plain = "colima start -p ci --cpu 2 --memory 4 --disk 30 --activate=false", "colima start -p ci --activate=false"
	for _, r := range []struct {
		name, holder, slot, ps, container, run string
		want                                   int
		tokens                                 []string
		absent                                 string
	}{
		{"container of a held slot", "", "4100001\t" + st, "4100001 lstart= " + st + "\n", box, "", 0, []string{"colima stopped"}, "docker rm"},
		{"container whose runner is gone", "", "", "", box, "", 0, []string{"load: stub-uptime", "orphan container " + box, "docker rm " + box, "load: stub-uptime", "SWEEP EXIT=0"}, ""},
		{"container of a live runner in no slot", "", "", "4100001 lstart= " + st + "\n", box, "", 0, []string{"docker rm " + box}, ""},
		{"container whose slot records another start", "", "4100001\t" + st, "4100001 lstart= " + st2 + "\n", box, "", 0, []string{"docker rm " + box}, ""},
		{"TERM while waiting for a slot", "", "4100001\t" + st, "4100001 lstart= " + st + "\n", "", "term", 143, []string{"both munsu-linux slots held", "LINUX EXIT=143"}, "slot 1 of 2"},
		{"TERM during the final release", "", "", "", "", "release", 0, []string{"colima stopped", "LINUX EXIT=0"}, "INTERRUPTED"},
		{"TERM during colima start", "", "", "", "", "start", 143, []string{"colima start ci", "LINUX EXIT=143"}, "run (bound"},
		{"the test dies during colima start", "", "", "", "", "orphan", 0, []string{"colima start ci", "LINUX EXIT=0"}, "INTERRUPTED"},
		{"colima lock of another owner, then freed", "", "", "", "", "lockwait", 0, []string{"lock held by: stuck: x; waiting", create, "LINUX EXIT=0"}, "ABORT"},
		{"holder whose runner lives", "4100002", "", "4100002 lstart= " + st + "\n", "", "", 0, []string{"live holders 4100002"}, "colima stopped"},
		{"holder whose pid has another start", "4100002", "", "4100002 lstart= " + st2 + "\n", "", "", 0, []string{"colima stopped"}, "live holders"},
		{"run fails", "", "", "", "", "1", 1, []string{"LINUX EXIT=1"}, "LINUX EXIT=0"},
		{"run passes, a new profile is created", "", "", "", "", "0", 0, []string{"load: stub-uptime", create, "colima stopped", "load: stub-uptime", "LINUX EXIT=0"}, "LINUX EXIT=1"},
		{"run passes, a stopped profile is started plainly", "", "", "", "", "stopped", 0, []string{plain, "colima stopped", "LINUX EXIT=0"}, "--cpu"},
		{"ci up with no lock holder", "", "", "", "", "orphanci", 3, []string{"ABORT: ci is 'Running'", "LINUX EXIT=3"}, "run (bound"},
		{"e2e mode", "", "", "", "", "e2e", 0, []string{"=== linux.sh e2e run", "LINUX EXIT=0"}, "ABORT"},
		{"ps cannot read the runner's group", "", "", "", "", "psfail", 2, []string{"linux.sh: ps does not show pid", "leading its process group"}, ""},
	} {
		t.Run(r.name, func(t *testing.T) {
			kind := map[string]struct {
				at, hold, nap string
			}{
				"term":     {"; waiting", "", ""},
				"release":  {"holding hold.stop", "stop", ""},
				"start":    {"colima start ci", "start", ""},
				"orphan":   {"colima start ci", "start", ""},
				"lockwait": {"", "", `rm -rf "$HOME/.cache/munsu-lanes/locks/colima-ci"`},
				"psfail":   {"\x00 never logged", "", ""},
			}[r.run]
			home, bin := t.TempDir(), t.TempDir()
			locks := filepath.Join(home, ".cache", "munsu-lanes", "locks")
			files := map[string]string{
				filepath.Join(home, "ps.tab"):     r.ps,
				filepath.Join(home, "containers"): r.container,
				filepath.Join(bin, "ps"): "#!/bin/sh\n[ \"$2\" = pgid= ] && [ -f \"$HOME/ps.fail\" ] && exit 1\nv=$(awk -v f=\"$2\" -v p=\"$4\" '$1 == p && $2 == f { sub(/^[^ ]+ [^ ]+ /, \"\"); print }' \"$HOME/ps.tab\")\n" +
					"[ \"$2\" != lstart= ] || [ \"$LC_ALL/$TZ\" = C/UTC0 ] || v=${v:+\"$v $LC_ALL $TZ\"}\n" +
					"[ -n \"$v\" ] && { printf '%s\\n' \"$v\"; exit 0; }\nexec " + real["ps"] + " \"$@\"\n",
				filepath.Join(bin, "uptime"): "#!/bin/sh\necho stub-uptime\n",
				filepath.Join(bin, "sleep"):  "#!/bin/sh\n[ -f \"$HOME/nap\" ] || exec " + real["sleep"] + " \"$@\"\n. \"$HOME/nap\"\n",
				filepath.Join(bin, "colima"): `#!/bin/sh
hold() {
  [ -f "$1" ] || return 0
  echo "colima stub: holding ${1##*/}"
  perl -e 'open(my $p, "<&=", 9) or exit 9; my $r = ""; vec($r, 9, 1) = 1;
    while (-f $ARGV[0]) { my $x = $r; next unless select($x, undef, undef, 0.1) > 0; last unless sysread($p, my $b, 1) }' "$1" ||
    { echo "colima stub: no owner pipe on fd 9"; exit 9; }
}
case $1 in
list) [ -f "$HOME/ci.state" ] && echo "ci $(cat "$HOME/ci.state") aarch64";;
start) echo "colima $*"; hold "$HOME/hold.start"; echo Running > "$HOME/ci.state";;
stop) hold "$HOME/hold.stop"; echo Stopped > "$HOME/ci.state"; echo 'colima stopped';;
esac
`,
				filepath.Join(bin, "docker"): `#!/bin/sh
[ "$1 $2" = "--context colima-ci" ] || { echo "docker without the colima-ci context: $*"; exit 99; }
shift 2
case $1 in
ps) [ "$2" = -a ] && cat "$HOME/containers";;
rm) echo "docker rm $3";;
run) echo "$*" > "$HOME/run.args"; for a; do c=$a; done; r=${c#echo }; printf '%s\n' "${r%% |*}" | base64 -d > "$HOME/lane.sh"; cat > /dev/null; echo 'LANE1 OK'; exit "${STUB_RUN:-0}";;
esac
`,
			}
			if r.run == "" || r.run == "orphanci" {
				files[filepath.Join(home, "ci.state")] = "Running\n"
			}
			if r.run == "stopped" {
				files[filepath.Join(home, "ci.state")] = "Stopped\n"
			}
			if r.run == "" {
				lk := filepath.Join(locks, "colima-ci")
				files[filepath.Join(lk, "owner")] = "ci shared holders\n"
				if r.holder != "" {
					files[filepath.Join(lk, "holders", r.holder)] = r.holder + "\t" + st + "\n"
				} else if err := os.MkdirAll(filepath.Join(lk, "holders"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if r.slot != "" {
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
			if r.run == "psfail" {
				files[filepath.Join(home, "ps.fail")] = ""
			}
			if r.run == "lockwait" {
				files[filepath.Join(locks, "colima-ci", "owner")] = "stuck: x\n"
			}
			put(t, files)
			run := "0"
			if _, err := strconv.Atoi(r.run); err == nil {
				run = r.run
			}
			env := append(os.Environ(), "HOME="+home, "PATH="+bin+":"+os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "STUB_RUN="+run, "LC_ALL=en_US.UTF-8", "TZ=ICT-7")
			repo, sha := laneRepo(t, env)
			lanes := filepath.Join(repo, "scripts", "lanes")
			c := exec.Command("sh", filepath.Join(lanes, "linux.sh"), "--sweep")
			log, start := filepath.Join(home, ".cache", "munsu-lanes", "reports", "linux", "sweep.log"), "=== linux.sh "
			if r.run == "e2e" {
				c = exec.Command("sh", filepath.Join(lanes, "linux.sh"), sha, "e2e")
				log = filepath.Join(home, ".cache", "munsu-lanes", "reports", "linux", sha[:7]+"-e2e.log")
			} else if r.run != "" {
				c = exec.Command("sh", filepath.Join(lanes, "linux.sh"), sha)
				log = filepath.Join(home, ".cache", "munsu-lanes", "reports", "linux", sha[:7]+".log")
			}
			pr, pw, err := os.Pipe()
			noErr(t, err)
			t.Cleanup(func() { pw.Close(); pr.Close() })
			// fd 8 is the write end of a pipe the test reads: EOF on it once the run exits proves that
			// no process still holds fd 8, so the held stub, which keeps it open until it exits, is
			// gone; it says nothing of a process that closed fd 8 first. Both ends close on any
			// return; the test closes lw itself right after Start, so the EOF can come.
			lr, lw, err := os.Pipe()
			noErr(t, err)
			defer lr.Close()
			defer lw.Close()
			// fd 9: linux.sh takes fd 3 for itself.
			c.Env, c.ExtraFiles = env, []*os.File{nil, nil, nil, nil, nil, lw, pr}
			var out []byte
			if kind.at != "" {
				c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				// A file, not a pipe, so the wait never hangs on a lane child holding it open.
				of, ferr := os.Create(filepath.Join(home, "out"))
				if ferr != nil {
					t.Fatal(ferr)
				}
				defer of.Close()
				c.Stdout, c.Stderr = of, of
				err = c.Start()
				pr.Close()
				lw.Close()
				noErr(t, err)
				done := make(chan error, 1)
				go func() { done <- c.Wait() }()
				err = waitTerm(t, done, func() (string, bool) {
					data, _ := os.ReadFile(log)
					return fmt.Sprintf("log %q", data), strings.Contains(string(data), kind.at)
				}, func() error {
					if r.run == "orphan" {
						return pw.Close()
					}
					err := syscall.Kill(-c.Process.Pid, syscall.SIGTERM)
					if err == nil {
						os.Remove(filepath.Join(home, "hold."+kind.hold))
					}
					return err
				}, func() { syscall.Kill(-c.Process.Pid, syscall.SIGKILL) })
				out, _ = os.ReadFile(of.Name())
			} else {
				of, ferr := os.Create(filepath.Join(home, "out"))
				if ferr != nil {
					t.Fatal(ferr)
				}
				defer of.Close()
				c.Stdout, c.Stderr = of, of
				err = c.Start()
				pr.Close()
				lw.Close()
				if err == nil {
					err = c.Wait()
				}
				out, _ = os.ReadFile(of.Name())
			}
			code := exitCode(t, err)
			lr.SetReadDeadline(time.Now().Add(10 * time.Second))
			if n, rerr := lr.Read(make([]byte, 1)); n != 0 || !errors.Is(rerr, io.EOF) {
				t.Errorf("a process of the run still holds fd 8 after it exited: read %d, %v", n, rerr)
			}
			data, _ := os.ReadFile(log)
			i := strings.LastIndex(string(data), start)
			last := string(data)[max(i, 0):]
			rest, ordered := last, true
			for _, tok := range r.tokens {
				j := strings.Index(rest, tok)
				ordered = ordered && j >= 0
				rest = rest[max(j, 0):]
			}
			if r.want == 2 {
				if code != 2 || len(data) != 0 || slices.ContainsFunc(r.tokens, func(tok string) bool { return !strings.Contains(string(out), tok) }) {
					t.Fatalf("exit %d, want 2 before any log with %q; output %q, log %q", code, r.tokens, out, data)
				}
				return
			}
			if code != r.want || i < 0 || !ordered || r.absent != "" && strings.Contains(last, r.absent) ||
				strings.Count(last, " EXIT=") != 1 {
				t.Fatalf("exit %d, want %d; output %q; log after its last start line %q, want %q, one EXIT and no %q", code, r.want, out, last, r.tokens, r.absent)
			}
			if _, err := os.Stat(filepath.Join(locks, "colima-ci.mutex")); err == nil {
				t.Fatalf("the mutex is left held; log %q", last)
			}
			if r.name == "run passes, a new profile is created" {
				lines := strings.Split(strings.TrimSpace(last), "\n")
				if len(lines) < 4 || !strings.HasSuffix(lines[1], " load: stub-uptime") || !strings.HasSuffix(lines[len(lines)-2], " load: stub-uptime") || !strings.Contains(lines[len(lines)-1], "LINUX EXIT=0") {
					t.Errorf("log %q: want a load line after the start line and one before the EXIT line", last)
				}
			}
			lane, _ := os.ReadFile(filepath.Join(home, "lane.sh"))
			if r.run == "0" && (!strings.Contains(string(lane), "shellcheck scripts/*.sh scripts/lanes/*.sh") || !strings.Contains(string(lane), "staticcheck ./...")) {
				t.Fatalf("the container's lane script %q runs no shellcheck or staticcheck in lane 1", lane)
			}
			if r.run == "0" {
				lib, _ := os.ReadFile("lanes/lib.sh")
				sc := regexp.MustCompile(`(?m)^SCV=(\S+)$`).FindSubmatch(lib)
				st := regexp.MustCompile(`(?m)^STV=(\S+)$`).FindSubmatch(lib)
				args, _ := os.ReadFile(filepath.Join(home, "run.args"))
				if sc == nil || st == nil || !strings.Contains(string(args), "-sc"+string(sc[1])+"-st"+string(st[1])+"-") || !strings.Contains(string(args), "-e GOTOOLCHAIN=local ") {
					t.Fatalf("docker run %q lacks lib.sh SCV %q and STV %q in the image tag, or GOTOOLCHAIN=local", args, sc, st)
				}
			}
			if r.run == "e2e" && slices.ContainsFunc([]string{"&& unset HERDR_ACTION ", " TMUX TMUX_PANE NO_COLOR && { E2E_HOSTS=tmux go test -race ", "-timeout 20m -skip '^(TestHerdrLive|", "|/^herdr$' -v ./e2e/", "; go test -race -count=1 -p 2 -timeout 5m -run '^(TestSessionDiff|"},
				func(tok string) bool { return !strings.Contains(string(lane), tok) }) {
				t.Fatalf("the container's lane script %q lacks the unset list or the tmux and gate lines", lane)
			}
		})
	}
}

func noErr(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
