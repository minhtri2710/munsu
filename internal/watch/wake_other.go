//go:build !darwin

package watch

import (
	"context"
	"os"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

type waker struct{}

func newWaker(_ context.Context, h store.Home) *waker {
	if f, err := os.OpenFile(h.WatchWake(), os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600); err == nil {
		_ = f.Close()
	}
	return &waker{}
}

func (*waker) mark() {}

func (*waker) wait(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return false
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
	return false
}

func (*waker) close() {}
