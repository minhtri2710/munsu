package e2e

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"go.yaml.in/yaml/v3"
)

func TestHostVerdict(t *testing.T) {
	for _, tc := range []struct {
		name, host string
		onPath     bool
		hosts, env string
		runs, fail bool
	}{
		{"herdr present", "herdr", true, "", "", true, false},
		{"herdr missing, unclaimed", "herdr", false, "", "", false, false},
		{"herdr missing, named", "herdr", false, "herdr", "", false, true},
		{"herdr missing, named with spaces", "herdr", false, "tmux, herdr", "", false, true},
		{"herdr missing, HERDR_ENV=1", "herdr", false, "", "1", false, true},
		{"herdr missing, HERDR_ENV=0", "herdr", false, "", "0", false, false},
		{"tmux present", "tmux", true, "", "", true, false},
		{"tmux missing, named", "tmux", false, "herdr,tmux", "", false, true},
		{"tmux missing, HERDR_ENV=1 claims only herdr", "tmux", false, "", "1", false, false},
	} {
		why, fail := verdict(tc.host, tc.onPath, tc.hosts, tc.env)
		if (why == "") != tc.runs || fail != tc.fail {
			t.Errorf("%s: why %q, fail %v; want runs %v, fail %v", tc.name, why, fail, tc.runs, tc.fail)
		}
	}
}

