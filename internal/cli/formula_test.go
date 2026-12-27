package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

func TestFormulaInputs(t *testing.T) {
	const valid = "name: flow\nvars: {topic: {}, layout: {default: solo}}\nsteps:\n- {id: run, brief: 'do ${topic}', layout: '${layout}'}\n"
	graph := func(n int) string {
		var b strings.Builder
		b.WriteString("name: flow\nsteps:\n")
		for i := range n {
			fmt.Fprintf(&b, "- {id: step-%d, brief: run}\n", i)
		}
		return b.String()
	}
	cases := []struct {
		name, raw, command, value, project, seat, want string
	}{
		{"invalid formula name", valid, "show", "../flow", "", "", "invalid formula name"},
		{"missing formula", valid, "show", "other", "", "", "no formula"},
		{"mismatched name", strings.Replace(valid, "name: flow", "name: other", 1), "show", "flow", "", "", "does not match"},
		{"empty graph", "name: flow\nsteps: []\n", "show", "flow", "", "", "define 1 to"},
		{"1000 steps", graph(1000), "show", "flow", "", "", "999 steps"},
		{"999 steps", graph(999), "show", "flow", "", "", ""},
		{"invalid variable name", strings.Replace(valid, "topic: {}", "bad-name: {}", 1), "show", "flow", "", "", "invalid variable name"},
		{"invalid step id", strings.Replace(valid, "id: run", "id: ../run", 1), "show", "flow", "", "", "invalid step id"},
		{"duplicate step", valid + "- {id: run, brief: again}\n", "show", "flow", "", "", "duplicate step"},
		{"malformed template", strings.Replace(valid, "${topic}", "${topic", 1), "show", "flow", "", "", "invalid variable reference"},
		{"undeclared template variable", strings.Replace(valid, "${topic}", "${other}", 1), "show", "flow", "", "", "unknown variable"},
		{"unknown need", valid + "- {id: later, needs: [other], brief: later}\n", "show", "flow", "", "", "needs unknown step"},
		{"valid graph", valid + "- {id: later, needs: [run], brief: later}\n", "show", "flow", "", "", ""},
		{"branch on a task step", valid + "- {id: later, needs: [run], when: {step: run, outcome: pass}, brief: later}\n", "show", "flow", "", "", "branches on task step"},
		{"branch on a gate", valid + "- {id: gate, kind: approval, of: run}\n- {id: later, needs: [gate], when: {step: gate, outcome: rejected}, brief: later}\n", "show", "flow", "", "", ""},
		{"missing value", valid, "run", "", "app", "", "missing variable"},
		{"malformed assignment", valid, "run", "topic", "app", "", "use name=value"},
		{"unknown assignment", valid, "run", "other=yes", "app", "", "unknown variable"},
		{"duplicate assignment", valid, "run", "topic=one,topic=two", "app", "", "was set twice"},
		{"empty rendered brief", strings.Replace(valid, "do ${topic}", "${topic}", 1), "run", "topic=", "app", "", "empty brief"},
		{"unknown project", valid, "run", "topic=one", "unknown", "", "no project"},
		{"from a seat", valid, "run", "topic=one", "app", "soldier-1", "outside a seat"},
		{"valid binding from lead", valid, "run", "topic=one=two", "app", "", ""},
		{"unsafe run ID", valid, "status", "../run", "", "", "invalid formula run ID"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			write(t, r.h.Layouts("solo.yaml"), []byte("name: solo\nroles:\n  soldier: {count: 1, access: write, hand_in: true, worktree: git-worktree, harness: claude, prompt: soldier.md}\n  reviewer: {count: 1, access: read, harness: claude, prompt: reviewer.md}\n"))
			write(t, r.h.Formulas("flow.yaml"), []byte(tc.raw))
			if tc.command == "run" && tc.want == "" {
				for _, a := range [][]string{{"init", "-q", "-b", "main"}, {"-c", "user.name=h", "-c", "user.email=h@x", "-c", "core.hooksPath=/dev/null", "commit", "-q", "--allow-empty", "-m", "i"}} {
					if out, err := exec.Command("git", append([]string{"-C", r.home}, a...)...).CombinedOutput(); err != nil {
						t.Fatalf("git %v: %v: %s", a, err, out)
					}
				}
			}
			args := []string{"formula", tc.command}
			if tc.seat != "" {
				t.Setenv("MUNSU_TASK", "fix.login")
				t.Setenv("MUNSU_SEAT", tc.seat)
			}
			if tc.command == "run" {
				args = append(args, "flow", "--project", tc.project)
				if tc.value != "" {
					for _, v := range strings.Split(tc.value, ",") {
						args = append(args, "--var", v)
					}
				}
			} else {
				args = append(args, tc.value)
			}
			code := r.run(args...)
			if tc.want == "" && code != 0 || tc.want != "" && (code != 1 || !strings.Contains(r.err.String(), tc.want)) {
				t.Fatalf("exit %d, want %q; stdout %s, stderr %s", code, tc.want, r.out.String(), r.err.String())
			}
			if tc.command != "run" || tc.seat != "" {
				return
			}
			if warned := strings.Contains(r.err.String(), noRing); warned != (tc.want == "") {
				t.Fatalf("a run from no pane warns: %v, stderr %s", warned, r.err.String())
			}
			// A bare status lists the runs there are, so a lost id is found again.
			want := []string{`"total": 0`, `"runs": []`}
			if tc.want == "" {
				want = []string{`"total": 1`, `"formula": "flow"`, `"project": "app"`}
			}
			code = r.run("formula", "status")
			for _, w := range want {
				if code != 0 || !strings.Contains(r.out.String(), w) {
					t.Errorf("formula status: exit %d, want %s: %s%s", code, w, r.out.String(), r.err.String())
				}
			}
		})
	}
}

