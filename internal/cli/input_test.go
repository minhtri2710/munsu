package cli

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/watch"
)

type capStream struct {
	t *testing.T
	n int
}

func (c *capStream) Read(p []byte) (int, error) {
	if c.n > taskdir.MaxBody {
		c.t.Error("send read stdin past the cap and one byte")
		return 0, io.EOF
	}
	for i := range p {
		p[i] = 'x'
	}
	c.n += len(p)
	return len(p), nil
}

func TestSendStdin(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      func(t *testing.T) io.Reader
		refusal string
	}{
		{"stdin over the cap", func(t *testing.T) io.Reader { return &capStream{t: t} }, "the message is over the 256 KiB cap; shorten it, or write it to a file in your tree and send its path"},
		{"stdin at the cap", func(*testing.T) io.Reader { return strings.NewReader(strings.Repeat("x", taskdir.MaxBody)) }, ""},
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

func TestWatchInSeat(t *testing.T) {
	const refusal = "munsu watch runs outside a seat; the home's watcher service runs it; ask the lead"
	for _, tc := range []struct {
		name, seat, refusal string
	}{
		{"watch once in a seat", "soldier-1", refusal},
		{"watch once from the lead", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			root := filepath.Join(r.home, ".munsu")
			if tc.seat != "" {
				t.Setenv("MUNSU_TASK", "fix.login")
				t.Setenv("MUNSU_SEAT", tc.seat)
			} else {
				// A watcher that already runs keeps the lead's call from running a pass.
				holdWatchLock(t, root)
			}
			code := r.run("watch", "--once")
			if tc.refusal != "" && (code != 1 || !strings.Contains(r.err.String(), tc.refusal)) || tc.refusal == "" && code != 0 {
				t.Errorf("exit %d, want refusal %q, got %s", code, tc.refusal, r.err.String())
			}
			if ents, _ := os.ReadDir(root); tc.seat != "" && len(ents) != 0 {
				t.Errorf("%s wrote %v", tc.name, ents)
			}
		})
	}
}

func TestWatchHeld(t *testing.T) {
	for _, tc := range []struct{ name, pid string }{
		{"no watch.pid", ""},
		{"watch.pid names the holder", "4242\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			root := filepath.Join(r.home, ".munsu")
			holdWatchLock(t, root)
			if tc.pid != "" {
				write(t, filepath.Join(root, "watch.pid"), []byte(tc.pid))
			}
			if code := r.run("watch", "--once"); code != 0 {
				t.Fatalf("exit %d: %s", code, r.err.String())
			}
			want := map[string]any{"ran": false, "note": "another watcher holds " + filepath.Join(root, "watch.lock") + ", so no pass ran"}
			if tc.pid != "" {
				want["pid"], want["note"] = 4242.0, "watcher pid 4242 holds "+filepath.Join(root, "watch.lock")+", so no pass ran"
			}
			var got map[string]any
			if err := json.Unmarshal(r.out.Bytes(), &got); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("out %q (%v), want %v", r.out.String(), err, want)
			}
			if b, _ := os.ReadFile(filepath.Join(root, "watch.pid")); string(b) != tc.pid {
				t.Errorf("left watch.pid %q, want %q", b, tc.pid)
			}
		})
	}
}

func TestWatchEnd(t *testing.T) {
	for _, tc := range []struct {
		end       watch.End
		want, not string
	}{
		{watch.Ran, "watcher ran one pass", "signal"},
		{watch.Stopped, "the watcher stopped on a signal", "one pass"},
	} {
		if got := watchEnd(tc.end); !strings.Contains(got, tc.want) || strings.Contains(got, tc.not) {
			t.Errorf("end %v: %q, want %q", tc.end, got, tc.want)
		}
	}
}

func holdWatchLock(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	lk, err := os.OpenFile(filepath.Join(root, "watch.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lk.Close() })
	if err := syscall.Flock(int(lk.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
}
