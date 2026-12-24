package task

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// blockedChecks bounds the check names a Blocked lists.
const blockedChecks = 8

// Blocked is a hand-in munsu did not take because required checks failed on it, and each
// failed check with its exit code.
type Blocked struct {
	Sha    string   `json:"sha"`
	Checks []string `json:"checks"`
}

// Why is one line saying so.
func (b Blocked) Why() string {
	return fmt.Sprintf("hand-in %.7s is blocked by required checks: %s", b.Sha, strings.Join(b.Checks, ", "))
}

// BlockedHandin is the hand-in required checks hold back for run uuid of live task id, nil when
// there is none: the last hand-in the watcher answered was refused, its sha's gate still fails
// for this run, and no round opened and no hand-in was taken since.
func BlockedHandin(e Env, id, uuid string) (*Blocked, error) {
	t, err := Load(e, id)
	if errors.As(err, new(*store.NoTask)) {
		return nil, nil
	}
	if err != nil || t.UUID != uuid || t.HandinSeat() == "" {
		return nil, err
	}
	last, at, err := t.lastAnswer(t.HandinSeat())
	if err != nil || !strings.HasPrefix(last.Result, "refused:") || !taskdir.ValidSHA(last.Sha) {
		return nil, err
	}
	if t.Gate(e, last.Sha).State != GateFailed {
		return nil, nil
	}
	events, err := t.dir.ReadEvents(0)
	if err != nil {
		return nil, err
	}
	for _, ev := range events {
		if (ev.Kind == taskdir.EventRoundOpened || ev.Kind == taskdir.EventHandinUnreviewed) && ev.Time.After(at) {
			return nil, nil
		}
	}
	rec, err := t.dir.ReadChecks(last.Sha)
	if err != nil {
		return nil, err
	}
	b := &Blocked{Sha: last.Sha}
	for _, r := range rec.Results {
		if !r.OK && len(b.Checks) < blockedChecks {
			b.Checks = append(b.Checks, fmt.Sprintf("%s (exit %d)", r.Name, r.ExitCode))
		}
	}
	return b, nil
}

// lastAnswer is the hand-in of seat the watcher answered last, and when; a zero Answer for none.
func (t *Task) lastAnswer(seat string) (taskdir.Answer, time.Time, error) {
	var a taskdir.Answer
	var at time.Time
	rt, err := t.dir.Root()
	if err != nil {
		return a, at, err
	}
	defer rt.Close()
	dir := t.SeatDir(seat).AnsweredHandin()
	rel, err := filepath.Rel(string(t.dir), dir)
	if err != nil {
		return a, at, err
	}
	ents, err := fs.ReadDir(rt.FS(), filepath.ToSlash(rel))
	if errors.Is(err, fs.ErrNotExist) {
		return a, at, nil
	}
	if err != nil {
		return a, at, err
	}
	name := ""
	for _, d := range ents {
		if fi, err := d.Info(); err == nil && fi.Mode().IsRegular() && fi.ModTime().After(at) {
			name, at = d.Name(), fi.ModTime()
		}
	}
	if name == "" {
		return a, at, nil
	}
	data, err := t.dir.ReadFile(filepath.Join(dir, name), 1<<20)
	if err == nil {
		err = store.DecodeYAML(data, &a)
	}
	return a, at, err
}
