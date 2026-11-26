package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigRoleKeyWarns(t *testing.T) {
	r := newRig(t, false)
	write(t, r.h.Harnesses("bare.yaml"), []byte("name: bare\nversion_cmd: [echo, \"1.0\"]\ncommand: [bare]\nisolate: {argv: [--isolate]}\nprompt_arg: [\"{prompt}\"]\n"))
	t.Setenv("VISUAL", "")
	const edit = "defaults: {roles: {captain: {harness: bare, effort: high}}}\n"
	fakeEditor(t, edit, "", r.h.Config())
	r.a.in = strings.NewReader("")
	if code := r.run("config", "edit", "--editor"); code != 0 {
		t.Fatalf("config edit --editor exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	if got, _ := os.ReadFile(r.h.Config()); !strings.Contains(string(got), "effort: high") {
		t.Errorf("config.yaml not written:\n%s", got)
	}
	if !strings.Contains(r.out.String(), "has no effort key") {
		t.Errorf("the edit hid check's warning: %s", r.out.String())
	}
	r.out.Reset()
	if code := r.run("check", "--json"); code != 0 {
		t.Fatalf("check exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	var c struct{ Errors, Warnings []string }
	if err := json.Unmarshal(r.out.Bytes(), &c); err != nil {
		t.Fatal(err)
	}
	if w := strings.Join(c.Warnings, "\n"); len(c.Errors) != 0 || !strings.Contains(w, "role captain") || !strings.Contains(w, "harness bare") || !strings.Contains(w, `effort "high"`) || !strings.Contains(w, "defaults.roles.captain") {
		t.Errorf("errors %q, warnings %q", c.Errors, c.Warnings)
	}
	r.out.Reset()
	neg := filepath.Join(t.TempDir(), "neg.yaml")
	write(t, neg, []byte("max_tasks: -1\n"))
	if code := r.run("config", "edit", "--file", neg, "--json"); code != 0 || !strings.Contains(r.out.String(), `"changed": true`) || !strings.Contains(r.out.String(), "max_tasks -1") {
		t.Fatalf("config edit --file exit %d: %s%s", code, r.out.String(), r.err.String())
	}
}
