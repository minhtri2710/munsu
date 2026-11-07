package e2e

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
)

// realServers names the Human's own pane servers, read before run scrubs the environment:
// the herdr socket, and the tmux sockets of TMUX and of the default server.
type realServers struct {
	herdr, herdrSock string
	tmux             string
	tmuxSocks        []string
}

func findServers() realServers {
	var s realServers
	s.herdr, _ = exec.LookPath("herdr")
	s.herdrSock = os.Getenv("HERDR_SOCKET_PATH")
	if home, err := os.UserHomeDir(); s.herdrSock == "" && err == nil {
		s.herdrSock = filepath.Join(home, ".config", "herdr", "herdr.sock")
	}
	s.tmux, _ = exec.LookPath("tmux")
	if sock, _, _ := strings.Cut(os.Getenv("TMUX"), ","); sock != "" {
		s.tmuxSocks = append(s.tmuxSocks, sock)
	}
	tmp := os.Getenv("TMUX_TMPDIR")
	if tmp == "" {
		tmp = "/tmp"
	}
	if def := filepath.Join(tmp, fmt.Sprintf("tmux-%d", os.Getuid()), "default"); !slices.Contains(s.tmuxSocks, def) {
		s.tmuxSocks = append(s.tmuxSocks, def)
	}
	return s
}

// paneState is a pane's root process, probed by pid, or the error probing it, and its
// foreground, as "pid command" items.
type paneState struct {
	root    proc.Ident
	rootErr string
	fg      string
	pid     int
}

// snapshot is every workspace, tab and pane on the real servers; a pane maps to its state,
// the others to the zero state. notes name a server that was not running, errs one that runs
// but could not be read.
type snapshot struct {
	units       map[string]paneState
	notes, errs []string
}

func (s realServers) snap() snapshot {
	sn := snapshot{units: map[string]paneState{}}
	if s.herdr == "" {
		sn.notes = append(sn.notes, "herdr is not on PATH")
	} else if _, err := os.Stat(s.herdrSock); err != nil {
		sn.notes = append(sn.notes, "herdr has no server socket at "+s.herdrSock)
	} else if err := s.snapHerdr(sn.units); errors.Is(err, errNoServer) {
		sn.notes = append(sn.notes, "herdr has no server at "+s.herdrSock)
	} else if err != nil {
		sn.errs = append(sn.errs, "herdr at "+s.herdrSock+": "+err.Error())
	}
	for _, sock := range s.tmuxSocks {
		if s.tmux == "" {
			sn.notes = append(sn.notes, "tmux is not on PATH")
			break
		}
		if _, err := os.Stat(sock); err != nil {
			sn.notes = append(sn.notes, "tmux has no server socket at "+sock)
		} else if err := s.snapTmux(sock, sn.units); errors.Is(err, errNoServer) {
			sn.notes = append(sn.notes, "tmux has no server at "+sock)
		} else if err != nil {
			sn.errs = append(sn.errs, "tmux at "+sock+": "+err.Error())
		}
	}
	return sn
}

