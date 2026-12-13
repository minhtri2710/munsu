package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"strings"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
)

func Thresholds(n int) (pass, fail int) { return n/2 + 1, n - n/2 }

func Tally(n, pass, fail int, allIn bool) taskdir.Outcome {
	needPass, needFail := Thresholds(n)
	switch {
	case pass >= needPass:
		return taskdir.RoundPass
	case fail >= needFail:
		return taskdir.RoundFail
	case allIn:
		return taskdir.RoundStalled
	}
	return taskdir.RoundOpen
}

// Votes counts the verdicts of readers; err joins each verdict file that exists but cannot be
// read, which counts as no verdict.
func (t *Task) Votes(readers []string) (pass, fail, in int, marks []taskdir.Mark, err error) {
	marks = make([]taskdir.Mark, len(readers))
	var errs []error
	for i, r := range readers {
		m, rerr := t.SeatDir(r).ReadMark()
		if rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			errs = append(errs, rerr)
			continue
		}
		if m.Verdict == "" {
			continue
		}
		marks[i] = m
		in++
		switch m.Verdict {
		case taskdir.VerdictPass:
			pass++
		case taskdir.VerdictFail:
			fail++
		}
	}
	return pass, fail, in, marks, errors.Join(errs...)
}

// Review is munsu review: a new round on the tip of the hand-in branch in the primary, fetched
// there first from a clone tree, refused while that tip is the base sha. A
// managed review, by the seat by of a manage request (lockFor), never re-rolls a FAIL. A
// round still open ends first, and is returned as the superseded round (OpenRound).
func Review(ctx context.Context, e Env, id, by string) (n int, superseded taskdir.Round, err error) {
	if err := ValidateID(id); err != nil {
		return 0, taskdir.Round{}, err
	}
	lk, err := lockFor(e, id, by, "")
	if err != nil {
		return 0, taskdir.Round{}, stopped(e, id, err)
	}
	defer lk.Unlock()
	t, err := loadLocked(e, id)
	if err != nil {
		return 0, taskdir.Round{}, err
	}
	s := t.HandinSeat()
	if s == "" {
		return 0, taskdir.Round{}, &refusal.Refusal{Why: fmt.Sprintf("task %s has no hand-in seat to review", id), Step: t.endStep(e.dead(t))}
	}
	sha, err := t.Tip(ctx, e, s)
	if err != nil {
		return 0, taskdir.Round{}, err
	}
	if sha == t.BaseSha {
		return 0, taskdir.Round{}, &refusal.Refusal{Why: fmt.Sprintf("the head of %s is still the task's base sha %s, so there is nothing to review", t.tag(s), sha), Step: fmt.Sprintf("have it commit its work (munsu send %s TEXT), then run munsu review %s again", t.tag(s), id)}
	}
	rs, err := t.dir.Rounds()
	if err != nil {
		return 0, taskdir.Round{}, err
	}
	if n := len(rs); by != "" && n > 0 && rs[n-1].Outcome != taskdir.RoundStalled && rs[n-1].Sha == sha {
		return 0, taskdir.Round{}, &refusal.Refusal{Why: fmt.Sprintf("the head of task %s is still %s (%s)", id, sha, rs[n-1].Outcome), Step: "a managed review runs only after STALLED or a new hand-in commit"}
	}
	return t.OpenRound(ctx, e, sha)
}

// dead maps each reader of t's open round that reads dead, and has no verdict, to its step. A
// seat reads no pane host, so from one it is empty.
func (e Env) dead(t *Task) map[string]string {
	r, open, err := t.CurrentRound()
	host, herr := e.Host(t.Host)
	if !open || err != nil || herr != nil || e.Seat != "" {
		return nil
	}
	dead := map[string]string{}
	for _, s := range t.Readers(r.N) {
		if id, err := t.ident(s); err == nil && !t.voted(s) && t.SeatAlive(e, host, s, id) == proc.Dead {
			dead[s], _ = e.DeadStep(t, s)
		}
	}
	return dead
}

func (t *Task) HandinSeat() string {
	for _, s := range t.Layout.Seats() {
		if _, r, _ := t.role(s); r.HandIn {
			return s
		}
	}
	return ""
}

func (t *Task) Branch(seat string) string {
	s, _ := t.seat(seat)
	return s.Branch
}

// HandinMerge is how a worker's branch reaches the hand-in seat's: git, the
// command the hand-in seat runs in its own tree, which fetches the branch first into a clone,
// and lead, the lead's step that names the branch to that seat.
func (t *Task) HandinMerge(branch string) (git, lead string) {
	hs := t.HandinSeat()
	s, _ := t.seat(hs)
	git = "git merge --no-ff --no-edit " + branch
	if s.Caps().Fetch {
		git = fmt.Sprintf("git fetch origin %s && git merge --no-ff --no-edit FETCH_HEAD", branch)
	}
	return git, fmt.Sprintf("name it to %s, the hand-in seat, with munsu send %s/%s TEXT, and %[1]s merges it with %[4]s", hs, t.ID, hs, git)
}

