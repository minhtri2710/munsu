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
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
)

type Tree struct {
	Path      string `json:"path"`
	GitDir    string `json:"git_dir"`
	CommonDir string `json:"common_dir"`
}

// Base and Sha are rev-parsed full hex.
type Spec struct {
	Primary string `json:"primary"`
	Dest    string `json:"dest"`
	Branch  string `json:"branch"`
	Base    string `json:"base"`
	Sha     string `json:"sha"`
	Reader  bool   `json:"reader"`
	Fresh   bool   `json:"fresh,omitempty"`
}

type Provider interface {
	Acquire(ctx context.Context, s Spec) (Tree, error)
	Release(ctx context.Context, t Tree) error
	Inspect(ctx context.Context, path string) (Tree, error)
}

const (
	Direct      = "direct"
	GitWorktree = "git-worktree"
	Clone       = "clone"
)

var Names = []string{Direct, GitWorktree, Clone}

type Caps struct {
	// InPrimary: a writer works in the primary itself, on the task's base branch.
	InPrimary bool
	// Branches: a seat's own branch lives in the primary's repo, beside a tree of its own.
	Branches bool
	// Fetch: the tree is its own repo, so its tip reaches the primary only by a fetch.
	Fetch bool
	// AtSeat: the tree is the seat's own, at its name in the task's trees dir, so a read role
	// can use it.
	AtSeat bool
}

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

func Core(name string, g Git, root string) (Provider, bool) {
	switch name {
	case Direct:
		return direct{core{g, root}}, true
	case GitWorktree:
		return gitWorktree{core{g, root}}, true
	case Clone:
		return clone{core{g, root}}, true
	}
	return nil, false
}

// verifyHeadFast resolves HEAD directly in Go for loose objects so VerifyFast avoids a git
// subprocess on the common path. Any missing, packed, or ambiguous state returns false so the
// caller falls back to git rev-parse --verify HEAD for exact error parity.
func verifyHeadFast(t Tree) bool {
	if t.GitDir == "" || t.CommonDir == "" {
		return false
	}
	b, err := os.ReadFile(filepath.Join(t.GitDir, "HEAD"))
	if err != nil {
		return false
	}
	head := strings.TrimSpace(string(b))
	sha := head
	if ref, ok := strings.CutPrefix(head, "ref: "); ok {
		ref = strings.TrimSpace(ref)
		if ref == "" || strings.HasPrefix(ref, "/") || strings.Contains(ref, "..") {
			return false
		}
		rb, err := os.ReadFile(filepath.Join(t.CommonDir, filepath.FromSlash(ref)))
		if err != nil {
			return false
		}
		sha = strings.TrimSpace(string(rb))
	}
	if !isHexSha(sha) {
		return false
	}
	fi, err := os.Stat(filepath.Join(t.CommonDir, "objects", sha[:2], sha[2:]))
	return err == nil && fi.Mode().IsRegular()
}

// VerifyFast checks that path is a registered worktree whose HEAD resolves to a valid commit,
// without running a full-repo fsck. Normal restarts of an already-live seat use it; Adopt adds
// fsck for resume and crash recovery.
func VerifyFast(ctx context.Context, g Git, p Provider, path string) (Tree, error) {
	t, err := p.Inspect(ctx, path)
	if err != nil {
		return Tree{}, err
	}
	if verifyHeadFast(t) {
		return t, nil
	}
	ctx = context.WithoutCancel(ctx)
	g.Dir = t.Path
	if _, err := g.Run(ctx, "rev-parse", "--verify", "HEAD"); err != nil {
		return Tree{}, err
	}
	return t, nil
}

func Adopt(ctx context.Context, g Git, p Provider, path string) (Tree, error) {
	t, err := VerifyFast(ctx, g, p, path)
	if err != nil {
		return Tree{}, err
	}
	ctx = context.WithoutCancel(ctx)
	g.Dir = t.Path
	if _, err := g.Run(ctx, "fsck", "--connectivity-only"); err != nil {
		return Tree{}, err
	}
	return t, nil
}

type Git struct {
	Dir string
	Env []string
}

func GitArgv() []string {
	return []string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "credential.helper="}
}

