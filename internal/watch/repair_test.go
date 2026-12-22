package watch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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

// The reviewer's reply by what the writer's commit holds: n is its lines of work.txt.
const (
	passAtTwo = `[ $n -ge 2 ] && r='PASS done' || r='FAIL\nFINDING F1: work.txt:1 too short, token sk-live-SECRET123456'`
	newEach   = `r="FAIL\\nFINDING F$n: work.txt:1 still short"`
	sameEach  = `r='FAIL\nFINDING F1: work.txt:1 still short'`
)

type repairRig struct {
	*fixture
	run, task string
}

// refusesSecond is a check that fails the writer's second commit alone.
const refusesSecond = `[ $(($(wc -l < work.txt))) -ne 2 ]`

// newRepair runs a formula whose build step repairs, its writer adding a line to work.txt on each
// run and its reviewer answering by reply.
func newRepair(t *testing.T, repair, reply string, setup func(f *fixture)) repairRig {
	t.Helper()
	f := newFixture(t)
	bin := filepath.Join(filepath.Dir(f.primary), "bin")
	noErr(t, os.MkdirAll(bin, 0o700))
	agent := "#!/bin/sh\n" +
		"if [ \"$MUNSU_SEAT\" = soldier-1 ]; then\n" +
		"  cp \"$MUNSU_BRIEF\" \"$(dirname \"$0\")/brief-$MUNSU_GEN\"\n" +
		"  [ -e \"$(dirname \"$0\")/quiet\" ] || { echo line >> work.txt && git add work.txt && git commit -qm work && printf 'sha: %s\\ngen: %s\\nbody: did it\\n' \"$(git rev-parse HEAD)\" \"$MUNSU_GEN\" > \"$(dirname \"$MUNSU_BUSY\")/done\"; }\n" +
		"  r=done\nelse\n  n=$(($(wc -l < work.txt)))\n  " + reply + "\nfi\n" +
		"printf '{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"result\":\"%s\",\"usage\":{\"input_tokens\":7,\"output_tokens\":3}}\\n' \"$r\"\n"
	v, err := os.ReadFile(f.e.Home.Verified())
	noErr(t, err)
	noErr(t, os.MkdirAll(f.e.Home.Formulas(), 0o700))
	for p, body := range map[string]string{
		filepath.Join(bin, "fakeagent"): agent,
		f.e.Home.Layouts("hw.yaml"):     "name: hw\nreview_on_demand: true\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree, prompt: soldier.md}\n  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md, headless: true}\n",
		f.e.Home.Verified():             string(v) + "- {harness: fake, version: \"1.0\", provider: git-worktree, args: " + fakeKey + ", headless: true}\n- {harness: fake, version: \"1.0\", provider: git-worktree, args: " + fakeKey + ", headless: true, writer: true}\n",
		f.e.Home.Formulas("rp.yaml"): "name: rp\nsteps:\n  - {id: build, layout: hw, repair: " + repair + ", brief: work}\n" +
			"  - {id: ci, kind: check, of: build, trigger: true}\n  - {id: rv, kind: review, of: build, needs: [ci], trigger: true}\n" +
			"  - {id: go, kind: approval, of: build, needs: [rv]}\n  - {id: ship, needs: [rv], layout: duo, brief: ship}\n",
	} {
		noErr(t, os.WriteFile(p, []byte(body), 0o700))
	}
	for i, kv := range f.e.Environ {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			f.e.Environ[i] = "PATH=" + bin + ":" + v
		}
	}
	p := f.e.Config.Projects["p"]
	p.RequiredChecks = []config.RequiredCheck{{Name: "ready", Command: []string{"test", "-f", "work.txt"}}}
	f.e.Config.Projects["p"] = p
	if setup != nil {
		setup(f)
	}
	noErr(t, store.WriteYAML(f.e.Home.Config(), f.e.Config))
	f.w.e = f.e
	r, err := formula.Instantiate(f.e, "rp", nil, task.StartOpts{Project: "p"})
	noErr(t, err)
	return repairRig{f, r.ID, r.Steps[0].Task}
}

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
		if len(s.Repairs) != 1 || r.step("go").State != formula.StateRunning || r.step("go").Outcome != "" || r.step("ship").State == formula.StateBlocked || r.step("ship").State == formula.StateWaiting {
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
		if s := r.step("build"); len(s.Repairs) != 1 || r.step("go").Outcome != formula.OutcomeRejected {
			t.Fatalf("after the rejection: %+v", s.Repairs)
		}
	})
	row("the limit", func(t *testing.T) {
		r := newRepair(t, "1", newEach, nil)
		if s := r.ended("1 of 1 repairs"); len(s.Repairs) != 1 {
			t.Fatalf("claims %+v", s.Repairs)
		}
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
		if len(s.Repairs) != 0 {
			t.Fatalf("claimed on hold: %+v", s.Repairs)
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
			if _, err := formula.Instantiate(r.e, "l", nil, task.StartOpts{Project: "p"}); (err == nil) != ok || !ok && !strings.Contains(err.Error(), "headless hand-in role") {
				t.Fatalf("layout %s: %v", layout, err)
			}
		}
	})
	row("repair unset restarts nothing", func(t *testing.T) {
		r := newRepair(t, "0", sameEach, nil)
		testwait.Until(t, time.Minute, 20*time.Millisecond, func() bool {
			r.files()
			return r.step("rv").Outcome == formula.OutcomeFail
		}, "the review never failed")
		for range 5 {
			r.files()
		}
		var run map[string]any
		noErr(t, store.ReadYAML(r.e.Home.FormulaRuns(r.run, "run.yaml"), 1<<20, &run))
		raw := r.read(r.e.Home.FormulaRuns(r.run, "run.yaml"))
		if strings.Contains(raw, "repair") || r.step("build").Repairing != nil || r.seat(r.task, "soldier-1").Gen != 1 || len(r.notices()) != 0 {
			t.Fatalf("run.yaml %s", raw)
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
		s := r.until("the lead's commit", func(s formula.RunStep) bool { return strings.Contains(s.Repairing.Note, "you restarted") })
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
