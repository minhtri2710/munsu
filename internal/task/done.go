package task

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/worktree"
	"go.yaml.in/yaml/v3"
)

const MaxBody = 256 << 10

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
	if len(body) > MaxBody {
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
		g, ctx := e.Git(s.Tree.Path, nil), context.Background()
		h.Sha, err = g.Run(ctx, "rev-parse", "--verify", "HEAD")
		switch {
		case err == nil && r.HandIn && h.Sha == t.BaseSha:
			return fmt.Errorf("HEAD %s is the task's base sha, so there is nothing to review; commit your work, then run munsu done again, or tell the lead with munsu send lead", h.Sha)
		case errors.Is(err, worktree.ErrNoGit):
			return fmt.Errorf("%w, so munsu cannot read your tree's commit; put git on PATH outside the seat's writable dirs, or tell the lead with munsu send lead", err)
		case errors.Is(err, worktree.ErrNoDir):
			return fmt.Errorf("your tree %s no longer exists, so there is nothing to hand in; tell the lead with munsu send lead", s.Tree.Path)
		case err != nil:
			if _, gerr := g.Run(ctx, "rev-parse", "--git-dir"); gerr != nil {
				return fmt.Errorf("your tree %s is not a git checkout (%v), so there is nothing to hand in; tell the lead with munsu send lead", s.Tree.Path, gerr)
			}
			return fmt.Errorf("your tree %s has no commit yet; commit your work there, then run munsu done again", s.Tree.Path)
		}
	}
	if r.Access != "read" {
		return store.WriteYAML(t.seatDir(e.Seat, "rw", "done"), h)
	}
	if v, err := store.ReadNoFollow(t.seatDir(e.Seat, "verdict"), 1<<10); !errors.Is(err, fs.ErrNotExist) {
		n := 1
		if i := strings.LastIndex(e.Seat, ".r"); i >= 0 {
			n, _ = strconv.Atoi(e.Seat[i+2:])
		}
		if why, absent := strings.CutPrefix(string(v), "ABSENT "); absent {
			return fmt.Errorf("seat %s was recorded absent for round %d (%s), so a verdict now is ignored; tell the lead with munsu send lead", e.Seat, n, strings.TrimSpace(why))
		}
		return fmt.Errorf("seat %s already gave its verdict for round %d, and a reader's first verdict is final; tell the lead anything more with munsu send lead", e.Seat, n)
	}
	data, err := yaml.Marshal(h)
	if err != nil {
		return err
	}
	err = store.WriteFileExcl(t.seatDir(e.Seat, "rw", "done"), data, 0o600)
	if errors.Is(err, fs.ErrExist) {
		var pending Handin
		store.ReadYAML(t.seatDir(e.Seat, "rw", "done"), 1<<20, &pending)
		return fmt.Errorf("your %s waits for the watcher, and a reader's first verdict is final; tell the lead anything more with munsu send lead", strings.TrimSpace("verdict "+pending.Verdict))
	}
	return err
}
