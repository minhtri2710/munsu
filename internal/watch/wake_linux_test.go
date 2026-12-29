package watch

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

// TestWakeInotify: a touch of watch.wake ends the wait at once, also one made during the pass and
// one of a file put in its place; nothing else does but the time and ctx. It is TestWatchWakeLatency's
// waker part for Linux.
func TestWakeInotify(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := newWaker(ctx, h)
	defer w.close()
	if !w.armed {
		t.Fatal("no inotify")
	}
	later := func(do func()) { time.AfterFunc(20*time.Millisecond, do) }
	touch := func() { store.WakeWatch(h) }
	for _, tc := range []struct {
		name string
		pass func() // between mark and wait
		d    time.Duration
		woke bool
	}{
		{"no touch", func() {}, 50 * time.Millisecond, false},
		{"a touch in the wait", func() { later(touch) }, 10 * time.Second, true},
		{"a touch in the pass", touch, 10 * time.Second, true},
		{"the touch before it is not told again", func() {}, 50 * time.Millisecond, false},
		{"the file replaced", func() { noErr(t, os.Remove(h.WatchWake())); touch() }, 10 * time.Second, true},
		{"a touch of the file in its place", func() { later(touch) }, 10 * time.Second, true},
		{"ctx ends", func() { later(cancel) }, 10 * time.Second, false},
	} {
		w.mark()
		tc.pass()
		start := time.Now()
		if woke, took := w.wait(ctx, tc.d), time.Since(start); woke != tc.woke || took > 5*time.Second {
			t.Fatalf("%s: woke %v after %s, want %v", tc.name, woke, took, tc.woke)
		}
	}
}

// TestWakeNoInotify: without inotify the wait takes its time and reports no touch.
func TestWakeNoInotify(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	w := &waker{path: h.WatchWake()}
	defer w.close()
	w.mark()
	store.WakeWatch(h)
	start := time.Now()
	if woke, took := w.wait(context.Background(), 50*time.Millisecond), time.Since(start); woke || took < 50*time.Millisecond {
		t.Fatalf("woke %v after %s", woke, took)
	}
}
