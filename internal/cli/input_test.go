package cli

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/watch"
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
	const refusal = "munsu watch runs outside a seat; a lead call starts the watcher; ask the lead with munsu send lead TEXT"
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

// TestWatchHeld: a lead's watch, with or without --once, beside a watcher that holds
// watch.lock runs no pass, says so, names the holder's pid when watch.pid has one, and leaves
// watch.pid as it was. A detached duplicate, whose output is watch.log, says so in a log line
// stamped in UTC, whatever the local zone.
func TestWatchHeld(t *testing.T) {
	for _, tc := range []struct {
		name, pid string
		args      []string
		toLog     bool
	}{
		{"no watch.pid", "", []string{"watch", "--once"}, false},
		{"watch.pid names the holder", "4242\n", []string{"watch", "--once"}, false},
		{"watch without --once names the holder", "4242\n", []string{"watch"}, false},
		{"a detached duplicate logs a stamped line", "4242\n", []string{"watch"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			root := filepath.Join(r.home, ".munsu")
			holdWatchLock(t, root)
			if tc.pid != "" {
				write(t, filepath.Join(root, "watch.pid"), []byte(tc.pid))
			}
			logPath := filepath.Join(root, "watch.log")
			if tc.toLog {
				f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				local := time.Local
				time.Local = time.FixedZone("UTC+5", 5*3600)
				t.Cleanup(func() { f.Close(); time.Local = local })
				r.a.out = f
			}
			if code := r.run(tc.args...); code != 0 {
				t.Fatalf("exit %d: %s", code, r.err.String())
			}
			want := map[string]any{"ran": false, "note": "another watcher holds " + filepath.Join(root, "watch.lock") + ", so no pass ran"}
			if tc.pid != "" {
				want["pid"], want["note"] = 4242.0, "watcher pid 4242 holds "+filepath.Join(root, "watch.lock")+", so no pass ran"
			}
			if tc.toLog {
				stamped := regexp.MustCompile(`^(\d{4}/\d\d/\d\d \d\d:\d\d:\d\d) ` + regexp.QuoteMeta(want["note"].(string)) + "\n$")
				b, _ := os.ReadFile(logPath)
				m := stamped.FindSubmatch(b)
				if m == nil {
					t.Fatalf("watch.log %q, want one stamped line %q", b, want["note"])
				}
				if at, err := time.ParseInLocation("2006/01/02 15:04:05", string(m[1]), time.UTC); err != nil || time.Since(at).Abs() > time.Minute {
					t.Errorf("stamp %q is not UTC now: %v", m[1], err)
				}
			} else {
				var got map[string]any
				if err := json.Unmarshal(r.out.Bytes(), &got); err != nil || !reflect.DeepEqual(got, want) {
					t.Errorf("out %q (%v), want %v", r.out.String(), err, want)
				}
			}
			if b, _ := os.ReadFile(filepath.Join(root, "watch.pid")); string(b) != tc.pid {
				t.Errorf("left watch.pid %q, want %q", b, tc.pid)
			}
		})
	}
}

// TestWatchEnd: a foreground munsu watch on a TTY says why the watcher returned: no task was
// live, or the binary changed and a new watcher took over.
func TestWatchEnd(t *testing.T) {
	for _, tc := range []struct {
		end       watch.End
		want, not string
	}{
		{watch.Idle, "the watcher exited once no task was live; a lead call starts it again", "handed over"},
		{watch.Handover, "the munsu binary changed, so the watcher handed over to a new watcher that runs it", "no task was live"},
	} {
		if got := watchEnd(tc.end); !strings.Contains(got, tc.want) || strings.Contains(got, tc.not) {
			t.Errorf("end %v: %q, want %q", tc.end, got, tc.want)
		}
	}
}

// holdWatchLock holds root's watch.lock, as a running watcher does, until the test ends.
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
