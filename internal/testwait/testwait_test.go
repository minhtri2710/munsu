package testwait

import (
	"fmt"
	"os"
	"strings"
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
