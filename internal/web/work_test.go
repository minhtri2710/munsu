package web

import (
	"slices"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/plan"
	"github.com/minhtri2710/munsu/internal/snapshot"
)

// TestBoard: a run's steps stand on its board as finished, now or to come, each after what it waits on,
// with why, and what an agent reported is one redacted line. A run with every step settled well waits on
// the Human for its result.
func TestBoard(t *testing.T) {
	const key = "ghp_0123456789abcdefghij"
	sha := strings.Repeat("c", 40)
	step := func(id string, st formula.State, needs ...string) formula.RunStep {
		return formula.RunStep{Step: formula.Step{ID: id, Needs: needs}, State: st}
	}
	gate := func(id string, kind formula.Kind, st formula.State, o formula.Outcome, sha string) formula.RunStep {
		return formula.RunStep{Step: formula.Step{ID: id, Kind: kind, Of: "build"}, State: st, Outcome: o, Sha: sha, Task: "build.1"}
	}
	with := func(s formula.RunStep, f func(*formula.RunStep)) formula.RunStep { f(&s); return s }
	why := func(text string) func(*formula.RunStep) { return func(s *formula.RunStep) { s.Error = text } }
	const done, now, next = formula.StateDone, formula.StateRunning, formula.StateWaiting
	for _, c := range []struct {
		name  string
		steps []formula.RunStep
		want  []string
		waits bool
	}{
		{"one after another, written in any order", []formula.RunStep{step("ship", next, "test"), step("test", now, "build"), step("build", done)},
			[]string{"build done done", "test now running <build", "ship next not started <test"}, false},
		{"parallel steps that join", []formula.RunStep{step("a", done), step("b", now, "a"), step("c", now, "a"), step("d", formula.StatePending, "a"), step("e", next, "b", "c", "d")},
			[]string{"a done done", "b now running <a", "c now running <a", "d next queued <a", "e next not started <b,c,d"}, false},
		{"a failure and what it blocks", []formula.RunStep{with(step("a", formula.StateFailed), why("exit 1 "+key)), with(step("b", formula.StateBlocked, "a"), why("a failed")), step("c", now)},
			[]string{"a done failed !exit 1 [redacted]", "c now running", "b next blocked <a !a failed"}, false},
		{"a merge that does not go", []formula.RunStep{with(step("a", formula.StateHeld), why("it\nconflicts on "+sha))},
			[]string{"a now needs you !it conflicts on ccccccc"}, true},
		{"a hand-in munsu merges", []formula.RunStep{with(step("build", now), func(s *formula.RunStep) {
			s.Attempts = []formula.Attempt{{UUID: "u"}}
			s.Integration = &formula.Integration{UUID: "u", State: formula.Checking}
		})}, []string{"build now running .its hand-in: running the required checks"}, false},
		{"a repair", []formula.RunStep{with(step("build", now), func(s *formula.RunStep) {
			s.Repairing = &formula.RepairStatus{Used: 1, Max: 2, State: formula.RepairRunning}
		})},
			[]string{"build now running .repair: 1 of 2 used, running"}, false},
		{"a gate with nothing to judge", []formula.RunStep{gate("rv", formula.KindReview, now, "", ""), step("build", now)},
			[]string{"build now running", "rv next not started <build"}, false},
		{"a verdict on a step that may hand in again", []formula.RunStep{gate("rv", formula.KindReview, done, formula.OutcomePass, sha), step("build", now)},
			[]string{"build now running", "rv now pass <build"}, false},
		{"a decision", []formula.RunStep{step("build", now), gate("go", formula.KindApproval, now, "", sha)},
			[]string{"build now running", "go now awaiting you <build !step go of a workflow awaits your decision on ccccccc"}, true},
		{"a branch not taken", []formula.RunStep{step("build", done), gate("rv", formula.KindReview, done, formula.OutcomePass, sha),
			with(step("fix", formula.StateSkipped, "rv"), func(s *formula.RunStep) {
				s.When = &formula.When{Step: "rv", Outcome: formula.OutcomeFail}
				s.Error = "rv ended pass, not fail"
			})},
			[]string{"build done done", "rv done pass <build", "fix done skipped <rv .rv ended pass, not fail"}, true},
		{"work a gate refused", []formula.RunStep{with(step("build", formula.StateDropped), func(s *formula.RunStep) { s.Dropped, s.Error = &formula.Dropped{}, "rv ended fail" })},
			[]string{"build done dropped .rv ended fail"}, true},
		{"and whose task does not stop", []formula.RunStep{with(step("build", formula.StateDropped), func(s *formula.RunStep) { s.Dropped, s.Error = &formula.Dropped{Error: "dirty"}, "dirty" })},
			[]string{"build now dropped !dirty"}, true},
		{"any need is enough", []formula.RunStep{step("a", now), step("b", done), with(step("c", done, "a", "b"), func(s *formula.RunStep) { s.Join = formula.JoinAny })},
			[]string{"b done done", "c done done <a,b", "a now running"}, false},
	} {
		r, waits := chatRunOf(&formula.Run{ID: "r", Formula: "f", Steps: c.steps}, "")
		var got []string
		for _, s := range r.Steps {
			row := s.ID + " " + s.Part + " " + s.State
			if len(s.Needs) > 0 {
				row += " <" + strings.Join(s.Needs, ",")
			}
			for _, l := range s.Lines {
				row += map[bool]string{true: " !", false: " ."}[l.Warn] + l.Text
			}
			got = append(got, row)
		}
		if !slices.Equal(got, c.want) || waits != c.waits {
			t.Errorf("%s: %q, waits %v, want %q, %v", c.name, got, waits, c.want, c.waits)
		}
	}

	for _, c := range []struct {
		s    formula.Step
		want string
	}{
		{formula.Step{}, ""},
		{formula.Step{Needs: []string{"a", "b"}}, "after a, b"},
		{formula.Step{Needs: []string{"a", "b"}, Join: formula.JoinAny}, "after any of a, b"},
		{formula.Step{Kind: formula.KindReview, Of: "a", Needs: []string{"b"}}, "judges a, after b"},
		{formula.Step{Needs: []string{"rv"}, When: &formula.When{Step: "rv", Outcome: formula.OutcomeFail}}, "if rv ends fail"},
	} {
		if got := afterOf(c.s); got != c.want {
			t.Errorf("%+v: %q, want %q", c.s, got, c.want)
		}
	}

	half := 50
	for _, c := range []struct {
		status  string
		percent *int
		want    string
	}{{"", nil, ""}, {"reads \x1b[31m" + key, nil, "reads [redacted]"}, {"tests", &half, "tests · 50%"}, {"", &half, "50%"}} {
		if got := treeSeatOf(snapshot.Task{}, snapshot.Seat{Status: c.status, Percent: c.percent}, func(string) bool { return false }).Said; got != c.want {
			t.Errorf("status %q: %q, want %q", c.status, got, c.want)
		}
	}
}

// TestPlanWaves: a plan's card says what a step waits on where its wave alone would mislead.
func TestPlanWaves(t *testing.T) {
	d := formula.Definition{Plan: &formula.Plan{}, Steps: []formula.Step{{ID: "a"}, {ID: "b"}, {ID: "both", Needs: []string{"b", "a"}}, {ID: "one", Needs: []string{"a"}},
		{ID: "any", Needs: []string{"both", "one"}, Join: formula.JoinAny}, {ID: "rv", Kind: formula.KindReview, Of: "both", Needs: []string{"one"}}}}
	var got []string
	for _, w := range planOf(plan.Proposal{Plan: d}, plan.Waiting).Waves {
		row := ""
		for _, s := range w.Steps {
			row += s.ID + "(" + s.After + ") "
		}
		got = append(got, row)
	}
	if want := []string{"a() b() ", "both() one(after a) ", "rv(judges both, after one) ", "any(after any of both, one) "}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}
