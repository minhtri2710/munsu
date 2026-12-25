package formula

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestGates judges a live writer's hand-in through the records munsu writes: required-check
// evidence, review rounds and their dismissals, and the lead's bound decisions.
func TestGates(t *testing.T) {
	sha1, sha2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	check := config.RequiredCheck{Name: "unit", Command: []string{"go", "test"}}
	// setup makes a run of steps with its task step "build" live as task build.1, uuid u1.
	setup := func(t *testing.T, steps ...Step) (task.Env, Run, taskdir.Dir) {
		h := store.Home{Root: t.TempDir()}
		cfg := &config.Config{Projects: map[string]config.Project{"app": {Path: t.TempDir(), RequiredChecks: []config.RequiredCheck{check}}}}
		e := task.Env{Home: h, Config: cfg, Host: func(string) (pane.Host, error) { return noPane{}, nil }}
		r := onBranch(Run{ID: task.NewUUID(), Project: "app"}, sha1)
		for _, s := range steps {
			r.Steps = append(r.Steps, RunStep{Step: s})
		}
		r.Steps[0].Attempts = []Attempt{{N: 1, Task: "build.1", UUID: "u1", Queued: true}}
		noErr(t, os.MkdirAll(h.FormulaRuns(activeDir), 0o700))
		noErr(t, os.MkdirAll(h.FormulaRuns(r.ID), 0o700))
		noErr(t, store.WriteYAML(h.FormulaRuns(r.ID, "run.yaml"), r))
		noErr(t, os.WriteFile(h.FormulaRuns(activeDir, r.ID), nil, 0o600))
		d := taskdir.Dir(h.Tasks("build.1"))
		noErr(t, os.MkdirAll(string(d), 0o700))
		noErr(t, store.WriteYAML(d.TaskYAML(), task.Task{ID: "build.1", UUID: "u1", Project: "app", Workflow: r.ID + "/build"}))
		noErr(t, os.WriteFile(d.LayoutYAML(), []byte("name: solo\nroles:\n  writer: {count: 1, access: write, hand_in: true}\n"), 0o600))
		return e, r, d
	}
	status := func(t *testing.T, e task.Env, id, step string) RunStep {
		t.Helper()
		noErr(t, Advance(e, nil))
		r, err := ReadRun(e, id)
		noErr(t, err)
		return r.Steps[stepIndex(r.Steps, step)]
	}
	checks := func(t *testing.T, d taskdir.Dir, sha string, ok bool) {
		t.Helper()
		noErr(t, d.Mkdir(d.Checks(sha)[:len(d.Checks(sha))-len(sha+".yaml")]))
		noErr(t, d.WriteYAML(d.Checks(sha), taskdir.CheckRecord{UUID: "u1", Sha: sha, Passed: ok,
			Results: []taskdir.CheckResult{{Name: check.Name, Command: check.Command, OK: ok, ExitCode: map[bool]int{true: 0, false: 1}[ok]}}}))
	}
	t.Run("check", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			prepare func(t *testing.T, d taskdir.Dir)
			state   State
			outcome Outcome
			why     string
		}{
			{"no hand-in", func(*testing.T, taskdir.Dir) {}, StateRunning, "", "has not handed in"},
			{"no record", func(t *testing.T, d taskdir.Dir) { noErr(t, d.WriteHandedIn(sha1)) }, StateRunning, "", "munsu check --task build.1"},
			{"record of another run", func(t *testing.T, d taskdir.Dir) {
				noErr(t, d.WriteHandedIn(sha1))
				checks(t, d, sha1, true)
				noErr(t, d.WriteYAML(d.Checks(sha1), taskdir.CheckRecord{UUID: "old", Sha: sha1, Passed: true}))
			}, StateRunning, "", "stale"},
			{"failed", func(t *testing.T, d taskdir.Dir) { noErr(t, d.WriteHandedIn(sha1)); checks(t, d, sha1, false) }, StateDone, OutcomeFail, ""},
			{"passed", func(t *testing.T, d taskdir.Dir) { noErr(t, d.WriteHandedIn(sha1)); checks(t, d, sha1, true) }, StateDone, OutcomePass, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e, r, d := setup(t, Step{ID: "build", Brief: "b"}, Step{ID: "ci", Kind: KindCheck, Of: "build"},
					Step{ID: "fix", Needs: []string{"ci"}, When: &When{"ci", OutcomeFail}, Brief: "fix"})
				tc.prepare(t, d)
				// The one job is the stop of a step whose failed hand-in was dropped.
				noErr(t, Advance(e, func(l Launch) {
					if l != (Launch{Run: r.ID, Step: "build", Task: "build.1", UUID: "u1", Sha: sha1, Kind: KindMerge}) || tc.outcome != OutcomeFail {
						t.Fatalf("observer launched %+v", l)
					}
				}))
				s := status(t, e, r.ID, "ci")
				if s.State != tc.state || s.Outcome != tc.outcome || !strings.Contains(s.Error, tc.why) {
					t.Fatalf("ci %s %s %q, want %s %s %q", s.State, s.Outcome, s.Error, tc.state, tc.outcome, tc.why)
				}
			})
		}
		e, r, d := setup(t, Step{ID: "build", Brief: "b"}, Step{ID: "ci", Kind: KindCheck, Of: "build"})
		noErr(t, d.WriteHandedIn(sha1))
		checks(t, d, sha1, true)
		if s := status(t, e, r.ID, "ci"); s.Outcome != OutcomePass {
			t.Fatalf("ci %+v", s)
		}
		noErr(t, d.WriteHandedIn(sha2))
		if s := status(t, e, r.ID, "ci"); s.State != StateRunning || s.Sha != sha2 {
			t.Fatalf("a new hand-in left ci %s on %s", s.State, s.Sha)
		}
	})
	t.Run("trigger", func(t *testing.T) {
		e, r, d := setup(t, Step{ID: "build", Brief: "b"}, Step{ID: "ci", Kind: KindCheck, Of: "build", Trigger: true}, Step{ID: "ship", Needs: []string{"ci"}, Brief: "ship"})
		noErr(t, d.WriteHandedIn(sha1))
		jobs := func() (out []Launch) {
			noErr(t, Advance(e, func(l Launch) { out = append(out, l) }))
			return out
		}
		first := jobs()
		if len(first) != 1 || first[0].Sha != sha1 {
			t.Fatalf("offered %+v", first)
		}
		noErr(t, d.WriteHandedIn(sha2))
		noErr(t, first[0].Start(context.Background(), e))
		if err := task.CheckHandIn(context.Background(), e, task.TaskRef{ID: "build.1", UUID: "u1"}, r.ID+"/build", sha1); err == nil || !strings.Contains(err.Error(), "no longer has hand-in") {
			t.Fatalf("stale check: %v", err)
		}
		if err := task.ReviewHandIn(context.Background(), e, task.TaskRef{ID: "build.1", UUID: "old"}, r.ID+"/build", sha2); err == nil || !strings.Contains(err.Error(), "attempt") {
			t.Fatalf("stale review: %v", err)
		}
		next := jobs()
		if len(next) != 1 || next[0].Sha != sha2 {
			t.Fatalf("new hand-in: %+v", next)
		}
		// The empty project cannot resolve the commit. Only the claimant reaches Git;
		// the other worker and subsequent passes must not retry the missing result.
		e.Sys, e.Environ = task.OS(), []string{"PATH=" + os.Getenv("PATH"), "HOME=" + e.Home.Root}
		results := make(chan error, 2)
		for range 2 {
			go func() { results <- next[0].Start(context.Background(), e) }()
		}
		var claims int
		for range 2 {
			if err := <-results; err != nil {
				if !strings.Contains(err.Error(), "not in project") {
					t.Fatal(err)
				}
				claims++
			}
		}
		if claims != 1 {
			t.Fatalf("%d workers ran checks", claims)
		}
		saved, err := ReadRun(e, r.ID)
		noErr(t, err)
		if fired := saved.Steps[1].Fired; len(fired) != 1 || fired[0] != next[0] {
			t.Fatalf("claims: %+v", fired)
		}
		if got := jobs(); len(got) != 0 || !strings.Contains(status(t, e, r.ID, "ci").Error, "indeterminate") {
			t.Fatalf("uncertain launch repeated: %+v", got)
		}
		checks(t, d, sha2, true)
		if s := status(t, e, r.ID, "ship"); s.State != StateWaiting {
			t.Fatalf("ship before build is merged: %+v", s)
		}
		noErr(t, os.WriteFile(d.StopReason(), []byte(task.StopCommand+"\n"), 0o600))
		noErr(t, task.IndexDone(e, "build.1.1"))
		noErr(t, os.MkdirAll(e.Home.Done(), 0o700))
		noErr(t, os.Rename(string(d), e.Home.Done("build.1.1")))
		d = taskdir.Dir(e.Home.Done("build.1.1"))
		if s := status(t, e, r.ID, "ship"); s.State != StatePending {
			t.Fatalf("ship after check: %+v", s)
		}
		noErr(t, d.Remove(d.Checks(sha2)))
		if s := status(t, e, r.ID, "ship"); s.State != StateWaiting {
			t.Fatalf("ship after missing evidence: %+v", s)
		}
		if q, err := task.QueueRecords(e.Home); err != nil || len(q) != 0 {
			t.Fatalf("stale queue %+v, %v", q, err)
		}
	})
	t.Run("budget before automatic review", func(t *testing.T) {
		e, r, d := setup(t, Step{ID: "build", Brief: "b"}, Step{ID: "rv", Kind: KindReview, Of: "build", Trigger: true})
		e.Sys = task.OS()
		noErr(t, os.WriteFile(d.LayoutYAML(), []byte("name: solo\nreview_on_demand: true\nroles:\n  writer: {count: 1, access: write, hand_in: true}\n  reviewer: {count: 1, access: read}\n"), 0600))
		e.Config.Budgets.Workspace.MaxTokens = 1
		noErr(t, d.WriteHandedIn(sha1))
		checks(t, d, sha1, true)
		s := status(t, e, r.ID, "rv")
		if s.launch == nil {
			t.Fatalf("no launch: %+v", s)
		}
		noErr(t, s.launch.Start(context.Background(), e))
		s = status(t, e, r.ID, "rv")
		if s.launch != nil || len(s.Fired) != 0 || !strings.Contains(s.Error, "workspace budget") || !strings.Contains(s.Error, "retry after") {
			t.Fatalf("waiting: %+v", s)
		}
		noErr(t, d.WriteHandedIn(sha2))
		checks(t, d, sha2, true)
		s = status(t, e, r.ID, "rv")
		if s.launch == nil || s.launch.Sha != sha2 {
			t.Fatalf("new sha: %+v", s)
		}
		noErr(t, s.launch.Start(context.Background(), e))
		noErr(t, d.AppendRounds(taskdir.Round{N: 1, Sha: sha2, Outcome: taskdir.RoundOpen}, taskdir.Round{N: 1, Sha: sha2, Outcome: taskdir.RoundPass}))
		if s := status(t, e, r.ID, "rv"); s.launch != nil || s.Outcome != OutcomePass {
			t.Fatalf("manual pass: %+v", s)
		}
	})
	t.Run("max_rounds before automatic review", func(t *testing.T) {
		e, r, d := setup(t, Step{ID: "build", Brief: "b"}, Step{ID: "rv", Kind: KindReview, Of: "build", Trigger: true})
		noErr(t, os.WriteFile(d.LayoutYAML(), []byte("name: solo\nreview_on_demand: true\nroles:\n  writer: {count: 1, access: write, hand_in: true}\n  reviewer: {count: 1, access: read}\nlimits: {max_rounds: 1}\n"), 0600))
		noErr(t, d.AppendRounds(taskdir.Round{N: 1, Sha: sha1, Outcome: taskdir.RoundOpen}, taskdir.Round{N: 1, Sha: sha1, Outcome: taskdir.RoundFail}))
		noErr(t, d.WriteHandedIn(sha2))
		checks(t, d, sha2, true)
		s := status(t, e, r.ID, "rv")
		if s.launch != nil || !strings.Contains(s.Error, "--one-more "+sha2) {
			t.Fatalf("at the limit: %+v", s)
		}
		noErr(t, task.OneMore(e, filepath.Base(string(d)), sha2))
		if s = status(t, e, r.ID, "rv"); s.launch == nil || s.launch.Sha != sha2 {
			t.Fatalf("one more allowed: %+v", s)
		}
	})
	t.Run("review", func(t *testing.T) {
		for _, tc := range []struct {
			name, rounds string
			outcome      Outcome
		}{
			{"open", "1 " + sha1 + " open\n", ""},
			{"passed", "1 " + sha1 + " open\n1 " + sha1 + " PASS\n", OutcomePass},
			{"failed", "1 " + sha1 + " open\n1 " + sha1 + " FAIL\n", OutcomeFail},
			{"failed then dismissed", "1 " + sha1 + " open\n1 " + sha1 + " FAIL\n1 " + sha1 + " DISMISSED\n", OutcomePass},
			{"passed then failed", "1 " + sha1 + " open\n1 " + sha1 + " PASS\n2 " + sha1 + " open\n2 " + sha1 + " FAIL\n", OutcomeFail},
			{"passed another sha", "1 " + sha2 + " open\n1 " + sha2 + " PASS\n", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e, r, d := setup(t, Step{ID: "build", Brief: "b"}, Step{ID: "rv", Kind: KindReview, Of: "build"},
					Step{ID: "fix", Needs: []string{"rv"}, When: &When{"rv", OutcomeFail}, Brief: "fix"})
				noErr(t, d.WriteHandedIn(sha1))
				noErr(t, os.WriteFile(d.Round(), []byte(tc.rounds), 0o600))
				if s := status(t, e, r.ID, "rv"); s.Outcome != tc.outcome {
					t.Fatalf("rv %s %s %q, want %q", s.State, s.Outcome, s.Error, tc.outcome)
				}
			})
		}
		// A pass the run recorded is failed again once a later round fails its sha.
		e, r, d := setup(t, Step{ID: "build", Brief: "b"}, Step{ID: "rv", Kind: KindReview, Of: "build"})
		noErr(t, d.WriteHandedIn(sha1))
		noErr(t, os.WriteFile(d.Round(), []byte("1 "+sha1+" open\n1 "+sha1+" PASS\n"), 0o600))
		if s := status(t, e, r.ID, "rv"); s.Outcome != OutcomePass {
			t.Fatalf("rv %+v", s)
		}
		noErr(t, os.WriteFile(d.Round(), []byte("1 "+sha1+" open\n1 "+sha1+" PASS\n2 "+sha1+" open\n2 "+sha1+" FAIL\n"), 0o600))
		if s := status(t, e, r.ID, "rv"); s.Outcome != OutcomeFail || len(s.Attempts) != 2 {
			t.Fatalf("a pass round 2 failed reads %s with %d outcomes", s.Outcome, len(s.Attempts))
		}
	})
	t.Run("approval", func(t *testing.T) {
		now := time.Now()
		at := func(t time.Time) func() time.Time { return func() time.Time { return t } }
		lead := func(e task.Env) task.Env { return e }
		seat := func(e task.Env) task.Env { e.Task, e.Seat = "build.1", "writer-1"; return e }
		ask := func(id string, change ...func(*Ask)) Ask {
			a := Ask{Run: id, Step: "go", Task: "build.1", Sha: sha1, Approve: true}
			for _, f := range change {
				f(&a)
			}
			return a
		}
		approval := []Step{{ID: "build", Brief: "b"}, {ID: "go", Kind: KindApproval, Of: "build"},
			{ID: "ship", Needs: []string{"go"}, When: &When{"go", OutcomeApproved}, Brief: "ship"}}
		for _, tc := range []struct {
			name string
			as   func(task.Env) task.Env
			a    func(id string) Ask
			want string
		}{
			{"from a seat", seat, func(id string) Ask { return ask(id) }, "only the lead"},
			{"another sha", lead, func(id string) Ask { return ask(id, func(a *Ask) { a.Sha = sha2 }) }, "not " + sha2},
			{"another attempt", lead, func(id string) Ask { return ask(id, func(a *Ask) { a.Task = "build.2" }) }, "not build.2"},
			{"no attempt", lead, func(id string) Ask { return ask(id, func(a *Ask) { a.Task = "" }) }, "awaits attempt build.1"},
			{"a later revision", lead, func(id string) Ask { return ask(id, func(a *Ask) { a.Revision = 1 }) }, "not 1"},
			{"a task step", lead, func(id string) Ask { return ask(id, func(a *Ask) { a.Step = "build" }) }, "only an approval step"},
			{"unknown step", lead, func(id string) Ask { return ask(id, func(a *Ask) { a.Step = "nope" }) }, "no step"},
			{"bound", lead, func(id string) Ask { return ask(id) }, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e, r, d := setup(t, approval...)
				noErr(t, d.WriteHandedIn(sha1))
				p, err := Request(tc.as(e), tc.a(r.ID), at(now))
				if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
					t.Fatalf("Request: %v, want %q", err, tc.want)
				}
				got, err := ReadRun(e, r.ID)
				noErr(t, err)
				if g := got.Steps[1]; len(g.Attempts) != 0 || g.State != StateRunning || (tc.want == "") != (g.Pending != nil) {
					t.Fatalf("a request decided or was not kept: %+v", g)
				}
				if tc.want == "" && (p.Task != "build.1" || p.UUID != "u1" || p.Sha != sha1 || p.Revision != 0 || !p.Expires.After(now)) {
					t.Fatalf("request %+v", p)
				}
			})
		}
		// confirm applies a request made at now, as the lead's clock reads when it holds the lock.
		for _, tc := range []struct {
			name  string
			after func(t *testing.T, e task.Env, r Run, d taskdir.Dir)
			id    func(p *Pending) string
			clock time.Time
			want  string
		}{
			{"from a seat", nil, nil, now, "only the lead"},
			{"another request id", nil, func(*Pending) string { return task.NewUUID() }, now, "no pending request"},
			{"past its expiry", nil, nil, now.Add(confirmTTL), "expired"},
			{"a retry on the same sha", func(t *testing.T, e task.Env, r Run, d taskdir.Dir) {
				noErr(t, locked(e, r.ID, func(r *Run) error {
					r.Steps[0].Attempts = append(r.Steps[0].Attempts, Attempt{N: 2, Task: "build.2", UUID: "u2", Queued: true})
					return r.write(e)
				}))
				d2 := taskdir.Dir(e.Home.Tasks("build.2"))
				noErr(t, os.MkdirAll(string(d2), 0o700))
				noErr(t, store.WriteYAML(d2.TaskYAML(), task.Task{ID: "build.2", UUID: "u2", Project: "app", Workflow: r.ID + "/build"}))
				noErr(t, os.WriteFile(d2.LayoutYAML(), []byte("name: solo\nroles:\n  writer: {count: 1, access: write, hand_in: true}\n"), 0o600))
				noErr(t, d2.WriteHandedIn(sha1))
			}, nil, now, "awaits another run of build.2"},
			{"a new hand-in", func(t *testing.T, _ task.Env, _ Run, d taskdir.Dir) { noErr(t, d.WriteHandedIn(sha2)) }, nil, now, "its hand-in is " + sha2},
			{"a newer request", func(t *testing.T, e task.Env, r Run, _ taskdir.Dir) {
				_, err := Request(e, ask(r.ID, func(a *Ask) { a.Approve = false }), at(now))
				noErr(t, err)
			}, nil, now, "no pending request"},
			{"in time", nil, nil, now.Add(confirmTTL - time.Second), ""},
		} {
			t.Run("confirm "+tc.name, func(t *testing.T) {
				e, r, d := setup(t, approval...)
				noErr(t, d.WriteHandedIn(sha1))
				p, err := Request(e, ask(r.ID), at(now))
				noErr(t, err)
				if tc.after != nil {
					tc.after(t, e, r, d)
				}
				id := p.ID
				if tc.id != nil {
					id = tc.id(p)
				}
				as := e
				if tc.name == "from a seat" {
					as = seat(e)
				}
				got, err := Confirm(as, r.ID, "go", id, at(tc.clock))
				if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
					t.Fatalf("Confirm: %v, want %q", err, tc.want)
				}
				if tc.want == "" && (got.Steps[1].Outcome != OutcomeApproved || got.Steps[1].Pending != nil || got.Steps[2].State != StateWaiting) {
					t.Fatalf("after the confirmation: %+v", got.Steps)
				}
			})
		}
		e, r, d := setup(t, approval...)
		noErr(t, d.WriteHandedIn(sha1))
		// A request whose expiry passed while its confirmation waited on the run lock is refused
		// once it has the lock; a request made again then confirms.
		p, err := Request(e, ask(r.ID), at(now))
		noErr(t, err)
		lk, err := lockRun(e, r.ID)
		noErr(t, err)
		clock := make(chan time.Time, 1)
		done := make(chan error)
		go func() {
			_, err := Confirm(e, r.ID, "go", p.ID, func() time.Time { return <-clock })
			done <- err
		}()
		clock <- p.Expires
		store.Unflock(lk)
		if err := <-done; err == nil || !strings.Contains(err.Error(), "expired") {
			t.Fatalf("a confirmation past its expiry once the lock freed: %v", err)
		}
		p, err = Request(e, ask(r.ID), at(now.Add(time.Hour)))
		noErr(t, err)
		// Concurrent confirmations of one request apply it once.
		var wg sync.WaitGroup
		errs := make([]error, 6)
		for i := range errs {
			wg.Go(func() { _, errs[i] = Confirm(e, r.ID, "go", p.ID, at(now.Add(time.Hour))) })
		}
		wg.Wait()
		won := 0
		for _, err := range errs {
			if err == nil {
				won++
			} else if !strings.Contains(err.Error(), "not awaiting") {
				t.Fatalf("concurrent confirmation: %v", err)
			}
		}
		got, err := ReadRun(e, r.ID)
		noErr(t, err)
		if g := got.Steps[1]; won != 1 || len(g.Attempts) != 1 || g.State != StateDone || g.Outcome != OutcomeApproved {
			t.Fatalf("%d confirmations won, step %+v", won, g)
		}
		// A new hand-in voids the decision: the step awaits one on it, at the next revision.
		noErr(t, d.WriteHandedIn(sha2))
		if _, err := Request(e, ask(r.ID, func(a *Ask) { a.Revision = 1 }), at(now)); err == nil || !strings.Contains(err.Error(), "not "+sha1) {
			t.Fatalf("a request on the old hand-in: %v", err)
		}
		p, err = Request(e, ask(r.ID, func(a *Ask) { a.Sha, a.Revision = sha2, 1 }), at(now))
		noErr(t, err)
		got, err = Confirm(e, r.ID, "go", p.ID, at(now))
		noErr(t, err)
		if g := got.Steps[1]; g.Outcome != OutcomeApproved || g.Sha != sha2 {
			t.Fatalf("decision on the new hand-in: %+v", g)
		}
	})
	t.Run("merge", func(t *testing.T) {
		e, r, d := setup(t, Step{ID: "build", Brief: "b"}, Step{ID: "ci", Kind: KindCheck, Of: "build"}, Step{ID: "go", Kind: KindApproval, Of: "build"})
		noErr(t, d.WriteHandedIn(sha1))
		// passes fails unless want is what may be merged, once the run recorded what it reads if record.
		passes := func(record bool, want string) {
			t.Helper()
			if record {
				noErr(t, Advance(e, nil))
			}
			got, err := ReadRun(e, r.ID)
			noErr(t, err)
			if sha, _ := got.passed(e, &got.Steps[0]); sha != want {
				t.Fatalf("passed %q, want %q", sha, want)
			}
		}
		passes(true, "")
		checks(t, d, sha1, true)
		passes(true, "")
		p, err := Request(e, Ask{Run: r.ID, Step: "go", Task: "build.1", Sha: sha1, Approve: true}, time.Now)
		noErr(t, err)
		_, err = Confirm(e, r.ID, "go", p.ID, time.Now)
		noErr(t, err)
		passes(true, sha1)
		noErr(t, d.WriteHandedIn(sha2))
		passes(false, "")
		noErr(t, d.WriteHandedIn(sha1))
		passes(false, sha1)
		// Another run of the task is not the attempt the gates judged.
		noErr(t, d.WriteYAML(d.TaskYAML(), task.Task{ID: "build.1", UUID: "u2", Project: "app", Workflow: r.ID + "/build"}))
		passes(false, "")
		noErr(t, d.WriteYAML(d.TaskYAML(), task.Task{ID: "build.1", UUID: "u1", Project: "app", Workflow: r.ID + "/build"}))
		passes(false, sha1)
		// Checks run again on the same sha that fail void the pass before the run records it, and after.
		checks(t, d, sha1, false)
		passes(false, "")
		passes(true, "")
	})
}
