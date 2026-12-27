package watch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/testwait"
)

func (r repairRig) step(id string) formula.RunStep {
	r.t.Helper()
	run, err := formula.ReadRun(r.e, r.run)
	noErr(r.t, err)
	for _, s := range run.Steps {
		if s.ID == id {
			return s
		}
	}
	r.t.Fatalf("no step %s", id)
	return formula.RunStep{}
}

// until passes the watcher until the build step's repair is in state.
func (r repairRig) until(what string, ok func(build formula.RunStep) bool) formula.RunStep {
	r.t.Helper()
	var s formula.RunStep
	defer func() {
		if r.t.Failed() {
			r.t.Logf("repair %+v claims %v seat %+v logs %q", s.Repairing, s.Repairs, r.seat(r.task, "soldier-1"), r.logs)
		}
	}()
	testwait.Until(r.t, time.Minute, 20*time.Millisecond, func() bool {
		r.files()
		s = r.step("build")
		if !exists(r.e.Home.FormulaRuns(".active", r.run)) {
			r.t.Fatalf("the run left the active list waiting for %s: %+v", what, s.Repairing)
		}
		return ok(s)
	}, "%s never happened", what)
	return s
}

func (r repairRig) ended(why string) formula.RunStep {
	r.t.Helper()
	s := r.until(why, func(s formula.RunStep) bool {
		return s.Repairing != nil && s.Repairing.State == formula.RepairEnded && len(r.notices()) > 0
	})
	gen := r.seat(r.task, "soldier-1").Gen
	for range 3 {
		r.files()
	}
	if n := r.notices(); len(n) != 1 || !strings.Contains(r.read(n[0]), why) || r.seat(r.task, "soldier-1").Gen != gen {
		r.t.Fatalf("%s: notices %q, generation %d then %d", why, n, gen, r.seat(r.task, "soldier-1").Gen)
	}
	// Once the lead has the notice, no later pass asks for a job.
	noErr(r.t, formula.Advance(r.e, func(l formula.Launch) {
		if l.Kind == formula.KindTask {
			r.t.Errorf("%s: a job again: %+v", why, l)
		}
	}))
	return s
}

// given is the brief the writer's run of generation gen was given.
func (r repairRig) given(gen string) string {
	return r.read(filepath.Join(filepath.Dir(r.primary), "bin", "brief-"+gen))
}

// refused passes the watcher until it refused the writer's hand-in, which repair leaves alone.
func (r repairRig) refused() {
	r.t.Helper()
	testwait.Until(r.t, time.Minute, 20*time.Millisecond, func() bool {
		r.files()
		h := r.handins(r.task, "soldier-1")
		return len(h) == 1 && strings.HasPrefix(h[0], "refused")
	}, "the hand-in was never refused")
	for range 3 {
		r.files()
	}
	if s := r.step("build"); len(s.Repairs) != 0 || r.seat(r.task, "soldier-1").Gen != 1 || s.Repairing.State != "" {
		r.t.Fatalf("repaired a refusal that is the lead's: %+v", s.Repairing)
	}
}

// told is whether a message of the run to its lead holds text.
func (r repairRig) told(text string) bool {
	r.t.Helper()
	mail, err := task.Inbox(r.e, "", "", true, true)
	noErr(r.t, err)
	return slices.ContainsFunc(mail, func(m task.Message) bool { return m.Task == r.run && strings.Contains(m.Text, text) })
}

// notices are the paths of the repair notices in the lead's inbox.
func (r repairRig) notices() (out []string) {
	for _, n := range r.inbox(r.task, "lead") {
		if strings.HasPrefix(n, "repair_") {
			out = append(out, filepath.Join(r.sd(r.task, "lead").Inbox(), n))
		}
	}
	return out
}

// failed passes the watcher until round 1 failed, with the writer on hold from its first run on.
func (r repairRig) heldFail() {
	r.t.Helper()
	testwait.Until(r.t, time.Minute, 20*time.Millisecond, func() bool {
		r.files()
		return exists(r.sd(r.task, "soldier-1").SeatYAML())
	}, "the writer never started")
	noErr(r.t, task.Hold(r.e, r.task+"/soldier-1", true))
	r.until("a held repair", func(s formula.RunStep) bool {
		return r.step("rv").Outcome == formula.OutcomeFail && s.Repairing.State == formula.RepairWaiting && strings.Contains(s.Repairing.Note, "hold")
	})
}

