package scripts

import (
	"bytes"
	"cmp"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Run as config, layout or harness, the fake is the munsu next to it, which pty-capture.sh asks
// for the config, user layouts and adapters of the copy. Otherwise it takes the marker path, a
// tmux socket to talk to ("-" none, "@root" the pane's own, "env:<path>" through $TMUX instead of
// -S, "label:<name>" through -L), "cwd" to leave detached processes behind that their cwd ties to
// the root, one with an empty environment, "argv" to leave ones that only their argv ties to it,
// and the path of a binary that sleeps when run with "pty-sleeper". It lists sessions before it
// prints, so a refusal reaches the outer script before the capture. With <marker>.hold present
// it then holds the pane until the script's reap ends it, so the pane cannot die before a signal
// the test sends.
const fakeBinary = `#!/bin/sh
case $1 in config | layout | harness) exec "$(dirname "$0")/munsu" "$@" ;; esac
printf ran > "$1"
env > "$1.env"
cat "$HOME/.munsu/config.yaml" > "$1.config" 2>/dev/null
command -v munsu > "$1.which"
command -v hx-cmd >> "$1.which"
command -v herdr > "$1.herdr" 2>&1
case $2 in
-) ;;
@root) tmux -S "$TMUX_TMPDIR/sock" list-sessions > "$1.tmux" 2>&1 ;;
env:@root) TMUX="$TMUX_TMPDIR/sock,1,0" tmux list-sessions > "$1.tmux" 2>&1 ;;
env:*) TMUX="${2#env:},1,0" tmux list-sessions > "$1.tmux" 2>&1 ;;
label:*) tmux -L "${2#label:}" list-sessions > "$1.tmux" 2>&1 ;;
*) tmux -S "$2" list-sessions > "$1.tmux" 2>&1 ;;
esac
case $3 in
cwd)
	env -i "$(command -v perl)" -MPOSIX -e 'POSIX::setsid(); exec @ARGV' "$4" pty-sleeper </dev/null >/dev/null 2>&1 &
	echo $! > "$1.pids"
	mkdir -p "$HOME/.munsu"
	tmux -S "$HOME/.munsu/tmux.sock" new-session -d -s x 'sleep 301'
	tmux -S "$HOME/.munsu/tmux.sock" display-message -p -t x '#{pid} #{pane_pid}' >> "$1.pids"
	;;
argv)
	(cd / && exec env -i "$(command -v perl)" -MPOSIX -e 'POSIX::setsid(); exec @ARGV' "$4" pty-sleeper "$HOME/argv") </dev/null >/dev/null 2>&1 &
	echo $! > "$1.pids"
	tmux -S "$TMUX_TMPDIR/sock" display-message -p '#{pid}' >> "$1.pids"
	;;
esac
if [ -f "$1.pids" ]; then
	sleep 1
	for p in $(cat "$1.pids"); do kill -0 "$p" && echo "$p up" >> "$1.alive"; done
fi
printf '\033[38;2;10;20;30mTRUECOLOR-OK\033[0m\n'
[ ! -e "$1.hold" ] || exec sleep 60
`

const fakeTmux = `#!/bin/sh
printf '%s\n' "$@" > "$(dirname "$0")/../called"
`

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "pty-sleeper" {
		time.Sleep(10 * time.Minute)
		return
	}
	os.Exit(m.Run())
}

type row struct {
	name string
	// mode: "script" runs pty-capture.sh, "guard" runs pty-guard.sh as the pane does, "wrapper"
	// runs the pane's tmux
	mode string
	// script mode
	// fixture: temp, real, parent-of-real, inside-real, file, link-to-real, link-to-temp,
	// inner-link, inner-fifo, names-real, names-temp, unreadable, config-outside,
	// config-relative, config-escaped, config-flow, config-worktree, config-inside
	fixture string
	bin     string // abs, relative, noexec
	outdir  string // ok, missing, unreadable
	// tmpdir: "" for a short dir under /tmp, real for the real home, tmp for /tmp, limit and long
	// for a tmux socket path of 103 and 104 bytes
	tmpdir string
	// sock: "" for none, root or root-env for the pane's own socket, decoy or decoy-env for a
	// server outside the root, decoy-label for one reached through a -L label with slashes, label
	// for a plain -L label
	sock   string
	detach string // cwd or argv: what alone ties the fake's detached processes to the root
	hup    bool   // send SIGHUP once the detached processes are up
	// guard mode
	env string // clean, herdr, herdr-on-path, home-unset, home-real, home-wrong, tmpdir-outside
	// wrapper mode: @out is a socket outside the root, @in one under it, @outdir and @indir their
	// directories, @link a symlink under the root that points at @out
	args []string
	wenv []string
	// both
	refused string // empty: the fake must run; otherwise the output substring
	ranFake bool   // the refusal comes after the fake started
	late    bool   // the refusal comes after the root is made, before the fake starts
	// the exit code of a row that is not refused
	wantCode int
}

