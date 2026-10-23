package cli

import (
	"encoding/json"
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
	}{
		{"one already waits", false, false, []string{"--wait", "--timeout", "5s"}, 0, ""},
		{"one lands", true, true, []string{"--wait", "--timeout", "5s"}, 0, ""},
		{"nothing arrives", true, false, []string{"--wait", "--timeout", "60ms"}, exitTimeout, "no message arrived within 60ms; run munsu inbox --wait again"},
		{"timeout 0 with one unacked", false, false, []string{"--wait", "--timeout", "0"}, 0, ""},
		{"timeout 0 with none", true, false, []string{"--wait", "--timeout", "0"}, exitTimeout, "no message arrived within 0s; run munsu inbox --wait again"},
		{"timeout without wait", false, false, []string{"--timeout", "5m"}, 1, "--timeout only applies with --wait; run munsu inbox --wait --timeout 5m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			lead := filepath.Join(r.home, ".munsu", "tasks", "fix.login", "seats", "lead")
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
				if tc.name == "timeout without wait" {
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
