package githubdelivery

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
	"slices"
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
	repositoryName = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z0-9-]{1,39}/[A-Za-z0-9_.-]{1,100}$`) })
	taskUUID       = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`) })
	commitSHA      = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-f0-9]{40}$`) })
)

type call struct {
	Context sdk.DeliveryContext
	Config  struct{ Repository string }
}

type check struct {
	Status, Conclusion, State string
}

type pullRequest struct {
	Number            int
	State, HeadRefOid string
	IsCrossRepository bool
	StatusCheckRollup []check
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
	c, repo := req.Context, req.Config.Repository
	_, name, _ := strings.Cut(repo, "/")
	if !repositoryName().MatchString(repo) || name == "." || name == ".." {
		return "set plugin_keys.github-delivery.repository to a GitHub OWNER/REPO", false
	}
	if !taskUUID().MatchString(c.UUID) || !commitSHA().MatchString(c.SHA) || c.Primary == "" || c.BaseBranch == "" {
		return "no valid reviewed commit or project base to publish", true
	}
	branch := "munsu/pr-" + c.UUID
	remote := "https://github.com/" + repo
	gh := func(args ...string) ([]byte, error) {
		return run(ctx, "", "gh", nil, append(args, "--repo", "github.com/"+repo)...)
	}
	list := func() ([]pullRequest, error) {
		data, err := gh("pr", "list", "--head", branch, "--state", "all",
			"--json", "number,state,headRefOid,isCrossRepository,statusCheckRollup")
		if err != nil {
			return nil, err
		}
		var prs []pullRequest
		err = json.Unmarshal(data, &prs)
		return slices.DeleteFunc(prs, func(p pullRequest) bool { return p.IsCrossRepository }), err
	}
	prs, err := list()
	if err != nil {
		return failed("cannot read GitHub PRs; check stored gh credentials and repository access (plugins do not inherit GH_TOKEN or GITHUB_TOKEN)", err), false
	}
	if len(prs) == 0 {
		if !c.Live {
			return "task stopped without a GitHub PR", true
		}
		// A UUID names the same head on retries, even if the watcher died after the push.
		if err := push(ctx, c.Primary, remote+".git", c.SHA+":refs/heads/"+branch); err != nil {
			return failed("cannot push the reviewed commit; check stored gh credentials and repository write access", err), false
		}
		if _, err := gh("pr", "create", "--head", branch, "--base", c.BaseBranch, "--title", "munsu: "+c.Task, "--body", ""); err != nil {
			return failed("cannot open GitHub PR; check that the reviewed commit differs from the PR base", err), false
		}
		prs, err = list()
		if err != nil || len(prs) == 0 {
			return "PR opened; waiting for GitHub to report it", false
		}
	}
	p := prs[0]
	if len(prs) != 1 || p.Number <= 0 {
		return "multiple or invalid GitHub PRs for this task branch", false
	}
	url := fmt.Sprintf("%s/pull/%d", remote, p.Number)
	state := strings.ToLower(p.State)
	if state == "closed" || state == "merged" {
		return state + " " + url, true
	}
	if p.HeadRefOid != c.SHA {
		return "PR head changed: " + url, false
	}
	return "CI " + checks(p.StatusCheckRollup) + " " + url, false
}

func checks(cs []check) string {
	if len(cs) == 0 {
		return "no checks"
	}
	pending := false
	for _, c := range cs {
		switch {
		case c.Status == "COMPLETED":
			switch c.Conclusion {
			case "SUCCESS", "NEUTRAL", "SKIPPED":
			case "":
				pending = true
			default:
				return "failed"
			}
		case c.State == "SUCCESS":
		case c.State == "FAILURE", c.State == "ERROR":
			return "failed"
		default:
			pending = true
		}
	}
	if pending {
		return "pending"
	}
	return "passed"
}

func push(ctx context.Context, primary, remote, ref string) error {
	// Use the checkout's objects, not its hooks, fsmonitor, transport helpers or push URL rewrites.
	env := []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
	objects, err := run(ctx, primary, "git", env, append(worktree.GitArgv(), "rev-parse", "--path-format=absolute", "--git-path", "objects")...)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "munsu-delivery.*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if _, err := run(ctx, dir, "git", env, "init", "-q", "--bare", "--template="); err != nil {
		return err
	}
	objects = append(bytes.TrimSpace(objects), '\n')
	if err := os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), objects, 0o600); err != nil {
		return err
	}
	_, err = run(ctx, dir, "git", env, "-c", "credential.https://github.com.helper=!gh auth git-credential",
		"-c", "http.followRedirects=false", "push", "--", remote, ref)
	return err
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
			s := what + ": " + l
			if len(s) <= hook.StatusCap {
				return s
			}
			cut := hook.StatusCap
			for !utf8.RuneStart(s[cut]) {
				cut--
			}
			return s[:cut]
		}
	}
	return what
}

func run(ctx context.Context, dir, bin string, extra []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "GH_PROMPT_DISABLED=1", "GIT_TERMINAL_PROMPT=0"), extra...)
	return proc.Output(cmd, time.Second)
}
