package formula

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/store"
)

func TestLoadListAndRender(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	if names, err := List(h); err != nil || len(names) != 0 {
		t.Fatalf("empty List = %v, %v", names, err)
	}
	write := func(name, body string) {
		t.Helper()
		noErr(t, os.MkdirAll(h.Formulas(), 0o700))
		noErr(t, os.WriteFile(filepath.Join(h.Formulas(), name), []byte(body), 0o600))
	}
	write("ship.yaml", `name: ship
vars:
  topic: {}
  layout: {default: solo}
steps:
  - {id: build, layout: '${layout}', brief: 'Build ${topic}'}
  - {id: verify, needs: [build], brief: 'Verify ${topic}'}
`)
	write("ignored.txt", "nope")
	if names, err := List(h); err != nil || !slices.Equal(names, []string{"ship"}) {
		t.Fatalf("List = %v, %v", names, err)
	}
	d, err := Load(h, "ship")
	if err != nil {
		t.Fatalf("Load(ship): %v", err)
	}
	steps, err := d.render([]string{"topic=auth"}, false)
	if err != nil || len(steps) != 2 || steps[0].Layout != "solo" || steps[0].Brief != "Build auth" || steps[1].Brief != "Verify auth" {
		t.Fatalf("render = %+v, %v", steps, err)
	}
	for _, tc := range []struct {
		name string
		vars []string
		want string
	}{
		{"missing required", nil, `missing variable "topic"`},
		{"unknown var", []string{"topic=a", "extra=b"}, `unknown variable "extra"`},
		{"duplicate var", []string{"topic=a", "topic=b"}, `set twice`},
		{"bad format", []string{"noequals"}, `invalid --var`},
	} {
		if _, err := d.render(tc.vars, false); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("render %s: %v, want %q", tc.name, err, tc.want)
		}
	}
	for _, tc := range []struct {
		name, body, want string
	}{
		{"name-mismatch", "name: other\nsteps: [{id: a, brief: x}]\n", "does not match filename"},
		{"no-steps", "name: no-steps\nsteps: []\n", "define 1 to"},
		{"dup-step", "name: dup-step\nsteps: [{id: a, brief: x}, {id: a, brief: y}]\n", `duplicate step "a"`},
		{"unknown-need", "name: unknown-need\nsteps: [{id: a, needs: [missing], brief: x}]\n", `unknown step "missing"`},
		{"cycle", "name: cycle\nsteps: [{id: a, needs: [b], brief: x}, {id: b, needs: [a], brief: y}]\n", "dependency cycle"},
		{"empty-brief", "name: empty-brief\nsteps: [{id: a, brief: '   '}]\n", "empty brief"},
		{"bad-var-ref", "name: bad-var-ref\nsteps: [{id: a, brief: '${bad'}]\n", "invalid variable reference"},
		{"unknown-var-ref", "name: unknown-var-ref\nsteps: [{id: a, brief: '${nope}'}]\n", `unknown variable "nope"`},
		{"bad-kind", "name: bad-kind\nsteps: [{id: a, brief: x}, {id: b, kind: script, of: a}]\n", `kind "script"`},
		{"gate-brief", "name: gate-brief\nsteps: [{id: a, brief: x}, {id: b, kind: check, of: a, brief: x}]\n", "takes no brief"},
		{"gate-profile", "name: gate-profile\nsteps: [{id: a, profile: fast, brief: x}, {id: b, kind: check, of: a, profile: fast}]\n", "takes no brief, layout or profile"},
		{"bad-profile", "name: bad-profile\nsteps: [{id: a, profile: '${p}', brief: x}]\n", "invalid profile"},
		{"gate-no-of", "name: gate-no-of\nsteps: [{id: a, brief: x}, {id: b, kind: review}]\n", "needs of"},
		{"task-of", "name: task-of\nsteps: [{id: a, brief: x}, {id: b, of: a, brief: x}]\n", "takes no of"},
		{"of-unknown", "name: of-unknown\nsteps: [{id: a, brief: x}, {id: b, kind: check, of: z}]\n", `unknown step "z"`},
		{"of-gate", "name: of-gate\nsteps: [{id: a, brief: x}, {id: b, kind: check, of: a}, {id: c, kind: approval, of: b}]\n", "of names a task step"},
		{"bad-join", "name: bad-join\nsteps: [{id: a, brief: x}, {id: b, brief: x}, {id: c, needs: [a, b], join: first, brief: x}]\n", `join "first"`},
		{"any-of-one", "name: any-of-one\nsteps: [{id: a, brief: x}, {id: c, needs: [a], join: any, brief: x}]\n", "fewer than 2"},
		{"need-twice", "name: need-twice\nsteps: [{id: a, brief: x}, {id: c, needs: [a, a], brief: x}]\n", "twice"},
		{"when-not-need", "name: when-not-need\nsteps: [{id: a, brief: x}, {id: b, kind: check, of: a}, {id: c, needs: [a], when: {step: b, outcome: pass}, brief: x}]\n", "not one of its needs"},
		{"when-task", "name: when-task\nsteps: [{id: a, brief: x}, {id: c, needs: [a], when: {step: a, outcome: pass}, brief: x}]\n", "branches on task step"},
		{"when-outcome", "name: when-outcome\nsteps: [{id: a, brief: x}, {id: b, kind: check, of: a}, {id: c, needs: [b], when: {step: b, outcome: approved}, brief: x}]\n", "use pass or fail"},
		{"when-unknown-field", "name: when-unknown-field\nsteps: [{id: a, brief: x}, {id: b, kind: check, of: a}, {id: c, needs: [b], when: {step: b, outcome: pass, expr: x}, brief: x}]\n", "expr"},
		{"gate-after", "name: gate-after\nsteps: [{id: a, brief: x}, {id: b, needs: [a], brief: y}, {id: g, kind: approval, of: a, needs: [b]}]\n", "a gate cannot wait on a step that needs the step it gates"},
		{"passed-after", "name: passed-after\nsteps: [{id: a, brief: x}, {id: g, kind: check, of: a}, {id: b, needs: [g], brief: y}, {id: h, kind: approval, of: a, needs: [b]}]\n", "dependency cycle"},
		{"failed-after", "name: failed-after\nsteps: [{id: a, brief: x}, {id: g, kind: check, of: a}, {id: b, needs: [g], when: {step: g, outcome: fail}, brief: y}, {id: h, kind: approval, of: a, needs: [b]}]\n", ""},
		{"of-cycle", "name: of-cycle\nsteps: [{id: a, needs: [b], brief: x}, {id: b, kind: check, of: a}]\n", "dependency cycle"},
		{"trigger-approval", "name: trigger-approval\nsteps: [{id: a, brief: x}, {id: b, kind: approval, of: a, trigger: true}]\n", "trigger"},
		{"repair", "name: repair\nsteps: [{id: a, brief: x, repair: 8}, {id: b, kind: review, of: a, trigger: true}, {id: c, kind: approval, of: a, needs: [b]}]\n", ""},
		{"repair-negative", "name: repair-negative\nsteps: [{id: a, brief: x, repair: -1}]\n", "repair -1"},
		{"repair-nine", "name: repair-nine\nsteps: [{id: a, brief: x, repair: 9}, {id: b, kind: review, of: a, trigger: true}, {id: c, kind: approval, of: a, needs: [b]}]\n", "repair 9"},
		{"repair-on-gate", "name: repair-on-gate\nsteps: [{id: a, brief: x}, {id: b, kind: review, of: a, repair: 1}]\n", "takes no repair"},
		{"repair-no-trigger", "name: repair-no-trigger\nsteps: [{id: a, brief: x, repair: 1}, {id: b, kind: review, of: a}, {id: c, kind: approval, of: a, needs: [b]}]\n", "trigger: true"},
		{"repair-no-approval", "name: repair-no-approval\nsteps: [{id: a, brief: x, repair: 1}, {id: b, kind: review, of: a, trigger: true}]\n", "no approval step"},
		{"repair-fail-branch", "name: repair-fail-branch\nsteps: [{id: a, brief: x, repair: 1}, {id: b, kind: review, of: a, trigger: true}, {id: c, kind: approval, of: a, needs: [b]}, {id: d, brief: x, needs: [b], when: {step: b, outcome: fail}}]\n", "cannot branch on the fail"},
		{"trigger-review", "name: trigger-review\nsteps: [{id: a, brief: x}, {id: b, kind: review, of: a, trigger: true}]\n", ""},
		{"gated", "name: gated\nsteps: [{id: a, brief: x}, {id: b, kind: check, of: a}, {id: c, needs: [b], when: {step: b, outcome: fail}, brief: x}, {id: d, needs: [b, c], join: any, brief: x}]\n", ""},
	} {
		write(tc.name+".yaml", tc.body)
		if _, err := Load(h, tc.name); tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("Load(%s): %v, want %q", tc.name, err, tc.want)
		}
	}
	if _, err := Load(h, "BAD_NAME"); err == nil || !strings.Contains(err.Error(), "invalid formula name") {
		t.Errorf("bad name: %v", err)
	}
}

func noErr(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
