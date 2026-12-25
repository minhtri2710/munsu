package formula

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

type noPane struct{ pane.Host }

func (noPane) Adopt() (pane.Addr, error) { return pane.Addr{}, pane.ErrNoPane }

// TestMain keeps the caller's git config, whose hooks and drivers would run, out of the fixtures.
func TestMain(m *testing.M) {
	os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	os.Exit(m.Run())
}

// gitRepo makes dir a repo with one commit, which it returns.
func gitRepo(t testing.TB, dir string) string {
	t.Helper()
	noErr(t, os.MkdirAll(dir, 0o700))
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "i")
	return git(t, dir, "rev-parse", "HEAD")
}

func git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=h", "-c", "user.email=h@x"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// onBranch gives r the branch a run made at base has.
func onBranch(r Run, base string) Run {
	r.Branch, r.BaseBranch, r.Base, r.Head = "munsu/run-"+r.ID, "main", base, base
	return r
}

func TestArchivedStep(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	e := task.Env{Home: h, Config: &config.Config{}, Host: func(string) (pane.Host, error) { return noPane{}, nil }}
	s := Attempt{N: 1, Task: "unit.1", UUID: "expected", Queued: true}
	next := Attempt{N: 1, Task: "unit.2", UUID: "next", Queued: true}
	r := Run{ID: task.NewUUID(), Steps: []RunStep{
		{Step: Step{ID: "first", Brief: "first"}, Attempts: []Attempt{s}},
		{Step: Step{ID: "second", Needs: []string{"first"}, Brief: "second"}, Attempts: []Attempt{next}},
	}}
	noErr(t, os.MkdirAll(h.FormulaRuns(r.ID), 0o700))
	noErr(t, store.WriteYAML(h.FormulaRuns(r.ID, "run.yaml"), onBranch(r, strings.Repeat("a", 40))))
	noErr(t, task.IndexDone(e, "unit.1.123"))
	d := taskdir.Dir(h.Done("unit.1.123"))
	noErr(t, os.MkdirAll(string(d), 0o700))
	noErr(t, store.WriteYAML(d.TaskYAML(), task.Task{ID: s.Task, UUID: s.UUID}))
	noErr(t, os.WriteFile(d.LayoutYAML(), []byte("name: solo\nroles:\n  writer: {count: 1, access: write, hand_in: true}\n"), 0o600))
	noErr(t, task.EnqueueBatch(e, "app", "", []task.QueueTask{
		{TaskRef: task.TaskRef{ID: s.Task, UUID: s.UUID}, Brief: "first"},
		{TaskRef: task.TaskRef{ID: next.Task, UUID: next.UUID}, Brief: "second", After: []task.TaskRef{{ID: s.Task, UUID: s.UUID}}},
	}))
	for _, tc := range []struct {
		name          string
		reason        task.StopReason
		apply         bool
		first, second State
		queue         task.QueueState
	}{
		{"non-command stop", task.StopCouncil, false, StateFailed, StateBlocked, task.QueueBlocked},
		{"normal stop with pending apply", task.StopCommand, true, StateRunning, StatePending, task.QueueBlocked},
		{"normal stop after apply", task.StopCommand, false, StateDone, StatePending, task.QueueReady},
	} {
		t.Run(tc.name, func(t *testing.T) {
			noErr(t, os.WriteFile(d.StopReason(), []byte(tc.reason+"\n"), 0o600))
			if tc.apply {
				noErr(t, os.WriteFile(d.PendingApply(), []byte("plugins: [test]\n"), 0o600))
			} else if err := os.Remove(d.PendingApply()); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			got, err := ReadRun(e, r.ID)
			noErr(t, err)
			if got.Steps[0].State != tc.first || got.Steps[1].State != tc.second {
				t.Fatalf("steps %+v, want %s, %s", got.Steps, tc.first, tc.second)
			}
			q, err := task.Queue(e)
			if err != nil || len(q) != 1 || q[0].State != tc.queue || q[0].Stuck != (tc.second == StateBlocked) {
				t.Fatalf("queue %+v (%v), want one %s task", q, err, tc.queue)
			}
		})
	}
	for _, tc := range []struct {
		name, uuid, failure string
		state               State
		detail              string
	}{
		{"queued", "expected", "", StatePending, ""},
		{"queued launch failed", "expected", "start hook refused", StateFailed, "start hook refused"},
		{"different queued instance", "other", "", StateFailed, "not queued, live, or archived"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := store.Home{Root: t.TempDir()}
			r := Run{ID: task.NewUUID(), Steps: []RunStep{{Step: Step{ID: "only", Brief: "x"}, Attempts: []Attempt{{N: 1, Task: "unit.1", UUID: "expected", Queued: true}}}}}
			noErr(t, os.MkdirAll(h.FormulaRuns(r.ID), 0o700))
			noErr(t, store.WriteYAML(h.FormulaRuns(r.ID, "run.yaml"), onBranch(r, strings.Repeat("a", 40))))
			noErr(t, store.WriteYAML(h.Queue(), []map[string]string{{"id": "unit.1", "uuid": tc.uuid, "failure": tc.failure}}))
			got, err := ReadRun(task.Env{Home: h}, r.ID)
			noErr(t, err)
			s := got.Steps[0]
			if s.State != tc.state || !strings.Contains(s.Error, tc.detail) || tc.detail == "" && s.Error != "" {
				t.Fatalf("state %s, error %q; want %s, %q", s.State, s.Error, tc.state, tc.detail)
			}
		})
	}
}

