package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestConfigRoleKeyWarns: a config role model or effort that its harness has no key for is a
// check warning, not an error, so config edit --editor still writes it (start refuses it).
func TestConfigRoleKeyWarns(t *testing.T) {
	r := newRig(t, false)
	munsu := filepath.Join(r.home, ".munsu")
	write(t, filepath.Join(munsu, "harnesses", "bare.yaml"), []byte("name: bare\nversion_cmd: [echo, \"1.0\"]\ncommand: [bare]\nisolate: {argv: [--isolate]}\nprompt_arg: [\"{prompt}\"]\n"))
	t.Setenv("VISUAL", "")
	t.Setenv("TMPDIR", t.TempDir())
	const edit = "defaults: {roles: {captain: {harness: bare, effort: high}}}\n"
	fakeEditor(t, edit, "", filepath.Join(munsu, "config.yaml"))
	r.a.in = strings.NewReader("")
	if code := r.run("config", "edit", "--editor"); code != 0 {
		t.Fatalf("config edit --editor exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	if got, _ := os.ReadFile(filepath.Join(munsu, "config.yaml")); !strings.Contains(string(got), "effort: high") {
		t.Errorf("config.yaml not written:\n%s", got)
	}
	if code := r.run("check", "--json"); code != 0 {
		t.Fatalf("check exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	var c struct{ Errors, Warnings []string }
	if err := json.Unmarshal(r.out.Bytes(), &c); err != nil {
		t.Fatal(err)
	}
	if len(c.Errors) != 0 || !strings.Contains(strings.Join(c.Warnings, "\n"), `role captain: harness bare has no effort key, and effort "high" comes from defaults.roles.captain in config.yaml`) {
		t.Errorf("errors %q, warnings %q", c.Errors, c.Warnings)
	}
}
