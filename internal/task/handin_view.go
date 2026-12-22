package task

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// HandInDiffCap bounds the diff text HandIn reads from git and returns.
const HandInDiffCap = 512 << 10

// HandInView is one hand-in of a task as the lead reads it: the change from the task's base to
// Sha as git diff prints it, cut at HandInDiffCap with Cut saying so, and the required-checks
// record munsu wrote for Sha, nil when none is recorded. Rounds are the review rounds on Sha, and
// HandedIn whether Sha is the latest hand-in the watcher took.
type HandInView struct {
	ID, UUID, Base, Sha string
	Live                bool
	Rounds              []taskdir.Round
	HandedIn            bool
	Diff, Cut           string
	Checks              *taskdir.CheckRecord
	// ChecksUnreadable is why checks/<sha>.yaml is there but cannot be read.
	ChecksUnreadable string
	Evidence         EvidenceReport
}

// HandIn reads hand-in sha of task id, live or its latest stopped record, or with uuid set the
// run of that uuid, live or stopped: sha must be a full sha that a review round of the task is
// on or that the watcher took as its hand-in. It only reads the task dir and the project's repo.
func HandIn(ctx context.Context, e Env, id, uuid, sha string) (HandInView, error) {
	t, v, err := handInRecords(e, id, uuid, sha)
	if err != nil {
		return HandInView{}, err
	}
	if !taskdir.ValidSHA(t.BaseSha) {
		return HandInView{}, &refusal.Refusal{Why: fmt.Sprintf("task %s records no base sha, so its change has nothing to diff from", t.ID), Step: "munsu doctor names the step"}
	}
	var proj config.Project
	if e.Config != nil {
		proj = e.Config.Projects[t.Project]
	}
	if proj.Path == "" {
		return HandInView{}, &refusal.Refusal{Why: fmt.Sprintf("project %s has no path in config.yaml, so munsu cannot read the diff of %s", t.Project, sha), Step: "set the project path with " + EditConfig}
	}
	primary, err := t.primary(e)
	if err != nil {
		return HandInView{}, err
	}
	g := e.Git(primary, proj.CacheEnv)
	for _, c := range []string{t.BaseSha, sha} {
		if _, err := g.Run(ctx, "cat-file", "-e", c+"^{commit}"); err != nil {
			return HandInView{}, &refusal.Refusal{Why: fmt.Sprintf("commit %s is not in project %s's repository (%s)", c, t.Project, primary), Step: "fetch it into the primary repository, then open the hand-in again", Cause: err}
		}
	}
	// git stops once the diff passes the cap, so its whole size is not known.
	out, cut, err := g.RunLimit(ctx, HandInDiffCap, "diff", "--patch-with-stat", "--no-ext-diff", "--no-textconv", "--no-color", t.BaseSha, sha)
	if err != nil {
		return HandInView{}, err
	}
	if v.Diff = out; cut {
		v.Diff = strings.ToValidUTF8(cutLines(out, HandInDiffCap), "")
		v.Cut = fmt.Sprintf("%s of a diff over %d KiB; git diff %s %s shows all of it", CutAt(HandInDiffCap), HandInDiffCap>>10, t.BaseSha, sha)
	}
	return v, nil
}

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