func TestSettleTransitions(t *testing.T) {
	sha := strings.Repeat("a", 40)
	graph := []Step{
		{ID: "plan", Brief: "plan"},
		{ID: "go", Kind: KindApproval, Of: "plan"},
		{ID: "build", Needs: []string{"go"}, When: &When{"go", OutcomeApproved}, Brief: "build"},
		{ID: "abandon", Needs: []string{"go"}, When: &When{"go", OutcomeRejected}, Brief: "abandon"},
		{ID: "check", Kind: KindCheck, Of: "build"},
		{ID: "ship", Needs: []string{"check"}, When: &When{"check", OutcomePass}, Brief: "ship"},
		{ID: "fix", Needs: []string{"check"}, When: &When{"check", OutcomeFail}, Brief: "fix"},
		{ID: "final", Needs: []string{"ship", "fix"}, Join: JoinAny, Brief: "final"},
		{ID: "after", Needs: []string{"check"}, Brief: "after"},
		{ID: "all", Needs: []string{"ship", "fix"}, Brief: "all"},
	}
	handin := func(task.TaskRef) (string, error) { return sha, nil }
	task1 := func(id string) []Attempt { return []Attempt{{N: 1, Task: "r." + id, UUID: "u-" + id, Queued: true}} }
	gate := func(of string, o Outcome) []Attempt {
		return []Attempt{{N: 1, Task: "r." + of, UUID: "u-" + of, Sha: sha, Outcome: o}}
	}
	for _, tc := range []struct {
		name     string
		drop     string
		attempts map[string][]Attempt
		progress map[string]task.QueueState
		want     string
		run      State
	}{
		{"root pending", "", map[string][]Attempt{"plan": task1("plan")}, map[string]task.QueueState{"plan": task.QueuePending},
			"pending waiting waiting waiting waiting waiting waiting waiting waiting waiting", StateRunning},
		{"approval awaits the live writer's hand-in", "", map[string][]Attempt{"plan": task1("plan")}, map[string]task.QueueState{"plan": task.QueueRunning},
			"running running waiting waiting waiting waiting waiting waiting waiting waiting", StateRunning},
		{"approval of an older task run", "", map[string][]Attempt{"plan": task1("plan"), "go": {{N: 1, Task: "r.plan", UUID: "old", Sha: sha, Outcome: OutcomeApproved}}},
			map[string]task.QueueState{"plan": task.QueueDone},
			"done running waiting waiting waiting waiting waiting waiting waiting waiting", StateRunning},
		{"rejection skips the approved branch and all under it", "", map[string][]Attempt{"plan": task1("plan"), "go": gate("plan", OutcomeRejected)},
			map[string]task.QueueState{"plan": task.QueueDone},
			"done done skipped ready skipped skipped skipped skipped skipped skipped", StateRunning},
		{"rejection no step branches on", "abandon", map[string][]Attempt{"plan": task1("plan"), "go": gate("plan", OutcomeRejected)},
			map[string]task.QueueState{"plan": task.QueueDone},
			"done done skipped skipped skipped skipped skipped skipped skipped", StateFailed},
		{"check passes on the live writer", "", map[string][]Attempt{"plan": task1("plan"), "go": gate("plan", OutcomeApproved), "build": task1("build"), "check": gate("build", OutcomePass)},
			map[string]task.QueueState{"plan": task.QueueDone, "build": task.QueueRunning},
			"done done running skipped done waiting skipped waiting waiting waiting", StateRunning},
		{"what passed is merged", "", map[string][]Attempt{"plan": task1("plan"), "go": gate("plan", OutcomeApproved), "build": task1("build"), "check": gate("build", OutcomePass)},
			map[string]task.QueueState{"plan": task.QueueDone, "build": task.QueueDone},
			"done done done skipped done ready skipped waiting ready waiting", StateRunning},
		{"check fails", "", map[string][]Attempt{"plan": task1("plan"), "go": gate("plan", OutcomeApproved), "build": task1("build"), "check": gate("build", OutcomeFail)},
			map[string]task.QueueState{"plan": task.QueueDone, "build": task.QueueDone},
			"done done done skipped done skipped ready waiting skipped waiting", StateRunning},
		{"build fails", "", map[string][]Attempt{"plan": task1("plan"), "go": gate("plan", OutcomeApproved), "build": task1("build")},
			map[string]task.QueueState{"plan": task.QueueDone, "build": task.QueueFailed},
			"done done failed skipped blocked blocked blocked blocked blocked blocked", StateFailed},
		{"branch taken completes the run", "", map[string][]Attempt{"plan": task1("plan"), "go": gate("plan", OutcomeApproved), "build": task1("build"), "check": gate("build", OutcomePass),
			"ship": task1("ship"), "final": task1("final"), "after": task1("after")},
			map[string]task.QueueState{"plan": task.QueueDone, "build": task.QueueDone, "ship": task.QueueDone, "final": task.QueueDone, "after": task.QueueDone},
			"done done done skipped done done skipped done done skipped", StateAwaiting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Run{}
			for _, s := range graph {
				if s.ID != tc.drop {
					r.Steps = append(r.Steps, RunStep{Step: s, Attempts: tc.attempts[s.ID]})
				}
			}
			noErr(t, r.settle(func(ref task.TaskRef) task.QueueProgress {
				return task.QueueProgress{State: tc.progress[strings.TrimPrefix(ref.ID, "r.")]}
			}, handin, nil))
			var got []string
			for _, s := range r.Steps {
				got = append(got, string(s.State))
			}
			if want := strings.Fields(tc.want); !slices.Equal(got, want) || r.State() != tc.run {
				t.Fatalf("states %v run %s, want %v run %s", got, r.State(), want, tc.run)
			}
		})
	}
	for _, tc := range []struct {
		name    string
		attempt Attempt
		drop    *Dropped
		want    string
	}{
		{"gate outcome with no commit", Attempt{N: 1, Task: "r.plan", UUID: "u-plan", Outcome: OutcomeApproved}, nil, "not bound"},
		{"gate outcome of another kind", Attempt{N: 1, Task: "r.plan", UUID: "u-plan", Sha: sha, Outcome: OutcomePass}, nil, "has outcome"},
		{"misnumbered attempt", Attempt{N: 2, Task: "r.plan", UUID: "u-plan", Sha: sha, Outcome: OutcomeApproved}, nil, "is numbered"},
		{"bound gate outcome", Attempt{N: 1, Task: "r.plan", UUID: "u-plan", Sha: sha, Outcome: OutcomeApproved}, nil, ""},
		{"drop of another attempt", Attempt{N: 1, Task: "r.plan", UUID: "u-plan", Sha: sha, Outcome: OutcomeRejected}, &Dropped{UUID: "u-other", Sha: sha}, "invalid drop"},
		{"drop of no commit", Attempt{N: 1, Task: "r.plan", UUID: "u-plan", Sha: sha, Outcome: OutcomeRejected}, &Dropped{UUID: "u-plan", Sha: "HEAD"}, "invalid drop"},
		{"bound drop", Attempt{N: 1, Task: "r.plan", UUID: "u-plan", Sha: sha, Outcome: OutcomeRejected}, &Dropped{UUID: "u-plan", Sha: sha}, ""},
	} {
		r := Run{Steps: []RunStep{{Step: graph[0], Dropped: tc.drop, Attempts: task1("plan")}, {Step: graph[1], Attempts: []Attempt{tc.attempt}}}}
		err := r.settle(func(task.TaskRef) task.QueueProgress { return task.QueueProgress{State: task.QueueDone} }, handin, nil)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestInstantiate(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	gitRepo(t, h.Root)
	e := task.Env{Home: h, Environ: os.Environ(), Config: &config.Config{Defaults: config.Defaults{Worktree: "git-worktree"}, Projects: map[string]config.Project{"app": {Path: h.Root}}}, Host: func(string) (pane.Host, error) { return noPane{}, nil }}
	noErr(t, os.MkdirAll(h.Formulas(), 0700))
	path := h.Formulas("ship.yaml")
	noErr(t, os.WriteFile(path, []byte("name: ship\nsteps: [{id: build, brief: first}, {id: test, brief: next, needs: [build]}, {id: ok, kind: approval, of: build}, {id: ok2, kind: approval, of: test}]\n"), 0600))
	d, err := Load(h, "ship")
	noErr(t, err)
	id := task.NewUUID()
	run := func(id, digest string) error {
		_, err := Instantiate(e, "ship", nil, RunOptions{StartOpts: task.StartOpts{Project: "app", Harness: "fake"}, ID: id, Digest: digest})
		return err
	}
	noErr(t, store.WriteYAML(path, d))
	current, err := Load(h, "ship")
	noErr(t, err)
	for _, tc := range []struct{ id, digest, want string }{{"../bad", current.Digest, "invalid"}, {id, d.Digest, "changed"}, {id, current.Digest, ""}} {
		if tc.want != "" {
			if err := run(tc.id, tc.digest); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
			if _, err := os.Stat(h.FormulaRuns()); !os.IsNotExist(err) {
				t.Fatalf("runs after refusal: %v", err)
			}
			continue
		}
		noErr(t, os.WriteFile(h.Queue(), []byte("["), 0600))
		if err := run(id, tc.digest); err == nil {
			t.Fatal("accepted broken queue")
		}
		noErr(t, os.Remove(h.Queue()))
		results := make(chan error, 2)
		for range 2 {
			go func() { results <- run(id, tc.digest) }()
		}
		first, second := <-results, <-results
		if first != nil {
			first, second = second, first
		}
		noErr(t, first)
		if !errors.Is(second, ErrRunExists) {
			t.Fatalf("duplicate run: %v", second)
		}
		if err := run(id, d.Digest); !errors.Is(err, ErrChanged) || !strings.Contains(err.Error(), id) {
			t.Fatalf("the run's ID with another definition: %v", err)
		}
		runs, n, err := Runs(e, 2)
		noErr(t, err)
		q, err := task.Queue(e)
		noErr(t, err)
		if n != 1 || runs[0].ID != id || runs[0].Err != nil || len(q) != 2 || q[0].ID != runs[0].Run.Steps[0].Task || q[1].ID != runs[0].Run.Steps[1].Task {
			t.Fatalf("runs %+v queue %+v", runs, q)
		}
		// A save redefines no run, and a run form opened before it is refused.
		changed := current
		changed.Steps = []Step{{ID: "other", Brief: "new"}}
		_, err = Save(h, changed, current.Digest, true)
		noErr(t, err)
		if err := run(id, tc.digest); !errors.Is(err, ErrRunExists) {
			t.Fatalf("replay after a save: %v", err)
		}
		for _, o := range []struct {
			project, harness string
			vars             []string
		}{{"other", "fake", nil}, {"app", "other", nil}, {"app", "fake", []string{"topic=x"}}} {
			_, err := Instantiate(e, "ship", o.vars, RunOptions{StartOpts: task.StartOpts{Project: o.project, Harness: o.harness}, ID: id, Digest: tc.digest})
			if err == nil || errors.Is(err, ErrRunExists) || !strings.Contains(err.Error(), id+" exists and was made with another") {
				t.Fatalf("the run's ID asked with %+v: %v", o, err)
			}
		}
		kept, err := ReadRun(e, id)
		noErr(t, err)
		if !reflect.DeepEqual(kept.Steps, runs[0].Run.Steps) {
			t.Fatalf("steps after save: %+v", kept.Steps)
		}
		if _, err := Instantiate(e, "ship", nil, RunOptions{StartOpts: task.StartOpts{Project: "app", Harness: "fake"}, ID: task.NewUUID(), Digest: current.Digest}); !errors.Is(err, ErrChanged) {
			t.Fatalf("run of a form opened before the save: %v", err)
		}
	}
}

// fakePass gives harness fake a live pass at model in a tree of its own.
func fakePass(t *testing.T, h store.Home, model string) {
	t.Helper()
	noErr(t, os.MkdirAll(h.Harnesses(), 0o700))
	noErr(t, os.WriteFile(h.Harnesses("fake.yaml"), []byte("name: fake\nversion_cmd: [echo, 1.2.3]\ncommand: [fake]\nmodel: [--model, '{model}']\nisolate: {argv: [--isolated]}\n"), 0o600))
	a, err := harness.Load("fake", h.Harnesses())
	noErr(t, err)
	v, err := harness.LoadVerified(h)
	noErr(t, err)
	noErr(t, v.Record(h, harness.VerifiedRow{Harness: "fake", Version: "1.2.3", Provider: "git-worktree", Args: a.ArgsKey(model, "", nil), Date: "2026-12-25"}))
}

// TestInstantiateProfiles: steps of one layout run as their own profiles, and a plan is refused
// while one of them has no live pass, which a formula leaves to each step's start.
func TestInstantiateProfiles(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	gitRepo(t, h.Root)
	e := task.Env{Home: h, Environ: os.Environ(), Host: func(string) (pane.Host, error) { return noPane{}, nil },
		Config: &config.Config{Defaults: config.Defaults{Worktree: "git-worktree"}, Projects: map[string]config.Project{"app": {Path: h.Root}},
			Profiles: map[string]config.Profile{"fast": {Harness: "fake", Model: "pm", Use: "x"}}}}
	noErr(t, os.MkdirAll(h.Layouts(), 0o700))
	noErr(t, os.WriteFile(h.Layouts("one.yaml"), []byte("name: one\nroles:\n  writer: {count: 1, access: write, hand_in: true}\n"), 0o600))
	d := Definition{Name: "f", Steps: []Step{{ID: "a", Layout: "one", Profile: "fast", Brief: "x"}, {ID: "b", Layout: "one", Brief: "x"}, {ID: "ga", Kind: KindApproval, Of: "a"}, {ID: "gb", Kind: KindApproval, Of: "b"},
		{ID: "c", Layout: "one", Profile: "slow", Brief: "x"}, {ID: "gc", Kind: KindApproval, Of: "c"}}}
	run := func(want string) *Run {
		t.Helper()
		r, err := Instantiate(e, d.Name, nil, RunOptions{StartOpts: task.StartOpts{Project: "app", Harness: "fake"}})
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("%s: %v, want %q", d.Name, err, want)
		}
		return r
	}
	digest, err := Save(h, d, "", false)
	noErr(t, err)
	run("slow")
	d.Steps = d.Steps[:4]
	_, err = Save(h, d, digest, false)
	noErr(t, err)
	r := run("")
	if r.Steps[0].Harness != "" || r.Steps[1].Harness != "fake" {
		t.Errorf("harnesses %q and %q, want the profile's own and fake", r.Steps[0].Harness, r.Steps[1].Harness)
	}
	var q []map[string]any
	noErr(t, store.ReadYAML(h.Queue(), 1<<20, &q))
	if len(q) != 2 || q[0]["profile"] != "fast" || q[1]["profile"] != nil {
		t.Errorf("queued %+v, want profile fast and none", q)
	}
	d.Name, d.Plan = "plan-1", &Plan{ID: task.NewUUID(), Project: "app", Goal: "g"}
	_, err = SavePlan(h, d, "")
	noErr(t, err)
	fakePass(t, h, "")
	run("--profile fast")
	if _, n, err := Runs(e, 1); err != nil || n != 1 {
		t.Fatalf("%d runs after the refusal, %v", n, err)
	}
	fakePass(t, h, "pm")
	run("")
}

