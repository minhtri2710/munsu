package formula

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

// checkout is all of the project's checkout that a refused merge may not change.
func (m *mergeRig) checkout() string {
	m.Helper()
	out := []string{git(m, m.repo, "rev-parse", "--symbolic-full-name", "HEAD"), git(m, m.repo, "for-each-ref"), git(m, m.repo, "ls-files", "--stage"), git(m, m.repo, "status", "--porcelain", "--ignored"), git(m, m.repo, "worktree", "list")}
	noErr(m, filepath.WalkDir(m.repo, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			if d != nil && d.Name() == ".git" {
				return filepath.SkipDir
			}
			return err
		}
		b, err := os.ReadFile(p)
		out = append(out, p+"="+string(b))
		return err
	}))
	_, err := os.Lstat(filepath.Join(m.repo, ".git", "MERGE_HEAD"))
	return strings.Join(append(out, "merging "+map[bool]string{true: "yes", false: "no"}[err == nil]), "\n")
}

// result is a rig whose run has one step's a.txt as its result, and what it is.
func resultRig(t *testing.T) (*mergeRig, string) {
	t.Helper()
	m := newMerge(t, nil, "  - {id: a, brief: a}\n")
	git(t, m.repo, "config", "user.name", "h")
	git(t, m.repo, "config", "user.email", "h@x")
	m.deliver("a", "a.txt", "a\n")
	return m, m.tip()
}

