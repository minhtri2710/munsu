package store

import (
	"io/fs"
	"syscall"
	"time"
)

// Stamp is the state of a file or dir as stat shows it: device, inode, size, mtime and ctime in
// nanoseconds. A write, a rename over it or a change of its entries moves it, and ctime moves
// even when a caller set mtime back, except within one tick of the filesystem's clock: two changes
// in the same tick, on Linux a few ms, can leave it equal.
type Stamp [5]int64

// StampOf is the Stamp of fi, which must come from os.Stat or os.Lstat.
func StampOf(fi fs.FileInfo) Stamp {
	st := fi.Sys().(*syscall.Stat_t)
	return Stamp{int64(st.Dev), int64(st.Ino), st.Size, fi.ModTime().UnixNano(), ctime(st)}
}

// Ctime is when the state last changed, by the kernel's clock.
func (s Stamp) Ctime() time.Time { return time.Unix(0, s[4]) }

// Racy is how old a Stamp's ctime must be before a read under it can be remembered: two changes
// inside one timestamp tick can share a Stamp.
const Racy = 2 * time.Second

// Settled reports whether a read made under s, with the clock read as now before the stat, can be
// remembered: any change after now gets a later ctime than s's. The zero Stamp, a file not
// stat'ed, never settles.
func (s Stamp) Settled(now time.Time) bool { return s != Stamp{} && now.Sub(s.Ctime()) >= Racy }
