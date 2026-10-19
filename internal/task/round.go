package task

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// Review is the lead form of munsu review: a new round on the tip of the hand-in branch in
// the primary, fetched there first from a clone tree.
func Review(e Env, id string) (int, error) {
	if err := checkID(id); err != nil {
		return 0, err
	}
	lk, err := store.LockTasks(e.Home, []string{id})
	if err != nil {
		return 0, err
	}
	defer lk.Unlock()
	t, err := Load(e, id)
	if err != nil {
		return 0, err
	}
	for _, s := range t.Layout.Seats() {
		if _, r, _ := t.role(s); r.HandIn {
			proj, ref := e.Config.Projects[t.Project], "refs/heads/munsu/"+id+"-"+s
			g, ctx := e.git(proj.Path, proj.CacheEnv), context.Background()
			hs, err := t.seat(s)
			if err == nil && hs.Provider == "clone" {
				_, err = g.Run(ctx, "fetch", "--no-tags", "--", hs.Tree.Path, "+"+ref+":"+ref)
			}
			sha := ""
			if err == nil {
				sha, err = g.Run(ctx, "rev-parse", "--verify", ref)
			}
			if err != nil {
				return 0, err
			}
			return t.OpenRound(e, sha)
		}
	}
	return 0, fmt.Errorf("task %s has no hand-in seat to review", id)
}

// OpenRound starts round n+1 on sha (§3 Review round): it appends the round line, kills
// the previous readers and releases their clones, and spawns each reader in a fresh clone.
// The caller holds the task flock.
func (t *Task) OpenRound(e Env, sha string) (int, error) {
	host, err := e.Host(t.Host)
	if err != nil {
		return 0, fmt.Errorf("pane host missing: %w", err)
	}
	rs, err := t.Rounds()
	if err != nil {
		return 0, err
	}
	n := len(rs) + 1
	if iso, _ := t.isolation(e); iso == "" {
		for _, name := range t.readers(n) {
			if role, _, _ := t.role(name); t.optIn(e, role) != nil {
				return 0, t.optIn(e, role)
			}
		}
	}
	path := filepath.Join(t.dir, "round")
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	if err := store.WriteFile(path, fmt.Appendf(data, "%d %s open\n", n, sha), 0o600); err != nil {
		return 0, err
	}
	ctx := context.Background()
	for _, name := range t.readers(n - 1) {
		s, err := t.seat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil {
			err = t.kill(host, name)
		}
		if err == nil && s.Tree.Path != "" {
			var p worktree.Provider
			if _, p, err = t.provider(e, s.Provider, name); err == nil {
				err = p.Release(ctx, s.Tree)
			}
		}
		if err != nil {
			return n, err
		}
	}
	var errs []error
	for _, name := range t.readers(n) {
		errs = append(errs, t.spawn(e, host, name, false))
	}
	return n, errors.Join(errs...)
}
