package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// Deleted is a branch a stop deleted in the primary Repo, the commit Sha it pointed at, and the
// command that Restores it; a Kept branch has none.
type Deleted struct {
	Branch  string `json:"branch"`
	Sha     string `json:"sha"`
	Repo    string `json:"repo"`
	Restore string `json:"restore,omitempty"`
}

func deleted(branch, sha, repo string) Deleted {
	return Deleted{branch, sha, repo, fmt.Sprintf("git -C %s branch %s %s", ShellArg(repo), ShellArg(branch), sha)}
}

func (d Deleted) String() string {
	return fmt.Sprintf("deleted branch %s at %s; restore it with %s", d.Branch, d.Sha, d.Restore)
}

// Kept is a branch a seat made in place of its munsu branch, which a stop never deletes. A clone's
// branch only the clone holds, which a stop fetches into the primary before it removes the clone,
// has From, the name it had there; it is Branch in the primary, unless the primary holds that
// name with other work.
type Kept struct {
	Deleted
	Seat string `json:"seat"`
	From string `json:"from,omitempty"`
}

func (k Kept) text(is, how string) string {
	if k.From == "" {
		return fmt.Sprintf("%s branch %s at %s in %s: %s's tree %s on it, and a stop deletes only the branches munsu made", is, k.Branch, k.Sha, k.Repo, k.Seat, how)
	}
	return fmt.Sprintf("%s branch %s at %s in %s: %s's clone %s it as %s, and a stop fetches it there before it removes the clone", is, k.Branch, k.Sha, k.Repo, k.Seat, how, k.From)
}

func (k Kept) String() string {
	return k.text("kept", map[bool]string{true: "held", false: "was"}[k.From != ""])
}

func (k Kept) Would() string {
	return k.text("would keep", map[bool]string{true: "holds", false: "is"}[k.From != ""])
}

// Detached is the commits on the HEAD of seat Seat's tree Tree that no branch holds, which a --discard
// stop deletes with the tree: Sha is that HEAD, Commits names the newest of them, and Restore
// makes a branch of it in the primary Repo.
type Detached struct {
	Seat    string `json:"seat"`
	Tree    string `json:"tree"`
	Sha     string `json:"sha"`
	Repo    string `json:"repo"`
	Commits string `json:"commits"`
	Restore string `json:"restore"`
}

func (d Detached) text(verb string) string {
	return fmt.Sprintf("%s commits no branch holds%s, on the HEAD of %s's tree %s; restore them with %s", verb, d.Commits, d.Seat, d.Tree, d.Restore)
}

func (d Detached) String() string { return d.text("dropped") }

func (d Detached) Would() string { return d.text("would drop") }

// fileCap is the files a Dropped or a done warning names.
const fileCap = 10

// Dropped is the files of seat Seat's tree Tree that a --discard stop deletes with it, uncommitted,
// untracked or ignored: Count of them, and the first fileCap as Files, with their true paths.
type Dropped struct {
	Seat  string   `json:"seat"`
	Tree  string   `json:"tree"`
	Count int      `json:"count"`
	Files []string `json:"files"`
}

func (d Dropped) text(verb string) string {
	return fmt.Sprintf("%s %s (uncommitted, untracked or ignored) with %s's tree %s, which no branch holds: %s", verb, Count(d.Count, "file"), d.Seat, d.Tree, fileList(d.Files, d.Count))
}

func (d Dropped) String() string { return d.text("dropped") }

func (d Dropped) Would() string { return d.text("would drop") }

// fileList names files, which are the first of n, each on one line: a path may hold a newline or an
// escape.
func fileList(files []string, n int) string {
	s := strings.Join(slices.Collect(func(yield func(string) bool) {
		for _, f := range files {
			if !yield(esc.OneLine(f)) {
				return
			}
		}
	}), ", ")
	if n > len(files) {
		s += fmt.Sprintf(" (and %d more)", n-len(files))
	}
	return s
}

// unsaved refuses while a writer's work is not saved where the stop keeps it: clean's refusal,
// then merged's unless clean's needs its step first.
func (p *stopping) unsaved(ctx context.Context, e Env) error {
	var bad []error
	err := p.clean(ctx, e)
	if err != nil {
		bad = joined(err)
	}
	if p.o.Keep {
		return errors.Join(append(bad, p.adrift(ctx, e)...)...)
	}
	if err == nil || !errors.As(err, new(stepped)) {
		if err := p.merged(ctx, e); err != nil {
			bad = append(bad, joined(err)...)
		}
	}
	return errors.Join(bad...)
}

