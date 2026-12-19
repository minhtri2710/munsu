//go:build !darwin

package proc

import "runtime"

func newSys() table {
	if runtime.GOOS == "linux" {
		return procTable{"/proc", readStat}
	}
	return psTable{psWait}
}
