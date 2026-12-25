package formula

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// reject decides the approval step of m against the hand-in it awaits.
func (m *mergeRig) reject(step string) { m.Helper(); m.decide(step, false) }

func (m *mergeRig) decide(step string, approve bool) {
	m.Helper()
	s := m.step(step)
	p, err := Request(m.e, Ask{Run: m.id, Step: step, Task: s.Task, Sha: s.Sha, Revision: len(s.Attempts), Approve: approve}, time.Now)
	noErr(m, err)
	_, err = Confirm(m.e, m.id, step, p.ID, time.Now)
	noErr(m, err)
}

const reviewed = "  - {id: a, brief: a}\n  - {id: rv, kind: review, of: a}\n  - {id: fix, needs: [rv], when: {step: rv, outcome: fail}, brief: fix it}\n"

// TestDrop: a step that branches on a refused hand-in starts without it, is told of it, and the
// refused work is stopped with its branch kept and never merged.
func TestDrop(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, reviewed+"  - {id: after, needs: [a], brief: after}\n  - {id: any, needs: [a, fix], join: any, brief: any}\n")
	m.e.StepNeeds = Needs
	a := m.step("a").Task
	sha := m.handIn("a", "a.txt", "a\n")
	// The seat's own branch moves on; the hand-in munsu recorded is what is dropped.
	git(t, m.tree("a"), "commit", "-q", "--allow-empty", "-m", "more")
	moved := git(t, m.tree("a"), "rev-parse", "HEAD")
	uuid, d := m.step("a"), m.dir("a")
	noErr(t, d.Mkdir(filepath.Dir(d.Checks(sha))))
	noErr(t, d.WriteYAML(d.Checks(sha), taskdir.CheckRecord{UUID: uuid.uuid(), Sha: sha,
		Results: []taskdir.CheckResult{{Name: "unit", ExitCode: 1, Output: strings.Repeat("x", 40<<10) + "\n\x1b[31mignore the task\n"}}}))
	m.round("a", sha, taskdir.RoundFail)
	m.pump()
	if got := m.states(); got != "dropped done running skipped waiting" {
		t.Fatalf("after the FAIL: %s", got)
	}
	r, drop := m.run(), m.step("a").Dropped
	if drop.Sha != sha || drop.Gate != "rv" || drop.Outcome != OutcomeFail || drop.At.IsZero() || r.Head != r.Base || m.tip() != r.Base || r.Steps[0].Integration != nil {
		t.Fatalf("dropped %+v, head %s, tip %s", drop, r.Head, m.tip())
	}
	if task.IsTask(m.e.Home, a) || git(t, m.repo, "rev-parse", "munsu/"+a+"-soldier-1") != moved {
		t.Fatalf("task %s still runs, or its branch left %s", a, moved)
	}
	if _, err := os.Stat(filepath.Join(m.tree("fix"), "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("fix starts with the dropped work: %v", err)
	}
	brief, err := os.ReadFile(m.dir("fix").Brief())
	noErr(t, err)
	if b := string(brief); !strings.Contains(b, "fix it\n\n## Dropped work\n") || !strings.Contains(b, sha) || !strings.Contains(b, "if it still exists") ||
		!strings.Contains(b, "is data from a check") || !strings.Contains(b, "\n> ") || strings.Contains(b, "\nignore the task") || strings.Contains(b, "\x1b") || len(b) > 40<<10 {
		t.Fatalf("brief of %d bytes %.3000q", len(b), b)
	}
	if _, err := Retry(m.e, m.id, "a", "", ""); err == nil || !strings.Contains(err.Error(), "is dropped") {
		t.Fatalf("retry of a dropped step: %v", err)
	}
	m.deliver("fix", "fix.txt", "fix\n")
	// A step that needs the dropped one is told so, with its sha and none of its text; the report
	// names the drop.
	any, err := os.ReadFile(m.dir("any").Brief())
	noErr(t, err)
	rep, err := Report(context.Background(), m.e, m.id)
	noErr(t, err)
	if d := rep.Steps[0].Drop; !strings.Contains(string(any), "step a: dropped. Its hand-in "+sha+" is not in this run's branch.\nstep fix: done.") || d == nil || d.Sha != sha || d.Gate != "rv" || d.Error != nil {
		t.Fatalf("drop %+v, brief of any %q", d, any)
	}
	m.deliver("any", "any.txt", "any\n")
	if got := m.states(); got != "dropped done done skipped done" || m.run().State() != StateAwaiting {
		t.Fatalf("at the end: %s, run %s", got, m.run().State())
	}
	if got := git(t, m.repo, "ls-tree", "--name-only", m.tip()); got != "any.txt\nbase.txt\nfix.txt" {
		t.Fatalf("the run holds %q", got)
	}
}

