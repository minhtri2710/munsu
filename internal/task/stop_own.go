package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// owned proves that what seat.yaml records for seat name lies where munsu put it before
// munsu deletes it or runs git on it: a tree inside the task's trees dir,
// exactly <trees dir>/<seat> for a core provider, whose git-worktree common dir is the
// primary's; the branch munsu/<id>-<seat>; a TMPDIR t/<8 hex>; and the seat's cache inside
// cache/. It returns the tree with its proven path and common dir, which callers act on; the
// path is empty when nothing is there.
func (t *Task) owned(ctx context.Context, e Env, name string, s *taskdir.Seat) (worktree.Tree, error) {
	prove := func(p, root string) (string, error) {
		q, err := store.Inside(p, root)
		if errors.Is(err, fs.ErrNotExist) {
			return q, nil
		}
		return q, err
	}
	// at reports whether proven path q is p, its parent's links resolved as Inside resolves them.
	at := func(q, p string) bool {
		dir, err := filepath.EvalSymlinks(filepath.Dir(p))
		return err == nil && q == filepath.Join(dir, filepath.Base(p))
	}
	tree := s.Tree
	var err error
	if s.Tree.Path != "" && !s.Caps().InPrimary {
		role, _, _ := t.role(name)
		prov, want := worktree.CapsOf(cmp.Or(s.Provider, t.defaultProvider(e, role))), filepath.Join(t.trees, name)
		tree.Path, err = prove(s.Tree.Path, t.trees)
		if err == nil && tree.Path != "" && prov.AtSeat && !at(tree.Path, want) {
			err = fmt.Errorf("%s is not the seat's tree %s", s.Tree.Path, want)
		}
		if err == nil && prov.Branches {
			tree.CommonDir, err = t.primaryGitDir(ctx, e, s.Tree.CommonDir)
		}
	}
	if b := seatBranch(t.ID, name); err == nil && s.Branch != "" && !s.Caps().InPrimary && s.Branch != b {
		err = fmt.Errorf("branch %s is not the seat's branch %s", s.Branch, b)
	}
	if err == nil && s.Tmp != "" {
		var q string
		q, err = prove(s.Tmp, e.Home.Tmp())
		if base := filepath.Base(s.Tmp); err == nil && q != "" && (!tmpRE.MatchString(base) || !at(q, e.Home.Tmp(base))) {
			err = fmt.Errorf("%s is not a TMPDIR munsu makes, %s", s.Tmp, e.Home.Tmp(tmpShape))
		}
	}
	if err == nil {
		_, err = prove(e.Home.Cache(t.ID, name), e.Home.Cache())
	}
	if errors.As(err, new(store.RootError)) {
		return worktree.Tree{}, refusal.Lead("seat "+t.tag(name)+": ", err, "nothing deleted; make it a real dir again")
	}
	if errors.Is(err, worktree.ErrNoDir) && t.vdir != "" {
		return worktree.Tree{}, refusal.Lead("seat "+t.tag(name)+": ", err, "nothing deleted; end its seats if they still run, then rm -r "+ShellArg(t.vdir))
	}
	if errors.Is(err, worktree.ErrNoDir) {
		return worktree.Tree{}, refusal.Lead("seat "+t.tag(name)+": ", err, fmt.Sprintf("nothing deleted; fix the path of project %s with %s", t.Project, EditConfig))
	}
	if err != nil {
		return worktree.Tree{}, refusal.Lead("seat "+t.tag(name)+": ", err, "nothing deleted; correct or clear it in "+t.SeatDir(name).SeatYAML())
	}
	return tree, nil
}

func (t *Task) commonDir(ctx context.Context, e Env) (string, error) {
	primary, err := t.primary(e)
	if err != nil {
		return "", err
	}
	return e.Git(primary, nil).Run(context.WithoutCancel(ctx), "rev-parse", "--path-format=absolute", "--git-common-dir")
}

// primaryGitDir proves a git-worktree common dir is the primary's, where git worktree remove
// runs, and returns it resolved.
func (t *Task) primaryGitDir(ctx context.Context, e Env, dir string) (string, error) {
	want, err := t.commonDir(ctx, e)
	a, aerr := filepath.EvalSymlinks(dir)
	b, berr := filepath.EvalSymlinks(want)
	if err = cmp.Or(err, aerr, berr); err != nil {
		return "", refusal.Lead("git dir "+dir+" cannot be checked against the primary's: ", err, "")
	}
	if a != b {
		return "", fmt.Errorf("git dir %s is not the primary's %s", dir, want)
	}
	return b, nil
}