// TestInstantiateLayouts: a run takes only layouts whose steps work apart from the primary checkout
// and end, and a gate only where its task hands in a commit.
func TestInstantiateLayouts(t *testing.T) {
	const writer = "roles:\n  writer: {count: 1, access: write, hand_in: true%s}\n"
	const reader = "  reviewer: {count: 1, access: read}\n"
	const approval = ", {id: go, kind: approval, of: a}"
	for _, tc := range []struct{ name, worktree, layout, gate, want string }{
		{"a writer in the primary", "", fmt.Sprintf(writer, ""), "", "projects.app.worktree"},
		{"the same writer in a project with trees", "git-worktree", fmt.Sprintf(writer, ""), approval, ""},
		{"a writer with a tree of its own", "", fmt.Sprintf(writer, ", worktree: git-worktree"), approval, ""},
		{"a standing layout", "", "standing: true\nroles:\n  captain: {count: 1, access: none, can_start: true, can_manage: [stop]}\nchildren: {max: 1, layouts: [scout]}\n", "", "is standing"},
		{"a gate on a layout with no hand-in", "", "roles:\n  scout: {count: 1, access: read}\n", approval, "no hand-in role"},
		{"the layout with no gate", "", "roles:\n  scout: {count: 1, access: read}\n", "", ""},
		{"a review only munsu review opens", "git-worktree", fmt.Sprintf(writer, "") + reader + "review_on_demand: true\n", "", "kind: review, of: a and trigger: true"},
		{"the same with no trigger", "git-worktree", fmt.Sprintf(writer, "") + reader + "review_on_demand: true\n", ", {id: rv, kind: review, of: a}", "never be merged"},
		{"the same with one", "git-worktree", fmt.Sprintf(writer, "") + reader + "review_on_demand: true\n", ", {id: rv, kind: review, of: a, trigger: true}", ""},
		{"a hand-in no reader reviews", "git-worktree", fmt.Sprintf(writer, ""), "", "never be merged"},
		{"a hand-in its layout reviews", "git-worktree", fmt.Sprintf(writer, "") + reader, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := store.Home{Root: t.TempDir()}
			gitRepo(t, h.Root)
			e := task.Env{Home: h, Environ: os.Environ(), Config: &config.Config{Projects: map[string]config.Project{"app": {Path: h.Root, Worktree: tc.worktree}}}, Host: func(string) (pane.Host, error) { return noPane{}, nil }}
			noErr(t, os.MkdirAll(h.Formulas(), 0o700))
			noErr(t, os.MkdirAll(h.Layouts(), 0o700))
			noErr(t, os.WriteFile(h.Layouts("one.yaml"), []byte("name: one\n"+tc.layout), 0o600))
			noErr(t, os.WriteFile(h.Formulas("f.yaml"), []byte("name: f\nsteps: [{id: a, layout: one, brief: x}"+tc.gate+"]\n"), 0o600))
			_, err := Instantiate(e, "f", nil, RunOptions{StartOpts: task.StartOpts{Project: "app", Harness: "fake"}})
			if tc.want == "" {
				noErr(t, err)
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%v, want %q", err, tc.want)
			}
			if _, err := os.Stat(h.FormulaRuns()); !os.IsNotExist(err) {
				t.Fatalf("runs after the refusal: %v", err)
			}
		})
	}
}

