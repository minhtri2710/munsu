package taskdir

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"
)

// MaxBody caps a hand-in's body and a message's.
const MaxBody = 256 << 10

// MaxRequest caps a seat request file in rw/req.
const MaxRequest = 64 << 10

// Handin is rw/done: a writer's hand-in carries the sha and Gen, the generation of the seat's
// run that made it, a reader's the verdict.
type Handin struct {
	Verdict string `yaml:"verdict,omitempty"`
	Sha     string `yaml:"sha,omitempty"`
	Gen     int    `yaml:"gen,omitempty"`
	Body    string `yaml:"body"`
}

// Answer is a hand-in the watcher answered, answered/handin/<request id>: the hand-in, then its
// Result, written last.
type Answer struct {
	Handin `yaml:",inline"`
	Result string `yaml:"result,omitempty"`
}

// HandinWait is the done hook that holds a pending hand-in: the plugin that asked to retry, the
// failure of its last call, stripped and capped, if it failed, when the watcher asks again, and
// the backoff Delay that set Next. The watcher keeps it in seats/<s>/retry/<request id> until the
// hooks pass, and backs off from it, also after a restart.
type HandinWait struct {
	Plugin string        `yaml:"plugin" json:"plugin"`
	Error  string        `yaml:"error,omitempty" json:"error,omitempty"`
	Next   time.Time     `yaml:"next" json:"next_try"`
	Delay  time.Duration `yaml:"delay" json:"-"`
}

// Line is the lead's line for w, which holds seat tag's hand-in.
func (w HandinWait) Line(tag string) string {
	why := "asked to retry"
	if w.Error != "" {
		why = "failed: " + w.Error
	}
	return fmt.Sprintf("%s's hand-in waits on plugin %s's done hook, which %s; munsu asks it again at %s, and the watcher log has each try", tag, w.Plugin, why, w.Next.Format(time.RFC3339))
}

func (task Dir) KeepWait(d SeatDir, req string, w HandinWait) error {
	return cmp.Or(task.Mkdir(d.Retry()), task.WriteYAML(filepath.Join(d.Retry(), req), w))
}

// Pending counts d's hand-ins the watcher took from rw/done and has not answered yet: it runs
// their tip check, required checks and done hooks.
func (d SeatDir) Pending() (int, error) {
	ents, err := d.task().readDir(d.Handin())
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	return len(ents), err
}

// Waits are the waits of d's pending hand-ins; a hand-in with no wait file has none. err is why
// the hand-ins or a wait cannot be read, beside the waits that could.
func (d SeatDir) Waits() (out []HandinWait, err error) {
	ents, err := d.task().readDir(d.Handin())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var errs []error
	for _, e := range ents {
		var w HandinWait
		switch werr := d.task().readYAML(filepath.Join(d.Retry(), e.Name()), 1<<20, &w); {
		case werr == nil:
			out = append(out, w)
		case !errors.Is(werr, fs.ErrNotExist):
			errs = append(errs, werr)
		}
	}
	return out, errors.Join(append([]error{err}, errs...)...)
}
