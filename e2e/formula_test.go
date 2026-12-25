package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/taskdir"
)

// quoted is a step's error or repair note as formula status prints it: marked as text of others.
type quoted struct{ Quoted string }

// Missing checks become runnable when the project adds a requirement after hand-in.
// The watcher must run it once before opening review, without deciding for the lead.
func TestFormulaTriggers(t *testing.T) {
	t.Parallel()
	present(t, "tmux")
	r := newRig(t, "tmux")
	h := munsuOf(r.home)
	r.write(h.Layouts("hw.yaml"), hwLayout("hw", 1, true))
	r.must("harness", "verify", "fake", "--project", "app", "--layout", "hw", "--headless")
	r.write(h.Formulas("auto.yaml"), `name: auto
steps:
  - id: build
    layout: hw
    brief: |-
      soldier: echo ok > ready && git add ready && git commit -qm ready && munsu done -m ready
      reviewer: echo 'PASS fine' > "$FAKE_DIR/reply"
  - {id: ci, kind: check, of: build, trigger: true}
  - {id: rv, kind: review, of: build, needs: [ci], trigger: true}
  - {id: go, kind: approval, of: build, needs: [rv]}
`)
	type run struct {
		ID    string
		Steps []struct {
			Task, State, Sha, Outcome string
			Error                     quoted
		}
	}
	var f run
	noErr(t, json.Unmarshal([]byte(r.must("formula", "run", "auto", "--project", "app")), &f))
	status := func() run {
		var s run
		noErr(t, json.Unmarshal([]byte(r.must("formula", "status", f.ID)), &s))
		return s
	}
	id := f.Steps[0].Task
	r.waitFor("hand-in awaiting configured checks", 2*time.Minute, func() bool {
		s := status()
		return strings.Contains(s.Steps[1].Error.Quoted, "no required_checks") && s.Steps[2].State == "waiting"
	})
	sha := r.unreviewed(id)
	r.write(h.Config(), fmt.Sprintf(`defaults: {host: tmux, worktree: git-worktree, layout: solo}
projects:
  app:
    path: %s
    required_checks: [{name: ready, command: [test, -f, ready], timeout: 15s}]
`, r.repo))
	if out, got := r.outcome(id, 1); out != "PASS" || got != sha {
		t.Fatalf("automatic round: %s on %s, want PASS on %s", out, got, sha)
	}
	r.killWatcher()
	r.waitFor("approval after watcher recovery", 20*time.Second, func() bool {
		s := status()
		return s.Steps[1].Outcome == "pass" && s.Steps[2].Outcome == "pass" && s.Steps[3].State == "running" && s.Steps[3].Sha == sha
	})
	events, err := r.taskDir(id).ReadEvents(0)
	noErr(t, err)
	var checks, rounds int
	for _, ev := range events {
		switch ev.Kind {
		case taskdir.EventChecksPassed:
			checks++
		case taskdir.EventRoundOpened:
			rounds++
		}
	}
	if checks != 1 || rounds != 1 {
		t.Fatalf("%d checks, %d rounds; want one each", checks, rounds)
	}
}

