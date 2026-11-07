package task

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"github.com/minhtri2710/munsu/internal/asset"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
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

// rolePrompt appends to p each config prompts file that names role.
func (e Env) rolePrompt(role string, p []byte) ([]byte, error) {
	for _, u := range e.Config.Prompts {
		for _, r := range u.Roles {
			if r != role {
				continue
			}
			b, err := userPrompt(e.Home, u.File)
			switch {
			case errors.Is(err, fs.ErrNotExist), errors.Is(err, store.ErrNotRegular):
				return nil, refusal.Lead(fmt.Sprintf("config.yaml prompts file %s for role %s: ", u.File, role), err, "")
			case err != nil:
				return nil, refusal.Lead(fmt.Sprintf("config.yaml prompts file %s for role %s: ", u.File, role), err, fixCheck)
			}
			p = fmt.Appendf(p, "\n## %s\n\n%s", u.File, b)
		}
	}
	return p, nil
}

// prompts are the config prompts files: user files only, read without following a link.
var prompts = asset.Kind{Read: func(path string) ([]byte, error) { return store.ReadNoFollow(path, 1<<20) }}

func userPrompt(h store.Home, file string) ([]byte, error) {
	b, _, err := prompts.Load(h.Prompts(), file)
	switch {
	case errors.Is(err, asset.ErrNotPlain):
		return nil, fmt.Errorf("%q is not a plain file name in %s", file, h.Prompts())
	case errors.Is(err, fs.ErrNotExist):
		return nil, &refusal.Refusal{Why: file + " is not in " + h.Prompts() + "/", Step: "add it there, or drop it from prompts with " + EditConfig, Cause: fs.ErrNotExist}
	}
	return b, err
}

// EditConfig is how a step changes config.yaml without a terminal: the form needs one.
const EditConfig = "munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor"
