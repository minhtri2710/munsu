package taskdir

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

// MaxBody caps a hand-in's body and a message's.
const MaxBody = 256 << 10

// MaxRequest caps a seat request file in rw/req.
const MaxRequest = 64 << 10

// Handin is rw/done: a writer's hand-in carries the sha, a reader's the verdict.
type Handin struct {
	Verdict string `yaml:"verdict,omitempty"`
	Sha     string `yaml:"sha,omitempty"`
	Body    string `yaml:"body"`
}

// CheckHandin refuses hand-in h of seat, whose role has access: a body over MaxBody, a reader's
// without a reader verdict or with a sha, a writer's with a verdict, and any of an access none
// seat.
func CheckHandin(seat, access string, h Handin) error {
	switch {
	case len(h.Body) > MaxBody:
		return fmt.Errorf("the body is over the %d KiB cap; shorten it, or write it to a file in your tree and name that path", MaxBody>>10)
	case access == "read" && (h.Sha != "" || !slices.Contains(Verdicts, Verdict(h.Verdict))):
		return errors.New("a reader ends with munsu done PASS|FAIL|BLOCKED -m reasons")
	case access == "write" && h.Verdict != "":
		return errors.New("a writer hands in with munsu done -m summary, without a verdict")
	case access != "read" && access != "write":
		return fmt.Errorf("seat %s has access %s, which refuses munsu done", seat, access)
	}
	return nil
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

// KeepWait writes w as the wait of d's hand-in req, in d's task dir task.
func (task Dir) KeepWait(d SeatDir, req string, w HandinWait) error {
	return cmp.Or(task.Mkdir(d.Retry()), store.WriteYAML(filepath.Join(d.Retry(), req), w))
}

// Waits are the waits of d's hand-ins still pending, as the watcher kept them.
func (d SeatDir) Waits() []HandinWait {
	var out []HandinWait
	ents, _ := os.ReadDir(d.Handin())
	for _, e := range ents {
		var w HandinWait
		if store.ReadYAML(filepath.Join(d.Retry(), e.Name()), 1<<20, &w) == nil {
			out = append(out, w)
		}
	}
	return out
}
