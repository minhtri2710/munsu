package task

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/redact"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// landLimit bounds each of Land's two halves, whose hooks can hang.
const landLimit = 10 * time.Minute

// underway are what git keeps of an operation that is not over, by what it is.
var underway = [][2]string{{"MERGE_HEAD", "merge"}, {"rebase-merge", "rebase"}, {"rebase-apply", "rebase"}, {"CHERRY_PICK_HEAD", "cherry-pick"}, {"REVERT_HEAD", "revert"}, {"sequencer", "cherry-pick or revert"}, {"BISECT_LOG", "bisect"}}

// Land merges head, the result of run, into the branch base, which is at from, in the checkout of b's
// project, as git merge --no-ff would there, and gives the merge. A refusal changes nothing there:
// git merges in a tree of its own first, where the hooks that can refuse run, and the checkout then
// goes forward to that merge, for which git looks at every file before it writes one.
func (b RunBranch) Land(ctx context.Context, e Env, run, base, from, head string) (merge string, err error) {
	// The merge goes on when the page that asked for it is gone.
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), landLimit)
	defer stop()
	if err := b.landable(ctx, e, base, from, head); err != nil {
		return "", err
	}
	path, strip := e.Config.Projects[b.Project].Path, e.Config.Projects[b.Project].CacheEnv
	hooks, err := b.mergeHooks(ctx, e)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(hooks)
	// No task's id starts with a dot. A tree that an earlier merge of run left is taken back.
	root := e.Home.Trees(".result")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	trees, _ := worktree.Core(worktree.GitWorktree, b.git(e), root)
	tree, err := trees.Acquire(ctx, worktree.Spec{Primary: path, Dest: filepath.Join(root, run), Sha: from, Reader: true})
	if err != nil {
		return "", err
	}
	defer trees.Release(ctx, tree)
	g := e.Git(tree.Path, strip)
	if _, err := g.Run(ctx, "-c", "core.hooksPath="+hooks, "-c", "rerere.enabled=false", "merge", "--no-ff", "--no-edit", "--into-name", base, head); err != nil {
		if out, _ := g.Run(ctx, "diff", "--name-only", "--diff-filter=U"); out != "" {
			paths := strings.Split(out, "\n")
			more := ""
			if n := len(paths) - 10; n > 0 {
				paths, more = paths[:10], fmt.Sprintf(" and %d more", n)
			}
			return "", &refusal.Refusal{Why: fmt.Sprintf("the result conflicts with %s in %s%s", redact.Shown(base), Tail(strings.Join(paths, ", "), 1000), more),
				Step: "nothing was changed; ask the agent to resolve it, or run the merge command in a terminal"}
		}
		return "", &refusal.Refusal{Why: "git, or a hook of yours, refused the merge: " + Tail(err.Error(), 1000), Step: "nothing was changed; fix what it says and merge again, or run the merge command in a terminal"}
	}
	if merge, err = g.Run(ctx, "rev-parse", "HEAD"); err != nil {
		return "", err
	}
	// The hooks can have taken minutes.
	if err := b.landable(ctx, e, base, from, head); err != nil {
		return "", err
	}
	g = b.git(e)
	g.Hooks = true
	ctx, stop = context.WithTimeout(context.WithoutCancel(ctx), landLimit)
	defer stop()
	_, err = g.Run(ctx, "merge", "--ff-only", "--no-squash", "--no-autostash", "--no-overwrite-ignore", merge)
	switch p, perr := b.Primary(ctx, e, base, head); {
	case perr != nil:
		return "", perr
	case p.Held:
		return merge, nil // whatever a hook said after it
	case p.Dirty > 0:
		return "", fmt.Errorf("the merge into %s stopped partway and left changed files in %s; look with git -C %[2]s status: %w", redact.Shown(base), ShellArg(p.Path), err)
	case err == nil:
		return "", fmt.Errorf("git merged nothing into %s", redact.Shown(base))
	}
	return "", &refusal.Refusal{Why: "git refused the merge: " + Tail(err.Error(), 1000), Step: "nothing was changed; fix what it says and merge again"}
}

