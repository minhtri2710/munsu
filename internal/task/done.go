package task

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
	"go.yaml.in/yaml/v3"
)

// HandinWaits are seat's hand-in waits as the lead reads them; err is why some cannot be read.
func (t *Task) HandinWaits(seat string) ([]taskdir.HandinWait, error) {
	out, err := t.SeatDir(seat).Waits()
	for i, h := range out {
		if h.Error != "" {
			out[i].Error = plugin.Failure(h.Plugin, hook.Done, h.Error)
		}
		out[i].Next = h.Next.UTC().Truncate(time.Second)
	}
	return out, err
}

// Done is the seat side of munsu done: it writes rw/done for the watcher to consume.
func Done(ctx context.Context, e Env, verdict string, body []byte) error {
	if e.Seat == "" {
		return errors.New("munsu done runs inside a seat")
	}
	if len(body) > taskdir.MaxBody {
		return fmt.Errorf("the -m body is %d bytes, over the %d KiB cap; shorten it, or write it to a file in your tree and name that path", len(body), taskdir.MaxBody>>10)
	}
	t, err := Load(e, e.Task)
	if err != nil {
		return err
	}
	_, r, err := t.role(e.Seat)
	if err != nil {
		return err
	}
	h, up := taskdir.Handin{Verdict: verdict, Body: string(body)}, t.Layout.Up(e.Seat)
	if err := r.Access.CheckHandin(e.Seat, h); err != nil && r.Access == layout.AccessNone {
		return fmt.Errorf("%w; report with munsu send %s TEXT", err, up)
	} else if err != nil {
		return err
	}
	var left []string
	if r.Access == layout.AccessWrite {
		s, err := t.seat(e.Seat)
		if err != nil {
			return err
		}
		g := e.Git(s.Tree.Path, nil)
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
		if e.Config != nil {
			g.Local = e.Config.Projects[t.Project].CopyIgnored
		}
		left, _ = g.Files(ctx, false)
		// The run's own generation, which a restart that rewrote seat.yaml meanwhile leaves as it was.
		h.Gen, _ = strconv.Atoi(e.getenv(harness.GenEnv))
	}
	if r.Access != layout.AccessRead {
		err := t.dir.WriteYAML(t.SeatDir(e.Seat).Done(), h)
		if err == nil {
			store.WakeWatch(e.Home)
			if len(left) > 0 {
				e.warn(fmt.Sprintf("handed in %s, the commit alone; %s left out, uncommitted or untracked in your tree: %s",
					h.Sha, Count(len(left), "file"), fileList(left[:min(len(left), fileCap)], len(left))))
			}
		}
		return err
	}
	if m, err := t.SeatDir(e.Seat).ReadMark(); !errors.Is(err, fs.ErrNotExist) {
		name, _ := taskdir.ParseName(e.Seat)
		if m.Verdict == taskdir.VerdictAbsent {
			return fmt.Errorf("seat %s was recorded absent for round %d (%s), so a verdict now is ignored; %s", e.Seat, name.Round, m.Rest, Step(up, "tell %s"))
		}
		return fmt.Errorf("seat %s already gave its verdict for round %d, and a reader's first verdict is final; %s", e.Seat, name.Round, Step(up, "tell %s anything more"))
	}
	data, err := yaml.Marshal(h)
	if err != nil {
		return err
	}
	err = t.dir.WriteFileExcl(t.SeatDir(e.Seat).Done(), data, 0o600)
	if errors.Is(err, fs.ErrExist) {
		var pending taskdir.Handin
		store.ReadYAML(t.SeatDir(e.Seat).Done(), 1<<20, &pending)
		return fmt.Errorf("your %s waits for the watcher, and a reader's first verdict is final; %s", strings.TrimSpace("verdict "+pending.Verdict), Step(up, "tell %s anything more"))
	}
	if err == nil {
		store.WakeWatch(e.Home)
	}
	return err
}
