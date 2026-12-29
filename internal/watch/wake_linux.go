package watch

import (
	"context"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

// waker waits for a touch of h.WatchWake(), context cancellation or a timeout. Without inotify it
// waits out the time.
type waker struct {
	path  string
	in    *store.Inotify // nil without inotify
	armed bool           // in watches path
}

func newWaker(_ context.Context, h store.Home) *waker {
	w := &waker{path: h.WatchWake()}
	if in, err := store.NewInotify(); err == nil {
		w.in = in
	}
	w.mark()
	return w
}

// mark drops the touches from before a pass, which that pass sees to, and leaves those during it
// to end the next wait. It watches the file that is at path now, which another can have replaced.
func (w *waker) mark() {
	ensureWakeFile(w.path)
	if w.in == nil {
		return
	}
	w.in.Drain()
	w.armed = w.in.Add(w.path, syscall.IN_MODIFY|syscall.IN_ATTRIB|syscall.IN_MOVE_SELF|syscall.IN_DELETE_SELF|syscall.IN_DONT_FOLLOW) == nil
}

// wait blocks up to d for a touch or ctx cancellation, and reports a touch.
func (w *waker) wait(ctx context.Context, d time.Duration) bool {
	switch {
	case ctx.Err() != nil || d <= 0:
		return false
	case !w.armed:
		return sleepCtx(ctx, d)
	}
	return w.in.Wait(ctx, d)
}

func (w *waker) close() {
	if w.in != nil {
		w.in.Close()
	}
}