var rows = []row{
	{name: "fixture is the real home", mode: "script", fixture: "real", refused: "is, contains, or is inside the real home"},
	{name: "fixture is a temp home", mode: "script", fixture: "temp"},
	{name: "fixture contains the real home", mode: "script", fixture: "parent-of-real", refused: "is, contains, or is inside the real home"},
	{name: "fixture is inside the real home", mode: "script", fixture: "inside-real", refused: "is, contains, or is inside the real home"},
	{name: "fixture is a symlink to the real home", mode: "script", fixture: "link-to-real", refused: "is, contains, or is inside the real home"},
	{name: "fixture is a symlink to a temp home", mode: "script", fixture: "link-to-temp"},
	{name: "fixture holds a symlink", mode: "script", fixture: "inner-link", refused: "holds a symlink"},
	{name: "fixture holds a FIFO", mode: "script", fixture: "inner-fifo", refused: "holds a symlink or special file"},
	{name: "fixture file names the real home", mode: "script", fixture: "names-real", refused: "fixture home names the real home"},
	{name: "fixture file names a temp path", mode: "script", fixture: "names-temp"},
	{name: "fixture config names a path outside the fixture home", mode: "script", fixture: "config-outside", refused: "not an absolute path inside the copy", late: true},
	{name: "fixture config names a relative path", mode: "script", fixture: "config-relative", refused: "not an absolute path inside the copy", late: true},
	{name: "fixture config names an outside path in YAML escapes", mode: "script", fixture: "config-escaped", refused: "not an absolute path inside the copy", late: true},
	{name: "fixture config names an outside path in a JSON-style flow", mode: "script", fixture: "config-flow", refused: "not an absolute path inside the copy", late: true},
	{name: "fixture config names a linked worktree of an outside repo", mode: "script", fixture: "config-worktree", refused: "whose git common dir", late: true},
	{name: "fixture config names paths inside the fixture home", mode: "script", fixture: "config-inside"},
	{name: "fixture is unreadable", mode: "script", fixture: "unreadable", refused: "fixture home is not readable"},
	{name: "fixture is a file", mode: "script", fixture: "file", refused: "fixture home is not a directory"},
	{name: "relative binary", mode: "script", bin: "relative", refused: "not an absolute path"},
	{name: "binary not executable", mode: "script", bin: "noexec", refused: "not an executable file"},
	{name: "output dir missing", mode: "script", outdir: "missing", refused: "output dir is missing"},
	{name: "output dir unreadable", mode: "script", outdir: "unreadable", refused: "output dir is not readable"},
	{name: "TMPDIR is the real home", mode: "script", tmpdir: "real", refused: "TMPDIR is, contains, or is inside the real home"},
	{name: "TMPDIR too long for tmux sockets", mode: "script", tmpdir: "long", refused: "TMPDIR is too long for tmux sockets"},
	{name: "TMPDIR at the tmux socket limit", mode: "script", tmpdir: "limit"},
	{name: "fixture socket outside the root", mode: "script", sock: "decoy", refused: "tmux socket outside the root", ranFake: true},
	{name: "fixture socket under the root", mode: "script", sock: "root"},
	{name: "-L label reaches a server outside the root", mode: "script", sock: "decoy-label", tmpdir: "tmp", refused: "tmux socket label holds a slash", ranFake: true},
	{name: "-L label without a slash", mode: "script", sock: "label", tmpdir: "tmp"},
	{name: "TMUX names a server outside the root", mode: "script", sock: "decoy-env", refused: "tmux socket outside the root", ranFake: true},
	{name: "TMUX names the pane server", mode: "script", sock: "root-env"},
	{name: "binary leaves detached processes", mode: "script", detach: "cwd"},
	{name: "binary leaves processes only their argv ties to the root", mode: "script", detach: "argv"},
	{name: "script receives SIGHUP mid-wait", mode: "script", detach: "cwd", hup: true, wantCode: 129},
	{name: "-S outside the root", mode: "wrapper", args: []string{"-S", "@out", "list-panes"}, refused: "tmux socket outside the root"},
	{name: "-S under the root", mode: "wrapper", args: []string{"-S", "@in", "list-panes"}},
	{name: "-S attached, outside the root", mode: "wrapper", args: []string{"-S@out", "list-panes"}, refused: "tmux socket outside the root"},
	{name: "-S attached, under the root", mode: "wrapper", args: []string{"-S@in", "list-panes"}},
	{name: "combined flags with -S outside the root", mode: "wrapper", args: []string{"-uS", "@out", "list-panes"}, refused: "tmux socket outside the root"},
	{name: "combined flags with -S under the root", mode: "wrapper", args: []string{"-uS", "@in", "list-panes"}},
	{name: "-S is a symlink to a socket outside the root", mode: "wrapper", args: []string{"-S", "@link", "list-panes"}, refused: "tmux socket is a symlink"},
	{name: "no -S, TMUX_TMPDIR outside the root", mode: "wrapper", args: []string{"list-panes"}, wenv: []string{"TMUX_TMPDIR=@outdir"}, refused: "tmux socket outside the root"},
	{name: "no -S, TMUX_TMPDIR under the root", mode: "wrapper", args: []string{"list-panes"}},
	{name: "no -S, TMUX_TMPDIR missing so tmux falls back to /tmp", mode: "wrapper", args: []string{"list-panes"}, wenv: []string{"TMUX_TMPDIR=@indir/missing"}, refused: "tmux socket outside the root"},
	{name: "-L label leaves the socket directory", mode: "wrapper", args: []string{"-L", "../x", "list-panes"}, refused: "tmux socket label holds a slash"},
	{name: "-L label without a slash", mode: "wrapper", args: []string{"-L", "human", "list-panes"}},
	{name: "-L, TMUX_TMPDIR outside the root", mode: "wrapper", args: []string{"-L", "human", "list-panes"}, wenv: []string{"TMUX_TMPDIR=@outdir"}, refused: "tmux socket outside the root"},
	{name: "TMUX names a socket outside the root", mode: "wrapper", args: []string{"send-keys", "x"}, wenv: []string{"TMUX=@out,1,0"}, refused: "tmux socket outside the root"},
	{name: "TMUX names a socket under the root", mode: "wrapper", args: []string{"send-keys", "x"}, wenv: []string{"TMUX=@in,1,0"}},
	{name: "TMUX outside the root is ignored with -L", mode: "wrapper", args: []string{"-L", "x", "list-panes"}, wenv: []string{"TMUX=@out,1,0"}},
	{name: "unknown tmux flag", mode: "wrapper", args: []string{"-Z", "list-panes"}, refused: "tmux flag not understood"},
	{name: "-S after the command is not a socket", mode: "wrapper", args: []string{"-L", "human", "capture-pane", "-S", "-5"}},
	{name: "pane has a HERDR_ variable", mode: "guard", env: "herdr", refused: "HERDR_"},
	{name: "pane env is clean", mode: "guard", env: "clean"},
	{name: "pane PATH reaches a herdr binary", mode: "guard", env: "herdr-on-path", refused: "herdr is reachable on PATH"},
	{name: "pane HOME is unset", mode: "guard", env: "home-unset", refused: "HOME is unset"},
	{name: "pane HOME is the real home", mode: "guard", env: "home-real", refused: "HOME is the real home"},
	{name: "pane HOME is elsewhere", mode: "guard", env: "home-wrong", refused: "HOME is not"},
	{name: "pane TMUX_TMPDIR is outside the root", mode: "guard", env: "tmpdir-outside", refused: "TMUX_TMPDIR is not under"},
}

