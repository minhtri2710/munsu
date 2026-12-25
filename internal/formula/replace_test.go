package formula

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

func allow(*RunStep) error { return nil }

// uuid is the current attempt of step.
func (m *mergeRig) uuid(step string) string {
	m.Helper()
	a, _ := m.step(step).current()
	return a.UUID
}

// launches runs the jobs of one watcher pass and starts nothing.
func (m *mergeRig) launches() {
	m.Helper()
	var ls []Launch
	noErr(m, Advance(m.e, func(l Launch) { ls = append(ls, l) }))
	for _, l := range ls {
		res, err := l.Merge(m.Context(), m.e)
		// The run queues what waits on the step again, behind the new attempt.
		if noErr(m, err); len(res.Stuck) != 0 {
			m.Fatalf("the stop calls %v stuck", res.Stuck)
		}
	}
}

// TestReplace: a live attempt given up is stopped with its branch kept, never merged and never
// done; exactly one new attempt takes its place, and what waits on the step waits for that one.
func TestReplace(t *testing.T) {
	for _, killed := range []bool{false, true} {
		m := newMerge(t, nil, "  - {id: a, retry: 1, brief: a}\n  - {id: b, needs: [a], brief: b}\n")
		first := m.step("a").Task
		sha := m.handIn("a", "old.txt", "a\n")
		_, err := replace(m.e, m.id, "a", m.uuid("a"), "", allow)
		noErr(t, err)
		if s := m.want("a", StateRunning, "then starts a new attempt"); !task.IsTask(m.e.Home, first) || len(s.Attempts) != 1 {
			t.Fatalf("the intent alone stopped the task or added an attempt: %+v", s.Attempts)
		}
		// A PASS that lands before the stop merges nothing.
		m.round("a", sha, taskdir.RoundPass)
		if killed {
			killPoint = func(p string) {
				if p == "stopped" {
					panic(p)
				}
			}
		}
		func() {
			defer func() {
				killPoint = func(string) {}
				if p := recover(); (p != nil) != killed {
					t.Fatalf("ended with %v", p)
				}
			}()
			m.launches()
		}()
		// The task has ended and the run has not been read since: the queue starts nothing.
		noErr(t, task.DispatchQueue(t.Context(), m.e))
		if task.IsTask(m.e.Home, first) || task.IsTask(m.e.Home, m.step("b").Task) {
			t.Fatalf("%s still runs, or b started without a's work", first)
		}
		m.pump()
		s := m.want("a", StateRunning)
		if len(s.Attempts) != 2 || s.Attempts[0].Replaced == nil || m.tip() != m.run().Base || m.want("b", StatePending).State != StatePending {
			t.Fatalf("attempts %+v, tip %s", s.Attempts, m.tip())
		}
		kept := s.Attempts[0].Replaced.Branches
		if !slices.Equal(kept, []string{"munsu/" + first + "-soldier-1"}) || git(t, m.repo, "rev-parse", kept[0]) != sha {
			t.Fatalf("kept %v, want the branch at %s", kept, sha)
		}
		// The step's own retry is still there, once.
		for range 2 {
			_, err := task.Stop(t.Context(), m.e, m.step("a").Task, task.StopOpts{Keep: true, By: task.StopCouncil})
			noErr(t, err)
			m.pump()
		}
		if s := m.want("a", StateFailed); len(s.Attempts) != 3 {
			t.Fatalf("attempts %+v", s.Attempts)
		}
		_, err = Retry(m.e, m.id, "a", "", "")
		noErr(t, err)
		m.pump()
		// Used up or not, they do not count here.
		_, err = replace(m.e, m.id, "a", m.uuid("a"), "", allow)
		noErr(t, err)
		m.pump()
		if s := m.want("a", StateRunning); len(s.Attempts) != 5 {
			t.Fatalf("attempts %+v", s.Attempts)
		}
		m.deliver("a", "new.txt", "a\n")
		m.want("a", StateDone)
		m.want("b", StateRunning)
		if got := git(t, m.repo, "ls-tree", "--name-only", m.tip()); got != "base.txt\nnew.txt" {
			t.Fatalf("the run holds %q", got)
		}
	}
}

