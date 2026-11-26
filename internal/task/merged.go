package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// merged refuses while a writer's work is not in the base branch, or not proven to be, and names
// every such branch and tree. Its --discard step reruns o.
// Its merge step names only a sha a round passed that holds every tip of a branch, since a
// round covers nothing else; a branch no such sha holds gets the --discard step alone. A --seat
// stop keeps the hand-in seat's branch, so a tip with no commit off that branch and the base
// holds no work of its own.
func (p *stopping) merged(ctx context.Context, e Env) error {
	t, o, again := p.t, p.o, p.again
	proj := e.Config.Projects[t.Project]
	g := e.Git(proj.Path, proj.CacheEnv)
	var open, moved, keeps []string
	var bad []error
	tipsOf, heads := map[string][]string{}, map[string]string{}
	// own is a branch's own tip, which commits names in place of tipsOf's when a tree's HEAD, held
	// by no branch, is among the tips.
	own := map[string]string{}
	var hb string
	var hbErr error
	check := func(branch string, tips []string) bool {
		var err error
		for _, c := range tips {
			if err == nil {
				_, err = g.Run(ctx, "merge-base", "--is-ancestor", c, "refs/heads/"+t.BaseBranch)
			}
		}
		if err == nil {
			return false
		}
		if hs := t.HandinSeat(); o.Seat != "" && hs != "" {
			if hb == "" && hbErr == nil {
				hb, hbErr = t.Tip(ctx, e, hs)
			}
			if hbErr == nil {
				own, oerr := g.Count(ctx, slices.Concat(tips, []string{"^" + hb, "^refs/heads/" + t.BaseBranch})...)
				if oerr == nil && own == "0" {
					return false
				}
			}
		}
		open = append(open, branch)
		tipsOf[branch] = tips
		return true
	}
	for _, name := range slices.Sorted(maps.Keys(p.ss)) {
		s := p.ss[name]
		if s.Branch == "" || s.Caps().InPrimary {
			continue
		}
		tree, err := p.owned(ctx, e, name)
		if err != nil {
			bad = append(bad, stepped{fmt.Errorf("%w, then run %s again", err, again)})
			continue
		}
		// The tree's HEAD and the branch teardown deletes can differ, as in a detached tree, or
		// in one on a branch the seat made, whose work is that branch's.
		var tips []string
		if _, lerr := os.Lstat(tree.Path); tree.Path != "" && lerr == nil {
			head, err := e.Git(tree.Path, proj.CacheEnv).Run(ctx, "rev-parse", "--verify", "HEAD")
			if err != nil {
				// clean read this tree, so git runs there and its release works too.
				bad = append(bad, t.unread(fmt.Sprintf("%s/%s's tree %s", t.ID, name, tree.Path), "commits are not proven merged", err, o, again, true))
				continue
			}
			if b := t.seatBranch(ctx, e, tree.Path, s); b == "" {
				tips = append(tips, head)
				// A clone's other branches die with it, so only its seat branch and remotes count.
				if cs, _ := p.strayList(ctx, e, name, e.Git(tree.Path, proj.CacheEnv), false); cs != "" {
					moved = append(moved, fmt.Sprintf("%s/%s's HEAD holds commits %s%s", t.ID, name, map[bool]string{true: "only this clone holds", false: "no branch holds"}[p.fetches(e, name)], cs))
				}
			} else if check(b, []string{head}) {
				at := fmt.Sprintf("%s/%s's tree is on %s, a branch munsu did not make, in place of %s", t.ID, name, b, s.Branch)
				// A git-worktree tree shares its branches with the primary, which the stop keeps; a
				// clone's branch the stop fetches there first, and counts against the clone's remotes.
				_, ferr := g.Run(ctx, "for-each-ref", "--format=%(objectname)", "refs/heads/"+b)
				cg, base := g, "refs/heads/"+t.BaseBranch
				if p.fetches(e, name) {
					cg, base = e.Git(tree.Path, proj.CacheEnv), "refs/remotes/origin/"+t.BaseBranch
				}
				if ferr != nil {
					bad = append(bad, stepped{&refusal.Refusal{Why: fmt.Sprintf("git cannot read branch %s in the primary %s (%v)", b, proj.Path, ferr), Step: fmt.Sprintf("fix git there, then run %s again", again)}})
				} else {
					n, cerr := cg.Count(ctx, head, "^"+base)
					moved = append(moved, fmt.Sprintf("%s, and %s has %s past %s, up to %s", at, b, commits(n, cerr), t.BaseBranch, head))
					keeps, heads[b] = append(keeps, b), head
				}
			}
		}
		if b, berr := g.Run(ctx, "rev-parse", "--verify", "refs/heads/"+s.Branch); berr == nil {
			tips, own[s.Branch] = append(tips, b), b
		}
		// A clone's seat branch is in the primary only once a stop fetches it, and the teardown
		// then deletes it there: its tip in the clone is the work.
		if _, lerr := os.Lstat(tree.Path); p.fetches(e, name) && tree.Path != "" && lerr == nil {
			if b, berr := e.Git(tree.Path, proj.CacheEnv).Run(ctx, "rev-parse", "--verify", "refs/heads/"+s.Branch); berr == nil {
				tips, own[s.Branch] = append(tips, b), b
			}
		}
		if len(tips) > 0 {
			check(s.Branch, tips)
		}
	}
	if len(open) == 0 {
		return errors.Join(bad...)
	}
	o.Discard = true
	rs, err := t.dir.Rounds()
	if err != nil {
		return errors.Join(append(bad, stepped{fmt.Errorf("munsu cannot read the rounds of %s, so it cannot tell which of %s a round passed: %w; fix that, then run %s again", t.ID, strings.Join(open, ", "), err, again)})...)
	}
	var passed []taskdir.Round
	shas := []string{}
	for _, r := range rs {
		if r.Outcome == taskdir.RoundPass {
			passed, shas = append(passed, r), append(shas, r.Sha)
		}
	}
	base, err := g.Run(ctx, "rev-parse", "--verify", "refs/heads/"+t.BaseBranch)
	if err != nil {
		return errors.Join(append(bad, stepped{&refusal.Refusal{Why: fmt.Sprintf("git cannot read %s in the primary %s (%v), so %s %s not proven merged", t.BaseBranch, proj.Path, err, strings.Join(open, ", "), Plural(len(open), "is", "are")), Step: fmt.Sprintf("fix git there, then run %s again", again)}})...)
	}
	// up is the base branch's upstream as last fetched; stop never fetches.
	up, _ := g.Run(ctx, "rev-parse", "--verify", "-q", t.BaseBranch+"@{upstream}")
	for _, b := range open {
		if !slices.Contains(keeps, b) {
			shas = append(shas, tipsOf[b]...)
		}
	}
	anc := readAncestry(ctx, g, append(shas, base))
	pull := func(sha string) string {
		if up == "" {
			return ""
		}
		if _, err := g.Run(ctx, "merge-base", "--is-ancestor", sha, up); err != nil {
			return ""
		}
		return fmt.Sprintf(", or pull %s there, whose upstream already holds it", t.BaseBranch)
	}
	// held are the rounds whose sha holds every tip of a branch, and past those whose sha a branch
	// holds with commits beyond it: each with its branches, newest round first per branch.
	var held, past []taskdir.Round
	heldBy, pastBy := map[int][]string{}, map[int][]string{}
	var unpassed []string
	for _, b := range open {
		if slices.Contains(keeps, b) {
			continue
		}
		var in, under *taskdir.Round
		for _, c := range slices.Backward(passed) {
			if !slices.ContainsFunc(tipsOf[b], func(tip string) bool { return !anc.ancestor(tip, c.Sha) }) {
				in = &c
				break
			}
			if under == nil && slices.ContainsFunc(tipsOf[b], func(tip string) bool { return anc.ancestor(c.Sha, tip) }) {
				under = &c
			}
		}
		switch {
		case in != nil:
			if heldBy[in.N] == nil {
				held = append(held, *in)
			}
			heldBy[in.N] = append(heldBy[in.N], b)
		case under != nil:
			if pastBy[under.N] == nil {
				past = append(past, *under)
			}
			pastBy[under.N] = append(pastBy[under.N], b)
		default:
			unpassed = append(unpassed, b)
		}
	}
	round := ""
	if t.HandinSeat() != "" {
		round = ", or have a round pass them first"
	}
	// commits names the commits of b that the base and not do not hold, as commitList does. It is
	// "" when git cannot list them.
	commits := func(b string, not ...string) string {
		tips := tipsOf[b]
		if o, ok := own[b]; ok {
			tips = []string{o}
		}
		args := slices.Concat(tips, []string{"^refs/heads/" + t.BaseBranch})
		for _, n := range not {
			args = append(args, "^"+n)
		}
		cs, _ := commitList(ctx, g, args)
		return cs
	}
	merges := 0
	var steps []string
	for _, r := range held {
		bs := heldBy[r.N]
		merges++
		steps = append(steps, fmt.Sprintf("round %d passed %s, which holds %s: merge that sha in the primary %s%s, or, if it was squash-merged (a squash reads as unmerged), drop %s with %s",
			r.N, r.Sha, and(bs), proj.Path, pull(r.Sha), Plural(len(bs), "the branch", "the branches"), o.cmd(t.ID)))
	}
	for _, r := range past {
		bs := pastBy[r.N]
		has := Plural(len(bs), "has", "have")
		var named []string
		for _, b := range bs {
			named = append(named, b+commits(b, r.Sha))
		}
		if anc.ancestor(r.Sha, base) {
			steps = append(steps, fmt.Sprintf("round %d passed %s, which %s already holds, and %s %s commits past it that no round passed: drop them with %s%s",
				r.N, r.Sha, t.BaseBranch, and(named), has, o.cmd(t.ID), round))
			continue
		}
		merges++
		steps = append(steps, fmt.Sprintf("round %d passed %s, and %s %s commits past it that no round passed: merge that sha in the primary %s%s, then drop the rest with %s%s",
			r.N, r.Sha, and(named), has, proj.Path, pull(r.Sha), o.cmd(t.ID), round))
	}
	var named []string
	for _, b := range unpassed {
		named = append(named, b+commits(b))
		// A hand-in branch rewritten after its pass holds no passed sha, though the base may.
		if hs := t.HandinSeat(); hs == "" || b != t.Branch(hs) {
			continue
		}
		for _, r := range slices.Backward(passed) {
			if anc.ancestor(r.Sha, base) {
				steps = append(steps, fmt.Sprintf("round %d passed %s, which %s already holds, and %s no longer holds it", r.N, r.Sha, t.BaseBranch, b))
				break
			}
		}
	}
	if len(unpassed) > 0 {
		it, after := Plural(len(unpassed), "it", "them"), ""
		if merges > 0 {
			after = "after the " + Plural(merges, "merge", "merges") + ", "
		}
		step := fmt.Sprintf("no round passed %s: %sdrop %s with %s", and(named), after, it, o.cmd(t.ID))
		if round != "" {
			step += ", or have a round pass " + it + " first"
		}
		steps = append(steps, step)
	}
	if len(keeps) > 0 {
		unreviewed := slices.DeleteFunc(slices.Clone(keeps), func(b string) bool {
			return slices.ContainsFunc(passed, func(r taskdir.Round) bool { return r.Sha == heads[b] })
		})
		step := fmt.Sprintf("%s stops the task and keeps %s", o.cmd(t.ID), and(keeps))
		switch {
		case len(unreviewed) == len(keeps):
			step += ", unreviewed, for your own git"
		case len(unreviewed) > 0:
			step += fmt.Sprintf(" for your own git, %s unreviewed", and(unreviewed))
		default:
			step += " for your own git"
		}
		if round != "" && len(unreviewed) > 0 {
			step += ", or have a round pass " + Plural(len(unreviewed), "it", "them") + " first"
		}
		steps = append(steps, step)
	}
	rule := fmt.Sprintf("%s not merged into %s", strings.Join(open, ", "), t.BaseBranch)
	// A --seat stop checks the hand-in seat's branch too, so its refusal states that rule. Only a
	// git-worktree seat's branch is in the primary, whence the hand-in seat can merge it, so only
	// its refusal leads with that merge; a clone's lives in its clone alone.
	if hs := t.HandinSeat(); o.Seat != "" && hs != "" && hbErr == nil {
		if hsb := t.Branch(hs); hsb != t.BaseBranch {
			rule = fmt.Sprintf("%s %s commits that neither %s, the hand-in seat's branch, nor %s holds", strings.Join(open, ", "), Plural(len(open), "has", "have"), hsb, t.BaseBranch)
		}
		if role, _, _ := t.role(o.Seat); worktree.CapsOf(cmp.Or(p.ss[o.Seat].Provider, t.defaultProvider(e, role))).Branches {
			var merges []string
			for _, b := range open {
				_, lead := t.HandinMerge(b)
				merges = append(merges, lead)
			}
			steps = append([]string{strings.Join(merges, "; ") + ", then run " + again + " again"}, steps...)
		}
	}
	why := strings.Join(append([]string{rule}, moved...), "; ")
	return errors.Join(append([]error{&refusal.Refusal{Why: why, Step: strings.Join(steps, "; ")}}, bad...)...)
}

