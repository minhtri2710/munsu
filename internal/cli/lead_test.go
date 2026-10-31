package cli

import (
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
	"github.com/minhtri2710/munsu/internal/task"
)

// TestLeadBell: the bell exits 2 with only the doorbell on stderr, once per lead message, and
// its claim is no ack; in a seat it is silent. A waiter returns on a new message, at once while
// another waiter of the same lead holds the lock, and once the lead is gone, before or during it,
// then removing its lock file. It first removes every lock file of a gone lead that no one holds.
// A store it cannot read only makes it try again; one it cannot read after a claim still rings.
func TestLeadBell(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	seats := filepath.Join(r.home, ".munsu", "tasks", "fix.login", "seats")
	zz := filepath.Join(r.home, ".munsu", "tasks", "zz")
	l, err := os.ReadFile(filepath.Join(seats, "..", "layout.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(zz, "layout.yaml"), l)
	write(t, filepath.Join(zz, "task.yaml"), task.Task{ID: "zz", UUID: "u2", Project: "app", Host: "tmux", BaseBranch: "main", Lead: "lead:%2"})
	if err := os.MkdirAll(filepath.Join(zz, "seats", "lead", "inbox"), 0o700); err != nil {
		t.Fatal(err)
	}
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	me, err := pane.Probe(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	waits := filepath.Join(r.home, ".munsu", "lead", "wait")
	lock := func(pid int, start int64) string { return fmt.Sprintf("%d-%d", pid, start) }
	mine, gone, wrongStart, held := lock(me.PID, me.Start.Unix()), lock(dead.Process.Pid, me.Start.Unix()),
		lock(me.PID, me.Start.Unix()-1), lock(dead.Process.Pid, me.Start.Unix()-1)
	for _, s := range []struct {
		name, seat, pid string
		args            []string
		mail            []string
		code            int
		stderr          string
		plant, hold     []string
		waits           []string
		unreadable      string
	}{
		{"in a seat, mail waiting", "soldier-1", "", []string{"lead", "bell"}, []string{"soldier-1/inbox/s1"}, 0, "", nil, nil, nil, ""},
		{"mail waiting", "", "", []string{"lead", "bell"}, nil, 2, pane.Doorbell + "\n", nil, nil, nil, ""},
		{"the same mail again", "", "", []string{"lead", "bell"}, nil, 0, "", nil, nil, nil, ""},
		{"a message another reader acked", "", "", []string{"lead", "bell"}, []string{"lead/inbox/m2", "lead/ack/m2"}, 0, "", nil, nil, nil, ""},
		{"a new message", "", "", []string{"lead", "bell"}, []string{"lead/inbox/m3"}, 2, pane.Doorbell + "\n", nil, nil, nil, ""},
		{"a new message, then a box it cannot read", "", "", []string{"lead", "bell"}, []string{"lead/inbox/m6"}, 2, pane.Doorbell + "\n", nil, nil, nil, "tasks/zz/seats/lead/inbox"},
		{"wait while the lead exits", "", "exiting", []string{"lead", "bell", "--wait"}, nil, 0, "", nil, nil, []string{}, ""},
		{"wait on an unreadable inbox while the lead exits", "", "exiting", []string{"lead", "bell", "--wait"}, []string{"lead/inbox/m5"}, 0, "", nil, nil, nil, "tasks/fix.login/seats/lead/inbox"},
		{"wait on an unreadable lock dir while the lead exits", "", "exiting", []string{"lead", "bell", "--wait"}, nil, 0, "", nil, nil, nil, "lead"},
		{"wait with no lead", "", "", []string{"lead", "bell", "--wait"}, []string{"lead/inbox/m4"}, 1, "MUNSU_LEAD_PID", nil, nil, nil, ""},
		{"wait under a gone lead", "", strconv.Itoa(dead.Process.Pid), []string{"lead", "bell", "--wait"}, nil, 0, "", nil, nil, nil, ""},
		{"wait beside the lead's waiter, among gone leads' locks", "", strconv.Itoa(os.Getpid()), []string{"lead", "bell", "--wait"}, nil, 0, "",
			[]string{gone, wrongStart, held}, []string{mine, held}, []string{held, mine}, ""},
		{"wait", "", strconv.Itoa(os.Getpid()), []string{"lead", "bell", "--wait"}, nil, 2, pane.Doorbell + "\n", nil, nil, []string{mine}, ""},
	} {
		for _, m := range s.mail {
			write(t, filepath.Join(seats, m), []byte("from: fix.login/soldier-1\n\nmore\n"))
		}
		for _, n := range s.plant {
			write(t, filepath.Join(waits, n), nil)
		}
		var locks []*os.File
		for _, n := range s.hold {
			os.MkdirAll(waits, 0o700)
			f, err := os.OpenFile(filepath.Join(waits, n), os.O_CREATE|os.O_RDWR, 0o600)
			if err == nil {
				locks = append(locks, f)
				err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("MUNSU_TASK", "")
		t.Setenv("MUNSU_SEAT", s.seat)
		if s.seat != "" {
			t.Setenv("MUNSU_TASK", "fix.login")
		}
		pid := s.pid
		if pid == "exiting" {
			c := exec.Command("sleep", "1")
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			go c.Wait()
			pid = strconv.Itoa(c.Process.Pid)
		}
		t.Setenv("MUNSU_LEAD_PID", pid)
		if s.unreadable != "" {
			dir := filepath.Join(r.home, ".munsu", s.unreadable)
			if err := os.Chmod(dir, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(dir, 0o700) })
		}
		done := make(chan int, 1)
		go func() { done <- r.run(s.args...) }()
		var code int
		select {
		case code = <-done:
		case <-time.After(20 * time.Second):
			t.Fatalf("%s: still running after 20s", s.name)
		}
		if s.unreadable != "" {
			os.Chmod(filepath.Join(r.home, ".munsu", s.unreadable), 0o700)
		}
		got := r.err.String()
		if code != s.code || s.code != 1 && got != s.stderr || s.code == 1 && !strings.Contains(got, s.stderr) || r.out.Len() != 0 {
			t.Fatalf("%s: exit %d, stdout %q, stderr %q; want exit %d, stderr %q", s.name, code, r.out.String(), got, s.code, s.stderr)
		}
		for _, f := range locks {
			f.Close()
		}
		if s.waits != nil {
			var got []string
			ents, _ := os.ReadDir(waits)
			for _, d := range ents {
				got = append(got, d.Name())
			}
			if slices.Sort(s.waits); !slices.Equal(got, s.waits) {
				t.Fatalf("%s: lock files %v, want %v", s.name, got, s.waits)
			}
		}
	}
	if ents, _ := os.ReadDir(filepath.Join(seats, "lead", "ack")); len(ents) != 1 {
		t.Fatalf("the bell acked %d messages", len(ents)-1)
	}
	if code := r.run("inbox", "--json"); code != 0 || !strings.Contains(r.out.String(), `"acked": false`) {
		t.Fatalf("inbox after the bell: exit %d %s", code, r.out.String())
	}
}
