package watch

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/testwait"
)

// TestWatchWakeLatency verifies that on Darwin the real kqueue waker wakes the watcher in <100ms
// when store.WakeWatch is called, rather than waiting the full 1s filePoll.
// It is not parallel: it times the watcher, not the package's other tests.
func TestWatchWakeLatency(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Test the waker directly and inside the real watcher loop.
	wk := newWaker(ctx, f.e.Home)
	if wk == nil {
		t.Fatal("newWaker returned nil on darwin")
	}
	defer wk.close()
	wk.mark()
	go func() {
		time.Sleep(15 * time.Millisecond)
		store.WakeWatch(f.e.Home)
	}()
	start := time.Now()
	woke := wk.wait(ctx, filePoll)
	elapsed := time.Since(start)
	if !woke || elapsed >= 100*time.Millisecond {
		t.Fatalf("waker woke=%v in %s, want true in <100ms", woke, elapsed)
	}

	// A wake written during the pass (between mark and wait) must wake immediately even if the
	// file's Stamp did not change (e.g. two writes within one clock tick).
	wk.mark()
	store.WakeWatch(f.e.Home)
	// Simulate an identical Stamp so only the armed kqueue NOTE_WRITE can satisfy wait.
	if fi, err := os.Lstat(f.e.Home.WatchWake()); err == nil {
		wk.stamp, wk.hasSt = store.StampOf(fi), true
	}
	start = time.Now()
	woke = wk.wait(ctx, filePoll)
	elapsed = time.Since(start)
	if !woke || elapsed >= 100*time.Millisecond {
		t.Fatalf("armed-kqueue wake woke=%v in %s, want true in <100ms", woke, elapsed)
	}

	// End-to-end: start the real watcher loop (useWaker=true, real clock) and verify a wake +
	// mail routing completes in <100ms after the watcher has settled into idle wait.
	f.start("t1", "")
	s := realSys()
	s.log = log.New(io.Discard, "", 0)
	done := make(chan error, 1)
	go func() {
		_, err := run(ctx, f.e, s, false)
		done <- err
	}()
	testwait.Until(t, 5*time.Second, 5*time.Millisecond, func() bool {
		b, err := beat.ReadBeat(f.e.Home)
		return err == nil && !b.Ready.IsZero()
	}, "watcher never became ready")
	// Let the watcher enter wk.wait().
	time.Sleep(30 * time.Millisecond)

	// Drop a message in soldier-1's outbox directed to lead, then nudge WatchWake.
	out := f.sd("t1", "soldier-1").Outbox()
	msg := filepath.Join(out, m1)
	noErr(t, os.WriteFile(msg, []byte("to: t1/lead\n\nhi\n"), 0o600))
	wakeStart := time.Now()
	store.WakeWatch(f.e.Home)
	testwait.Until(t, 100*time.Millisecond, 2*time.Millisecond, func() bool {
		return !exists(msg)
	}, "watcher did not wake and route outbox within 100ms")
	if d := time.Since(wakeStart); d >= 100*time.Millisecond {
		t.Fatalf("watcher took %s to wake and route, want <100ms", d)
	}
	if lead := f.inbox("t1", "lead"); !slices.Contains(lead, m1) {
		t.Fatalf("lead's inbox %v, want %s routed to it", lead, m1)
	}

	// Flock contention retry: if a pass skips a task because its flock is held, the watcher
	// retries within flockRetry (15ms) instead of sleeping for filePoll (1s), even without a
	// second WakeWatch after the lock is released.
	lk, err := store.LockTasks(f.e.Home, []string{"t1"})
	noErr(t, err)
	reqFile := filepath.Join(f.sd("t1", "soldier-1").ReqIn(), m1+".yaml")
	noErr(t, os.WriteFile(reqFile, []byte("kind: bogus\n"), 0o600))
	store.WakeWatch(f.e.Home)
	// Give the watcher time to run a pass while t1's flock is held.
	time.Sleep(35 * time.Millisecond)
	releaseAt := time.Now()
	lk.Unlock()
	testwait.Until(t, 200*time.Millisecond, 2*time.Millisecond, func() bool {
		return !exists(reqFile)
	}, "watcher did not retry flock-contended task within 200ms after unlock")
	if d := time.Since(releaseAt); d >= 200*time.Millisecond {
		t.Fatalf("watcher took %s after flock unlock, want <200ms", d)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run returned error: %v", err)
	}
}