// ancestry is the commit graph above the best common ancestor, base, of a set of commits,
// read in a fixed number of git calls whatever the set's size, so ancestor answers any pair of
// them. Every commit of the set is base or above it: one below would be an ancestor of all
// of them, so base itself.
type ancestry struct {
	base    string
	have    map[string]bool
	parents map[string][]string
}

// readAncestry reads the ancestry of shas in the primary g; a sha that is not a commit there
// is in no relation, and a git error leaves every sha in none.
func readAncestry(ctx context.Context, g worktree.Git, shas []string) ancestry {
	a := ancestry{have: map[string]bool{}, parents: map[string][]string{}}
	out, err := g.Run(ctx, slices.Concat([]string{"rev-list", "--no-walk", "--ignore-missing"}, slices.DeleteFunc(slices.Clone(shas), func(s string) bool { return s == "" }))...)
	have := strings.Fields(out)
	if err != nil || len(have) == 0 {
		return a
	}
	// With no common ancestor, base stays "" and the walk reads the whole history.
	a.base, _ = g.Run(ctx, slices.Concat([]string{"merge-base", "--octopus"}, have)...)
	args := slices.Concat([]string{"rev-list", "--parents"}, have)
	if a.base != "" {
		args = append(args, "^"+a.base)
	}
	if out, err = g.Run(ctx, args...); err != nil {
		return a
	}
	for _, s := range have {
		a.have[s] = true
	}
	for l := range strings.Lines(out) {
		if f := strings.Fields(l); len(f) > 0 {
			a.parents[f[0]] = f[1:]
		}
	}
	return a
}

// ancestor reports whether commit x is y or an ancestor of y, as git merge-base --is-ancestor
// does.
func (a ancestry) ancestor(x, y string) bool {
	if !a.have[x] || !a.have[y] {
		return false
	}
	if x == a.base {
		return true
	}
	seen, next := map[string]bool{}, []string{y}
	for len(next) > 0 {
		c := next[len(next)-1]
		next = next[:len(next)-1]
		if c == x {
			return true
		}
		if !seen[c] {
			seen[c] = true
			next = append(next, a.parents[c]...)
		}
	}
	return false
}
