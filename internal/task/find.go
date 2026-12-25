package task

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
)

// The states FindRun finds a run in.
const (
	RunLive    = "live"
	RunQueued  = "queued"
	RunFailed  = "failed" // queued, and its launch failed
	RunStopped = "stopped"
	// RunStarting is a start of the id in progress, whose run cannot be told yet.
	RunStarting = "starting"
	RunAbsent   = "absent"
)

// FoundRun is where the run of task ID with this UUID is.
type FoundRun struct {
	ID    string `json:"id"`
	UUID  string `json:"uuid"`
	State string `json:"state"`
}

var runUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ValidUUID reports whether s has the form NewUUID gives.
func ValidUUID(s string) bool { return runUUID.MatchString(s) }

// FindRun finds the run of task id with this uuid in the queue, among the live tasks and in the
// stopped records, and changes nothing. A record it cannot read may be that run, so it is an
// error, never absent. It reads in the order a run moves, so a run that moves meanwhile is not
// missed.
func FindRun(e Env, id, uuid string) (FoundRun, error) {
	r := FoundRun{ID: id, UUID: uuid}
	if err := ValidateID(id); err != nil {
		return r, err
	}
	q, err := readQueue(e.Home)
	if err != nil {
		return r, err
	}
	if i := queueIndex(q, id); i >= 0 && q[i].UUID == uuid {
		if r.State = RunQueued; q[i].Failure != "" {
			r.State = RunFailed
		}
	}
	busy, err := creating(e, id)
	if err != nil {
		return r, err
	}
	t, err := Load(e, id)
	switch {
	case t != nil && t.UUID == uuid:
		r.State = RunLive
		return r, nil
	case r.State != "":
		return r, nil
	case t == nil && !errors.As(err, new(*store.NoTask)) && !isAbandonedCreating(e, e.Home.Tasks(id)):
		return r, err
	}
	recs, err := Records(e, id)
	if err != nil {
		return r, err
	}
	var bad error
	for _, rec := range recs {
		t, err := loadAt(recordPlace(e, id, rec.Dir), id)
		if t == nil {
			bad = errors.Join(bad, err)
		} else if t.UUID == uuid {
			r.State = RunStopped
			return r, nil
		}
	}
	if bad != nil {
		return r, fmt.Errorf("a stopped record of task %s cannot be read, and it may be run %s: %w", id, uuid, bad)
	}
	if r.State = RunAbsent; busy {
		r.State = RunStarting
	}
	return r, nil
}

// creating reports whether a start of id is writing its task now, staged or at its dir. It looks
// in the order the start's dir moves, so a move between the looks is not missed.
func creating(e Env, id string) (bool, error) {
	staged, err := filepath.Glob(filepath.Join(e.Home.Tasks(), stagePrefix(id)+"*"))
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(staged, func(d string) bool { return !isAbandonedCreating(e, d) }) {
		return true, nil
	}
	e.Sys.hook(betweenCreatingLooks)
	if IsTask(e.Home, id) {
		return false, nil
	}
	return starting(e.Home, id)
}

// LiveTasks counts the live tasks max_tasks limits.
func LiveTasks(e Env) (int, error) { return countLiveTasks(e) }

// Busy is why max_load refuses new work on this host now, or "".
func Busy(e Env) string {
	err := e.headroom("")
	if r := (*refusal.Refusal)(nil); errors.As(err, &r) {
		return r.Why
	}
	return ""
}
