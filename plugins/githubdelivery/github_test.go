package githubdelivery

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/testwait"
)

func TestDelivery(t *testing.T) {
	root := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(git, "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %s: %v", out, err)
	}
	if out, err := exec.Command(git, "-C", root, "config", "core.fsmonitor", "touch "+filepath.Join(root, "fsmonitor-ran")).CombinedOutput(); err != nil {
		t.Fatalf("git config fsmonitor: %s: %v", out, err)
	}
	t.Setenv("REAL_GIT", git)
	t.Setenv("FAKE_DIR", root)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	write("git", `#!/bin/sh
test "$GIT_CONFIG_GLOBAL" = /dev/null || exit 9
test "$GIT_CONFIG_SYSTEM" = /dev/null || exit 9
for a in "$@"; do
  case "$a" in
    rev-parse)
      case " $* " in
        *" -c core.hooksPath=/dev/null -c core.fsmonitor=false -c credential.helper= "*) exec "$REAL_GIT" "$@" ;;
        *) exit 9 ;;
      esac ;;
    init) exec "$REAL_GIT" "$@" ;;
  esac
done
test -s objects/info/alternates || exit 9
printf 'git %s\n' "$*" >> "$FAKE_DIR/actions"
`)
	write("gh", `#!/bin/sh
if test -n "$FAKE_GH_HOLD"; then eval "$FAKE_GH_HOLD"; fi
case "$1:$2" in
  pr:list)
    if test "$FAKE_GH_NO_AUTH" = 1; then printf '\nHTTP 401: Bad \033[31mcredentials\nsecond line\n' >&2; exit 1; fi
    if test "$FAKE_GH_LONG" = 1; then printf 'GraphQL: Could not resolve to a Repository with the name owner-xxxxxxxxxxx-\303\251\303\251\303\251\303\251-owner/a-very-long-repository-name-that-goes-on. (repository)\n' >&2; exit 1; fi
    if test -f "$FAKE_DIR/created"; then cat "$FAKE_DIR/pr"; else echo '[]'; fi ;;
  pr:create)
    printf 'gh %s\n' "$*" >> "$FAKE_DIR/actions"
    touch "$FAKE_DIR/created" ;;
  *) exit 9 ;;
esac
`)
	var req call
	req.Context.Task, req.Context.BaseBranch, req.Context.Primary = "fix", "main", root
	req.Context.Live = true
	req.Context.UUID = "12345678-1234-4234-8123-123456789abc"
	req.Context.SHA = strings.Repeat("a", 40)
	branch := "munsu/pr-" + req.Context.UUID
	changedHead := strings.Repeat("b", 40)
	for _, tc := range []struct {
		name, repo, state, sha, want string
		cs                           []check
		complete, noAuth             bool
		// long is a gh error that would put the status past the cap.
		long bool
	}{
		{"invalid destination", "https://another.example/repo", "", "", "OWNER/REPO", nil, false, false, false},
		{"no stored auth", "owner/repo", "OPEN", req.Context.SHA, "GITHUB_TOKEN): HTTP 401: Bad credentials", nil, false, true, false},
		// gh's error past the cap has an é across byte 200, so the cut steps back to its start.
		{"long gh error", "owner/repo", "OPEN", req.Context.SHA, "GITHUB_TOKEN): GraphQL: Could not resolve", nil, false, true, true},
		{"publish reviewed head", "owner/repo", "OPEN", req.Context.SHA, "CI pending", []check{{Status: "IN_PROGRESS"}}, false, false, false},
		{"head changed", "owner/repo", "OPEN", changedHead, "head changed", nil, false, false, false},
		{"checks failed", "owner/repo", "OPEN", req.Context.SHA, "CI failed", []check{{Status: "COMPLETED", Conclusion: "FAILURE"}, {State: "PENDING"}}, false, false, false},
		{"checks passed", "owner/repo", "OPEN", req.Context.SHA, "CI passed", []check{{State: "SUCCESS"}, {Status: "COMPLETED", Conclusion: "NEUTRAL"}}, false, false, false},
		{"merged", "owner/repo", "MERGED", req.Context.SHA, "merged", nil, true, false, false},
		{"closed after head change", "owner/repo", "CLOSED", changedHead, "closed", nil, true, false, false},
		{"merged after head change", "owner/repo", "MERGED", changedHead, "merged", nil, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FAKE_GH_NO_AUTH", map[bool]string{true: "1"}[tc.noAuth && !tc.long])
			t.Setenv("FAKE_GH_LONG", map[bool]string{true: "1"}[tc.long])
			// A gh that exited 0 has answered, though a child of it holds its stdout.
			hold := ""
			if tc.name == "checks passed" {
				hold = testwait.NewHold(t, "").Sh
			}
			t.Setenv("FAKE_GH_HOLD", hold)
			req.Config.Repository = tc.repo
			data, err := json.Marshal([]pullRequest{{Number: 2, State: tc.state, HeadRefOid: tc.sha, StatusCheckRollup: tc.cs}})
			if err != nil {
				t.Fatal(err)
			}
			write("pr", string(data))
			status, complete := req.deliver(context.Background())
			if !strings.Contains(status, tc.want) || strings.ContainsAny(status, "\x1b\n") || strings.Contains(status, "second line") || len(status) > hook.StatusCap || !utf8.ValidString(status) || complete != tc.complete {
				t.Fatalf("status %q complete %t; want %q %t", status, complete, tc.want, tc.complete)
			}
			if tc.noAuth || tc.repo != "owner/repo" {
				if _, err := os.Stat(filepath.Join(root, "actions")); !os.IsNotExist(err) {
					t.Fatalf("invalid delivery attempted a write: %v", err)
				}
			} else if !strings.Contains(status, "https://github.com/owner/repo/pull/2") {
				t.Fatalf("no PR link: %s", status)
			}
		})
	}
	actions, err := os.ReadFile(filepath.Join(root, "actions"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(actions)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "push -- https://github.com/owner/repo.git "+req.Context.SHA+":refs/heads/"+branch) ||
		!strings.Contains(lines[1], "pr create --head "+branch+" --base main") || !strings.Contains(lines[1], "--repo github.com/owner/repo") {
		t.Fatalf("want exactly one scoped push and one PR creation, got %s", actions)
	}
	if _, err := os.Stat(filepath.Join(root, "fsmonitor-ran")); !os.IsNotExist(err) {
		t.Fatalf("push ran repo core.fsmonitor: %v", err)
	}
}