// adrift refuses each writer's tree whose HEAD holds commits no branch does, which go with it.
func (p *stopping) adrift(ctx context.Context, e Env) (bad []error) {
	for _, name := range slices.Sorted(maps.Keys(p.ss)) {
		tree, err := p.owned(ctx, e, name)
		if _, r, _ := p.t.role(name); r.Access != layout.AccessWrite || p.ss[name].Caps().InPrimary || err == nil && tree.Path == "" {
			continue
		}
		cs := ""
		if err == nil {
			cs, err = p.strayList(ctx, e, name, e.Git(tree.Path, e.Config.Projects[p.t.Project].CacheEnv), true)
		}
		if err != nil || cs != "" {
			bad = append(bad, &refusal.Refusal{Why: fmt.Sprintf("%s's HEAD holds commits no branch holds%s", p.t.tag(name), cmp.Or(cs, fmt.Sprintf(", or git cannot tell (%v)", err))), Step: "make a branch of them in " + tree.Path})
		}
	}
	return bad
}

// clean refuses while a writer's tree, which teardown deletes, holds uncommitted changes,
// untracked files included; a tree it cannot prove or a git error refuses too, and it names
// every such tree. A direct writer's tree is the primary,
// which the stop keeps, and a reader's is a fresh checkout every spawn, so neither counts.
func (p *stopping) clean(ctx context.Context, e Env) error {
	t, o, again := p.t, p.o, p.again
	proj := e.Config.Projects[t.Project]
	var dirty []string
	var bad []error
	for _, name := range slices.Sorted(maps.Keys(p.ss)) {
		s := p.ss[name]
		role, r, _ := t.role(name)
		if r.Access != layout.AccessWrite || s.Caps().InPrimary {
			continue
		}
		tree, err := p.owned(ctx, e, name)
		if err != nil {
			bad = append(bad, stepped{fmt.Errorf("%w, then run %s again", err, again)})
			continue
		}
		if _, err := os.Lstat(tree.Path); tree.Path == "" || err != nil {
			continue
		}
		at := fmt.Sprintf("%s/%s's tree %s", t.ID, name, tree.Path)
		out, err := e.Git(tree.Path, proj.CacheEnv).Changes(ctx)
		if err != nil {
			// A clone's release removes its dir without git; a git-worktree's runs git there.
			clone := worktree.CapsOf(cmp.Or(s.Provider, t.defaultProvider(e, role))).Fetch
			bad = append(bad, t.unread(at, "changes are not proven committed", err, o, again, clone))
			continue
		}
		if out == "" {
			continue
		}
		// With no HEAD git can read, as on an unborn branch, status lists every file as added,
		// so the tree's changes are unread rather than uncommitted; git runs there, so release
		// does.
		if _, err := e.Git(tree.Path, proj.CacheEnv).Run(ctx, "rev-parse", "--verify", "HEAD"); err != nil {
			bad = append(bad, t.unread(at, "changes are not proven committed", err, o, again, true))
			continue
		}
		dirty = append(dirty, at)
	}
	if len(dirty) > 0 {
		o.Discard = true
		bad = append([]error{&refusal.Refusal{Why: "uncommitted changes in " + strings.Join(dirty, ", "), Step: "commit them there, or drop them with " + o.cmd(t.ID)}}, bad...)
	}
	return errors.Join(bad...)
}

// unread refuses when git cannot read a seat's tree. Its step names o with --discard only when
// drops holds, that is when the stop's release can still remove the tree.
func (t *Task) unread(at, what string, err error, o StopOpts, again string, drops bool) error {
	step := fmt.Sprintf("fix git in that tree, then run %s again", again)
	o.Discard = true
	switch {
	case !drops:
	case o.By == StopParent:
		step = fmt.Sprintf("drop its work with %s, or fix git in that tree; then run %s again", o.cmd(t.ID), again)
	default:
		step = fmt.Sprintf("drop its work with %s, or %s", o.cmd(t.ID), step)
	}
	return stepped{&refusal.Refusal{Why: fmt.Sprintf("git cannot read %s (%v), so its %s", at, err, what), Step: step}}
}

