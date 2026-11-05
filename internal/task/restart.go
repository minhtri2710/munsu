package task

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/store"
)

// Restart kills and respawns one seat. --fresh starts a new harness session,
// and --harness picks another harness from the role's list. by is the seat of a manage
// request (lockFor), or "" for the lead's own restart.
func Restart(ctx context.Context, e Env, id, name string, fresh bool, harn, by string) error {
	if err := checkID(id); err != nil {
		return err
	}
	lk, err := lockFor(e, id, by, "")
	if err != nil {
		return stopped(e, id, err)
	}
	defer lk.Unlock()
	t, err := loadLocked(e, id)
	if err != nil {
		return err
	}
	roleName, r, err := t.role(name)
	if err != nil {
		return err
	}
	switch {
	case harn != "" && len(r.Harness) == 1 && r.Harness[0] != harn:
		return fmt.Errorf("harness %s is not in role %s's list %v: this task runs that role on %s alone, the harness its layout or its start gave it, and a task keeps its layout; to switch, list both in role %[2]s's harness with %[5]s", harn, roleName, []string(r.Harness), r.Harness[0], t.layoutEdit())
	case harn != "" && !slices.Contains(r.Harness, harn):
		return fmt.Errorf("harness %s is not in role %s's list %v; pick one of them", harn, roleName, []string(r.Harness))
	case harn != "" && r.Access != "write" && !isolates(e, harn):
		return fmt.Errorf("harness %s cannot isolate, which %s seat %s needs; pick an isolate harness from %v", harn, r.Access, name, []string(r.Harness))
	}
	if err := t.restartable(name); err != nil {
		return err
	}
	s, err := t.seat(name)
	if err != nil {
		return err
	}
	// A resume refusal comes before the kill.
	sp := t.harnessSpawn(name, s)
	_, ierr := t.ident(name)
	sp.Resume = !fresh && ierr == nil && s.Session != ""
	if sp.Resume {
		a, err := harness.Load(cmp.Or(harn, s.Harness), e.Home.Path("harnesses"))
		if err == nil {
			err = a.Resumable(sp)
		}
		if err != nil {
			return t.resumeErr(name, err)
		}
	}
	host, err := e.Host(t.Host)
	if err != nil {
		return err
	}
	if err := t.Kill(e, host, name); err != nil {
		return err
	}
	s.Harness, s.Attention, s.AttentionAt, s.AttentionHash, s.Retired = cmp.Or(harn, s.Harness), "", time.Time{}, "", false
	if fresh {
		s.Session = ""
	}
	if err := store.WriteYAML(t.SeatDir(name).SeatYAML(), s); err != nil {
		return err
	}
	if err := t.spawn(ctx, e, host, name, false); err != nil {
		return fmt.Errorf("%w\nfix it, then run munsu restart %s/%s", spawnErr(name, err), t.ID, name)
	}
	return nil
}