func TestFormulaDiamond(t *testing.T) {
	t.Parallel()
	present(t, "tmux")
	r := newRig(t, "tmux")
	data, err := os.ReadFile(filepath.Join("testdata", "diamond.yaml"))
	noErr(t, err)
	r.write(munsuOf(r.home).Formulas("diamond.yaml"), string(data))
	solo := read(munsuOf(r.home).Layouts("solo.yaml"))
	bare := strings.NewReplacer("name: solo", "name: bare", "harness: fake, ", "").Replace(solo)
	r.write(munsuOf(r.home).Layouts("bare.yaml"), bare)
	caller := r.path("caller", "fake")
	r.write(caller, "\"$@\"\n")
	type step struct {
		ID, Task, State string
		Error           quoted
	}
	type run struct {
		ID, State string
		Steps     []step
	}
	decode := func(out string) run {
		var result run
		if err := json.Unmarshal([]byte(out), &result); err != nil || result.ID == "" || len(result.Steps) != 4 {
			t.Fatalf("formula printed %s (%v)", out, err)
		}
		return result
	}
	for _, tc := range []struct {
		name, state string
		stop        []string
	}{
		{"finish", "done", nil},
		{"discard", "failed", []string{"--discard"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := *r
			sub.t = t
			r := &sub
			args := []string{"formula", "run", "diamond", "--project", "app", "--var", "topic=checkout", "--var", "layout=bare"}
			var f run
			if tc.state == "done" {
				cmd := exec.Command("/bin/sh", append([]string{caller, r.path("bin", "munsu")}, append(args, "--json")...)...)
				cmd.Env, cmd.Dir = r.env, r.repo
				var warned strings.Builder
				cmd.Stderr = &warned
				out, err := cmd.Output()
				if err != nil {
					t.Fatalf("formula run from fake: %v\n%s%s", err, out, warned.String())
				}
				f = decode(string(out))
			} else {
				f = decode(r.must(append(args, "--harness", "fake")...))
			}
			a, b, c, d := f.Steps[0].Task, f.Steps[1].Task, f.Steps[2].Task, f.Steps[3].Task
			wait := func(state string, want ...string) run {
				var status run
				r.waitFor("formula "+f.ID+" "+state, 20*time.Second, func() bool {
					status = decode(r.must("formula", "status", f.ID))
					if status.State == "failed" && state != "failed" {
						t.Fatalf("formula failed: %+v", status.Steps)
					}
					for i, s := range status.Steps {
						if s.State != want[i] {
							return false
						}
					}
					return status.State == state
				})
				return status
			}
			noTask := func(id string) {
				if _, ok := r.task(id); ok {
					t.Fatalf("task %s started before its dependencies completed", id)
				}
			}
			wait("running", "running", "pending", "pending", "pending")
			type queueItem struct {
				ID    string
				After []string
			}
			var queued []queueItem
			out := r.must("queue")
			if err := json.Unmarshal([]byte(out), &queued); err != nil {
				t.Fatalf("queue printed %s (%v)", out, err)
			}
			for id, after := range map[string][]string{b: {a}, c: {a}, d: {b, c}} {
				i := slices.IndexFunc(queued, func(k queueItem) bool { return k.ID == id })
				if i < 0 || !slices.Equal(queued[i].After, after) {
					t.Fatalf("queue %s: want %s after %v", out, id, after)
				}
			}
			noTask(b)
			noTask(c)
			noTask(d)
			r.waitFor("parameterized brief to run", 20*time.Second, func() bool {
				return read(r.fake(a, "soldier-1", "out")) == "prepare checkout\n"
			})
			if tc.state == "done" {
				r.killWatcher()
				wait("running", "running", "pending", "pending", "pending")
			}
			r.must(append([]string{"stop", a}, tc.stop...)...)
			if tc.state == "failed" {
				status := wait("failed", "failed", "blocked", "blocked", "blocked")
				if status.Steps[0].Error.Quoted == "" {
					t.Fatal("failed step has no reason")
				}
				noTask(b)
				noTask(c)
				noTask(d)
				return
			}
			wait("running", "done", "running", "running", "pending")
			noTask(d)
			r.must("stop", b)
			wait("running", "done", "done", "running", "pending")
			noTask(d)
			r.must("stop", c)
			wait("running", "done", "done", "done", "running")
			r.waitFor("join brief to run", 20*time.Second, func() bool {
				return read(r.fake(d, "soldier-1", "out")) == "summarize checkout\n"
			})
			r.must("stop", d)
			wait("awaiting", "done", "done", "done", "done")
			head := strings.TrimSpace(r.git(r.repo, "rev-parse", "munsu/run-"+f.ID))
			r.must("formula", "accept", f.ID, "--sha", head)
			wait("done", "done", "done", "done", "done")
		})
	}
}

