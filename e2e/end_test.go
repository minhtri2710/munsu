package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestEndProvesOwnership: end removes a root, killing the server it recorded, only when its
// owner record proves the root is the run's to end. A record that is unreadable, in another
// format or missing a field proves nothing, so the root and its server stay.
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
		root := t.TempDir()
		srv, srvExited := sleep()
		if err := record(filepath.Join(root, "server"), srv.Process.Pid); err != nil {
			t.Fatal(err)
		}
		if tc.owner != "" {
			if err := os.WriteFile(filepath.Join(root, "owner"), []byte(tc.owner), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		end(root)
		_, err := os.Lstat(root)
		wait := 200 * time.Millisecond
		if !tc.kept {
			wait = 5 * time.Second
		}
		killed := false
		select {
		case <-srvExited:
			killed = true
		case <-time.After(wait):
		}
		if kept := err == nil; kept != tc.kept || killed == tc.kept {
			t.Errorf("%s: root kept %v, server killed %v; want kept %v", tc.name, kept, killed, tc.kept)
		}
	}
}
