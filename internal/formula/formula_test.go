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
	steps, err := d.render([]string{"topic=auth"})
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
		if _, err := d.render(tc.vars); err == nil || !strings.Contains(err.Error(), tc.want) {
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
	} {
		write(tc.name+".yaml", tc.body)
		if _, err := Load(h, tc.name); err == nil || !strings.Contains(err.Error(), tc.want) {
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