// TestFormulaGates runs a gated workflow through the built CLI and the watcher: a headless
// writer's hand-in passes its review gate from a real round, the lead requests approval of that
// exact attempt, sha and revision and confirms it, and only the approved branch launches. A
// stale request, a forged or replaced confirmation and a second decision are refused.
func TestFormulaGates(t *testing.T) {
	t.Parallel()
	present(t, "tmux")
	r := newRig(t, "tmux")
	r.write(munsuOf(r.home).Layouts("hw.yaml"), hwLayout("hw", 1, true))
	r.must("harness", "verify", "fake", "--project", "app", "--layout", "hw", "--headless")
	r.write(munsuOf(r.home).Formulas("gated.yaml"), `name: gated
steps:
  - id: build
    layout: hw
    brief: |-
      soldier: printf 'g\\n' > g.txt && git add g.txt && git commit -qm g && munsu done -m g
      reviewer: echo 'PASS fine' > "$FAKE_DIR/reply"
  - {id: rv, kind: review, of: build}
  - {id: go, kind: approval, of: build, needs: [rv]}
  - {id: ship, needs: [go], when: {step: go, outcome: approved}, layout: hw, brief: 'soldier: echo ship'}
  - {id: drop, needs: [go], when: {step: go, outcome: rejected}, layout: hw, brief: 'soldier: echo drop'}
  - {id: shipped, kind: approval, of: ship}
  - {id: dropped, kind: approval, of: drop}
`)
	type step struct {
		ID, State, Outcome, Sha, Task string
		Error                         quoted
		Attempts                      []struct{ N int }
	}
	type run struct {
		ID, State string
		Steps     []step
	}
	status := func(id string) run {
		var f run
		noErr(t, json.Unmarshal([]byte(r.must("formula", "status", id)), &f))
		return f
	}
	var f run
	noErr(t, json.Unmarshal([]byte(r.must("formula", "run", "gated", "--project", "app")), &f))
	if len(f.Steps) != 7 || f.Steps[0].Task == "" || f.Steps[3].Task != "" {
		t.Fatalf("formula run printed %+v", f)
	}
	build := f.Steps[0].Task
	r.waitFor("the build hand-in", 2*time.Minute, func() bool {
		_, ok := r.task(build)
		return ok && r.unreviewed(build) != ""
	})
	sha := r.unreviewed(build)
	if s := status(f.ID); s.Steps[1].State != "running" || s.Steps[1].Sha != sha || s.Steps[2].State != "waiting" {
		t.Fatalf("before the review: %+v", s.Steps)
	}
	if _, err := r.munsu("formula", "approve", f.ID, "go", "--task", build, "--sha", sha, "--revision", "0"); err == nil || !strings.Contains(err.Error(), "not awaiting") {
		t.Fatalf("an approval before the review passed: %v", err)
	}
	r.must("review", build)
	if o, rsha := r.outcome(build, 1); o != "PASS" || rsha != sha {
		t.Fatalf("round 1 %s on %s", o, rsha)
	}
	r.waitFor("the review gate to pass", 20*time.Second, func() bool {
		s := status(f.ID)
		return s.Steps[1].Outcome == "pass" && s.Steps[2].State == "running" && s.Steps[2].Sha == sha
	})
	for _, bad := range [][]string{
		{"--task", build, "--sha", strings.Repeat("0", 40), "--revision", "0"},
		{"--task", build, "--sha", sha, "--revision", "1"},
		{"--task", build + ".2", "--sha", sha, "--revision", "0"},
		{"--sha", sha, "--revision", "0"},
	} {
		if _, err := r.munsu(append([]string{"formula", "approve", f.ID, "go"}, bad...)...); err == nil {
			t.Fatalf("a stale approval %v went through", bad)
		}
	}
	type pending struct{ ID, Outcome string }
	request := func(verb string) pending {
		var p pending
		noErr(t, json.Unmarshal([]byte(r.must("formula", verb, f.ID, "go", "--task", build, "--sha", sha, "--revision", "0")), &p))
		if p.ID == "" {
			t.Fatalf("formula %s printed no request", verb)
		}
		return p
	}
	replaced, approve := request("reject"), request("approve")
	for _, id := range []string{replaced.ID, "00000000-0000-4000-8000-000000000000"} {
		if _, err := r.munsu("formula", "confirm", f.ID, "go", "--request", id); err == nil || !strings.Contains(err.Error(), "no pending request") {
			t.Fatalf("confirming request %s: %v", id, err)
		}
	}
	if s := status(f.ID); s.Steps[2].State != "running" || len(s.Steps[2].Attempts) != 0 {
		t.Fatalf("a request decided: %+v", s.Steps[2])
	}
	r.must("formula", "confirm", f.ID, "go", "--request", approve.ID)
	if _, err := r.munsu("formula", "confirm", f.ID, "go", "--request", approve.ID); err == nil || !strings.Contains(err.Error(), "not awaiting") {
		t.Fatalf("a second confirmation: %v", err)
	}
	var ship string
	r.waitFor("the approved branch to launch", time.Minute, func() bool {
		s := status(f.ID)
		ship = s.Steps[3].Task
		_, ok := r.task(ship)
		return ship != "" && ok
	})
	r.waitFor("ship's tree to have build's work", time.Minute, func() bool {
		return read(filepath.Join(munsuOf(r.home).Trees(ship, "soldier-1"), "g.txt")) != ""
	})
	s := status(f.ID)
	if s.Steps[0].State != "done" || s.Steps[2].Outcome != "approved" || s.Steps[4].State != "skipped" || s.Steps[4].Task != "" || len(s.Steps[4].Attempts) != 0 {
		t.Fatalf("after the approval: %+v", s.Steps)
	}
}

