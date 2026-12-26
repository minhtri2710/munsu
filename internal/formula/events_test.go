package formula

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// told is what the lead's inbox holds of the run, a message each, without its first and last line.
func (m *mergeRig) told() (out []string) {
	m.Helper()
	msgs, err := task.Inbox(m.e, "", "", true, true)
	noErr(m, err)
	for _, msg := range msgs {
		if msg.Task != m.id {
			continue
		}
		body, ok := strings.CutPrefix(msg.Text, "[notice from munsu]\nformula run "+m.id+"\n")
		body, last := strings.CutSuffix(body, "\nread it with: munsu formula status "+m.id)
		if !ok || !last {
			m.Fatalf("message %q", msg.Text)
		}
		out = append(out, body)
	}
	return out
}

func (m *mergeRig) wantTold(want ...string) {
	m.Helper()
	m.pump()
	if got := m.told(); !slices.Equal(got, want) {
		m.Fatalf("told %q\nwant %q", got, want)
	}
}

// TestTell: each thing the lead must act on is told once, however many passes see it, several in
// one pass as one message, in munsu's words alone; one that comes back after a retry is told again.
func TestTell(t *testing.T) {
	t.Parallel()
	t.Run("held, twice, then awaiting", func(t *testing.T) {
		t.Parallel()
		m := newMerge(t, nil, "  - {id: a, brief: a}\n  - {id: b, brief: b}\n")
		m.wantTold()
		m.deliver("a", "a.txt", "a\n")
		sha := m.handIn("b", "b.txt", "b\n")
		noErr(t, os.WriteFile(filepath.Join(m.tree("b"), "dirty.txt"), []byte("x"), 0o600))
		m.round("b", sha, taskdir.RoundPass)
		m.pump()
		m.want("b", StateHeld, "uncommitted changes")
		held := "step b held, attempt 1 at " + sha
		m.wantTold(held)
		if at := m.run().ResultTold(); !at.IsZero() {
			t.Fatalf("a run with no result was told of one at %s", at)
		}
		_, err := Retry(m.e, m.id, "b", "", "")
		noErr(t, err)
		m.wantTold(held, held)
		_, err = task.Stop(t.Context(), m.e, m.step("b").Task, task.StopOpts{Discard: true})
		noErr(t, err)
		m.wantTold(held, held, "step b failed, attempt 1\nthe run ended failed")
		_, err = Retry(m.e, m.id, "b", "", "")
		noErr(t, err)
		m.pump()
		m.deliver("b", "b.txt", "b\n")
		m.wantTold(held, held, "step b failed, attempt 1\nthe run ended failed", "the run is awaiting your approval of "+m.tip())
		at := m.run().ResultTold()
		if at.IsZero() {
			t.Fatal("a result that was told has no time")
		}
		noErr(t, m.approve(m.e, m.tip()))
		if now := m.run().ResultTold(); !now.Equal(at) {
			t.Fatalf("the approval moved the result from %s to %s", at, now)
		}
		if got := m.told(); len(got) != 4 {
			t.Fatalf("told of the lead's own approval: %q", got)
		}
	})
	t.Run("a failure and what it blocks, after the step's own retry", func(t *testing.T) {
		t.Parallel()
		m := newMerge(t, nil, "  - {id: a, retry: 1, brief: a}\n  - {id: b, needs: [a], brief: b}\n")
		for range 2 {
			m.wantTold()
			_, err := task.Stop(t.Context(), m.e, m.step("a").Task, task.StopOpts{Keep: true, By: task.StopCouncil})
			noErr(t, err)
		}
		m.pump()
		if got := m.told(); len(got) != 1 || !strings.HasPrefix(got[0], "step a failed, attempt 2\nstep b blocked") || !strings.HasSuffix(got[0], "\nthe run ended failed") {
			t.Fatalf("told %q", got)
		}
	})
	t.Run("dropped", func(t *testing.T) {
		t.Parallel()
		m := newMerge(t, nil, reviewed)
		sha := m.handIn("a", "a.txt", "a\n")
		m.round("a", sha, taskdir.RoundFail)
		m.wantTold("step a dropped at " + sha)
		m.deliver("fix", "fix.txt", "fix\n")
		for _, s := range m.run().Steps {
			if s.State == StateRunning && s.kind() == KindTask {
				m.deliver(s.ID, s.ID+".txt", "x\n")
			}
		}
		// What still stands is not told again with what is new.
		m.wantTold("step a dropped at "+sha, "the run is awaiting your approval of "+m.tip())
	})
	t.Run("a decision", func(t *testing.T) {
		t.Parallel()
		m := newMerge(t, nil, "  - {id: a, brief: a}\n  - {id: go, kind: approval, of: a}\n")
		sha := m.handIn("a", "a.txt", "a\n")
		m.wantTold("step go awaits your decision on " + sha + ", revision 0")
	})
}

