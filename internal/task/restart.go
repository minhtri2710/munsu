package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// Restart kills and respawns one seat. --fresh starts a new harness session,
// and --harness picks another harness from the role's list. by is the seat of a manage
// request (lockFor), or "" for the lead's own restart.
func Restart(ctx context.Context, e Env, id, name string, fresh bool, harn, by string) error {
	return RestartAt(ctx, e, id, name, Pin{}, fresh, harn, by)
}

// RestartAt is Restart of the seat while it is at pin, read under the task flock: a restart
// asked for a run or a generation that is gone kills and spawns nothing.
func RestartAt(ctx context.Context, e Env, id, name string, pin Pin, fresh bool, harn, by string) error {
	if err := ValidateID(id); err != nil {
		return err
	}
	wake := false
	defer func() {
		if wake {
			store.WakeWatch(e.Home)
		}
	}()
	lk, err := lockFor(e, id, by, "")
	if err != nil {
		return stopped(e, id, err)
	}
	defer lk.Unlock()
	t, err := loadLocked(e, id)
	if err != nil {
		return err
	}
	if err := t.pinned(name, pin); err != nil {
		return err
	}
	if err := t.restart(ctx, e, name, fresh, harn, nil, nil, nil); err != nil {
		return err
	}
	wake = true
	return nil
}

// restart is Restart of seat name of t, whose flock the caller holds. With ad, the seat takes
// over the session ad.Session, a conversation munsu adopt found in a pane it did not launch.
// before, when set, runs once the restart is admitted and before anything is killed; its error
// takes the admission back. rw, when set, is the proven copy the killed seat goes on in.
func (t *Task) restart(ctx context.Context, e Env, name string, fresh bool, harn string, ad *Adoption, before func() error, rw *taskdir.Rewind) error {
	roleName, r, err := t.role(name)
	if err != nil {
		return err
	}
	var iso bool
	if harn != "" && r.NeedsIsolation() && slices.Contains(r.Harness, harn) {
		a, err := harness.Load(harn, e.Home.Harnesses())
		if err != nil {
			return err
		}
		iso = a.Isolates()
	}
	switch {
	case harn != "" && len(r.Harness) == 1 && r.Harness[0] != harn:
		return &refusal.Refusal{Why: fmt.Sprintf("harness %s is not in role %s's list %v: this task runs that role on %s alone, the harness its layout or its start gave it, and a task keeps its layout", harn, roleName, []string(r.Harness), r.Harness[0]), Step: fmt.Sprintf("to switch, list both in role %s's harness with %s", roleName, t.layoutEdit())}
	case harn != "" && !slices.Contains(r.Harness, harn):
		return &refusal.Refusal{Why: fmt.Sprintf("harness %s is not in role %s's list %v", harn, roleName, []string(r.Harness)), Step: "pick one of them"}
	case harn != "" && r.NeedsIsolation() && !iso:
		needs := fmt.Sprintf("%s seat %s", r.Access, name)
		if r.Headless && r.Access == layout.AccessWrite {
			needs = "headless writer " + name
		}
		return &refusal.Refusal{Why: fmt.Sprintf("harness %s cannot isolate, which %s needs", harn, needs), Step: fmt.Sprintf("pick an isolate harness from %v", []string(r.Harness))}
	}
	if err := t.revivable(e, name); err != nil {
		return err
	}
	s, err := t.seat(name)
	if err != nil {
		return err
	}
	// Another conversation, or another harness, takes the place of a copy not yet made, one that
	// cannot be read included.
	replaced := fresh || ad != nil || harn != "" && harn != s.Harness
	if copied, err := t.settleCopy(e, name, s); err != nil && !replaced {
		return err
	} else if copied {
		s.Ran = true
	}
	if replaced {
		if s.Forking() {
			s.Fork.Conversation, s.Session = taskdir.ForkDropped, ""
		}
		if r := s.Rewinding(); r != nil {
			r.Conversation, s.Session = taskdir.ForkDropped, ""
		}
	}
	if ad != nil {
		s.Session, s.Ran, s.Adopted = ad.Session, true, ad.provenance()
	}
	if s.Forking() {
		if err := t.forkable(e, s.Fork); err != nil {
			return refusal.Lead("seat "+t.tag(name)+" forks "+s.Fork.From()+": ", err, "")
		}
	}
	if s.Rewinding() != nil {
		if err := t.rewindable(e, name, s); err != nil {
			return err
		}
	}
	// A resume refusal comes before the kill.
	sp := t.harnessSpawn(name, s)
	_, ierr := t.ident(name)
	sp.Resume = !s.Forking() && s.Rewinding() == nil && t.shouldResume(s, ierr == nil, fresh)
	if sp.Resume {
		a, err := harness.Load(cmp.Or(harn, s.Harness), e.Home.Harnesses())
		if err == nil {
			err = a.Resumable(sp)
		}
		if err != nil {
			return t.resumeErr(name, err)
		}
	}
	host, err := e.PaneHost(t, !r.Headless)
	if err != nil {
		return err
	}
	admitted := maps.Clone(t.Admitted)
	if err := t.admitRestart(e, name); err != nil {
		return err
	}
	release, err := t.markSpawning(name)
	if err != nil {
		if before != nil {
			t.Admitted = admitted
			err = errors.Join(err, t.save())
		}
		return err
	}
	defer release()
	if before != nil {
		if err := before(); err != nil {
			t.Admitted = admitted
			return errors.Join(err, t.save())
		}
	}
	// Read before the kill, on which a harness may still report its cut turn done.
	// A headless run's result is read once it is dead.
	if !r.Headless {
		t.cut = map[string]openTurn{name: t.openTurn(e, name, s)}
	}
	if err := t.Kill(e, host, name); err != nil {
		return err
	}
	s.Harness, s.Retired = cmp.Or(harn, s.Harness), false
	s.ClearAttention()
	if fresh {
		s.Session = ""
	}
	write := t.dir.WriteYAMLNoSync
	if rw != nil {
		// The one record that names the conversation the seat left, so it is synced.
		s.Session, s.Ran, s.Adopted, s.Rewinds, write = rw.Session, true, nil, append(s.Rewinds, *rw), t.dir.WriteYAML
	}
	if err := write(t.SeatDir(name).SeatYAML(), s); err != nil {
		return err
	}
	if err := t.spawn(ctx, e, host, name, false, false); err != nil {
		return fmt.Errorf("%w\nfix it, then run munsu restart %s/%s", spawnErr(name, err), t.ID, name)
	}
	t.revived(host, name)
	return nil
}
