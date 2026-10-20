// Package e2e drives the built munsu binary on a real pane host (§10 Tests): a fake harness,
// a scratch repo with a local bare remote, and a private pane server for each test.
package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
)

// runs holds one root per test. A root holds the munsu home, the repo, its remote, the
// binaries and the pane server's state, so ending a root ends everything its test made.
const runs = "/tmp/munsu-v2-e2e"

var built string

func TestMain(m *testing.M) {
	code, err := run(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		code = 1
	}
	os.Exit(code)
}

func run(m *testing.M) (int, error) {
	if err := os.MkdirAll(runs, 0o700); err != nil {
		return 0, err
	}
	// A killed run cannot clean up after itself, so each run first ends what one left.
	ents, err := os.ReadDir(runs)
	if err != nil {
		return 0, err
	}
	for _, e := range ents {
		if err := end(filepath.Join(runs, e.Name()), false); err != nil {
			return 0, err
		}
	}
	dir, err := os.MkdirTemp(runs, "bin")
	if err != nil {
		return 0, err
	}
	defer end(dir, true)
	if err := own(dir); err != nil {
		return 0, err
	}
	built = filepath.Join(dir, "munsu")
	if out, err := exec.Command("go", "build", "-o", built, "github.com/minhtri2710/munsu").CombinedOutput(); err != nil {
		return 0, fmt.Errorf("build munsu: %v\n%s", err, out)
	}
	return m.Run(), nil
}

// own records this test process as root's owner, so a concurrent run leaves root alone.
func own(root string) error {
	id, err := pane.Probe(os.Getpid())
	if err != nil {
		return err
	}
	data, _ := json.Marshal(id)
	return os.WriteFile(filepath.Join(root, "owner"), data, 0o600)
}

func owned(root string) bool {
	var id pane.Ident
	data, err := os.ReadFile(filepath.Join(root, "owner"))
	if err != nil || json.Unmarshal(data, &id) != nil {
		return false
	}
	got, err := pane.Probe(id.PID)
	return err == nil && got.Start.Equal(id.Start) && got.Program == id.Program
}

