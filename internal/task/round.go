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
		if t.Layout.Council != nil {
			return 0, fmt.Errorf("task %s has no hand-in seat to review; a council ends once the lead has read its notice: run munsu inbox %s, or end it now with munsu stop %[1]s", id, id)
		}
		return 0, fmt.Errorf("task %s has no hand-in seat to review; end the task with munsu stop %[1]s", id)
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

// Branch is the writer seat's recorded branch.
func (t *Task) Branch(seat string) string {
	s, _ := t.seat(seat)
	return s.Branch
}

// Tip returns the tip of the seat's branch in the primary, fetched there first from a
// clone tree.
func (t *Task) Tip(e Env, seat string) (string, error) {
	primary, err := t.primary(e)
	g, ctx := e.Git(primary, e.Config.Projects[t.Project].CacheEnv), context.Background()
	s, serr := t.seat(seat)
	ref := "refs/heads/" + s.Branch
	if err = cmp.Or(err, serr); err == nil && s.Provider == "clone" {
		var tree worktree.Tree
		if tree, err = t.owned(e, seat, s); err == nil {
			_, err = g.Run(ctx, "fetch", "--no-tags", "--", tree.Path, "+"+ref+":"+ref)
		}
	}
	if err != nil {
		return "", t.gone(e, err)
	}
	sha, err := g.Run(ctx, "rev-parse", "--verify", ref)
	return sha, t.gone(e, err)
}

// Identity is the committer name and email every writer seat commits with (§6).
func (t *Task) Identity(seat string) (name, email string) {
	return "munsu " + t.tag(seat), seat + "@" + t.ID + ".munsu.invalid"
}

// Strangers refuses a direct hand-in seat's sha while a commit on its first-parent line since
// the base has another committer: in a direct task only the hand-in seat commits (§3 Hand-in).
func (t *Task) Strangers(e Env, seat, sha string) error {
	s, err := t.seat(seat)
	if err != nil || s.Provider != "direct" {
		return err
	}
	proj := e.Config.Projects[t.Project]
	out, err := e.Git(proj.Path, proj.CacheEnv).Run(context.Background(), "log", "--first-parent", "--format=%h %ce", t.BaseSha+".."+sha)
	if err != nil {
		return err
	}
	_, me := t.Identity(seat)
	var odd []string
	for _, l := range strings.Split(out, "\n") {
		if h, who, _ := strings.Cut(l, " "); l != "" && who != me {
			odd = append(odd, h)
		}
	}
	if len(odd) == 0 {
		return nil
	}
	return fmt.Errorf("hand-in %s: commits %s were not committed by %s, and in a direct task only the hand-in seat commits; redo that work as the lead decides, then run munsu done again", sha, strings.Join(odd, ", "), t.tag(seat))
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
		return err
	}
	return t.spawn(e, host, t.Layout.ChairSeat(), false)
}

// OpenRound starts round n+1 on sha (§3 Review round): it appends the round line, kills
// the previous readers and releases their clones, and spawns each reader in a fresh clone.
// The caller holds the task flock.
func (t *Task) OpenRound(e Env, sha string) (int, error) {
	host, err := e.Host(t.Host)
	if err != nil {
		return 0, err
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
	for _, name := range t.Readers(n - 1) {
		s, err := t.seat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil {
			err = t.Kill(e, host, name)
		}
		if err == nil && s.Tree.Path != "" {
			err = t.release(e, name, s)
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
