package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"go.yaml.in/yaml/v3"
)

// runs is this run's own dir, made by newRun: it holds the built binary and one root per test.
// A root holds the munsu home, the repo, its remote, the binaries and the pane server's state,
// so ending a root ends everything its test made. Runs at the same time each judge only their
// own dir.
var runs string

// runPrefix names the run dirs under /tmp, which keeps the pane sockets in them short.
const runPrefix = "munsu-e2e."

// herdrEnv is HERDR_ENV as the run started, before run scrubs it.
var built, herdrEnv string

func TestMain(m *testing.M) {
	if len(os.Args) > 2 && (os.Args[1] == "hook" || os.Args[1] == "command") {
		os.Exit(fakePlugin())
	}
	if len(os.Args) == 3 && os.Args[1] == "reap" {
		os.Exit(reap(os.Args[2]))
	}
	if len(os.Args) == 3 && os.Args[1] == "reap-launch" {
		os.Exit(reapLaunch(os.Args[2]))
	}
	herdrEnv = os.Getenv("HERDR_ENV")
	code, err := run(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		code = 1
	}
	os.Exit(code)
}

// hostVar names kv's variable and says whether it aims pane calls at the Human's own
// server or panes.
func hostVar(kv string) (string, bool) {
	k, _, _ := strings.Cut(kv, "=")
	return k, strings.HasPrefix(k, "HERDR_") || strings.HasPrefix(k, "REX_") || slices.Contains([]string{"TMUX", "TMUX_PANE", "NO_COLOR"}, k)
}

// run checks the Human's real pane servers around the suite: it fails when the suite ended or
// changed what was there before, left a process running an e2e binary, or left a root.
func run(m *testing.M) (int, error) {
	servers := findServers()
	for _, kv := range os.Environ() {
		if k, ok := hostVar(kv); ok {
			os.Unsetenv(k)
		}
	}
	var left []string
	for _, kv := range os.Environ() {
		if k, ok := hostVar(kv); ok {
			left = append(left, k)
		}
	}
	if len(left) > 0 {
		return 0, fmt.Errorf("refusing to run: still set after the scrub: %s", strings.Join(left, " "))
	}
	// A killed run cannot clean up after itself, so each run first ends what one left.
	olds, err := filepath.Glob(filepath.Join("/tmp", runPrefix+"*"))
	if err != nil {
		return 0, err
	}
	for _, o := range olds {
		if err := endRun(o, true); err != nil {
			fmt.Fprintln(os.Stderr, "e2e: left alone:", err)
		}
	}
	before := servers.snap()
	if runs, err = newRun(); err != nil {
		return 0, err
	}
	madeRoot(runs)
	code, err := suite(m)
	if eerr := endRun(runs, false); eerr != nil {
		err = errors.Join(err, eerr)
	}
	if !gate(servers, before) {
		code = 1
	}
	return code, err
}

func newRun() (string, error) {
	dir, err := os.MkdirTemp("/tmp", runPrefix)
	if err != nil {
		return "", err
	}
	if err := record(filepath.Join(dir, "owner"), os.Getpid()); err != nil {
		os.Remove(dir)
		return "", err
	}
	return dir, nil
}

