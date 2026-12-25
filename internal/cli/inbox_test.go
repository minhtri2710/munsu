package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

func TestInboxWait(t *testing.T) {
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
		{"one already waits, no watcher", false, false, []string{"--wait", "--timeout", "5s"}, 0, "", ""},
		{"a seat's wait, no watcher", true, false, []string{"--wait", "--timeout", "0"}, exitTimeout, "no message arrived within 0s; run munsu inbox --wait", "fix.login"},
		{"one lands", true, true, []string{"--wait", "--timeout", "5s"}, 0, "", ""},
		{"nothing arrives", true, false, []string{"--wait", "--timeout", "60ms"}, exitTimeout, "no message arrived within 60ms; run munsu inbox --wait", ""},
		{"timeout 0 with one unacked", false, false, []string{"--wait", "--timeout", "0"}, 0, "", ""},
		{"timeout 0 with none", true, false, []string{"--wait", "--timeout", "0"}, exitTimeout, "no message arrived within 0s; run munsu inbox --wait", ""},
		{"timeout without wait", false, false, []string{"--timeout", "5m"}, 1, "--timeout only applies with --wait; run munsu inbox --wait --timeout 5m", ""},
		{"negative timeout", false, false, []string{"--wait", "--timeout", "-1s"}, 1, "--timeout -1s is negative; run munsu inbox --wait --timeout 10m", ""},
		{"timeout without wait, negative", false, false, []string{"--timeout", "-1s"}, 1, "--timeout only applies with --wait; run munsu inbox --wait --timeout 10m", ""},
		{"timeout 0 with none for one task", true, false, []string{"fix.login", "--wait", "--timeout", "0"}, exitTimeout, "no message arrived within 0s; run munsu inbox fix.login --wait", ""},
		{"timeout without wait for one task", false, false, []string{"fix.login", "--timeout", "0"}, 1, "--timeout only applies with --wait; run munsu inbox fix.login --wait --timeout 0s", ""},
		{"timeout 0 with none, all", true, false, []string{"fix.login", "--all", "--wait", "--timeout", "0"}, exitTimeout, "no message arrived within 0s; run munsu inbox fix.login --all --wait", ""},
		{"timeout without wait, all", false, false, []string{"--all", "--timeout", "5m"}, 1, "--timeout only applies with --wait; run munsu inbox --all --wait --timeout 5m", ""},
		{"timeout without wait for no such task", false, false, []string{"nosuch", "--timeout", "1m"}, 1, "--timeout only applies with --wait; no task nosuch; list the tasks with munsu ls", ""},
		{"timeout without wait in a seat, an id with control bytes", false, false, []string{"n\x1b]0;x\x07", "--timeout", "1m"}, 1, "--timeout only applies with --wait; run munsu inbox --wait --timeout 1m", "fix.login"},
		{"timeout 0 with none in a seat, an id", true, false, []string{"nosuch", "--all", "--wait", "--timeout", "0"}, exitTimeout, "no message arrived within 0s; run munsu inbox --all --wait", "fix.login"},
		{"a seat of a gone task, timeout without wait", false, false, []string{"--timeout", "1m"}, 1, "--timeout only applies with --wait; no task gone; list the tasks with munsu ls", "gone"},
		{"timeout without wait, an ack with a wait", false, false, []string{"--ack", "x", "--wait"}, 1, "--ack takes no --wait", ""},
		{"a uuid with a wait", false, false, []string{"fix.login", "--uuid", "u1", "--wait"}, 1, "--uuid takes no --wait", ""},
		{"an empty uuid", false, false, []string{"fix.login", "--uuid", ""}, 1, "--uuid is empty", ""},
		{"a uuid", false, false, []string{"fix.login", "--uuid", "u1"}, 0, "", ""},
		{"a peek in a seat, then an ack", false, false, []string{"--peek", "--wait", "--timeout", "5s"}, 0, "", "fix.login"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			down := strings.HasSuffix(tc.name, ", no watcher")
			if down {
				noWatcher(t, r)
			}
			lead := taskdir.Dir(r.h.Tasks("fix.login")).Seat("lead")
			if tc.seat != "" {
				write(t, filepath.Join(taskdir.Dir(r.h.Tasks("fix.login")).Seat("soldier-1").Inbox(), "m1"), taskdir.Message("fix.login/lead", "fix.login/soldier-1", false, []byte("hi\n")))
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
					os.WriteFile(filepath.Join(lead.Inbox(), "m2"), taskdir.Message("fix.login/soldier-1", "fix.login/lead", false, []byte("later\n")), 0o600)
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
				if strings.HasPrefix(tc.name, "timeout without wait") || tc.name == "negative timeout" {
					var msgs []task.Message
					if code := r.run("inbox", "--json"); code != 0 || json.Unmarshal(r.out.Bytes(), &msgs) != nil || len(msgs) != 1 || msgs[0].Acked {
						t.Fatalf("refused inbox acked: exit %d %s", code, r.out.String())
					}
				}
				return
			}
			if warned := strings.Contains(r.err.String(), "watcher is stopped") && strings.Contains(r.err.String(), "munsu service install"); warned != down {
				t.Errorf("stderr %q", r.err.String())
			}
			var msgs []task.Message
			if err := json.Unmarshal(r.out.Bytes(), &msgs); err != nil || len(msgs) != 1 || msgs[0].Acked {
				t.Fatalf("messages %s: %v", r.out.String(), err)
			}
			ack := lead.Ack()
			if tc.seat != "" {
				ack = taskdir.Dir(r.h.Tasks("fix.login")).Seat("soldier-1").Ack()
			}
			// A peek acks nothing until --ack names its id.
			if _, err := os.Lstat(filepath.Join(ack, filepath.Base(msgs[0].Path))); (err != nil) != (msgs[0].ID != "") {
				t.Fatalf("acked %v after a read with id %q", err == nil, msgs[0].ID)
			}
			if msgs[0].ID != "" {
				if code := r.run("inbox", "--json", "--ack", msgs[0].ID); code != 0 || !strings.Contains(r.out.String(), msgs[0].ID) {
					t.Fatalf("ack exit %d: %s%s", code, r.out.String(), r.err.String())
				}
				if _, err := os.Lstat(filepath.Join(ack, filepath.Base(msgs[0].Path))); err != nil {
					t.Fatalf("not acked: %v", err)
				}
			}
		})
	}
}

func TestInboxWaitNoTask(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		err  string
	}{
		{"lead wait with no live task", []string{"--wait", "--timeout", "0"}, "stopped waiting: no live task or formula run to wait on"},
		{"lead timeout without wait, no live task", []string{"--timeout", "1m"}, "--timeout only applies with --wait"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			os.RemoveAll(r.h.Tasks("fix.login"))
			code := r.run(append([]string{"inbox", "--json"}, tc.args...)...)
			var e map[string]string
			if code != 1 || json.Unmarshal(r.err.Bytes(), &e) != nil || e["error"] != tc.err {
				t.Fatalf("exit %d, error %q, want %q", code, r.err.String(), tc.err)
			}
		})
	}
}

// TestInboxSkipsBad: inbox --all reads the tasks that load and names the record it skips.
func TestInboxSkipsBad(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	write(t, r.h.Tasks("crash", "task.yaml"), []byte{})
	if code := r.run("inbox", "--json", "--all"); code != 0 || !strings.Contains(r.err.String(), "munsu skips "+r.h.Tasks("crash")) || !strings.Contains(r.out.String(), `"task": "fix.login"`) {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, r.out.String(), r.err.String())
	}
}
