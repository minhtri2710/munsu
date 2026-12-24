package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// provenTree is where git may read seat name's tree for a person: the tree's proven path, "" when
// there is none or it is gone, else a refusal. seat.yaml and the tree's .git are the seat's to
// write, so the path must be the seat's own tree, or for a seat that works in the primary the
// configured primary itself, and the git dirs its .git names must be that tree's own or the
// primary's. It guards reads only; owned is what stop proves before it deletes.
func (t *Task) provenTree(ctx context.Context, e Env, name string, s *taskdir.Seat) (string, error) {
	if s.Tree.Path == "" {
		return "", nil
	}
	path, err := t.proveTree(ctx, e, name, s)
	if err != nil && !errors.As(err, new(*refusal.Refusal)) {
		err = refusal.Lead("seat "+t.tag(name)+": ", err, "nothing read; correct "+t.SeatDir(name).SeatYAML()+" or the tree it names")
	}
	return path, err
}

func (t *Task) proveTree(ctx context.Context, e Env, name string, s *taskdir.Seat) (string, error) {
	if s.Caps().InPrimary {
		primary, _, err := t.provenPrimary(ctx, e)
		if err != nil {
			return "", err
		}
		got, err := filepath.EvalSymlinks(s.Tree.Path)
		if err != nil {
			return "", err
		}
		if got != primary {
			return "", fmt.Errorf("its recorded tree %s is not the primary %s", s.Tree.Path, primary)
		}
		return primary, nil
	}
	tree, err := t.owned(ctx, e, name, s)
	if err != nil || tree.Path == "" {
		return "", err
	}
	if _, err := os.Lstat(tree.Path); errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	got, err := t.inspectTree(ctx, e, s.Provider, name, tree.Path)
	if err != nil {
		return "", err
	}
	if _, err := store.Inside(got.CommonDir, got.Path); err != nil {
		// Not a clone's own: then it must be the primary's, and the git dir its entry there.
		_, common, err := t.provenPrimary(ctx, e)
		if err != nil {
			return "", err
		}
		if common != got.CommonDir {
			return "", fmt.Errorf("git dir %s of its tree is neither in the tree nor the primary's", got.CommonDir)
		}
	}
	if _, err := t.gitDir(ctx, e, name, got); err != nil {
		return "", err
	}
	return got.Path, nil
}

// inspectTree is what provider's Inspect and git agree the tree at path is.
func (t *Task) inspectTree(ctx context.Context, e Env, provider, seat, path string) (worktree.Tree, error) {
	_, p, err := t.provider(e, provider, seat, t.deliver(e))
	if err != nil {
		return worktree.Tree{}, err
	}
	return worktree.VerifyFast(ctx, e.Git("", e.Config.Projects[t.Project].CacheEnv), p, path)
}

// provenPrimary is the configured primary, links resolved, and its common git dir. A seat that
// works in the primary can rewrite its .git, so the git dirs that names must lie inside it, or be
// those of a linked worktree, whose own entry names it back.
func (t *Task) provenPrimary(ctx context.Context, e Env) (string, string, error) {
	configured, err := t.primary(e)
	if err != nil {
		return "", "", err
	}
	primary, err := filepath.EvalSymlinks(configured)
	if err != nil {
		return "", "", err
	}
	got, err := t.inspectTree(ctx, e, worktree.Direct, "", primary)
	if err != nil {
		return "", "", err
	}
	_, inGit := store.Inside(got.GitDir, primary)
	_, inCommon := store.Inside(got.CommonDir, primary)
	if inGit == nil && inCommon == nil {
		return primary, got.CommonDir, nil
	}
	raw, err := store.ReadNoFollow(filepath.Join(got.GitDir, "gitdir"), 4<<10)
	named := strings.TrimSpace(string(raw))
	if err == nil && !filepath.IsAbs(named) {
		named = filepath.Join(got.GitDir, named)
	}
	dir, derr := filepath.EvalSymlinks(filepath.Dir(named))
	if cmp.Or(err, derr) != nil || dir != primary || filepath.Base(named) != ".git" || filepath.Dir(got.GitDir) != filepath.Join(got.CommonDir, "worktrees") {
		return "", "", fmt.Errorf("git dir %s of the primary %s is neither inside it nor its own linked worktree entry", got.GitDir, primary)
	}
	return primary, got.CommonDir, nil
}
