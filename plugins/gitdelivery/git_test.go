package gitdelivery

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/sdk"
)

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %s: %v", args, dir, out, err)
	}
	return strings.TrimSpace(string(out))
}

func setupRepos(t *testing.T) (primary, remote, baseSHA, reviewedSHA string) {
	t.Helper()
	root := t.TempDir()
	primary = filepath.Join(root, "primary")
	remote = filepath.Join(root, "remote.git")
	if err := os.MkdirAll(primary, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, primary, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(primary, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, primary, "add", "README.md")
	gitRun(t, primary, "commit", "-q", "-m", "base")
	baseSHA = gitRun(t, primary, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(primary, "feature.txt"), []byte("reviewed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, primary, "add", "feature.txt")
	gitRun(t, primary, "commit", "-q", "-m", "reviewed change")
	reviewedSHA = gitRun(t, primary, "rev-parse", "HEAD")

	if err := os.MkdirAll(remote, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, remote, "init", "-q", "--bare")
	return primary, remote, baseSHA, reviewedSHA
}

func invokeMain(t *testing.T, req call) sdk.Response {
	t.Helper()
	in, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Main(hook.Delivery, bytes.NewReader(in), &out); err != nil {
		t.Fatalf("Main: %v", err)
	}
	var resp sdk.Response
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("decode response %q: %v", out.String(), err)
	}
	if !resp.OK || len(resp.Status) > hook.StatusCap || strings.ContainsAny(resp.Status, "\x1b\n") || !utf8.ValidString(resp.Status) {
		t.Fatalf("invalid response: %+v", resp)
	}
	return resp
}

func TestDeliveryPushAndIdempotentRetry(t *testing.T) {
	primary, remote, _, reviewedSHA := setupRepos(t)

	// Move primary HEAD to a newer commit so we verify the exact reviewed SHA is pushed, not HEAD.
	if err := os.WriteFile(filepath.Join(primary, "unreviewed.txt"), []byte("later\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, primary, "add", "unreviewed.txt")
	gitRun(t, primary, "commit", "-q", "-m", "unreviewed later commit")

	// Set core.fsmonitor after test commits so only delivery would trigger it if unguarded.
	gitRun(t, primary, "config", "core.fsmonitor", "touch "+filepath.Join(primary, "fsmonitor-ran"))

	var req call
	req.Context = sdk.DeliveryContext{
		Task:       "fix-auth",
		UUID:       "12345678-1234-4234-8123-123456789abc",
		SHA:        reviewedSHA,
		BaseBranch: "main",
		Primary:    primary,
		Live:       true,
	}
	req.Config.Remote = remote

	wantRef := "refs/heads/munsu/fix-auth-" + req.Context.UUID
	resp := invokeMain(t, req)
	if !resp.Complete || !strings.Contains(resp.Status, "delivered "+reviewedSHA[:7]) || !strings.Contains(resp.Status, wantRef) {
		t.Fatalf("first delivery: got %+v", resp)
	}
	gotSHA := gitRun(t, remote, "rev-parse", wantRef)
	if gotSHA != reviewedSHA {
		t.Fatalf("remote %s = %s, want %s", wantRef, gotSHA, reviewedSHA)
	}

	// Idempotent retry: remote already points to reviewedSHA.
	resp2 := invokeMain(t, req)
	if !resp2.Complete || resp2.Status != resp.Status {
		t.Fatalf("retry delivery: got %+v, want %+v", resp2, resp)
	}

	if _, err := os.Stat(filepath.Join(primary, "fsmonitor-ran")); !os.IsNotExist(err) {
		t.Fatalf("delivery ran primary core.fsmonitor")
	}
}

func TestDeliveryRemoteUnavailableThenRestored(t *testing.T) {
	primary, remote, _, reviewedSHA := setupRepos(t)
	moved := remote + ".offline"
	if err := os.Rename(remote, moved); err != nil {
		t.Fatal(err)
	}

	var req call
	req.Context = sdk.DeliveryContext{
		Task:       "retry-task",
		UUID:       "22345678-1234-4234-8123-123456789abc",
		SHA:        reviewedSHA,
		BaseBranch: "main",
		Primary:    primary,
		Live:       true,
	}
	req.Config.Remote = remote
	req.Config.TargetRef = "refs/heads/delivered"

	resp := invokeMain(t, req)
	if resp.Complete || !strings.Contains(resp.Status, "delivery failed:") {
		t.Fatalf("missing remote: got %+v, want Complete=false", resp)
	}

	// Restore remote and retry.
	if err := os.Rename(moved, remote); err != nil {
		t.Fatal(err)
	}
	resp = invokeMain(t, req)
	if !resp.Complete || !strings.Contains(resp.Status, "delivered "+reviewedSHA[:7]+" to refs/heads/delivered") {
		t.Fatalf("restored remote: got %+v", resp)
	}
	if got := gitRun(t, remote, "rev-parse", "refs/heads/delivered"); got != reviewedSHA {
		t.Fatalf("remote refs/heads/delivered = %s, want %s", got, reviewedSHA)
	}
}

func TestDeliveryNamedRemoteAndNonFastForward(t *testing.T) {
	primary, remote, baseSHA, reviewedSHA := setupRepos(t)
	gitRun(t, primary, "remote", "add", "local-origin", remote)

	// Push an unrelated commit to refs/heads/custom/target so fast-forward fails.
	gitRun(t, primary, "checkout", "-q", "-b", "diverge", baseSHA)
	if err := os.WriteFile(filepath.Join(primary, "diverge.txt"), []byte("conflict\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, primary, "add", "diverge.txt")
	gitRun(t, primary, "commit", "-q", "-m", "divergent")
	divergeSHA := gitRun(t, primary, "rev-parse", "HEAD")
	gitRun(t, primary, "push", "-q", remote, divergeSHA+":refs/heads/custom/target")

	var req call
	req.Context = sdk.DeliveryContext{
		Task:       "t1",
		UUID:       "32345678-1234-4234-8123-123456789abc",
		SHA:        reviewedSHA,
		BaseBranch: "main",
		Primary:    primary,
		Live:       true,
	}
	req.Config.Remote = "local-origin"
	req.Config.TargetRef = "refs/heads/custom/target"

	resp := invokeMain(t, req)
	if resp.Complete || !strings.Contains(resp.Status, "delivery failed:") {
		t.Fatalf("non-fast-forward: got %+v, want Complete=false", resp)
	}

	// Custom branch_prefix succeeds via the named remote.
	req.Config.TargetRef = ""
	req.Config.BranchPrefix = "delivered/"
	resp = invokeMain(t, req)
	wantRef := "refs/heads/delivered/t1-" + req.Context.UUID
	if !resp.Complete || !strings.Contains(resp.Status, wantRef) {
		t.Fatalf("named remote with prefix: got %+v", resp)
	}
	if got := gitRun(t, remote, "rev-parse", wantRef); got != reviewedSHA {
		t.Fatalf("remote %s = %s, want %s", wantRef, got, reviewedSHA)
	}
}

func TestDeliveryValidation(t *testing.T) {
	primary, remote, _, reviewedSHA := setupRepos(t)
	valid := func() call {
		var req call
		req.Context = sdk.DeliveryContext{
			Task:       "t1",
			UUID:       "12345678-1234-4234-8123-123456789abc",
			SHA:        reviewedSHA,
			BaseBranch: "main",
			Primary:    primary,
			Live:       true,
		}
		req.Config.Remote = remote
		return req
	}

	for _, tc := range []struct {
		name     string
		mutate   func(*call)
		want     string
		complete bool
	}{
		{"invalid SHA", func(r *call) { r.Context.SHA = "not-a-sha" }, "no valid reviewed commit", true},
		{"uppercase SHA", func(r *call) { r.Context.SHA = strings.ToUpper(reviewedSHA) }, "no valid reviewed commit", true},
		{"invalid UUID", func(r *call) { r.Context.UUID = "bad-uuid" }, "no valid reviewed commit", true},
		{"missing primary", func(r *call) { r.Context.Primary = "" }, "no valid reviewed commit", true},
		{"missing base branch", func(r *call) { r.Context.BaseBranch = "" }, "no valid reviewed commit", true},
		{"missing remote config", func(r *call) { r.Config.Remote = "" }, "plugin_keys.git-delivery.remote", false},
		{"invalid target ref", func(r *call) { r.Config.TargetRef = "heads/no-refs-prefix" }, "invalid target ref", false},
		{"dot-prefixed target ref component", func(r *call) { r.Config.TargetRef = "refs/heads/.hidden" }, "invalid target ref", false},
		{"lock target ref component", func(r *call) { r.Config.TargetRef = "refs/heads/a.lock/b" }, "invalid target ref", false},
		{"leading-dash remote", func(r *call) { r.Config.Remote = "--upload-pack=evil" }, "must not start with '-'", false},
		// Git reads a relative remote, configured or in primary's remote URL, from the repository.
		{"relative remote path", func(r *call) { r.Config.Remote = "../remote.git" }, "delivered " + reviewedSHA[:7], true},
		{"named remote with a relative url", func(r *call) {
			gitRun(t, primary, "remote", "add", "rel", "../remote.git")
			r.Config.Remote = "rel"
		}, "delivered " + reviewedSHA[:7], true},
		{"relative remote that is not there", func(r *call) { r.Config.Remote = "../missing.git" }, "delivery failed", false},
		{"nearest valid case", func(r *call) {}, "delivered " + reviewedSHA[:7], true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := valid()
			tc.mutate(&req)
			status, complete := req.deliver(context.Background())
			if !strings.Contains(status, tc.want) || complete != tc.complete {
				t.Fatalf("got status=%q complete=%t; want %q %t", status, complete, tc.want, tc.complete)
			}
		})
	}
}