func (s realServers) herdrCall(v any, args ...string) error {
	c := exec.Command(s.herdr, args...)
	c.Env = append(os.Environ(), "HERDR_SOCKET_PATH="+s.herdrSock)
	out, err := c.CombinedOutput()
	var fail struct{ Error struct{ Code string } }
	if err != nil && json.Unmarshal(out, &fail) == nil && fail.Error.Code == "server_not_running" {
		return errNoServer
	}
	if err != nil {
		return fmt.Errorf("herdr %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	var res struct{ Result json.RawMessage }
	if err := json.Unmarshal(out, &res); err != nil {
		return fmt.Errorf("herdr %s: %v", strings.Join(args, " "), err)
	}
	return json.Unmarshal(res.Result, v)
}

func (s realServers) snapHerdr(units map[string]paneState) error {
	var ws struct {
		Workspaces []struct {
			ID string `json:"workspace_id"`
		}
	}
	if err := s.herdrCall(&ws, "workspace", "list"); err != nil {
		return err
	}
	for _, w := range ws.Workspaces {
		units["herdr workspace "+w.ID] = paneState{}
		var tabs struct {
			Tabs []struct {
				ID string `json:"tab_id"`
			}
		}
		var panes struct {
			Panes []struct {
				ID string `json:"pane_id"`
			}
		}
		for _, err := range []error{s.herdrCall(&tabs, "tab", "list", "--workspace", w.ID), s.herdrCall(&panes, "pane", "list", "--workspace", w.ID)} {
			if err != nil {
				return err
			}
		}
		for _, t := range tabs.Tabs {
			units["herdr tab "+t.ID] = paneState{}
		}
		for _, p := range panes.Panes {
			var info struct {
				ProcessInfo struct {
					ShellPID   *int `json:"shell_pid"`
					Foreground []struct {
						PID   int
						Argv0 string
					} `json:"foreground_processes"`
				} `json:"process_info"`
			}
			if err := s.herdrCall(&info, "pane", "process-info", "--pane", p.ID); err != nil {
				return err
			}
			if info.ProcessInfo.ShellPID == nil {
				return fmt.Errorf("pane %s reports no shell_pid", p.ID)
			}
			pid := *info.ProcessInfo.ShellPID
			var fg []string
			for _, f := range info.ProcessInfo.Foreground {
				fg = append(fg, fmt.Sprintf("%d %s", f.PID, f.Argv0))
			}
			units["herdr pane "+p.ID] = rootState(pid, strings.Join(fg, ", "))
		}
	}
	return nil
}

var errNoServer = errors.New("no server")

// snapTmux reads one tmux server: a session is a workspace and a window a tab. A socket left
// by a server that exited is errNoServer.
func (s realServers) snapTmux(sock string, units map[string]paneState) error {
	out, err := exec.Command(s.tmux, "-S", sock, "list-panes", "-a", "-F", "#{session_id}\t#{window_id}\t#{pane_id}\t#{pane_pid}\t#{pane_current_command}").CombinedOutput()
	if err != nil && (strings.Contains(string(out), "no server running") || strings.Contains(string(out), "error connecting to")) {
		return errNoServer
	}
	if err != nil {
		return fmt.Errorf("list-panes: %v: %s", err, strings.TrimSpace(string(out)))
	}
	for l := range strings.Lines(string(out)) {
		f := strings.Split(strings.TrimRight(l, "\n"), "\t")
		if len(f) != 5 {
			return fmt.Errorf("list-panes: unexpected line %q", l)
		}
		pid, err := strconv.Atoi(f[3])
		if err != nil {
			return fmt.Errorf("list-panes: pane %s pid %q", f[2], f[3])
		}
		units["tmux "+sock+" session "+f[0]] = paneState{}
		units["tmux "+sock+" window "+f[1]] = paneState{}
		out, err := exec.Command("ps", "-o", "tpgid=", "-p", f[3]).Output()
		if err != nil {
			return fmt.Errorf("pane %s: foreground of pid %d: %v", f[2], pid, err)
		}
		units["tmux "+sock+" pane "+f[2]] = rootState(pid, strings.TrimSpace(string(out))+" "+f[4])
	}
	return nil
}

func rootState(pid int, fg string) paneState {
	id, err := proc.Probe(pid)
	s := paneState{root: id, fg: fg, pid: pid}
	if err != nil {
		s.rootErr = err.Error()
	}
	return s
}

// sameRoot compares roots by identity, so a stepped wall clock, which moves a Linux Start,
// keeps the root.
func (s paneState) sameRoot(o paneState) bool {
	return s.pid == o.pid && s.rootErr == o.rootErr && s.root.SameStart(o.root) && s.root.Program == o.root.Program
}

func (s paneState) rootText() string {
	if s.rootErr != "" {
		return fmt.Sprintf("%d: %s", s.pid, s.rootErr)
	}
	start := s.root.Start.Format("2006-01-02T15:04:05")
	if s.root.Boot != "" {
		start += fmt.Sprintf(" ticks %d", s.root.Ticks)
	}
	return fmt.Sprintf("%d %s %s", s.pid, start, s.root.Program)
}

// diff fails each unit of before that is gone from after or whose pane runs another root
// process, and notes each added unit and each changed foreground.
func diff(before, after snapshot) (fails, infos []string) {
	for _, k := range slices.Sorted(maps.Keys(before.units)) {
		b := before.units[k]
		a, ok := after.units[k]
		switch {
		case !ok:
			fails = append(fails, k+" is gone")
		case !a.sameRoot(b):
			fails = append(fails, fmt.Sprintf("%s root process changed: %s -> %s", k, b.rootText(), a.rootText()))
		case a.fg != b.fg:
			infos = append(infos, fmt.Sprintf("%s foreground changed: %s -> %s; likely Human activity", k, b.fg, a.fg))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(after.units)) {
		if _, ok := before.units[k]; !ok {
			infos = append(infos, k+" was added; likely Human activity")
		}
	}
	return fails, infos
}

// strays fails each process of this user whose executable lies under the runs dir. Every root
// has ended by then, so any such process escaped, whether into a real pane or detached.
func strays() ([]string, error) {
	exes, err := executables()
	if err != nil {
		return nil, err
	}
	var fails []string
	for _, p := range slices.Sorted(maps.Keys(exes)) {
		if i := slices.IndexFunc(exes[p], e2eBinary); i >= 0 {
			fails = append(fails, fmt.Sprintf("pid %d runs the e2e binary %s", p, exes[p][i]))
		}
	}
	return fails, nil
}

// executables maps each process of this user to the paths of its executable and, on darwin,
// the other files it maps as text.
func executables() (map[int][]string, error) {
	exes := map[int][]string{}
	if runtime.GOOS == "linux" {
		ents, err := os.ReadDir("/proc")
		if err != nil {
			return nil, err
		}
		for _, e := range ents {
			if p, err := strconv.Atoi(e.Name()); err == nil {
				if exe, err := os.Readlink(filepath.Join("/proc", e.Name(), "exe")); err == nil {
					exes[p] = []string{exe}
				}
			}
		}
		return exes, nil
	}
	// lsof exits 1 when it cannot read some process; its output still holds the others.
	out, err := exec.Command("lsof", "-n", "-P", "-w", "-a", "-d", "txt", "-F", "pn", "-u", strconv.Itoa(os.Getuid())).Output()
	var ee *exec.ExitError
	if err != nil && !(errors.As(err, &ee) && ee.ExitCode() == 1 && len(out) > 0) {
		return nil, fmt.Errorf("lsof: %w", err)
	}
	pid := 0
	for l := range strings.Lines(string(out)) {
		l = strings.TrimRight(l, "\n")
		switch {
		case strings.HasPrefix(l, "p"):
			pid, _ = strconv.Atoi(l[1:])
		case strings.HasPrefix(l, "n") && pid > 0:
			exes[pid] = append(exes[pid], l[1:])
		}
	}
	return exes, nil
}

func e2eBinary(exe string) bool {
	return strings.HasPrefix(exe, runs+"/") || strings.HasPrefix(exe, "/private"+runs+"/")
}

// made lists the roots this run created, so the gate can prove each one ended.
var made struct {
	sync.Mutex
	roots []string
}

func madeRoot(root string) {
	made.Lock()
	defer made.Unlock()
	made.roots = append(made.roots, root)
}

// leftovers fails each root this run made that still exists; a root holds its pane servers'
// sockets.
func leftovers() []string {
	made.Lock()
	defer made.Unlock()
	var fails []string
	for _, r := range made.roots {
		if _, err := os.Lstat(r); !errors.Is(err, os.ErrNotExist) {
			fails = append(fails, r+" was left behind")
		}
	}
	return fails
}

// gate compares the real servers after the run with before, and prints each finding.
func gate(s realServers, before snapshot) bool {
	after := s.snap()
	st, err := strays()
	if err != nil {
		st = []string{"cannot check for e2e binaries: " + err.Error()}
	}
	fails, infos := judge(before, after, st, leftovers())
	fmt.Fprintf(os.Stderr, "e2e: real session: checked %d workspaces, tabs and panes before and %d after\n", len(before.units), len(after.units))
	for _, i := range infos {
		fmt.Fprintln(os.Stderr, "e2e: real session: INFO", i)
	}
	for _, f := range fails {
		fmt.Fprintln(os.Stderr, "e2e: real session: FAIL", f)
	}
	return len(fails) == 0
}

// judge fails on a lost or changed unit, a server that runs but could not be read, an
// escaped e2e binary and a left root; a server that was not running is only noted.
func judge(before, after snapshot, strays, left []string) (fails, infos []string) {
	fails, infos = diff(before, after)
	for _, n := range before.notes {
		infos = append(infos, "not checked: "+n)
	}
	fails = append(append(append(append(fails, before.errs...), after.errs...), strays...), left...)
	return fails, infos
}

// TestSessionDiff: a real unit that is gone or runs another root process fails the run; an
// added unit and a changed foreground are only noted.
func TestSessionDiff(t *testing.T) {
	sh := paneState{root: proc.Ident{PID: 7, Start: time.Date(2026, 10, 23, 10, 0, 0, 0, time.Local), Boot: "b1", Ticks: 500, Program: "-fish"}, fg: "7 fish", pid: 7}
	pi := sh
	pi.fg = "9 pi"
	stepped := sh
	stepped.root.Start = sh.root.Start.Add(3 * time.Second)
	respawned := sh
	respawned.root.Ticks = 900
	base := map[string]paneState{"herdr workspace w1": {}, "herdr tab w1:t1": {}, "herdr pane w1:p1": sh}
	with := func(k string, v *paneState) snapshot {
		u := maps.Clone(base)
		if v == nil {
			delete(u, k)
		} else {
			u[k] = *v
		}
		return snapshot{units: u}
	}
	for _, c := range []struct {
		name         string
		after        snapshot
		fails, infos []string
	}{
		{"unchanged, the wall clock stepped 3s", with("herdr pane w1:p1", &stepped), nil, nil},
		{"pane gone", with("herdr pane w1:p1", nil), []string{"herdr pane w1:p1 is gone"}, nil},
		{"tab gone", with("herdr tab w1:t1", nil), []string{"herdr tab w1:t1 is gone"}, nil},
		{"workspace gone", with("herdr workspace w1", nil), []string{"herdr workspace w1 is gone"}, nil},
		{"root process changed", with("herdr pane w1:p1", &respawned),
			[]string{"herdr pane w1:p1 root process changed: 7 2026-10-23T10:00:00 ticks 500 -fish -> 7 2026-10-23T10:00:00 ticks 900 -fish"}, nil},
		{"foreground changed", with("herdr pane w1:p1", &pi), nil,
			[]string{"herdr pane w1:p1 foreground changed: 7 fish -> 9 pi; likely Human activity"}},
		{"tab added", with("herdr tab w1:t2", &paneState{}), nil, []string{"herdr tab w1:t2 was added; likely Human activity"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fails, infos := diff(snapshot{units: base}, c.after)
			if !slices.Equal(fails, c.fails) || !slices.Equal(infos, c.infos) {
				t.Errorf("fails %q infos %q, want %q %q", fails, infos, c.fails, c.infos)
			}
		})
	}
}

// TestE2EBinary: only paths under this run's dir, as given or under /private, are e2e binaries;
// another run's are not.
func TestE2EBinary(t *testing.T) {
	other, err := newRun()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(other) })
	for exe, want := range map[string]bool{
		runs + "/abc/bin/munsu":             true,
		"/private" + runs + "/abc/bin/fake": true,
		other + "/abc/bin/munsu":            false,
		runs + "x/bin/munsu":                false,
		"/Users/h/.local/bin/munsu":         false,
		"/opt/homebrew/bin/tmux":            false,
	} {
		if got := e2eBinary(exe); got != want {
			t.Errorf("e2eBinary(%q) = %v, want %v", exe, got, want)
		}
	}
}

// TestStrays: a running process whose executable lies under the runs dir fails, and the same
// program from elsewhere does not. The program is this test binary as the fake plugin, which
// blocks reading its stdin.
func TestStrays(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(runs, "stray")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	data, err := os.ReadFile(self)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "plugin"), data, 0o755)
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, exe string
		fail      bool
	}{
		{"e2e binary", filepath.Join(dir, "plugin"), true},
		{"other binary", self, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := exec.Command(c.exe, "hook", "x")
			w, err := p.StdinPipe()
			if err == nil {
				err = p.Start()
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { w.Close(); p.Wait() })
			mine := fmt.Sprintf("pid %d runs the e2e binary ", p.Process.Pid)
			found := false
			for end := time.Now().Add(5 * time.Second); !found && time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
				fails, err := strays()
				if err != nil {
					t.Fatal(err)
				}
				found = slices.ContainsFunc(fails, func(f string) bool { return strings.HasPrefix(f, mine) })
				if !c.fail {
					break
				}
			}
			if found != c.fail {
				t.Errorf("pid %d of %s reads as a stray: %v, want %v", p.Process.Pid, c.exe, found, c.fail)
			}
		})
	}
}