// endRun ends run dir dir once its owner record proves it is this run's or a gone run's. With
// sweep, it first ends each root a killed run left in it, and returns each one it cannot end;
// without, a root still in it keeps dir, so leftovers reports it.
func endRun(dir string, sweep bool) error {
	if err := owned(dir); err != nil {
		return err
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range ents {
		switch {
		case !e.IsDir():
		case !sweep:
			return nil
		default:
			errs = append(errs, end(filepath.Join(dir, e.Name())))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

func suite(m *testing.M) (int, error) {
	built = filepath.Join(runs, "munsu")
	if out, err := exec.Command("go", "build", "-o", built, "github.com/minhtri2710/munsu").CombinedOutput(); err != nil {
		return 0, fmt.Errorf("build munsu: %v\n%s", err, out)
	}
	return m.Run(), nil
}

const identFormat = "munsu-e2e-ident/1"

type identRecord struct {
	Format     string `yaml:"format"`
	proc.Ident `yaml:",inline"`
}

func record(path string, pid int) error {
	id, err := probe(pid)
	if err != nil {
		return err
	}
	data, err := yaml.Marshal(identRecord{identFormat, id})
	if err != nil {
		return err
	}
	return store.WriteFile(path, data, 0o600)
}

// readIdent refuses any other format and any missing field: such a record proves nothing
// about a process.
func readIdent(path string) (proc.Ident, error) {
	var r identRecord
	data, err := os.ReadFile(path)
	if err == nil {
		if err = store.DecodeYAML(data, &r); err != nil {
			err = fmt.Errorf("%s: %w", path, err)
		}
	}
	if err == nil && (r.Format != identFormat || r.PID <= 0 || r.Start.IsZero() || r.Program == "") {
		err = fmt.Errorf("%s is not a complete %s record", path, identFormat)
	}
	return r.Ident, err
}

// state is Dead only when the recorded process is proven gone: no such pid, or the pid now
// belongs to a process with another start time.
func state(id proc.Ident) proc.State {
	st, _ := proof(id)
	return st
}

// notAlive waits up to d while id reads as Alive and says whether it stopped reading as Alive;
// Unknown, an unproven state, ends the wait like Dead does.
func notAlive(id proc.Ident, d time.Duration) bool {
	for end := time.Now().Add(d); state(id) == proc.Alive; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			return false
		}
	}
	return true
}

func proof(id proc.Ident) (proc.State, error) {
	if id.PID <= 0 || id.Start.IsZero() || id.Program == "" {
		return proc.Unknown, nil
	}
	got, err := probe(id.PID)
	switch {
	case errors.Is(err, proc.ErrNoProcess) || err == nil && !got.SameStart(id):
		return proc.Dead, nil
	case err != nil:
		return proc.Unknown, err
	}
	if got.Program == id.Program || proc.SameProgram(got.Program, id.Program) {
		return proc.Alive, nil
	}
	return proc.Unknown, nil
}

func owned(root string) error {
	owner, err := readIdent(filepath.Join(root, "owner"))
	if err != nil {
		return err
	}
	if owner.PID != os.Getpid() && state(owner) != proc.Dead {
		return fmt.Errorf("%s: owner pid %d is not proven gone", root, owner.PID)
	}
	return nil
}

// end ends a root only once owned proves it. It reads which recorded processes still run (the
// pane server, the watcher, the seats), ends the root's tmux sessions, reads the records again
// since endTmux can let a writer record itself, then, whether or not endTmux worked, kills each
// of those processes, with its process group when it leads one, which holds what a seat runs,
// and waits until the process and its group are gone. It reads the records again since a dying
// process can start a watcher. Then, bounded, it waits until no process works in the root, and
// reads the records again each time, so a watcher that records itself is killed and a writer no
// record names, never signalled, exits first. It removes the tree last, bin, which holds the
// tmux endTmux runs, and the owner record after the rest, so a removal that fails partway
// leaves a root a later end can still end. Anything unproven is left alone and returned as an
// error.
func end(root string) error {
	if err := owned(root); err != nil {
		return err
	}
	// Read before endTmux: closing a seat's pane ends the seat but not the rest of its group.
	live, unread := alive(root)
	tmuxErr := endTmux(root)
	more, err := alive(root)
	live, unread = merge(live, more), errors.Join(unread, err)
	for round, until := 0, time.Now().Add(10*time.Second); ; {
		for ; len(live) > 0; round++ {
			if round == 3 {
				return errors.Join(tmuxErr, fmt.Errorf("%s: pid %d still runs after 3 rounds of kills", root, live[0].PID))
			}
			for _, p := range live {
				kill(p.PID, syscall.SIGKILL)
				if p.leads {
					kill(-p.PID, syscall.SIGKILL)
				}
			}
			for _, p := range live {
				for end := time.Now().Add(5 * time.Second); state(p.Ident) == proc.Alive || p.leads && grouped(p.PID); time.Sleep(50 * time.Millisecond) {
					if time.Now().After(end) {
						return errors.Join(tmuxErr, fmt.Errorf("%s: pid %d or its process group did not exit", root, p.PID))
					}
				}
			}
			live, err = alive(root)
			unread = errors.Join(unread, err)
		}
		if err := errors.Join(tmuxErr, unread); err != nil {
			return err
		}
		pids, err := within(root)
		if err != nil {
			return err
		}
		if len(pids) == 0 {
			break
		}
		if time.Now().After(until) {
			args := []string{"-ww", "-o", "pid=,ppid=,pgid=,lstart=,command="}
			for _, p := range pids {
				args = append(args, "-p", strconv.Itoa(p))
			}
			// ps exits 1 only when no listed pid runs any more, so only an empty answer carries its error.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			ps, err := exec.CommandContext(ctx, "ps", args...).CombinedOutput()
			cancel()
			if err != nil && len(bytes.TrimSpace(ps)) == 0 {
				ps = fmt.Appendf(ps, "ps: %v", err)
			}
			return fmt.Errorf("%s: pids %v still work in it, recorded nowhere, so none was signalled:\n%s", root, pids, ps)
		}
		time.Sleep(100 * time.Millisecond)
		live, unread = alive(root)
	}
	ents, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if e.Name() != "owner" && e.Name() != "bin" {
			if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
				return err
			}
		}
	}
	if err := os.RemoveAll(filepath.Join(root, "bin")); err != nil {
		return err
	}
	return os.RemoveAll(root)
}