// gitDir proves the git dir an adopted tree reports is its own before munsu removes locks
// there: inside the tree, as a clone's or the primary's is, or the tree's own entry in the
// primary's worktrees/, whose gitdir file names the tree's .git, as a git-worktree's is. The
// tree's .git is seat-writable.
func (t *Task) gitDir(ctx context.Context, e Env, name string, tr worktree.Tree) (string, error) {
	p, err := store.Inside(tr.GitDir, tr.Path)
	if err != nil {
		var common string
		if common, err = t.commonDir(ctx, e); err == nil {
			p, err = store.Inside(tr.GitDir, filepath.Join(common, "worktrees"))
		}
		var raw []byte
		if err == nil {
			raw, err = store.ReadNoFollow(filepath.Join(p, "gitdir"), 4<<10)
		}
		// git writes the path relative to the entry under worktree.useRelativePaths.
		named := strings.TrimSpace(string(raw))
		if !filepath.IsAbs(named) {
			named = filepath.Join(p, named)
		}
		dir, derr := filepath.EvalSymlinks(filepath.Dir(named))
		if own := filepath.Join(tr.Path, ".git"); err == nil && (derr != nil || filepath.Base(named) != ".git" || filepath.Join(dir, ".git") != own) {
			err = fmt.Errorf("its gitdir file names %q, not %s", esc.Strip(strings.TrimSpace(string(raw))), own)
		}
	}
	if err != nil {
		return "", refusal.Lead(fmt.Sprintf("seat %s/%s: git dir %s is neither in its tree nor its own entry in the primary's worktrees: ", t.ID, name, tr.GitDir), err,
			fmt.Sprintf("no lock removed; restore %s, then run the command again", filepath.Join(tr.Path, ".git")))
	}
	return p, nil
}

// release hands seat s's tree, as owned proved it, back to its provider, whose notices go to
// notices, then clears the tree from seat.yaml; s keeps it for the caller's report. A seat that
// never got a tree has nothing to release, and one whose tree is gone only has it cleared.
func (t *Task) release(ctx context.Context, e Env, name string, s *taskdir.Seat, tree worktree.Tree, notices func([]plugin.Notice)) error {
	if s.Tree.Path == "" {
		return nil
	}
	_, p, err := t.provider(e, s.Provider, name, notices)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(tree.Path); tree.Path != "" && err == nil {
		if err := p.Release(ctx, tree); err != nil {
			return err
		}
	}
	c := *s
	c.Tree = worktree.Tree{}
	return t.dir.WriteYAML(t.SeatDir(name).SeatYAML(), &c)
}

// stepped is a refusal that already names the Human's next command.
type stepped struct{ error }

func (s stepped) Unwrap() error { return s.error }

// cwdFree refuses while a process has its cwd in one of the trees, giving killed seats
// cwdWait to exit.
func cwdFree(e Env, trees []string, again string) error {
	if len(trees) == 0 {
		return nil
	}
	var hits []string
	err := e.Sys.waitFor(e.Sys.cwdWait, e.Sys.cwdTick, func() (bool, error) {
		bin, err := store.LookPath("lsof", e.getenv("PATH"))
		var out []byte
		if err == nil {
			out, err = exec.Command(bin, "-n", "-d", "cwd", "-Fpn").Output()
		}
		if err != nil && len(out) == 0 {
			return false, stepped{&refusal.Refusal{Why: fmt.Sprintf("lsof could not list process cwds (%v), so no tree is proven free", err), Step: fmt.Sprintf("install or fix lsof, then run %s again", again)}}
		}
		var pid string
		hits = nil
		for _, l := range strings.Split(string(out), "\n") {
			if p, ok := strings.CutPrefix(l, "p"); ok {
				pid = p
			} else if n, ok := strings.CutPrefix(l, "n"); ok && store.Under(n, trees) {
				hits = append(hits, "pid "+pid+" in "+n)
			}
		}
		return len(hits) == 0, nil
	})
	if errors.Is(err, errNotWithin) {
		return stepped{&refusal.Refusal{Why: fmt.Sprintf("a process has its cwd in a tree (%s)", strings.Join(hits, ", ")), Step: fmt.Sprintf("end it, then run %s again", again)}}
	}
	return err
}
