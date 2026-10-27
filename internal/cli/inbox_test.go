package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/task"
)

// TestInboxWait: --wait prints and acks like inbox, returns when a message lands, and a
// timeout exits with its own code and the JSON error object. --timeout without --wait is
// refused before anything is read or acked.
func TestInboxWait(t *testing.T) {
	inboxPoll = 5 * time.Millisecond
	t.Cleanup(func() { inboxPoll = time.Second })
	for _, tc := range []struct {
		name  string
		drain bool
		land  bool
		args  []string
		code  int
		err   string
		seat  string
	}{
		{"one already waits", false, false, []string{"--wait", "--timeout", "5s"}, 0, "", ""},
		{"one lands", true, true, []string{"--wait", "--timeout", "5s"}, 0, "", ""},
		{"nothing arrives", true, false, []string{"--wait", "--timeout", "60ms"}, exitTimeout, "no message arrived within 60ms; run munsu inbox --wait again", ""},
		{"timeout 0 with one unacked", false, false, []string{"--wait", "--timeout", "0"}, 0, "", ""},
		{"timeout 0 with none", true, false, []string{"--wait", "--timeout", "0"}, exitTimeout, "no message arrived within 0s; run munsu inbox --wait again", ""},
		{"timeout without wait", false, false, []string{"--timeout", "5m"}, 1, "--timeout only applies with --wait; run munsu inbox --wait --timeout 5m", ""},
		{"timeout 0 with none for one task", true, false, []string{"fix.login", "--wait", "--timeout", "0"}, exitTimeout, "no message arrived within 0s; run munsu inbox fix.login --wait again", ""},
		{"timeout without wait for one task", false, false, []string{"fix.login", "--timeout", "0"}, 1, "--timeout only applies with --wait; run munsu inbox fix.login --wait --timeout 0s", ""},
		{"timeout 0 with none, all", true, false, []string{"fix.login", "--all", "--wait", "--timeout", "0"}, exitTimeout, "no message arrived within 0s; run munsu inbox fix.login --all --wait again", ""},
		{"timeout without wait, all", false, false, []string{"--all", "--timeout", "5m"}, 1, "--timeout only applies with --wait; run munsu inbox --all --wait --timeout 5m", ""},
		{"timeout without wait for no such task", false, false, []string{"nosuch", "--timeout", "1m"}, 1, "--timeout only applies with --wait; no task nosuch; start it with munsu start nosuch -m TEXT", ""},
		{"timeout without wait in a seat, an id with control bytes", false, false, []string{"n\x1b]0;x\x07", "--timeout", "1m"}, 1, "--timeout only applies with --wait; run munsu inbox --wait --timeout 1m", "fix.login"},
		{"timeout 0 with none in a seat, an id", true, false, []string{"nosuch", "--all", "--wait", "--timeout", "0"}, exitTimeout, "no message arrived within 0s; run munsu inbox --all --wait again", "fix.login"},
		{"a seat of a gone task, timeout without wait", false, false, []string{"--timeout", "1m"}, 1, "--timeout only applies with --wait; no task gone; start it with munsu start gone -m TEXT", "gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			lead := filepath.Join(r.home, ".munsu", "tasks", "fix.login", "seats", "lead")
			if tc.seat != "" {
				write(t, filepath.Join(r.home, ".munsu", "tasks", "fix.login", "seats", "soldier-1", "inbox", "m1"), []byte("from: fix.login/lead\n\nhi\n"))
				t.Setenv("MUNSU_TASK", tc.seat)
				t.Setenv("MUNSU_SEAT", "soldier-1")
			}
			if tc.drain {
				if code := r.run("inbox"); code != 0 {
					t.Fatalf("drain exit %d: %s", code, r.err.String())
				}
			}
			if tc.land {
				time.AfterFunc(30*time.Millisecond, func() {
					os.WriteFile(filepath.Join(lead, "inbox", "m2"), []byte("from: fix.login/soldier-1\n\nlater\n"), 0o600)
				})
			}
			if code := r.run(append([]string{"inbox", "--json"}, tc.args...)...); code != tc.code {
				t.Fatalf("exit %d, want %d: %s%s", code, tc.code, r.out.String(), r.err.String())
			}
			if tc.code != 0 {
				var e map[string]string
				if err := json.Unmarshal(r.err.Bytes(), &e); err != nil || !strings.Contains(e["error"], tc.err) || r.out.Len() != 0 {
					t.Fatalf("stdout %q stderr %q", r.out.String(), r.err.String())
				}
				if strings.HasPrefix(tc.name, "timeout without wait") {
					var msgs []task.Message
					if code := r.run("inbox", "--json"); code != 0 || json.Unmarshal(r.out.Bytes(), &msgs) != nil || len(msgs) != 1 || msgs[0].Acked {
						t.Fatalf("refused inbox acked: exit %d %s", code, r.out.String())
					}
				}
				return
			}
			var msgs []task.Message
			if err := json.Unmarshal(r.out.Bytes(), &msgs); err != nil || len(msgs) != 1 || msgs[0].Acked {
				t.Fatalf("messages %s: %v", r.out.String(), err)
			}
			if _, err := os.Lstat(filepath.Join(lead, "ack", filepath.Base(msgs[0].Path))); err != nil {
				t.Fatalf("not acked: %v", err)
			}
		})
	}
}