func (g Git) Run(ctx context.Context, args ...string) (string, error) {
	cmd, err := g.command(ctx, args)
	if err != nil {
		return "", err
	}
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := gitError(args, proc.Run(cmd, time.Second), &stderr); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

// RunLimit is Run for a command whose output can be any size: it keeps at most limit bytes of
// git's stdout. Once git writes more, truncated is set, git is stopped, its pipe closed and its
// context cancelled, and out is the first limit bytes as git wrote them, untrimmed; how git then
// exits, by SIGPIPE, TERM or a write error, is not an error. Output within limit is trimmed as Run
// trims it.
func (g Git) RunLimit(ctx context.Context, limit int, args ...string) (out string, truncated bool, err error) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	cmd, err := g.command(ctx, args)
	if err != nil {
		return "", false, err
	}
	w := &capped{n: max(limit, 0) + 1, stop: stop}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = w, &stderr
	err = proc.Run(cmd, time.Second)
	if w.full {
		return string(w.b[:limit]), true, nil
	}
	if err := gitError(args, err, &stderr); err != nil {
		return "", false, err
	}
	return strings.TrimSpace(string(w.b)), false, nil
}

// errCapped ends the copy of git's stdout into a full capped, which closes the pipe.
var errCapped = errors.New("output past its cap")

// capped keeps the first n bytes written to it; the write that fills it calls stop and fails.
type capped struct {
	b    []byte
	n    int
	full bool
	stop func()
}

func (c *capped) Write(p []byte) (int, error) {
	k := min(len(p), c.n-len(c.b))
	c.b = append(c.b, p[:k]...)
	if len(c.b) < c.n {
		return k, nil
	}
	c.full = true
	c.stop()
	return k, errCapped
}

// command is git with args in g.Dir, as Run and RunLimit run it.
func (g Git) command(ctx context.Context, args []string) (*exec.Cmd, error) {
	path, _ := store.LookupEnv(g.Env, "PATH")
	bin, err := store.LookPath("git", path)
	if err != nil {
		return nil, ErrNoGit
	}
	if _, err := os.Stat(g.Dir); g.Dir != "" && errors.Is(err, fs.ErrNotExist) {
		return nil, noDir(g.Dir)
	}
	cmd := exec.CommandContext(ctx, bin, append(GitArgv(), args...)...)
	// At ctx's end git gets TERM, on which it removes its lock files and exits; one that has not
	// exited a second later is killed, and Run returns then, though a child of git holds its pipes.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = time.Second
	cmd.Dir = g.Dir
	// Run and its callers tell git's errors by its English messages.
	cmd.Env = append(slices.Clip(g.Env), "LC_ALL=C")
	// A child of git, as a foreground gc's repack, can hold its pipes past its exit, which
	// proc.Run bounds.
	return cmd, nil
}

// gitError is the error of git with args, which proc.Run returned as err, with its stderr.
func gitError(args []string, err error, stderr *bytes.Buffer) error {
	if msg := strings.TrimSpace(stderr.String()); errors.As(err, new(*exec.ExitError)) && msg != "" {
		e := fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
		if strings.Contains(msg, "not a git repository") {
			return notRepo{e}
		}
		return e
	} else if err != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

// Branch is the branch HEAD is on in g.Dir. detached is a detached HEAD, which git symbolic-ref
// -q tells by failing with no message; any other failure is err.
func (g Git) Branch(ctx context.Context) (branch string, detached bool, err error) {
	return g.symbolic(ctx, "symbolic-ref", "--short", "-q", "HEAD")
}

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

// NoRef reports whether err is git rev-parse --verify -q exiting 1, which it does with no message
// when the ref names no commit.
func NoRef(err error) bool {
	ee := (*exec.ExitError)(nil)
	return errors.As(err, &ee) && ee.ExitCode() == 1
}

func (g Git) Changes(ctx context.Context) (string, error) {
	return g.Run(ctx, "--no-optional-locks", "status", "--porcelain", "--untracked-files=normal")
}

// Files lists every file with an uncommitted change or untracked, and with ignored every ignored
// file, one literal path per file. The branch header git prints first is skipped: Run trims its
// output, which would eat the leading space of the first status line. A rename lists its new path
// once.
func (g Git) Files(ctx context.Context, ignored bool) ([]string, error) {
	args := []string{"--no-optional-locks", "status", "--porcelain", "-z", "--branch", "--untracked-files=all"}
	if ignored {
		args = append(args, "--ignored")
	}
	out, err := g.Run(ctx, args...)
	if err != nil {
		return nil, err
	}
	var files []string
	es := strings.Split(out, "\x00")
	for i := 1; i < len(es); i++ {
		if len(es[i]) < 4 {
			continue
		}
		files = append(files, es[i][3:])
		if strings.ContainsAny(es[i][:2], "RC") {
			i++
		}
	}
	return files, nil
}

func (g Git) Count(ctx context.Context, args ...string) (string, error) {
	return g.Run(ctx, slices.Concat([]string{"rev-list", "--count"}, args)...)
}

// ShaRE matches a full git object name, sha-1 or sha-256.
var ShaRE = shaMatcher{}

type shaMatcher struct{}

var shaRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
})

