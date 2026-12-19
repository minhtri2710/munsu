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
// hand-in and one that is no sha are refused.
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

	for _, c := range []struct {
		name, sha string
		refused   string
		check     func(HandInView) bool
	}{
		{"the handed-in sha shows its diff and checks", handed, "", func(v HandInView) bool {
			return v.HandedIn && v.Base == tk.BaseSha && strings.Contains(v.Diff, "work.txt | 1 +") &&
				strings.Contains(v.Diff, "+work.txt") && v.Cut == "" && v.Checks != nil && len(v.Checks.Results) == 2 &&
				v.Checks.Results[1].Output == "bad.go:1: nope" && len(v.Rounds) == 0
		}},
		{"a round's sha shows a diff cut on a line and no checks", round, "", func(v HandInView) bool {
			return !v.HandedIn && len(v.Rounds) == 1 && v.Checks == nil && strings.Contains(v.Cut, "cut at 512 KiB of a diff over 512 KiB") &&
				strings.Contains(v.Cut, "git diff "+tk.BaseSha+" "+round) &&
				len(v.Diff) <= HandInDiffCap && strings.HasSuffix(v.Diff, "0123456789abcdef")
		}},
		{"the base sha is no hand-in", tk.BaseSha, "is not a hand-in of task t1", nil},
		{"a short sha is refused", handed[:12], "not a full 40-hex commit sha", nil},
	} {
		v, err := HandIn(context.Background(), f.e, "t1", c.sha)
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
	if _, err := HandIn(context.Background(), f.e, "t1", tk.BaseSha); err == nil || !strings.Contains(err.Error(), round) || !strings.Contains(err.Error(), handed) {
		t.Errorf("refusal of a sha that is no hand-in does not name the hand-ins: %v", err)
	}
}