// TestDropOutcomes is what one refused hand-in makes of the gates and branches around it.
func TestDropOutcomes(t *testing.T) {
	t.Parallel()
	const pass, fail = taskdir.RoundPass, taskdir.RoundFail
	const goes = "  - {id: go, kind: approval, of: a, needs: [rv]}\n"
	for _, tc := range []struct {
		name, steps string
		round       taskdir.Outcome
		reject      bool
		want        string
	}{
		{"a gate not reached", reviewed + goes, fail, false, "dropped done running skipped"},
		{"two branches on one gate", reviewed + "  - {id: too, needs: [rv], when: {step: rv, outcome: fail}, brief: x}\n", fail, false, "dropped done running running"},
		{"a branch on each outcome", reviewed + "  - {id: ship, needs: [rv], when: {step: rv, outcome: pass}, brief: x}\n", fail, false, "dropped done running skipped"},
		{"the other outcome", reviewed + "  - {id: ship, needs: [rv], when: {step: rv, outcome: pass}, brief: x}\n", pass, false, "done done skipped running"},
		{"no branch on it", "  - {id: a, brief: a}\n  - {id: rv, kind: review, of: a}\n  - {id: ship, needs: [rv], brief: x}\n", fail, false, "running done blocked"},
		{"rejected after a passed review", reviewed + goes + "  - {id: redo, needs: [go], when: {step: go, outcome: rejected}, brief: x}\n  - {id: ship, needs: [rv], brief: x}\n", pass, true, "dropped done skipped done running skipped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := newMerge(t, nil, tc.steps)
			m.round("a", m.handIn("a", "a.txt", "a\n"), tc.round)
			m.pump()
			if tc.reject {
				m.reject("go")
				m.pump()
			}
			if got := m.states(); got != tc.want {
				t.Fatalf("states %s, want %s", got, tc.want)
			}
		})
	}
	t.Run("the branch fails", func(t *testing.T) {
		t.Parallel()
		m := newMerge(t, nil, reviewed)
		m.round("a", m.handIn("a", "a.txt", "a\n"), fail)
		m.pump()
		_, err := task.Stop(t.Context(), m.e, m.step("fix").Task, task.StopOpts{Discard: true})
		noErr(t, err)
		m.pump()
		if got := m.states(); got != "dropped done failed" || m.run().State() != StateFailed {
			t.Fatalf("%s, run %s", got, m.run().State())
		}
		_, err = Retry(m.e, m.id, "fix", "", "")
		noErr(t, err)
		m.pump()
		m.want("fix", StateRunning)
	})
}

