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

// Review is the lead form of munsu review: a new round on the hand-in branch's tip.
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
			proj := e.Config.Projects[t.Project]
			sha, err := e.git(proj.Path, proj.CacheEnv).Run(context.Background(), "rev-parse", "--verify", "refs/heads/munsu/"+id+"-"+s)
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