// leave ends a direct task's stop. The primary keeps every file and commit, and
// switches back to the project's home branch only while it is clean and still on the task's;
// a switch is recorded into r. Its git calls run to completion past ctx's end.
func (t *Task) leave(ctx context.Context, e Env, discard bool, r *StopResult) {
	ctx, proj := context.WithoutCancel(ctx), e.Config.Projects[t.Project]
	g, home := e.Git(proj.Path, proj.CacheEnv), cmp.Or(proj.Base, "main")
	dirty, serr := g.Changes(ctx)
	if dirty != "" {
		e.warn(fmt.Sprintf("uncommitted changes in %s stay for the Human", proj.Path))
	}
	if n, err := g.Count(ctx, t.BaseSha+"..refs/heads/"+t.BaseBranch); discard && err == nil && n != "0" {
		tip, _ := g.Run(ctx, "rev-parse", "--verify", "refs/heads/"+t.BaseBranch)
		e.warn(fmt.Sprintf("commits %s..%s stay on %s; undo by hand (git revert)", t.BaseSha, tip, t.BaseBranch))
	}
	head, _, _ := g.Branch(ctx)
	step := fmt.Sprintf("switch it with git -C %s switch %s", ShellArg(proj.Path), ShellArg(home))
	if dirty != "" {
		step = fmt.Sprintf("commit the changes, or stash them with git -C %s stash -u, then %s", ShellArg(proj.Path), step)
	}
	var why error
	switch {
	case t.BaseBranch == home || head == home:
		return
	case serr != nil:
		why = serr
	case head != t.BaseBranch:
		why = fmt.Errorf("it is on %q, not the task's branch %s", head, t.BaseBranch)
	case dirty != "":
		why = errors.New("it has uncommitted changes")
	default:
		if _, why = g.Run(ctx, "switch", "--no-overwrite-ignore", home); why == nil {
			r.Switched = fmt.Sprintf("switched the primary %s from %s to %s", proj.Path, t.BaseBranch, home)
			return
		}
	}
	e.warn(fmt.Sprintf("the primary stays off %s: %v; %s", home, why, step))
}

// noteDirect says that --discard drops nothing of the seats that write in the primary, which a
// stop keeps.
func (p *stopping) noteDirect(e Env) {
	var seats []string
	for _, name := range slices.Sorted(maps.Keys(p.ss)) {
		if _, r, _ := p.t.role(name); p.o.Discard && r.Access == layout.AccessWrite && p.ss[name].Caps().InPrimary {
			seats = append(seats, p.t.tag(name))
		}
	}
	if len(seats) > 0 {
		e.warn(fmt.Sprintf("--discard drops nothing of %s, whose work is in the primary %s, which a stop keeps", and(seats), e.Config.Projects[p.t.Project].Path))
	}
}

// dropOf is the files a --discard stop deletes with seat name's tree, which release removes whole,
// ignored files included: none for a reader, a direct writer, a seat with no tree, or a tree whose
// files git cannot list.
func (p *stopping) dropOf(ctx context.Context, e Env, name string) (Dropped, bool) {
	t, proj := p.t, e.Config.Projects[p.t.Project]
	if _, r, _ := t.role(name); !p.o.Discard || r.Access != layout.AccessWrite || p.ss[name].Caps().InPrimary {
		return Dropped{}, false
	}
	tree, err := p.owned(ctx, e, name)
	if err != nil || tree.Path == "" {
		return Dropped{}, false
	}
	if _, err := os.Lstat(tree.Path); err != nil {
		return Dropped{}, false
	}
	files, err := e.Git(tree.Path, proj.CacheEnv).Files(ctx, true)
	if err != nil || len(files) == 0 {
		return Dropped{}, false
	}
	return Dropped{t.tag(name), tree.Path, len(files), files[:min(len(files), fileCap)]}, true
}

// fetches reports whether seat name's tree is a clone, whose commits reach the primary only by a
// fetch.
func (p *stopping) fetches(e Env, name string) bool {
	role, _, _ := p.t.role(name)
	return worktree.CapsOf(cmp.Or(p.ss[name].Provider, p.t.defaultProvider(e, role))).Fetch
}