// unrepaired is what the run with no repair key leaves: nothing of a repair.
const unrepaired = `id: UUID
formula: rp
project: p
digest: DIGEST
at: TIME
asked: DIGEST
lead: lead:%1
branch: munsu/run-UUID
base_branch: main
base: SHA
head: SHA
told:
    "n": 1
    marks:
        - step go blocked
        - step ship blocked
steps:
    - id: build
      layout: hw
      brief: work
      attempts:
        - "n": 1
          task: RUN.1
          uuid: UUID
          queued: true
    - id: ci
      trigger: true
      kind: check
      of: build
      attempts:
        - "n": 1
          task: RUN.1
          uuid: UUID
          sha: SHA
          outcome: pass
    - id: rv
      trigger: true
      kind: review
      needs:
        - ci
      of: build
      attempts:
        - "n": 1
          task: RUN.1
          uuid: UUID
          sha: SHA
          outcome: fail
      fired:
        - run: UUID
          step: rv
          task: RUN.1
          uuid: UUID
          sha: SHA
          kind: review
    - id: go
      kind: approval
      needs:
        - rv
      of: build
    - id: ship
      needs:
        - rv
      layout: duo
      brief: ship
answers ok
notices decide,handin
`

func TestRepair(t *testing.T) {
	t.Parallel()
	row := func(name string, f func(t *testing.T)) {
		t.Run(name, func(t *testing.T) { t.Parallel(); f(t) })
	}
	row("a failed review is repaired and awaits approval", func(t *testing.T) {
		r := newRepair(t, "2", passAtTwo, nil)
		s := r.until("a repaired pass", func(s formula.RunStep) bool {
			return s.Repairing != nil && s.Repairing.State == formula.RepairPassed && len(r.notices()) > 0
		})
		if len(s.Repairs) != 1 || r.step("go").State != formula.StateRunning || r.step("go").Outcome != "" || r.step("ship").State != formula.StateWaiting {
			t.Fatalf("after the pass: %+v, go %+v, ship %+v", s.Repairs, r.step("go"), r.step("ship"))
		}
		testwait.Until(t, time.Minute, 20*time.Millisecond, func() bool {
			r.files()
			return !exists(r.sd(r.task, "soldier-1").Brief())
		}, "the passed repair's brief stayed")
		brief := r.given("2")
		if !strings.Contains(brief, "## Repair") || !strings.Contains(brief, s.Repairs[0].Sha) || !strings.Contains(brief, "> FINDING F1") || strings.Contains(brief, "SECRET") {
			t.Fatalf("seat brief %q", brief)
		}
		// A rejected hand-in is the lead's: no repair follows it.
		ask := formula.Ask{Run: r.run, Step: "go", Task: r.task, Sha: r.step("go").Sha}
		req, err := formula.Request(r.e, ask, time.Now)
		noErr(t, err)
		_, err = formula.Confirm(r.e, r.run, "go", req.ID, time.Now)
		noErr(t, err)
		for range 3 {
			r.files()
		}
		if s := r.step("build"); len(s.Repairs) != 1 || r.step("go").Outcome != formula.OutcomeRejected || s.Repairing.State != formula.RepairPassed || strings.Contains(s.Repairing.Note, "awaits") {
			t.Fatalf("after the rejection: %v %+v", s.Repairs, s.Repairing)
		}
	})
	row("a gate the approval still needs is not awaiting approval", func(t *testing.T) {
		// With no required checks the check nothing triggers never passes.
		r := newRepair(t, "2", passAtTwo, func(f *fixture) {
			p := f.e.Config.Projects["p"]
			p.RequiredChecks = nil
			f.e.Config.Projects["p"] = p
			noErr(t, os.WriteFile(f.e.Home.Formulas("rp.yaml"), []byte("name: rp\nsteps:\n  - {id: build, layout: hw, repair: 2, brief: work}\n"+
				"  - {id: ci, kind: check, of: build}\n  - {id: rv, kind: review, of: build, trigger: true}\n"+
				"  - {id: go, kind: approval, of: build, needs: [ci, rv]}\n"), 0o600))
		})
		s := r.until("a repaired pass", func(s formula.RunStep) bool { return s.Repairing.State == formula.RepairPassed })
		if r.told("blocked") {
			t.Error("told of what the repair turned")
		}
		for range 3 {
			r.files()
		}
		if r.step("go").State != formula.StateWaiting || strings.Contains(s.Repairing.Note, "awaits") || len(r.notices()) != 0 {
			t.Fatalf("go %+v, note %q, notices %q", r.step("go"), s.Repairing.Note, r.notices())
		}
	})
	row("with no approval step munsu merges what passes, in the one slot its task holds", func(t *testing.T) {
		r := newRepair(t, "2", passAtTwo, func(f *fixture) {
			f.e.Config.MaxRunTasks = 1
			p := f.e.Home.Formulas("rp.yaml")
			noErr(t, os.WriteFile(p, []byte(strings.Replace(f.read(p), "  - {id: go, kind: approval, of: build, needs: [rv]}\n", "", 1)), 0o600))
		})
		s := r.until("the merge", func(s formula.RunStep) bool { return s.State == formula.StateDone })
		run, err := formula.ReadRun(r.e, r.run)
		noErr(t, err)
		if len(s.Repairs) != 1 || s.Integration == nil || s.Integration.Sha == s.Repairs[0].Sha || run.Head == run.Base || len(r.notices()) != 0 {
			t.Fatalf("claims %+v, integration %+v, head %s, notices %q", s.Repairs, s.Integration, run.Head, r.notices())
		}
		if r.told("step") {
			t.Error("told of what munsu settled by itself")
		}
	})
	row("the limit", func(t *testing.T) {
		r := newRepair(t, "1", newEach, nil)
		if s := r.ended("1 of 1 repairs"); len(s.Repairs) != 1 {
			t.Fatalf("claims %+v", s.Repairs)
		}
		if !r.told("step ship blocked") {
			t.Error("not told of what the ended repair left")
		}
	})
	row("max_rounds, until the lead allows one more", func(t *testing.T) {
		r := newRepair(t, "3", newEach, func(f *fixture) {
			p := f.e.Home.Layouts("hw.yaml")
			noErr(t, os.WriteFile(p, []byte(f.read(p)+"limits: {max_rounds: 1}\n"), 0o600))
		})
		waits := func(claims int) formula.RunStep {
			t.Helper()
			s := r.until("a wait at max_rounds", func(s formula.RunStep) bool {
				return len(s.Repairs) == claims && s.Repairing.State == formula.RepairWaiting && strings.Contains(s.Repairing.Note, "max_rounds")
			})
			for range 3 {
				r.files()
			}
			if !r.told("step build held, attempt 1, at its max_rounds on "+s.Repairing.Sha) || !r.told("step ship blocked") {
				t.Error("not told of max_rounds with what it holds up")
			}
			if s = r.step("build"); s.State != formula.StateHeld || len(s.Repairs) != claims || r.seat(r.task, "soldier-1").Gen != claims+1 {
				t.Fatalf("claims %+v, %s", s.Repairs, s.State)
			}
			return s
		}
		waits(0)
		noErr(t, task.OneMore(r.e, r.task, r.step("rv").Sha))
		waits(1)
	})
	row("a repeated finding", func(t *testing.T) {
		r := newRepair(t, "3", sameEach, nil)
		if s := r.ended("finding repeated"); len(s.Repairs) != 1 {
			t.Fatalf("claims %+v", s.Repairs)
		}
	})
	row("a hold waits and uses no claim, and a dismissal before it cancels", func(t *testing.T) {
		r := newRepair(t, "2", sameEach, nil)
		r.heldFail()
		s := r.step("build")
		if len(s.Repairs) != 0 || s.Repairing.Acting() {
			t.Fatalf("claimed on hold: %+v, or munsu acts: %+v", s.Repairs, s.Repairing)
		}
		sha := r.step("rv").Sha
		_, err := task.DismissFinding(r.e, r.task, "reviewer-1.r1", sha, "F1", "wrong")
		noErr(t, err)
		noErr(t, task.Hold(r.e, r.task+"/soldier-1", false))
		for range 5 {
			r.files()
		}
		if s := r.step("build"); len(s.Repairs) != 0 || r.seat(r.task, "soldier-1").Gen != 1 || r.step("rv").Outcome != formula.OutcomePass {
			t.Fatalf("after the dismissal: %+v, rv %+v", s.Repairs, r.step("rv"))
		}
	})
	row("a replaced attempt is stopped, not repaired", func(t *testing.T) {
		r := newRepair(t, "2", sameEach, nil)
		r.heldFail()
		var run formula.Run
		noErr(t, store.ReadYAML(r.e.Home.FormulaRuns(r.run, "run.yaml"), 1<<20, &run))
		run.Steps[0].Attempts[0].Replaced = &formula.Replaced{}
		noErr(t, store.WriteYAML(r.e.Home.FormulaRuns(r.run, "run.yaml"), run))
		if p := r.step("build").Repairing; p.State != "" {
			t.Fatalf("a repair of it is %s: %s", p.State, p.Note)
		}
		noErr(t, task.Hold(r.e, r.task+"/soldier-1", false))
		if s := r.until("a second attempt", func(s formula.RunStep) bool { return len(s.Attempts) == 2 }); len(s.Repairs) != 0 {
			t.Fatalf("repaired %+v", s.Repairs)
		}
	})
	row("an interrupted claim is told and never replayed", func(t *testing.T) {
		r := newRepair(t, "2", sameEach, nil)
		r.heldFail()
		sha := r.step("rv").Sha
		var run formula.Run
		noErr(t, store.ReadYAML(r.e.Home.FormulaRuns(r.run, "run.yaml"), 1<<20, &run))
		run.Steps[0].Repairs = []formula.Repair{{UUID: run.Steps[0].Attempts[0].UUID, Sha: sha, Tree: strings.Repeat("0", 40), Gen: 1}}
		noErr(t, store.WriteYAML(r.e.Home.FormulaRuns(r.run, "run.yaml"), run))
		noErr(t, task.Hold(r.e, r.task+"/soldier-1", false))
		r.ended("interrupted")
		if g := r.seat(r.task, "soldier-1").Gen; g != 1 {
			t.Fatalf("replayed: generation %d", g)
		}
	})
	row("a crash after admission or the brief leaves nothing behind", func(t *testing.T) {
		r := newRepair(t, "2", sameEach, nil)
		r.heldFail()
		var tk map[string]any
		noErr(t, store.ReadYAML(r.dir(r.task).TaskYAML(), 1<<20, &tk))
		tk["admitted"] = map[string]int{"soldier-1": 2}
		noErr(t, store.WriteYAML(r.dir(r.task).TaskYAML(), tk))
		brief := r.sd(r.task, "soldier-1").Brief()
		noErr(t, os.WriteFile(brief, []byte("## Repair\n"), 0o600))
		testwait.Until(t, time.Minute, 20*time.Millisecond, func() bool {
			r.files()
			got, err := task.Load(r.e, r.task)
			noErr(t, err)
			return !exists(brief) && got.Admitted["soldier-1"] == 1
		}, "the leftovers stayed")
		if s := r.step("build"); len(s.Repairs) != 0 || r.seat(r.task, "soldier-1").Gen != 1 {
			t.Fatalf("claimed on hold: %+v", s.Repairs)
		}
	})
	row("a repaired commit the checks refuse is repaired again", func(t *testing.T) {
		r := newRepair(t, "2", `[ $n -ge 3 ] && r='PASS done' || r="FAIL\\nFINDING F$n: work.txt:1 still short"`, func(f *fixture) {
			p := f.e.Config.Projects["p"]
			p.RequiredChecks = []config.RequiredCheck{{Name: "second", Command: []string{"sh", "-c", refusesSecond}}}
			f.e.Config.Projects["p"] = p
		})
		s := r.until("the second repaired pass", func(s formula.RunStep) bool { return s.Repairing.State == formula.RepairPassed })
		if len(s.Repairs) != 2 || s.Repairs[0].Sha == s.Repairs[1].Sha || !strings.Contains(r.given("3"), "Required check second failed") {
			t.Fatalf("claims %+v, brief %q", s.Repairs, r.given("3"))
		}
	})
	row("two jobs on one failure restart once", func(t *testing.T) {
		r := newRepair(t, "2", sameEach, nil)
		r.heldFail()
		noErr(t, task.Hold(r.e, r.task+"/soldier-1", false))
		var jobs []formula.Launch
		noErr(t, formula.Advance(r.e, func(l formula.Launch) {
			if l.Kind == formula.KindTask {
				jobs = append(jobs, l)
			}
		}))
		if len(jobs) != 1 {
			t.Fatalf("jobs %+v", jobs)
		}
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() { noErr(t, jobs[0].Start(context.Background(), r.e)) })
		}
		wg.Wait()
		if s := r.step("build"); len(s.Repairs) != 1 || r.seat(r.task, "soldier-1").Gen != 2 {
			t.Fatalf("claims %+v, generation %d", s.Repairs, r.seat(r.task, "soldier-1").Gen)
		}
	})
	row("a review the lead opens comes first", func(t *testing.T) {
		r := newRepair(t, "2", sameEach, nil)
		r.heldFail()
		noErr(t, os.WriteFile(filepath.Join(filepath.Dir(r.primary), "bin", "quiet"), nil, 0o600))
		var run formula.Run
		noErr(t, store.ReadYAML(r.e.Home.FormulaRuns(r.run, "run.yaml"), 1<<20, &run))
		ref := task.TaskRef{ID: r.task, UUID: run.Steps[0].Attempts[0].UUID}
		sha := r.step("rv").Sha
		noErr(t, r.dir(r.task).AppendRounds(taskdir.Round{N: 2, Sha: sha, Outcome: taskdir.RoundOpen}))
		noErr(t, task.Hold(r.e, r.task+"/soldier-1", false))
		err := task.RepairHandIn(context.Background(), r.e, task.RepairAsk{Ref: ref, Workflow: r.run + "/build", Sha: sha,
			Failing: func(*task.Task) (bool, error) { return true, nil },
			Claim:   func(string, int) error { return errors.New("claimed over an open round") }})
		if !errors.Is(err, task.ErrRepairWait) || r.seat(r.task, "soldier-1").Gen != 1 {
			t.Fatalf("with a round open: %v", err)
		}
	})
	row("a repair that cannot be judged is told with what it holds up", func(t *testing.T) {
		r := newRepair(t, "2", sameEach, nil)
		r.heldFail()
		if r.files(); r.told("ship") {
			t.Fatal("told of what the held repair may turn")
		}
		answered := r.sd(r.task, "soldier-1").AnsweredHandin()
		noErr(t, os.Rename(answered, answered+".aside"))
		noErr(t, os.WriteFile(answered, nil, 0o600))
		r.files()
		r.files()
		if s := r.step("build"); !r.told("the repair of step build, attempt 1 cannot be judged") || !r.told("step ship blocked") {
			t.Fatalf("not told: %+v, ship %+v", s.Repairing, r.step("ship"))
		}
	})
	row("a stopped task is not repaired", func(t *testing.T) {
		r := newRepair(t, "2", sameEach, nil)
		r.heldFail()
		var jobs []formula.Launch
		noErr(t, task.Hold(r.e, r.task+"/soldier-1", false))
		noErr(t, formula.Advance(r.e, func(l formula.Launch) {
			if l.Kind == formula.KindTask {
				jobs = append(jobs, l)
			}
		}))
		_, err := task.Stop(context.Background(), r.e, r.task, task.StopOpts{Discard: true})
		noErr(t, err)
		for _, l := range jobs {
			noErr(t, l.Start(context.Background(), r.e))
		}
		if s := r.step("build"); len(jobs) != 1 || len(s.Repairs) != 0 || exists(r.path(r.task)) {
			t.Fatalf("jobs %d, claims %+v", len(jobs), s.Repairs)
		}
	})
	row("a layout without a headless on-demand writer", func(t *testing.T) {
		r := newRepair(t, "2", passAtTwo, nil)
		for layout, ok := range map[string]bool{"hw": true, "duo": false} {
			noErr(t, os.WriteFile(r.e.Home.Formulas("l.yaml"), []byte("name: l\nsteps:\n  - {id: a, layout: "+layout+", repair: 1, brief: x}\n  - {id: rv, kind: review, of: a, trigger: true}\n  - {id: go, kind: approval, of: a, needs: [rv]}\n"), 0o600))
			if _, err := formula.Instantiate(r.e, "l", nil, formula.RunOptions{StartOpts: task.StartOpts{Project: "p"}}); (err == nil) != ok || !ok && !strings.Contains(err.Error(), "headless hand-in role") {
				t.Fatalf("layout %s: %v", layout, err)
			}
		}
	})
	// The whole record, so a repair key that leaks into it shows.
	row("repair unset leaves the run, answers and notices as before", func(t *testing.T) {
		r := newRepair(t, "", sameEach, nil)
		testwait.Until(t, time.Minute, 20*time.Millisecond, func() bool {
			r.files()
			return r.step("rv").Outcome == formula.OutcomeFail
		}, "the review never failed")
		for range 10 {
			r.files()
		}
		// munsu opens the triggered review and merges the pass; the lead alone answers a FAIL.
		mail, err := task.Inbox(r.e, r.task, "", true, true)
		noErr(t, err)
		if len(mail) != 2 || !strings.Contains(mail[0].Text, "unreviewed. A triggered review of step build starts by itself; with none, open one with munsu review "+r.task+".") ||
			!strings.Contains(mail[1].Text, "Restart: munsu restart "+r.task+"/soldier-1. Dismiss: munsu dismiss") {
			t.Fatalf("the lead's mail of the step: %+v", mail)
		}
		if got := r.records(); got != unrepaired || r.seat(r.task, "soldier-1").Gen != 1 {
			t.Fatalf("records\n%s", got)
		}
	})
	// Each of these follows the claim: none launches again.
	row("a hold, a dismissal and a restart by the lead after the claim", func(t *testing.T) {
		r := newRepair(t, "3", sameEach, nil)
		r.heldFail()
		noErr(t, os.WriteFile(filepath.Join(filepath.Dir(r.primary), "bin", "quiet"), nil, 0o600))
		sha := r.step("rv").Sha
		noErr(t, task.Hold(r.e, r.task+"/soldier-1", false))
		s := r.until("the claim", func(s formula.RunStep) bool { return len(s.Repairs) == 1 })
		noErr(t, task.Hold(r.e, r.task+"/soldier-1", true))
		_, err := task.DismissFinding(r.e, r.task, "reviewer-1.r1", sha, "F1", "wrong")
		noErr(t, err)
		testwait.Until(t, time.Minute, 20*time.Millisecond, func() bool {
			r.files()
			s = r.step("build")
			return !exists(r.sd(r.task, "soldier-1").Brief()) && r.step("rv").Outcome == formula.OutcomePass
		}, "the dismissal never removed the brief")
		if len(s.Repairs) != 1 || s.Repairing.State == formula.RepairPassed || r.seat(r.task, "soldier-1").Gen != 2 {
			t.Fatalf("after the hold and the dismissal: %+v claims %v", s.Repairing, s.Repairs)
		}
		noErr(t, task.Hold(r.e, r.task+"/soldier-1", false))
		noErr(t, task.Restart(context.Background(), r.e, r.task, "soldier-1", false, "", ""))
		for range 10 {
			r.files()
		}
		if s := r.step("build"); len(s.Repairs) != 1 || r.seat(r.task, "soldier-1").Gen != 3 {
			t.Fatalf("after the lead's restart: claims %v, generation %d", s.Repairs, r.seat(r.task, "soldier-1").Gen)
		}
	})
	row("a review the lead opens and a stop after the claim", func(t *testing.T) {
		r := newRepair(t, "3", sameEach, nil)
		r.heldFail()
		noErr(t, os.WriteFile(filepath.Join(filepath.Dir(r.primary), "bin", "quiet"), nil, 0o600))
		sha := r.step("rv").Sha
		noErr(t, task.Hold(r.e, r.task+"/soldier-1", false))
		r.until("the claim", func(s formula.RunStep) bool { return len(s.Repairs) == 1 })
		noErr(t, r.dir(r.task).AppendRounds(taskdir.Round{N: 2, Sha: sha, Outcome: taskdir.RoundOpen}))
		for range 5 {
			r.files()
		}
		if s := r.step("build"); len(s.Repairs) != 1 || r.seat(r.task, "soldier-1").Gen != 2 {
			t.Fatalf("with the lead's round open: claims %v", s.Repairs)
		}
		_, err := task.Stop(context.Background(), r.e, r.task, task.StopOpts{Discard: true})
		noErr(t, err)
		for range 5 {
			r.files()
		}
		if run, err := formula.ReadRun(r.e, r.run); err != nil || len(run.Steps[0].Repairs) != 1 || exists(r.path(r.task)) {
			t.Fatalf("after the stop: %v", err)
		}
	})
	row("an exit reason that cannot be kept waits", func(t *testing.T) {
		r := newRepair(t, "2", sameEach, nil)
		r.heldFail()
		var run formula.Run
		noErr(t, store.ReadYAML(r.e.Home.FormulaRuns(r.run, "run.yaml"), 1<<20, &run))
		run.Steps[0].Repairs = []formula.Repair{{UUID: run.Steps[0].Attempts[0].UUID, Sha: r.step("rv").Sha, Tree: strings.Repeat("0", 40), Gen: 1}}
		noErr(t, store.WriteYAML(r.e.Home.FormulaRuns(r.run, "run.yaml"), run))
		// Generation 2 was recorded and its run neither started nor ended.
		st := r.seat(r.task, "soldier-1")
		st.Gen = 2
		noErr(t, store.WriteYAML(r.sd(r.task, "soldier-1").SeatYAML(), st))
		if p := r.step("build").Repairing; p.State != formula.RepairRunning || !strings.Contains(p.Note, "start or end") || len(r.notices()) != 0 {
			t.Fatalf("with no end recorded: %+v", p)
		}
		noErr(t, r.sd(r.task, "soldier-1").KeepExit(2, taskdir.ExitedOwn))
		if p := r.step("build").Repairing; p.State != formula.RepairEnded || !strings.Contains(p.Note, "no new commit") {
			t.Fatalf("once it is kept: %+v", p)
		}
	})
	row("a branch moved past the failed commit ends it", func(t *testing.T) {
		r := newRepair(t, "2", sameEach, nil)
		r.heldFail()
		tree := r.seat(r.task, "soldier-1").Tree.Path
		noErr(t, os.WriteFile(filepath.Join(tree, "more.txt"), []byte("x"), 0o600))
		git(t, tree, "add", "more.txt")
		git(t, tree, "commit", "-qm", "more")
		noErr(t, task.Hold(r.e, r.task+"/soldier-1", false))
		if s := r.ended("branch is at"); len(s.Repairs) != 0 || r.seat(r.task, "soldier-1").Gen != 1 {
			t.Fatalf("claims %+v", s.Repairs)
		}
	})
	row("a commit with the files of one repaired before ends it", func(t *testing.T) {
		// Each review names a new finding, so only the tree can stop the loop.
		r := newRepair(t, "3", `echo x >> "$(dirname "$0")/reviews"; r="FAIL\\nFINDING F$(($(wc -l < "$(dirname "$0")/reviews"))): work.txt:1 still short"`, nil)
		r.heldFail()
		noErr(t, os.WriteFile(filepath.Join(filepath.Dir(r.primary), "bin", "empty"), nil, 0o600))
		noErr(t, task.Hold(r.e, r.task+"/soldier-1", false))
		if s := r.ended("same files"); len(s.Repairs) != 1 || r.seat(r.task, "soldier-1").Gen != 2 {
			t.Fatalf("claims %+v", s.Repairs)
		}
	})
	row("a busy task waits without a claim", func(t *testing.T) {
		r := newRepair(t, "2", sameEach, nil)
		r.heldFail()
		s := r.step("build")
		sha, ref := r.step("rv").Sha, task.TaskRef{ID: r.task, UUID: s.Attempts[0].UUID}
		noErr(t, task.Hold(r.e, r.task+"/soldier-1", false))
		lk, err := store.LockTasks(r.e.Home, []string{r.task})
		noErr(t, err)
		err = task.RepairHandIn(context.Background(), r.e, task.RepairAsk{Ref: ref, Workflow: r.run + "/build", Sha: sha,
			Failing: func(*task.Task) (bool, error) { return true, nil },
			Claim:   func(string, int) error { return errors.New("claimed on a busy task") }})
		lk.Unlock()
		if !errors.Is(err, task.ErrRepairWait) || len(r.step("build").Repairs) != 0 || r.seat(r.task, "soldier-1").Gen != 1 {
			t.Fatalf("while busy: %v", err)
		}
	})
	row("a dirty tree ends it", func(t *testing.T) {
		r := newRepair(t, "2", sameEach, nil)
		r.heldFail()
		noErr(t, os.WriteFile(filepath.Join(r.seat(r.task, "soldier-1").Tree.Path, "left.txt"), []byte("x"), 0o600))
		noErr(t, task.Hold(r.e, r.task+"/soldier-1", false))
		if s := r.ended("uncommitted changes"); len(s.Repairs) != 0 || s.Ended == nil {
			t.Fatalf("claims %+v, end %+v", s.Repairs, s.Ended)
		}
	})
	row("a spent budget waits without a claim and goes on once raised", func(t *testing.T) {
		r := newRepair(t, "2", passAtTwo, nil)
		r.heldFail()
		r.e.Config.Budgets.Task.MaxTokens = 1
		noErr(t, task.Hold(r.e, r.task+"/soldier-1", false))
		s := r.until("a budget wait", func(s formula.RunStep) bool { return strings.Contains(s.Repairing.Note, "budget: max_tokens 1") })
		if len(s.Repairs) != 0 || r.seat(r.task, "soldier-1").Gen != 1 {
			t.Fatalf("claimed over budget: %+v", s.Repairs)
		}
		r.e.Config.Budgets.Task.MaxTokens = 1000
		r.until("a repaired pass", func(s formula.RunStep) bool { return s.Repairing.State == formula.RepairPassed })
	})
	// The later answer has the higher name, which a tie in time would lose.
	for name, tick := range map[string]time.Duration{"in one tick": 0, "a tick apart": 4 * time.Millisecond} {
		row("a hand-in taken after a refused one is repaired, "+name, func(t *testing.T) {
			r := newRepair(t, "1", newEach, stampBy(tick, nil))
			old, tip := r.commit(), r.commit()
			r.hand("a", old, "refused: ")
			r.hand("b", tip, "ok")
			if s := r.until("a claim", func(s formula.RunStep) bool { return len(s.Repairs) > 0 }); s.Repairs[0].Sha != tip {
				t.Fatalf("claims %+v, want %s", s.Repairs, tip)
			}
		})
	}
	row("a hand-in refused after a taken one is blocked, and stays so past a crash", func(t *testing.T) {
		r := newRepair(t, "", newEach, stampBy(0, func(f *fixture) {
			p := f.e.Config.Projects["p"]
			p.RequiredChecks = []config.RequiredCheck{{Name: "second", Command: []string{"sh", "-c", refusesSecond}}}
			f.e.Config.Projects["p"] = p
		}))
		latest := func(when, sha string) {
			t.Helper()
			tk, err := task.Load(r.e, r.task)
			noErr(t, err)
			wr, err := tk.RepairWriter()
			noErr(t, err)
			b, err := task.BlockedHandin(r.e, r.task, tk.UUID)
			if noErr(t, err); wr.LastSha != sha || !wr.Refused || b == nil || b.Sha != sha {
				t.Fatalf("%s: writer %+v, blocked %+v, want %s", when, wr, b, sha)
			}
		}
		taken := r.commit()
		r.hand("a", taken, "ok")
		refused := r.commit()
		r.hand("b", refused, "refused: ")
		latest("answered", refused)
		// The watcher died between a's answer and the removal of its request; the next starts later.
		noErr(t, store.WriteYAML(filepath.Join(r.sd(r.task, "soldier-1").Handin(), "a"), taskdir.Handin{Sha: taken, Gen: 1, Body: "did it"}))
		r.sys.stamp = func() time.Time { return time.Now().Add(2 * time.Hour) }
		r.w = newWatcher(context.Background(), r.e, r.sys)
		r.files()
		if exists(filepath.Join(r.sd(r.task, "soldier-1").Handin(), "a")) {
			t.Fatal("the answered request stayed")
		}
		latest("after the crash", refused)
	})
	row("a writer the lead restarted is the lead's", func(t *testing.T) {
		r := newRepair(t, "2", passAtTwo, nil)
		r.heldFail()
		noErr(t, os.WriteFile(filepath.Join(filepath.Dir(r.primary), "bin", "quiet"), nil, 0o600))
		noErr(t, task.Restart(context.Background(), r.e, r.task, "soldier-1", false, "", ""))
		testwait.Until(t, time.Minute, 20*time.Millisecond, func() bool {
			r.files()
			st := r.seat(r.task, "soldier-1")
			return st.Gen == 2 && st.Collected == 2
		}, "the lead's run never ended")
		noErr(t, task.Hold(r.e, r.task+"/soldier-1", false))
		s := r.until("the lead's commit", func(s formula.RunStep) bool { return strings.Contains(s.Repairing.Note, "writer was restarted") })
		for range 3 {
			r.files()
		}
		if len(s.Repairs) != 0 || r.seat(r.task, "soldier-1").Gen != 2 || len(r.notices()) != 0 {
			t.Fatalf("claims %+v, notices %q", s.Repairs, r.notices())
		}
	})
	row("a watcher stop before the claim leaves nothing, after it the restart completes", func(t *testing.T) {
		r := newRepair(t, "2", sameEach, nil)
		r.heldFail()
		s := r.step("build")
		sha, ref := r.step("rv").Sha, task.TaskRef{ID: r.task, UUID: s.Attempts[0].UUID}
		noErr(t, task.Hold(r.e, r.task+"/soldier-1", false))
		ask := func(cancelAtClaim bool) error {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			return task.RepairHandIn(ctx, r.e, task.RepairAsk{Ref: ref, Workflow: r.run + "/build", Sha: sha,
				Failing: func(*task.Task) (bool, error) {
					if !cancelAtClaim {
						cancel()
					}
					return true, nil
				},
				Claim: func(string, int) error { cancel(); return nil }})
		}
		if err := ask(false); err == nil || r.seat(r.task, "soldier-1").Gen != 1 || exists(r.sd(r.task, "soldier-1").Brief()) {
			t.Fatalf("stopped before the claim: %v", err)
		}
		noErr(t, ask(true))
		if g := r.seat(r.task, "soldier-1").Gen; g != 2 {
			t.Fatalf("stopped after the claim: generation %d", g)
		}
	})
	row("a restart that fails after the claim is told once and not replayed", func(t *testing.T) {
		r := newRepair(t, "2", sameEach, nil)
		r.heldFail()
		files := r.sd(r.task, "soldier-1").Files()
		noErr(t, os.RemoveAll(files))
		noErr(t, os.WriteFile(files, nil, 0o600))
		noErr(t, task.Hold(r.e, r.task+"/soldier-1", false))
		if s := r.ended("is not replayed"); len(s.Repairs) != 1 || !strings.Contains(r.read(r.notices()[0]), "munsu restart") {
			t.Fatalf("claims %+v", s.Repairs)
		}
	})
	row("two unstructured FAILs from one reader", func(t *testing.T) {
		r := newRepair(t, "3", `r='FAIL it is wrong'`, nil)
		if s := r.ended("two unstructured FAILs"); len(s.Repairs) != 1 {
			t.Fatalf("claims %+v", s.Repairs)
		}
	})
	row("a hand-in a plugin refuses is not repaired", func(t *testing.T) {
		r := newRepair(t, "2", passAtTwo, func(f *fixture) {
			f.plugin("gate", "done", map[string]string{"done": `{"refuse":"not yet"}`})
		})
		r.refused()
	})
	row("a check that exits 127 is not repaired", func(t *testing.T) {
		r := newRepair(t, "2", passAtTwo, func(f *fixture) {
			p := f.e.Config.Projects["p"]
			p.RequiredChecks = []config.RequiredCheck{{Name: "missing", Command: []string{"sh", "-c", "exit 127"}}}
			f.e.Config.Projects["p"] = p
		})
		r.refused()
	})
	row("a check ended at its timeout is not repaired", func(t *testing.T) {
		r := newRepair(t, "2", passAtTwo, func(f *fixture) {
			p := f.e.Config.Projects["p"]
			p.RequiredChecks = []config.RequiredCheck{{Name: "slow", Command: []string{"sh", "-c", "trap 'exit 143' TERM; sleep 30 & wait"}, Timeout: time.Second}}
			f.e.Config.Projects["p"] = p
		})
		r.refused()
	})
	row("a hand-in the checks refuse is repaired", func(t *testing.T) {
		r := newRepair(t, "1", passAtTwo, func(f *fixture) {
			p := f.e.Config.Projects["p"]
			p.RequiredChecks = []config.RequiredCheck{{Name: "two", Command: []string{"sh", "-c", "[ $(($(wc -l < work.txt))) -ge 2 ] || { echo too short; exit 1; }"}}}
			f.e.Config.Projects["p"] = p
		})
		s := r.until("a repaired pass", func(s formula.RunStep) bool { return s.Repairing.State == formula.RepairPassed })
		if brief := r.given("2"); len(s.Repairs) != 1 || !strings.Contains(brief, "Required check two failed") || !strings.Contains(brief, "> too short") {
			t.Fatalf("claims %+v, brief %q", s.Repairs, brief)
		}
	})
}
