package task

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"github.com/minhtri2710/munsu/internal/refusal"
)

// loadAvg reads the 1-minute load average: /proc/loadavg on linux, vm.loadavg on darwin.
func loadAvg() (float64, error) {
	var b []byte
	var err error
	if runtime.GOOS == "linux" {
		b, err = os.ReadFile("/proc/loadavg")
	} else {
		cmd := exec.Command("sysctl", "-n", "vm.loadavg")
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		b, err = cmd.Output()
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseFloat(append(strings.Fields(strings.TrimLeft(string(b), "{ ")), "")[0], 64)
}

// headroom is the host_busy refusal: with max_load set, new work waits while the
// load per CPU is over it or cannot be read.
func (e Env) headroom(next string) error {
	if e.Config.MaxLoad == 0 {
		return nil
	}
	l, err := e.Sys.loadAvg()
	if err != nil {
		return &refusal.Refusal{Why: fmt.Sprintf("host_busy: the load average is unreadable (%v) and max_load is %g", err, e.Config.MaxLoad), Step: "fix it or unset max_load in config.yaml, then run " + next}
	}
	if per := l / float64(runtime.NumCPU()); per > e.Config.MaxLoad {
		return &refusal.Refusal{Why: fmt.Sprintf("host_busy: load %.2f per CPU is over max_load %g", per, e.Config.MaxLoad), Step: "wait for the host to quiet down, then run " + next}
	}
	return nil
}