// strayList names the commits on the HEAD of seat name's tree g that no branch holds, which the
// primary shares with a git-worktree tree. A clone's other branches are fetched into the primary
// by a stop, so with rescued they hold commits too; a refusal, which comes before any fetch, counts
// only its seat branch and its remotes, the primary's.
func (p *stopping) strayList(ctx context.Context, e Env, name string, g worktree.Git, rescued bool) (string, error) {
	args := []string{"HEAD", "--not", "--branches", "--remotes", "--tags"}
	if p.fetches(e, name) && !rescued {
		args = []string{"HEAD", "--not", "--remotes"}
		if _, err := g.Run(ctx, "rev-parse", "--verify", "-q", "refs/heads/"+p.ss[name].Branch); err == nil {
			args = append(args, "refs/heads/"+p.ss[name].Branch)
		}
	}
	return commitList(ctx, g, args)
}

// strayOf is the commits on the HEAD of writer seat name's tree that no branch holds, which a
// --discard stop deletes with the tree: none for a reader, a direct writer, a seat with no tree or
// a HEAD git cannot read.
func (p *stopping) strayOf(ctx context.Context, e Env, name string) (Detached, bool) {
	t, proj := p.t, e.Config.Projects[p.t.Project]
	if _, r, _ := t.role(name); !p.o.Discard || r.Access != layout.AccessWrite || p.ss[name].Caps().InPrimary {
		return Detached{}, false
	}
	tree, err := p.owned(ctx, e, name)
	if err != nil || tree.Path == "" {
		return Detached{}, false
	}
	if _, err := os.Lstat(tree.Path); err != nil {
		return Detached{}, false
	}
	g := e.Git(tree.Path, proj.CacheEnv)
	cs, err := p.strayList(ctx, e, name, g, true)
	if err != nil || cs == "" {
		return Detached{}, false
	}
	head, err := g.Run(ctx, "rev-parse", "--verify", "HEAD")
	primary, perr := t.primary(e)
	if err != nil || perr != nil {
		return Detached{}, false
	}
	return Detached{t.tag(name), tree.Path, head, primary, strings.TrimPrefix(cs, " "), fmt.Sprintf("git -C %s branch %s %s", ShellArg(primary), ShellArg(seatBranch(t.ID, name)+"-detached"), head)}, true
}

