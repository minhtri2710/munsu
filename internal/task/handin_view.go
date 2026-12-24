package task

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// HandInDiffCap bounds the diff text read from git for one file of a hand-in.
const HandInDiffCap = 512 << 10

// HandInView is the records of one hand-in of a task: Checks is the required-checks record munsu
// wrote for Sha, nil when none is recorded, Rounds the review rounds on Sha, and HandedIn
// whether Sha is the latest hand-in the watcher took.
type HandInView struct {
	ID, UUID, Base, Sha string
	Live                bool
	Rounds              []taskdir.Round
	HandedIn            bool
	Checks              *taskdir.CheckRecord
	// ChecksUnreadable is why checks/<sha>.yaml is there but cannot be read.
	ChecksUnreadable string
	Evidence         EvidenceReport
}

// handInRecords reads the records of hand-in sha of task id, live or its latest stopped run, or
// with uuid set the run of that uuid: sha must be a full sha that a review round of the task is
// on or that the watcher took as its hand-in. It only reads the task dir.
func handInRecords(e Env, id, uuid, sha string) (*Task, HandInView, error) {
	if !taskdir.ValidSHA(sha) {
		return nil, HandInView{}, &refusal.Refusal{Why: fmt.Sprintf("%q is not a full 40-hex commit sha", sha), Step: "open a hand-in from the task page"}
	}
	var t *Task
	var err error
	if uuid != "" {
		t, err = LoadAs(e, id, uuid)
	} else if t, err = Load(e, id); errors.As(err, new(*store.NoTask)) {
		if r, _ := Stopped(e, id); r != nil {
			t, err = r.Task, nil
		}
	}
	if err != nil {
		return nil, HandInView{}, err
	}
	live := t.dir == placeOf(e.Home, id).dir
	rs, err := t.dir.Rounds()
	if err != nil {
		return nil, HandInView{}, err
	}
	handed, err := t.HandedIn()
	if err != nil {
		return nil, HandInView{}, err
	}
	v := HandInView{ID: t.ID, UUID: t.UUID, Base: t.BaseSha, Sha: sha, Live: live, HandedIn: handed == sha}
	var shas []string
	for _, r := range rs {
		if r.Sha == sha {
			v.Rounds = append(v.Rounds, r)
		}
		if !slices.Contains(shas, r.Sha) {
			shas = append(shas, r.Sha)
		}
	}
	if handed != "" && !slices.Contains(shas, handed) {
		shas = append(shas, handed)
	}
	if !v.HandedIn && len(v.Rounds) == 0 {
		step := "it has no hand-in yet; one shows on its page once its hand-in seat runs munsu done"
		if len(shas) > 0 {
			step = "open one of its hand-ins: " + strings.Join(shas, ", ")
		}
		return nil, HandInView{}, &refusal.Refusal{Why: fmt.Sprintf("%s is not a hand-in of task %s", sha, t.ID), Step: step}
	}
	rec, err := t.dir.ReadChecks(sha)
	switch {
	case err == nil:
		v.Checks = &rec
	case !errors.Is(err, fs.ErrNotExist):
		v.ChecksUnreadable = err.Error()
	}
	v.Evidence = t.evidence(e, v, rs)
	if live {
		current, err := Load(e, id)
		if err != nil {
			return nil, HandInView{}, err
		}
		if current.UUID != v.UUID {
			return nil, HandInView{}, store.Missing(id)
		}
	}
	return t, v, nil
}

// cutLines is the whole lines of s within its first n bytes, or those n bytes when its first
// line is longer.
func cutLines(s string, n int) string {
	s = s[:n]
	if i := strings.LastIndexByte(s, '\n'); i > 0 {
		s = s[:i]
	}
	return s
}