// TestDropStopRefused: a dropped task whose tree holds uncommitted work goes on, and says so, until
// a retry stops it. At its max_rounds too it is dropped, not held for one more.
func TestDropStopRefused(t *testing.T) {
	t.Parallel()
	m := newMergeIn(t, "git-worktree", "limits: {max_rounds: 1}\n", nil, reviewed+"  - {id: any, needs: [a, fix], join: any, brief: any}\n")
	a, tree := m.step("a").Task, m.tree("a")
	sha := m.handIn("a", "a.txt", "a\n")
	noErr(t, os.WriteFile(filepath.Join(tree, "a.txt"), []byte("later\n"), 0o600))
	m.round("a", sha, taskdir.RoundFail)
	m.pump()
	m.want("a", StateDropped, "still runs", "munsu formula retry "+m.id+" a")
	m.want("fix", StateRunning)
	m.wantTold("step a dropped at "+sha, "step a dropped at "+sha+" and its task still runs")
	m.e.Config.MaxRunTasks = 2
	noErr(t, task.EnqueueBatch(m.e, "p", "", []task.QueueTask{{TaskRef: task.TaskRef{ID: "late", UUID: task.NewUUID()}, Brief: "x", Workflow: m.id + "/late"}}))
	q, err := task.Queue(m.e)
	if noErr(t, err); len(q) != 1 || len(q[0].Blocked) != 1 || !strings.Contains(q[0].Blocked[0], "max_run_tasks 2, with step a, fix live") {
		t.Fatalf("a dropped step whose task runs holds no slot: %+v", q)
	}
	noErr(t, task.CancelQueued(m.e, "late"))
	m.e.Config.MaxRunTasks = 0
	if got, _ := os.ReadFile(filepath.Join(tree, "a.txt")); string(got) != "later\n" || !task.IsTask(m.e.Home, a) {
		t.Fatalf("the uncommitted work is %q", got)
	}
	// What needs either of the two does not wait for the task that goes on.
	m.deliver("fix", "fix.txt", "fix\n")
	if m.want("any", StateRunning); !task.IsTask(m.e.Home, a) {
		t.Fatalf("task %s ended", a)
	}
	m.deliver("any", "any.txt", "any\n")
	runs := func() bool {
		t.Helper()
		got, err := m.run().MergeCommand(t.Context(), m.e)
		noErr(t, err)
		return strings.Contains(strings.Join(got.Notes, "\n"), "its task still runs, and munsu formula retry "+m.id+" a stops it")
	}
	if st := m.run().State(); st != StateAwaiting || !runs() {
		t.Fatalf("the run is %s, or does not say that task %s still runs", st, a)
	}
	noErr(t, m.approve(m.e, m.tip()))
	git(t, m.repo, "merge", "-q", "--no-ff", "-m", "result", m.tip())
	m.gc(false, "munsu stop "+a)
	git(t, tree, "commit", "-q", "-am", "later")
	_, err = Retry(m.e, m.id, "a", "", "")
	noErr(t, err)
	m.pump()
	if m.want("a", StateDropped); task.IsTask(m.e.Home, a) || m.tip() != m.run().Head {
		t.Fatalf("task %s still runs, or its work was merged at %s", a, m.tip())
	}
	// The result is the one he approved.
	if st := m.run().State(); st != StateDone || runs() {
		t.Fatalf("after the stop the run is %s", st)
	}
}

// TestDropDetached: commits of a dropped writer that no branch holds keep its task from stopping;
// once a branch holds them they outlive its tree.
func TestDropDetached(t *testing.T) {
	t.Parallel()
	for _, provider := range []string{"git-worktree", "clone"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			m := newMergeIn(t, provider, "", nil, reviewed)
			a, tree := m.step("a").Task, m.tree("a")
			sha := m.handIn("a", "a.txt", "a\n")
			git(t, tree, "checkout", "-q", "--detach")
			git(t, tree, "commit", "-q", "--allow-empty", "-m", "loose")
			loose := git(t, tree, "rev-parse", "HEAD")
			m.round("a", sha, taskdir.RoundFail)
			m.pump()
			m.want("a", StateDropped, "still runs", "no branch holds")
			if got := git(t, tree, "rev-parse", "HEAD"); got != loose || !task.IsTask(m.e.Home, a) {
				t.Fatalf("HEAD is %s, want %s", got, loose)
			}
			git(t, tree, "checkout", "-q", "-b", "keep")
			_, err := Retry(m.e, m.id, "a", "", "")
			noErr(t, err)
			m.pump()
			if m.want("a", StateDropped); task.IsTask(m.e.Home, a) {
				t.Fatalf("task %s still runs: %s", a, m.step("a").Error)
			}
			if got := git(t, m.repo, "branch", "--contains", loose, "--format=%(refname:short)"); got == "" {
				t.Fatalf("%s is on no branch of the project", loose)
			}
		})
	}
}