// end kills every process whose command line names root (the pane server, the watcher and
// the seats run from root/bin), then removes root. Without force it leaves a root whose
// owner still runs, and anything without an owner file, which no rig made.
func end(root string, force bool) error {
	if _, err := os.Lstat(filepath.Join(root, "owner")); err != nil || !force && owned(root) {
		return nil
	}
	out, err := exec.Command("ps", "-ax", "-ww", "-o", "pid=,command=").Output()
	if err != nil {
		return err
	}
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		if len(f) > 1 && (strings.Contains(l, root+"/") || strings.Contains(l, "/private"+root+"/")) {
			if pid, _ := strconv.Atoi(f[0]); pid != os.Getpid() {
				syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	}
	return os.RemoveAll(root)
}

// hosts runs f once per pane host. A missing host is skipped as UNVERIFIED, never passed,
// and fails the run when MUNSU_E2E_HOSTS names it.
func hosts(t *testing.T, f func(*testing.T, *rig)) {
	claimed := strings.Split(os.Getenv("MUNSU_E2E_HOSTS"), ",")
	for _, h := range []string{"herdr", "tmux"} {
		t.Run(h, func(t *testing.T) {
			why := ""
			if _, err := exec.LookPath(h); err != nil {
				why = h + " is not on PATH"
			} else if h == "tmux" {
				why = "the e2e has no tmux rig yet"
			}
			if why != "" && slices.Contains(claimed, h) {
				t.Fatalf("MUNSU_E2E_HOSTS names %s, but %s", h, why)
			}
			if why != "" {
				t.Skipf("UNVERIFIED on %s: %s, so nothing here ran on %s", h, why, h)
			}
			f(t, newRig(t))
		})
	}
}

type rig struct {
	t                *testing.T
	root, home, repo string
	env              []string
}

// newRig makes a root holding a munsu home with the fake harness verified, project app on a
// one-commit repo with a bare remote, and a private herdr server with a lead pane.
func newRig(t *testing.T) *rig {
	root, err := os.MkdirTemp(runs, "")
	if err == nil {
		// Resolved, so the repo path matches the git toplevel munsu compares it with.
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := own(root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := end(root, true); err != nil {
			t.Errorf("end %s: %v", root, err)
		}
	})
	r := &rig{t: t, root: root, home: filepath.Join(root, "h"), repo: filepath.Join(root, "repo")}
	bin := r.path("bin")
	herdr, _ := exec.LookPath("herdr")
	fake, err := os.ReadFile("testdata/fake")
	for _, err := range []error{err, os.MkdirAll(bin, 0o700), os.MkdirAll(r.repo, 0o700), os.Link(built, filepath.Join(bin, "munsu")),
		os.WriteFile(filepath.Join(bin, "fake"), fake, 0o755), os.Symlink(herdr, filepath.Join(bin, "herdr"))} {
		if err != nil {
			t.Fatal(err)
		}
	}
	r.env = []string{"HOME=" + r.home, "PATH=" + bin + ":/usr/bin:/bin:/usr/sbin:/sbin", "USER=" + os.Getenv("USER"),
		"LOGNAME=" + os.Getenv("USER"), "SHELL=/bin/sh", "TERM=xterm-256color", "LANG=en_US.UTF-8",
		"HERDR_SOCKET_PATH=" + r.path("h", ".config", "herdr", "herdr.sock")}
	r.write("h/.gitconfig", "[user]\n\tname = e2e\n\temail = e2e@localhost\n[init]\n\tdefaultBranch = main\n")
	r.write("repo/README", "e2e\n")
	r.git(r.root, "init", "-q", "--bare", "remote.git")
	r.git(r.repo, "init", "-q")
	r.git(r.repo, "add", "README")
	r.git(r.repo, "commit", "-qm", "init")
	r.git(r.repo, "remote", "add", "origin", r.path("remote.git"))
	r.git(r.repo, "push", "-q", "origin", "main")
	r.write("h/.munsu/config.yaml", fmt.Sprintf(`defaults: {host: herdr, worktree: git-worktree, layout: solo}
labels: {lead: general}
projects:
  app: {path: %s, fence: "off", fence_roles: {reviewer: "off"}}
`, r.repo))
	for _, f := range []string{"layouts/solo.yaml", "harnesses/fake.yaml"} {
		data, err := os.ReadFile(filepath.Join("testdata", filepath.Base(f)))
		if err != nil {
			t.Fatal(err)
		}
		r.write("h/.munsu/"+f, string(data))
	}
	r.server()
	r.must("harness", "verify", "fake", "--project", "app")
	return r
}

// server starts a private herdr server and a lead pane in it. Every herdr call names this
// server's socket, and it must start with no workspace, so no call reaches another server.
func (r *rig) server() {
	c := exec.Command(r.path("bin", "herdr"), "server")
	c.Env, c.Dir = r.env, r.home
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		r.t.Fatal(err)
	}
	go c.Wait()
	r.waitFor("the herdr server socket", 10*time.Second, func() bool {
		_, err := os.Stat(r.path("h", ".config", "herdr", "herdr.sock"))
		return err == nil
	})
	var ws struct{ Workspaces []json.RawMessage }
	r.herdr(&ws, "workspace", "list")
	if len(ws.Workspaces) != 0 {
		r.t.Fatalf("the herdr CLI reached a server with %d workspaces, not the private one", len(ws.Workspaces))
	}
	var lead struct {
		RootPane struct {
			PaneID string `json:"pane_id"`
		} `json:"root_pane"`
	}
	r.herdr(&lead, "workspace", "create", "--label", "lead", "--cwd", r.repo, "--no-focus")
	r.env = append(r.env, "HERDR_PANE_ID="+lead.RootPane.PaneID)
}

