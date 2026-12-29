package store

import (
	"os"
	"syscall"
	"unsafe"
)

// PunchHole gives back the disk that n bytes of f at off take; they read as zeros, and nothing
// after them moves. Both are multiples of the file system's block.
func PunchHole(f *os.File, off, n int64) error {
	const punch = 99 // F_PUNCHHOLE
	hole := struct {
		flags, reserved uint32
		off, n          int64
	}{off: off, n: n}
	if _, _, e := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), punch, uintptr(unsafe.Pointer(&hole))); e != 0 {
		return os.NewSyscallError("fcntl F_PUNCHHOLE", e)
	}
	return nil
}
