package cli

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/minhtri2710/munsu/internal/task"
)

// TestSendStdin holds one blocking row and its nearest valid row per text refusal on stdin:
// stdin is read to the cap and one byte past it, so a longer stream is refused without being
// read whole.
func TestSendStdin(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		refusal  string
	}{
		{"empty stdin", "", "the message to fix.login/soldier-1 is empty; give a text, or pipe one with munsu send fix.login/soldier-1 -"},
		{"blank stdin", " \n", "the message to fix.login/soldier-1 is empty"},
		{"stdin text", "hello\n", ""},
		{"stdin over the cap", strings.Repeat("x", 2*task.MaxBody), "the message is over the 256 KiB cap; shorten it, or write it to a file in your tree and send its path"},
		{"stdin at the cap", strings.Repeat("x", task.MaxBody), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			r.a.in = strings.NewReader(tc.in)
			code := r.run("send", "fix.login/soldier-1", "-")
			if tc.refusal == "" && code != 0 || tc.refusal != "" && (code != 1 || !strings.Contains(r.err.String(), tc.refusal)) {
				t.Errorf("exit %d, want refusal %q, got %s", code, tc.refusal, r.err.String())
			}
		})
	}
}

// TestWatchInSeat holds one blocking row and its nearest valid row for munsu watch in a seat:
// the seat's call writes nothing, not even the watcher's probe, lock or pid file.
func TestWatchInSeat(t *testing.T) {
	const refusal = "munsu watch runs outside a seat; a lead call starts the watcher; ask the lead with munsu send lead"
	for _, tc := range []struct {
		name, seat string
		args       []string
		refusal    string
	}{
		{"watch in a seat", "soldier-1", []string{"watch"}, refusal},
		{"watch once in a seat", "soldier-1", []string{"watch", "--once"}, refusal},
		{"watch once from the lead", "", []string{"watch", "--once"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			root := filepath.Join(r.home, ".munsu")
			if tc.seat != "" {
				t.Setenv("MUNSU_TASK", "fix.login")
				t.Setenv("MUNSU_SEAT", tc.seat)
			}
			held := tc.refusal == ""
			if held {
				// A watcher that already runs keeps the lead's call from running a pass.
				os.MkdirAll(root, 0o700)
				lk, err := os.OpenFile(filepath.Join(root, "watch.lock"), os.O_CREATE|os.O_RDWR, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				defer lk.Close()
				if err := syscall.Flock(int(lk.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
					t.Fatal(err)
				}
			}
			code := r.run(tc.args...)
			if tc.refusal != "" && (code != 1 || !strings.Contains(r.err.String(), tc.refusal)) || tc.refusal == "" && code != 0 {
				t.Errorf("exit %d, want refusal %q, got %s", code, tc.refusal, r.err.String())
			}
			if ents, _ := os.ReadDir(root); !held && len(ents) != 0 {
				t.Errorf("%s wrote %v", tc.name, ents)
			}
			if _, err := os.Stat(filepath.Join(root, "watch.pid")); err == nil {
				t.Errorf("%s wrote watch.pid", tc.name)
			}
		})
	}
}

// TestSeatStartBrief holds one blocking row and its nearest valid row for a child start from a
// seat with a brief that is empty after TrimSpace: it is refused before a request is written.
func TestSeatStartBrief(t *testing.T) {
	for _, tc := range []struct {
		name, brief string
		refusal     string
	}{
		{"empty brief", "", "the brief for task child is empty; give it text with munsu start child -m TEXT"},
		{"blank brief", " \n", "the brief for task child is empty; give it text with munsu start child -m TEXT"},
		{"one character", "x", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			t.Setenv("MUNSU_TASK", "fix.login")
			t.Setenv("MUNSU_SEAT", "soldier-1")
			code := r.run("start", "child", "--layout", "solo", "-m", tc.brief)
			ents, _ := os.ReadDir(filepath.Join(r.home, ".munsu", "tasks", "fix.login", "seats", "soldier-1", "rw", "req"))
			if tc.refusal == "" && (code != 0 || len(ents) != 1) || tc.refusal != "" && (code != 1 || !strings.Contains(r.err.String(), tc.refusal) || len(ents) != 0) {
				t.Errorf("exit %d, %d requests, want refusal %q, got %s", code, len(ents), tc.refusal, r.err.String())
			}
		})
	}
}