// TestMergeRun: the approved result goes into the base branch as git merge --no-ff would put it there.
// Whatever keeps it out is named, changes nothing of the checkout, and once it is gone the merge is made.
func TestMergeRun(t *testing.T) {
	t.Parallel()
	write := func(m *mergeRig, file, body string, perm os.FileMode) func() {
		p := filepath.Join(m.repo, file)
		noErr(m, os.MkdirAll(filepath.Dir(p), 0o700))
		noErr(m, os.WriteFile(p, []byte(body), perm))
		return func() { noErr(m, os.Remove(p)) }
	}
	run := func(m *mergeRig, args ...string) func() { return func() { git(m, m.repo, args...) } }
	commit := func(m *mergeRig, file, body string) {
		write(m, file, body, 0o600)
		git(m, m.repo, "add", file)
		git(m, m.repo, "commit", "-q", "-m", file)
	}
	for _, tc := range []struct {
		name, want string
		// block makes the merge impossible, and what it gives undoes no more than that.
		block func(m *mergeRig, sha string) (undo func())
		// stale is asked for the base he was shown before block.
		stale, unapproved bool
		// noted: a note of the merge command opens with the refusal's reason, which the card shows once.
		noted bool
	}{
		{name: "not approved", want: "is not approved", unapproved: true, block: func(m *mergeRig, sha string) func() { return func() { noErr(m, m.approve(m.e, sha)) } }},
		{name: "the run's branch moved", want: "update-ref", block: func(m *mergeRig, sha string) func() {
			run(m, "update-ref", "refs/heads/"+m.run().Branch, m.run().Base)()
			return run(m, "update-ref", "refs/heads/"+m.run().Branch, sha)
		}},
		{name: "the base moved", want: "moved since you were shown", stale: true, block: func(m *mergeRig, _ string) func() {
			commit(m, "more.txt", "more\n")
			return func() {}
		}},
		{name: "the base is gone", want: "is gone", noted: true, block: func(m *mergeRig, _ string) func() {
			run(m, "branch", "-q", "-m", "main", "old")()
			return run(m, "branch", "-q", "-m", "old", "main")
		}},
		{name: "no branch", want: "is on no branch", noted: true, block: func(m *mergeRig, _ string) func() {
			run(m, "switch", "-q", "--detach")()
			return run(m, "switch", "-q", "main")
		}},
		{name: "another branch", want: "is on side", noted: true, block: func(m *mergeRig, _ string) func() {
			run(m, "switch", "-q", "-c", "side")()
			return run(m, "switch", "-q", "main")
		}},
		{name: "a changed file", want: "1 uncommitted", noted: true, block: func(m *mergeRig, _ string) func() {
			write(m, "base.txt", "mine\n", 0o600)
			return run(m, "checkout", "-q", "base.txt")
		}},
		{name: "an untracked file", want: "1 uncommitted", noted: true, block: func(m *mergeRig, _ string) func() { return write(m, "mine.txt", "mine\n", 0o600) }},
		{name: "a bisect", want: "a bisect is in progress", block: func(m *mergeRig, _ string) func() {
			run(m, "bisect", "start")()
			return run(m, "bisect", "reset")
		}},
		{name: "a direct writer", want: "the writers of task live work in", block: func(m *mergeRig, _ string) func() {
			dir := m.e.Home.Tasks("live")
			noErr(m, os.MkdirAll(dir, 0o700))
			ly, err := os.ReadFile(m.e.Home.Layouts("one.yaml"))
			noErr(m, err)
			noErr(m, os.WriteFile(filepath.Join(dir, "layout.yaml"), []byte(strings.Replace(string(ly), "worktree: git-worktree", "worktree: direct", 1)), 0o600))
			noErr(m, store.WriteYAML(filepath.Join(dir, "task.yaml"), task.Task{ID: "live", UUID: task.NewUUID(), Project: "p"}))
			return func() { noErr(m, os.WriteFile(filepath.Join(dir, "layout.yaml"), ly, 0o600)) }
		}},
		{name: "a conflict", want: "conflicts with main in a.txt", block: func(m *mergeRig, _ string) func() {
			commit(m, "a.txt", "mine\n")
			return func() { commit(m, "a.txt", "a\n") }
		}},
		{name: "a hook", want: "no merge today", block: func(m *mergeRig, _ string) func() {
			undo := write(m, ".git/hooks/pre-merge-commit", "#!/bin/sh\necho no merge today; exit 1\n", 0o700)
			return func() { undo(); write(m, ".git/hooks/pre-merge-commit", "#!/bin/sh\n", 0o700) }
		}},
		{name: "a hook on refs", want: "a reference-transaction hook", block: func(m *mergeRig, _ string) func() {
			write(m, ".git/hooks/reference-transaction", "#!/bin/sh\n", 0o700)
			return func() { noErr(m, os.Chmod(filepath.Join(m.repo, ".git/hooks/reference-transaction"), 0o600)) }
		}},
		{name: "an ignored file in its way", want: "a.txt", block: func(m *mergeRig, _ string) func() {
			write(m, ".git/info/exclude", "*.txt\n", 0o600)
			return write(m, "a.txt", "mine\n", 0o600)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, sha := resultRig(t)
			if !tc.unapproved {
				noErr(t, m.approve(m.e, sha))
			}
			base := func() string {
				out, _ := task.RunBranch{Project: "p", Name: "main"}.Tip(t.Context(), m.e)
				return out
			}
			shown := base()
			undo := tc.block(m, sha)
			if !tc.stale && base() != "" {
				shown = base()
			}
			before := m.checkout()
			_, err := MergeRun(t.Context(), m.e, m.id, sha, shown)
			m.refused(err, tc.want)
			if tc.noted {
				var rf *refusal.Refusal
				c, cerr := m.run().MergeCommand(t.Context(), m.e)
				noErr(t, cerr)
				if !errors.As(err, &rf) || !slices.ContainsFunc(c.Notes, func(n string) bool { return strings.HasPrefix(n, rf.Why) }) {
					t.Fatalf("no note of %q opens with the reason of %v", c.Notes, err)
				}
			}
			if now := m.checkout(); now != before {
				t.Fatalf("refused, and the checkout changed from\n%s\nto\n%s", before, now)
			}
			undo()
			at := base()
			_, err = MergeRun(t.Context(), m.e, m.id, sha, at)
			noErr(t, err)
			if got := git(t, m.repo, "log", "-1", "--format=%P %s", "main"); got != at+" "+sha+" Merge commit '"+sha+"'" && got != at+" "+sha+" Merge commit '"+sha+"' into main" {
				t.Fatalf("merged as %s", got)
			}
			if st := git(t, m.repo, "status", "--porcelain"); st != "" || m.tip() != sha {
				t.Fatalf("status %q, the run's branch at %s", st, m.tip())
			}
		})
	}
}