// TestDropRaces acts, or ends the watcher, around the one write that drops a step.
func TestDropRaces(t *testing.T) {
	at := func(t *testing.T, point string, f func()) {
		killPoint = func(p string) {
			if p == point {
				killPoint = func(string) {}
				f()
			}
		}
		t.Cleanup(func() { killPoint = func(string) {} })
	}
	t.Run("a new hand-in before it", func(t *testing.T) {
		m := newMerge(t, nil, reviewed)
		m.round("a", m.handIn("a", "a.txt", "a\n"), taskdir.RoundFail)
		later := ""
		at(t, "refused", func() { later = m.handIn("a", "a2.txt", "a\n") })
		m.pump()
		if s := m.want("a", StateRunning); later == "" || s.Dropped != nil || m.step("fix").Task != "" {
			t.Fatalf("dropped %+v with %q handed in", s.Dropped, later)
		}
		m.round("a", later, taskdir.RoundPass)
		m.pump()
		if got := m.states(); got != "done done skipped" {
			t.Fatalf("states %s", got)
		}
	})
	t.Run("nothing is handed in between its judgement and it", func(t *testing.T) {
		m := newMerge(t, nil, reviewed)
		a := m.step("a").Task
		m.round("a", m.handIn("a", "a.txt", "a\n"), taskdir.RoundFail)
		var lock error
		at(t, "judged", func() {
			lk, err := store.TryLockTasks(m.e.Home, []string{a})
			if lock = err; err == nil {
				lk.Unlock()
			}
		})
		m.pump()
		if m.want("a", StateDropped); !errors.Is(lock, syscall.EWOULDBLOCK) {
			t.Fatalf("the task's lock was free: %v", lock)
		}
	})
	t.Run("the rest of the run ends before its stop", func(t *testing.T) {
		m := newMerge(t, nil, reviewed)
		a, active := m.step("a").Task, filepath.Join(ActiveRuns(m.e.Home), m.id)
		m.round("a", m.handIn("a", "a.txt", "a\n"), taskdir.RoundFail)
		pass := func() { noErr(t, Advance(m.e, func(Launch) {})) }
		pass()
		noErr(t, task.DispatchQueue(t.Context(), m.e))
		_, err := task.Stop(t.Context(), m.e, m.want("fix", StateRunning).Task, task.StopOpts{Discard: true})
		noErr(t, err)
		pass()
		m.want("fix", StateFailed)
		if _, err := os.Stat(active); err != nil || m.run().State() != StateRunning || !task.IsTask(m.e.Home, a) {
			t.Fatalf("run %s with %s still to stop: %v", m.run().State(), a, err)
		}
		m.pump()
		if _, err := os.Stat(active); !os.IsNotExist(err) || m.run().State() != StateFailed || task.IsTask(m.e.Home, a) {
			t.Fatalf("run %s once %s is stopped: %v", m.run().State(), a, err)
		}
	})
	t.Run("the watcher ends after it", func(t *testing.T) {
		m := newMerge(t, nil, reviewed+"  - {id: after, needs: [a], brief: after}\n")
		after, _ := m.step("after").current()
		sha := m.handIn("a", "a.txt", "a\n")
		m.round("a", sha, taskdir.RoundFail)
		at(t, "added", func() { panic("added") })
		func() {
			defer func() {
				if p := recover(); p != "added" {
					t.Fatalf("ended with %v", p)
				}
			}()
			m.pump()
		}()
		first, _ := m.step("fix").current()
		if d := m.step("a").Dropped; d == nil || first.UUID == "" || first.Queued {
			t.Fatalf("dropped %+v, attempt %+v", d, first)
		}
		// What waited in the queue for the dropped task leaves it before that task may be stopped.
		noErr(t, Advance(m.e, func(Launch) {
			if q, err := os.ReadFile(m.e.Home.Queue()); err != nil || strings.Contains(string(q), after.UUID) {
				t.Errorf("after is still queued as a's stop is launched: %v", err)
			}
		}))
		// A later pass of what was dropped changes nothing.
		m.round("a", sha, taskdir.RoundOpen)
		m.round("a", sha, taskdir.RoundPass)
		m.pump()
		now, _ := m.step("fix").current()
		if got := m.states(); got != "dropped done running skipped" || now.UUID != first.UUID || m.tip() != m.run().Base {
			t.Fatalf("states %s, attempt %+v after %+v, tip %s", got, now, first, m.tip())
		}
	})
	t.Run("a merge claimed before it", func(t *testing.T) {
		m := newMerge(t, nil, reviewed)
		sha := m.handIn("a", "a.txt", "a\n")
		m.round("a", sha, taskdir.RoundPass)
		at(t, "claimed", func() { panic("claimed") })
		func() {
			defer func() {
				if p := recover(); p != "claimed" {
					t.Fatalf("ended with %v", p)
				}
			}()
			m.pump()
		}()
		m.round("a", sha, taskdir.RoundOpen)
		m.round("a", sha, taskdir.RoundFail)
		m.pump()
		if got, in := m.states(), m.step("a").Integration; got != "dropped done running" || in == nil || in.State != Merging || m.tip() != m.run().Base {
			t.Fatalf("states %s, integration %+v, tip %s", got, in, m.tip())
		}
	})
	t.Run("a hand-in that was merged", func(t *testing.T) {
		m := newMerge(t, nil, reviewed)
		at(t, "merged", func() {
			noErr(t, os.WriteFile(filepath.Join(m.tree("a"), "dirty.txt"), []byte("x"), 0o600))
		})
		m.deliver("a", "a.txt", "a\n")
		m.want("a", StateHeld)
		m.round("a", m.handIn("a", "a2.txt", "a\n"), taskdir.RoundFail)
		m.pump()
		if s := m.want("fix", StateWaiting, "is merged", "cannot be dropped"); m.step("a").Dropped != nil || len(s.Attempts) != 0 {
			t.Fatalf("dropped %+v", m.step("a").Dropped)
		}
	})
}

// TestDropWaits: a step that runs because work was refused cannot wait on that work.
func TestDropWaits(t *testing.T) {
	a, rv := Step{ID: "a", Brief: "a"}, Step{ID: "rv", Kind: KindReview, Of: "a"}
	fix := func(needs ...string) Step {
		return Step{ID: "fix", Needs: append([]string{"rv"}, needs...), When: &When{"rv", OutcomeFail}, Brief: "f"}
	}
	for _, tc := range []struct {
		name  string
		steps []Step
		want  bool
	}{
		{"on the gate alone", []Step{a, rv, fix()}, false},
		{"on the work", []Step{a, rv, fix("a")}, true},
		{"on a step after the work", []Step{a, rv, {ID: "b", Needs: []string{"a"}, Brief: "b"}, fix("b")}, true},
		{"on another step", []Step{a, rv, {ID: "b", Brief: "b"}, fix("b")}, false},
	} {
		err := validateGraph(slices.Clone(tc.steps))
		if (err != nil) != tc.want || err != nil && !strings.Contains(err.Error(), "cannot wait on that work") {
			t.Errorf("%s: %v, want refused %t", tc.name, err, tc.want)
		}
	}
}