// landable refuses a merge of head into base at from that the checkout is not ready for. Where a note
// of formula.MergeCommand says the same, it opens with the Why here, by which the card shows it once.
func (b RunBranch) landable(ctx context.Context, e Env, base, from, head string) error {
	p, err := b.Primary(ctx, e, base, head)
	if err != nil {
		return err
	}
	name, git := redact.Shown(base), "git -C "+ShellArg(p.Path)
	g := b.git(e)
	for _, u := range underway {
		at, err := g.Run(ctx, "rev-parse", "--path-format=absolute", "--git-path", u[0])
		if err != nil {
			return err
		}
		if _, err := os.Lstat(at); err == nil {
			return &refusal.Refusal{Why: fmt.Sprintf("a %s is in progress in %s", u[1], p.Path), Step: fmt.Sprintf("finish or abort it (%s status says how), then merge again", git)}
		}
	}
	switch {
	case p.Base == "":
		return &refusal.Refusal{Why: fmt.Sprintf("branch %s is gone from %s", name, p.Path), Step: "make it again, then merge"}
	case p.Base != from:
		return &refusal.Refusal{Why: name + " moved since you were shown the result", Step: "look at the card again, then merge"}
	case p.On == "":
		return &refusal.Refusal{Why: p.Path + " is on no branch", Step: fmt.Sprintf("a switch would leave commits made there behind: put them on one with %s switch -c NAME, then run %[1]s switch %[2]s and merge again", git, ShellArg(base))}
	case p.On != base:
		return &refusal.Refusal{Why: fmt.Sprintf("%s is on %s, not %s", p.Path, redact.Shown(p.On), name), Step: fmt.Sprintf("run %s switch %s, then merge again", git, ShellArg(base))}
	case p.Dirty > 0:
		return &refusal.Refusal{Why: fmt.Sprintf("%s has %d uncommitted or untracked files", p.Path, p.Dirty), Step: "commit or remove them, then merge again"}
	}
	id, err := directIn(e, b.Project, "")
	if err != nil {
		return err
	}
	if id != "" {
		return &refusal.Refusal{Why: fmt.Sprintf("the writers of task %s work in %s", id, p.Path), Step: fmt.Sprintf("merge once it is over, or stop it with munsu stop %s", id)}
	}
	return nil
}

// mergeHooks makes a dir with those of the primary's hooks that a merge runs before it is made, each
// run from where it is. The others run once, in the primary. It refuses a repo with a hook that this
// split would run twice, or that could refuse the merge once files changed.
func (b RunBranch) mergeHooks(ctx context.Context, e Env) (dir string, err error) {
	g := b.git(e)
	g.Hooks = true
	from, err := g.Run(ctx, "rev-parse", "--path-format=absolute", "--git-path", "hooks")
	if err != nil {
		return "", err
	}
	runs := func(name string) bool {
		fi, err := os.Stat(filepath.Join(from, name))
		return err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0
	}
	const both = "reference-transaction"
	set, err := g.Run(ctx, "config", "--get-regexp", `^hook\..*\.event$`, "^(post-merge|"+both+")$")
	if err != nil && !worktree.NoRef(err) {
		return "", err
	}
	if set != "" || runs(both) {
		return "", &refusal.Refusal{Why: "this repository has a " + both + " hook, or a post-merge hook in git's config, which munsu cannot merge around", Step: "nothing was changed; run the merge command in a terminal"}
	}
	if err := os.MkdirAll(e.Home.Tmp(), 0o700); err != nil {
		return "", err
	}
	if dir, err = os.MkdirTemp(e.Home.Tmp(), "hooks-"); err != nil {
		return "", err
	}
	for _, name := range []string{"pre-merge-commit", "prepare-commit-msg", "commit-msg"} {
		if !runs(name) {
			continue
		}
		if err := store.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexec "+ShellArg(filepath.Join(from, name))+" \"$@\"\n"), 0o700); err != nil {
			os.RemoveAll(dir)
			return "", err
		}
	}
	return dir, nil
}