// TestMergeRunOnce: pressed twice at once, over what a serve that died left, it is one merge, each hook
// runs once, and the agent hears of it once. A result merged by hand is left as it is.
func TestMergeRunOnce(t *testing.T) {
	t.Parallel()
	m, sha := resultRig(t)
	c, err := task.NewChat(m.e, "p", "fake")
	noErr(t, err)
	noErr(t, task.SaveChat(m.e.Home, c))
	noErr(t, locked(m.e, m.id, func(r *Run) error {
		noErr(t, r.read(m.e))
		r.Lead = "chat:" + c.ID
		return r.write(m.e)
	}))
	noErr(t, m.approve(m.e, sha))
	log := filepath.Join(filepath.Dir(m.repo), "hooks.log")
	// Set by a relative path, as husky does, and with one that fails once the merge is made.
	git(t, m.repo, "config", "core.hooksPath", ".husky")
	noErr(t, os.WriteFile(filepath.Join(m.repo, ".git/info/exclude"), []byte(".husky\n"), 0o600))
	noErr(t, os.MkdirAll(filepath.Join(m.repo, ".husky"), 0o700))
	for _, h := range []string{"pre-merge-commit", "prepare-commit-msg", "commit-msg", "post-merge"} {
		noErr(t, os.WriteFile(filepath.Join(m.repo, ".husky", h), []byte("#!/bin/sh\necho ${0##*/} >> '"+log+"'\ncase $0 in *post-merge) exit 1;; esac\n"), 0o700))
	}
	left := m.e.Home.Trees(".result", m.id)
	noErr(t, os.MkdirAll(filepath.Dir(left), 0o700))
	base := git(t, m.repo, "rev-parse", "main")
	git(t, m.repo, "-c", "core.hooksPath=/dev/null", "worktree", "add", "-q", "--detach", left, base)
	noErr(t, os.WriteFile(filepath.Join(left, "half"), nil, 0o600))
	in, _ := task.RunInbox(m.e.Home, m.id)
	was, err := os.ReadDir(in)
	noErr(t, err)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Go(func() { _, errs[i] = MergeRun(t.Context(), m.e, m.id, sha, base) })
	}
	wg.Wait()
	noErr(t, errs[0])
	noErr(t, errs[1])
	merge := git(t, m.repo, "rev-parse", "main")
	_, err = MergeRun(t.Context(), m.e, m.id, sha, merge)
	noErr(t, err)
	now, err := os.ReadDir(in)
	noErr(t, err)
	ran, err := os.ReadFile(log)
	noErr(t, err)
	if n := git(t, m.repo, "rev-list", "--count", base+"..main"); git(t, m.repo, "rev-parse", "main") != merge || git(t, m.repo, "rev-parse", "main^1") != base || n != "3" || len(now) != len(was)+1 || string(ran) != "pre-merge-commit\nprepare-commit-msg\ncommit-msg\npost-merge\n" {
		t.Fatalf("%s commits, %d messages, hooks %q", n, len(now)-len(was), ran)
	}
	if trees := git(t, m.repo, "worktree", "list"); strings.Contains(trees, ".result") {
		t.Fatalf("left %s", trees)
	}
	if mc, err := m.run().MergeCommand(t.Context(), m.e); err != nil || !mc.Held || mc.Command != "" {
		t.Fatalf("merged, and offered again: %+v %v", mc, err)
	}
	seat := m.e
	seat.Task, seat.Seat = m.step("a").Task, "soldier-1"
	_, err = MergeRun(t.Context(), seat, m.id, sha, merge)
	m.refused(err, "only the lead")
	_, err = MergeRun(t.Context(), m.e, m.id, other, merge)
	m.refused(err, "not "+other)
}
