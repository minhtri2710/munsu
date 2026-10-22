package task

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/store"
)

const maxBody = 256 << 10

// Handin is rw/done: a writer's hand-in carries the sha, a reader's the verdict (§3 Hand-in).
type Handin struct {
	Verdict string `yaml:"verdict,omitempty"`
	Sha     string `yaml:"sha,omitempty"`
	Body    string `yaml:"body"`
}

// Done is the seat side of munsu done: it writes rw/done for the watcher to consume.
func Done(e Env, verdict string, body []byte) error {
	if e.Seat == "" {
		return errors.New("munsu done runs inside a seat")
	}
	if len(body) > maxBody {
		return fmt.Errorf("the -m body is %d bytes, over the 256 KiB cap; shorten it, or write it to a file in your tree and name that path", len(body))
	}
	t, err := Load(e, e.Task)
	if err != nil {
		return err
	}
	role, r, err := t.role(e.Seat)
	if err != nil {
		return err
	}
	h := Handin{Verdict: verdict, Body: string(body)}
	switch {
	case r.Access == "none":
		return fmt.Errorf("seat %s has access none, which refuses munsu done; report with munsu send lead", e.Seat)
	case r.Access == "read" && role != layout.Chair && !slices.Contains([]string{"PASS", "FAIL", "BLOCKED"}, verdict):
		return errors.New("a reader ends with munsu done PASS|FAIL|BLOCKED -m reasons")
	case r.Access != "read" && verdict != "":
		return errors.New("a writer hands in with munsu done -m summary, without a verdict")
	case r.Access == "write":
		s, err := t.seat(e.Seat)
		if err != nil {
			return err
		}
		if h.Sha, err = e.Git(s.Tree.Path, nil).Run(context.Background(), "rev-parse", "--verify", "HEAD"); err != nil {
			return fmt.Errorf("cannot read the hand-in commit in your tree %s: %w; commit your work there, then run munsu done again; if it is not a git checkout, tell the lead with munsu send lead", s.Tree.Path, err)
		}
	}
	return store.WriteYAML(t.seatDir(e.Seat, "rw", "done"), h)
}