// TestInboxWaitEnsure: a lead's inbox --wait starts the watcher once, after it found a live box
// and before it reads or acks; a seat's wait, plain inbox and a wait with no live task start
// none, and a failed start ends the wait with nothing acked. With no live task, --timeout
// without --wait names no --wait step, since that wait refuses.
func TestInboxWaitEnsure(t *testing.T) {
	inboxPoll = 5 * time.Millisecond
	t.Cleanup(func() { inboxPoll = time.Second })
	for _, tc := range []struct {
		name        string
		args        []string
		seat, fail  bool
		noTask      bool
		code        int
		ensured     int
		stillUnread bool
		err         string
	}{
		{name: "lead wait", args: []string{"--wait", "--timeout", "0"}, ensured: 1},
		{name: "lead wait of one task", args: []string{"fix.login", "--wait", "--timeout", "0"}, ensured: 1},
		{name: "lead wait, ensure fails", args: []string{"--wait", "--timeout", "0"}, fail: true, code: 1, ensured: 1, stillUnread: true},
		{name: "seat wait", args: []string{"--wait", "--timeout", "0"}, seat: true},
		{name: "plain inbox", args: nil},
		{name: "lead wait with no live task", args: []string{"--wait", "--timeout", "0"}, noTask: true, code: 1, err: "stopped waiting: no live task to wait on"},
		{name: "lead timeout without wait, no live task", args: []string{"--timeout", "1m"}, noTask: true, code: 1, err: "--timeout only applies with --wait; no live task to wait on"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			if tc.noTask {
				os.RemoveAll(filepath.Join(r.home, ".munsu", "tasks", "fix.login"))
			}
			if tc.fail {
				r.a.ensure = func(task.Env) error { r.ensured++; return errors.New("watcher did not start") }
			}
			if tc.seat {
				write(t, filepath.Join(r.home, ".munsu", "tasks", "fix.login", "seats", "soldier-1", "inbox", "m1"), []byte("from: fix.login/lead\n\nhi\n"))
				t.Setenv("MUNSU_TASK", "fix.login")
				t.Setenv("MUNSU_SEAT", "soldier-1")
			}
			code := r.run(append([]string{"inbox", "--json"}, tc.args...)...)
			if code != tc.code || r.ensured != tc.ensured {
				t.Fatalf("exit %d, ensured %d; want %d and %d: %s%s", code, r.ensured, tc.code, tc.ensured, r.out.String(), r.err.String())
			}
			var e map[string]string
			if tc.err != "" && (json.Unmarshal(r.err.Bytes(), &e) != nil || e["error"] != tc.err) {
				t.Fatalf("error %q, want %q", r.err.String(), tc.err)
			}
			if tc.stillUnread {
				if _, err := os.Lstat(filepath.Join(r.home, ".munsu", "tasks", "fix.login", "seats", "lead", "ack", "m1")); err == nil || r.out.Len() != 0 {
					t.Fatalf("an ensure error left m1 acked (%v) or printed %q", err, r.out.String())
				}
			}
		})
	}
}
