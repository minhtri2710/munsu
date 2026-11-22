package task

import (
	"errors"
	"fmt"
	"runtime"

	"github.com/minhtri2710/munsu/internal/refusal"
)

var errHostBusy = errors.New("host is busy")

// headroom is the host_busy refusal: with max_load set, new work waits while the
// load per CPU is over it or cannot be read.
func (e Env) headroom(next string) error {
	if e.Config.MaxLoad == 0 {
		return nil
	}
	l, err := e.Sys.loadAvg()
	if err != nil {
		return &refusal.Refusal{Why: fmt.Sprintf("host_busy: the load average is unreadable (%v) and max_load is %g", err, e.Config.MaxLoad), Step: "fix it or unset max_load in config.yaml, then run " + next, Cause: errHostBusy}
	}
	if per := l / float64(runtime.NumCPU()); per > e.Config.MaxLoad {
		return &refusal.Refusal{Why: fmt.Sprintf("host_busy: load %.2f per CPU is over max_load %g", per, e.Config.MaxLoad), Step: "wait for the host to quiet down, then run " + next, Cause: errHostBusy}
	}
	return nil
}
