// Package testwait polls a condition for tests.
package testwait

import (
	"fmt"
	"testing"
	"time"
)

// Until polls ok every tick until it holds, and fails t with what, formatted with args, once
// d passes without it.
func Until(t testing.TB, d, tick time.Duration, ok func() bool, what string, args ...any) {
	t.Helper()
	for end := time.Now().Add(d); !ok(); time.Sleep(tick) {
		if time.Now().After(end) {
			t.Fatalf("after %s: %s", d, fmt.Sprintf(what, args...))
		}
	}
}

// Gone is Until for pid to exit: kill(pid, 0) fails once no process holds it.
func Gone(t testing.TB, d time.Duration, pid int, what string, args ...any) {
	t.Helper()
	Until(t, d, 10*time.Millisecond, func() bool { return pid != 0 && !alive(pid) }, what, args...)
}
