package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
)

type Tree struct {
	Path      string `json:"path"`
	GitDir    string `json:"git_dir"`
	CommonDir string `json:"common_dir"`
}

// Spec asks for a tree at Dest from Primary. A writer gets Branch, made at Base unless it
// exists; a reader gets a detached checkout of Sha. Base and Sha are rev-parsed full hex.
type Spec struct {
	Primary string `json:"primary"`
	Dest    string `json:"dest"`
	Branch  string `json:"branch"`
	Base    string `json:"base"`
	Sha     string `json:"sha"`
	Reader  bool   `json:"reader"`
}

type Provider interface {
	Acquire(ctx context.Context, s Spec) (Tree, error)
	Release(ctx context.Context, t Tree) error
	Inspect(ctx context.Context, path string) (Tree, error)
}

// The core providers' names.
const (
	Direct      = "direct"
	GitWorktree = "git-worktree"
	Clone       = "clone"
)

// Names are the core providers, in the order a picker offers them.
var Names = []string{Direct, GitWorktree, Clone}

// Caps are what munsu knows of a provider's trees; a plugin provider, or none, has none of them.
type Caps struct {
	// InPrimary: a writer works in the primary itself, on the task's base branch.
	InPrimary bool
	// Branches: a seat's own branch lives in the primary's repo, beside a tree of its own.
	Branches bool
	// Fetch: the tree is its own repo, so its tip reaches the primary only by a fetch.
	Fetch bool
	// AtSeat: munsu places the tree at <trees dir>/<seat>.
	AtSeat bool
}

// CapsOf returns provider name's capabilities.
func CapsOf(name string) Caps {
	switch name {
	case Direct:
		return Caps{InPrimary: true}
	case GitWorktree:
		return Caps{Branches: true, AtSeat: true}
	case Clone:
		return Caps{Fetch: true, AtSeat: true}
	}
	return Caps{}
}

// Core returns a core provider whose git calls run through g (Dir is set per call).
func Core(name string, g Git) (Provider, bool) {
	switch name {
	case Direct:
		return direct{core{g}}, true
	case GitWorktree:
		return gitWorktree{core{g}}, true
	case Clone:
		return clone{core{g}}, true
	}
	return nil, false
}

// Adopt is the provider's Inspect plus the core's rev-parse and fsck, which run to completion.
func Adopt(ctx context.Context, g Git, p Provider, path string) (Tree, error) {
	t, err := p.Inspect(ctx, path)
	if err != nil {
		return Tree{}, err
	}
	ctx = context.WithoutCancel(ctx)
	g.Dir = t.Path
	if _, err := g.Run(ctx, "rev-parse", "--verify", "HEAD"); err != nil {
		return Tree{}, err
	}
	if _, err := g.Run(ctx, "fsck", "--connectivity-only"); err != nil {
		return Tree{}, err
	}
	return t, nil
}

// Git runs git in Dir with the GitArgv prefix and Env, the whole env git gets, which the git on
// Env's PATH is looked up in.
type Git struct {
	Dir string
	Env []string
}

func GitArgv() []string {
	return []string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "credential.helper="}
}