// cloneBranches are the branches of seat name's clone, other than its munsu branch, whose commits
// neither that branch nor the clone's remotes, the primary's, hold: they die with the clone. Each
// is Kept in the primary under its own name, as a git-worktree seat's branch is, or, when the
// primary holds that name with other work, under munsu/<task>-<seat>-<name>-<sha7>, which no
// other work holds. The clone's tip is Sha; a branch git cannot read is left out.
func (p *stopping) cloneBranches(ctx context.Context, e Env, g worktree.Git, name string) []Kept {
	t, s := p.t, p.ss[name]
	tree, err := p.owned(ctx, e, name)
	if _, serr := os.Lstat(tree.Path); err != nil || tree.Path == "" || serr != nil || s.Branch == "" || !p.fetches(e, name) {
		return nil
	}
	cg := e.Git(tree.Path, e.Config.Projects[t.Project].CacheEnv)
	out, err := cg.Run(ctx, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/")
	if err != nil {
		return nil
	}
	not := []string{"--not", "--remotes"}
	if _, err := cg.Run(ctx, "rev-parse", "--verify", "-q", "refs/heads/"+s.Branch); err == nil {
		not = append(not, "refs/heads/"+s.Branch)
	}
	var ks []Kept
	for l := range strings.Lines(out) {
		ref, tip, _ := strings.Cut(strings.TrimSpace(l), " ")
		b, _ := strings.CutPrefix(ref, "refs/heads/")
		if n, err := cg.Count(ctx, slices.Concat([]string{tip}, not)...); b == s.Branch || err != nil || n == "0" {
			continue
		}
		to := b
		if have, err := g.Run(ctx, "rev-parse", "--verify", "-q", "refs/heads/"+b); err == nil && have != tip {
			to = fmt.Sprintf("munsu/%s-%s-%s-%.7s", t.ID, name, b, tip)
		}
		ks = append(ks, Kept{Deleted{Branch: to, Sha: tip, Repo: g.Dir}, t.tag(name), b})
	}
	slices.SortFunc(ks, func(x, y Kept) int { return strings.Compare(x.Branch, y.Branch) })
	return ks
}

// rescue fetches into the primary g what only seat name's clone holds, before its release removes
// it: the seat's branch, so the stop deletes it there and names a restore, its cloneBranches, which
// it returns as kept, and, with head, the tree's HEAD. A fetch that fails is returned in fails,
// naming the clone and the ref; head, or that branch, is then not kept.
func (p *stopping) rescue(ctx context.Context, e Env, g worktree.Git, name string, head bool) (bool, []Kept, []error) {
	t, s := p.t, p.ss[name]
	tree, err := p.owned(ctx, e, name)
	if _, serr := os.Lstat(tree.Path); err != nil || tree.Path == "" || serr != nil {
		return false, nil, nil
	}
	var fails []error
	fail := func(what string, err error) { fails = append(fails, t.fetchFail(name, what, tree.Path, g, err)) }
	ref := "refs/heads/" + s.Branch
	if _, err := e.Git(tree.Path, e.Config.Projects[t.Project].CacheEnv).Run(ctx, "rev-parse", "--verify", ref); s.Branch != "" && err == nil {
		if _, err := g.Run(ctx, "fetch", "--no-tags", "--", tree.Path, "+"+ref+":"+ref); err != nil {
			fail("branch "+s.Branch, err)
		}
	}
	var kept []Kept
	for _, k := range p.cloneBranches(ctx, e, g, name) {
		// No +: a branch of other work in the primary is never moved.
		if _, err := g.Run(ctx, "fetch", "--no-tags", "--", tree.Path, "refs/heads/"+k.From+":refs/heads/"+k.Branch); err != nil {
			fail("branch "+k.From, err)
			continue
		}
		kept = append(kept, k)
	}
	if !head {
		return false, kept, fails
	}
	if _, err := g.Run(ctx, "fetch", "--no-tags", "--no-write-fetch-head", "--", tree.Path, "HEAD"); err != nil {
		fail("HEAD", err)
		return false, kept, fails
	}
	return true, kept, fails
}

func (t *Task) fetchFail(name, what, clone string, g worktree.Git, err error) error {
	return fmt.Errorf("seat %s: git cannot fetch the %s of its clone %s into the primary %s (%v)", t.tag(name), what, clone, g.Dir, err)
}

// refClash is the ref in g that keeps the branch from being created: one named by a leading part
// of it, or one beneath it, as git cannot hold both munsu/t1-a and munsu/t1-a/x. A dry run and the
// stop's check before its kills use it, as git fetch --dry-run writes no ref and so finds none.
func refClash(ctx context.Context, g worktree.Git, branch string) string {
	parts := strings.Split(branch, "/")
	for i := 1; i < len(parts); i++ {
		if _, err := g.Run(ctx, "rev-parse", "--verify", "-q", "refs/heads/"+strings.Join(parts[:i], "/")); err == nil {
			return strings.Join(parts[:i], "/")
		}
	}
	out, _ := g.Run(ctx, "for-each-ref", "--count=1", "--format=%(refname:short)", "refs/heads/"+branch+"/")
	return out
}

// clashes are the fetches of rescue that name a ref in the primary g already holds a part of, as
// rescue would return them, but without any write, and the branches they would create.
func (p *stopping) clashes(ctx context.Context, e Env, g worktree.Git, name string) (fails []error, branches []string) {
	t, s := p.t, p.ss[name]
	tree, err := p.owned(ctx, e, name)
	if _, serr := os.Lstat(tree.Path); err != nil || tree.Path == "" || serr != nil || !p.fetches(e, name) {
		return nil, nil
	}
	check := func(what, branch string) {
		if c := refClash(ctx, g, branch); c != "" {
			fails = append(fails, t.fetchFail(name, what, tree.Path, g, fmt.Errorf("the primary holds %s, which clashes with %s", c, branch)))
			branches = append(branches, branch)
		}
	}
	if _, err := e.Git(tree.Path, e.Config.Projects[t.Project].CacheEnv).Run(ctx, "rev-parse", "--verify", "refs/heads/"+s.Branch); s.Branch != "" && err == nil {
		check("branch "+s.Branch, s.Branch)
	}
	for _, k := range p.cloneBranches(ctx, e, g, name) {
		check("branch "+k.From, k.Branch)
	}
	return fails, branches
}

// lostWithClone ends the warning of a fetch that fails in a --discard stop.
const lostWithClone = ", so its commits there are lost with the clone"

// rescueRefusal is the refusal of fails, the fetches that rescue or clashes found failing.
func (p *stopping) rescueRefusal(fails []error) *refusal.Refusal {
	return &refusal.Refusal{
		Why:  errors.Join(fails...).Error() + "; the clone is kept",
		Step: fmt.Sprintf("resolve the fetch, such as a ref in the primary whose name clashes with the branch, then run %s again, or run %s --discard to drop the clone", p.again, p.again),
	}
}

// doomedTip is doomed's tip, but for a clone's seat, whose branch only the clone holds until a
// stop fetches it, the clone's tip.
func (p *stopping) doomedTip(ctx context.Context, e Env, g worktree.Git, name string, fetched bool) (string, bool) {
	s := p.ss[name]
	if p.o.Keep {
		return "", false
	}
	if !fetched {
		if tree, err := p.owned(ctx, e, name); s.Branch != "" && err == nil && tree.Path != "" && p.fetches(e, name) {
			if tip, err := e.Git(tree.Path, e.Config.Projects[p.t.Project].CacheEnv).Run(ctx, "rev-parse", "--verify", "refs/heads/"+s.Branch); err == nil {
				return tip, true
			}
		}
	}
	return doomed(ctx, g, s)
}

// subjectCap is the bytes of a seat-written commit subject a stop message quotes.
const subjectCap = 200

// commitList names the commits that rev-list args selects in g: the newest few, their
// seat-written subjects quoted within subjectCap, and how many more, as " (...)". It is ""
// when args select none.
func commitList(ctx context.Context, g worktree.Git, args []string) (string, error) {
	n, err := g.Count(ctx, args...)
	if err != nil {
		return "", err
	}
	out, err := g.Run(ctx, slices.Concat([]string{"log", "-n3", "--format=%h %s"}, args, []string{"--"})...)
	if err != nil || out == "" {
		return "", err
	}
	var cs []string
	for _, l := range strings.Split(out, "\n") {
		h, subj, _ := strings.Cut(l, " ")
		cs = append(cs, fmt.Sprintf("%s %q", h, strings.ToValidUTF8(subj[:min(len(subj), subjectCap)], "")))
	}
	if m, _ := strconv.Atoi(n); m > len(cs) {
		cs = append(cs, fmt.Sprintf("%d more", m-len(cs)))
	}
	return " (" + and(cs) + ")", nil
}

// unpassed warns of the commits on a direct task's hand-in branch that no round passed: those
// past the last passed sha, which the warning names to integrate, or, with no round passed, those
// since the task started. A direct stop never refuses on them, and its seat may commit
// after a PASS, which the PASS cannot name. Its git calls run to completion past ctx's end.
func (p *stopping) unpassed(ctx context.Context, e Env) string {
	t := p.t
	s := p.ss[t.HandinSeat()]
	if s == nil || !s.Caps().InPrimary {
		return ""
	}
	proj, b := e.Config.Projects[t.Project], s.Branch
	var last *taskdir.Round
	passed, _, err := t.Passed()
	if err != nil {
		return fmt.Sprintf("munsu cannot read the rounds of %s (%v), so it cannot name the commits on %s that no round passed", t.ID, err, b)
	}
	if len(passed) > 0 {
		last = &passed[len(passed)-1]
	}
	args := []string{"refs/heads/" + b, "^" + t.BaseSha}
	if last != nil {
		args = append(args, "^"+last.Sha)
	}
	cs, err := commitList(context.WithoutCancel(ctx), e.Git(proj.Path, proj.CacheEnv), args)
	switch {
	case err != nil:
		return fmt.Sprintf("git cannot list the commits on %s that no round of %s passed (%v)", b, t.ID, err)
	case cs == "":
		return ""
	case last == nil:
		return fmt.Sprintf("no round of %s passed, so no round passed the commits on %s since it started%s", t.ID, b, cs)
	}
	return fmt.Sprintf("%s has commits past %s, the sha round %d of %s passed, that no round passed%s; integrate %s, not the branch, as in git push origin %s:refs/heads/%s",
		b, last.Sha, last.N, t.ID, cs, last.Sha, last.Sha, b)
}

func (p *stopping) madeBranches(ctx context.Context, e Env) (map[string]string, error) {
	t, ss := p.t, p.ss
	// made are the branches seats' trees are on that munsu did not make, read before release
	// removes the trees; each the primary still holds once every branch is deleted is kept.
	made := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(ss)) {
		tree, err := p.owned(ctx, e, name)
		if err != nil {
			return nil, stepped{fmt.Errorf("%w, then run %s again", err, p.again)}
		}
		if ss[name].Caps().InPrimary {
			continue
		}
		// A clone's branches are Kept by cloneBranches.
		if b := t.seatBranch(ctx, e, tree.Path, ss[name]); b != "" && !p.fetches(e, name) {
			made[name] = b
		}
	}
	return made, nil
}