// TestSnapNotes: a readable server yields its units, a server with no socket or one that is
// not running is noted, and a server that runs but cannot be read is an error.
func TestSnapNotes(t *testing.T) {
	dir := t.TempDir()
	script := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	sock := script("sock", "")
	// herdrOne is a herdr with one workspace, tab and pane whose shell is pid, or none for 0.
	herdrOne := func(pid int) string {
		shell := "null"
		if pid > 0 {
			shell = strconv.Itoa(pid)
		}
		return `case "$1 $2" in
"workspace list") echo '{"result":{"workspaces":[{"workspace_id":"w1"}]}}';;
"tab list") echo '{"result":{"tabs":[{"tab_id":"w1:t1"}]}}';;
"pane list") echo '{"result":{"panes":[{"pane_id":"w1:p1"}]}}';;
*) echo '{"result":{"process_info":{"shell_pid":` + shell + `,"foreground_processes":[]}}}';;
esac`
	}
	gone := filepath.Join(dir, "gone")
	stopped := `echo '{"error":{"code":"server_not_running"}}'; exit 1`
	for _, c := range []struct {
		name               string
		s                  realServers
		units, notes, errs int
	}{
		{"no binaries", realServers{tmuxSocks: []string{sock}}, 0, 2, 0},
		{"servers readable", realServers{herdr: script("h0", herdrOne(os.Getpid())), herdrSock: sock,
			tmux: script("t0", fmt.Sprintf(`printf '$1\t@1\t%%%%1\t%d\tsh\n'`, os.Getpid())), tmuxSocks: []string{sock}}, 6, 0, 0},
		{"no sockets", realServers{herdr: "/usr/bin/false", herdrSock: gone, tmux: "/usr/bin/false", tmuxSocks: []string{gone}}, 0, 2, 0},
		{"servers not running", realServers{herdr: script("h1", stopped), herdrSock: sock, tmux: script("t1", "echo no server running on x >&2; exit 1"), tmuxSocks: []string{sock}}, 0, 2, 0},
		{"servers unreadable", realServers{herdr: "/usr/bin/false", herdrSock: sock, tmux: "/usr/bin/false", tmuxSocks: []string{sock}}, 0, 0, 2},
		{"herdr pane without a shell pid", realServers{herdr: script("h2", herdrOne(0)), herdrSock: sock}, 2, 0, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			sn := c.s.snap()
			if len(sn.units) != c.units || len(sn.notes) != c.notes || len(sn.errs) != c.errs {
				t.Errorf("units %v notes %q errs %q, want %d, %d and %d", sn.units, sn.notes, sn.errs, c.units, c.notes, c.errs)
			}
		})
	}
}