func (g Git) Run(ctx context.Context, args ...string) (string, error) {
	path, _ := store.LookupEnv(g.Env, "PATH")
	bin, err := store.LookPath("git", path)
	if err != nil {
		return "", ErrNoGit
	}
	if _, err := os.Stat(g.Dir); g.Dir != "" && errors.Is(err, fs.ErrNotExist) {
		return "", noDir(g.Dir)
	}
	cmd := exec.CommandContext(ctx, bin, append(GitArgv(), args...)...)
	// At ctx's end git gets TERM, on which it removes its lock files and exits; one that has not
	// exited a second later is killed. A child of git that holds its pipes, as a foreground gc's
	// repack does, would hold Output past ctx's end.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = time.Second
	cmd.Dir = g.Dir
	cmd.Env = g.Env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if msg := strings.TrimSpace(stderr.String()); errors.As(err, new(*exec.ExitError)) && msg != "" {
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	} else if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// Branch is the branch HEAD is on in g.Dir. detached is a detached HEAD, which git symbolic-ref
// -q tells by failing with no message; any other failure is err.
func (g Git) Branch(ctx context.Context) (branch string, detached bool, err error) {
	return g.symbolic(ctx, "symbolic-ref", "--short", "-q", "HEAD")
}

// HeadRef is the ref HEAD points at in g.Dir, read as Branch reads it.
func (g Git) HeadRef(ctx context.Context) (ref string, detached bool, err error) {
	return g.symbolic(ctx, "symbolic-ref", "-q", "HEAD")
}

func (g Git) symbolic(ctx context.Context, args ...string) (string, bool, error) {
	out, err := g.Run(ctx, args...)
	if errors.As(err, new(*exec.ExitError)) {
		return "", true, nil
	}
	return out, false, err
}

// Changes is what git status lists in g.Dir as uncommitted or untracked, "" for none.
func (g Git) Changes(ctx context.Context) (string, error) {
	return g.Run(ctx, "--no-optional-locks", "status", "--porcelain", "--untracked-files=normal")
}

// Count is how many commits git rev-list args selects.
func (g Git) Count(ctx context.Context, args ...string) (string, error) {
	return g.Run(ctx, slices.Concat([]string{"rev-list", "--count"}, args)...)
}

// Commits says how many commits a Count found: 1 commit, n commits, or, when it failed, that git
// cannot count them.
func Commits(n string, err error) string {
	switch {
	case err != nil:
		return fmt.Sprintf("commits that git cannot count (%v)", err)
	case n == "1":
		return "1 commit"
	}
	return n + " commits"
}

// ErrNoGit is the error for a git call with no git on the filtered PATH.
var ErrNoGit = errors.New("git not found on the filtered PATH")

// ErrNoDir matches the error for a git call whose Dir does not exist.
var ErrNoDir = errors.New("git dir does not exist")

type noDir string

func (d noDir) Error() string { return string(d) + " does not exist" }

func (noDir) Is(target error) bool { return target == ErrNoDir }

// core is a provider made of git calls, which run to completion past ctx's end, so a signal never
// cuts one mid-write.
type core struct{ g Git }

func (c core) in(dir string) Git {
	g := c.g
	g.Dir = dir
	return g
}

func (c core) Inspect(ctx context.Context, path string) (Tree, error) {
	ctx = context.WithoutCancel(ctx)
	out, err := c.in(path).Run(ctx, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
	if err != nil {
		return Tree{}, err
	}
	dirs := strings.Split(out, "\n")
	if len(dirs) != 2 {
		return Tree{}, fmt.Errorf("git rev-parse in %s: unexpected output %q", path, out)
	}
	return Tree{Path: path, GitDir: dirs[0], CommonDir: dirs[1]}, nil
}

// direct is the writer default: a seat works in the primary itself, so Acquire changes
// nothing there and Release leaves it alone.
type direct struct{ core }

func (d direct) Acquire(ctx context.Context, s Spec) (Tree, error) { return d.Inspect(ctx, s.Primary) }

func (direct) Release(context.Context, Tree) error { return nil }

type gitWorktree struct{ core }

func (w gitWorktree) Acquire(ctx context.Context, s Spec) (Tree, error) {
	ctx = context.WithoutCancel(ctx)
	g := w.in(s.Primary)
	args := []string{"worktree", "add", "-b", s.Branch, "--", s.Dest, s.Base}
	if s.Reader {
		// --force takes back a reader's path whose tree is gone but still registered; git still
		// refuses a dir that is not empty.
		args = []string{"worktree", "add", "--force", "--detach", "--", s.Dest, s.Sha}
	} else {
		// A spawn cut off after git made the branch left it with no tree: the tree takes it back,
		// commits and all.
		out, err := g.Run(ctx, "for-each-ref", "--format=%(refname) %(worktreepath)", "refs/heads/"+s.Branch)
		if err != nil {
			return Tree{}, err
		}
		if ref, wt, _ := strings.Cut(out, " "); ref == "refs/heads/"+s.Branch {
			if wt != "" {
				// git never removes the primary's own checkout.
				step := "switch that worktree to another branch, or remove it"
				if p, err := filepath.EvalSymlinks(s.Primary); err == nil && p == wt {
					step = "switch it to another branch"
				}
				return Tree{}, &refusal.Refusal{Why: fmt.Sprintf("branch %s is checked out in the worktree %s", s.Branch, wt), Step: step}
			}
			args = []string{"worktree", "add", "--", s.Dest, s.Branch}
		}
	}
	if _, err := g.Run(ctx, args...); err != nil {
		return Tree{}, err
	}
	return w.Inspect(ctx, s.Dest)
}

func (w gitWorktree) Release(ctx context.Context, t Tree) error {
	ctx = context.WithoutCancel(ctx)
	_, err := w.in(t.CommonDir).Run(ctx, "worktree", "remove", "--force", "--", t.Path)
	return err
}

type clone struct{ core }

// Acquire clones through alternates, so the clone never hardlinks the primary's objects
// and writes only its own store, then checks out before the tree reaches a seat.
func (c clone) Acquire(ctx context.Context, s Spec) (Tree, error) {
	ctx = context.WithoutCancel(ctx)
	if _, err := c.in(s.Primary).Run(ctx, "clone", "--shared", "--no-checkout", "--", s.Primary, s.Dest); err != nil {
		return Tree{}, err
	}
	args := []string{"checkout", "-b", s.Branch, s.Base}
	if s.Reader {
		args = []string{"checkout", "--detach", s.Sha}
	}
	if _, err := c.in(s.Dest).Run(ctx, args...); err != nil {
		return Tree{}, err
	}
	return c.Inspect(ctx, s.Dest)
}

// Release removes the clone through os.Root at its parent, so it never follows a link there.
func (clone) Release(_ context.Context, t Tree) error {
	return store.RemoveAll(filepath.Dir(t.Path), t.Path)
}