// Tip returns the tip of the seat's branch in the primary, fetched there first from a
// clone tree.
func (t *Task) Tip(ctx context.Context, e Env, seat string) (string, error) {
	primary, err := t.primary(e)
	g := e.Git(primary, e.Config.Projects[t.Project].CacheEnv)
	s, serr := t.seat(seat)
	ref := "refs/heads/" + s.Branch
	if err = cmp.Or(err, serr); err == nil && s.Caps().Fetch {
		var tree worktree.Tree
		if tree, err = t.owned(ctx, e, seat, s); err == nil {
			_, err = g.Run(ctx, "fetch", "--no-tags", "--", tree.Path, "+"+ref+":"+ref)
		}
	}
	if err != nil {
		return "", t.gone(e, err)
	}
	sha, err := g.Run(ctx, "rev-parse", "--verify", ref)
	return sha, t.gone(e, err)
}

// Behind is whether sha is on the line ending at tip, so the branch moved on past it; a sha git
// cannot find, that is no full sha, or that is off the branch is not.
func (t *Task) Behind(ctx context.Context, e Env, sha, tip string) bool {
	if !worktree.ShaRE.MatchString(sha) {
		return false
	}
	primary, err := t.primary(e)
	if err != nil {
		return false
	}
	_, err = e.Git(primary, e.Config.Projects[t.Project].CacheEnv).Run(ctx, "merge-base", "--is-ancestor", sha, tip)
	return err == nil
}

// Identity is the committer name and email every writer seat commits with.
func (t *Task) Identity(seat string) (name, email string) {
	return "munsu " + t.tag(seat), seat + "@" + t.ID + ".munsu.invalid"
}