// TestReplaceRefused: what refuses a replacement leaves the run as it was.
func TestReplaceRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, want string
		spoil      func(m *mergeRig, e *task.Env, attempt *string)
		may        func(*RunStep) error
	}{
		{"no attempt named", "--attempt", func(_ *mergeRig, _ *task.Env, attempt *string) { *attempt = "" }, allow},
		{"a seat", "only the lead", func(m *mergeRig, e *task.Env, _ *string) { e.Task, e.Seat = m.step("a").Task, "soldier-1" }, allow},
		{"a state that does not allow it", "not failed", nil, func(*RunStep) error { return errors.New("not failed") }},
		{"uncommitted work", "uncommitted changes", func(m *mergeRig, _ *task.Env, _ *string) {
			noErr(m, os.WriteFile(filepath.Join(m.tree("a"), "dirty.txt"), []byte("x"), 0o600))
		}, allow},
		{"every attempt used", "used all", func(m *mergeRig, e *task.Env, _ *string) {
			noErr(m, locked(*e, m.id, func(r *Run) error {
				noErr(m, r.read(*e))
				now := r.Steps[0].Attempts[0]
				r.Steps[0].Attempts = nil
				for n := 1; n <= maxAttempts; n++ {
					a := Attempt{N: n, Task: now.Task, UUID: task.NewUUID(), Queued: true}
					if n == maxAttempts {
						a = now
						a.N = n
					}
					r.Steps[0].Attempts = append(r.Steps[0].Attempts, a)
				}
				return r.write(*e)
			}))
		}, allow},
		{"a merge under way", "on its way", func(m *mergeRig, e *task.Env, _ *string) {
			sha := m.handIn("a", "a.txt", "a\n")
			noErr(m, locked(*e, m.id, func(r *Run) error {
				noErr(m, r.read(*e))
				r.Steps[0].Integration = &Integration{UUID: r.Steps[0].uuid(), Sha: sha, By: KindReview, From: r.Head, State: Merging}
				return r.write(*e)
			}))
		}, allow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := newMerge(t, nil, "  - {id: a, brief: a}\n")
			e, attempt := m.e, m.uuid("a")
			if tc.spoil != nil {
				tc.spoil(m, &e, &attempt)
			}
			before, err := os.ReadFile(m.e.Home.FormulaRuns(m.id, "run.yaml"))
			noErr(t, err)
			if _, err := replace(e, m.id, "a", attempt, "", tc.may); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%v, want %q", err, tc.want)
			}
			after, err := os.ReadFile(m.e.Home.FormulaRuns(m.id, "run.yaml"))
			if noErr(t, err); string(after) != string(before) {
				t.Fatalf("the run changed:\n%s", after)
			}
		})
	}
}

// TestReplaceStopRefused: a stop refused after the intent was written holds the step with why, and
// a retry of the step tries it again.
func TestReplaceStopRefused(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, "  - {id: a, brief: a}\n  - {id: b, needs: [a], brief: b}\n")
	dirty := filepath.Join(m.tree("a"), "dirty.txt")
	_, err := replace(m.e, m.id, "a", m.uuid("a"), "", allow)
	noErr(t, err)
	noErr(t, os.WriteFile(dirty, []byte("x"), 0o600))
	m.pump()
	noErr(t, Advance(m.e, func(l Launch) { t.Errorf("the refused stop is tried again unasked: %+v", l) }))
	if s := m.want("a", StateHeld, "its task still runs", "munsu formula retry "+m.id+" a"); len(s.Attempts) != 1 || !task.IsTask(m.e.Home, s.Task) {
		t.Fatalf("attempts %+v", s.Attempts)
	}
	noErr(t, os.Remove(dirty))
	m.e.Config.Profiles = map[string]config.Profile{"fast": {Harness: "fake", Use: "x"}}
	_, err = Retry(m.e, m.id, "a", m.uuid("a"), "fast")
	noErr(t, err)
	m.pump()
	if s := m.want("a", StateRunning); len(s.Attempts) != 2 || s.Profile != "fast" {
		t.Fatalf("attempts %+v", s.Attempts)
	}
}

