//go:build darwin

package task

import (
	"path/filepath"
	"syscall"
	"time"
)

type dirWatch struct {
	kq  int
	fds []int
}

// openDirWatch opens a kqueue EVFILT_VNODE watcher on each existing directory in dirs (or its
// nearest existing parent if a dir does not exist yet). Returns nil when kqueue cannot be set up
// or no path could be opened, in which case wait falls back to a short sleep.
func openDirWatch(dirs []string) *dirWatch {
	if len(dirs) == 0 {
		return nil
	}
	kq, err := syscall.Kqueue()
	if err != nil {
		return nil
	}
	seen := make(map[string]bool, len(dirs))
	var fds []int
	var events []syscall.Kevent_t
	add := func(p string) {
		p = filepath.Clean(p)
		if p == "" || seen[p] {
			return
		}
		fd, err := syscall.Open(p, syscall.O_EVTONLY|syscall.O_CLOEXEC, 0)
		if err != nil {
			// If the directory itself does not exist yet, watch its parent so creation wakes us.
			parent := filepath.Dir(p)
			if parent == p || seen[parent] {
				return
			}
			fd, err = syscall.Open(parent, syscall.O_EVTONLY|syscall.O_CLOEXEC, 0)
			if err != nil {
				return
			}
			p = parent
		}
		seen[p] = true
		fds = append(fds, fd)
		events = append(events, syscall.Kevent_t{
			Ident:  uint64(fd),
			Filter: syscall.EVFILT_VNODE,
			Flags:  syscall.EV_ADD | syscall.EV_CLEAR,
			Fflags: syscall.NOTE_WRITE | syscall.NOTE_EXTEND | syscall.NOTE_RENAME | syscall.NOTE_DELETE | syscall.NOTE_ATTRIB,
		})
	}
	for _, d := range dirs {
		add(d)
	}
	if len(fds) == 0 {
		_ = syscall.Close(kq)
		return nil
	}
	// Register all filters immediately so changes after openDirWatch are queued in kq.
	zero := syscall.Timespec{}
	if _, err := syscall.Kevent(kq, events, nil, &zero); err != nil {
		for _, fd := range fds {
			_ = syscall.Close(fd)
		}
		_ = syscall.Close(kq)
		return nil
	}
	return &dirWatch{kq: kq, fds: fds}
}

func (w *dirWatch) wait(maxWait time.Duration) {
	if maxWait <= 0 {
		return
	}
	if w == nil {
		time.Sleep(min(maxWait, 20*time.Millisecond))
		return
	}
	ts := syscall.NsecToTimespec(maxWait.Nanoseconds())
	var out [1]syscall.Kevent_t
	_, _ = syscall.Kevent(w.kq, nil, out[:], &ts)
}

func (w *dirWatch) close() {
	if w == nil {
		return
	}
	for _, fd := range w.fds {
		_ = syscall.Close(fd)
	}
	_ = syscall.Close(w.kq)
}

func waitDirChange(dirs []string, maxWait time.Duration) {
	if maxWait <= 0 {
		return
	}
	w := openDirWatch(dirs)
	if w == nil {
		time.Sleep(min(maxWait, 20*time.Millisecond))
		return
	}
	defer w.close()
	w.wait(maxWait)
}
