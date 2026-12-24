package task

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// TestProvenTree reads only a seat's own tree or the configured primary, whatever seat.yaml and
// the tree's .git say: each refusal beside its nearest valid tree.
func TestProvenTree(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.mustStart("t1")
	name := tk.HandinSeat()
	s, err := tk.seat(name)
	noErr(t, err)
	tree, primary := s.Tree.Path, f.e.Config.Projects["p"].Path
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	noErr(t, err)
	other := filepath.Join(tmp, "other")
	noErr(t, os.MkdirAll(other, 0o700))
	git(t, other, "init", "-q")
	git(t, other, "commit", "-q", "--allow-empty", "-m", "other")

	direct := func(path string) taskdir.Seat {
		r := *s
		r.Provider, r.Tree.Path, r.Branch = worktree.Direct, path, ""
		return r
	}
	// moved puts path aside, runs set, and returns what puts it back.
	moved := func(path string, set func()) func() {
		noErr(t, os.Rename(path, path+".kept"))
		set()
		return func() {
			noErr(t, os.RemoveAll(path))
			noErr(t, os.Rename(path+".kept", path))
		}
	}
	write := func(path, body string) { noErr(t, os.WriteFile(path, []byte(body), 0o600)) }
	link := filepath.Join(tmp, "link")
	noErr(t, os.Symlink(primary, link))
	linked := filepath.Join(tmp, "linked")
	git(t, primary, "worktree", "add", "-q", "--detach", linked)
	clone := *s
	clone.Provider, clone.Branch = worktree.Clone, ""
	cloned := func() func() {
		return moved(tree, func() { git(t, tmp, "clone", "-q", primary, tree) })
	}
	for _, c := range []struct {
		name   string
		record taskdir.Seat
		set    func() func()
		want   string // "" is a refusal
	}{
		{"a git-worktree seat", *s, nil, tree},
		{"its path swapped for a link", *s, func() func() {
			return moved(tree, func() { noErr(t, os.Symlink(other, tree)) })
		}, ""},
		{"its .git naming another repository", *s, func() func() {
			return moved(filepath.Join(tree, ".git"), func() { write(filepath.Join(tree, ".git"), "gitdir: "+other+"/.git\n") })
		}, ""},
		{"a clone seat", clone, cloned, tree},
		{"a clone whose commondir names another repository", clone, func() func() {
			undo := cloned()
			write(filepath.Join(tree, ".git", "commondir"), other+"/.git\n")
			return undo
		}, ""},
		{"the primary", direct(primary), nil, primary},
		{"the primary through a link", direct(link), nil, primary},
		{"another repository as the primary", direct(other), nil, ""},
		{"the primary's .git naming another repository", direct(primary), func() func() {
			return moved(filepath.Join(primary, ".git"), func() { write(filepath.Join(primary, ".git"), "gitdir: "+other+"/.git\n") })
		}, ""},
		{"a primary that is a linked worktree", direct(linked), func() func() {
			p := f.e.Config.Projects["p"]
			q := p
			q.Path = linked
			f.e.Config.Projects["p"] = q
			return func() { f.e.Config.Projects["p"] = p }
		}, linked},
	} {
		undo := func() {}
		if c.set != nil {
			undo = c.set()
		}
		got, err := tk.provenTree(context.Background(), f.e, name, &c.record)
		undo()
		want := c.want
		if want != "" {
			want, _ = filepath.EvalSymlinks(want)
		}
		switch {
		case want == "" && (got != "" || !errors.As(err, new(*refusal.Refusal))):
			t.Errorf("%s: %q, %v, want a refusal", c.name, got, err)
		case want != "" && (err != nil || got != want):
			t.Errorf("%s: %q, %v, want %q", c.name, got, err, want)
		}
	}
}
