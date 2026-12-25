package cli

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"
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
