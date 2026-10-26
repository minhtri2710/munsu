package cli

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/minhtri2710/munsu/internal/task"
)

// capStream is an endless stream of text that fails the test once it is read past the send cap
// and one byte.
type capStream struct {
	t *testing.T
	n int
}

func (c *capStream) Read(p []byte) (int, error) {
	if c.n > task.MaxBody {
		c.t.Error("send read stdin past the cap and one byte")
		return 0, io.EOF
	}
	for i := range p {
		p[i] = 'x'
	}
	c.n += len(p)
	return len(p), nil
}

// TestSendStdin holds one blocking row and its nearest valid row for the cap on stdin: an
// endless stream is refused after the cap and one byte, never read whole.
func TestSendStdin(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      func(t *testing.T) io.Reader
		refusal string
	}{
		{"stdin over the cap", func(t *testing.T) io.Reader { return &capStream{t: t} }, "the message is over the 256 KiB cap; shorten it, or write it to a file in your tree and send its path"},
		{"stdin at the cap", func(*testing.T) io.Reader { return strings.NewReader(strings.Repeat("x", task.MaxBody)) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			r.a.in = tc.in(t)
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
			if note := `"note": "another watcher holds ` + filepath.Join(root, "watch.lock") + `, so no pass ran"`; held && !strings.Contains(r.out.String(), note) {
				t.Errorf("out %q, want %s", r.out.String(), note)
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
