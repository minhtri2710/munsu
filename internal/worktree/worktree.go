package worktree

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	Path      string
	GitDir    string
	CommonDir string
}

// Base and Sha are rev-parsed full hex.
type Spec struct {
	Primary string
	Dest    string
	Branch  string
	Base    string
	Sha     string
	Reader  bool
	Fresh   bool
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

// VerifyFast checks that path is a registered worktree whose HEAD resolves to a valid commit,
// without running a full-repo fsck. Normal restarts of an already-live seat use it; Adopt adds
// fsck for resume and crash recovery. Its one git process also proves git reads the tree as
// Inspect does, so a tree git reads another way, as by core.worktree, is refused.
func VerifyFast(ctx context.Context, g Git, p Provider, path string) (Tree, error) {
	t, err := p.Inspect(ctx, path)
	if err != nil {
		return Tree{}, err
	}
	ctx = context.WithoutCancel(ctx)
	g.Dir = t.Path
	out, err := g.Run(ctx, "rev-parse", "--verify", "HEAD", "--path-format=absolute", "--show-toplevel", "--git-dir", "--git-common-dir")
	if err != nil {
		return Tree{}, err
	}
	top, err := filepath.EvalSymlinks(t.Path)
	if err != nil {
		return Tree{}, err
	}
	if got := strings.Split(out, "\n"); len(got) != 4 || got[0] != top || got[1] != t.GitDir || got[2] != t.CommonDir || !ShaRE.MatchString(got[3]) {
		return Tree{}, fmt.Errorf("git reads the tree at %s otherwise than munsu, which reads git dir %s and common dir %s: %q; munsu takes no core.worktree or git dir set elsewhere", t.Path, t.GitDir, t.CommonDir, out)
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
	// Hooks has git run the repo's hooks, as the Human's own git there does.
	Hooks bool
	// Local are the files munsu copied into the tree at Dir, which Changes and Files leave out even
	// when the tree's branch no longer ignores them.
	Local []string
}

// NoMaintenance is the git setting under which a commit, merge or fetch starts no repack. git runs
// that maintenance detached and gives up its lock as it detaches, so two started close together
// repack at once and can each delete what the other counts on: worktrees share one object store, and
// commits just made in it are lost. A repository's own config outranks a gitconfig file, so munsu
// gives it as -c, or in ConfigEnv.
const NoMaintenance = "maintenance.auto=false"

// ConfigEnv is the variable git keeps its -c settings in, each quoted, for the git calls it makes.
const ConfigEnv = "GIT_CONFIG_PARAMETERS"

// GitArgv is the settings munsu gives its git, no hooks first.
func GitArgv() []string {
	return []string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "credential.helper=", "-c", NoMaintenance}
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

// ErrOldGit is a git that cannot merge without a working tree, one before 2.38.
var ErrOldGit = errors.New("git merge-tree has no --write-tree")

// MergeTree is the tree of the merge of commits ours and theirs, made in the object store alone, or
// the paths that conflict, at most 20 of them.
func (g Git) MergeTree(ctx context.Context, ours, theirs string) (tree string, conflicts []string, err error) {
	args := []string{"merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", ours, theirs}
	cmd, err := g.command(ctx, args)
	if err != nil {
		return "", nil, err
	}
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	rerr := proc.Run(cmd, time.Second)
	// What follows the tree is each conflicted path once.
	parts := strings.Split(strings.TrimRight(out.String(), "\x00"), "\x00")
	switch code, _ := proc.ExitCode(rerr); {
	case rerr == nil:
		return parts[0], nil, nil
	case code == 1 && len(parts) > 1:
		return "", parts[1:min(len(parts), 21)], nil
	case code == 129:
		return "", nil, ErrOldGit
	}
	return "", nil, gitError(args, rerr, &stderr)
}

// RunLimit is Run for a command whose output can be any size: it keeps at most limit bytes of
// git's stdout. Once git writes more, truncated is set, git is stopped, its pipe closed and its
// context cancelled, and out is the first limit bytes as git wrote them, untrimmed; how git then
// exits, by SIGPIPE, TERM or a write error, is not an error. Output within limit is trimmed as Run
// trims it.
func (g Git) RunLimit(ctx context.Context, limit int, args ...string) (out string, truncated bool, err error) {
	out, truncated, err = g.RunRaw(ctx, limit, args...)
	if !truncated {
		out = strings.TrimSpace(out)
	}
	return out, truncated, err
}

// RunRaw is RunLimit that leaves output within limit untrimmed too: a patch's last lines may end
// in the whitespace the change is about.
func (g Git) RunRaw(ctx context.Context, limit int, args ...string) (out string, truncated bool, err error) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	cmd, err := g.command(ctx, args)
	if err != nil {
		return "", false, err
	}
	limit = max(limit, 0)
	w := &capped{n: limit + 1, stop: stop}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = w, &stderr
	err = proc.Run(cmd, time.Second)
	if w.full {
		return string(w.b[:limit]), true, nil
	}
	if err := gitError(args, err, &stderr); err != nil {
		return "", false, err
	}
	return string(w.b), false, nil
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
	argv := GitArgv()
	if g.Hooks {
		argv = argv[2:]
	}
	cmd := exec.CommandContext(ctx, bin, append(argv, args...)...)
	// At ctx's end git gets TERM, on which it removes its lock files and exits; one that has not
	// exited a second later is killed, and Run returns then, though a child of git holds its pipes.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = time.Second
	cmd.Dir = g.Dir
	// Run and its callers tell git's errors by its English messages.
	cmd.Env = append(slices.Clip(g.Env), "LC_ALL=C")
	// A child of git can hold its pipes past its exit, which proc.Run bounds.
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
	return g.Run(ctx, append([]string{"--no-optional-locks", "status", "--porcelain", "--untracked-files=normal"}, g.others()...)...)
}

// others is the pathspec of every file but g.Local.
func (g Git) others() []string {
	if len(g.Local) == 0 {
		return nil
	}
	spec := []string{"--"}
	for _, n := range g.Local {
		spec = append(spec, ":(top,exclude,literal)"+n)
	}
	return spec
}

// Files lists every file with an uncommitted change or untracked, and with ignored every ignored
// file, one literal path per file. The branch header git prints first is skipped: Run trims its
// output, which would eat the leading space of the first status line. A rename lists its new path
// once.
func (g Git) Files(ctx context.Context, ignored bool) ([]string, error) {
	args := []string{"--no-optional-locks", "status", "--porcelain", "-z", "--branch", "--untracked-files=all"}
	if ignored {
		args = append(args, "--ignored")
	} else {
		args = append(args, g.others()...)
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

// Inspect reads path's git dir and common dir as git does, without git, in their absolute real
// paths: path/.git is the git dir, or a file "gitdir: DIR" naming it, and the git dir's commondir
// file, when there is one, names the common dir; a relative name is the dir holding it. Any other
// layout is refused, a bare repo and a git dir or tree set in the environment included.
func (c core) Inspect(_ context.Context, path string) (Tree, error) {
	if err := c.redirected(path); err != nil {
		return Tree{}, err
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return Tree{}, noDir(path)
	} else if err != nil {
		return Tree{}, err
	}
	dotgit := filepath.Join(path, ".git")
	fi, err := os.Stat(dotgit)
	if errors.Is(err, fs.ErrNotExist) {
		if isGitDir(path) {
			return Tree{}, fmt.Errorf("%s is a bare repository, which has no tree", path)
		}
		return Tree{}, notRepo{fmt.Errorf("%s is not a git repository: it has no .git", path)}
	} else if err != nil {
		return Tree{}, err
	}
	gitDir := dotgit
	if !fi.IsDir() {
		raw, err := store.ReadNoFollow(dotgit, 4<<10)
		if err != nil {
			return Tree{}, err
		}
		named, ok := strings.CutPrefix(line(raw), "gitdir: ")
		if !ok || named == "" || strings.ContainsAny(named, "\r\n\x00") {
			// The file's body is the seat's to write, so the refusal names the file alone.
			return Tree{}, fmt.Errorf("%s is not a gitdir file: want one line \"gitdir: DIR\"", dotgit)
		}
		if gitDir, err = relativeTo(path, named); err != nil {
			return Tree{}, fmt.Errorf("%s names no git dir: %w", dotgit, err)
		}
	}
	if gitDir, err = realGitDir(gitDir); err != nil {
		return Tree{}, fmt.Errorf("%s names no git dir: %w", dotgit, err)
	}
	common := gitDir
	cfile := filepath.Join(gitDir, "commondir")
	raw, err := store.ReadNoFollow(cfile, 4<<10)
	if err == nil {
		named := line(raw)
		if named == "" || strings.ContainsAny(named, "\r\n\x00") {
			return Tree{}, fmt.Errorf("%s is not a commondir file: want one line naming a dir", cfile)
		}
		if common, err = relativeTo(gitDir, named); err == nil {
			common, err = realGitDir(common)
		}
		if err != nil {
			return Tree{}, fmt.Errorf("%s names no common dir: %w", cfile, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Tree{}, err
	}
	// git takes a dir for a repository only with its objects and refs, which live in the common dir.
	for _, d := range []string{"objects", "refs"} {
		if fi, err := os.Stat(filepath.Join(common, d)); err != nil || !fi.IsDir() {
			return Tree{}, notRepo{fmt.Errorf("%s is not a git repository: %s has no %s dir", path, common, d)}
		}
	}
	return Tree{Path: path, GitDir: gitDir, CommonDir: common}, nil
}

// line is a metadata file's one line, its line end cut as git cuts it, LF or CRLF.
func line(raw []byte) string {
	return strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
}

// relativeTo is name, relative to dir when it is not absolute, from dir's real path: a ".."
// in name climbs from where the file physically is, as git reads it.
func relativeTo(dir, name string) (string, error) {
	if filepath.IsAbs(name) {
		return name, nil
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(real, name), nil
}

// redirected refuses a git dir or tree set in munsu's environment, which would point every git
// call at another repository: an acquire checks it before its first git call, which would
// otherwise change that repository and leave what it made unrecorded.
func (c core) redirected(path string) error {
	for _, v := range []string{"GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE"} {
		if _, ok := store.LookupEnv(c.g.Env, v); ok {
			return fmt.Errorf("%s is set in munsu's environment; unset it to use the tree at %s", v, path)
		}
	}
	return nil
}

// realGitDir is dir's real path when it holds a HEAD, as every git dir and common dir does.
func realGitDir(dir string) (string, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	if !isGitDir(real) {
		return "", fmt.Errorf("%s has no HEAD", real)
	}
	return real, nil
}

func isGitDir(dir string) bool {
	fi, err := os.Stat(filepath.Join(dir, "HEAD"))
	return err == nil && fi.Mode().IsRegular()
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
	p, err := store.Inside(dest, root)
	if lerr == nil && fi.Mode()&fs.ModeSymlink != 0 {
		if err != nil && !errors.Is(err, store.ErrLink) {
			return false, false, err
		}
		return true, true, nil
	}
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

// LockRepo takes the cross-process lock that serializes every munsu change to the worktrees of
// g.Dir's repo: git worktree add and remove each rewrite the shared .git/worktrees, and two at
// once can each read the other's half-made entry. The lock is a flock on a file beside root, the
// trees dir of one task, keyed by the real path of the repo's common dir, so every task and stop
// on one repo takes the same file and munsu writes nothing into the repo. Lock order: it is the
// innermost lock. A caller may hold its task flock and seat claims, never spawn.lock, takes no
// other lock while it holds this one, and holds it only for its git calls, never across a spawn.
func LockRepo(ctx context.Context, g Git, root string) (unlock func(), err error) {
	common, err := g.Run(context.WithoutCancel(ctx), "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	if common, err = filepath.EvalSymlinks(common); err != nil {
		return nil, err
	}
	dir := filepath.Dir(filepath.Clean(root))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(common))
	f, err := store.LockFile(syscall.LOCK_EX, func() (*os.File, error) {
		return os.OpenFile(filepath.Join(dir, ".wt-"+hex.EncodeToString(sum[:8])+".lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	})
	if err != nil {
		return nil, err
	}
	return func() { store.Unflock(f) }, nil
}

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
	if err := w.redirected(s.Dest); err != nil {
		return Tree{}, err
	}
	g := w.in(s.Primary)
	left, _, err := checkDest(w.root, s.Dest)
	if err != nil {
		return Tree{}, err
	}
	unlock, err := LockRepo(ctx, g, w.root)
	if err != nil {
		return Tree{}, err
	}
	defer unlock()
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
	g := w.in(t.CommonDir)
	unlock, err := LockRepo(ctx, g, w.root)
	if err != nil {
		return err
	}
	defer unlock()
	_, err = g.Run(ctx, "worktree", "remove", "--force", "--", p)
	return err
}

// cloneLimit is how long after its start Clone may make a clone again, over a repo that keeps
// changing under it.
const cloneLimit = time.Minute

// Clone makes dest, a path inside root with nothing at it, a clone of the repo at g.Dir with
// nothing checked out. It owns every object the repo holds, those no ref reaches too: on one
// filesystem git hardlinks the object files, which it never rewrites in place, so a gc --prune in
// the repo drops only its own names; across filesystems git copies them, which an explicit --local
// would refuse with a cross-device link error. It writes nothing into the repo and adds no ref
// there.
//
// git lists the object files and then links each, while a repack, which a commit of the Human's
// can start, moves loose objects into a new pack and deletes them. That fails the clone, or leaves it short of
// objects with exit 0, and a checkout that lacks a blob exits 0 too. So a clone counts only when the
// repo's packs were the same before and after it: a loose file goes only once a pack holds its
// object, and that pack was then there to be linked. A failed clone is made again only if the repo's
// object files changed meanwhile; any other failure is final.
func (g Git) Clone(ctx context.Context, root, dest string) error {
	objects, err := g.Run(ctx, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return err
	}
	for end := time.Now().Add(cloneLimit); ; {
		packs, dirs, err := objectFiles(objects)
		if err != nil {
			return err
		}
		_, err = g.Run(ctx, "clone", "--quiet", "--no-checkout", "--", g.Dir, dest)
		packsNow, dirsNow, serr := objectFiles(objects)
		if err == nil && serr == nil && packsNow == packs {
			return nil
		}
		if err == nil && serr == nil {
			err = fmt.Errorf("git repacked %s while munsu cloned it", g.Dir)
		}
		err = errors.Join(err, serr)
		if rerr := store.RemoveAll(root, dest); rerr != nil {
			return errors.Join(err, rerr)
		}
		if serr != nil || dirsNow == dirs || ctx.Err() != nil || time.Now().After(end) {
			return err
		}
	}
}

// objectFiles is the state of a repo's objects dir: the names of its packs, by the index git
// writes last, and its dirs with the time a file was last added to or deleted from each.
func objectFiles(objects string) (packs, dirs string, err error) {
	ents, err := os.ReadDir(objects)
	if err != nil {
		return "", "", err
	}
	var idx, times strings.Builder
	for _, e := range ents {
		fi, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		fmt.Fprintln(&times, e.Name(), fi.ModTime().UnixNano())
	}
	ents, err = os.ReadDir(filepath.Join(objects, "pack"))
	if err != nil {
		return "", "", err
	}
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".idx") {
			fmt.Fprintln(&idx, e.Name())
		}
	}
	return idx.String(), times.String(), nil
}

type clone struct{ core }

// Acquire makes a clone with Git.Clone, which outlives a repack during it and, owning its objects,
// any gc after it, then checks out before the tree reaches a seat.
func (c clone) Acquire(ctx context.Context, s Spec) (Tree, error) {
	ctx = context.WithoutCancel(ctx)
	if err := c.redirected(s.Dest); err != nil {
		return Tree{}, err
	}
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
	if err := c.in(s.Primary).Clone(ctx, c.root, s.Dest); err != nil {
		return Tree{}, err
	}
	args := []string{"checkout", "-b", s.Branch, s.Base, "--"}
	if s.Reader {
		args = []string{"checkout", "--detach", s.Sha, "--"}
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
// would lose it. Any error reading dest or its git dir fails closed rather than treating an
// unreadable or corrupt clone as having no work to keep; only a missing dest or a valid git dir
// where the branch ref genuinely does not exist allows vacating dest.
func (c clone) keepsWork(ctx context.Context, s Spec) error {
	if _, err := os.Lstat(s.Dest); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	gitDir := filepath.Join(s.Dest, ".git")
	tip, err := c.in(s.Primary).Run(ctx, "--git-dir", gitDir, "rev-parse", "--verify", "-q", "refs/heads/"+s.Branch)
	if err != nil {
		// git rev-parse --verify -q exits 1 with empty stderr solely when the ref does not exist;
		// gitError wraps exit status with stderr when non-empty (dropping *exec.ExitError), so
		// NoRef is false on broken-ref warnings and fatal errors (exit 128).
		if NoRef(err) {
			return nil
		}
		return fmt.Errorf("cannot verify whether the clone at %s holds commits of branch %s; nothing removed: %w", s.Dest, s.Branch, err)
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