// TestInstantiateKilled ends the process between two writes of a creation or its undo: the
// watcher's next pass leaves a run it continues or nothing, and the same ID then makes the run or
// names it.
func TestInstantiateKilled(t *testing.T) {
	for _, tc := range []struct {
		point      string
		undo, made bool
	}{{"active", false, false}, {"recorded", false, true}, {"branched", false, true}, {"undone", true, false}} {
		for _, pass := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, watcher first %t", tc.point, pass), func(t *testing.T) {
				h := store.Home{Root: t.TempDir()}
				base := gitRepo(t, h.Root)
				e := task.Env{Home: h, Environ: os.Environ(), Config: &config.Config{Defaults: config.Defaults{Worktree: "git-worktree"}, Projects: map[string]config.Project{"app": {Path: h.Root}}}, Host: func(string) (pane.Host, error) { return noPane{}, nil }}
				noErr(t, os.MkdirAll(h.Formulas(), 0o700))
				noErr(t, os.WriteFile(h.Formulas("ship.yaml"), []byte("name: ship\nsteps: [{id: build, brief: first}, {id: ok, kind: approval, of: build}]\n"), 0o600))
				d, err := Load(h, "ship")
				noErr(t, err)
				opts := RunOptions{StartOpts: task.StartOpts{Project: "app", Harness: "fake"}, ID: task.NewUUID(), Digest: d.Digest}
				if tc.undo {
					noErr(t, os.WriteFile(h.Queue(), []byte("["), 0o600))
				}
				killPoint = func(p string) {
					if p == tc.point {
						panic(p)
					}
				}
				t.Cleanup(func() { killPoint = func(string) {} })
				func() {
					defer func() {
						if p := recover(); p != tc.point {
							t.Fatalf("ended with %v, not at %s", p, tc.point)
						}
					}()
					Instantiate(e, "ship", nil, opts)
				}()
				killPoint = func(string) {}
				if tc.undo {
					noErr(t, os.Remove(h.Queue()))
				}
				queued := func() int {
					q, err := task.Queue(e)
					noErr(t, err)
					return len(q)
				}
				if pass {
					noErr(t, Advance(e, nil))
					_, err := os.Stat(h.FormulaRuns(activeDir, opts.ID))
					if n := queued(); (err == nil) != tc.made || (n == 1) != tc.made {
						t.Fatalf("after a pass: marker %v, %d queued", err, n)
					}
				}
				if _, err := Instantiate(e, "ship", nil, opts); tc.made != errors.Is(err, ErrRunExists) || !tc.made && err != nil {
					t.Fatalf("replay: %v", err)
				}
				noErr(t, Advance(e, nil))
				if n := queued(); n != 1 {
					t.Fatalf("%d tasks queued, want 1", n)
				}
				if got := git(t, h.Root, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/munsu/"); got != "refs/heads/munsu/run-"+opts.ID+" "+base {
					t.Fatalf("branches %q, want the run's at %s", got, base)
				}
			})
		}
	}
}

