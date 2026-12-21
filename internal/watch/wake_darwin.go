//go:build darwin

package watch

import (
	"context"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

// waker waits for either a filesystem nudge on h.WatchWake(), context cancellation, or a timeout.
// On Darwin it uses kqueue EVFILT_VNODE with a self-pipe so ctx.Done() interrupts Kevent at once.
type waker struct {
	path   string
	kq     int
	pipeR  int
	pipeW  int
	fd     int
	stamp  store.Stamp
	hasSt  bool
	stop   func() bool
	mu     sync.Mutex
	closed bool
}

func newWaker(ctx context.Context, h store.Home) *waker {
	p := h.WatchWake()
	ensureWakeFile(p)
	kq, err := syscall.Kqueue()
	if err != nil {
		return nil
	}
	syscall.CloseOnExec(kq)
	var pipe [2]int
	if err := syscall.Pipe(pipe[:]); err != nil {
		_ = syscall.Close(kq)
		return nil
	}
	// Children the watcher forks, headless seats among them, must not inherit the wake pipe.
	syscall.CloseOnExec(pipe[0])
	syscall.CloseOnExec(pipe[1])
	_ = syscall.SetNonblock(pipe[0], true)
	_ = syscall.SetNonblock(pipe[1], true)
	ev := syscall.Kevent_t{
		Ident:  uint64(pipe[0]),
		Filter: syscall.EVFILT_READ,
		Flags:  syscall.EV_ADD | syscall.EV_CLEAR,
	}
	if _, err := syscall.Kevent(kq, []syscall.Kevent_t{ev}, nil, nil); err != nil {
		_ = syscall.Close(pipe[0])
		_ = syscall.Close(pipe[1])
		_ = syscall.Close(kq)
		return nil
	}
	w := &waker{path: p, kq: kq, pipeR: pipe[0], pipeW: pipe[1], fd: -1}
	w.attach()
	w.stop = context.AfterFunc(ctx, func() {
		w.mu.Lock()
		if !w.closed {
			_, _ = syscall.Write(w.pipeW, []byte{1})
		}
		w.mu.Unlock()
	})
	return w
}

func ensureWakeFile(path string) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err == nil {
		_ = f.Close()
	}
}

func (w *waker) attach() {
	if w.fd >= 0 {
		_ = syscall.Close(w.fd)
		w.fd = -1
	}
	ensureWakeFile(w.path)
	fd, err := syscall.Open(w.path, syscall.O_EVTONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	ev := syscall.Kevent_t{
		Ident:  uint64(fd),
		Filter: syscall.EVFILT_VNODE,
		Flags:  syscall.EV_ADD | syscall.EV_CLEAR,
		Fflags: syscall.NOTE_WRITE | syscall.NOTE_EXTEND | syscall.NOTE_ATTRIB | syscall.NOTE_RENAME | syscall.NOTE_DELETE,
	}
	if _, err := syscall.Kevent(w.kq, []syscall.Kevent_t{ev}, nil, nil); err != nil {
		_ = syscall.Close(fd)
		return
	}
	w.fd = fd
}

// mark drains any kevents already delivered before a pass starts and records watch.wake's stamp,
// leaving the kqueue fd armed across the pass so any nudge written while the pass runs is already
// pending in the kqueue when wait runs—even if two writes share an identical filesystem timestamp.
func (w *waker) mark() {
	if w == nil {
		return
	}
	if w.fd < 0 {
		w.attach()
	} else {
		w.drainPending()
	}
	if fi, err := os.Lstat(w.path); err == nil {
		w.stamp, w.hasSt = store.StampOf(fi), true
	} else {
		w.hasSt = false
	}
}

// wait blocks up to d for a watch.wake event or ctx cancellation. It reports whether a wake event
// arrived (as opposed to timing out or ctx cancellation).
func (w *waker) wait(ctx context.Context, d time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	if d <= 0 {
		return false
	}
	if w == nil {
		return sleepCtx(ctx, d)
	}
	if fi, err := os.Lstat(w.path); err == nil {
		if st := store.StampOf(fi); !w.hasSt || st != w.stamp {
			w.drainPending()
			return true
		}
	} else {
		w.attach()
	}
	if w.fd < 0 {
		return sleepCtx(ctx, d)
	}
	var events [4]syscall.Kevent_t
	deadline := time.Now().Add(d)
	for {
		rem := time.Until(deadline)
		if rem <= 0 || ctx.Err() != nil {
			return false
		}
		ts := syscall.NsecToTimespec(rem.Nanoseconds())
		n, err := syscall.Kevent(w.kq, nil, events[:], &ts)
		if err != nil {
			if err == syscall.EINTR {
				continue
			}
			return sleepCtx(ctx, time.Until(deadline))
		}
		if n == 0 {
			return false
		}
		woke := false
		reattach := false
		for _, ev := range events[:n] {
			if int(ev.Ident) == w.pipeR {
				var buf [16]byte
				_, _ = syscall.Read(w.pipeR, buf[:])
				return false
			}
			if int(ev.Ident) == w.fd {
				woke = true
				if ev.Fflags&(syscall.NOTE_DELETE|syscall.NOTE_RENAME) != 0 {
					reattach = true
				}
			}
		}
		if reattach {
			w.attach()
		}
		if woke {
			return true
		}
	}
}

func (w *waker) drainPending() {
	var events [4]syscall.Kevent_t
	ts := syscall.Timespec{}
	for {
		n, err := syscall.Kevent(w.kq, nil, events[:], &ts)
		if err != nil || n == 0 {
			return
		}
		reattach := false
		for _, ev := range events[:n] {
			if int(ev.Ident) == w.fd && ev.Fflags&(syscall.NOTE_DELETE|syscall.NOTE_RENAME) != 0 {
				reattach = true
			}
		}
		if reattach {
			w.attach()
		}
	}
}

func (w *waker) close() {
	if w == nil {
		return
	}
	if w.stop != nil {
		w.stop()
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	w.mu.Unlock()
	if w.fd >= 0 {
		_ = syscall.Close(w.fd)
		w.fd = -1
	}
	_ = syscall.Close(w.pipeR)
	_ = syscall.Close(w.pipeW)
	_ = syscall.Close(w.kq)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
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
