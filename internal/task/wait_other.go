//go:build !darwin

package task

import "time"

type dirWatch struct{}

func openDirWatch([]string) *dirWatch { return nil }

func (*dirWatch) wait(maxWait time.Duration) {
	if maxWait <= 0 {
		return
	}
	time.Sleep(min(maxWait, 25*time.Millisecond))
}

func (*dirWatch) close() {}

func waitDirChange(_ []string, maxWait time.Duration) {
	if maxWait <= 0 {
		return
	}
	time.Sleep(min(maxWait, 25*time.Millisecond))
}
