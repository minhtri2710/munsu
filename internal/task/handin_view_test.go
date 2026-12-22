package task

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestHandIn reads a task's hand-ins from git and its checks record: the handed-in sha with its
// checks, a round's sha with none, and a diff past the cap cut on a line; a sha that is no
// hand-in and one that is no sha are refused, and so, failing closed, is a task with no base sha,
// a project with no path and a commit its repository lacks, each beside its valid case.
func TestHandIn(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.mustStart("t1")
	handed := f.work(tk)
	noErr(t, tk.TakeHandin(f.e, handed))
	rec := taskdir.CheckRecord{UUID: tk.UUID, Sha: handed, Results: []taskdir.CheckResult{
		{Name: "unit", Command: []string{"go", "test"}, OK: true, Output: "ok all"},
		{Name: "lint", Command: []string{"lint"}, ExitCode: 2, Output: "bad.go:1: nope"}}}
	noErr(t, tk.Dir().WriteChecks(rec))
	s, err := tk.seat(tk.HandinSeat())
	noErr(t, err)
	big := strings.Repeat("0123456789abcdef\n", HandInDiffCap/17+64)
	noErr(t, os.WriteFile(filepath.Join(s.Tree.Path, "big.txt"), []byte(big), 0o600))
	git(t, s.Tree.Path, "add", "big.txt")
	git(t, s.Tree.Path, "commit", "-q", "-m", "big")
	round := git(t, s.Tree.Path, "rev-parse", "HEAD")
	noErr(t, tk.Dir().AppendRounds(taskdir.Round{N: 1, Sha: round, Outcome: taskdir.RoundOpen}))

	// set changes what HandIn reads for one row and returns what puts it back.
	noBase := func() func() {
		base := tk.BaseSha
		tk.BaseSha = ""
		noErr(t, tk.save())
		return func() { tk.BaseSha = base; noErr(t, tk.save()) }
	}
	noPath := func() func() {
		p := f.e.Config.Projects["p"]
		q := p
		q.Path = ""
		f.e.Config.Projects["p"] = q
		return func() { f.e.Config.Projects["p"] = p }
	}
	ok := func(v HandInView) bool { return v.HandedIn && v.Base == tk.BaseSha }
	missing := strings.Repeat("e", 40)
	noErr(t, tk.dir.AppendRounds(taskdir.Round{N: 2, Sha: missing, Outcome: taskdir.RoundOpen}))
	for _, c := range []struct {
		name, sha string
		refused   string
		check     func(HandInView) bool
		set       func() func()
	}{
		{"the handed-in sha shows its diff and checks", handed, "", func(v HandInView) bool {
			return v.HandedIn && v.Base == tk.BaseSha && strings.Contains(v.Diff, "work.txt | 1 +") &&
				strings.Contains(v.Diff, "+work.txt") && v.Cut == "" && v.Checks != nil && len(v.Checks.Results) == 2 &&
				v.Checks.Results[1].Output == "bad.go:1: nope" && len(v.Rounds) == 0
		}, nil},
		{"a round's sha shows a diff cut on a line and no checks", round, "", func(v HandInView) bool {
			return !v.HandedIn && len(v.Rounds) == 1 && v.Checks == nil && strings.Contains(v.Cut, "cut at 512 KiB of a diff over 512 KiB") &&
				strings.Contains(v.Cut, "git diff "+tk.BaseSha+" "+round) &&
				len(v.Diff) <= HandInDiffCap && strings.HasSuffix(v.Diff, "0123456789abcdef")
		}, nil},
		{"the base sha is no hand-in", tk.BaseSha, "is not a hand-in of task t1", nil, nil},
		{"a short sha is refused", handed[:12], "not a full 40-hex commit sha", nil, nil},
		{"a task with no base sha", handed, "task t1 records no base sha", nil, noBase},
		{"a project with no path", handed, "project p has no path in config.yaml", nil, noPath},
		{"the task's base sha and project path, as recorded", handed, "", ok, nil},
		{"a round's commit the repository lacks", missing, "commit " + missing + " is not in project p's repository", nil, nil},
		{"a round's commit the repository holds", round, "", func(v HandInView) bool { return len(v.Rounds) == 1 }, nil},
	} {
		undo := func() {}
		if c.set != nil {
			undo = c.set()
		}
		v, err := HandIn(context.Background(), f.e, "t1", "", c.sha)
		undo()
		var rf *refusal.Refusal
		switch {
		case c.refused != "" && (!errors.As(err, &rf) || !strings.Contains(rf.Why, c.refused)):
			t.Errorf("%s: err %v, want a refusal with %q", c.name, err, c.refused)
		case c.refused == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.refused == "" && !c.check(v):
			t.Errorf("%s: view %+v", c.name, v)
		}
	}
	if _, err := HandIn(context.Background(), f.e, "t1", "", tk.BaseSha); err == nil || !strings.Contains(err.Error(), round) || !strings.Contains(err.Error(), handed) {
		t.Errorf("refusal of a sha that is no hand-in does not name the hand-ins: %v", err)
	}
}