// TestFormulaRepair runs a bounded repair through the built CLI and a real watcher: the fake
// writer adds a line on each run and the reviewer passes a commit once it has want of them.
func TestFormulaRepair(t *testing.T) {
	t.Parallel()
	present(t, "tmux")
	for _, tc := range []struct {
		name         string
		want, repair int
		kill         bool
		state        string
	}{
		{"fails, is repaired under a cap and awaits approval", 2, 2, false, "passed"},
		{"the limit is reached", 9, 1, false, "ended"},
		{"the watcher is killed after the claim", 2, 2, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, "tmux")
			h := munsuOf(r.home)
			r.write(h.Layouts("hw.yaml"), hwLayout("hw", 1, true))
			r.must("harness", "verify", "fake", "--project", "app", "--layout", "hw", "--headless")
			r.write(h.Config(), fmt.Sprintf(`defaults: {host: tmux, worktree: git-worktree, layout: solo}
budgets: {task: {max_tokens: 100000}}
projects:
  app:
    path: %s
    required_checks: [{name: file, command: [test, -f, g.txt], timeout: 15s}]
`, r.repo))
			r.write(h.Formulas("rp.yaml"), fmt.Sprintf(`name: rp
steps:
  - id: build
    layout: hw
    repair: %d
    brief: |-
      soldier: echo line >> g.txt && git add g.txt && git commit -qm g && munsu done -m g
      reviewer: if [ $(($(wc -l < g.txt))) -ge %d ]; then printf 'PASS fine' > "$FAKE_DIR/reply"; else printf '%%s' "FAIL\\nFINDING F$(($(wc -l < g.txt))): g.txt:1 short" > "$FAKE_DIR/reply"; fi
  - {id: ci, kind: check, of: build, trigger: true}
  - {id: rv, kind: review, of: build, needs: [ci], trigger: true}
  - {id: go, kind: approval, of: build, needs: [rv]}
`, tc.repair, tc.want))
			type step struct {
				ID, Task, State, Outcome, Sha string
				Repair                        *struct {
					Used, Max int
					State     string
					Note      quoted
				} `json:"repair_status"`
			}
			type run struct {
				ID    string
				Steps []step
			}
			var f run
			noErr(t, json.Unmarshal([]byte(r.must("formula", "run", "rp", "--project", "app")), &f))
			status := func() run {
				var s run
				noErr(t, json.Unmarshal([]byte(r.must("formula", "status", f.ID)), &s))
				return s
			}
			id := f.Steps[0].Task
			if tc.kill {
				r.waitFor("the claim", 3*time.Minute, func() bool { p := status().Steps[0].Repair; return p != nil && p.Used == 1 })
				r.killWatcher()
				// However far the restart got, it is one launch: finished, or told as interrupted.
				r.waitFor("the repair to settle", 3*time.Minute, func() bool {
					p := status().Steps[0].Repair
					return p.State == "passed" || p.State == "ended"
				})
				st, err := r.seatDir(id, "soldier-1").Seat()
				noErr(t, err)
				// The restart finished, or it never reached the writer's next generation. A kill between
				// the launch record and its ident leaves an uncertain launch instead, which settles
				// only by the lead's restart: that fails the wait above, to be read as itself.
				p := status().Steps[0].Repair
				finished := p.State == "passed" && st.Gen == 2
				interrupted := p.State == "ended" && st.Gen == 1 && strings.Contains(p.Note.Quoted, "interrupted")
				if p.Used != 1 || !finished && !interrupted {
					t.Fatalf("repair %+v at generation %d\n%s", p, st.Gen, r.evidence())
				}
				return
			}
			r.waitFor("repair "+tc.state, 4*time.Minute, func() bool {
				p := status().Steps[0].Repair
				return p != nil && p.State == tc.state
			})
			s := status()
			if p := s.Steps[0].Repair; p.Used != 1 || p.Max != tc.repair {
				t.Fatalf("repairs %+v", p)
			}
			if tc.state == "passed" && (s.Steps[3].State != "running" || s.Steps[3].Outcome != "" || s.Steps[3].Sha == "") {
				t.Fatalf("approval %+v", s.Steps[3])
			}
			st, err := r.seatDir(id, "soldier-1").Seat()
			noErr(t, err)
			if st.Gen != 2 {
				t.Fatalf("writer at generation %d", st.Gen)
			}
		})
	}
}
