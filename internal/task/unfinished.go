package task

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// unfinishedCap bounds what git says of a checkout's files or branches.
const unfinishedCap = 64 << 10

// Unfinished counts what the checkout of project holds that is not in its base: files, its uncommitted
// changes, an untracked directory as one, and branches, the local ones with commits the base lacks,
// but for those of skip and those another worktree has checked out, where someone is at work. A
// count stops at what git says within unfinishedCap. It only reads: git takes no lock and does not
// refresh the index.
func Unfinished(ctx context.Context, e Env, project string, skip []string) (files, branches int, err error) {
	p, ok := e.Config.Projects[project]
	if !ok {
		return 0, 0, fmt.Errorf("no project %s", project)
	}
	g := e.Git(p.Path, p.CacheEnv)
	out, _, err := g.RunRaw(ctx, unfinishedCap, "--no-optional-locks", "status", "--porcelain", "-z", "--no-renames", "--untracked-files=normal", "--ignore-submodules=dirty")
	if err != nil {
		return 0, 0, err
	}
	base := "HEAD"
	if p.Base != "" {
		base = "refs/heads/" + p.Base
	}
	refs, _, err := g.RunRaw(ctx, unfinishedCap, "for-each-ref", "--no-merged="+base, "--format=%(if:equals=*)%(HEAD)%(then)%(else)%(if)%(worktreepath)%(then)elsewhere %(end)%(end)%(refname)", "refs/heads")
	if err != nil {
		return 0, 0, err
	}
	for ref := range strings.Lines(refs) {
		if b, ok := strings.CutPrefix(ref, "refs/heads/"); ok && strings.HasSuffix(b, "\n") && !slices.Contains(skip, strings.TrimSuffix(b, "\n")) {
			branches++
		}
	}
	return strings.Count(out, "\x00"), branches, nil
}