func (r *rig) herdr(v any, args ...string) {
	r.t.Helper()
	c := exec.Command(r.path("bin", "herdr"), args...)
	c.Env = r.env
	out, err := c.CombinedOutput()
	var res struct{ Result json.RawMessage }
	if err == nil {
		err = json.Unmarshal(out, &res)
	}
	if err == nil && v != nil {
		err = json.Unmarshal(res.Result, v)
	}
	if err != nil {
		r.t.Fatalf("herdr %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// paneOf returns the herdr pane labelled tag, or "".
func (r *rig) paneOf(tag string) string {
	r.t.Helper()
	var ps struct {
		Panes []struct {
			PaneID string `json:"pane_id"`
			Label  string
		}
	}
	r.herdr(&ps, "pane", "list")
	for _, p := range ps.Panes {
		if p.Label == tag {
			return p.PaneID
		}
	}
	return ""
}

func (r *rig) path(elem ...string) string { return filepath.Join(append([]string{r.root}, elem...)...) }

func (r *rig) write(rel, data string) {
	r.t.Helper()
	p := r.path(rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) git(dir string, args ...string) string {
	r.t.Helper()
	c := exec.Command("git", args...)
	c.Env, c.Dir = r.env, dir
	out, err := c.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// munsu runs the built binary as the lead, from the repo.
func (r *rig) munsu(args ...string) (string, error) {
	c := exec.Command(r.path("bin", "munsu"), append(args, "--json")...)
	c.Env, c.Dir = r.env, r.repo
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		return string(out), fmt.Errorf("munsu %s: %v: %s", strings.Join(args, " "), err, stderr.String())
	}
	return string(out), nil
}

func (r *rig) must(args ...string) string {
	r.t.Helper()
	out, err := r.munsu(args...)
	if err != nil {
		r.t.Fatal(err)
	}
	return out
}

type task struct {
	ID     string
	Seats  []struct{ Name, State string }
	Rounds []struct {
		N            int
		Sha, Outcome string
	}
}

func (r *rig) task(id string) (task, bool) {
	r.t.Helper()
	var ls struct{ Tasks []task }
	if err := json.Unmarshal([]byte(r.must("ls")), &ls); err != nil {
		r.t.Fatal(err)
	}
	i := slices.IndexFunc(ls.Tasks, func(t task) bool { return t.ID == id })
	if i < 0 {
		return task{}, false
	}
	return ls.Tasks[i], true
}

// outcome is round n's outcome, or "" while it is open or missing.
func (r *rig) outcome(id string, n int) (string, string) {
	t, _ := r.task(id)
	for _, rd := range t.Rounds {
		if rd.N == n && rd.Outcome != "open" {
			return rd.Outcome, rd.Sha
		}
	}
	return "", ""
}

// fake is a seat's fake-harness dir: its log, step output and state.
func (r *rig) fake(id, seat string, elem ...string) string {
	return r.path(append([]string{"h", ".munsu", "tasks", id, "seats", seat, "cfg", "FAKE_DIR"}, elem...)...)
}

func (r *rig) waitFor(what string, d time.Duration, ok func() bool) {
	r.t.Helper()
	for end := time.Now().Add(d); !ok(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatalf("no %s within %s\n%s", what, d, r.evidence())
		}
	}
}

// evidence is what a failure needs: the ls snapshot, the watcher log and every seat's fake log.
func (r *rig) evidence() string {
	var b strings.Builder
	ls, err := r.munsu("ls")
	fmt.Fprintf(&b, "--- munsu ls (%v)\n%s\n", err, ls)
	files, _ := filepath.Glob(r.path("h", ".munsu", "tasks", "*", "seats", "*", "cfg", "FAKE_DIR", "*"))
	for _, f := range append([]string{r.path("h", ".munsu", "watch.log")}, files...) {
		if data, err := os.ReadFile(f); err == nil {
			fmt.Fprintf(&b, "--- %s\n%s\n", f, data[max(0, len(data)-4096):])
		}
	}
	return b.String()
}