// TestReplaceAtMaxRounds: the lead can give a step at its max_rounds to another profile. It is then
// no longer held for its rounds, and a stop refused after that can be tried again.
func TestReplaceAtMaxRounds(t *testing.T) {
	t.Parallel()
	m := newMergeIn(t, "git-worktree", "limits: {max_rounds: 1}\n", nil, "  - {id: a, brief: a}\n  - {id: b, needs: [a], brief: b}\n  - {id: c, brief: c}\n")
	m.e.Config.Profiles = map[string]config.Profile{"fast": {Harness: "fake", Use: "x"}}
	sha := m.handIn("a", "a.txt", "a\n")
	m.round("a", sha, taskdir.RoundFail)
	m.want("a", StateHeld, "max_rounds")
	noErr(t, Advance(m.e, nil))
	if told := m.told(); len(told) != 1 || told[0] != "step a held, attempt 1, at its max_rounds on "+m.step("a").roundsUp {
		t.Fatalf("told %q", told)
	}
	m.round("c", m.handIn("c", "c.txt", "c\n"), taskdir.RoundFail)
	_, err := Retry(m.e, m.id, "c", m.uuid("c"), "")
	noErr(t, err)
	for _, refused := range []bool{true, false} {
		_, err := Retry(m.e, m.id, "a", m.uuid("a"), "fast")
		noErr(t, err)
		// Of two given up at once, the watcher's next job is for one only.
		m.want("a", StateRunning, "then starts a new attempt")
		if refused {
			m.want("c", StateRunning, "then starts a new attempt")
		}
		dirty := filepath.Join(m.tree("a"), "dirty.txt")
		if refused {
			noErr(t, os.WriteFile(dirty, []byte("x"), 0o600))
		}
		m.pump()
		if refused {
			m.want("a", StateHeld, "its task still runs")
			noErr(t, os.Remove(dirty))
		}
	}
	s := m.want("a", StateRunning)
	if len(s.Attempts) != 2 || s.Profile != "fast" || git(t, m.repo, "rev-parse", s.Attempts[0].Replaced.Branches[0]) != sha {
		t.Fatalf("attempts %+v, profile %q", s.Attempts, s.Profile)
	}
	m.want("b", StatePending)
}

// TestReplaceRaces: an attempt that ended or was followed by another between the trial and the
// write is left alone, and a merge claimed just before the write moves nothing. The trial holds no
// lock of the run, which land takes after the task's: a retry in between would wait for ever.
func TestReplaceRaces(t *testing.T) {
	at := func(point string, f func()) {
		killPoint = func(p string) {
			if p == point {
				killPoint = func(string) {}
				f()
			}
		}
		t.Cleanup(func() { killPoint = func(string) {} })
	}
	for _, again := range []bool{false, true} {
		m := newMerge(t, nil, "  - {id: a, brief: a}\n")
		was, n, want := m.uuid("a"), 1, "is failed"
		at("tried", func() {
			_, err := task.Stop(t.Context(), m.e, m.step("a").Task, task.StopOpts{Discard: true})
			noErr(t, err)
			if again {
				n, want = 2, "another attempt"
				_, err = Retry(m.e, m.id, "a", "", "")
				noErr(t, err)
			}
		})
		if _, err := replace(m.e, m.id, "a", was, "", allow); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%v, want %q", err, want)
		}
		if s := m.step("a"); len(s.Attempts) != n || s.Attempts[n-1].Replaced != nil {
			t.Fatalf("attempts %+v", s.Attempts)
		}
	}
	// One the lead stops himself before the watcher does is not done either, and hands nothing on.
	m := newMerge(t, nil, "  - {id: a, brief: a}\n  - {id: b, needs: [a], brief: b}\n")
	m.e.StepNeeds = Needs
	_, err := replace(m.e, m.id, "a", m.uuid("a"), "", allow)
	noErr(t, err)
	_, err = task.Stop(t.Context(), m.e, m.step("a").Task, task.StopOpts{})
	noErr(t, err)
	// Until a pass of the run queues b anew it is refused each time, and holds back no task behind it.
	noErr(t, task.EnqueueBatch(m.e, "p", "", []task.QueueTask{{TaskRef: task.TaskRef{ID: "other", UUID: task.NewUUID()}, Brief: "x"}}))
	b := m.step("b").Attempts[0].Task
	for range 2 {
		if err := task.DispatchQueue(t.Context(), m.e); !errors.Is(err, task.ErrNeedAgain) || task.IsTask(m.e.Home, b) {
			t.Fatalf("b started without a's work: %v", err)
		}
		q, err := task.Queue(m.e)
		if noErr(t, err); !task.IsTask(m.e.Home, "other") || len(q) != 1 || q[0].ID != b || q[0].State != task.QueueReady {
			t.Fatalf("queued %+v, want b alone, ready", q)
		}
	}
	m.pump()
	if s := m.want("a", StateRunning); len(s.Attempts) != 2 || m.step("b").State != StatePending {
		t.Fatalf("attempts %+v, b %s", s.Attempts, m.step("b").State)
	}
	// One allowed another round meanwhile waits on nobody.
	m = newMergeIn(t, "git-worktree", "limits: {max_rounds: 1}\n", nil, "  - {id: a, brief: a}\n")
	sha := m.handIn("a", "a.txt", "a\n")
	m.round("a", sha, taskdir.RoundFail)
	at("tried", func() { noErr(t, task.OneMore(m.e, m.step("a").Task, sha)) })
	if _, err := Retry(m.e, m.id, "a", m.uuid("a"), ""); err == nil || !strings.Contains(err.Error(), "waits on nobody") || m.step("a").Attempts[0].Replaced != nil {
		t.Fatalf("an attempt that goes on was given up: %v", err)
	}
	m = newMerge(t, nil, "  - {id: a, brief: a}\n")
	at("claimed", func() {
		noErr(t, locked(m.e, m.id, func(r *Run) error {
			noErr(t, r.read(m.e))
			r.Steps[0].Attempts[0].Replaced = &Replaced{}
			return r.write(m.e)
		}))
	})
	m.deliver("a", "a.txt", "a\n")
	if s := m.want("a", StateRunning); len(s.Attempts) != 2 || m.tip() != m.run().Base {
		t.Fatalf("attempts %+v, tip %s", s.Attempts, m.tip())
	}
}

