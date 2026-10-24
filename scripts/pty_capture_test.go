package scripts

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const fakeBinary = `#!/bin/sh
printf ran > "$1"
env > "$1.env"
command -v herdr > "$1.herdr" 2>&1
printf '\033[38;2;10;20;30mTRUECOLOR-OK\033[0m\n'
`

type row struct {
	name string
	mode string // "script" runs pty-capture.sh, "guard" runs pty-guard.sh as the pane does
	// script mode
	fixture string // temp, real, parent-of-real, link-to-real, link-to-temp, inner-link
	bin     string // abs, relative, noexec
	outdir  string // ok, missing
	// guard mode
	env string // clean, herdr, herdr-on-path, home-real, home-wrong, tmpdir-outside
	// both
	refused string // empty: the fake must run; otherwise the stderr/stdout substring
}

var rows = []row{
	{name: "fixture is the real home", mode: "script", fixture: "real", refused: "is, contains, or is inside the real home"},
	{name: "fixture is a temp home", mode: "script", fixture: "temp"},
	{name: "fixture contains the real home", mode: "script", fixture: "parent-of-real", refused: "is, contains, or is inside the real home"},
	{name: "fixture is a temp home again", mode: "script", fixture: "temp"},
	{name: "fixture is a symlink to the real home", mode: "script", fixture: "link-to-real", refused: "is, contains, or is inside the real home"},
	{name: "fixture is a symlink to a temp home", mode: "script", fixture: "link-to-temp"},
	{name: "fixture holds a symlink", mode: "script", fixture: "inner-link", refused: "holds a symlink"},
	{name: "fixture holds no symlink", mode: "script", fixture: "temp"},
	{name: "relative binary", mode: "script", bin: "relative", refused: "not an absolute path"},
	{name: "absolute binary", mode: "script", bin: "abs"},
	{name: "binary not executable", mode: "script", bin: "noexec", refused: "not an executable file"},
	{name: "binary executable", mode: "script", bin: "abs"},
	{name: "output dir missing", mode: "script", outdir: "missing", refused: "output dir is missing"},
	{name: "output dir present", mode: "script", outdir: "ok"},
	{name: "pane has a HERDR_ variable", mode: "guard", env: "herdr", refused: "HERDR_"},
	{name: "pane env is clean", mode: "guard", env: "clean"},
	{name: "pane PATH reaches a herdr binary", mode: "guard", env: "herdr-on-path", refused: "herdr is reachable on PATH"},
	{name: "pane PATH has no herdr", mode: "guard", env: "clean"},
	{name: "pane HOME is the real home", mode: "guard", env: "home-real", refused: "HOME is the real home"},
	{name: "pane HOME is the root home", mode: "guard", env: "clean"},
	{name: "pane HOME is elsewhere", mode: "guard", env: "home-wrong", refused: "HOME is not"},
	{name: "pane HOME is exactly the root home", mode: "guard", env: "clean"},
	{name: "pane TMUX_TMPDIR is outside the root", mode: "guard", env: "tmpdir-outside", refused: "TMUX_TMPDIR is not under"},
	{name: "pane TMUX_TMPDIR is under the root", mode: "guard", env: "clean"},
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

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func fixtureDir(t *testing.T, kind, real string) string {
	t.Helper()
	switch kind {
	case "real":
		return real
	case "parent-of-real":
		return filepath.Dir(real)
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
	}
	return tempHome(t)
}

func tempHome(t *testing.T) string {
	t.Helper()
	h := mkdir(t, filepath.Join(t.TempDir(), "fixture"))
	if err := os.WriteFile(filepath.Join(h, ".keep"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return h
}

func writeFake(t *testing.T, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake")
	if err := os.WriteFile(p, []byte(fakeBinary), mode); err != nil {
		t.Fatal(err)
	}
	return p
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

func TestPtyCapture(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Fatalf("tmux is required: %v", err)
	}
	real := realHome(t)
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "marker")
			var stdout, stderr string
			var code int
			var root string
			switch r.mode {
			case "script":
				stdout, stderr, code, root = runScript(t, r, real, marker)
			case "guard":
				stdout, stderr, code, root = runGuard(t, r, real, marker)
			}
			if r.refused != "" {
				if code == 0 {
					t.Fatalf("want a refusal containing %q, got exit 0\nstdout:\n%s\nstderr:\n%s", r.refused, stdout, stderr)
				}
				if got := stderr + stdout; !strings.Contains(got, "pty-capture: refused: ") || !strings.Contains(got, r.refused) {
					t.Fatalf("want refusal containing %q\nstdout:\n%s\nstderr:\n%s", r.refused, stdout, stderr)
				}
				if _, err := os.Stat(marker); err == nil {
					t.Fatal("the binary ran despite the refusal")
				}
				return
			}
			if code != 0 {
				t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("the binary did not run: %v", err)
			}
			wantPath := "/usr/bin:/bin"
			if r.mode == "script" {
				wantPath = root + "/bin:/bin:/usr/bin"
			}
			assertCleanEnv(t, marker+".env", real, root, wantPath)
			if b, err := os.ReadFile(marker + ".herdr"); err != nil || len(b) != 0 {
				t.Fatalf("herdr resolves inside the binary: %q, %v", b, err)
			}
		})
	}
}