// Strangers refuses a direct hand-in seat's sha while a commit on its first-parent line since
// the base has another committer: in a direct task only the hand-in seat commits.
func (t *Task) Strangers(ctx context.Context, e Env, seat, sha string) error {
	s, err := t.seat(seat)
	if err != nil || !s.Caps().InPrimary {
		return err
	}
	proj := e.Config.Projects[t.Project]
	out, err := e.Git(proj.Path, proj.CacheEnv).Run(ctx, "log", "--first-parent", "--format=%h %ce", t.BaseSha+".."+sha)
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

// Usage sums what t's seats spent, each as Seat.Spent reads it. err joins each seat.yaml or
// ident that cannot be read.
func (t *Task) Usage() (taskdir.Usage, error) {
	names, err := t.dir.SeatNames()
	errs := []error{err}
	var u taskdir.Usage
	for _, s := range names {
		st, err := t.seat(s)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		_, ierr := os.Lstat(t.SeatDir(s).Ident())
		if err == nil && ierr != nil && !errors.Is(ierr, fs.ErrNotExist) {
			err = ierr
		}
		if err != nil {
			errs = append(errs, err)
		} else if sp := st.Spent(t.Headless(s), ierr == nil); sp != nil {
			u = u.Add(*sp)
		}
	}
	return u, errors.Join(errs...)
}

// overBudget refuses what would charge t more, what being the clause that says what is refused,
// once t has spent its layout's max_cost_usd or max_tokens; a known part of an incomplete spend
// that reaches a cap refuses as spent. While a cap is set, a spend it cannot count whole refuses
// too: a usage that cannot be read, a run not yet counted, or a run that did not report all of
// what the cap counts, as unmetered spend is not free. With no cap it refuses nothing.
func (t *Task) overBudget(what string) error {
	lim := t.Layout.Limits
	if lim.MaxCostUSD == 0 && lim.MaxTokens == 0 {
		return nil
	}
	u, err := t.Usage()
	if err != nil {
		return fmt.Errorf("task %s has a budget, and what it spent cannot be read: %w", t.ID, err)
	}
	var why string
	tokens, over := u.InputTokens+u.OutputTokens, u.InputTokens > math.MaxInt64-u.OutputTokens
	switch {
	case lim.MaxCostUSD > 0 && u.CostUSD >= lim.MaxCostUSD:
		why = fmt.Sprintf("task %s has spent $%.4f of its max_cost_usd $%.4f", t.ID, u.CostUSD, lim.MaxCostUSD)
	case lim.MaxTokens > 0 && (over || tokens >= lim.MaxTokens):
		why = fmt.Sprintf("task %s has spent %d of its max_tokens %d", t.ID, tokens, lim.MaxTokens)
		if over {
			why = fmt.Sprintf("task %s has spent more tokens than munsu counts, past its max_tokens %d", t.ID, lim.MaxTokens)
		}
	case u.Uncollected > 0:
		return &refusal.Refusal{Why: fmt.Sprintf("task %s has a budget, and %s not yet counted, so %s", t.ID, Plural(u.Uncollected, "1 headless run is", fmt.Sprintf("%d headless runs are", u.Uncollected)), what),
			Step: "the watcher counts a run once it ends; check with munsu ls " + t.ID + ", then try again"}
	case lim.MaxCostUSD > 0 && u.CostIncomplete > 0:
		why = fmt.Sprintf("task %s has max_cost_usd $%.4f, and %s did not report its whole cost, so its spend is unknown", t.ID, lim.MaxCostUSD, Count(u.CostIncomplete, "headless run"))
	case lim.MaxTokens > 0 && u.TokensIncomplete > 0:
		why = fmt.Sprintf("task %s has max_tokens %d, and %s did not report all its tokens, so its spend is unknown", t.ID, lim.MaxTokens, Count(u.TokensIncomplete, "headless run"))
	default:
		return nil
	}
	return &refusal.Refusal{Why: why + ", so " + what, Step: fmt.Sprintf("integrate or stop it with munsu stop %s; raise the limit with %s", t.ID, t.layoutEdit())}
}

// convene opens a council's one round on the base sha, once.
func (t *Task) convene(ctx context.Context, e Env) error {
	if rs, err := t.dir.Rounds(); err != nil || !t.Layout.Council || len(rs) > 0 {
		return err
	}
	_, _, err := t.OpenRound(ctx, e, t.BaseSha)
	return err
}

// OpenRound starts round n+1 on sha: it appends the round line, records the
// new readers, kills the previous readers and releases their trees, and spawns each reader in a
// fresh tree; a previous reader that fails to go is joined into the error, after the rest went,
// and no new reader spawns. A latest round still open ends first with its verdict-less
// readers absent; its outcome line and the new round's open line are one write, then each of
// those readers gets an ABSENT verdict, and no notice goes out for it. That round is returned as
// superseded. A task at its budget opens none (overBudget). The caller holds the task flock.
func (t *Task) OpenRound(ctx context.Context, e Env, sha string) (n int, superseded taskdir.Round, err error) {
	if err := t.overBudget("no new review round opens"); err != nil {
		return 0, taskdir.Round{}, err
	}
	host, err := e.Host(t.Host)
	if err != nil {
		return 0, taskdir.Round{}, err
	}
	rs, err := t.dir.Rounds()
	if err != nil {
		return 0, taskdir.Round{}, err
	}
	n = len(rs) + 1
	var absent []string
	lines := []taskdir.Round{{N: n, Sha: sha, Outcome: taskdir.RoundOpen}}
	if len(rs) > 0 && rs[n-2].Outcome == taskdir.RoundOpen {
		superseded = rs[n-2]
		readers := t.Readers(superseded.N)
		pass, fail, _, marks, err := t.Votes(readers)
		if err != nil {
			return 0, taskdir.Round{}, err
		}
		for i, r := range readers {
			if marks[i].Verdict == "" {
				absent = append(absent, r)
			}
		}
		superseded.Outcome = Tally(len(readers), pass, fail, true)
		lines = append([]taskdir.Round{superseded}, lines...)
	}
	if err := t.dir.AppendRounds(lines...); err != nil {
		return 0, taskdir.Round{}, err
	}
	if superseded.N != 0 {
		e.event(t.dir, taskdir.Event{Kind: taskdir.EventRoundClosed, Round: superseded.N, Detail: string(superseded.Outcome) + " superseded"})
	}
	e.event(t.dir, taskdir.Event{Kind: taskdir.EventRoundOpened, Round: n, Detail: sha})
	release, err := t.markSpawning(t.Readers(n)...)
	if err != nil {
		return n, superseded, err
	}
	defer release()
	if err := t.record(t.Readers(n)...); err != nil {
		return n, superseded, err
	}
	for _, name := range absent {
		if _, err := t.seat(name); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := t.SeatDir(name).WriteMark(taskdir.SupersededBy(n)); err != nil {
			return n, superseded, err
		}
	}
	var errs []error
	for _, name := range t.Readers(n - 1) {
		s, err := t.seat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil {
			err = t.Kill(e, host, name)
		}
		if err == nil && s.Tree.Path != "" {
			var tree worktree.Tree
			if tree, err = t.owned(ctx, e, name, s); err == nil {
				err = t.release(ctx, e, name, s, tree, t.deliver(e))
			}
		}
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return n, superseded, err
	}
	for _, name := range t.Readers(n) {
		errs = append(errs, spawnErr(name, t.spawn(ctx, e, host, name, false)))
	}
	return n, superseded, errors.Join(errs...)
}