// TestReplaceGates: a gate of a replaced attempt decides nothing more: the work is not dropped and
// no branch of the gate runs for it.
func TestReplaceGates(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, reviewed)
	sha := m.handIn("a", "a.txt", "a\n")
	_, err := replace(m.e, m.id, "a", m.uuid("a"), "", allow)
	noErr(t, err)
	m.round("a", sha, taskdir.RoundFail)
	if got := m.states(); got != "running waiting waiting" {
		t.Fatalf("states %s", got)
	}
	m.pump()
	if s := m.want("a", StateRunning); s.Dropped != nil || len(s.Attempts) != 2 || len(m.step("fix").Attempts) != 0 {
		t.Fatalf("dropped %+v, attempts %+v", s.Dropped, s.Attempts)
	}
}

// TestRetryProfile: a retry can name another profile, which the new attempt and every later one
// run; one that cannot run is refused before anything changes, as is one that would start nothing.
func TestRetryProfile(t *testing.T) {
	t.Parallel()
	rig := func(t *testing.T, steps string) *mergeRig {
		m := newMerge(t, nil, steps)
		m.e.Config.Profiles = map[string]config.Profile{"fast": {Harness: "fake", Use: "x"}, "slow": {Harness: "fake", Model: "big", Use: "x"}}
		return m
	}
	refused := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%v, want %q", err, want)
		}
	}
	runs := func(m *mergeRig, n int) {
		m.Helper()
		s := m.want("a", StateRunning)
		tk, err := task.Load(m.e, s.Task)
		if noErr(m, err); len(s.Attempts) != n || s.Profile != "fast" || tk.Profile != "fast" {
			m.Fatalf("attempt %d of %d runs profile %q, the step %q", len(s.Attempts), n, tk.Profile, s.Profile)
		}
	}
	for _, live := range []bool{true, false} {
		m := rig(t, "  - {id: a, brief: a}\n")
		first, was := m.step("a").Task, m.uuid("a")
		discard := func() {
			_, err := task.Stop(t.Context(), m.e, m.step("a").Task, task.StopOpts{Discard: true})
			noErr(t, err)
			m.pump()
		}
		again := func(profile string) error {
			_, err := Retry(m.e, m.id, "a", was, profile)
			return err
		}
		if live {
			again = func(profile string) error {
				_, err := replace(m.e, m.id, "a", was, profile, allow)
				return err
			}
		} else {
			discard()
		}
		refused(t, again("none"), "no profile")
		refused(t, again("slow"), "--profile slow")
		if s := m.step("a"); len(s.Attempts) != 1 || s.Attempts[0].Replaced != nil || s.Profile != "" || task.IsTask(m.e.Home, first) != live {
			t.Fatalf("a refused profile changed the step: %+v", s)
		}
		noErr(t, again("fast"))
		m.pump()
		runs(m, 2)
		discard()
		_, err := Retry(m.e, m.id, "a", "", "")
		noErr(t, err)
		m.pump()
		runs(m, 3)
	}
	t.Run("a held merge", func(t *testing.T) {
		t.Parallel()
		m := rig(t, "  - {id: b, brief: b}\n  - {id: c, brief: c}\n")
		m.deliver("b", "same.txt", "b\n")
		m.deliver("c", "same.txt", "c\n")
		m.want("c", StateHeld)
		_, err := Retry(m.e, m.id, "c", "", "fast")
		refused(t, err, "starts no new attempt")
	})
	t.Run("a dropped step", func(t *testing.T) {
		t.Parallel()
		m := rig(t, reviewed)
		sha := m.handIn("a", "a.txt", "a\n")
		noErr(t, os.WriteFile(filepath.Join(m.tree("a"), "dirty.txt"), []byte("x"), 0o600))
		m.round("a", sha, taskdir.RoundFail)
		m.pump()
		m.want("a", StateDropped, "still runs")
		_, err := Retry(m.e, m.id, "a", "", "fast")
		refused(t, err, "starts no new attempt")
	})
}