type result struct {
	stdout, stderr string
	code           int
	root           string // the script's or guard's root
	ran            string // exists once the fake or the real tmux ran
	wantPath       string // PATH the fake must see; empty for wrapper rows
}

func realHome(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("/bin/sh", "-c", `eval echo ~"$(id -un)"`).Output()
	if err != nil {
		t.Fatalf("passwd home: %v", err)
	}
	home := strings.TrimSpace(string(out))
	if !filepath.IsAbs(home) {
		t.Fatalf("passwd home %q is not absolute", home)
	}
	return home
}

func script(t *testing.T, name string) string {
	t.Helper()
	p, err := filepath.Abs(name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func mkdir(t *testing.T, p string) string {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func write(t *testing.T, p, body string, mode os.FileMode) string {
	t.Helper()
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// locked makes dir unreadable until the test ends.
func locked(t *testing.T, dir string) string {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Fatalf("chmod 000 is no barrier for root; run the tests as a non-root user")
	}
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	return dir
}

func tempHome(t *testing.T) string {
	t.Helper()
	h := mkdir(t, filepath.Join(t.TempDir(), "fixture"))
	write(t, filepath.Join(h, ".keep"), "x", 0o644)
	return h
}

func fixtureDir(t *testing.T, kind, real string) string {
	t.Helper()
	switch kind {
	case "real":
		return real
	case "parent-of-real":
		return filepath.Dir(real)
	case "inside-real":
		entries, _ := os.ReadDir(real)
		for _, e := range entries {
			p := filepath.Join(real, e.Name())
			if fi, err := os.Lstat(p); err != nil || !fi.IsDir() {
				continue
			}
			if _, err := os.ReadDir(p); err == nil {
				return p
			}
		}
		t.Fatalf("no readable directory inside the real home %s", real)
	case "temp":
		h := tempHome(t)
		write(t, filepath.Join(mkdir(t, filepath.Join(h, ".munsu", "layouts")), "mine.yaml"), "roles:\n    soldier: {harness: [hw, .hw], count: 1, access: write, hand_in: true}\n", 0o644)
		return h
	case "names-real":
		h := tempHome(t)
		write(t, filepath.Join(h, "config.yaml"), "path: "+real+"/repo\n", 0o644)
		return h
	case "names-temp":
		h := tempHome(t)
		write(t, filepath.Join(h, "config.yaml"), "path: "+h+"/repo\n", 0o644)
		return h
	case "config-outside", "config-relative", "config-escaped", "config-flow":
		h := tempHome(t)
		out := t.TempDir() + "/repo"
		body := map[string]string{
			"config-outside":  "projects:\n    app:\n        path: " + out + "\n",
			"config-relative": "projects:\n    app:\n        path: ../repo\n",
			"config-escaped":  `projects: {app: {path: "` + strings.ReplaceAll(out, "/", `\x2F`) + `"}}` + "\n",
			"config-flow":     `projects: {"app": {"path":` + out + "}}\n",
		}[kind]
		write(t, filepath.Join(mkdir(t, filepath.Join(h, ".munsu")), "config.yaml"), body, 0o644)
		return h
	case "config-worktree", "config-inside":
		h := tempHome(t)
		m := mkdir(t, filepath.Join(h, ".munsu"))
		write(t, filepath.Join(m, "config.yaml"), "defaults:\n    roles:\n        soldier:\n            harness:\n                - hx\n        reviewer:\n            harness: [hy]\nprojects:\n    app:\n        path: "+h+"/repo\n", 0o644)
		hs := mkdir(t, filepath.Join(m, "harnesses"))
		write(t, filepath.Join(hs, "hx.yaml"), "name: hx\ncommand: [hx-cmd]\nversion_cmd: [hx-cmd, --version]\n", 0o644)
		write(t, filepath.Join(hs, "hy.yaml"), "name: hy\ncommand: [hy-cmd]\nversion_cmd: [hy-ver, --version]\n", 0o644)
		ls := mkdir(t, filepath.Join(m, "layouts"))
		write(t, filepath.Join(ls, "mine.yaml"), "roles:\n    soldier: {harness: [hz], count: 1, access: write, hand_in: true}\n", 0o644)
		write(t, filepath.Join(ls, "bad.yaml"), "roles: [\n", 0o644)
		repo := filepath.Join(h, "repo")
		if kind == "config-worktree" {
			orig := filepath.Join(t.TempDir(), "orig")
			git(t, "init", "-q", orig)
			git(t, "-C", orig, "commit", "-q", "--allow-empty", "-m", "init")
			git(t, "-C", orig, "worktree", "add", "-q", repo)
		} else {
			git(t, "init", "-q", repo)
		}
		return h
	case "unreadable":
		return locked(t, mkdir(t, filepath.Join(t.TempDir(), "locked")))
	case "file":
		return write(t, filepath.Join(t.TempDir(), "file"), "x", 0o644)
	case "link-to-real":
		link := filepath.Join(t.TempDir(), "h")
		symlink(t, real, link)
		return link
	case "link-to-temp":
		link := filepath.Join(t.TempDir(), "h")
		symlink(t, tempHome(t), link)
		return link
	case "inner-link":
		h := tempHome(t)
		symlink(t, real, filepath.Join(h, "h"))
		return h
	case "inner-fifo":
		h := tempHome(t)
		if err := syscall.Mkfifo(filepath.Join(h, "fifo"), 0o644); err != nil {
			t.Fatal(err)
		}
		return h
	}
	return tempHome(t)
}

// git runs git past the Human's global and system config, whose hooks, signing or fsmonitor
// would act on a fixture repo.
func git(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@localhost"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func run(cmd *exec.Cmd) (stdout, stderr string, code int) {
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		code = ee.ExitCode()
	default:
		code = -1
		e.WriteString(err.Error())
	}
	return o.String(), e.String(), code
}

func envWithout(prefixes ...string) []string {
	var out []string
	for _, kv := range os.Environ() {
		keep := true
		for _, p := range prefixes {
			if strings.HasPrefix(kv, p) {
				keep = false
			}
		}
		if keep {
			out = append(out, kv)
		}
	}
	return out
}

// decoy starts a tmux server outside any root, as a fixture copied from a real ~/.munsu would
// point at, and returns its socket. It lives under /tmp, so its socket path never depends on the
// caller's TMPDIR.
func decoy(t *testing.T) string {
	t.Helper()
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatalf("tmux is required: %v", err)
	}
	dir, err := os.MkdirTemp("/tmp", "d")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "s")
	tm := func(args ...string) ([]byte, error) {
		c := exec.Command("env", append([]string{"-i", "HOME=" + dir, "PATH=/usr/bin:/bin", "TMUX_TMPDIR=" + dir, tmux, "-S", sock, "-f", "/dev/null"}, args...)...)
		return c.CombinedOutput()
	}
	if out, err := tm("new-session", "-d", "-s", "decoy-session", "cat"); err != nil {
		t.Fatalf("decoy server: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		tm("kill-server")
		os.RemoveAll(dir)
	})
	return sock
}