// TestTellKilled: a watcher that died after the message, before it recorded it or took the run off
// the active list, tells nothing twice, and the next one ends the run.
func TestTellKilled(t *testing.T) {
	m := newMerge(t, nil, "  - {id: a, brief: a}\n")
	_, err := task.Stop(t.Context(), m.e, m.step("a").Task, task.StopOpts{Discard: true})
	noErr(t, err)
	killPoint = func(p string) {
		if p == "told" {
			panic(p)
		}
	}
	func() {
		defer func() {
			killPoint = func(string) {}
			if recover() == nil {
				t.Fatal("nothing was told")
			}
		}()
		noErr(t, Advance(m.e, nil))
	}()
	if _, err := os.Lstat(m.e.Home.FormulaRuns(activeDir, m.id)); err != nil || m.run().Told.N != 0 {
		t.Fatalf("at the kill: %v, told %+v", err, m.run().Told)
	}
	m.wantTold("step a failed, attempt 1\nthe run ended failed")
	if _, err := os.Lstat(m.e.Home.FormulaRuns(activeDir, m.id)); !os.IsNotExist(err) {
		t.Fatalf("the ended run is still active: %v", err)
	}
}

// TestTellOvertaken: a hand-in or a dismissal that comes while a pass reads the run makes no news of
// what the FAIL before it blocked.
func TestTellOvertaken(t *testing.T) {
	for name, overtake := range map[string]func(m *mergeRig, sha string){
		"a new hand-in": func(m *mergeRig, _ string) { m.handIn("a", "a.txt", "second\n") },
		"a dismissal":   func(m *mergeRig, sha string) { noErr(m, m.dir("a").Lift(taskdir.Round{N: 1, Sha: sha})) },
	} {
		t.Run(name, func(t *testing.T) {
			m := newMergeIn(t, "git-worktree", "review_on_demand: true\n", nil,
				"  - {id: a, brief: a, repair: 2}\n  - {id: rv, kind: review, of: a, trigger: true}\n  - {id: ci, kind: check, of: a}\n  - {id: ship, needs: [rv], brief: b}\n  - {id: rs, kind: review, of: ship, trigger: true}\n")
			sha := m.handIn("a", "a.txt", "first\n")
			seat := m.dir("a").Seat("soldier-1")
			noErr(t, m.dir("a").Mkdir(seat.AnsweredHandin()))
			noErr(t, m.dir("a").WriteYAML(filepath.Join(seat.AnsweredHandin(), "h1"), taskdir.Answer{Handin: taskdir.Handin{Sha: sha, Gen: 1}, Result: "ok"}))
			m.round("a", sha, taskdir.RoundFail)
			pass := func() { noErr(t, Advance(m.e, func(Launch) {})) }
			pass()
			if m.want("ship", StateBlocked); m.step("a").Repairing.State == "" {
				t.Fatalf("no repair of the FAIL: %+v", m.step("a").Repairing)
			}
			t.Cleanup(func() { killPoint = func(string) {} })
			killPoint = func(p string) {
				if p == "settled" {
					killPoint = func(string) {}
					overtake(m, sha)
				}
			}
			pass()
			pass()
			if got := m.told(); len(got) > 0 {
				t.Fatalf("told %q", got)
			}
		})
	}
}

// TestMarksRepair: a repair keeps quiet of what waits on its own step alone, and of that only while
// it can still turn it.
func TestMarksRepair(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		p    RepairStatus
		want []string
	}{
		{RepairStatus{State: RepairRunning}, nil},
		{RepairStatus{State: RepairWaiting}, nil},
		{RepairStatus{State: RepairWaiting, stuck: true}, []string{"the repair of step a, attempt 1 cannot be judged", "step ship blocked", "step last blocked"}},
		{RepairStatus{State: RepairEnded}, []string{"step ship blocked", "step last blocked"}},
	} {
		r := Run{Steps: []RunStep{
			{Step: Step{ID: "a"}, Attempts: []Attempt{{N: 1}}, State: StateRunning, Repairing: &tc.p},
			{Step: Step{ID: "rv", Kind: KindReview, Of: "a"}, State: StateDone, Outcome: OutcomeFail},
			{Step: Step{ID: "ship", Needs: []string{"rv"}}, State: StateBlocked},
			{Step: Step{ID: "last", Needs: []string{"ship"}}, State: StateBlocked},
			{Step: Step{ID: "b"}, Attempts: []Attempt{{N: 2}}, State: StateFailed},
			{Step: Step{ID: "c", Needs: []string{"b"}}, State: StateBlocked},
		}}
		if got, want := r.marks(), append(tc.want, "step b failed, attempt 2", "step c blocked"); !slices.Equal(got, want) {
			t.Errorf("%+v: told %q, want %q", tc.p, got, want)
		}
	}
}

// TestRepairActing: munsu acts on a repair that is due, waits or runs, unless it waits for the lead.
func TestRepairActing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		p    *RepairStatus
		want bool
	}{
		{nil, false},
		{&RepairStatus{}, false},
		{&RepairStatus{State: RepairDue}, true},
		{&RepairStatus{State: RepairWaiting}, true},
		{&RepairStatus{State: RepairWaiting, stuck: true}, false},
		{&RepairStatus{State: RepairWaiting, onHold: true}, false},
		{&RepairStatus{State: RepairRunning}, true},
		{&RepairStatus{State: RepairEnded}, false},
		{&RepairStatus{State: RepairPassed}, false},
	} {
		if got := tc.p.Acting(); got != tc.want {
			t.Errorf("%+v: acting %v, want %v", tc.p, got, tc.want)
		}
	}
}