// within lists each process of this user whose working dir is root or under it. It finds the
// writers no record names: a watcher before its first beat, a plugin hook in its own process
// group and the git it runs.
func within(root string) ([]int, error) {
	dir, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	out, err := exec.Command("lsof", "-n", "-P", "-w", "-a", "-u", strconv.Itoa(os.Getuid()), "-d", "cwd", "-F", "pn").Output()
	if err != nil {
		return nil, fmt.Errorf("%s: working dirs unread, so it is kept: %w", root, err)
	}
	var pids []int
	pid := 0
	for l := range strings.Lines(string(out)) {
		l = strings.TrimSuffix(l, "\n")
		switch {
		case strings.HasPrefix(l, "p"):
			pid, _ = strconv.Atoi(l[1:])
		case l == "n"+dir || strings.HasPrefix(l, "n"+dir+"/"):
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// kill sends signals for end; a test swaps it to see them unsent.
var kill = syscall.Kill

// probe reads a process for end; a test swaps it to fail a read.
var probe = proc.Probe

type liveProc struct {
	proc.Ident
	leads bool
}

// alive is each recorded process that runs. Only one above pid 1 whose group id is its own pid,
// read beside its proof, leads: a group signal to any other pid reaches processes it does not
// own, and kill(-1) reaches every process of this user. When the groups cannot be read, none
// leads, and when a process cannot be read, it is not killed; either error keeps the root,
// since a group or the process may still run.
func alive(root string) ([]liveProc, error) {
	groups, gerr := groups()
	var errs []error
	if gerr != nil {
		errs = append(errs, fmt.Errorf("%s: process groups unread, so no group was signalled: %w", root, gerr))
	}
	var live []liveProc
	for _, id := range recorded(root) {
		st, err := proof(id)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: pid %d unread, so not signalled: %w", root, id.PID, err))
		}
		if st == proc.Alive {
			g, ok := groups[id.PID]
			live = append(live, liveProc{id, gerr == nil && ok && id.PID > 1 && g == id.PID})
		}
	}
	return live, errors.Join(errs...)
}

// merge adds to live each process of more it does not hold by pid and start time; a reused pid
// is another process.
func merge(live, more []liveProc) []liveProc {
	for _, p := range more {
		if !slices.ContainsFunc(live, func(q liveProc) bool { return q.PID == p.PID && q.SameStart(p.Ident) }) {
			live = append(live, p)
		}
	}
	return live
}

// groups maps each process that is not a zombie to its process group; an unreaped zombie
// writes nothing.
func groups() (map[int]int, error) {
	out, err := exec.Command("ps", "-A", "-o", "pid=,pgid=,stat=").Output()
	if err != nil {
		return nil, err
	}
	m := map[int]int{}
	for l := range strings.Lines(string(out)) {
		f := strings.Fields(l)
		if len(f) != 3 || strings.HasPrefix(f[2], "Z") {
			continue
		}
		pid, perr := strconv.Atoi(f[0])
		g, gerr := strconv.Atoi(f[1])
		if perr == nil && gerr == nil {
			m[pid] = g
		}
	}
	return m, nil
}

func grouped(pgid int) bool {
	groups, err := groups()
	return err != nil || slices.Contains(slices.Collect(maps.Values(groups)), pgid)
}

func recorded(root string) []proc.Ident {
	var ids []proc.Ident
	for _, f := range []string{"server", "husk"} {
		if id, err := readIdent(filepath.Join(root, f)); err == nil {
			ids = append(ids, id)
		}
	}
	if b, err := beatOf(filepath.Join(root, "h")); err == nil {
		ids = append(ids, b.Ident)
	}
	seats, _ := filepath.Glob(taskdir.Dir(munsuOf(filepath.Join(root, "h")).Tasks("*")).Seat("*").Ident())
	for _, p := range seats {
		var id proc.Ident
		if data, err := os.ReadFile(p); err == nil && yaml.Unmarshal(data, &id) == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// endTmux ends the root's tmux sessions, the lead's and munsu's seat session, by their exact
// names on the root's own sockets, with the root's own tmux. A server with no session left
// exits. A root whose bin is gone has no tmux to run, so each socket must be stale: one a
// server still answers on is an error.
func endTmux(root string) error {
	tmux := filepath.Join(root, "bin", "tmux")
	_, noTmux := os.Lstat(tmux)
	for sock, name := range map[string]string{
		filepath.Join(root, "tmux", "lead"):          leadSession(root),
		munsuOf(filepath.Join(root, "h")).TmuxSock(): "munsu",
	} {
		if _, err := os.Lstat(sock); err != nil {
			continue
		}
		if noTmux != nil {
			if c, err := net.Dial("unix", sock); err == nil {
				c.Close()
				return fmt.Errorf("%s: a tmux server answers on %s, and %s is gone", root, sock, tmux)
			}
			continue
		}
		out, err := exec.Command(tmux, "-S", sock, "kill-session", "-t", "="+name).CombinedOutput()
		if err != nil && !strings.Contains(string(out), "no server running") && !strings.Contains(string(out), "error connecting") &&
			!strings.Contains(string(out), "can't find session") {
			return fmt.Errorf("%s: kill-session %s: %v: %s", root, name, err, out)
		}
	}
	return nil
}

func leadSession(root string) string { return "munsu-e2e-" + filepath.Base(root) }

func munsuOf(home string) store.Home {
	h, _ := store.Open([]string{"HOME=" + home})
	return h
}

// beatOf reads the watch.beat of the munsu home under home, leniently: end reads a beat
// that may lack any field but the ident.
func beatOf(home string) (beat.Beat, error) {
	var b beat.Beat
	data, err := os.ReadFile(munsuOf(home).WatchBeat())
	if err == nil {
		err = yaml.Unmarshal(data, &b)
	}
	return b, err
}

func hosts(t *testing.T, f func(*testing.T, *rig)) {
	t.Parallel()
	for _, h := range []string{"herdr", "tmux"} {
		t.Run(h, func(t *testing.T) {
			t.Parallel()
			present(t, h)
			f(t, newRig(t, h))
		})
	}
}

// present is the gate of every live test, so -short skips each one here.
func present(t *testing.T, h string) {
	if testing.Short() {
		t.Skip("skipping live e2e test in -short mode")
	}
	_, err := exec.LookPath(h)
	why, fail := verdict(h, err == nil, os.Getenv("E2E_HOSTS"), herdrEnv)
	if fail {
		t.Fatalf("%s is claimed, but %s", h, why)
	}
	if why != "" {
		t.Skipf("UNVERIFIED on %s: %s, so nothing here ran on %s", h, why, h)
	}
}

func verdict(h string, onPath bool, hosts, herdrEnv string) (why string, fail bool) {
	switch {
	case !onPath:
		why = h + " is not on PATH"
	default:
		return "", false
	}
	return why, slices.ContainsFunc(strings.Split(hosts, ","), func(c string) bool { return strings.TrimSpace(c) == h }) || h == "herdr" && herdrEnv == "1"
}

type rig struct {
	t                      *testing.T
	host, root, home, repo string
	env                    []string
}

func newRig(t *testing.T, host string) *rig {
	r := hostRig(t, host)
	r.write(r.path("h/.gitconfig"), "[user]\n\tname = e2e\n\temail = e2e@localhost\n[init]\n\tdefaultBranch = main\n")
	r.write(r.path("repo/README"), "e2e\n")
	r.git(r.root, "init", "-q", "--bare", "remote.git")
	r.git(r.repo, "init", "-q")
	r.git(r.repo, "add", "README")
	r.git(r.repo, "commit", "-qm", "init")
	r.git(r.repo, "remote", "add", "origin", r.path("remote.git"))
	r.git(r.repo, "push", "-q", "origin", "main")
	r.write(munsuOf(r.home).Config(), fmt.Sprintf(`defaults: {host: %s, worktree: git-worktree, layout: solo}
labels: {lead: general}
projects:
  app: {path: %s, plugin_keys: {fake: {remote: %s}, fake2: {remote: %[3]s}}}
`, host, r.repo, r.path("remote.git")))
	for _, f := range []string{munsuOf(r.home).Layouts("solo.yaml"), munsuOf(r.home).Harnesses("fake.yaml")} {
		data, err := os.ReadFile(filepath.Join("testdata", filepath.Base(f)))
		if err != nil {
			t.Fatal(err)
		}
		r.write(f, string(data))
	}
	r.must("harness", "verify", "fake", "--project", "app")
	r.watch()
	return r
}

// watch runs the built munsu watch in the foreground, as the home's service manager does: again
// 100ms after each exit, stopped by SIGTERM and killed 60s later. Its cleanup, registered after
// hostRig's end, runs first, so end sweeps a home no watcher comes back to.
func (r *rig) watch() {
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for ctx.Err() == nil {
			log, err := os.OpenFile(munsuOf(r.home).WatchLog(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				r.t.Error(err)
				return
			}
			c := exec.CommandContext(ctx, r.path("bin", "munsu"), "watch")
			c.Env, c.Dir, c.Stdout, c.Stderr = r.env, munsuOf(r.home).Root, log, log
			c.Cancel, c.WaitDelay = func() error { return c.Process.Signal(syscall.SIGTERM) }, 60*time.Second
			c.Run()
			log.Close()
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	r.t.Cleanup(func() { cancel(); <-stopped })
	r.ready(0)
}

func (r *rig) ready(old int) {
	r.t.Helper()
	r.waitFor("a ready watcher", 30*time.Second, func() bool {
		b, err := beatOf(r.home)
		return err == nil && !b.Ready.IsZero() && b.Ident.PID != old && state(b.Ident) == proc.Alive
	})
}

// newRoot makes a root this test owns in the run's dir, ended at the test's cleanup.
func newRoot(t *testing.T) string {
	root, err := os.MkdirTemp(runs, "")
	if err == nil {
		// Resolved, so the repo path matches the git toplevel munsu compares it with.
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil {
		t.Fatal(err)
	}
	madeRoot(root)
	if err := record(filepath.Join(root, "owner"), os.Getpid()); err != nil {
		t.Fatal(err)
	}
	reaper(t, root)
	t.Cleanup(func() {
		if err := end(root); err != nil {
			t.Errorf("end %s: %v", root, err)
		}
	})
	return root
}

// reaper starts reap for root: this test binary again, in its own process group so a ^C to the
// test's group leaves it running, holding on fd 3 the read end of a pipe whose only writer is
// this process. The pipe closes at the test's cleanup, after root's end, or when the test dies.
func reaper(t *testing.T, root string) {
	done, _, err := startReaper(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := done(); err != nil {
			t.Error(err)
		}
	})
}

// startReaper starts the reaper of root and returns once the reaper has read who its launcher is,
// so a test that dies at any point after it returns is the one the reaper names: until then this
// process waits for it, alive, as its parent. done, called once the test ran its own end, writes
// the byte that tells the reaper so, which a test that died never writes, closes the pipe and
// returns the reaper's failure with its log. pid is the reaper's.
func startReaper(root string) (done func() error, pid int, err error) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, 0, err
	}
	defer pr.Close()
	rr, rw, err := os.Pipe()
	if err != nil {
		pw.Close()
		return nil, 0, err
	}
	defer rr.Close()
	defer rw.Close()
	log, err := os.Create(root + ".reap")
	if err != nil {
		pw.Close()
		return nil, 0, err
	}
	defer log.Close()
	c := exec.Command(os.Args[0], "reap", root)
	c.ExtraFiles, c.Stdout, c.Stderr = []*os.File{pr, rw}, log, log
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		pw.Close()
		return nil, 0, err
	}
	rw.Close()
	rr.SetReadDeadline(time.Now().Add(time.Minute))
	if n, err := rr.Read(make([]byte, 1)); n != 1 {
		// Not yet waited for, the reaper's pid is still its own.
		pw.Close()
		c.Process.Kill()
		c.Wait()
		return nil, 0, fmt.Errorf("reaper of %s did not read its launcher: %v: %s", root, err, read(root+".reap"))
	}
	exited := make(chan error, 1)
	go func() { exited <- c.Wait() }()
	return func() error {
		pw.Write([]byte{1})
		pw.Close()
		if err := <-exited; err != nil {
			return fmt.Errorf("reaper of %s: %v: %s", root, err, read(root+".reap"))
		}
		return nil
	}, c.Process.Pid, nil
}

// reap ends root once its owner pipe on fd 3 closes, through reapRoot. Its launcher is the test
// that started it, which waits in startReaper until a byte on fd 4 says reap has probed it, so it
// is alive and the parent when probed, from the kernel's parent pid, not from argv or any file.
// E2E_REAP_DELAY holds the probe back, as a reaper not yet scheduled would be. A byte on fd 3
// says the launcher ran its own end; the parent pid cannot say it, since a killed launcher's fds
// close before its children are given another parent.
func reap(root string) int {
	if d, _ := time.ParseDuration(os.Getenv("E2E_REAP_DELAY")); d > 0 {
		time.Sleep(d)
	}
	launcher, err := probe(os.Getppid())
	ready := os.NewFile(4, "ready pipe")
	if err == nil {
		_, err = ready.Write([]byte{1})
	}
	ready.Close()
	var n int64
	if err == nil {
		n, err = io.Copy(io.Discard, os.NewFile(3, "owner pipe"))
	}
	if err == nil {
		err = reapRoot(root, launcher, n > 0)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e reap:", err)
		return 1
	}
	return 0
}

// reapLaunch starts a reaper for a root it makes in run, then exits at once without its end, as a
// test that dies right after it starts its fixture.
func reapLaunch(run string) int {
	root := filepath.Join(run, "r")
	err := os.Mkdir(root, 0o700)
	for _, p := range []string{filepath.Join(run, "owner"), filepath.Join(root, "owner")} {
		if err == nil {
			err = record(p, os.Getpid())
		}
	}
	pid := 0
	if err == nil {
		_, pid, err = startReaper(root)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e reap-launch:", err)
		return 1
	}
	fmt.Println(pid)
	return 0
}

// reapRoot ends root when launcher, the test that started the reaper, died without ending it. A
// root with no owner record was ended by its test. Root, taken from argv, is ended only when its
// owner record names launcher, by pid and start, and it is a resolved root of a run dir launcher
// made (runDir), so no root of another test process is ended. Among one launcher's roots argv
// alone picks; all of them belong to the same dead test. When launcher says it ran its
// own end (ended), that end failed, which it reports. Otherwise it waits until
// launcher is proven gone, which end requires: a dead test stays a zombie until go test reaps it.
// The run dir is left to the next run's sweep.
func reapRoot(root string, launcher proc.Ident, ended bool) error {
	owner, err := readIdent(filepath.Join(root, "owner"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if owner.PID != launcher.PID || !owner.SameStart(launcher) {
		return fmt.Errorf("%s names owner pid %d, not the reaper's launcher pid %d, so it is not ended", root, owner.PID, launcher.PID)
	}
	if ended {
		return fmt.Errorf("%s is left after its test's end", root)
	}
	if res, err := filepath.EvalSymlinks(root); err != nil || res != root {
		return fmt.Errorf("%s is not a resolved path (%s, %v), so it is not ended", root, res, err)
	}
	if err := runDir(filepath.Dir(root), launcher); err != nil {
		return err
	}
	for until := time.Now().Add(time.Minute); state(launcher) != proc.Dead; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(until) {
			return fmt.Errorf("launcher pid %d is not proven gone a minute after its pipe closed", launcher.PID)
		}
	}
	return end(root)
}

// runDir proves dir is a run dir as newRun makes it for owner: a resolved path directly in the
// resolved /tmp, named runPrefix*, whose owner record names owner. A root or run dir taken from
// argv or a file is checked with it before anything in it is ended.
func runDir(dir string, owner proc.Ident) error {
	tmp, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		return err
	}
	if res, err := filepath.EvalSymlinks(dir); err != nil || res != dir || filepath.Dir(dir) != tmp || !strings.HasPrefix(filepath.Base(dir), runPrefix) {
		return fmt.Errorf("%s is not a resolved run dir directly in %s (%v), so it is not ended", dir, tmp, err)
	}
	got, err := readIdent(filepath.Join(dir, "owner"))
	if err == nil && (got.PID != owner.PID || !got.SameStart(owner)) {
		err = fmt.Errorf("%s belongs to pid %d, not pid %d, so it is not ended", dir, got.PID, owner.PID)
	}
	return err
}

func hostRig(t *testing.T, host string) *rig {
	root := newRoot(t)
	r := &rig{t: t, host: host, root: root, home: filepath.Join(root, "h"), repo: filepath.Join(root, "repo")}
	bin := r.path("bin")
	hostBin, _ := exec.LookPath(host)
	fake, err := os.ReadFile("testdata/fake")
	for _, err := range []error{err, os.MkdirAll(bin, 0o700), os.MkdirAll(r.home, 0o700), os.MkdirAll(r.repo, 0o700), os.Link(built, filepath.Join(bin, "munsu")),
		os.WriteFile(filepath.Join(bin, "fake"), fake, 0o755), os.Symlink(hostBin, filepath.Join(bin, host))} {
		if err != nil {
			t.Fatal(err)
		}
	}
	r.env = []string{"HOME=" + r.home, "PATH=" + bin + ":/usr/bin:/bin:/usr/sbin:/sbin", "USER=" + os.Getenv("USER"),
		"LOGNAME=" + os.Getenv("USER"), "SHELL=/bin/sh", "TERM=xterm-256color", "LANG=en_US.UTF-8"}
	if host == "tmux" {
		r.tmuxLead()
	} else {
		r.env = append(r.env, "HERDR_SOCKET_PATH="+r.path("h", ".config", "herdr", "herdr.sock"))
		r.server()
	}
	return r
}

// TMUX_TMPDIR keeps a tmux call that names no socket in the root too.
func (r *rig) tmuxLead() {
	if err := os.MkdirAll(r.path("tmux"), 0o700); err != nil {
		r.t.Fatal(err)
	}
	r.env = append(r.env, "TMUX_TMPDIR="+r.path("tmux"))
	sock := r.path("tmux", "lead")
	f := strings.Fields(r.tmux("-S", sock, "new-session", "-d", "-s", leadSession(r.root), "-c", r.repo, "-P", "-F", "#{pane_id} #{pid} #{session_id}"))
	if len(f) != 3 {
		r.t.Fatalf("tmux lead pane %q", f)
	}
	r.env = append(r.env, "TMUX="+sock+","+f[1]+","+strings.TrimPrefix(f[2], "$"), "TMUX_PANE="+f[0])
}

func (r *rig) seats(args ...string) string {
	r.t.Helper()
	return r.tmux(append([]string{"-S", munsuOf(r.home).TmuxSock()}, args...)...)
}

func (r *rig) tmux(args ...string) string {
	r.t.Helper()
	c := exec.Command(r.path("bin", "tmux"), args...)
	c.Env = r.env
	out, err := c.CombinedOutput()
	if err != nil {
		r.t.Fatalf("tmux %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// Every herdr call names this server's socket, and it must start with no workspace, so no call
// reaches another server.
func (r *rig) server() {
	ws := r.serve()
	if len(ws) != 0 {
		r.t.Fatalf("the herdr CLI reached a server with %d workspaces, not the private one", len(ws))
	}
	var lead struct {
		RootPane struct {
			PaneID string `json:"pane_id"`
		} `json:"root_pane"`
	}
	r.herdr(&lead, "workspace", "create", "--label", "lead", "--cwd", r.repo, "--no-focus")
	r.env = append(r.env, "HERDR_PANE_ID="+lead.RootPane.PaneID)
}

func (r *rig) serve() []json.RawMessage {
	c := exec.Command(r.path("bin", "herdr"), "server")
	c.Env, c.Dir = r.env, r.home
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		r.t.Fatal(err)
	}
	go c.Wait()
	if err := record(r.path("server"), c.Process.Pid); err != nil {
		r.t.Fatal(err)
	}
	// The socket exists before the server accepts on it, so only an answer proves it ready.
	var ws struct{ Workspaces []json.RawMessage }
	r.waitFor("an answer from the herdr server", 10*time.Second, func() bool { return r.call(&ws, "workspace", "list") == nil })
	return ws.Workspaces
}

func (r *rig) herdr(v any, args ...string) {
	r.t.Helper()
	if err := r.call(v, args...); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) call(v any, args ...string) error {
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
		return fmt.Errorf("herdr %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return nil
}

func (r *rig) paneOf(tag string) string {
	r.t.Helper()
	if r.host == "tmux" {
		c := exec.Command(r.path("bin", "tmux"), "-S", munsuOf(r.home).TmuxSock(), "list-panes", "-a", "-F", "#{pane_id} #{@munsu_seat}")
		c.Env = r.env
		out, _ := c.Output()
		for _, l := range strings.Split(string(out), "\n") {
			if id, label, _ := strings.Cut(l, " "); label == tag {
				return id
			}
		}
		return ""
	}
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

func (r *rig) closePane(tag string) {
	r.t.Helper()
	p := r.paneOf(tag)
	if p == "" {
		r.t.Fatalf("no pane labelled %s\n%s", tag, r.evidence())
	}
	if r.host == "tmux" {
		r.seats("kill-pane", "-t", p)
	} else {
		r.herdr(nil, "pane", "close", p)
	}
	r.waitFor(tag+"'s pane gone", 10*time.Second, func() bool { return r.paneOf(tag) == "" })
}

func (r *rig) path(elem ...string) string { return filepath.Join(append([]string{r.root}, elem...)...) }

func (r *rig) write(p, data string) {
	r.t.Helper()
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

type plugin struct{ Name, State, Status string }

type task struct {
	ID      string
	Plugins []plugin
	Seats   []struct{ Name, State, Attention string }
	Rounds  []struct {
		N            int
		Sha, Outcome string
	}
	Stopped *struct{ Why string }
	Older   []struct{ Path string }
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

// stopped is stopped task id as munsu ls <id> shows it.
func (r *rig) stopped(id string) task {
	r.t.Helper()
	var ls struct{ Tasks []task }
	if err := json.Unmarshal([]byte(r.must("ls", id)), &ls); err != nil || len(ls.Tasks) != 1 || ls.Tasks[0].Stopped == nil {
		r.t.Fatalf("munsu ls %s: %+v, %v", id, ls.Tasks, err)
	}
	return ls.Tasks[0]
}

// outcome waits for round n of id to end, and returns its outcome and sha.
func (r *rig) outcome(id string, n int) (o, sha string) {
	r.t.Helper()
	r.waitFor(fmt.Sprintf("%s round %d outcome", id, n), 2*time.Minute, func() bool {
		t, _ := r.task(id)
		for _, rd := range t.Rounds {
			if rd.N == n && rd.Outcome != "open" {
				o, sha = rd.Outcome, rd.Sha
			}
		}
		return o != ""
	})
	return o, sha
}

// inbox reads the lead inbox until ok holds for all it printed; each read acks what it prints.
func (r *rig) inbox(what string, d time.Duration, ok func(string) bool) string {
	r.t.Helper()
	var inbox string
	waited := false
	defer func() {
		if !waited {
			r.t.Logf("the lead's inbox read, its last 4096 bytes:\n%s", inbox[max(0, len(inbox)-4096):])
		}
	}()
	r.waitFor(what, d, func() bool {
		inbox += r.must("inbox")
		return ok(inbox)
	})
	waited = true
	return inbox
}

func (r *rig) taskDir(id string) taskdir.Dir           { return taskdir.Dir(munsuOf(r.home).Tasks(id)) }
func (r *rig) seatDir(id, seat string) taskdir.SeatDir { return r.taskDir(id).Seat(seat) }

func (r *rig) fake(id, seat string, elem ...string) string {
	return filepath.Join(append([]string{r.seatDir(id, seat).Cfg()}, elem...)...)
}

func (r *rig) waitFor(what string, d time.Duration, ok func() bool) {
	r.t.Helper()
	for end := time.Now().Add(d); !ok(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatalf("no %s within %s\n%s", what, d, r.evidence())
		}
	}
}

func (r *rig) evidence() string {
	var b strings.Builder
	ls, err := r.munsu("ls")
	fmt.Fprintf(&b, "--- munsu ls (%v)\n%s\n", err, ls)
	files, _ := filepath.Glob(filepath.Join(r.seatDir("*", "*").Cfg(), "*"))
	for _, f := range append([]string{munsuOf(r.home).WatchLog()}, files...) {
		if data, err := os.ReadFile(f); err == nil {
			fmt.Fprintf(&b, "--- %s\n%s\n", f, data[max(0, len(data)-4096):])
		}
	}
	return b.String()
}