func TestPtyCapture(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Fatalf("tmux is required: %v", err)
	}
	real := realHome(t)
	munsu = filepath.Join(t.TempDir(), "munsu")
	if out, err := exec.Command("go", "build", "-o", munsu, "github.com/minhtri2710/munsu").CombinedOutput(); err != nil {
		t.Fatalf("build munsu: %v\n%s", err, out)
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			var res result
			switch r.mode {
			case "script":
				res = runScript(t, r, real)
			case "guard":
				res = runGuard(t, r, real)
			case "wrapper":
				res = runWrapper(t, r)
			}
			if r.refused != "" {
				if res.code == 0 {
					t.Fatalf("want a refusal containing %q, got exit 0\nstdout:\n%s\nstderr:\n%s", r.refused, res.stdout, res.stderr)
				}
				if got := res.stderr + res.stdout; !strings.Contains(got, "pty-capture: refused: ") || !strings.Contains(got, r.refused) {
					t.Fatalf("want refusal containing %q\nstdout:\n%s\nstderr:\n%s", r.refused, res.stdout, res.stderr)
				}
				if _, err := os.Stat(res.ran); err == nil && !r.ranFake {
					t.Fatal("the refused command ran")
				}
				return
			}
			if res.code != r.wantCode {
				t.Fatalf("exit %d, want %d\nstdout:\n%s\nstderr:\n%s", res.code, r.wantCode, res.stdout, res.stderr)
			}
			if _, err := os.Stat(res.ran); err != nil {
				t.Fatalf("the command did not run: %v", err)
			}
			if r.mode == "wrapper" {
				return
			}
			assertCleanEnv(t, res.ran+".env", real, res.root, res.wantPath)
			if b, err := os.ReadFile(res.ran + ".herdr"); err != nil || len(b) != 0 {
				t.Fatalf("herdr resolves inside the binary: %q, %v", b, err)
			}
		})
	}
}

