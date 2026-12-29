package store

import (
	"context"
	"os"
	"syscall"
	"time"
)

// Inotify is an inotify instance: what happens to a path from when it is added on ends a Wait.
type Inotify struct {
	f    *os.File
	conn syscall.RawConn
}

// NewInotify fails where the kernel has none to give, as past a user's limit of instances.
func NewInotify() (*Inotify, error) {
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		return nil, os.NewSyscallError("inotify_init1", err)
	}
	f := os.NewFile(uintptr(fd), "inotify")
	conn, err := f.SyscallConn()
	if err == nil {
		// A file that takes no deadline would hold a Wait past its time.
		err = f.SetReadDeadline(time.Time{})
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &Inotify{f, conn}, nil
}

// Add watches path for the events of mask. A path added already is watched as before.
func (n *Inotify) Add(path string, mask uint32) error {
	var err error
	if cerr := n.conn.Control(func(fd uintptr) { _, err = syscall.InotifyAddWatch(int(fd), path, mask) }); cerr != nil {
		return cerr
	}
	return os.NewSyscallError("inotify_add_watch", err)
}

// Drain takes the events that came so far and reports whether there were any.
func (n *Inotify) Drain() (any bool) {
	var buf [4096]byte
	_ = n.conn.Control(func(fd uintptr) {
		for {
			got, err := syscall.Read(int(fd), buf[:])
			if err == syscall.EINTR {
				continue
			}
			if err != nil || got <= 0 {
				return
			}
			any = true
		}
	})
	return any
}

// Wait reports whether an event came that no Drain or Wait took, waiting up to d for one, and no
// longer than ctx.
func (n *Inotify) Wait(ctx context.Context, d time.Duration) bool {
	if n.Drain() {
		return true
	}
	if n.f.SetReadDeadline(time.Now().Add(d)) != nil {
		return false
	}
	defer context.AfterFunc(ctx, func() { _ = n.f.SetReadDeadline(time.Unix(1, 0)) })()
	var buf [4096]byte
	if _, err := n.f.Read(buf[:]); err != nil {
		return false
	}
	n.Drain()
	return true
}

func (n *Inotify) Close() { _ = n.f.Close() }
