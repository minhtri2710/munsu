package store

import (
	"os"
	"syscall"
)

// PunchHole gives back the disk that n bytes of f at off take; they read as zeros, and nothing
// after them moves. Both are multiples of the file system's block.
func PunchHole(f *os.File, off, n int64) error {
	const keepSize, punch = 1, 2 // FALLOC_FL_KEEP_SIZE, FALLOC_FL_PUNCH_HOLE
	return os.NewSyscallError("fallocate", syscall.Fallocate(int(f.Fd()), keepSize|punch, off, n))
}