// shortTmp is a dir under /tmp, so no row depends on the caller's TMPDIR. With size set, the
// resolved tmux-<uid>/default socket path pty-capture.sh checks is size bytes long.
func shortTmp(t *testing.T, size int) string {
	base, err := os.MkdirTemp("/tmp", "pc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	if size == 0 {
		return base
	}
	resolved, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	tail := "/pty-capture.XXXXXX/tmux/tmux-" + strconv.Itoa(os.Getuid()) + "/default"
	return mkdir(t, filepath.Join(base, strings.Repeat("d", size-len(resolved)-1-len(tail))))
}

// munsu is the binary TestPtyCapture builds, which each fake runs as config, layout or harness.
var munsu string

func runScript(t *testing.T, r row, real string) (res result) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "marker")
	bin := write(t, filepath.Join(t.TempDir(), "fake"), fakeBinary, 0o755)
	symlink(t, munsu, filepath.Join(filepath.Dir(bin), "munsu"))
	switch r.bin {
	case "relative":
		bin = filepath.Base(bin)
	case "noexec":
		bin = write(t, filepath.Join(t.TempDir(), "fake"), fakeBinary, 0o644)
	}
	out := mkdir(t, filepath.Join(t.TempDir(), "out"))
	switch r.outdir {
	case "missing":
		out = filepath.Join(t.TempDir(), "absent")
	case "unreadable":
		locked(t, out)
	}
	sock, detach := "-", cmp.Or(r.detach, "0")
	switch r.sock {
	case "root":
		sock = "@root"
	case "root-env":
		sock = "env:@root"
	case "decoy":
		sock = decoy(t)
	case "decoy-env":
		sock = "env:" + decoy(t)
	case "decoy-label":
		// From /tmp/pty-capture.X/tmux/tmux-UID, four levels up is /.
		sock = "label:../../../../" + strings.TrimPrefix(decoy(t), "/")
	case "label":
		sock = "label:human"
	}
	// A hup row's wait outlasts runHup's 20s wait for the fake.
	text, wait := "TRUECOLOR-OK", "10"
	if r.hup {
		text, wait = "NEVER", "30"
	}
	fixture := fixtureDir(t, r.fixture, real)
	// config-inside's harness commands share their dir with a herdr, as ~/.local/bin can, and
	// with hx-cmd's interpreter, which hy-cmd's sh is not.
	path, hx := os.Getenv("PATH"), ""
	if r.fixture == "config-inside" {
		hx = mkdir(t, filepath.Join(t.TempDir(), "hx"))
		write(t, filepath.Join(hx, "hx-cmd"), "#!/usr/bin/env hx-interp\n", 0o755)
		write(t, filepath.Join(hx, "hx-interp"), "#!/bin/sh\n", 0o755)
		write(t, filepath.Join(hx, "hy-cmd"), "#!/usr/bin/env sh\n", 0o755)
		write(t, filepath.Join(hx, "herdr"), "#!/bin/sh\n", 0o755)
		path = hx + ":" + path
	}
	cmd := exec.Command("/bin/sh", script(t, "pty-capture.sh"),
		"-b", bin, "-H", fixture, "-s", "40x16", "-o", out, "-t", wait,
		"-w", text, "-c", "shot", "--", marker, sock, detach, exe)
	cmd.Env = append(envWithout("HERDR_", "HOME=", "PTY_CANARY=", "TMPDIR=", "PATH="),
		"HERDR_ENV=1", "HERDR_PANE_ID=1", "HOME="+real, "PTY_CANARY=leak", "PATH="+path)
	switch {
	case r.tmpdir == "tmp":
		cmd.Env = append(cmd.Env, "TMPDIR=/tmp")
	case r.tmpdir == "real":
		cmd.Env = append(cmd.Env, "TMPDIR="+filepath.Dir(real))
	case r.tmpdir == "limit":
		cmd.Env = append(cmd.Env, "TMPDIR="+shortTmp(t, 103))
	case r.tmpdir == "long":
		cmd.Env = append(cmd.Env, "TMPDIR="+shortTmp(t, 104))
	case r.refused != "" && !r.ranFake && !r.late:
		// A pre-flight that stops refusing dies at mktemp, before it can copy anything.
		cmd.Env = append(cmd.Env, "TMPDIR="+filepath.Join(t.TempDir(), "absent"))
	default:
		cmd.Env = append(cmd.Env, "TMPDIR="+shortTmp(t, 0))
	}
	if r.hup {
		res.stdout, res.stderr, res.code = runHup(t, cmd, marker)
	} else {
		res.stdout, res.stderr, res.code = run(cmd)
	}
	res.ran = marker

	m := regexp.MustCompile(`(?m)^pty-capture: root (.+)$`).FindStringSubmatch(res.stdout)
	if r.refused != "" && !r.ranFake && !r.late {
		if m != nil {
			t.Fatalf("refusal came after the root was made:\n%s", res.stdout)
		}
		return
	}
	if m == nil {
		t.Fatalf("no root line\nstdout:\n%s\nstderr:\n%s", res.stdout, res.stderr)
	}
	res.root = m[1]
	res.wantPath = res.root + "/bin:/bin:/usr/bin:/usr/sbin:/sbin"
	if _, err := os.Stat(res.root); !os.IsNotExist(err) {
		t.Fatalf("root %s survived the script: %v", res.root, err)
	}
	if strings.HasPrefix(r.sock, "decoy") {
		b, _ := os.ReadFile(marker + ".tmux")
		if strings.Contains(string(b), "decoy-session") {
			t.Fatalf("the binary reached the decoy server: %q", b)
		}
	}
	if strings.HasPrefix(r.sock, "root") {
		if b, _ := os.ReadFile(marker + ".tmux"); !strings.Contains(string(b), "cap:") {
			t.Fatalf("the binary did not reach the pane's own server: %q", b)
		}
	}
	if r.detach != "" {
		assertDetachedGone(t, marker, map[string]int{"cwd": 3, "argv": 2}[r.detach])
	}
	if r.fixture == "config-inside" {
		b, err := os.ReadFile(marker + ".config")
		if err != nil || !strings.Contains(string(b), "path: "+res.root+"/home/repo\n") || strings.Contains(string(b), fixture) {
			t.Fatalf("the copied config does not name the copy: %q, %v", b, err)
		}
		b, err = os.ReadFile(marker + ".which")
		if want := res.root + "/bin/munsu\n" + res.root + "/bin/hx-cmd\n"; err != nil || string(b) != want {
			t.Fatalf("the pane resolves %q, %v; want %q", b, err, want)
		}
		if !strings.Contains(res.stdout, "harness command hx-cmd runs hx-interp, which is not on the pane PATH") || strings.Contains(res.stdout, "hy-cmd") ||
			!strings.Contains(res.stdout, "harness command hy-ver is not on PATH") || !strings.Contains(res.stdout, "harness command hz is not on PATH") ||
			!strings.Contains(res.stdout, "layout bad does not load") {
			t.Fatalf("want an interpreter note for hx-cmd and none for hy-cmd, a PATH note for hy's version_cmd hy-ver and for user layout mine's adapterless hz, and a note for layout bad\nstdout:\n%s", res.stdout)
		}
	}
	// With no config.yaml, a user layout still names harnesses; a name starting with . is skipped.
	if r.fixture == "temp" && (!strings.Contains(res.stdout, "harness command hw is not on PATH") || strings.Contains(res.stdout, ".hw")) {
		t.Fatalf("want a PATH note for user layout mine's hw and none for .hw\nstdout:\n%s", res.stdout)
	}
	if r.refused != "" || r.hup {
		return
	}
	if res.code != r.wantCode {
		t.Fatalf("exit %d, want %d\nstdout:\n%s\nstderr:\n%s", res.code, r.wantCode, res.stdout, res.stderr)
	}
	raw, err := os.ReadFile(filepath.Join(out, "shot.raw"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("\x1b[38;2;")) {
		t.Fatalf("raw capture has no truecolor escape: %q", raw)
	}
	txt, err := os.ReadFile(filepath.Join(out, "shot.txt"))
	if err != nil || !strings.Contains(string(txt), "TRUECOLOR-OK") {
		t.Fatalf("plain capture: %q, %v", txt, err)
	}
	n := regexp.MustCompile(`(?m)^pty-capture: shot: (\d+) truecolor escapes$`).FindStringSubmatch(res.stdout)
	if n == nil {
		t.Fatalf("no truecolor count\nstdout:\n%s", res.stdout)
	}
	if c, _ := strconv.Atoi(n[1]); c < 1 {
		t.Fatalf("truecolor count %d", c)
	}
	return
}