// TestJudge: an unreadable server, an escaped binary and a left root each fail the run; a
// server that was not running is only noted.
func TestJudge(t *testing.T) {
	ok := snapshot{units: map[string]paneState{}}
	for _, c := range []struct {
		name          string
		before, after snapshot
		strays, left  []string
		fails, infos  []string
	}{
		{"clean", ok, ok, nil, nil, nil, nil},
		{"server not running", snapshot{notes: []string{"tmux has no server at s"}}, ok, nil, nil, nil, []string{"not checked: tmux has no server at s"}},
		{"unreadable before", snapshot{errs: []string{"herdr at s: x"}}, ok, nil, nil, []string{"herdr at s: x"}, nil},
		{"unreadable after", ok, snapshot{errs: []string{"herdr at s: x"}}, nil, nil, []string{"herdr at s: x"}, nil},
		{"escaped binary", ok, ok, []string{"pid 9 runs the e2e binary b"}, nil, []string{"pid 9 runs the e2e binary b"}, nil},
		{"left root", ok, ok, nil, []string{"r was left behind"}, []string{"r was left behind"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			fails, infos := judge(c.before, c.after, c.strays, c.left)
			if !slices.Equal(fails, c.fails) || !slices.Equal(infos, c.infos) {
				t.Errorf("fails %q infos %q, want %q %q", fails, infos, c.fails, c.infos)
			}
		})
	}
}

// TestLeftovers: a root this run made fails while it exists, and not once it is gone.
func TestLeftovers(t *testing.T) {
	root := t.TempDir()
	madeRoot(root)
	if got := leftovers(); !slices.Contains(got, root+" was left behind") {
		t.Errorf("leftovers %q lack %s", got, root)
	}
	os.Remove(root)
	if got := leftovers(); slices.Contains(got, root+" was left behind") {
		t.Errorf("leftovers %q hold the removed %s", got, root)
	}
}
