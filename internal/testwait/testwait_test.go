package testwait

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fatal records Until's failure in place of failing the test.
type fatal struct {
	testing.TB
	msg string
}

func (f *fatal) Helper() {}

func (f *fatal) Fatalf(format string, args ...any) {
	f.msg = fmt.Sprintf(format, args...)
	panic(f)
}

// TestHold: a holder keeps the pipe its command gave it past the command's exit until it is let
// go, then writes then and closes it; one whose test dies closes it too, with no one signalling it.
func TestHold(t *testing.T) {
	if os.Getenv("MUNSU_TEST_HOLD_OWNER") != "" {
		h := NewHold(t, "")
		c := exec.Command("/bin/sh", "-c", h.Sh+"exit 0")
		c.Stdout = os.Stdout
		if err := c.Run(); err != nil {
			t.Fatal(err)
		}
		os.Stderr.WriteString("held\n")
		time.Sleep(time.Minute)
		return
	}
	// eof reads r to its end and tells what it read, or fails once d passes first.
	eof := func(r *os.File, d time.Duration) (string, bool) {
		r.SetReadDeadline(time.Now().Add(d))
		b, err := io.ReadAll(r)
		return string(b), err == nil
	}

	h := NewHold(t, "echo late")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	c := exec.Command("/bin/sh", "-c", h.Sh+"echo out; exit 0")
	c.Stdout = w
	err = c.Run()
	w.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got, ended := eof(r, 300*time.Millisecond); ended || got != "out\n" {
		t.Fatalf("before its release the pipe read %q and ended %v, want out and held", got, ended)
	}
	h.Release()
	if got, ended := eof(r, 2*time.Second); !ended || got != "late\n" {
		t.Fatalf("after its release the pipe read %q and ended %v, want late and EOF", got, ended)
	}

	// A command that starts only after its holder was let go, as a stalled start can once the
	// fallback fires, does not wait for a writer that is gone: the holder runs then and ends, and
	// Block returns.
	for _, block := range []bool{false, true} {
		h := NewHold(t, "echo late")
		h.Release()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		sh := h.Sh + "echo out"
		if block {
			sh = h.Block + "echo out"
		}
		start := time.Now()
		out, err := exec.CommandContext(ctx, "/bin/sh", "-c", sh).Output()
		if err != nil || !strings.Contains(string(out), "out") || time.Since(start) > 2*time.Second {
			t.Fatalf("a start after the release (Block %v) = %q, %v after %s, want out at once", block, out, err, time.Since(start))
		}
	}

	// A test that never lets its holder go has its cleanup do it.
	r, w, err = os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	start := time.Now()
	ok := t.Run("unreleased", func(t *testing.T) {
		c := exec.Command("/bin/sh", "-c", NewHold(t, "").Sh+"exit 0")
		c.Stdout = w
		if err := c.Run(); err != nil {
			t.Fatal(err)
		}
	})
	w.Close()
	if _, ended := eof(r, time.Second); !ok || !ended || time.Since(start) > 3*time.Second {
		t.Fatalf("an unreleased holder: test ok %v, pipe ended %v after %s", ok, ended, time.Since(start))
	}

	// The holder of a test that is killed ends with it.
	r, w, err = os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	owner := exec.Command(os.Args[0], "-test.run=^TestHold$", "-test.count=1")
	// The killed owner runs no cleanup, so its temp dirs go in one this test owns.
	owner.Env = append(os.Environ(), "MUNSU_TEST_HOLD_OWNER=1", "TMPDIR="+t.TempDir())
	owner.Stdout = w
	stderr, err := owner.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	t.Cleanup(func() { owner.Process.Kill(); owner.Wait() })
	if line, err := bufio.NewReader(stderr).ReadString('\n'); err != nil || line != "held\n" {
		t.Fatalf("the owner said %q, %v", line, err)
	}
	owner.Process.Signal(syscall.SIGKILL)
	owner.Wait()
	if got, ended := eof(r, 2*time.Second); !ended {
		t.Fatalf("the holder of a killed test held its pipe, having read %q", got)
	}
}

func TestUntil(t *testing.T) {
	n := 0
	Until(t, time.Second, time.Millisecond, func() bool { n++; return n == 3 }, "never")
	if n != 3 {
		t.Fatalf("polled %d times, want 3", n)
	}
	f := &fatal{TB: t}
	func() {
		defer func() { recover() }()
		Until(f, 20*time.Millisecond, time.Millisecond, func() bool { return false }, "no %s", "x")
	}()
	if !strings.Contains(f.msg, "20ms") || !strings.Contains(f.msg, "no x") {
		t.Fatalf("failure %q", f.msg)
	}
	f.msg = ""
	func() {
		defer func() { recover() }()
		Gone(f, 20*time.Millisecond, os.Getpid(), "pid %d lives", os.Getpid())
	}()
	if !strings.Contains(f.msg, "lives") {
		t.Fatalf("Gone of a live pid: %q", f.msg)
	}
}