func (p *stopping) keptBranches(ctx context.Context, made map[string]string, gone []Deleted, g worktree.Git, primary string) (kept []Kept) {
	for _, name := range slices.Sorted(maps.Keys(made)) {
		tip, err := g.Run(ctx, "rev-parse", "--verify", "refs/heads/"+made[name])
		if err == nil && !slices.ContainsFunc(gone, func(d Deleted) bool { return d.Branch == made[name] }) {
			kept = append(kept, Kept{Deleted{Branch: made[name], Sha: tip, Repo: primary}, p.t.tag(name), ""})
		}
	}
	return kept
}

func (p *stopping) checkClashes(ctx context.Context, e Env, g worktree.Git) (fails []error, branches []string) {
	for _, name := range slices.Sorted(maps.Keys(p.ss)) {
		fl, bs := p.clashes(ctx, e, g, name)
		fails, branches = append(fails, fl...), append(branches, bs...)
	}
	return fails, branches
}

func (p *stopping) losses(ctx context.Context, e Env, name string, rescued bool) (Dropped, bool, Detached, bool) {
	d, drops := p.dropOf(ctx, e, name)
	sd, strays := p.strayOf(ctx, e, name)
	return d, drops, sd, strays && (!p.fetches(e, name) || rescued)
}

func (p *stopping) predict(ctx context.Context, e Env, g worktree.Git, primary string, clashing []string) (gone []Deleted, fetched []Kept) {
	for _, name := range slices.Sorted(maps.Keys(p.ss)) {
		fetched = append(fetched, slices.DeleteFunc(p.cloneBranches(ctx, e, g, name), func(k Kept) bool { return slices.Contains(clashing, k.Branch) })...)
		// A dry run fetches nothing and cannot know whether rescue's HEAD fetch fails,
		// so it predicts success; known clashes are handled separately.
		d, drops, sd, strays := p.losses(ctx, e, name, true)
		if drops {
			p.dropped = append(p.dropped, d)
		}
		if strays {
			p.detached = append(p.detached, sd)
		}
		if tip, ok := p.doomedTip(ctx, e, g, name, false); ok && !slices.Contains(clashing, p.ss[name].Branch) {
			gone = append(gone, deleted(p.ss[name].Branch, tip, primary))
		}
	}
	return gone, fetched
}

// doomed returns the tip of seat s's branch in the primary g when teardown deletes that branch.
// A direct seat's branch is the task's base branch, which stays.
func doomed(ctx context.Context, g worktree.Git, s *taskdir.Seat) (string, bool) {
	if s.Branch == "" || s.Caps().InPrimary {
		return "", false
	}
	tip, err := g.Run(ctx, "rev-parse", "--verify", "refs/heads/"+s.Branch)
	return tip, err == nil
}

// seatBranch is the branch seat s's proven tree is on when it is neither the seat's munsu branch
// nor the task's base branch: one the seat made, as with git checkout -b. A detached HEAD, or a
// tree that is gone, has none.
func (t *Task) seatBranch(ctx context.Context, e Env, tree string, s *taskdir.Seat) string {
	if _, err := os.Lstat(tree); tree == "" || err != nil {
		return ""
	}
	ref, _, err := e.Git(tree, e.Config.Projects[t.Project].CacheEnv).HeadRef(ctx)
	b, ok := strings.CutPrefix(ref, "refs/heads/")
	if err != nil || !ok || b == s.Branch || b == t.BaseBranch {
		return ""
	}
	return b
}
