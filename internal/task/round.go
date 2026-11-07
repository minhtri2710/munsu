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

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// Outcome is how a review round ended: PASS, FAIL or STALLED, or RoundOpen while it has no
// outcome. Each is its word in the round file.
type Outcome string

const (
	RoundOpen    Outcome = "open"
	RoundPass    Outcome = "PASS"
	RoundFail    Outcome = "FAIL"
	RoundStalled Outcome = "STALLED"
)

// Verdict is the first word of a reader's verdict file: PASS, FAIL or BLOCKED from munsu done,
// or ABSENT for a reader munsu counted absent.
type Verdict string

const (
	VerdictPass    Verdict = "PASS"
	VerdictFail    Verdict = "FAIL"
	VerdictBlocked Verdict = "BLOCKED"
	VerdictAbsent  Verdict = "ABSENT"
)

// Verdicts are the verdicts a reader ends with.
var Verdicts = []Verdict{VerdictPass, VerdictFail, VerdictBlocked}

// Tally is the majority rule over n readers: PASS when P > N/2, FAIL when
// F >= N - floor(N/2), STALLED when neither holds and every reader is in.
func Tally(n, pass, fail int, allIn bool) Outcome {
	switch {
	case 2*pass > n:
		return RoundPass
	case fail >= n-n/2:
		return RoundFail
	case allIn:
		return RoundStalled
	}
	return RoundOpen
}

// Votes reads the verdict of each of readers: the PASS and FAIL counts, how many are in, and
// each reader's verdict fields, nil for a reader with none.
func (t *Task) Votes(readers []string) (pass, fail, in int, verdicts [][]string) {
	verdicts = make([][]string, len(readers))
	for i, r := range readers {
		v, _ := store.ReadNoFollow(t.SeatDir(r).Verdict(), 1<<10)
		f := strings.Fields(string(v))
		if len(f) == 0 {
			continue
		}
		verdicts[i] = f
		in++
		switch Verdict(f[0]) {
		case VerdictPass:
			pass++
		case VerdictFail:
			fail++
		}
	}
	return pass, fail, in, verdicts
}

// absentBy is the verdict OpenRound gives each reader with none of the round that round n
// supersedes.
func absentBy(n int) string { return fmt.Sprintf("%s superseded by round %d", VerdictAbsent, n) }

// Superseded reports whether verdict fields f are the one OpenRound gave a reader of round n.
func Superseded(f []string, n int) bool { return strings.Join(f, " ") == absentBy(n+1) }

// Review is munsu review: a new round on the tip of the hand-in branch in the primary, fetched
// there first from a clone tree, refused while that tip is the base sha. A
// managed review, by the seat by of a manage request (lockFor), never re-rolls a FAIL. A
// round still open ends first, and is returned as the superseded round (OpenRound).
func Review(ctx context.Context, e Env, id, by string) (n int, superseded Round, err error) {
	if err := checkID(id); err != nil {
		return 0, Round{}, err
	}
	lk, err := lockFor(e, id, by, "")
	if err != nil {
		return 0, Round{}, stopped(e, id, err)
	}
	defer lk.Unlock()
	t, err := loadLocked(e, id)
	if err != nil {
		return 0, Round{}, err
	}
	s := t.HandinSeat()
	if s == "" {
		return 0, Round{}, fmt.Errorf("task %s has no hand-in seat to review; %s", id, t.endStep(e.dead(t)))
	}
	sha, err := t.Tip(ctx, e, s)
	if err != nil {
		return 0, Round{}, err
	}
	if sha == t.BaseSha {
		return 0, Round{}, fmt.Errorf("the head of %s is still the task's base sha %s, so there is nothing to review; have it commit its work (munsu send %[1]s TEXT), then run munsu review %[3]s again", t.tag(s), sha, id)
	}
	rs, err := t.Rounds()
	if err != nil {
		return 0, Round{}, err
	}
	if n := len(rs); by != "" && n > 0 && rs[n-1].Outcome != RoundStalled && rs[n-1].Sha == sha {
		return 0, Round{}, fmt.Errorf("the head of task %s is still %s (%s); a managed review runs only after STALLED or a new hand-in commit", id, sha, rs[n-1].Outcome)
	}
	return t.OpenRound(ctx, e, sha)
}

// dead maps each reader of t's open round that reads dead, and has no verdict, to its step. A
// seat reads no pane host, so from one it is empty.
func (e Env) dead(t *Task) map[string]string {
	r, open := t.CurrentRound()
	host, err := e.Host(t.Host)
	if !open || err != nil || e.Seat != "" {
		return nil
	}
	dead := map[string]string{}
	for _, s := range t.Readers(r.N) {
		if id, err := t.ident(s); err == nil && !t.voted(s) && host.Alive(t.tag(s), id) == proc.Dead {
			dead[s], _ = e.DeadStep(t, s)
		}
	}
	return dead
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

// convene opens a council's one round on the base sha, once.
func (t *Task) convene(ctx context.Context, e Env) error {
	if rs, err := t.Rounds(); err != nil || !t.Layout.Council || len(rs) > 0 {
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
// superseded. The caller holds the task flock.
func (t *Task) OpenRound(ctx context.Context, e Env, sha string) (n int, superseded Round, err error) {
	host, err := e.Host(t.Host)
	if err != nil {
		return 0, Round{}, err
	}
	rs, err := t.Rounds()
	if err != nil {
		return 0, Round{}, err
	}
	n = len(rs) + 1
	path := filepath.Join(t.dir, "round")
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, Round{}, err
	}
	var absent []string
	if len(rs) > 0 && rs[n-2].Outcome == RoundOpen {
		superseded = rs[n-2]
		readers := t.Readers(superseded.N)
		pass, fail, _, verdicts := t.Votes(readers)
		for i, r := range readers {
			if verdicts[i] == nil {
				absent = append(absent, r)
			}
		}
		superseded.Outcome = Tally(len(readers), pass, fail, true)
		data = fmt.Appendf(data, "%d %s %s\n", superseded.N, superseded.Sha, superseded.Outcome)
	}
	if err := store.WriteFile(path, fmt.Appendf(data, "%d %s %s\n", n, sha, RoundOpen), 0o600); err != nil {
		return 0, Round{}, err
	}
	if err := t.record(t.Readers(n)...); err != nil {
		return n, superseded, err
	}
	for _, name := range absent {
		if _, err := t.seat(name); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := store.WriteFile(t.SeatDir(name).Verdict(), []byte(absentBy(n)+"\n"), 0o600); err != nil {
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
			if tree, err = t.owned(e, name, s); err == nil {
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
