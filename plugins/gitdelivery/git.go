package gitdelivery

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/worktree"
	"github.com/minhtri2710/munsu/sdk"
)

//go:embed plugin.yaml
var Manifest []byte

var (
	taskUUID   = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`) })
	commitSHA  = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-f0-9]{40}$`) })
	taskSlug   = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z0-9._-]+$`) })
	gitBaseEnv = []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
)

type call struct {
	Context sdk.DeliveryContext `json:"context"`
	Config  struct {
		Remote       string `json:"remote"`
		BranchPrefix string `json:"branch_prefix"`
		TargetRef    string `json:"target_ref"`
	} `json:"config"`
}

func Main(_ hook.Hook, in io.Reader, out io.Writer) error {
	var req call
	if err := json.NewDecoder(in).Decode(&req); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	status, complete := req.deliver(ctx)
	return json.NewEncoder(out).Encode(sdk.Response{OK: true, Status: status, Complete: complete})
}

func (req call) deliver(ctx context.Context) (string, bool) {
	c := req.Context
	if !taskUUID().MatchString(c.UUID) || !commitSHA().MatchString(c.SHA) || c.Primary == "" || c.BaseBranch == "" {
		return "no valid reviewed commit or project base to deliver", true
	}
	remoteCfg := strings.TrimSpace(req.Config.Remote)
	if remoteCfg == "" {
		return "set plugin_keys.git-delivery.remote to a local git remote path or URL", false
	}
	targetRef, err := buildTargetRef(req.Config.TargetRef, req.Config.BranchPrefix, c.Task, c.UUID)
	if err != nil {
		return failed("invalid target ref", err), false
	}
	remote, err := resolveRemote(ctx, c.Primary, remoteCfg)
	if err != nil {
		return failed("delivery failed", err), false
	}

	dir, cleanup, err := prepareBare(ctx, c.Primary)
	if err != nil {
		return failed("delivery failed", err), false
	}
	defer cleanup()

	got, err := lsRemote(ctx, dir, remote, targetRef)
	if err != nil {
		return failed("delivery failed", err), false
	}
	if got == c.SHA {
		return capStatus(fmt.Sprintf("delivered %s to %s", c.SHA[:7], targetRef)), true
	}

	args := append(worktree.GitArgv(), "push", "--", remote, c.SHA+":"+targetRef)
	if _, err := run(ctx, dir, "git", gitBaseEnv, args...); err != nil {
		return failed("delivery failed", err), false
	}

	verified, err := lsRemote(ctx, dir, remote, targetRef)
	if err != nil {
		return failed("delivery failed", err), false
	}
	if verified != c.SHA {
		return capStatus(fmt.Sprintf("delivery failed: remote %s is at %s, want %s", targetRef, verified, c.SHA[:7])), false
	}
	return capStatus(fmt.Sprintf("delivered %s to %s", c.SHA[:7], targetRef)), true
}

func buildTargetRef(override, prefix, task, uuid string) (string, error) {
	ref := strings.TrimSpace(override)
	if ref == "" {
		if prefix == "" {
			prefix = "munsu/"
		}
		name := uuid
		if task != "" && taskSlug().MatchString(task) {
			name = task + "-" + uuid
		}
		ref = "refs/heads/" + prefix + name
	}
	if err := validateRef(ref); err != nil {
		return "", err
	}
	return ref, nil
}

func validateRef(ref string) error {
	if !strings.HasPrefix(ref, "refs/") || len(ref) <= len("refs/") {
		return fmt.Errorf("ref %q must start with refs/", ref)
	}
	if strings.Contains(ref, "..") || strings.Contains(ref, "@{") || strings.Contains(ref, "//") ||
		strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".") || strings.HasSuffix(ref, ".lock") ||
		strings.Contains(ref, "/.") || strings.Contains(ref, ".lock/") {
		return fmt.Errorf("invalid ref %q", ref)
	}
	for _, r := range ref {
		if r <= 0x20 || r == 0x7f || strings.ContainsRune("~^:?*[\\", r) {
			return fmt.Errorf("invalid ref %q", ref)
		}
	}
	return nil
}

func isRemoteURL(s string) bool {
	if strings.Contains(s, "://") {
		return true
	}
	// SCP-like syntax: [user@]host:path where ':' appears before any '/'.
	if i := strings.IndexByte(s, ':'); i > 0 {
		slash := strings.IndexByte(s, '/')
		if slash == -1 || i < slash {
			return true
		}
	}
	return false
}

func isLocalPath(s string) bool {
	return filepath.IsAbs(s) || strings.Contains(s, "/") || s == "." || s == ".."
}

// resolveRemote is the remote to push to as an absolute path or a URL. Git resolves a relative
// path against the repository, so one in the config or in primary's remote URL is joined to
// primary; the push runs in a temp repository, where it would mean another place.
func resolveRemote(ctx context.Context, primary, remote string) (string, error) {
	if strings.HasPrefix(remote, "-") {
		return "", fmt.Errorf("remote %q must not start with '-'", remote)
	}
	if isRemoteURL(remote) {
		if path, ok := strings.CutPrefix(remote, "file://"); ok {
			if _, err := os.Stat(path); err != nil {
				return "", fmt.Errorf("remote %s: %w", remote, err)
			}
		}
		return remote, nil
	}
	local := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(primary, p)
	}
	if isLocalPath(remote) {
		if _, err := os.Stat(local(remote)); err != nil {
			return "", fmt.Errorf("remote %s: %w", remote, err)
		}
		return local(remote), nil
	}
	// Treat a bare name as a git remote name in primary first, falling back to a local path.
	args := append(worktree.GitArgv(), "remote", "get-url", "--push", "--", remote)
	out, err := run(ctx, primary, "git", gitBaseEnv, args...)
	if err == nil {
		url := strings.TrimSpace(string(out))
		if url != "" {
			if isLocalPath(url) && !isRemoteURL(url) {
				if _, serr := os.Stat(local(url)); serr != nil {
					return "", fmt.Errorf("remote %s (%s): %w", remote, url, serr)
				}
				return local(url), nil
			}
			return url, nil
		}
	}
	if _, serr := os.Stat(local(remote)); serr == nil {
		return local(remote), nil
	}
	if err != nil {
		return "", err
	}
	return "", fmt.Errorf("remote %q not found", remote)
}

func prepareBare(ctx context.Context, primary string) (string, func(), error) {
	// Use the checkout's objects, not its hooks, fsmonitor, transport helpers or push URL rewrites.
	objects, err := run(ctx, primary, "git", gitBaseEnv,
		append(worktree.GitArgv(), "rev-parse", "--path-format=absolute", "--git-path", "objects")...)
	if err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp("", "munsu-gitdelivery.*")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	initArgs := append(worktree.GitArgv(), "init", "-q", "--bare", "--template=")
	if _, err := run(ctx, dir, "git", gitBaseEnv, initArgs...); err != nil {
		cleanup()
		return "", nil, err
	}
	objects = append(bytes.TrimSpace(objects), '\n')
	if err := os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), objects, 0o600); err != nil {
		cleanup()
		return "", nil, err
	}
	return dir, cleanup, nil
}

func lsRemote(ctx context.Context, dir, remote, targetRef string) (string, error) {
	args := append(worktree.GitArgv(), "ls-remote", "--", remote, targetRef)
	out, err := run(ctx, dir, "git", gitBaseEnv, args...)
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(out)) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		sha, ref, ok := strings.Cut(line, "	")
		if ok && ref == targetRef {
			return sha, nil
		}
	}
	return "", nil
}

func capStatus(s string) string {
	s = esc.OneLine(s)
	if len(s) <= hook.StatusCap {
		return s
	}
	cut := hook.StatusCap
	for !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// failed is the status what: err, with err's first line of stderr, or else of its text, stripped
// of control characters and cut on a rune boundary so the status fits hook.StatusCap bytes.
func failed(what string, err error) string {
	text := err.Error()
	if ee := (*exec.ExitError)(nil); errors.As(err, &ee) && strings.TrimSpace(string(ee.Stderr)) != "" {
		text = string(ee.Stderr)
	}
	for l := range strings.Lines(text) {
		if l = esc.OneLine(l); l != "" {
			return capStatus(what + ": " + l)
		}
	}
	return capStatus(what)
}

func run(ctx context.Context, dir, bin string, extra []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0"), extra...)
	return proc.Output(cmd, time.Second)
}