// runHup starts cmd with the fake holding its pane, waits until the fake's detached processes are
// up, then sends SIGHUP.
func runHup(t *testing.T, cmd *exec.Cmd, marker string) (stdout, stderr string, code int) {
	t.Helper()
	write(t, marker+".hold", "", 0o600)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if b, _ := os.ReadFile(marker + ".alive"); strings.Count(string(b), " up") == 3 {
			break
		}
	}
	cmd.Process.Signal(syscall.SIGHUP)
	var ee *exec.ExitError
	if err := cmd.Wait(); errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return o.String(), e.String(), code
}

func assertDetachedGone(t *testing.T, marker string, want int) {
	t.Helper()
	if _, err := exec.LookPath("perl"); err != nil {
		t.Fatalf("perl is required to start a session leader: %v", err)
	}
	b, err := os.ReadFile(marker + ".pids")
	if err != nil {
		t.Fatal(err)
	}
	pids := strings.Fields(string(b))
	alive, _ := os.ReadFile(marker + ".alive")
	if len(pids) != want || strings.Count(string(alive), " up") != want {
		t.Fatalf("the fake did not start %d live processes: pids %q, alive %q", want, b, alive)
	}
	for _, f := range pids {
		pid, err := strconv.Atoi(f)
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		if syscall.Kill(pid, 0) == nil {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Errorf("pid %d survived the script", pid)
		}
	}
}

