package task

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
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
	for _, hook := range []string{"notice", "delivery"} {
		f.fakePlugin("example-"+hook, "hooks: ["+hook+"]", nil)
		tk.Plugins = f.e.Plugins.Active(tk.Project)
		noErr(t, tk.save())
		report, err := HandInEvidence(f.e, tk.ID, tk.UUID, handed)
		noErr(t, err)
		if slices.Contains(report.Partial, "no delivery recorded for this SHA") != (hook == "delivery") {
			t.Errorf("%s: %v", hook, report.Partial)
		}
	}
	if _, err := HandInEvidence(f.e, tk.ID, NewUUID(), handed); err == nil {
		t.Fatal("stale task UUID accepted")
	}
}

func TestFindingFollowUp(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.mustStart("evidence")
	first := strings.Repeat("a", 40)
	var key string
	for i, row := range []struct {
		out         taskdir.Outcome
		verdict     taskdir.Verdict
		body, state string
	}{
		{taskdir.RoundFail, taskdir.VerdictFail, "FINDING F1: a.go:1 lock", "unresolved"},
		{taskdir.RoundFail, taskdir.VerdictFail, "[F1] a.go:5 lock moved", "unresolved"},
		{taskdir.RoundFail, taskdir.VerdictFail, "[F1] b.go:5 retry", "unknown"},
		{taskdir.RoundStalled, taskdir.VerdictAbsent, "", "unknown"},
		{taskdir.RoundPass, taskdir.VerdictPass, "", "resolved"},
	} {
		n := i + 1
		sha := strings.Repeat(string(rune('a'+i)), 40)
		noErr(t, tk.dir.AppendRounds(taskdir.Round{N: n, Sha: sha, Outcome: taskdir.RoundOpen}, taskdir.Round{N: n, Sha: sha, Outcome: row.out}))
		for j, name := range tk.Readers(n) {
			d := tk.SeatDir(name)
			noErr(t, tk.dir.Mkdir(d.Files()))
			m := taskdir.Mark{Verdict: row.verdict, Rest: "q"}
			if j > 0 && i > 0 {
				m.Verdict = taskdir.VerdictPass
			}
			noErr(t, d.WriteMark(m))
			noErr(t, tk.dir.WriteFile(d.Body("q"), []byte(row.body), 0o600))
		}
		report, err := HandInEvidence(f.e, tk.ID, tk.UUID, first)
		noErr(t, err)
		item := report.Reviews[0].Findings[0]
		if i == 0 {
			key = item.Key
			if key == report.Reviews[1].Findings[0].Key {
				t.Fatal("different reviewers share a key")
			}
		}
		if item.Key != key || item.State != row.state || i != 0 && item.FollowUp != n || i == 1 && report.Reviews[1].Findings[0].State != "unknown" {
			t.Fatalf("round %d: %+v", n, report)
		}
		// The absent latest round leaves the follow-up unknown, so its gap names its own SHA.
		if got := strings.Join(report.Partial, " "); i == 3 && !strings.Contains(got, "reviewer-1.r4: ABSENT (round 4 on "+sha+")") {
			t.Errorf("latest round gap: %q", got)
		}
	}
	// An unstructured FAIL, a PASS from both, then an absent latest round: each gap
	// stays with its own SHA unless a finding on the asked one depends on it.
	for i, row := range []struct {
		sha     string
		out     taskdir.Outcome
		verdict taskdir.Verdict
		body    string
	}{
		{"f", taskdir.RoundFail, taskdir.VerdictFail, "no finding line"},
		{"0", taskdir.RoundPass, taskdir.VerdictPass, ""},
		{"1", taskdir.RoundStalled, taskdir.VerdictAbsent, ""},
	} {
		n, sha := 6+i, strings.Repeat(row.sha, 40)
		noErr(t, tk.dir.AppendRounds(taskdir.Round{N: n, Sha: sha, Outcome: taskdir.RoundOpen}, taskdir.Round{N: n, Sha: sha, Outcome: row.out}))
		for _, name := range tk.Readers(n) {
			d := tk.SeatDir(name)
			noErr(t, tk.dir.Mkdir(d.Files()))
			noErr(t, d.WriteMark(taskdir.Mark{Verdict: row.verdict, Rest: "q"}))
			noErr(t, tk.dir.WriteFile(d.Body("q"), []byte(row.body), 0o600))
		}
	}
	for sha, gap := range map[string]string{"f": "reviewer-1.r6: unstructured FAIL", "0": ""} {
		report, err := HandInEvidence(f.e, tk.ID, tk.UUID, strings.Repeat(sha, 40))
		noErr(t, err)
		if got := strings.Join(report.Partial, " "); gap != "" && !strings.Contains(got, gap) || gap == "" && strings.Contains(got, "reviewer-") {
			t.Errorf("gaps at %s: %q", sha, got)
		}
	}
	noErr(t, IndexDone(f.e, "evidence.100"))
	noErr(t, os.Rename(string(tk.dir), f.e.Home.Done("evidence.100")))
	newRun := *tk
	newRun.UUID = NewUUID()
	noErr(t, os.MkdirAll(string(tk.dir), 0o700))
	noErr(t, os.WriteFile(tk.dir.LayoutYAML(), []byte(duo), 0o600))
	noErr(t, newRun.TakeHandin(f.e, first))
	newRun.Plugins = []string{"delivery", "other"}
	noErr(t, newRun.save())
	noErr(t, newRun.dir.Mkdir(filepath.Dir(newRun.dir.Delivery("delivery"))))
	noErr(t, newRun.dir.WriteYAML(newRun.dir.Delivery("delivery"), delivery{SHA: first, Uncertain: true}))
	noErr(t, newRun.dir.WriteYAML(newRun.dir.Delivery("other"), delivery{SHA: strings.Repeat("b", 40), Complete: true}))
	current, err := HandInEvidence(f.e, tk.ID, "", first)
	noErr(t, err)
	old, err := HandInEvidence(f.e, tk.ID, tk.UUID, first)
	noErr(t, err)
	if current.UUID != newRun.UUID || len(current.Reviews) != 0 || len(current.Deliveries) != 1 || !current.Deliveries[0].Uncertain || old.UUID != tk.UUID || len(old.Reviews) != 2 || len(old.Deliveries) != 0 {
		t.Fatalf("reused ID: %+v, %+v", current, old)
	}
}