// TestAdvance drives runs through the real queue: a task attempt ends as a stop or a failed
// launch would leave it, and a gate's outcome is written as munsu approve would record it.
func TestAdvance(t *testing.T) {
	sha := strings.Repeat("b", 40)
	type fixture struct {
		e   task.Env
		r   Run
		ref func(step string) task.TaskRef
	}
	setup := func(t *testing.T, steps ...Step) fixture {
		h := store.Home{Root: t.TempDir()}
		e := task.Env{Home: h, Environ: os.Environ(), Config: &config.Config{Projects: map[string]config.Project{"app": {Path: h.Root}}}, Host: func(string) (pane.Host, error) { return noPane{}, nil }}
		r := onBranch(Run{ID: task.NewUUID(), Project: "app"}, gitRepo(t, h.Root))
		for _, s := range steps {
			r.Steps = append(r.Steps, RunStep{Step: s})
		}
		noErr(t, os.MkdirAll(h.FormulaRuns(activeDir), 0o700))
		noErr(t, os.MkdirAll(h.FormulaRuns(r.ID), 0o700))
		noErr(t, store.WriteYAML(h.FormulaRuns(r.ID, "run.yaml"), r))
		noErr(t, os.WriteFile(h.FormulaRuns(activeDir, r.ID), nil, 0o600))
		f := fixture{e: e, r: r}
		f.ref = func(step string) task.TaskRef {
			got, err := ReadRun(e, r.ID)
			noErr(t, err)
			a, ok := got.Steps[stepIndex(got.Steps, step)].current()
			if !ok {
				t.Fatalf("step %s has no attempt", step)
			}
			return task.TaskRef{ID: a.Task, UUID: a.UUID}
		}
		return f
	}
	advance := func(t *testing.T, f fixture) *Run {
		t.Helper()
		noErr(t, Advance(f.e, nil))
		got, err := ReadRun(f.e, f.r.ID)
		noErr(t, err)
		return got
	}
	queued := func(t *testing.T, f fixture) []string {
		t.Helper()
		recs, err := task.QueueRecords(f.e.Home)
		noErr(t, err)
		var ids []string
		for _, k := range recs {
			ids = append(ids, k.ID)
		}
		return ids
	}
	// finish ends ref's task as munsu stop with reason leaves it: archived and out of the queue.
	finish := func(t *testing.T, f fixture, ref task.TaskRef, reason task.StopReason) {
		t.Helper()
		noErr(t, task.Withdraw(f.e, ref))
		name := ref.ID + ".1"
		noErr(t, task.IndexDone(f.e, name))
		d := taskdir.Dir(f.e.Home.Done(name))
		noErr(t, os.MkdirAll(string(d), 0o700))
		noErr(t, store.WriteYAML(d.TaskYAML(), task.Task{ID: ref.ID, UUID: ref.UUID}))
		noErr(t, os.WriteFile(d.LayoutYAML(), []byte("name: solo\nroles:\n  writer: {count: 1, access: write, hand_in: true}\n"), 0o600))
		noErr(t, os.WriteFile(d.StopReason(), []byte(reason+"\n"), 0o600))
		noErr(t, d.WriteHandedIn(sha))
	}
	decide := func(t *testing.T, f fixture, step string, o Outcome) {
		t.Helper()
		noErr(t, locked(f.e, f.r.ID, func(r *Run) error {
			s := &r.Steps[stepIndex(r.Steps, step)]
			a, _ := r.Steps[stepIndex(r.Steps, s.Of)].current()
			s.Attempts = append(s.Attempts, Attempt{N: len(s.Attempts) + 1, Task: a.Task, UUID: a.UUID, Sha: sha, Outcome: o})
			return r.write(f.e)
		}))
	}
	states := func(r *Run) string {
		var out []string
		for _, s := range r.Steps {
			out = append(out, string(s.State))
		}
		return strings.Join(out, " ")
	}
	t.Run("branch launches the selected step once and never the other", func(t *testing.T) {
		f := setup(t,
			Step{ID: "plan", Brief: "plan"},
			Step{ID: "go", Kind: KindApproval, Of: "plan"},
			Step{ID: "build", Needs: []string{"plan", "go"}, When: &When{"go", OutcomeApproved}, Brief: "build"},
			Step{ID: "drop", Needs: []string{"go"}, When: &When{"go", OutcomeRejected}, Brief: "drop"},
			Step{ID: "report", Needs: []string{"build", "drop"}, Join: JoinAny, Brief: "report"})
		r := advance(t, f)
		if got := states(r); got != "pending waiting waiting waiting waiting" || len(queued(t, f)) != 1 {
			t.Fatalf("first pass: %s, queue %v", got, queued(t, f))
		}
		plan := f.ref("plan")
		finish(t, f, plan, task.StopCommand)
		r = advance(t, f)
		if got := states(r); got != "done running waiting waiting waiting" || len(queued(t, f)) != 0 {
			t.Fatalf("before the approval: %s, queue %v", got, queued(t, f))
		}
		decide(t, f, "go", OutcomeApproved)
		r = advance(t, f)
		build := f.ref("build")
		if got := states(r); got != "done done pending skipped waiting" || !slices.Equal(queued(t, f), []string{build.ID}) {
			t.Fatalf("after the approval: %s, queue %v", got, queued(t, f))
		}
		advance(t, f)
		if q := queued(t, f); !slices.Equal(q, []string{build.ID}) || f.ref("build") != build {
			t.Fatalf("a second pass queued %v, attempt %v; want %s once", q, f.ref("build"), build)
		}
		finish(t, f, build, task.StopCommand)
		r = advance(t, f)
		report := f.ref("report")
		if got := states(r); got != "done done done skipped pending" || !slices.Equal(queued(t, f), []string{report.ID}) {
			t.Fatalf("join any: %s, queue %v", got, queued(t, f))
		}
		finish(t, f, report, task.StopCommand)
		r = advance(t, f)
		if r.State() != StateAwaiting || r.Steps[3].Attempts != nil {
			t.Fatalf("run %s, unselected attempts %v", r.State(), r.Steps[3].Attempts)
		}
		if _, err := os.Stat(f.e.Home.FormulaRuns(activeDir, f.r.ID)); !os.IsNotExist(err) {
			t.Fatalf("a finished run stays active: %v", err)
		}
	})
	t.Run("a replaced approval withdraws the branch it no longer selects", func(t *testing.T) {
		f := setup(t,
			Step{ID: "plan", Brief: "plan"},
			Step{ID: "go", Kind: KindApproval, Of: "plan"},
			Step{ID: "build", Needs: []string{"go", "other"}, When: &When{"go", OutcomeApproved}, Brief: "build"},
			Step{ID: "other", Brief: "other"})
		advance(t, f)
		finish(t, f, f.ref("plan"), task.StopCommand)
		finish(t, f, f.ref("other"), task.StopCommand)
		decide(t, f, "go", OutcomeApproved)
		advance(t, f)
		build := f.ref("build")
		if !slices.Contains(queued(t, f), build.ID) {
			t.Fatalf("approved branch not queued: %v", queued(t, f))
		}
		decide(t, f, "go", OutcomeRejected)
		var q []map[string]any
		noErr(t, store.ReadYAML(f.e.Home.Queue(), 1<<20, &q))
		q[0]["starting"] = true
		noErr(t, store.WriteYAML(f.e.Home.Queue(), q))
		advance(t, f)
		if !slices.Contains(queued(t, f), build.ID) {
			t.Fatal("withdrew a starting attempt")
		}
		delete(q[0], "starting")
		noErr(t, store.WriteYAML(f.e.Home.Queue(), q))
		r := advance(t, f)
		if got := states(r); got != "done done skipped done" || slices.Contains(queued(t, f), build.ID) {
			t.Fatalf("after the rejection: %s, queue %v", got, queued(t, f))
		}
		if a, _ := r.Steps[2].current(); !a.Withdrawn {
			t.Fatalf("withdrawn attempt not recorded: %+v", a)
		}
	})
	failLaunch := func(t *testing.T, f fixture, ref task.TaskRef) {
		t.Helper()
		var q []map[string]any
		noErr(t, store.ReadYAML(f.e.Home.Queue(), 1<<20, &q))
		for _, k := range q {
			if k["id"] == ref.ID {
				k["failure"] = "start hook refused"
			}
		}
		noErr(t, store.WriteYAML(f.e.Home.Queue(), q))
	}
	t.Run("retry", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			retry   int
			end     func(t *testing.T, f fixture, ref task.TaskRef)
			again   bool
			manual  string
			attempt int
		}{
			{"failed launch is retried", 1, failLaunch, true, "", 2},
			{"retry used up", 0, failLaunch, false, "", 2},
			{"discard is never retried on its own", 2, func(t *testing.T, f fixture, ref task.TaskRef) { finish(t, f, ref, task.StopDiscard) }, false, "", 2},
			{"cancel is retried only by hand", 2, func(t *testing.T, f fixture, ref task.TaskRef) { noErr(t, task.CancelQueued(f.e, ref.ID)) }, false, "", 2},
			{"cancel is retried by hand before a pass saw it", 2, func(t *testing.T, f fixture, ref task.TaskRef) { noErr(t, task.CancelQueued(f.e, ref.ID)) }, false, "", 2},
			{"unknown end is never replaced", 2, func(t *testing.T, f fixture, ref task.TaskRef) {
				noErr(t, task.Withdraw(f.e, ref))
				noErr(t, task.IndexDone(f.e, ref.ID+".1"))
				noErr(t, os.MkdirAll(f.e.Home.Done(ref.ID+".1"), 0o700))
				noErr(t, os.WriteFile(f.e.Home.Done(ref.ID+".1", "task.yaml"), []byte("{bad"), 0o600))
			}, false, "may still act", 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := setup(t, Step{ID: "build", Retry: tc.retry, Brief: "build"}, Step{ID: "ship", Needs: []string{"build"}, Brief: "ship"})
				advance(t, f)
				first, ship := f.ref("build"), f.ref("ship")
				tc.end(t, f, first)
				var r *Run
				if strings.HasSuffix(tc.name, "before a pass saw it") {
					var err error
					r, err = ReadRun(f.e, f.r.ID)
					noErr(t, err)
				} else {
					r = advance(t, f)
				}
				next := f.ref("build")
				if (next != first) != tc.again {
					t.Fatalf("retried %v, want %v: %s", next != first, tc.again, states(r))
				}
				if !tc.again {
					if r.State() != StateFailed {
						t.Fatalf("run %s, want failed", r.State())
					}
					_, err := Retry(f.e, f.r.ID, "build", "", "")
					if tc.manual != "" {
						if err == nil || !strings.Contains(err.Error(), tc.manual) {
							t.Fatalf("manual retry: %v, want %q", err, tc.manual)
						}
						return
					}
					noErr(t, err)
					next = f.ref("build")
				}
				ship = f.ref("ship")
				if q := queued(t, f); !slices.Contains(q, next.ID) || !slices.Contains(q, ship.ID) || slices.Contains(q, first.ID) {
					t.Fatalf("queue %v after the retry of %s as %s", q, first.ID, next.ID)
				}
				got, err := ReadRun(f.e, f.r.ID)
				noErr(t, err)
				if n := len(got.Steps[0].Attempts); n != tc.attempt {
					t.Fatalf("%d attempts, want %d", n, tc.attempt)
				}
				recs, err := task.QueueProgressOf(f.e, []task.TaskRef{ship})
				noErr(t, err)
				if recs[0].State != task.QueuePending {
					t.Fatalf("ship %+v, want pending behind the new attempt", recs[0])
				}
				if _, err := os.Stat(f.e.Home.FormulaRuns(activeDir, f.r.ID)); err != nil {
					t.Fatalf("a retried run is not active: %v", err)
				}
			})
		}
	})
	t.Run("crash between the attempt and the queue", func(t *testing.T) {
		f := setup(t, Step{ID: "a", Brief: "a"})
		noErr(t, locked(f.e, f.r.ID, func(r *Run) error {
			r.Steps[0].Attempts = []Attempt{{N: 1, Task: "x.1", UUID: "u-x"}}
			return r.write(f.e)
		}))
		r := advance(t, f)
		if q := queued(t, f); !slices.Equal(q, []string{"x.1"}) || !r.Steps[0].Attempts[0].Queued {
			t.Fatalf("recovered queue %v, attempt %+v", q, r.Steps[0].Attempts[0])
		}
		noErr(t, locked(f.e, f.r.ID, func(r *Run) error {
			r.Steps[0].Attempts[0].Queued = false
			return r.write(f.e)
		}))
		advance(t, f)
		if q := queued(t, f); !slices.Equal(q, []string{"x.1"}) {
			t.Fatalf("a replayed enqueue queued %v", q)
		}
	})
	t.Run("concurrent passes queue each attempt once", func(t *testing.T) {
		f := setup(t, Step{ID: "a", Brief: "a"}, Step{ID: "b", Brief: "b"})
		var wg sync.WaitGroup
		errs := make([]error, 8)
		for i := range errs {
			wg.Go(func() { errs[i] = Advance(f.e, nil) })
		}
		wg.Wait()
		for _, err := range errs {
			noErr(t, err)
		}
		r, err := ReadRun(f.e, f.r.ID)
		noErr(t, err)
		if q := queued(t, f); len(q) != 2 || len(r.Steps[0].Attempts) != 1 || len(r.Steps[1].Attempts) != 1 {
			t.Fatalf("queue %v, attempts %+v", q, r.Steps)
		}
	})
	t.Run("a corrupt run is refused and the others still move", func(t *testing.T) {
		f := setup(t, Step{ID: "a", Brief: "a"})
		bad := task.NewUUID()
		noErr(t, os.MkdirAll(f.e.Home.FormulaRuns(bad), 0o700))
		noErr(t, os.WriteFile(f.e.Home.FormulaRuns(bad, "run.yaml"), []byte("id: "+bad+"\nbranch: munsu/run-"+bad+"\nbase: "+sha+"\nhead: "+sha+"\nsteps: [{id: a, kind: check, of: a}]\n"), 0o600))
		noErr(t, os.WriteFile(f.e.Home.FormulaRuns(activeDir, bad), nil, 0o600))
		if err := Advance(f.e, nil); err == nil || !strings.Contains(err.Error(), bad+": step \"a\" gates") {
			t.Fatalf("Advance = %v, want the corrupt run named", err)
		}
		if q := queued(t, f); len(q) != 1 {
			t.Fatalf("queue %v, want the good run's step", q)
		}
	})
}