func runGuard(t *testing.T, r row, real string) (res result) {
	res.root = t.TempDir()
	res.ran = filepath.Join(t.TempDir(), "marker")
	home, tmpdir, path := filepath.Join(res.root, "home"), filepath.Join(res.root, "tmux"), "/usr/bin:/bin"
	res.wantPath = path
	var extra []string
	switch r.env {
	case "herdr":
		extra = append(extra, "HERDR_ENV=1")
	case "herdr-on-path":
		dir := mkdir(t, filepath.Join(t.TempDir(), "bin"))
		write(t, filepath.Join(dir, "herdr"), "#!/bin/sh\n", 0o755)
		path = dir + ":" + path
	case "home-real":
		home = real
	case "home-wrong":
		home = filepath.Join(t.TempDir(), "home")
	case "tmpdir-outside":
		tmpdir = t.TempDir()
	}
	env := []string{"PATH=" + path, "TERM=xterm-256color", "COLORTERM=truecolor", "TMUX_TMPDIR=" + tmpdir}
	if r.env != "home-unset" {
		env = append(env, "HOME="+home)
	}
	bin := write(t, filepath.Join(t.TempDir(), "fake"), fakeBinary, 0o755)
	cmd := exec.Command("/bin/sh", script(t, "pty-guard.sh"), res.root, bin, res.ran, "-", "0", "")
	cmd.Env = append(env, extra...)
	res.stdout, res.stderr, res.code = run(cmd)
	if r.refused != "" {
		if b, err := os.ReadFile(filepath.Join(res.root, "refused")); err != nil || !strings.Contains(string(b), r.refused) {
			t.Fatalf("refused file: %q, %v", b, err)
		}
	}
	return
}