// TestFormulaText: status names the profile a step runs as and the branch a replaced attempt left.
func TestFormulaText(t *testing.T) {
	var b strings.Builder
	formulaText(&b, &formula.Run{Steps: []formula.RunStep{{Step: formula.Step{ID: "a", Profile: "fast"}, Task: "x.2", Attempts: []formula.Attempt{{N: 1, Replaced: &formula.Replaced{Branches: []string{"munsu/x.1-soldier-1"}}}, {N: 2}}}}})
	mergeText(&b, &formula.RunReport{Run: &formula.Run{ID: "r", Head: "h1"}, State: formula.StateAwaiting, Merge: &formula.MergeCommand{Notes: []string{"n1"}}})
	mergeText(&b, &formula.RunReport{Run: &formula.Run{ID: "r", Head: "h2"}, State: formula.StateDone, Merge: &formula.MergeCommand{Command: "git x", After: "then y", Notes: []string{"n2"}}})
	for _, want := range []string{"attempt 2)", "profile fast", "attempt 1 kept munsu/x.1-soldier-1", "result h1\nnote: n1\napprove it with: munsu formula accept r --sha h1\nresult h2\nnote: n2\nmerge it with: git x\nthen y\n"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in %q", want, b.String())
		}
	}
}

func TestPlan(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	write(t, r.h.Layouts("pair.yaml"), []byte("name: pair\nroles:\n  soldier: {count: 1, access: write, hand_in: true, worktree: git-worktree, harness: claude, prompt: soldier.md}\n  reviewer: {count: 1, access: read, harness: claude, prompt: reviewer.md}\n"))
	const steps = "steps:\n- {id: a, brief: build it, layout: pair}\n- {id: b, needs: [a], brief: test it, layout: pair}\n"
	plan := func(stdin string, args ...string) (int, map[string]string) {
		t.Helper()
		r.a.in = strings.NewReader(stdin)
		code := r.run(append([]string{"plan", "-m", "ship it", "--file", "-", "--json"}, args...)...)
		var out map[string]string
		_ = json.Unmarshal(r.out.Bytes(), &out)
		return code, out
	}
	for _, tc := range []struct {
		name, stdin string
		args        []string
		want        string
	}{
		{"a project config.yaml lacks", steps, []string{"--project", "web"}, `no project \"web\"`},
		{"a gate in the steps", steps + "- {id: ok, kind: approval, of: a}\n", []string{"--project", "app"}, "do not read as a plan"},
		{"a name with no digest", steps, []string{"--project", "app", "--name", "plan-1"}, "name digest"},
	} {
		if code, _ := plan(tc.stdin, tc.args...); code != 1 || !strings.Contains(r.err.String(), tc.want) {
			t.Fatalf("%s: exit %d, want %q: %s", tc.name, code, tc.want, r.err.String())
		}
	}
	code, made := plan(steps, "--project", "app")
	if code != 0 || !strings.HasPrefix(made["name"], "plan-") || made["run"] != "munsu formula run "+made["name"]+" --project app --digest "+made["digest"] {
		t.Fatalf("exit %d, %v: %s", code, made, r.err.String())
	}
	if code := r.run("formula", "show", made["name"]); code != 0 || !strings.Contains(r.out.String(), `"digest": "`+made["digest"]+`"`) || !strings.Contains(r.out.String(), `"goal": "ship it"`) {
		t.Fatalf("show: exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	if code := r.run("formula", "list"); code != 0 || !strings.Contains(r.out.String(), `"project": "app"`) || !strings.Contains(r.out.String(), `"goal": "ship it"`) {
		t.Fatalf("list: exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	write(t, r.h.Formulas("plan-broken.yaml"), []byte("name: other\nsteps: []\n"))
	if code := r.run("formula", "list"); code != 0 || !strings.Contains(r.out.String(), `"name": "plan-broken",`) || !strings.Contains(r.out.String(), `"error": `) {
		t.Fatalf("list with a file that does not load: exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	noErr(t, os.Remove(r.h.Formulas("plan-broken.yaml")))
	code, revised := plan(strings.Replace(steps, "test it", "check it", 1), "--project", "app", "--name", made["name"], "--digest", made["digest"])
	if code != 0 || revised["name"] != made["name"] || revised["digest"] == made["digest"] {
		t.Fatalf("revision: exit %d, %v: %s", code, revised, r.err.String())
	}
	// The digest the Human read no longer names the plan, so it does not run.
	if code := r.run("formula", "run", made["name"], "--project", "app", "--digest", made["digest"]); code != 1 || !strings.Contains(r.err.String(), "changed") {
		t.Fatalf("run at the old digest: exit %d: %s", code, r.err.String())
	}
	// The attempt a retry names reaches the act: another attempt's is refused for that, this
	// one's is not.
	runID := task.NewUUID()
	write(t, r.h.FormulaRuns(runID, "run.yaml"), formula.Run{ID: runID, Project: "app", Formula: "x", Branch: "munsu/run-" + runID, Base: strings.Repeat("a", 40), Head: strings.Repeat("a", 40), Steps: []formula.RunStep{
		{Step: formula.Step{ID: "build", Brief: "b"}, Attempts: []formula.Attempt{{N: 1, Task: "gone", UUID: "u1", Queued: true}}}}})
	if code := r.run("formula", "retry", runID, "build", "--attempt", "u0"); code != 1 || !strings.Contains(r.err.String(), "has another attempt") {
		t.Fatalf("retry of another attempt: exit %d: %s", code, r.err.String())
	}
	if code := r.run("formula", "retry", runID, "build", "--attempt", "u1"); strings.Contains(r.err.String(), "has another attempt") {
		t.Fatalf("retry of this attempt: exit %d: %s", code, r.err.String())
	}
	// Only the lead plans and runs: a seat is refused both, and writes no request.
	t.Setenv("MUNSU_TASK", "fix.login")
	t.Setenv("MUNSU_SEAT", "soldier-1")
	if code, _ := plan(steps, "--project", "app"); code != 1 || !strings.Contains(r.err.String(), "munsu plan runs outside a seat") {
		t.Fatalf("seat plan: exit %d: %s", code, r.err.String())
	}
	if code := r.run("formula", "run", made["name"], "--project", "app", "--digest", revised["digest"]); code != 1 || !strings.Contains(r.err.String(), "munsu formula run runs outside a seat") {
		t.Fatalf("seat run: exit %d: %s", code, r.err.String())
	}
	if files, err := filepath.Glob(filepath.Join(string(taskdir.Dir(r.h.Tasks("fix.login")).Seat("soldier-1").ReqIn()), "*")); err != nil || len(files) != 0 {
		t.Fatalf("a refused seat wrote %v, %v", files, err)
	}
}
