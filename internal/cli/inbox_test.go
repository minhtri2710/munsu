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
// timeout exits with its own code and the JSON error object.
func TestInboxWait(t *testing.T) {
	inboxPoll = 5 * time.Millisecond
	t.Cleanup(func() { inboxPoll = time.Second })
	for _, tc := range []struct {
		name    string
		land    bool
		timeout string
		code    int
	}{
		{"one already waits", false, "5s", 0},
		{"one lands", true, "5s", 0},
		{"nothing arrives", false, "60ms", exitTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			lead := filepath.Join(r.home, ".munsu", "tasks", "fix.login", "seats", "lead")
			if tc.name != "one already waits" {
				if code := r.run("inbox"); code != 0 {
					t.Fatalf("drain exit %d: %s", code, r.err.String())
				}
			}
			if tc.land {
				time.AfterFunc(30*time.Millisecond, func() {
					os.WriteFile(filepath.Join(lead, "inbox", "m2"), []byte("from: fix.login/soldier-1\n\nlater\n"), 0o600)
				})
			}
			if code := r.run("inbox", "--wait", "--timeout", tc.timeout, "--json"); code != tc.code {
				t.Fatalf("exit %d, want %d: %s%s", code, tc.code, r.out.String(), r.err.String())
			}
			if tc.code != 0 {
				var e map[string]string
				if err := json.Unmarshal(r.err.Bytes(), &e); err != nil || !strings.Contains(e["error"], "no message arrived within 60ms; run munsu inbox --wait again") || r.out.Len() != 0 {
					t.Fatalf("stdout %q stderr %q", r.out.String(), r.err.String())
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