// record writes, byte for byte, the owner record scripts/testdata/e2e-owner.yaml that
// TestDarwin gives darwin.sh, which reads its program line.
func TestEndProvesOwnership(t *testing.T) {
	{
		golden := filepath.Join("..", "scripts", "testdata", "e2e-owner.yaml")
		id, err := readIdent(golden)
		p := filepath.Join(t.TempDir(), "owner")
		if err == nil {
			probe = func(int) (proc.Ident, error) { return id, nil }
			err = record(p, id.PID)
			probe = proc.Probe
		}
		if err != nil || read(p) != read(golden) {
			t.Fatalf("record wrote %q, want %s %q: %v", read(p), golden, read(golden), err)
		}
	}
	sleep := func(attr *syscall.SysProcAttr) (*exec.Cmd, chan error) {
		c := exec.Command("sleep", "60")
		c.SysProcAttr = attr
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		exited := make(chan error, 1)
		go func() { exited <- c.Wait() }()
		t.Cleanup(func() { c.Process.Kill() })
		return c, exited
	}
	rec := func(pid int) string {
		p := filepath.Join(t.TempDir(), "rec")
		if err := record(p, pid); err != nil {
			t.Fatal(err)
		}
		return read(p)
	}
	// identOf is pid's ident, naming program when set, as a seat's ident names its harness, and
	// passed through recycle when set.
	identOf := func(pid int, program string, recycle func(proc.Ident) proc.Ident) proc.Ident {
		id, err := proc.Probe(pid)
		if err != nil {
			t.Fatal(err)
		}
		if program != "" {
			id.Program = program
		}
		if recycle != nil {
			id = recycle(id)
		}
		return id
	}
	recordAt := func(path string, v any) {
		data, err := yaml.Marshal(v)
		for _, err := range []error{err, os.MkdirAll(filepath.Dir(path), 0o700)} {
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tmuxBin, tmuxErr := exec.LookPath("tmux")
	if tmuxErr != nil {
		t.Log("UNVERIFIED: tmux is not on PATH, so no row checks the tmux session")
	}
	gone, exited := sleep(nil)
	goneRec := rec(gone.Process.Pid)
	gone.Process.Kill()
	<-exited
	alive, _ := sleep(nil)
	laterStart := func(id proc.Ident) proc.Ident { id.Start, id.Ticks = id.Start.Add(time.Second), id.Ticks+1; return id }
	otherProgram := func(id proc.Ident) proc.Ident { id.Program = "other"; return id }

	for _, tc := range []struct {
		name, owner string
		kept        bool
		recycle     func(proc.Ident) proc.Ident
	}{
		{"no owner record", "", true, nil},
		{"an unreadable owner record", "\x00{not yaml", true, nil},
		{"an owner record with an empty ident", "format: " + identFormat + "\n", true, nil},
		{"an owner record without the format", strings.SplitN(goneRec, "\n", 2)[1], true, nil},
		{"an owner record with an unknown field", goneRec + "host: elsewhere\n", true, nil},
		{"an owner record in another format", fmt.Sprintf(`{"PID":%d,"Start":"2026-10-20T12:00:00+07:00","Program":"sleep 60"}`, gone.Process.Pid), true, nil},
		{"an owner that still runs", rec(alive.Process.Pid), true, nil},
		{"an owner pid running another program", strings.Replace(rec(alive.Process.Pid), "sleep 60", "other", 1), true, nil},
		{"an owner that is gone", goneRec, false, nil},
		{"this process as owner", rec(os.Getpid()), false, nil},
		{"this process as owner, recorded pids started later", rec(os.Getpid()), false, laterStart},
		{"this process as owner, recorded pids run another program", rec(os.Getpid()), false, otherProgram},
	} {
		// Short, since a tmux socket path is capped near 104 bytes.
		root, err := os.MkdirTemp("", "end")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(root) })
		var tmuxSrvs []proc.Ident
		kill := !tc.kept && tc.recycle == nil
		if tmuxErr == nil && tc.recycle == nil {
			tmuxSrvs = []proc.Ident{tmuxSession(t, tmuxBin, root, filepath.Join(root, "tmux", "lead"), leadSession(root)),
				tmuxSession(t, tmuxBin, root, munsuOf(filepath.Join(root, "h")).TmuxSock(), "munsu")}
		}
		srv, srvExited := sleep(nil)
		husk, huskExited := sleep(nil)
		watcher, watcherExited := sleep(nil)
		seat, seatExited := sleep(&syscall.SysProcAttr{Setpgid: true})
		_, memberExited := sleep(&syscall.SysProcAttr{Setpgid: true, Pgid: seat.Process.Pid})
		recordAt(filepath.Join(root, "server"), identRecord{identFormat, identOf(srv.Process.Pid, "", tc.recycle)})
		recordAt(filepath.Join(root, "husk"), identRecord{identFormat, identOf(husk.Process.Pid, "", tc.recycle)})
		recordAt(munsuOf(filepath.Join(root, "h")).WatchBeat(), beat.Beat{Ident: identOf(watcher.Process.Pid, "", tc.recycle)})
		recordAt(taskdir.Dir(munsuOf(filepath.Join(root, "h")).Tasks("t1")).Seat("soldier-1").Ident(), identOf(seat.Process.Pid, "sleep", tc.recycle))
		if tc.owner != "" {
			if err := os.WriteFile(filepath.Join(root, "owner"), []byte(tc.owner), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		end(root)
		_, err = os.Lstat(root)
		wait := 200 * time.Millisecond
		if kill {
			wait = 5 * time.Second
		}
		for _, id := range tmuxSrvs {
			if live := !notAlive(id, wait); live != tc.kept {
				t.Errorf("%s: tmux server %d live %v; want %v", tc.name, id.PID, live, tc.kept)
			}
		}
		for _, p := range []struct {
			what   string
			exited chan error
		}{{"server", srvExited}, {"herdr husk", huskExited}, {"watcher", watcherExited}, {"seat", seatExited}, {"a process in the seat's group", memberExited}} {
			killed := false
			select {
			case <-p.exited:
				killed = true
			case <-time.After(wait):
			}
			if kept := err == nil; kept != tc.kept || killed != kill {
				t.Errorf("%s: root kept %v, %s killed %v; want kept %v, killed %v", tc.name, kept, p.what, killed, tc.kept, kill)
			}
		}
	}
}

func tmuxSession(t *testing.T, tmuxBin, root, sock, name string) proc.Ident {
	t.Helper()
	tm := func(args ...string) ([]byte, error) {
		return exec.Command(tmuxBin, append([]string{"-S", sock}, args...)...).Output()
	}
	bin := filepath.Join(root, "bin", "tmux")
	for _, err := range []error{os.MkdirAll(filepath.Dir(bin), 0o700), os.MkdirAll(filepath.Dir(sock), 0o700)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(bin); err != nil {
		if err := os.Symlink(tmuxBin, bin); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tm("-f", "/dev/null", "new-session", "-d", "-s", name, "sleep 60"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tm("kill-session", "-t", "="+name) })
	out, err := tm("display-message", "-p", "-t", "="+name+":", "#{pid}")
	var id proc.Ident
	if err == nil {
		var n int
		if n, err = strconv.Atoi(strings.TrimSpace(string(out))); err == nil {
			id, err = proc.Probe(n)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestEndKeepsUnendedTmux(t *testing.T) {
	present(t, "tmux")
	tmuxBin, _ := exec.LookPath("tmux")
	for _, tc := range []struct {
		name  string
		stale bool
	}{
		{"server answers", false},
		{"server gone, sockets stale", true},
	} {
		root, err := os.MkdirTemp("", "end")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(root) })
		lead := tmuxSession(t, tmuxBin, root, filepath.Join(root, "tmux", "lead"), leadSession(root))
		seats := tmuxSession(t, tmuxBin, root, munsuOf(filepath.Join(root, "h")).TmuxSock(), "munsu")
		if tc.stale {
			for _, id := range []proc.Ident{lead, seats} {
				syscall.Kill(id.PID, syscall.SIGKILL)
				notAlive(id, 5*time.Second)
			}
		}
		srv := exec.Command("sleep", "60")
		if err := srv.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { srv.Process.Kill() })
		exited := make(chan struct{})
		go func() { srv.Wait(); close(exited) }()
		for _, err := range []error{record(filepath.Join(root, "owner"), os.Getpid()), record(filepath.Join(root, "server"), srv.Process.Pid),
			os.RemoveAll(filepath.Join(root, "bin"))} {
			if err != nil {
				t.Fatal(err)
			}
		}
		err = end(root)
		_, lerr := os.Lstat(root)
		if kept := lerr == nil; kept == tc.stale || (err == nil) != tc.stale || !tc.stale && state(lead) != proc.Alive {
			t.Errorf("%s: end: %v; root kept %v, lead server live %v", tc.name, err, kept, state(lead) == proc.Alive)
		}
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			t.Errorf("%s: the recorded server still runs after end", tc.name)
		}
	}
}

// The rows read the signals through kill and pass on only those to the test's own processes,
// so none reaches pid 1 or another group.
func TestEndSignals(t *testing.T) {
	var sent, ours []int
	kill = func(pid int, sig syscall.Signal) error {
		sent = append(sent, pid)
		if slices.Contains(ours, pid) {
			return syscall.Kill(pid, sig)
		}
		return nil
	}
	t.Cleanup(func() { kill, probe = syscall.Kill, proc.Probe })
	var exited chan error
	sleepIn := func(dir, secs string, attr *syscall.SysProcAttr) int {
		c := exec.Command("sleep", secs)
		c.Dir, c.SysProcAttr = dir, attr
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		exited = make(chan error, 1)
		go func(done chan error) { done <- c.Wait() }(exited)
		t.Cleanup(func() { c.Process.Kill() })
		return c.Process.Pid
	}
	sleep := func(attr *syscall.SysProcAttr) int { return sleepIn("", "60", attr) }
	ident := func(pid int, program string) []byte {
		id, err := proc.Probe(pid)
		if err != nil {
			t.Fatal(err)
		}
		if program != "" {
			id.Program = program
		}
		data, err := yaml.Marshal(id)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	write := func(path string, data []byte) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	seat := func(root string, data []byte) {
		write(taskdir.Dir(munsuOf(filepath.Join(root, "h")).Tasks("t1")).Seat("soldier-1").Ident(), data)
	}
	loner := sleep(nil)
	leader := sleep(&syscall.SysProcAttr{Setpgid: true})
	watcher := sleep(nil)
	unread := sleep(&syscall.SysProcAttr{Setpgid: true})
	unprobed := sleep(nil)
	fails := func(cmd, arg string) {
		real, err := exec.LookPath(cmd)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		write(filepath.Join(dir, cmd), []byte("#!/bin/sh\nfor a; do [ \"$a\" = "+arg+" ] && { echo "+cmd+": injected >&2; exit 1; }; done\nexec "+real+" \"$@\"\n"))
		t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	}
	newRoot := func() string {
		root, err := os.MkdirTemp("", "end")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(root) })
		if err := record(filepath.Join(root, "owner"), os.Getpid()); err != nil {
			t.Fatal(err)
		}
		return root
	}
	beatData := func(pid int) []byte {
		id, err := proc.Probe(pid)
		data, merr := yaml.Marshal(beat.Beat{Ident: id})
		for _, err := range []error{err, merr} {
			if err != nil {
				t.Fatal(err)
			}
		}
		return data
	}
	// A watcher in its startup window works in the root, recorded nowhere until its first beat.
	starting := newRoot()
	if err := os.Mkdir(filepath.Join(starting, "repo"), 0o700); err != nil {
		t.Fatal(err)
	}
	startingWatcher := sleepIn(filepath.Join(starting, "repo"), "60", nil)
	path := os.Getenv("PATH")
	for _, tc := range []struct {
		name       string
		ours, want []int
		kept       bool
		root       string
		setup      func(root string)
	}{
		{"a seat recorded as pid 1", nil, []int{1}, true, "", func(root string) { seat(root, ident(1, "")) }},
		{"a seat that leads no group", []int{loner}, []int{loner}, false, "", func(root string) { seat(root, ident(loner, "sleep")) }},
		{"a seat that leads its group", []int{leader, -leader}, []int{leader, -leader}, false, "", func(root string) { seat(root, ident(leader, "sleep")) }},
		{"a seat that leads its group, the groups unread", []int{unread}, []int{unread}, true, "", func(root string) {
			seat(root, ident(unread, "sleep"))
			fails("ps", "-A")
		}},
		{"a seat whose probe fails", []int{unprobed}, nil, true, "", func(root string) {
			seat(root, ident(unprobed, "sleep"))
			probe = func(pid int) (proc.Ident, error) {
				if pid == unprobed {
					return proc.Ident{}, errors.New("probe: injected")
				}
				return proc.Probe(pid)
			}
		}},
		{"the working dirs unread", nil, nil, true, "", func(string) { fails("lsof", "cwd") }},
		{"a hook that works in the root, recorded nowhere, and exits", nil, nil, false, "", func(root string) { sleepIn(root, "2", nil) }},
		{"a hook that works in the root, recorded nowhere, and runs on", nil, nil, true, "", func(root string) { sleepIn(root, "60", nil) }},
		{"a watcher that works in the root and records itself after end began", []int{startingWatcher}, []int{startingWatcher}, false, starting, func(root string) {
			prep, dst := filepath.Join(root, "beat"), munsuOf(filepath.Join(root, "h")).WatchBeat()
			write(prep, beatData(startingWatcher))
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				t.Fatal(err)
			}
			// The first working dirs read, after every records read before it, records the watcher.
			real, err := exec.LookPath("lsof")
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			write(filepath.Join(dir, "lsof"), []byte("#!/bin/sh\nmv "+prep+" "+dst+" 2>/dev/null\nexec "+real+" \"$@\"\n"))
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
		}},
		{"a watcher recorded while tmux ends", []int{watcher}, []int{watcher}, false, "", func(root string) {
			prep, dst := filepath.Join(root, "beat"), munsuOf(filepath.Join(root, "h")).WatchBeat()
			write(prep, beatData(watcher))
			write(filepath.Join(root, "tmux", "lead"), nil)
			write(filepath.Join(root, "bin", "tmux"), []byte("#!/bin/sh\nexec mv "+prep+" "+dst+"\n"))
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		root := tc.root
		if root == "" {
			root = newRoot()
		}
		exited = nil
		tc.setup(root)
		sent, ours = nil, tc.ours
		err := end(root)
		t.Setenv("PATH", path)
		probe = proc.Probe
		if _, lerr := os.Lstat(root); !slices.Equal(sent, tc.want) || (lerr == nil) != tc.kept {
			t.Errorf("%s: end sent SIGKILL to %v and kept the root %v (%v); want %v and %v", tc.name, sent, lerr == nil, err, tc.want, tc.kept)
		}
		if exited != nil && !tc.kept {
			select {
			case <-exited:
			case <-time.After(500 * time.Millisecond):
				t.Errorf("%s: end removed the root while a process recorded nowhere still worked in it", tc.name)
			}
		}
	}
}

func TestEndMerge(t *testing.T) {
	at := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	p := liveProc{proc.Ident{PID: 4242, Start: at, Program: "sleep"}, false}
	reused := liveProc{proc.Ident{PID: 4242, Start: at.Add(time.Second), Program: "sleep"}, false}
	for _, tc := range []struct {
		name string
		more []liveProc
		want []liveProc
	}{
		{"a reused pid", []liveProc{reused}, []liveProc{p, reused}},
		{"the same process", []liveProc{p}, []liveProc{p}},
	} {
		if got := merge([]liveProc{p}, tc.more); !slices.Equal(got, tc.want) {
			t.Errorf("%s: merge gives %v; want %v", tc.name, got, tc.want)
		}
	}
}

func TestEndRun(t *testing.T) {
	sleep := func() *exec.Cmd {
		c := exec.Command("sleep", "60")
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Process.Kill(); c.Wait() })
		return c
	}
	gone := sleep()
	server := exec.Command("sleep", "60")
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Process.Kill() })
	exited := make(chan struct{})
	go func() { server.Wait(); close(exited) }()
	rec := func(path string, pid int) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := record(path, pid); err != nil {
			t.Fatal(err)
		}
	}
	dir := func(owner int, child bool) string {
		d, err := os.MkdirTemp("", "run")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(d) })
		rec(filepath.Join(d, "owner"), owner)
		if child {
			rec(filepath.Join(d, "root", "owner"), owner)
		}
		return d
	}
	goneRun := dir(gone.Process.Pid, true)
	// a has no owner record, so nothing proves it may be ended; b's pane server still runs.
	partRun := dir(gone.Process.Pid, false)
	rec(filepath.Join(partRun, "b", "owner"), gone.Process.Pid)
	rec(filepath.Join(partRun, "b", "server"), server.Process.Pid)
	if err := os.Mkdir(filepath.Join(partRun, "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	liveRun := dir(os.Getppid(), true)
	gone.Process.Kill()
	gone.Wait()
	for _, tc := range []struct {
		name        string
		dir         string
		sweep       bool
		kept, fails bool
	}{
		{"a gone run, swept", goneRun, true, false, false},
		{"a gone run with an unprovable root, swept", partRun, true, true, true},
		{"a live run, swept", liveRun, true, true, true},
		{"this run holding a root", dir(os.Getpid(), true), false, true, false},
		{"this run holding no root", dir(os.Getpid(), false), false, false, false},
	} {
		err := endRun(tc.dir, tc.sweep)
		if _, lerr := os.Lstat(tc.dir); (lerr == nil) != tc.kept || (err != nil) != tc.fails {
			t.Errorf("%s: dir kept %v, err %v; want kept %v, an error %v", tc.name, lerr == nil, err, tc.kept, tc.fails)
		}
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Error("the sweep stopped at the unprovable root a and left b's pane server running")
	}
	if _, err := os.Lstat(filepath.Join(partRun, "b")); err == nil {
		t.Error("the sweep left root b, which it could end")
	}
}

// TestReapDeadTest: a test killed mid-task with its process group, as by ^C or a timeout, runs
// no cleanup. Its reaper then ends the root: the seat, its process group, the pane server and the
// root itself, before any later run's sweep.
func TestReapDeadTest(t *testing.T) {
	if out := os.Getenv("E2E_REAP_CHILD"); out != "" {
		r := newRig(t, "tmux")
		r.must("start", "p1", "-m", `soldier: until [ -e "$FAKE_DIR/release" ]; do sleep 0.2; done`)
		r.waitFor("soldier-1 in step 1", time.Minute, func() bool { return strings.Contains(read(r.fake("p1", "soldier-1", "log")), " step 1 begin") })
		seat, err := r.seatDir("p1", "soldier-1").ReadIdent()
		if err != nil {
			t.Fatal(err)
		}
		server, err := strconv.Atoi(strings.TrimSpace(r.seats("display-message", "-p", "#{pid}")))
		for _, err := range []error{err, record(filepath.Join(out, "seat"), seat.PID), record(filepath.Join(out, "server"), server),
			os.WriteFile(filepath.Join(out, "root"), []byte(r.root), 0o600)} {
			if err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(time.Hour)
	}
	present(t, "tmux")
	out := t.TempDir()
	log, err := os.Create(filepath.Join(out, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	c := exec.Command(os.Args[0], "-test.run=^TestReapDeadTest$", "-test.v", "-test.timeout=5m")
	c.Env, c.Stdout, c.Stderr = append(os.Environ(), "E2E_REAP_CHILD="+out, "E2E_HOSTS=tmux"), log, log
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	child, err := probe(c.Process.Pid)
	// stop is the only signal to the child's group, sent while its leader is not yet reaped, so the
	// group id cannot name another group; it then reaps the leader, which is a zombie a while
	// first, as go test may leave a killed test binary, so the reaper must wait it out.
	stop := sync.OnceFunc(func() {
		syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		time.Sleep(2 * time.Second)
		c.Wait()
	})
	t.Cleanup(stop)
	if err != nil {
		t.Fatal(err)
	}
	var root string
	wait := func(what string, d time.Duration, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(d); !ok(); time.Sleep(200 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("no %s within %s; the child's log:\n%s\nthe reaper's log:\n%s", what, d, read(filepath.Join(out, "log")), read(root+".reap"))
			}
		}
	}
	wait("child in step 1", 2*time.Minute, func() bool { return read(filepath.Join(out, "root")) != "" })
	root = read(filepath.Join(out, "root"))
	// Whatever the reaper leaves, the next run's sweep would end; this test ends it itself, once
	// the child is gone and only when the child's file names a run dir the child made.
	t.Cleanup(func() {
		stop()
		run := filepath.Dir(root)
		err := runDir(run, child)
		if err == nil {
			err = endRun(run, true)
		}
		if err != nil {
			t.Errorf("end the child's run %s: %v", run, err)
		}
	})
	var ids []proc.Ident
	for _, f := range []string{"seat", "server"} {
		id, err := readIdent(filepath.Join(out, f))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	stop()
	wait("root ended by the reaper", time.Minute, func() bool {
		_, err := os.Lstat(root)
		return errors.Is(err, fs.ErrNotExist)
	})
	for i, what := range []string{"seat", "pane server"} {
		if st := state(ids[i]); st != proc.Dead {
			t.Errorf("the %s, pid %d, is %v after the reaper ended its root", what, ids[i].PID, st)
		}
	}
	if grouped(ids[0].PID) {
		t.Errorf("the seat's process group %d still runs after the reaper ended its root", ids[0].PID)
	}
	if got := read(root + ".reap"); got != "" {
		t.Errorf("the reaper wrote %s", got)
	}
}

// TestReapRoot: the reaper ends a root only when its owner record names the reaper's launcher,
// it is a resolved root of a run dir directly in /tmp whose owner record names the same, and that
// launcher is gone; any other root, even another dead test's valid one, it reports and leaves.
func TestReapRoot(t *testing.T) {
	// gone starts a process, records it at each path, then ends it, so each record names a gone
	// owner, whose ident it returns. The process is killed and reaped on any return.
	gone := func(paths ...string) proc.Ident {
		c := exec.Command("sleep", "60")
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		stop := sync.OnceFunc(func() { c.Process.Kill(); c.Wait() })
		defer stop()
		id, err := probe(c.Process.Pid)
		for _, p := range paths {
			if err == nil {
				err = os.MkdirAll(filepath.Dir(p), 0o700)
			}
			if err == nil {
				err = record(p, c.Process.Pid)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	tmp, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		t.Fatal(err)
	}
	run := func(dir string) string {
		d, err := os.MkdirTemp(dir, runPrefix)
		if err == nil {
			d, err = filepath.EvalSymlinks(d)
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(d) })
		return d
	}
	// owned is a root of a run dir in dir whose records both name one gone owner, and that owner.
	owned := func(dir string) (string, proc.Ident) {
		d := run(dir)
		return filepath.Join(d, "r"), gone(filepath.Join(d, "owner"), filepath.Join(d, "r", "owner"))
	}
	ok, okID := owned(tmp)
	other, _ := owned(tmp)
	ended := run(tmp)
	if err := os.Mkdir(filepath.Join(ended, "r"), 0o700); err != nil {
		t.Fatal(err)
	}
	live := run(tmp)
	for _, p := range []string{filepath.Join(live, "owner"), filepath.Join(live, "r", "owner")} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil || record(p, os.Getpid()) != nil {
			t.Fatal("cannot record this process", err)
		}
	}
	self, err := probe(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	linked, linkedID := owned(tmp)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Dir(linked), link); err != nil {
		t.Fatal(err)
	}
	outside, outsideID := owned(t.TempDir())
	// reused is the launcher a reused pid would be: ok's owner pid, started at another time.
	reused := okID
	reused.Start, reused.Ticks = reused.Start.Add(time.Second), reused.Ticks+1
	foreign := run(tmp)
	gone(filepath.Join(foreign, "owner"))
	foreignID := gone(filepath.Join(foreign, "r", "owner"))
	for _, tc := range []struct {
		name, root  string
		launcher    proc.Ident
		ended, kept bool
		err         string
	}{
		{"a root of its launcher's pid, started at another time", ok, reused, false, true, "not the reaper's launcher"},
		{"its gone launcher's root of its run dir in /tmp", ok, okID, false, false, ""},
		{"a root its test ended", filepath.Join(ended, "r"), okID, true, false, ""},
		{"another gone test's valid root", other, okID, false, true, "not the reaper's launcher"},
		{"a root its live launcher failed to end", filepath.Join(live, "r"), self, true, true, "is left after its test's end"},
		{"a root reached through a link", filepath.Join(link, "r"), linkedID, false, true, "not a resolved path"},
		{"a root of a run dir outside /tmp", outside, outsideID, false, true, "not a resolved run dir"},
		{"a root of another owner's run dir", filepath.Join(foreign, "r"), foreignID, false, true, "not pid"},
	} {
		err := reapRoot(tc.root, tc.launcher, tc.ended)
		_, lerr := os.Lstat(filepath.Join(tc.root, "owner"))
		if kept := lerr == nil; kept != tc.kept || tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: kept %v, err %v; want kept %v, err %q", tc.name, kept, err, tc.kept, tc.err)
		}
	}
	// A reaper of this live test hears that its end ran: it reports a root left after that end at
	// once, rather than wait a minute for this test to die, and passes a root that end removed.
	for _, tc := range []struct {
		name string
		left bool
	}{{"a root left after its live test's end", true}, {"a root its live test ended", false}} {
		root := filepath.Join(run(tmp), "r")
		for _, p := range []string{filepath.Join(filepath.Dir(root), "owner"), filepath.Join(root, "owner")} {
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil || record(p, os.Getpid()) != nil {
				t.Fatal("cannot record this process", err)
			}
		}
		done, _, err := startReaper(root)
		if err != nil {
			t.Fatal(err)
		}
		if !tc.left {
			os.Remove(filepath.Join(root, "owner"))
		}
		start := time.Now()
		err = done()
		if took := time.Since(start); (err != nil) != tc.left || tc.left && !strings.Contains(err.Error(), "is left after its test's end") || took > 30*time.Second {
			t.Errorf("%s: reaper %v after %s; want left reported %v, within 30s", tc.name, err, took, tc.left)
		}
	}
	// A test that dies right after it starts its reaper, while the reaper is held back from probing
	// it as an unscheduled one would be, is still the one its reaper names: the launch waits for the
	// probe, and the reaper then ends the dead test's root and exits.
	const delay = 2 * time.Second
	dead := run(tmp)
	c := exec.Command(os.Args[0], "reap-launch", dead)
	c.Env = append(os.Environ(), "E2E_REAP_DELAY="+delay.String())
	start := time.Now()
	out, err := c.CombinedOutput()
	took := time.Since(start)
	pid, perr := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || perr != nil || took < delay {
		t.Fatalf("launch: %v, %q after %s; want a reaper pid after at least %s", err, out, took, delay)
	}
	reaperID, err := probe(pid)
	reaped := errors.Is(err, proc.ErrNoProcess)
	if err != nil && !reaped {
		t.Fatal(err)
	}
	for until := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		_, lerr := os.Lstat(filepath.Join(dead, "r"))
		if errors.Is(lerr, fs.ErrNotExist) && (reaped || state(reaperID) == proc.Dead) {
			break
		}
		if time.Now().After(until) {
			t.Fatalf("the reaper of a test that died at once left its root (%v) or still runs; its log:\n%s", lerr, read(filepath.Join(dead, "r.reap")))
		}
	}
	if got := read(filepath.Join(dead, "r.reap")); got != "" {
		t.Errorf("the reaper wrote %s", got)
	}
}