func (shaMatcher) MatchString(s string) bool { return shaRE().MatchString(s) }

func isHexSha(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

var ErrNoGit = errors.New("git not found on the filtered PATH")

var ErrNoDir = errors.New("git dir does not exist")

var ErrNotRepo = errors.New("not a git repository")

// notRepo keeps git's own message and is ErrNotRepo.
type notRepo struct{ error }

func (notRepo) Is(target error) bool { return target == ErrNotRepo }

type noDir string

func (d noDir) Error() string { return string(d) + " does not exist" }

func (noDir) Is(target error) bool { return target == ErrNoDir }

// core is a provider made of git calls, which run to completion past ctx's end, so a signal never
// cuts one mid-write. root is the containment dir every managed tree must lie strictly inside.
type core struct {
	g    Git
	root string
}

func (c core) in(dir string) Git {
	g := c.g
	g.Dir = dir
	return g
}

// inspectFast resolves GitDir and CommonDir directly in Go for a standard linked worktree
// (where <path>/.git is a regular file containing "gitdir: <dir>" and <gitdir>/commondir points
// to the shared git directory). Any non-standard layout returns ok=false so Inspect falls back
// to git rev-parse.
func inspectFast(path string) (Tree, bool) {
	if path == "" {
		return Tree{}, false
	}
	dotGit := filepath.Join(path, ".git")
	fi, err := os.Lstat(dotGit)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 4096 {
		return Tree{}, false
	}
	b, err := os.ReadFile(dotGit)
	if err != nil {
		return Tree{}, false
	}
	line := strings.TrimRight(string(b), "\r\n")
	rawGitDir, ok := strings.CutPrefix(line, "gitdir: ")
	if !ok || rawGitDir == "" || strings.ContainsAny(rawGitDir, "\r\n") {
		return Tree{}, false
	}
	gitDir := rawGitDir
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(path, gitDir)
	}
	gitDir, err = filepath.EvalSymlinks(gitDir)
	if err != nil {
		return Tree{}, false
	}
	gitDir = filepath.Clean(gitDir)
	if gfi, err := os.Stat(gitDir); err != nil || !gfi.IsDir() {
		return Tree{}, false
	}
	if hfi, err := os.Stat(filepath.Join(gitDir, "HEAD")); err != nil || hfi.IsDir() {
		return Tree{}, false
	}
	cb, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return Tree{}, false
	}
	rawCommon := strings.TrimSpace(string(cb))
	if rawCommon == "" || strings.ContainsAny(rawCommon, "\r\n") {
		return Tree{}, false
	}
	commonDir := rawCommon
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(gitDir, commonDir)
	}
	commonDir, err = filepath.EvalSymlinks(commonDir)
	if err != nil {
		return Tree{}, false
	}
	commonDir = filepath.Clean(commonDir)
	if cfi, err := os.Stat(commonDir); err != nil || !cfi.IsDir() {
		return Tree{}, false
	}
	return Tree{Path: path, GitDir: gitDir, CommonDir: commonDir}, true
}

func (c core) Inspect(ctx context.Context, path string) (Tree, error) {
	if t, ok := inspectFast(path); ok {
		return t, nil
	}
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

type direct struct{ core }

func (d direct) Acquire(ctx context.Context, s Spec) (Tree, error) { return d.Inspect(ctx, s.Primary) }

func (direct) Release(context.Context, Tree) error { return nil }

// checkDest proves that dest lies strictly inside root before Acquire reads, vacates, or creates
// it. A leaf symlink is reported with link=true so the caller unlinks it through store.RemoveAll
// (which verifies containment via os.Root without following the link) and never reads through it.
// A missing dest is accepted only when store.Inside proves its existing parent lies inside root.
func checkDest(root, dest string) (exists, link bool, err error) {
	fi, lerr := os.Lstat(dest)
	if lerr != nil && !errors.Is(lerr, fs.ErrNotExist) {
		return false, false, lerr
	}
	if lerr == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return true, true, nil
	}
	p, err := store.Inside(dest, root)
	if errors.Is(lerr, fs.ErrNotExist) {
		if p != "" && (err == nil || errors.Is(err, fs.ErrNotExist)) {
			return false, false, nil
		}
		if errors.Is(err, fs.ErrNotExist) {
			return false, false, fmt.Errorf("%s is not inside %s: %w", dest, root, err)
		}
		return false, false, err
	}
	if err != nil {
		return false, false, err
	}
	return true, false, nil
}

type gitWorktree struct{ core }

