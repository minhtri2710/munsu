package scripts

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestCommitMsg runs commit-msg.sh on a range of one commit with each message: a git-made message
// is exempt, every other one is held to AGENTS.md "Commits".
func TestCommitMsg(t *testing.T) {
	for _, c := range []struct {
		name, msg string
		want      int
		token     string
	}{
		{"fix with scope and body", "fix(stop): refuse a --seat stop first\n\nwhy", 0, ""},
		{"docs without body", "docs: name the lanes", 0, ""},
		{"no type", "stop: refuse a --seat stop first\n\nwhy", 1, "type"},
		{"trailing period", "docs: name the lanes.", 1, "period"},
		{"subject over 72", "docs: " + strings.Repeat("x", 67), 1, "72"},
		{"fix without body", "fix: refuse a --seat stop first", 1, "body"},
		{"fix whose body is only trailers", "fix: refuse a --seat stop first\n\nRefs: #1\nCo-authored-by: a <a@a>", 1, "body"},
		{"fix with body and trailers", "fix: refuse a --seat stop first\n\nwhy\n\nRefs: #1", 0, ""},
		{"no blank line before body", "fix: refuse\nwhy", 1, "blank"},
		{"git-made merge", "Merge branch 'x'", 0, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			repo := t.TempDir()
			env := []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "HOME=" + repo, "PATH=/usr/bin:/bin:/opt/homebrew/bin"}
			sh := func(script string, args ...string) (string, error) {
				cmd := exec.Command("sh", append([]string{"-c", script, "sh"}, args...)...)
				cmd.Dir, cmd.Env = repo, env
				out, err := cmd.CombinedOutput()
				return string(out), err
			}
			if out, err := sh(`git init -q && git -c user.name=t -c user.email=t@t commit -q --allow-empty -m "chore: base" && git -c user.name=t -c user.email=t@t -c core.hooksPath=/dev/null commit -q --allow-empty --cleanup=verbatim -m "$1"`, c.msg); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			script, err := filepath.Abs("commit-msg.sh")
			if err != nil {
				t.Fatal(err)
			}
			out, err := sh(`sh "$1" HEAD~1..HEAD`, script)
			if got := exitCode(t, err); got != c.want || !strings.Contains(out, c.token) {
				t.Errorf("exit %d, want %d with %q: %s", got, c.want, c.token, out)
			}
		})
	}
}
