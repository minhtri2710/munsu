package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
	"go.yaml.in/yaml/v3"
)

// TestHostVerdict: a host that cannot run is UNVERIFIED, never a pass, and fails where it
// is claimed.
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

// TestEndProvesOwnership: end removes a root, killing the server, watcher and seat it
// recorded and ending its tmux lead session, only when its owner record proves the root is the run's to end. A record that
// is unreadable, in another format or missing a field proves nothing, so all of it stays.
func TestEndProvesOwnership(t *testing.T) {
	sleep := func() (*exec.Cmd, chan error) {
		c := exec.Command("sleep", "60")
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
	// munsuIdent writes pid the way munsu records it: a seat's ident names the harness, and
	// watch.beat holds the full command line under ident.
	munsuIdent := func(path string, pid int, beat bool) {
		id, err := pane.Probe(pid)
		var v any = pane.Ident{PID: id.PID, Start: id.Start, Program: "sleep"}
		if beat {
			v = map[string]any{"ident": id, "version": "e2e"}
		}
		data, merr := yaml.Marshal(v)
		for _, err := range []error{err, merr, os.MkdirAll(filepath.Dir(path), 0o700)} {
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
	gone, exited := sleep()
	goneRec := rec(gone.Process.Pid)
	gone.Process.Kill()
	<-exited
	alive, _ := sleep()

	for _, tc := range []struct {
		name, owner string
		kept        bool
	}{
		{"no owner record", "", true},
		{"an unreadable owner record", "\x00{not yaml", true},
		{"an owner record with an empty ident", "format: " + identFormat + "\n", true},
		{"an owner record without the format", strings.SplitN(goneRec, "\n", 2)[1], true},
		{"an owner record with an unknown field", goneRec + "host: elsewhere\n", true},
		{"an owner record in another format", fmt.Sprintf(`{"PID":%d,"Start":"2026-10-20T12:00:00+07:00","Program":"sleep 60"}`, gone.Process.Pid), true},
		{"an owner that still runs", rec(alive.Process.Pid), true},
		{"an owner pid running another program", strings.Replace(rec(alive.Process.Pid), "sleep 60", "other", 1), true},
		{"an owner that is gone", goneRec, false},
		{"this process as owner", rec(os.Getpid()), false},
	} {
		// Short, since a tmux socket path is capped near 104 bytes.
		root, err := os.MkdirTemp("", "end")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(root) })
		var tmuxSrvs []pane.Ident
		if tmuxErr == nil {
			tmuxSrvs = []pane.Ident{tmuxSession(t, tmuxBin, root, filepath.Join("tmux", "lead"), leadSession(root)),
				tmuxSession(t, tmuxBin, root, filepath.Join("tmux", fmt.Sprintf("tmux-%d", os.Getuid()), "munsu"), "munsu")}
		}
		srv, srvExited := sleep()
		watcher, watcherExited := sleep()
		seat, seatExited := sleep()
		if err := record(filepath.Join(root, "server"), srv.Process.Pid); err != nil {
			t.Fatal(err)
		}
		munsuIdent(filepath.Join(root, "h", ".munsu", "watch.beat"), watcher.Process.Pid, true)
		munsuIdent(filepath.Join(root, "h", ".munsu", "tasks", "t1", "seats", "soldier-1", "ident"), seat.Process.Pid, false)
		if tc.owner != "" {
			if err := os.WriteFile(filepath.Join(root, "owner"), []byte(tc.owner), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		end(root)
		_, err = os.Lstat(root)
		wait := 200 * time.Millisecond
		if !tc.kept {
			wait = 5 * time.Second
		}
		for _, id := range tmuxSrvs {
			for end := time.Now().Add(wait); state(id) == pane.Alive && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			}
			if live := state(id) == pane.Alive; live != tc.kept {
				t.Errorf("%s: tmux server %d live %v; want %v", tc.name, id.PID, live, tc.kept)
			}
		}
		for _, p := range []struct {
			what   string
			exited chan error
		}{{"server", srvExited}, {"watcher", watcherExited}, {"seat", seatExited}} {
			killed := false
			select {
			case <-p.exited:
				killed = true
			case <-time.After(wait):
			}
			if kept := err == nil; kept != tc.kept || killed == tc.kept {
				t.Errorf("%s: root kept %v, %s killed %v; want kept %v", tc.name, kept, p.what, killed, tc.kept)
			}
		}
	}
}

// tmuxSession starts session name on the tmux socket at rel under root, with root/bin/tmux
// linked to tmuxBin as a rig has it, and returns the server's identity.
func tmuxSession(t *testing.T, tmuxBin, root, rel, name string) pane.Ident {
	t.Helper()
	sock := filepath.Join(root, rel)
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
	var id pane.Ident
	if err == nil {
		var n int
		if n, err = strconv.Atoi(strings.TrimSpace(string(out))); err == nil {
			id, err = pane.Probe(n)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestEndKeepsUnendedTmux: a root whose tmux session end cannot end stays, with its server.
func TestEndKeepsUnendedTmux(t *testing.T) {
	present(t, "tmux")
	tmuxBin, _ := exec.LookPath("tmux")
	root, err := os.MkdirTemp("", "end")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	srv := tmuxSession(t, tmuxBin, root, filepath.Join("tmux", "lead"), leadSession(root))
	if err := record(filepath.Join(root, "owner"), os.Getpid()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "bin", "tmux")); err != nil {
		t.Fatal(err)
	}
	err = end(root)
	if _, lerr := os.Lstat(root); err == nil || lerr != nil || state(srv) != pane.Alive {
		t.Fatalf("end: %v; root kept %v, tmux server live %v", err, lerr == nil, state(srv) == pane.Alive)
	}
}
