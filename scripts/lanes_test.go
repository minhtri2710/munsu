package scripts

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRexVerdict(t *testing.T) {
	for _, r := range []struct {
		name, rc, log string
		want          int
		token         string
	}{
		{"pass", "0", "=== RUN   TestRexLive\n--- PASS: TestRexLive (2.89s)\nPASS\n", 0, "REX EXIT=0"},
		{"skip with go test rc 0", "0", "=== RUN   TestRexLive\n--- SKIP: TestRexLive (0.00s)\nPASS\n", 1, "did not PASS"},
		{"no test ran", "0", "testing: warning: no tests to run\nPASS\n", 1, "did not PASS"},
		{"fail", "1", "--- FAIL: TestRexLive (0.10s)\nFAIL\n", 1, "REX EXIT=1"},
	} {
		t.Run(r.name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "rex.log")
			if err := os.WriteFile(log, []byte(r.log), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command("sh", "lanes/rex-verdict.sh", r.rc, log).CombinedOutput()
			code := 0
			if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
				code = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if code != r.want || !strings.Contains(string(out), r.token) {
				t.Fatalf("exit %d, want %d; output %q lacks %q", code, r.want, out, r.token)
			}
		})
	}
}
