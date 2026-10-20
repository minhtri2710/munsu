package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// Review is munsu review: a new round on the tip of the hand-in branch in the primary, fetched
// there first from a clone tree. A managed review never re-rolls a FAIL (§2).
func Review(e Env, id string, managed bool) (int, error) {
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
	s := t.HandinSeat()
	if s == "" {
		return 0, fmt.Errorf("task %s has no hand-in seat to review", id)
	}
	sha, err := t.Tip(e, s)
	if err != nil {
		return 0, err
	}
	rs, err := t.Rounds()
	if err != nil {
		return 0, err
	}
	last := Round{Sha: t.BaseSha, Outcome: "the base"}
	if len(rs) > 0 {
		last = rs[len(rs)-1]
	}
	if managed && last.Outcome != "STALLED" && last.Sha == sha {
		return 0, fmt.Errorf("the head of task %s is still %s (%s); a managed review runs only after STALLED or a new hand-in commit", id, sha, cmp.Or(last.Outcome, "open"))
	}
	return t.OpenRound(e, sha)
}

// HandinSeat returns the hand-in seat, or "" when the layout has none.
func (t *Task) HandinSeat() string {
	for _, s := range t.Layout.Seats() {
		if _, r, _ := t.role(s); r.HandIn {
			return s
		}
	}
	return ""
}

// Tip returns the tip of the seat's branch in the primary, fetched there first from a
// clone tree.
func (t *Task) Tip(e Env, seat string) (string, error) {
	proj, ref := e.Config.Projects[t.Project], "refs/heads/munsu/"+t.ID+"-"+seat
	g, ctx := e.Git(proj.Path, proj.CacheEnv), context.Background()
	s, err := t.seat(seat)
	if err == nil && s.Provider == "clone" {
		_, err = g.Run(ctx, "fetch", "--no-tags", "--", s.Tree.Path, "+"+ref+":"+ref)
	}
	if err != nil {
		return "", err
	}
	return g.Run(ctx, "rev-parse", "--verify", ref)
}

// convene opens a council's one round on the base sha, once (§4 council).
func (t *Task) convene(e Env) error {
	if rs, err := t.Rounds(); err != nil || t.Layout.Council == nil || len(rs) > 0 {
		return err
	}
	_, err := t.OpenRound(e, t.BaseSha)
	return err
}

// OpenChair spawns a synthesis council's chair. The caller holds the task flock.
func (t *Task) OpenChair(e Env) error {
	host, err := e.Host(t.Host)
	if err != nil {
		return fmt.Errorf("pane host missing: %w", err)
	}
	return t.spawn(e, host, t.Layout.ChairSeat(), false)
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
		for _, name := range t.Readers(n) {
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
	for _, name := range t.Readers(n - 1) {
		s, err := t.seat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil {
			err = t.Kill(host, name)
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
	for _, name := range t.Readers(n) {
		errs = append(errs, t.spawn(e, host, name, false))
	}
	return n, errors.Join(errs...)
}
