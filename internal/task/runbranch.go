package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// RunBranch is the branch of a formula run in Project's primary, which munsu alone moves.
type RunBranch struct{ Project, Name string }

func (b RunBranch) git(e Env) worktree.Git {
	p := e.Config.Projects[b.Project]
	return e.Git(p.Path, p.CacheEnv)
}

// CanMerge refuses a git too old to merge apart from a checkout, asked with commit sha.
func (b RunBranch) CanMerge(ctx context.Context, e Env, sha string) error {
	_, _, err := b.git(e).MergeTree(ctx, sha, sha)
	if errors.Is(err, worktree.ErrOldGit) {
		return &refusal.Refusal{Why: "this git cannot merge a run's steps away from your checkout", Step: "update git to 2.38 or later, then run it again"}
	}
	return err
}

// Tip is where b is, "" when it is gone.
func (b RunBranch) Tip(ctx context.Context, e Env) (string, error) {
	tip, err := b.git(e).Run(ctx, "rev-parse", "--verify", "-q", "refs/heads/"+b.Name)
	if worktree.NoRef(err) {
		return "", nil
	}
	return tip, err
}

// Move moves b from from to to, "" for no branch, and refuses one that is elsewhere.
func (b RunBranch) Move(ctx context.Context, e Env, from, to string) error {
	args := []string{"update-ref", "--no-deref", "refs/heads/" + b.Name, to, cmp.Or(from, strings.Repeat("0", 40))}
	if to == "" {
		args = []string{"update-ref", "--no-deref", "-d", "refs/heads/" + b.Name, from}
	}
	_, err := b.git(e).Run(ctx, args...)
	return err
}

// CheckedOut is whether a worktree of the primary has b checked out.
func (b RunBranch) CheckedOut(ctx context.Context, e Env) (bool, error) {
	trees, err := b.git(e).Run(ctx, "worktree", "list", "--porcelain")
	return slices.Contains(strings.Split(trees, "\n"), "branch refs/heads/"+b.Name), err
}

// Merge merges sha into from, a commit of b, in a clone it removes, runs the project's required
// checks on the result and puts it in the primary's objects, no ref moved. made is told of the
// merge before its checks run, which checks are. conflicts are the paths that kept it from being made. ref names the
// task and again the command that merges once more.
func (b RunBranch) Merge(ctx context.Context, e Env, from, sha string, ref TaskRef, message, again string, made func(merge string) error) (checks []CheckEvidence, conflicts []string, err error) {
	id := ref.ID
	t, err := LoadAs(e, id, ref.UUID)
	if err != nil {
		return nil, nil, err
	}
	update, _ := t.HandinMerge(b.Name)
	if err := os.MkdirAll(e.Home.Tmp(), 0o700); err != nil {
		return nil, nil, err
	}
	tmp, err := os.MkdirTemp(e.Home.Tmp(), "merge-"+id+"-")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(tmp)
	// The clone has none of the merge drivers the primary's config may name.
	dir := filepath.Join(tmp, "repo")
	if err := b.git(e).Clone(ctx, tmp, dir); err != nil {
		return nil, nil, err
	}
	g := e.Git(dir, e.Config.Projects[b.Project].CacheEnv)
	for _, who := range []string{"AUTHOR", "COMMITTER"} {
		g.Env = append(g.Env, "GIT_"+who+"_NAME=munsu", "GIT_"+who+"_EMAIL=munsu@localhost")
	}
	merge := from
	if _, err := g.Run(ctx, "merge-base", "--is-ancestor", sha, from); err != nil {
		if !worktree.NoRef(err) {
			return nil, nil, err
		}
		tree, paths, err := g.MergeTree(ctx, from, sha)
		if err != nil {
			return nil, nil, err
		}
		if len(paths) > 0 {
			for _, c := range paths {
				conflicts = append(conflicts, Tail(c, 200))
			}
			return nil, conflicts, &refusal.Refusal{Why: fmt.Sprintf("%s conflicts with %s in %s", sha, b.Name, strings.Join(conflicts, ", ")),
				Step: fmt.Sprintf("have the writer of %s run %s, resolve it and hand in again with munsu done", id, update)}
		}
		if merge, err = g.Run(ctx, "commit-tree", tree, "-p", from, "-p", sha, "-m", message); err != nil {
			return nil, nil, err
		}
	}
	if err := made(merge); err != nil {
		return nil, nil, err
	}
	rec, err := CheckCommit(ctx, e, b.Project, dir, id, merge)
	if err != nil {
		return nil, nil, err
	}
	for _, c := range rec.Results {
		if !c.OK {
			return nil, nil, &refusal.Refusal{Why: fmt.Sprintf("required check %s fails on %s merged with %s (exit %d): %s", c.Name, sha, b.Name, c.ExitCode, Tail(c.Output, 1000)),
				Step: fmt.Sprintf("have the writer of %s run %s, fix it and hand in again, or run the check again with %s", id, update, again)}
		}
	}
	if !rec.Passed {
		return nil, nil, errors.New("the required checks did not pass")
	}
	if _, err := g.Run(ctx, "update-ref", "refs/munsu/merge", merge); err != nil {
		return nil, nil, err
	}
	_, err = b.git(e).Run(ctx, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--", dir, "refs/munsu/merge")
	return evidenceOf(rec), nil, err
}

// Primary is how b's project stands for a merge of a commit into a branch.
type Primary struct {
	Path string
	// On is the branch checked out, "" for none, and Dirty how many files are not committed.
	On    string
	Dirty int
	// Base is where the branch is, "" when it is gone, and Held whether it holds the commit.
	Base string
	Held bool
}

// Primary reads b's project for a merge of head into the branch base.
func (b RunBranch) Primary(ctx context.Context, e Env, base, head string) (p Primary, err error) {
	g := b.git(e)
	p.Path = e.Config.Projects[b.Project].Path
	if p.On, err = g.Run(ctx, "symbolic-ref", "--short", "-q", "HEAD"); err != nil && !worktree.NoRef(err) {
		return p, err
	}
	files, err := g.Files(ctx, false)
	if err != nil {
		return p, err
	}
	p.Dirty = len(files)
	if p.Base, err = (RunBranch{b.Project, base}).Tip(ctx, e); err != nil || p.Base == "" {
		return p, err
	}
	_, err = g.Run(ctx, "merge-base", "--is-ancestor", head, p.Base)
	if p.Held = err == nil; worktree.NoRef(err) {
		err = nil
	}
	return p, err
}

// Changes lists the files between base and head, and says why when the list is not whole.
func (b RunBranch) Changes(ctx context.Context, e Env, base, head string) ([]ChangedFile, string, error) {
	return changedFiles(ctx, b.git(e), base, head)
}

// Diff is the diff of path, one of the files Changes lists.
func (b RunBranch) Diff(ctx context.Context, e Env, base, head, path string) (FileDiff, error) {
	return fileDiff(ctx, b.git(e), base, head, path)
}