func runScript(t *testing.T, r row, real, marker string) (stdout, stderr string, code int, root string) {
	bin := writeFake(t, 0o755)
	switch r.bin {
	case "relative":
		bin = filepath.Base(bin)
	case "noexec":
		bin = writeFake(t, 0o644)
	}
	out := mkdir(t, filepath.Join(t.TempDir(), "out"))
	if r.outdir == "missing" {
		out = filepath.Join(t.TempDir(), "absent")
	}
	cmd := exec.Command("/bin/sh", script(t, "pty-capture.sh"),
		"-b", bin, "-H", fixtureDir(t, r.fixture, real), "-s", "40x16", "-o", out, "-t", "10",
		"-w", "TRUECOLOR-OK", "-c", "shot", "--", marker)
	cmd.Env = append(envWithout("HERDR_", "HOME=", "PTY_CANARY="),
		"HERDR_ENV=1", "HERDR_PANE_ID=1", "HOME="+real, "PTY_CANARY=leak")
	stdout, stderr, code = run(cmd)

	m := regexp.MustCompile(`(?m)^pty-capture: root (.+)$`).FindStringSubmatch(stdout)
	if r.refused != "" {
		if m != nil {
			t.Fatalf("refusal came after the root was made:\n%s", stdout)
		}
		return
	}
	if m == nil {
		t.Fatalf("no root line\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	root = m[1]
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("root %s survived the script: %v", root, err)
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
	n := regexp.MustCompile(`(?m)^pty-capture: shot: (\d+) truecolor escapes$`).FindStringSubmatch(stdout)
	if n == nil {
		t.Fatalf("no truecolor count\nstdout:\n%s", stdout)
	}
	if c, _ := strconv.Atoi(n[1]); c < 1 {
		t.Fatalf("truecolor count %d", c)
	}
	return
}

func runGuard(t *testing.T, r row, real, marker string) (stdout, stderr string, code int, root string) {
	root = t.TempDir()
	home, tmpdir := filepath.Join(root, "home"), filepath.Join(root, "tmux")
	extra := []string{}
	path := "/usr/bin:/bin"
	switch r.env {
	case "herdr":
		extra = append(extra, "HERDR_ENV=1")
	case "herdr-on-path":
		dir := mkdir(t, filepath.Join(t.TempDir(), "bin"))
		if err := os.WriteFile(filepath.Join(dir, "herdr"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		path = dir + ":" + path
	case "home-real":
		home = real
	case "home-wrong":
		home = filepath.Join(t.TempDir(), "home")
	case "tmpdir-outside":
		tmpdir = t.TempDir()
	}
	cmd := exec.Command("/bin/sh", script(t, "pty-guard.sh"), root, writeFake(t, 0o755), marker)
	cmd.Env = append([]string{"HOME=" + home, "PATH=" + path, "TERM=xterm-256color", "COLORTERM=truecolor", "TMUX_TMPDIR=" + tmpdir}, extra...)
	stdout, stderr, code = run(cmd)
	if r.refused != "" {
		if b, err := os.ReadFile(filepath.Join(root, "refused")); err != nil || !strings.Contains(string(b), r.refused) {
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