// runWrapper runs the pane's tmux against a fake real tmux, the way <root>/bin/tmux sits in front
// of <root>/libexec/tmux.
func runWrapper(t *testing.T, r row) (res result) {
	res.root = t.TempDir()
	mkdir(t, filepath.Join(res.root, "bin"))
	mkdir(t, filepath.Join(res.root, "libexec"))
	mkdir(t, filepath.Join(res.root, "tmux"))
	src, err := os.ReadFile(script(t, "pty-tmux.sh"))
	if err != nil {
		t.Fatal(err)
	}
	wrapper := write(t, filepath.Join(res.root, "bin", "tmux"), string(src), 0o755)
	write(t, filepath.Join(res.root, "libexec", "tmux"), fakeTmux, 0o755)
	res.ran = filepath.Join(res.root, "called")
	outDir := t.TempDir()
	link := filepath.Join(res.root, "tmux", "link")
	symlink(t, filepath.Join(outDir, "sock"), link)
	sub := strings.NewReplacer("@outdir", outDir, "@out", filepath.Join(outDir, "sock"),
		"@indir", filepath.Join(res.root, "tmux"), "@in", filepath.Join(res.root, "tmux", "sock"), "@link", link).Replace
	var args []string
	for _, a := range r.args {
		args = append(args, sub(a))
	}
	cmd := exec.Command(wrapper, args...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "TMUX_TMPDIR=" + filepath.Join(res.root, "tmux")}
	for _, e := range r.wenv {
		cmd.Env = append(cmd.Env, sub(e))
	}
	res.stdout, res.stderr, res.code = run(cmd)
	if r.refused != "" {
		if b, err := os.ReadFile(filepath.Join(res.root, "refused")); err != nil || !strings.Contains(string(b), r.refused) {
			t.Fatalf("refused file: %q, %v", b, err)
		}
	}
	return
}

func assertCleanEnv(t *testing.T, envFile, real, root, wantPath string) {
	t.Helper()
	b, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, _ := strings.Cut(line, "=")
		vars[k] = v
	}
	for k := range vars {
		if strings.HasPrefix(k, "HERDR_") || k == "PTY_CANARY" {
			t.Fatalf("the binary saw %s", k)
		}
	}
	if vars["HOME"] == real || vars["HOME"] == "" {
		t.Fatalf("the binary saw HOME=%q", vars["HOME"])
	}
	if root != "" && (vars["HOME"] != filepath.Join(root, "home") || vars["TMUX_TMPDIR"] != filepath.Join(root, "tmux")) {
		t.Fatalf("HOME=%q TMUX_TMPDIR=%q, want them under %s", vars["HOME"], vars["TMUX_TMPDIR"], root)
	}
	if vars["PATH"] != wantPath {
		t.Fatalf("PATH=%q, want %q", vars["PATH"], wantPath)
	}
	if vars["TERM"] != "xterm-256color" || vars["COLORTERM"] != "truecolor" {
		t.Fatalf("TERM=%q COLORTERM=%q", vars["TERM"], vars["COLORTERM"])
	}
}
