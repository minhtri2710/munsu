package task

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/worktree"
	"go.yaml.in/yaml/v3"
)

const MaxBody = 256 << 10

// Handin is rw/done: a writer's hand-in carries the sha, a reader's the verdict.
type Handin struct {
	Verdict string `yaml:"verdict,omitempty"`
	Sha     string `yaml:"sha,omitempty"`
	Body    string `yaml:"body"`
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

// HandinWaits are the waits of seat's hand-ins still pending, their errors framed as plugin text.
func (t *Task) HandinWaits(seat string) []HandinWait {
	var out []HandinWait
	ents, _ := os.ReadDir(t.SeatDir(seat).Handin())
	for _, d := range ents {
		var h HandinWait
		if store.ReadYAML(filepath.Join(t.SeatDir(seat).Retry(), d.Name()), 1<<20, &h) != nil {
			continue
		}
		if h.Error != "" {
			h.Error = plugin.Failure(h.Plugin, "done", h.Error)
		}
		h.Next = h.Next.UTC().Truncate(time.Second)
		out = append(out, h)
	}
	return out
}

// Line is the lead's line for w, which holds seat tag's hand-in.
func (w HandinWait) Line(tag string) string {
	why := "asked to retry"
	if w.Error != "" {
		why = "failed: " + w.Error
	}
	return fmt.Sprintf("%s's hand-in waits on plugin %s's done hook, which %s; munsu asks it again at %s, and the watcher log has each try", tag, w.Plugin, why, w.Next.Format(time.RFC3339))
}

// Done is the seat side of munsu done: it writes rw/done for the watcher to consume.
func Done(e Env, verdict string, body []byte) error {
	if e.Seat == "" {
		return errors.New("munsu done runs inside a seat")
	}
	if len(body) > MaxBody {
		return fmt.Errorf("the -m body is %d bytes, over the 256 KiB cap; shorten it, or write it to a file in your tree and name that path", len(body))
	}
	t, err := Load(e, e.Task)
	if err != nil {
		return err
	}
	_, r, err := t.role(e.Seat)
	if err != nil {
		return err
	}
	h, up := Handin{Verdict: verdict, Body: string(body)}, t.Layout.Up(e.Seat)
	switch {
	case r.Access == "none":
		return fmt.Errorf("seat %s has access none, which refuses munsu done; report with munsu send %s TEXT", e.Seat, up)
	case r.Access == "read" && !slices.Contains([]string{"PASS", "FAIL", "BLOCKED"}, verdict):
		return errors.New("a reader ends with munsu done PASS|FAIL|BLOCKED -m reasons")
	case r.Access != "read" && verdict != "":
		return errors.New("a writer hands in with munsu done -m summary, without a verdict")
	case r.Access == "write":
		s, err := t.seat(e.Seat)
		if err != nil {
			return err
		}
		g, ctx := e.Git(s.Tree.Path, nil), context.Background()
		h.Sha, err = g.Run(ctx, "rev-parse", "--verify", "HEAD")
		switch {
		case err == nil && r.HandIn && h.Sha == t.BaseSha:
			return fmt.Errorf("HEAD %s is the task's base sha, so there is nothing to review; commit your work, then run munsu done again, or %s", h.Sha, Step(up, "tell %s"))
		case errors.Is(err, worktree.ErrNoGit):
			return fmt.Errorf("%w, so munsu cannot read your tree's commit; put git on PATH outside the seat's writable dirs, or %s", err, Step(up, "tell %s"))
		case errors.Is(err, worktree.ErrNoDir):
			return fmt.Errorf("your tree %s no longer exists, so there is nothing to hand in; %s", s.Tree.Path, Step(up, "tell %s"))
		case err != nil:
			if _, gerr := g.Run(ctx, "rev-parse", "--git-dir"); gerr != nil {
				return fmt.Errorf("your tree %s is not a git checkout (%v), so there is nothing to hand in; %s", s.Tree.Path, gerr, Step(up, "tell %s"))
			}
			return fmt.Errorf("your tree %s has no commit yet; commit your work there, then run munsu done again", s.Tree.Path)
		}
	}
	if r.Access != "read" {
		return store.WriteYAML(t.SeatDir(e.Seat).Done(), h)
	}
	if v, err := store.ReadNoFollow(t.SeatDir(e.Seat).Verdict(), 1<<10); !errors.Is(err, fs.ErrNotExist) {
		n := 1
		if i := strings.LastIndex(e.Seat, ".r"); i >= 0 {
			n, _ = strconv.Atoi(e.Seat[i+2:])
		}
		if why, absent := strings.CutPrefix(string(v), "ABSENT "); absent {
			return fmt.Errorf("seat %s was recorded absent for round %d (%s), so a verdict now is ignored; %s", e.Seat, n, strings.TrimSpace(why), Step(up, "tell %s"))
		}
		return fmt.Errorf("seat %s already gave its verdict for round %d, and a reader's first verdict is final; %s", e.Seat, n, Step(up, "tell %s anything more"))
	}
	data, err := yaml.Marshal(h)
	if err != nil {
		return err
	}
	err = store.WriteFileExcl(t.SeatDir(e.Seat).Done(), data, 0o600)
	if errors.Is(err, fs.ErrExist) {
		var pending Handin
		store.ReadYAML(t.SeatDir(e.Seat).Done(), 1<<20, &pending)
		return fmt.Errorf("your %s waits for the watcher, and a reader's first verdict is final; %s", strings.TrimSpace("verdict "+pending.Verdict), Step(up, "tell %s anything more"))
	}
	return err
}