// unregister drops dest's registration in the primary, dest's dir being gone, and no other
// worktree's: git worktree remove names the one path. A dest that is not registered is left alone.
func unregister(ctx context.Context, g Git, dest string) error {
	parent, err := filepath.EvalSymlinks(filepath.Dir(dest))
	if err != nil {
		return err
	}
	out, err := g.Run(ctx, "worktree", "list", "--porcelain")
	if err != nil {
		return err
	}
	if !slices.Contains(strings.Split(out, "\n"), "worktree "+filepath.Join(parent, filepath.Base(dest))) {
		return nil
	}
	_, err = g.Run(ctx, "worktree", "remove", "--force", "--", dest)
	return err
}

// Acquire takes dest back from an acquire that was cut off before anything recorded its tree: the
// tree goes through os.Root, then its registration, and the writer's branch, which lives in the
// primary with its commits, is taken again below.
func (w gitWorktree) Acquire(ctx context.Context, s Spec) (Tree, error) {
	ctx = context.WithoutCancel(ctx)
	g := w.in(s.Primary)
	left, _, err := checkDest(w.root, s.Dest)
	if err != nil {
		return Tree{}, err
	}
	if left {
		if err := store.RemoveAll(w.root, s.Dest); err != nil {
			return Tree{}, err
		}
		if err := unregister(ctx, g, s.Dest); err != nil {
			return Tree{}, err
		}
	}
	args := []string{"worktree", "add", "-b", s.Branch, "--", s.Dest, s.Base}
	if s.Reader {
		// --force takes back a reader's path whose tree is gone but still registered; git still
		// refuses a dir that is not empty.
		args = []string{"worktree", "add", "--force", "--detach", "--", s.Dest, s.Sha}
	} else if !s.Fresh {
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

// Release has git remove the tree only once store.Inside proves it lies inside w.root.
func (w gitWorktree) Release(ctx context.Context, t Tree) error {
	ctx = context.WithoutCancel(ctx)
	p, err := store.Inside(t.Path, w.root)
	if err != nil && (p == "" || !errors.Is(err, fs.ErrNotExist)) {
		return err
	}
	_, err = w.in(t.CommonDir).Run(ctx, "worktree", "remove", "--force", "--", p)
	return err
}

type clone struct{ core }

// Acquire clones through alternates, so the clone never hardlinks the primary's objects
// and writes only its own store, then checks out before the tree reaches a seat.
func (c clone) Acquire(ctx context.Context, s Spec) (Tree, error) {
	ctx = context.WithoutCancel(ctx)
	left, link, err := checkDest(c.root, s.Dest)
	if err != nil {
		return Tree{}, err
	}
	if !s.Reader && left && !link {
		if err := c.keepsWork(ctx, s); err != nil {
			return Tree{}, err
		}
	}
	if left {
		if err := store.RemoveAll(c.root, s.Dest); err != nil {
			return Tree{}, err
		}
	}
	if _, err := c.in(s.Primary).Run(ctx, "clone", "--shared", "--no-checkout", "--", s.Primary, s.Dest); err != nil {
		return Tree{}, err
	}
	args := []string{"checkout", "-b", s.Branch, s.Base}
	if s.Reader {
		args = []string{"checkout", "--detach", s.Sha}
	}
	_, err = c.in(s.Dest).Run(ctx, args...)
	var t Tree
	if err == nil {
		t, err = c.Inspect(ctx, s.Dest)
	}
	if err != nil {
		// Nothing records a tree that failed here, so the clone goes now or blocks the next acquire.
		return Tree{}, errors.Join(err, store.RemoveAll(c.root, s.Dest))
	}
	return t, nil
}

// keepsWork refuses while a writer's clone at dest holds a commit of the branch that the primary
// lacks or that s.Base does not contain: the branch lives only in the clone, so vacating dest
// would lose it.
func (c clone) keepsWork(ctx context.Context, s Spec) error {
	if _, err := os.Lstat(s.Dest); err != nil {
		return nil
	}
	tip, err := c.in(s.Primary).Run(ctx, "--git-dir", filepath.Join(s.Dest, ".git"), "rev-parse", "--verify", "-q", "refs/heads/"+s.Branch)
	if err != nil {
		return nil
	}
	if _, err := c.in(s.Primary).Run(ctx, "merge-base", "--is-ancestor", tip, s.Base); err != nil {
		return fmt.Errorf("the clone at %s holds commits of branch %s that %s does not have; nothing removed", s.Dest, s.Branch, s.Base)
	}
	return nil
}

// Release removes the clone through os.Root at c.root, so it never escapes the containment root.
func (c clone) Release(_ context.Context, t Tree) error {
	return store.RemoveAll(c.root, t.Path)
}
