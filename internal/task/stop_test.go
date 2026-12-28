package task

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/testwait"
)

func (f *fixture) commit(dir, file string) string {
	f.t.Helper()
	os.WriteFile(filepath.Join(dir, file), []byte(file+"\n"), 0o644)
	git(f.t, dir, "add", file)
	git(f.t, dir, "commit", "-q", "-m", file)
	return git(f.t, dir, "rev-parse", "HEAD")
}

// work commits in the hand-in seat's tree, so Review has a head past the base.
func (f *fixture) work(tk *Task) string {
	f.t.Helper()
	s, err := tk.seat(tk.HandinSeat())
	if err != nil {
		f.t.Fatal(err)
	}
	return f.commit(s.Tree.Path, "work.txt")
}

// heads are the munsu branches at their tips, as Stop reports a deletion: those in the primary, and
// each seat's own branch that only its clone tree under the trees dir holds, which overrides.
func (f *fixture) heads() []Deleted {
	m := map[string]Deleted{}
	read := func(repo string, ref string) {
		out, _ := exec.Command("git", "-C", repo, "for-each-ref", "--format=%(refname:short) %(objectname)", ref).Output()
		for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if b, sha, ok := strings.Cut(l, " "); ok {
				m[b] = deleted(b, sha, f.primary)
			}
		}
	}
	read(f.primary, "refs/heads/munsu/")
	trees, _ := filepath.Glob(f.e.Home.Trees("*", "*"))
	for _, tree := range trees {
		read(tree, "refs/heads/"+seatBranch(filepath.Base(filepath.Dir(tree)), filepath.Base(tree)))
	}
	return slices.SortedFunc(maps.Values(m), func(x, y Deleted) int { return strings.Compare(x.Branch, y.Branch) })
}

func (f *fixture) wantGone(before, gone []Deleted) {
	f.t.Helper()
	after := f.heads()
	lost := slices.DeleteFunc(before, func(d Deleted) bool { return slices.Contains(after, d) })
	got := slices.SortedFunc(slices.Values(gone), func(x, y Deleted) int { return strings.Compare(x.Branch, y.Branch) })
	if !slices.Equal(got, lost) {
		f.t.Fatalf("stop says it deleted %+v, the primary lost %+v", gone, lost)
	}
}

func (f *fixture) snapshot() map[string]string {
	f.t.Helper()
	m := map[string]string{}
	err := filepath.WalkDir(filepath.Dir(f.primary), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		m[p] = fi.Mode().String()
		switch {
		case fi.Mode().IsRegular():
			b, err := os.ReadFile(p)
			m[p] += string(b)
			return err
		case fi.Mode()&fs.ModeSymlink != 0:
			l, err := os.Readlink(p)
			m[p] += l
			return err
		}
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

// unborn points tree's HEAD at a branch with no commit and empties it, so git status there is
// clean and HEAD does not resolve.
func (f *fixture) unborn(tree string) {
	f.t.Helper()
	git(f.t, tree, "symbolic-ref", "HEAD", "refs/heads/unborn")
	git(f.t, tree, "read-tree", "--empty")
	ents, _ := os.ReadDir(tree)
	for _, d := range ents {
		if d.Name() != ".git" {
			os.RemoveAll(filepath.Join(tree, d.Name()))
		}
	}
}

// breakIndex corrupts a clone tree's index, so git status there fails while its refs still read.
func (f *fixture) breakIndex(tree string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(tree, ".git", "index"), []byte("not an index\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) stopped(id string) []string {
	dirs, _ := filepath.Glob(f.e.Home.Done(id + ".*"))
	return dirs
}

// TestStopRefusals holds one blocking row and its nearest valid row per stop refusal. A
// refusal deletes nothing; a whole-task stop clears every tree, branch and pane and moves
// the task to tasks/.done. A stop of a stopped task or a retired seat changes nothing. Each row
// first runs the stop dry, which changes nothing and refuses or reports as the stop does.
func TestStopRefusals(t *testing.T) {
	t.Parallel()
	stopFirst := func(f *fixture, o StopOpts) StopOpts {
		if _, err := Stop(context.Background(), f.e, "t1", StopOpts{}); err != nil {
			f.t.Fatal(err)
		}
		f.host.killed = nil
		return o
	}
	spawned := func(f *fixture) *taskdir.Seat {
		if _, err := Spawn(context.Background(), f.e, "t1", "worker", "", "lead", ""); err != nil {
			f.t.Fatal(err)
		}
		tk, _ := Load(f.e, "t1")
		k, _ := tk.seat("worker-2")
		return k
	}
	unplaced := func(name string) func(f *fixture, w *taskdir.Seat) StopOpts {
		return func(f *fixture, w *taskdir.Seat) StopOpts {
			tk, _ := Load(f.e, "t1")
			id, err := tk.ident("soldier-1")
			if err != nil {
				f.t.Fatal(err)
			}
			if err := os.MkdirAll(string(tk.SeatDir(name)), 0o700); err != nil {
				f.t.Fatal(err)
			}
			if err := store.WriteYAML(tk.SeatDir(name).SeatYAML(), taskdir.Seat{Role: "soldier"}); err != nil {
				f.t.Fatal(err)
			}
			if err := store.WriteYAML(tk.SeatDir(name).Ident(), id); err != nil {
				f.t.Fatal(err)
			}
			return StopOpts{}
		}
	}
	mine := func(discard bool) func(f *fixture, w *taskdir.Seat) StopOpts {
		return func(f *fixture, w *taskdir.Seat) StopOpts {
			git(f.t, w.Tree.Path, "switch", "-q", "-c", "munsu/t1-mine")
			f.commit(w.Tree.Path, "b.txt")
			return StopOpts{Discard: discard}
		}
	}
	const dirty = "uncommitted changes in t1/worker-2's tree <trees>/worker-2; commit them there, or drop them with munsu stop t1 --seat worker-2 --discard"
	// lockedTree makes a tree at path that fails its release until the returned func is called.
	lockedTree := func(f *fixture, path string) func() {
		ro := filepath.Join(path, "ro")
		os.Mkdir(ro, 0o700)
		os.WriteFile(filepath.Join(ro, "f"), nil, 0o600)
		os.Chmod(ro, 0o500)
		unlock := func() { os.Chmod(ro, 0o700) }
		f.t.Cleanup(unlock)
		return unlock
	}
	reviewed := func(f *fixture, w *taskdir.Seat) {
		tk, _ := Load(f.e, "t1")
		f.work(tk)
		if _, _, err := Review(context.Background(), f.e, "t1", ""); err != nil {
			f.t.Fatal(err)
		}
		git(f.t, f.primary, "merge", "-q", "--no-ff", "-m", "merge", w.Branch)
		f.host.killErr, f.host.killAt = errors.New("close failed"), "t1/reviewer-2.r1"
	}
	// detach commits on the branch, then on a detached HEAD that no branch holds.
	detach := func(discard bool) func(f *fixture, w *taskdir.Seat) StopOpts {
		return func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			git(f.t, w.Tree.Path, "switch", "-q", "--detach")
			f.commit(w.Tree.Path, "d.txt")
			return StopOpts{Discard: discard}
		}
	}
	// switchedBack commits on a clone-local branch feature, then returns to the seat's branch at the
	// base; with clash, the primary holds a feature of other work.
	switchedBack := func(discard, clash bool) func(f *fixture, w *taskdir.Seat) StopOpts {
		return func(f *fixture, w *taskdir.Seat) StopOpts {
			if clash {
				git(f.t, f.primary, "switch", "-q", "-c", "feature")
				f.commit(f.primary, "other.txt")
				git(f.t, f.primary, "switch", "-q", "main")
			}
			git(f.t, w.Tree.Path, "switch", "-q", "-c", "feature")
			f.commit(w.Tree.Path, "b.txt")
			git(f.t, w.Tree.Path, "switch", "-q", w.Branch)
			return StopOpts{Discard: discard}
		}
	}
	// onMain commits on the clone's own main, a branch that dies with the clone.
	onMain := func(discard bool) func(f *fixture, w *taskdir.Seat) StopOpts {
		return func(f *fixture, w *taskdir.Seat) StopOpts {
			git(f.t, w.Tree.Path, "switch", "-q", "main")
			f.commit(w.Tree.Path, "b.txt")
			return StopOpts{Discard: discard}
		}
	}
	lockBranch := func(f *fixture, w *taskdir.Seat) string {
		p := filepath.Join(f.primary, ".git", "refs", "heads", w.Branch+".lock")
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			f.t.Fatal(err)
		}
		return p
	}
	merged := func(f *fixture, w *taskdir.Seat) {
		f.commit(w.Tree.Path, "b.txt")
		git(f.t, f.primary, "fetch", "-q", w.Tree.Path, w.Branch)
		git(f.t, f.primary, "merge", "-q", "--no-ff", "-m", "merge", "FETCH_HEAD")
	}
	type rowOn uint16
	const (
		onClone    rowOn = 1 << iota // the project's trees are clones
		onCrew                       // the task runs layout crew, whose workers --seat stops
		onReaders                    // the stop kills the reviewers too
		onLate                       // the refusal follows the kills
		onTreeless                   // the refusal leaves no writer tree: gone before, or released
		onRetired                    // the --seat stop finds its seat already retired
		onNoFetch                    // git cannot fetch the clone's branch into the primary, so the stop keeps today's result and warns
		onClash                      // a primary ref clashes with that branch, which the dry run warns of too
		onSpace                      // the project's path holds a space, so a restore line must quote it
	)
	for _, tc := range []struct {
		name  string
		on    rowOn
		setup func(f *fixture, w *taskdir.Seat) StopOpts
		err   string
	}{
		{"unmerged work", 0, func(f *fixture, w *taskdir.Seat) StopOpts { f.commit(w.Tree.Path, "b.txt"); return StopOpts{} },
			"munsu/t1-soldier-1 not merged into main; no round passed munsu/t1-soldier-1 (<h> \"b.txt\"): drop it with munsu stop t1 --discard, or have a round pass it first"},
		{"unmerged work of more commits than are named", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			for _, c := range []string{"b.txt", "c.txt", "d.txt", "e.txt"} {
				f.commit(w.Tree.Path, c)
			}
			return StopOpts{}
		}, "\"c.txt\" and 1 more): drop it with munsu stop t1 --discard, or have a round pass it first"},
		{"unmerged work whose subject is over the subject cap", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			git(f.t, w.Tree.Path, "commit", "-q", "--amend", "-m", strings.Repeat("s", subjectCap)+"cut\x1b[2J")
			return StopOpts{}
		}, "(<h> \"" + strings.Repeat("s", subjectCap) + "\"): drop it with munsu stop t1 --discard"},
		{"a branch rewritten past the sha a round passed that the base holds", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			tk, _ := Load(f.e, "t1")
			pass := f.commit(w.Tree.Path, "b.txt")
			f.round(tk, pass, "PASS")
			git(f.t, f.primary, "merge", "-q", "--no-ff", "-m", "merge", pass)
			git(f.t, w.Tree.Path, "commit", "-q", "--amend", "-m", "amended")
			return StopOpts{}
		}, "munsu/t1-soldier-1 not merged into main; round 1 passed <pass>, which main already holds, and munsu/t1-soldier-1 no longer holds it; no round passed munsu/t1-soldier-1 (<h> \"amended\"): drop it with munsu stop t1 --discard, or have a round pass it first"},
		{"unmerged work a round passed", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			tk, _ := Load(f.e, "t1")
			f.round(tk, f.commit(w.Tree.Path, "b.txt"), "PASS")
			return StopOpts{}
		}, "munsu/t1-soldier-1 not merged into main; round 1 passed <pass>, which holds munsu/t1-soldier-1: merge that sha in the primary <primary>, or, if it was squash-merged (a squash reads as unmerged), drop the branch with munsu stop t1 --discard"},
		{"unmerged work a round passed whose review again has a FAIL in", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			tk, _ := Load(f.e, "t1")
			pass := f.commit(w.Tree.Path, "b.txt")
			f.round(tk, pass, "PASS")
			tk.dir.AppendRounds(taskdir.Round{N: 2, Sha: pass, Outcome: taskdir.RoundOpen})
			os.MkdirAll(string(tk.SeatDir("reviewer-1.r2")), 0o700)
			tk.SeatDir("reviewer-1.r2").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictFail, Rest: "q1"})
			return StopOpts{}
		}, "munsu/t1-soldier-1 not merged into main; no round passed munsu/t1-soldier-1 (<h> \"b.txt\"): drop it with munsu stop t1 --discard"},
		{"unmerged work whose rounds cannot be read", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			tk, _ := Load(f.e, "t1")
			f.commit(w.Tree.Path, "b.txt")
			os.Remove(tk.dir.Round())
			os.Mkdir(tk.dir.Round(), 0o700)
			return StopOpts{}
		}, "munsu cannot read the rounds of t1, so it cannot tell which of munsu/t1-soldier-1 a round passed: read …/round: is a directory; fix that, then run munsu stop t1 again"},
		{"unmerged work a round passed that the base's upstream holds", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			tk, _ := Load(f.e, "t1")
			pass := f.commit(w.Tree.Path, "b.txt")
			f.round(tk, pass, "PASS")
			git(f.t, f.primary, "branch", "forge", pass)
			git(f.t, f.primary, "branch", "-q", "-u", "forge", "main")
			return StopOpts{}
		}, "merge that sha in the primary <primary>, or pull main there, whose upstream already holds it, or, if it was squash-merged"},
		{"unmerged work a round passed that the base's upstream does not hold", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			tk, _ := Load(f.e, "t1")
			f.round(tk, f.commit(w.Tree.Path, "b.txt"), "PASS")
			git(f.t, f.primary, "branch", "forge")
			git(f.t, f.primary, "branch", "-q", "-u", "forge", "main")
			return StopOpts{}
		}, "merge that sha in the primary <primary>, or, if it was squash-merged"},
		{"unmerged work past a sha a round passed", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			tk, _ := Load(f.e, "t1")
			f.round(tk, f.commit(w.Tree.Path, "b.txt"), "PASS")
			f.commit(w.Tree.Path, "c.txt")
			return StopOpts{}
		}, "munsu/t1-soldier-1 not merged into main; round 1 passed <pass>, and munsu/t1-soldier-1 (<h> \"c.txt\") has commits past it that no round passed: merge that sha in the primary <primary>, then drop the rest with munsu stop t1 --discard, or have a round pass them first"},
		{"unmerged work past a sha a round passed that the base holds", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			tk, _ := Load(f.e, "t1")
			pass := f.commit(w.Tree.Path, "b.txt")
			f.round(tk, pass, "PASS")
			git(f.t, f.primary, "merge", "-q", "--no-ff", "-m", "merge", pass)
			f.commit(w.Tree.Path, "c.txt")
			return StopOpts{}
		}, "munsu/t1-soldier-1 not merged into main; round 1 passed <pass>, which main already holds, and munsu/t1-soldier-1 (<h> \"c.txt\") has commits past it that no round passed: drop them with munsu stop t1 --discard, or have a round pass them first"},
		{"a worker's unpassed work beside passed work that holds another worker's", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			w2 := spawned(f)
			tk, _ := Load(f.e, "t1")
			w1, _ := tk.seat("worker-1")
			f.commit(w1.Tree.Path, "c.txt")
			git(f.t, w.Tree.Path, "merge", "-q", "--no-ff", "-m", "merge", w1.Branch)
			f.round(tk, git(f.t, w.Tree.Path, "rev-parse", "HEAD"), "PASS")
			f.commit(w2.Tree.Path, "d.txt")
			return StopOpts{}
		}, "munsu/t1-soldier-1, munsu/t1-worker-1, munsu/t1-worker-2 not merged into main; round 1 passed <pass>, which holds munsu/t1-soldier-1 and munsu/t1-worker-1: merge that sha in the primary <primary>, or, if it was squash-merged (a squash reads as unmerged), drop the branches with munsu stop t1 --discard; no round passed munsu/t1-worker-2 (<w2> \"d.txt\"): after the merge, drop it with munsu stop t1 --discard, or have a round pass it first"},
		{"uncommitted changes beside a worker's tree git cannot read", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			os.WriteFile(filepath.Join(w.Tree.Path, "edit.txt"), []byte("edit\n"), 0o644)
			tk, _ := Load(f.e, "t1")
			w1, _ := tk.seat("worker-1")
			os.WriteFile(filepath.Join(w1.Tree.Path, ".git"), []byte("gitdir: nowhere\n"), 0o644)
			return StopOpts{}
		}, "uncommitted changes in t1/soldier-1's tree <trees>/soldier-1; commit them there, or drop them with munsu stop t1 --discard\ngit cannot read t1/worker-1's tree <trees>/worker-1 ("},
		{"unmerged work beside a worker's tree whose HEAD git cannot read", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			f.unborn(spawned(f).Tree.Path)
			return StopOpts{}
		}, "munsu/t1-soldier-1 not merged into main; no round passed munsu/t1-soldier-1 (<h> \"b.txt\"): drop it with munsu stop t1 --discard, or have a round pass it first\ngit cannot read t1/worker-2's tree <trees>/worker-2 (git rev-parse --verify HEAD: fatal: Needed a single revision), so its commits are not proven merged; drop its work with munsu stop t1 --discard, or fix git in that tree, then run munsu stop t1 again"},
		{"uncommitted changes beside unmerged work", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			os.WriteFile(filepath.Join(w.Tree.Path, "edit.txt"), []byte("edit\n"), 0o644)
			return StopOpts{}
		}, "uncommitted changes in t1/soldier-1's tree <trees>/soldier-1; commit them there, or drop them with munsu stop t1 --discard\nmunsu/t1-soldier-1 not merged into main; no round passed munsu/t1-soldier-1 (<h> \"b.txt\"): drop it with munsu stop t1 --discard, or have a round pass it first"},
		{"a worker's tree on an unborn branch with its files still staged", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			git(f.t, spawned(f).Tree.Path, "symbolic-ref", "HEAD", "refs/heads/unborn")
			return StopOpts{}
		}, "git cannot read t1/worker-2's tree <trees>/worker-2 (git rev-parse --verify HEAD: fatal: Needed a single revision), so its changes are not proven committed; drop its work with munsu stop t1 --discard"},
		{"tree on a branch the seat made with an unreviewed commit", 0, mine(false),
			"munsu/t1-mine not merged into main; t1/soldier-1's tree is on munsu/t1-mine, a branch munsu did not make, in place of munsu/t1-soldier-1, and munsu/t1-mine has 1 commit past main, up to <head>; munsu stop t1 --discard stops the task and keeps munsu/t1-mine, unreviewed, for your own git, or have a round pass it first"},
		{"tree on a branch the seat made with an unreviewed commit, discarded", 0, mine(true), ""},
		{"tree on a branch the seat made at a sha a round passed", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			o := mine(false)(f, w)
			tk, _ := Load(f.e, "t1")
			f.round(tk, git(f.t, w.Tree.Path, "rev-parse", "HEAD"), "PASS")
			return o
		}, "; munsu stop t1 --discard stops the task and keeps munsu/t1-mine for your own git"},
		{"clone tree on a branch the seat made with an unreviewed commit", onClone, mine(false),
			"munsu/t1-mine not merged into main; t1/soldier-1's tree is on munsu/t1-mine, a branch munsu did not make, in place of munsu/t1-soldier-1, and munsu/t1-mine has 1 commit past main, up to <head>; munsu stop t1 --discard stops the task and keeps munsu/t1-mine, unreviewed, for your own git"},
		{"clone tree on a branch the seat made with an unreviewed commit, discarded", onClone, mine(true), ""},
		{"clone tree on a branch the seat made, which git cannot read in the primary", onClone, func(f *fixture, w *taskdir.Seat) StopOpts {
			o := mine(false)(f, w)
			os.WriteFile(filepath.Join(f.primary, ".git", "HEAD"), []byte("garbage\n"), 0o644)
			return o
		}, "git cannot read branch munsu/t1-mine in the primary …/repo (git for-each-ref…); fix git there, then run munsu stop t1 again\ngit cannot read main in the primary …/repo (git rev-parse…), so munsu/t1-mine, munsu/t1-soldier-1 are not proven merged; fix git there, then run munsu stop t1 again"},
		{"work merged into the base branch", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			git(f.t, f.primary, "merge", "-q", "--no-ff", "-m", "merge", w.Branch)
			return StopOpts{}
		}, ""},
		{"unmerged work discarded", onSpace, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			return StopOpts{Discard: true}
		}, ""},
		{"uncommitted changes", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			os.WriteFile(filepath.Join(w.Tree.Path, "edit.txt"), []byte("edit\n"), 0o644)
			return StopOpts{}
		}, "uncommitted changes in t1/soldier-1's tree <trees>/soldier-1; commit them there, or drop them with munsu stop t1 --discard"},
		{"uncommitted changes in a reader's tree", onReaders, func(f *fixture, w *taskdir.Seat) StopOpts {
			tk, _ := Load(f.e, "t1")
			f.work(tk)
			if _, _, err := Review(context.Background(), f.e, "t1", ""); err != nil {
				f.t.Fatal(err)
			}
			r, _ := tk.seat("reviewer-1.r1")
			if err := os.WriteFile(filepath.Join(r.Tree.Path, "edit.txt"), []byte("edit\n"), 0o644); err != nil {
				f.t.Fatal(err)
			}
			git(f.t, f.primary, "merge", "-q", "--no-ff", "-m", "merge", w.Branch)
			return StopOpts{}
		}, ""},
		{"a reader's kill fails after another reader's", onReaders | onLate, func(f *fixture, w *taskdir.Seat) StopOpts { reviewed(f, w); return StopOpts{} },
			"t1/reviewer-1.r1 is stopped, the stop of t1/reviewer-2.r1 failed, t1/soldier-1 is not stopped and every tree is kept: close failed"},
		{"a partial kill whose pending stop cannot be written", onReaders | onLate, func(f *fixture, w *taskdir.Seat) StopOpts {
			reviewed(f, w)
			tk, _ := Load(f.e, "t1")
			if err := os.Mkdir(tk.dir.StopPending(), 0o700); err != nil {
				f.t.Fatal(err)
			}
			return StopOpts{}
		}, "close failed…record pending stop…stop-pending"},
		{"the first kill fails, then the stop run again", onReaders, func(f *fixture, w *taskdir.Seat) StopOpts {
			reviewed(f, w)
			f.host.killAt = "t1/reviewer-1.r1"
			_, err := Stop(context.Background(), f.e, "t1", StopOpts{})
			want(f.t, err, "close failed")
			tk, _ := Load(f.e, "t1")
			if len(f.host.killed) != 0 || tk.StopAgain("reviewer-1.r1") != "" {
				f.t.Fatalf("first kill changed state: killed %v, stop %q", f.host.killed, tk.StopAgain("reviewer-1.r1"))
			}
			f.host.killErr = nil
			return StopOpts{}
		}, ""},
		{"a reader's kill failed after another reader's, then the stop run again", onReaders, func(f *fixture, w *taskdir.Seat) StopOpts {
			reviewed(f, w)
			_, err := Stop(context.Background(), f.e, "t1", StopOpts{})
			want(f.t, err, "close failed")
			f.host.killErr, f.host.killed = nil, nil
			return StopOpts{}
		}, ""},
		{"a kill that fails after --seat retired worker-2", onCrew | onLate, func(f *fixture, w *taskdir.Seat) StopOpts {
			spawned(f)
			if _, err := Stop(context.Background(), f.e, "t1", StopOpts{Seat: "worker-2"}); err != nil {
				f.t.Fatal(err)
			}
			f.host.killErr, f.host.killAt, f.host.killed = errors.New("close failed"), "t1/worker-1", nil
			return StopOpts{}
		}, "t1/soldier-1 is stopped, the stop of t1/worker-1 failed and every tree is kept: close failed"},
		{"clone tree whose release fails partway, then the stop run again", onClone, func(f *fixture, w *taskdir.Seat) StopOpts {
			unlock := lockedTree(f, w.Tree.Path)
			r, err := Stop(context.Background(), f.e, "t1", StopOpts{Discard: true})
			want(f.t, err, "the seats of t1 are stopped and the release of t1/soldier-1 failed: …run munsu stop t1 --discard again")
			// ls and doctor name that rerun for the seat, not munsu restart.
			tk, _ := Load(f.e, "t1")
			if step, revives := f.e.DeadStep(tk, "soldier-1"); revives || !strings.Contains(step, "munsu stop t1 --discard") || strings.Contains(step, "restart") {
				f.t.Fatalf("dead step %q revives %v", step, revives)
			}
			// The tree is kept, and a failed release says nothing of it dropped.
			if len(r.Dropped) != 0 {
				f.t.Fatalf("a failed release says it dropped %+v", r.Dropped)
			}
			unlock()
			f.host.killed = nil
			return StopOpts{Discard: true}
		}, ""},
		{"a whole stop whose release fails names the stop for every seat, then runs again", onClone | onReaders, func(f *fixture, w *taskdir.Seat) StopOpts {
			tk, _ := Load(f.e, "t1")
			f.work(tk)
			if _, _, err := Review(context.Background(), f.e, "t1", ""); err != nil {
				f.t.Fatal(err)
			}
			unlock := lockedTree(f, w.Tree.Path)
			_, err := Stop(context.Background(), f.e, "t1", StopOpts{Discard: true})
			want(f.t, err, "run munsu stop t1 --discard again")
			if step := tk.AllDeadStep([]string{"soldier-1", "reviewer-1.r1", "reviewer-2.r1"}); !strings.Contains(step, "munsu stop t1 --discard") || strings.Contains(step, "restart") {
				f.t.Fatalf("all-dead step %q", step)
			}
			unlock()
			f.host.killed = nil
			return StopOpts{Discard: true}
		}, ""},
		{"a seat stop whose release fails leaves another dead seat its restart", onClone | onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			k := spawned(f)
			unlock := lockedTree(f, k.Tree.Path)
			_, err := Stop(context.Background(), f.e, "t1", StopOpts{Seat: "worker-2", Discard: true})
			want(f.t, err, "run munsu stop t1 --seat worker-2 --discard again")
			tk, _ := Load(f.e, "t1")
			if step, _ := f.e.DeadStep(tk, "worker-2"); !strings.Contains(step, "munsu stop t1 --seat worker-2 --discard") {
				f.t.Fatalf("worker-2 dead step %q", step)
			}
			if step, revives := f.e.DeadStep(tk, "worker-1"); !revives || strings.Contains(step, "munsu stop") {
				f.t.Fatalf("worker-1 dead step %q revives %v", step, revives)
			}
			unlock()
			f.host.killed = nil
			return StopOpts{Seat: "worker-2", Discard: true}
		}, ""},
		{"a whole stop refused after its kills, then one seat restarted, then the task resumed", onReaders, func(f *fixture, w *taskdir.Seat) StopOpts {
			tk, _ := Load(f.e, "t1")
			f.work(tk)
			if _, _, err := Review(context.Background(), f.e, "t1", ""); err != nil {
				f.t.Fatal(err)
			}
			git(f.t, f.primary, "merge", "-q", "--no-ff", "-m", "merge", w.Branch)
			f.lateStop(w, false)
			// One seat back leaves the others killed, so the stop stays; the resume clears it.
			if err := Restart(context.Background(), f.e, "t1", "reviewer-1.r1", false, "", ""); err != nil {
				f.t.Fatal(err)
			}
			if cmd := tk.StopAgain("soldier-1"); !strings.Contains(cmd, "munsu stop t1") {
				f.t.Fatalf("a restart of reviewer-1.r1 left the stop %q", cmd)
			}
			if _, err := Start(context.Background(), f.e, StartOpts{ID: "t1"}); err != nil {
				f.t.Fatal(err)
			}
			if cmd := tk.StopAgain("soldier-1"); cmd != "" {
				f.t.Fatalf("a resumed task still names the stop %q", cmd)
			}
			os.Remove(filepath.Join(w.Tree.Path, "late.txt"))
			f.host.killed = nil
			return StopOpts{}
		}, ""},
		{"a whole stop refused after its kills, then every seat restarted, then one more with a seat a resume skips", onReaders, func(f *fixture, w *taskdir.Seat) StopOpts {
			tk, _ := Load(f.e, "t1")
			f.work(tk)
			if _, _, err := Review(context.Background(), f.e, "t1", ""); err != nil {
				f.t.Fatal(err)
			}
			git(f.t, f.primary, "merge", "-q", "--no-ff", "-m", "merge", w.Branch)
			f.lateStop(w, false)
			restart := func(seat string) {
				if err := Restart(context.Background(), f.e, "t1", seat, false, "", ""); err != nil {
					f.t.Fatal(err)
				}
			}
			for _, seat := range []string{"reviewer-1.r1", "reviewer-2.r1"} {
				restart(seat)
				if cmd := tk.StopAgain("soldier-1"); !strings.Contains(cmd, "munsu stop t1") {
					f.t.Fatalf("a restart of %s left the stop %q while soldier-1 is dead", seat, cmd)
				}
			}
			restart("soldier-1")
			if cmd := tk.StopAgain("soldier-1"); cmd != "" {
				f.t.Fatalf("every seat restarted, and the stop still reads %q", cmd)
			}
			// reviewer-2.r1 dies with an attention code, which a resume skips, so it keeps nothing.
			tk.markStop(StopOpts{})
			k, _ := tk.seat("reviewer-2.r1")
			k.SetAttention("trust_gate", time.Now(), "")
			if err := store.WriteYAML(tk.SeatDir("reviewer-2.r1").SeatYAML(), k); err != nil {
				f.t.Fatal(err)
			}
			f.host.state["t1/reviewer-2.r1"] = proc.Dead
			restart("reviewer-1.r1")
			if cmd := tk.StopAgain("soldier-1"); cmd != "" {
				f.t.Fatalf("a seat a resume skips keeps the stop %q", cmd)
			}
			os.Remove(filepath.Join(w.Tree.Path, "late.txt"))
			f.host.killed = nil
			return StopOpts{}
		}, ""},
		{"a seat stop refused after its kill, then a failed restart, another seat's, and its own", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			k := spawned(f)
			f.lateEdit(k.Tree.Path)
			_, err := Stop(context.Background(), f.e, "t1", StopOpts{Seat: "worker-2"})
			want(f.t, err, "seat t1/worker-2 is stopped")
			os.Remove(filepath.Join(filepath.Dir(f.primary), "bin", "lsof"))
			tk, _ := Load(f.e, "t1")
			restart := func(seat string) error { return Restart(context.Background(), f.e, "t1", seat, false, "", "") }
			// A failed respawn, and a restart of another seat, leave the stop.
			f.host.silent, f.e.Sys.identWait = true, 200*time.Millisecond
			if restart("worker-2") == nil {
				f.t.Fatal("a restart whose seat never ran exec-seat did not fail")
			}
			f.host.silent, f.e.Sys.identWait = false, OS().identWait
			if err := restart("worker-1"); err != nil {
				f.t.Fatal(err)
			}
			if cmd := tk.StopAgain("worker-2"); !strings.Contains(cmd, "--seat worker-2") {
				f.t.Fatalf("the stop of worker-2 reads %q", cmd)
			}
			if err := restart("worker-2"); err != nil {
				f.t.Fatal(err)
			}
			if cmd := tk.StopAgain("worker-2"); cmd != "" {
				f.t.Fatalf("a restarted seat still names the stop %q", cmd)
			}
			os.Remove(filepath.Join(k.Tree.Path, "late.txt"))
			f.host.killed = nil
			return StopOpts{Seat: "worker-2"}
		}, ""},
		{"a branch git cannot delete", onLate | onTreeless, func(f *fixture, w *taskdir.Seat) StopOpts { lockBranch(f, w); return StopOpts{} },
			"the seats of t1 are stopped and every tree is released: git branch -D munsu/t1-soldier-1: "},
		{"a branch git could not delete, then the stop run again", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			lock := lockBranch(f, w)
			_, err := Stop(context.Background(), f.e, "t1", StopOpts{})
			want(f.t, err, "git branch -D munsu/t1-soldier-1: ")
			os.Remove(lock)
			f.host.killed = nil
			return StopOpts{}
		}, ""},
		{"uncommitted changes made after the plan", onLate, func(f *fixture, w *taskdir.Seat) StopOpts { f.lateEdit(w.Tree.Path); return StopOpts{} },
			"the seats of t1 are stopped and every tree is kept: uncommitted changes in t1/soldier-1's tree <trees>/soldier-1; commit them there, or drop them with munsu stop t1 --discard"},
		{"a late refusal whose pending stop cannot be written", onLate, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.lateEdit(w.Tree.Path)
			tk, _ := Load(f.e, "t1")
			if err := os.Mkdir(tk.dir.StopPending(), 0o700); err != nil {
				f.t.Fatal(err)
			}
			return StopOpts{}
		}, "uncommitted changes…record pending stop…stop-pending"},
		{"uncommitted changes made after the plan, committed, then the stop run again", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.lateStop(w, false)
			f.commit(w.Tree.Path, "late.txt")
			git(f.t, f.primary, "merge", "-q", "--no-ff", "-m", "merge", w.Branch)
			return StopOpts{}
		}, ""},
		{"uncommitted changes made after the plan, then the stop run again with --discard", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.lateStop(w, false)
			return StopOpts{Discard: true}
		}, ""},
		{"a commit and an edit made after the plan", onLate, func(f *fixture, w *taskdir.Seat) StopOpts { f.lateCommit(w.Tree.Path, true); return StopOpts{} },
			"the seats of t1 are stopped and every tree is kept: uncommitted changes in t1/soldier-1's tree <trees>/soldier-1; …munsu/t1-soldier-1 not merged into main; no round passed munsu/t1-soldier-1 (…\"late.txt\"): drop it with munsu stop t1 --discard"},
		{"a commit made after the plan, then the stop run again with --discard", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.lateStop(w, true)
			return StopOpts{Discard: true}
		}, ""},
		{"a commit made after the plan, then the stop run again, then merged", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.lateStop(w, true)
			_, err := Stop(context.Background(), f.e, "t1", StopOpts{})
			want(f.t, err, "munsu/t1-soldier-1 not merged into main; no round passed munsu/t1-soldier-1 (…\"late.txt\"): drop it with munsu stop t1 --discard")
			if strings.Contains(err.Error(), "stopped") || len(f.host.killed) != 0 {
				f.t.Fatalf("the rerun refused after its kills: %v, killed %v", err, f.host.killed)
			}
			git(f.t, f.primary, "merge", "-q", "--no-ff", "-m", "merge", w.Branch)
			return StopOpts{}
		}, ""},
		{"an edit made after the plan outside the trees", 0, func(f *fixture, w *taskdir.Seat) StopOpts { f.lateEdit(filepath.Dir(f.primary)); return StopOpts{} }, ""},
		{"uncommitted changes discarded", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "tracked.txt")
			os.WriteFile(filepath.Join(w.Tree.Path, "tracked.txt"), []byte("edit\n"), 0o644)
			for i := range 12 {
				os.WriteFile(filepath.Join(w.Tree.Path, fmt.Sprintf("u%02d.txt", i)), nil, 0o644)
			}
			return StopOpts{Discard: true}
		}, ""},
		{"untracked files with odd names discarded", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			os.Mkdir(filepath.Join(w.Tree.Path, "dir"), 0o755)
			os.WriteFile(filepath.Join(w.Tree.Path, "dir", "x \"ü\".txt"), nil, 0o644)
			os.WriteFile(filepath.Join(w.Tree.Path, "line\nbreak.txt"), nil, 0o644)
			return StopOpts{Discard: true}
		}, ""},
		{"ignored files only discarded", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			os.WriteFile(filepath.Join(w.Tree.Path, ".gitignore"), []byte("*.log\n"), 0o644)
			git(f.t, w.Tree.Path, "add", ".gitignore")
			git(f.t, w.Tree.Path, "commit", "-q", "-m", "ignore")
			os.WriteFile(filepath.Join(w.Tree.Path, "build.log"), nil, 0o644)
			return StopOpts{Discard: true}
		}, ""},
		{"clone writer with unmerged work", onClone, func(f *fixture, w *taskdir.Seat) StopOpts { f.commit(w.Tree.Path, "b.txt"); return StopOpts{} }, "not merged into main"},
		{"clone writer with a commit made after the plan", onClone | onLate, func(f *fixture, w *taskdir.Seat) StopOpts { f.lateCommit(w.Tree.Path, false); return StopOpts{} },
			"the seats of t1 are stopped and every tree is kept: munsu/t1-soldier-1 not merged into main"},
		{"clone writer with a commit made after the plan, then the stop run again with --discard", onClone, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.lateStop(w, true)
			return StopOpts{Discard: true}
		}, ""},
		{"clone writer with merged work", onClone, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			git(f.t, f.primary, "fetch", "-q", w.Tree.Path, w.Branch)
			git(f.t, f.primary, "merge", "-q", "--no-ff", "-m", "merge", "FETCH_HEAD")
			return StopOpts{}
		}, ""},
		{"clone seat branch unmerged, tree detached at merged work", onClone, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			git(f.t, w.Tree.Path, "switch", "-q", "--detach", "main")
			return StopOpts{}
		}, "munsu/t1-soldier-1 not merged into main"},
		{"clone seat branch merged, tree detached at merged work", onClone, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			git(f.t, f.primary, "fetch", "-q", w.Tree.Path, w.Branch)
			git(f.t, f.primary, "merge", "-q", "--no-ff", "-m", "merge", "FETCH_HEAD")
			git(f.t, w.Tree.Path, "switch", "-q", "--detach", "main")
			return StopOpts{}
		}, ""},
		{"branch tip unmerged, tree detached at merged work", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			git(f.t, w.Tree.Path, "switch", "-q", "--detach", "main")
			return StopOpts{}
		}, "munsu/t1-soldier-1 not merged into main"},
		{"branch tip merged, tree detached at merged work", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			git(f.t, f.primary, "merge", "-q", "--no-ff", "-m", "merge", w.Branch)
			git(f.t, w.Tree.Path, "switch", "-q", "--detach", "main")
			return StopOpts{}
		}, ""},
		{"tree detached with a commit no branch holds past the branch", 0, detach(false),
			"munsu/t1-soldier-1 not merged into main; t1/soldier-1's HEAD holds commits no branch holds (<h> \"d.txt\"); no round passed munsu/t1-soldier-1 (<br> \"b.txt\"): drop it with munsu stop t1 --discard"},
		{"tree detached with a commit no branch holds past the branch, discarded", onSpace, detach(true), ""},
		{"clone tree detached with a commit no branch holds past the branch, discarded", onClone, detach(true), ""},
		{"clone tree on main with a commit past the branch", onClone, onMain(false),
			"munsu/t1-soldier-1 not merged into main; t1/soldier-1's HEAD holds commits only this clone holds (<h> \"b.txt\")"},
		{"clone tree on main with a commit past the branch, discarded", onClone, onMain(true), ""},
		{"clone tree with a commit on a branch it switched back from", onClone, switchedBack(false, false), ""},
		{"clone tree with a commit on a branch it switched back from, discarded", onClone, switchedBack(true, false), ""},
		{"clone tree with a commit on a branch it switched back from, whose name the primary holds with other work", onClone, switchedBack(false, true), ""},
		{"clone writer with unmerged work, discarded", onClone, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			return StopOpts{Discard: true}
		}, ""},
		{"clone writer with unmerged work, discarded, whose branch name a primary ref clashes with", onClone | onNoFetch | onClash, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			git(f.t, f.primary, "branch", w.Branch+"/x")
			return StopOpts{Discard: true}
		}, ""},
		{"clone writer with unmerged work, discarded, beside a primary ref that clashes with no branch", onClone, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			git(f.t, f.primary, "branch", "munsu-t1-soldier-1/x")
			return StopOpts{Discard: true}
		}, ""},
		{"clone writer with unmerged work, discarded, whose branch cannot be fetched", onClone | onNoFetch, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			lockBranch(f, w)
			return StopOpts{Discard: true}
		}, ""},
		{"clone writer with merged work whose branch cannot be fetched", onClone | onNoFetch | onLate, func(f *fixture, w *taskdir.Seat) StopOpts {
			merged(f, w)
			lockBranch(f, w)
			return StopOpts{}
		}, "the seats of t1 are stopped and every tree is kept: seat t1/soldier-1: git cannot fetch the branch munsu/t1-soldier-1 of its clone <trees>/soldier-1 into the primary <primary> (…); the clone is kept; resolve the fetch, such as a ref in the primary whose name clashes with the branch, then run munsu stop t1 again, or run munsu stop t1 --discard to drop the clone"},
		{"clone writer with merged work whose branch name a primary ref clashes with", onClone, func(f *fixture, w *taskdir.Seat) StopOpts {
			merged(f, w)
			git(f.t, f.primary, "branch", w.Branch+"/x")
			return StopOpts{}
		}, "seat t1/soldier-1: git cannot fetch the branch munsu/t1-soldier-1 of its clone <trees>/soldier-1 into the primary <primary> (the primary holds munsu/t1-soldier-1/x, which clashes with munsu/t1-soldier-1); the clone is kept; resolve the fetch…run munsu stop t1 again"},
		{"clone writer with merged work whose branch name a primary branch is a leading part of", onClone, func(f *fixture, w *taskdir.Seat) StopOpts {
			merged(f, w)
			git(f.t, f.primary, "branch", "munsu")
			return StopOpts{}
		}, "(the primary holds munsu, which clashes with munsu/t1-soldier-1); the clone is kept"},
		{"clone writer with merged work, beside a primary ref that clashes with no branch", onClone, func(f *fixture, w *taskdir.Seat) StopOpts {
			merged(f, w)
			git(f.t, f.primary, "branch", "munsu-t1-soldier-1/x")
			return StopOpts{}
		}, ""},
		{"clone writer with merged work whose branch cannot be fetched, then the stop run again", onClone, func(f *fixture, w *taskdir.Seat) StopOpts {
			merged(f, w)
			lock := lockBranch(f, w)
			_, err := Stop(context.Background(), f.e, "t1", StopOpts{})
			want(f.t, err, "git cannot fetch the branch munsu/t1-soldier-1")
			// ls and doctor name the stop to run again, not munsu restart.
			tk, _ := Load(f.e, "t1")
			if step, revives := f.e.DeadStep(tk, "soldier-1"); revives || !strings.Contains(step, "munsu stop t1") || strings.Contains(step, "restart") {
				f.t.Fatalf("dead step %q revives %v", step, revives)
			}
			os.Remove(lock)
			f.host.killed = nil
			return StopOpts{}
		}, ""},
		{"squash merge by hand", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			git(f.t, f.primary, "merge", "-q", "--squash", w.Branch)
			git(f.t, f.primary, "commit", "-q", "-m", "squash")
			return StopOpts{}
		}, "not merged into main"},
		{"tree gone, branch unmerged", onTreeless, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			if err := os.RemoveAll(w.Tree.Path); err != nil {
				f.t.Fatal(err)
			}
			return StopOpts{}
		}, "munsu/t1-soldier-1 not merged into main"},
		{"tree gone, work discarded", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			if err := os.RemoveAll(w.Tree.Path); err != nil {
				f.t.Fatal(err)
			}
			return StopOpts{Discard: true}
		}, ""},
		{"primary gone", 0, func(f *fixture, w *taskdir.Seat) StopOpts { os.Rename(f.primary, f.primary+".gone"); return StopOpts{} },
			"repo does not exist; nothing deleted; fix the path of project p with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor, then run munsu stop t1 again"},
		{"seat identity unknown", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.host.state["t1/soldier-1"] = proc.Unknown
			return StopOpts{}
		},
			"seat t1/soldier-1: identity unknown; nothing stopped or deleted; check it with munsu attach t1/soldier-1"},
		{"seat identity unknown in a seat dir", 0, unplaced("soldier-9"), "seat t1/soldier-9: identity unknown…nothing stopped or deleted"},
		{"seat identity unknown in a dir munsu could not have named", 0, unplaced("soldier_9"), ""},
		{"seats dir that cannot be read", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			seats := f.e.Home.Tasks("t1", "seats")
			if err := errors.Join(os.Rename(seats, seats+".aside"), os.WriteFile(seats, nil, 0o600)); err != nil {
				f.t.Fatal(err)
			}
			return StopOpts{}
		}, "task t1: open …/tasks/t1/seats: not a directory; nothing stopped or deleted; make …/tasks/t1/seats a readable dir, then run munsu stop t1 again"},
		{"seats dir holding a file that is no seat", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			if err := os.WriteFile(f.e.Home.Tasks("t1", "seats", "stray"), nil, 0o600); err != nil {
				f.t.Fatal(err)
			}
			return StopOpts{}
		}, ""},
		{"seat dead", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.host.state["t1/soldier-1"] = proc.Dead
			return StopOpts{}
		}, ""},
		{"no ident, pane kept dead", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			if err := os.Remove(taskdir.Dir(f.e.Home.Tasks("t1")).Seat("soldier-1").Ident()); err != nil {
				f.t.Fatal(err)
			}
			f.host.state["t1/soldier-1"] = proc.Dead
			return StopOpts{}
		}, ""},
		{"no ident, pane alive", 0, func(f *fixture, w *taskdir.Seat) StopOpts {
			os.Remove(taskdir.Dir(f.e.Home.Tasks("t1")).Seat("soldier-1").Ident())
			return StopOpts{}
		}, ""},
		{"husk under the seat's tag", 0, func(f *fixture, w *taskdir.Seat) StopOpts { f.host.husk = "t1/soldier-1"; return StopOpts{} }, ""},
		{"process with its cwd in a tree", onLate, func(f *fixture, w *taskdir.Seat) StopOpts { f.sleepIn(w.Tree.Path); return StopOpts{} },
			"the seats of t1 are stopped and every tree is kept: a process has its cwd in a tree (pid …); end it, then run munsu stop t1"},
		{"process with its cwd elsewhere", 0, func(f *fixture, w *taskdir.Seat) StopOpts { f.sleepIn(f.primary); return StopOpts{} }, ""},
		{"lsof cannot list cwds", onLate, func(f *fixture, w *taskdir.Seat) StopOpts {
			os.WriteFile(filepath.Join(filepath.Dir(f.primary), "bin", "lsof"), []byte("#!/bin/sh\nexit 1\n"), 0o700)
			return StopOpts{}
		}, "the seats of t1 are stopped and every tree is kept: lsof could not list process cwds (exit status 1), so no tree is proven free; install or fix lsof, then run munsu stop t1 again"},
		{"--seat while lsof cannot list cwds", onCrew | onLate, func(f *fixture, w *taskdir.Seat) StopOpts {
			if _, err := Spawn(context.Background(), f.e, "t1", "worker", "", "lead", ""); err != nil {
				f.t.Fatal(err)
			}
			os.WriteFile(filepath.Join(filepath.Dir(f.primary), "bin", "lsof"), []byte("#!/bin/sh\nexit 1\n"), 0o700)
			return StopOpts{Seat: "worker-2"}
		}, "seat t1/worker-2 is stopped and its tree is kept: lsof could not list process cwds (exit status 1), so no tree is proven free; install or fix lsof, then run munsu stop t1 --seat worker-2 again"},
		{"--seat on the hand-in seat", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts { return StopOpts{Seat: "soldier-1"} },
			"seat soldier-1 is the hand-in seat; stop the whole task with munsu stop t1"},
		{"--seat on a static seat", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts { return StopOpts{Seat: "worker-1"} },
			"seat worker-1 is not a dynamic seat; only a seat added with munsu spawn can be retired, so stop the whole task with munsu stop t1"},
		{"--seat on a missing seat", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts { return StopOpts{Seat: "worker-3"} },
			"t1/worker-3 is not a spawned seat; list the seats with munsu ls t1"},
		{"--seat on a seat whose spawn never finished", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.halfSpawn("worker-3")
			return StopOpts{Seat: "worker-3"}
		}, "t1/worker-3 never finished spawning; resume it with munsu start t1"},
		{"--seat on the lead", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts { return StopOpts{Seat: "lead"} },
			"seat lead is not a dynamic seat; only a seat added with munsu spawn can be retired, so stop the whole task with munsu stop t1"},
		{"--seat on a dynamic seat", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			if _, err := Spawn(context.Background(), f.e, "t1", "worker", "", "lead", ""); err != nil {
				f.t.Fatal(err)
			}
			return StopOpts{Seat: "worker-2"}
		}, ""},
		{"--seat on a dynamic seat when the seats dir cannot be read", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			spawned(f)
			seats := f.e.Home.Tasks("t1", "seats")
			if err := errors.Join(os.Rename(seats, seats+".aside"), os.WriteFile(seats, nil, 0o600)); err != nil {
				f.t.Fatal(err)
			}
			return StopOpts{Seat: "worker-2"}
		}, "task t1: open …/tasks/t1/seats: not a directory; nothing stopped or deleted; make …/tasks/t1/seats a readable dir, then run munsu stop t1 --seat worker-2 again"},
		{"--seat on a dynamic seat that forks from an unmerged hand-in tip", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			if _, err := Spawn(context.Background(), f.e, "t1", "worker", "", "lead", ""); err != nil {
				f.t.Fatal(err)
			}
			return StopOpts{Seat: "worker-2"}
		}, ""},
		{"--seat on a dynamic seat with a commit of its own", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			if _, err := Spawn(context.Background(), f.e, "t1", "worker", "", "lead", ""); err != nil {
				f.t.Fatal(err)
			}
			tk, _ := Load(f.e, "t1")
			k, _ := tk.seat("worker-2")
			f.commit(k.Tree.Path, "c.txt")
			return StopOpts{Seat: "worker-2"}
		}, "munsu/t1-worker-2 has commits that neither munsu/t1-soldier-1, the hand-in seat's branch, nor main holds; name it to soldier-1, the hand-in seat, with munsu send t1/soldier-1 TEXT, and soldier-1 merges it with git merge --no-ff --no-edit munsu/t1-worker-2, then run munsu stop t1 --seat worker-2 again; no round passed munsu/t1-worker-2 (<w2> \"c.txt\"): drop it with munsu stop t1 --seat worker-2 --discard, or have a round pass it first"},
		{"--seat on a dynamic seat whose commit the hand-in seat merged", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(spawned(f).Tree.Path, "c.txt")
			git(f.t, w.Tree.Path, "merge", "--no-ff", "--no-edit", "munsu/t1-worker-2")
			return StopOpts{Seat: "worker-2"}
		}, ""},
		// A clone's branch is in its clone alone, so the hand-in seat cannot merge it: no merge
		// step.
		{"clone writer, --seat on a dynamic seat with a commit of its own", onClone | onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(spawned(f).Tree.Path, "c.txt")
			return StopOpts{Seat: "worker-2"}
		}, "the hand-in seat's branch, nor main holds; no round passed munsu/t1-worker-2"},
		{"--seat on a dynamic seat with a modified tracked file", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			os.WriteFile(filepath.Join(spawned(f).Tree.Path, "b.txt"), []byte("edit\n"), 0o644)
			return StopOpts{Seat: "worker-2"}
		}, dirty},
		{"--seat on a dynamic seat with a modified tracked file discarded", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			if err := os.WriteFile(filepath.Join(spawned(f).Tree.Path, "b.txt"), []byte("edit\n"), 0o644); err != nil {
				f.t.Fatal(err)
			}
			return StopOpts{Seat: "worker-2", Discard: true}
		}, ""},
		{"--seat on a dynamic seat with only an untracked file", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			os.WriteFile(filepath.Join(spawned(f).Tree.Path, "edit.txt"), []byte("edit\n"), 0o644)
			return StopOpts{Seat: "worker-2"}
		}, dirty},
		{"--seat on a dynamic seat with only an ignored file", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.commit(w.Tree.Path, "b.txt")
			os.WriteFile(filepath.Join(f.primary, ".git", "info", "exclude"), []byte("edit.txt\n"), 0o644)
			if err := os.WriteFile(filepath.Join(spawned(f).Tree.Path, "edit.txt"), []byte("edit\n"), 0o644); err != nil {
				f.t.Fatal(err)
			}
			return StopOpts{Seat: "worker-2"}
		}, ""},
		{"clone writer, --seat on a dynamic seat with only an untracked file", onClone | onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			os.WriteFile(filepath.Join(spawned(f).Tree.Path, "edit.txt"), []byte("edit\n"), 0o644)
			return StopOpts{Seat: "worker-2"}
		}, dirty},
		{"--seat on a dynamic seat with uncommitted changes made after the plan", onCrew | onLate, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.lateEdit(spawned(f).Tree.Path)
			return StopOpts{Seat: "worker-2"}
		}, "seat t1/worker-2 is stopped and its tree is kept: uncommitted changes in t1/worker-2's tree <trees>/worker-2; commit them there, or drop them with munsu stop t1 --seat worker-2 --discard"},
		{"--seat on a dynamic seat whose tree git cannot read", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			os.WriteFile(filepath.Join(spawned(f).Tree.Path, ".git"), []byte("gitdir: nowhere\n"), 0o644)
			return StopOpts{Seat: "worker-2"}
		}, "), so its changes are not proven committed; fix git in that tree, then run munsu stop t1 --seat worker-2 again"},
		{"clone writer, --seat on a dynamic seat whose index git cannot read", onClone | onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.breakIndex(spawned(f).Tree.Path)
			return StopOpts{Seat: "worker-2"}
		}, "), so its changes are not proven committed; drop its work with munsu stop t1 --seat worker-2 --discard, or fix git in that tree, then run munsu stop t1 --seat worker-2 again"},
		{"clone writer, --seat on a dynamic seat whose index git cannot read, discarded", onClone | onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.breakIndex(spawned(f).Tree.Path)
			return StopOpts{Seat: "worker-2", Discard: true}
		}, ""},
		{"--seat on a dynamic seat whose tree's HEAD git cannot read", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.unborn(spawned(f).Tree.Path)
			return StopOpts{Seat: "worker-2"}
		}, "), so its commits are not proven merged; drop its work with munsu stop t1 --seat worker-2 --discard, or fix git in that tree, then run munsu stop t1 --seat worker-2 again"},
		{"--seat on a dynamic seat whose tree's HEAD git cannot read, discarded", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			f.unborn(spawned(f).Tree.Path)
			return StopOpts{Seat: "worker-2", Discard: true}
		}, ""},
		{"--seat on a retired dynamic seat", onCrew | onRetired, func(f *fixture, w *taskdir.Seat) StopOpts {
			if _, err := Spawn(context.Background(), f.e, "t1", "worker", "", "lead", ""); err != nil {
				f.t.Fatal(err)
			}
			if _, err := Stop(context.Background(), f.e, "t1", StopOpts{Seat: "worker-2"}); err != nil {
				f.t.Fatal(err)
			}
			f.host.killed = nil
			return StopOpts{Seat: "worker-2"}
		}, ""},
		{"--seat on a retired dynamic seat with --children keep", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			if _, err := Spawn(context.Background(), f.e, "t1", "worker", "", "lead", ""); err != nil {
				f.t.Fatal(err)
			}
			if _, err := Stop(context.Background(), f.e, "t1", StopOpts{Seat: "worker-2"}); err != nil {
				f.t.Fatal(err)
			}
			f.host.killed = nil
			return StopOpts{Seat: "worker-2", Children: "keep"}
		}, `--children takes stop or reparent, not "keep"`},
		{"stop of a stopped task", 0, func(f *fixture, w *taskdir.Seat) StopOpts { return stopFirst(f, StopOpts{}) }, ""},
		{"--seat on a stopped task", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts { return stopFirst(f, StopOpts{Seat: "worker-1"}) },
			"task t1 is already stopped (stopped with munsu stop), so --seat has nothing left to change; see its record with munsu ls t1"},
		{"--discard on a stopped task", 0, func(f *fixture, w *taskdir.Seat) StopOpts { return stopFirst(f, StopOpts{Discard: true}) },
			"task t1 is already stopped (stopped with munsu stop), so --discard has nothing left to change; see its record with munsu ls t1"},
		{"--children on a stopped task", 0, func(f *fixture, w *taskdir.Seat) StopOpts { return stopFirst(f, StopOpts{Children: "stop"}) },
			"task t1 is already stopped (stopped with munsu stop), so --children has nothing left to change; see its record with munsu ls t1"},
		{"--seat, --discard and --children on a stopped task", onCrew, func(f *fixture, w *taskdir.Seat) StopOpts {
			return stopFirst(f, StopOpts{Seat: "worker-1", Discard: true, Children: "stop"})
		}, "task t1 is already stopped (stopped with munsu stop), so --children, --discard and --seat have nothing left to change; see its record with munsu ls t1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.e.Sys.cwdWait = 300 * time.Millisecond
			clone := tc.on&onClone != 0
			if tc.on&onSpace != 0 {
				spaced := filepath.Join(filepath.Dir(f.primary), "re po")
				noErr(t, os.Rename(f.primary, spaced))
				p := f.e.Config.Projects["p"]
				f.primary, p.Path = spaced, spaced
				f.e.Config.Projects["p"] = p
			}
			if clone {
				p := f.e.Config.Projects["p"]
				p.Worktree = "clone"
				f.e.Config.Projects["p"] = p
			}
			if tc.on&onCrew != 0 {
				os.WriteFile(f.e.Home.Layouts("crew.yaml"), []byte(crew+"limits: {max_seats: 4, max_depth: 1}\n"), 0o600)
				f.e.Config.Defaults.Layout = "crew"
			}
			tk := f.mustStart("t1")
			w, _ := tk.seat("soldier-1")
			o := tc.setup(f, w)
			pass := ""
			if rs, _ := tk.dir.Rounds(); len(rs) > 0 {
				pass = rs[len(rs)-1].Sha
			}
			head, _ := exec.Command("git", "-C", w.Tree.Path, "rev-parse", "HEAD").Output()
			short, _ := exec.Command("git", "-C", w.Tree.Path, "rev-parse", "--short", "HEAD").Output()
			w2, _ := exec.Command("git", "-C", f.primary, "rev-parse", "--short", "-q", "--verify", "munsu/t1-worker-2").Output()
			br, _ := exec.Command("git", "-C", w.Tree.Path, "rev-parse", "--short", "-q", "--verify", "refs/heads/"+w.Branch).Output()
			_, ierr := os.Lstat(tk.SeatDir("soldier-1").Ident())
			st := f.host.state["t1/soldier-1"]
			ran := st != proc.Unknown && (ierr == nil || st == proc.Dead)
			before, recs := f.heads(), f.stopped("t1")
			dry, killed, state, snap := o, len(f.host.killed), maps.Clone(f.host.state), f.snapshot()
			dry.DryRun = true
			f.warns = nil
			d, derr := Stop(context.Background(), f.e, "t1", dry)
			dryWarns := f.warns
			if len(f.host.killed) != killed || !maps.Equal(f.host.state, state) || !maps.Equal(f.snapshot(), snap) {
				t.Fatalf("dry run changed something: killed %v, panes %v, files changed %v", f.host.killed, f.host.state, !maps.Equal(f.snapshot(), snap))
			}
			f.warns = nil
			r, err := Stop(context.Background(), f.e, "t1", o)
			gone, already := r.Deleted, r.Already
			// The checks below run git in the primary that "primary gone" hid.
			os.Rename(f.primary+".gone", f.primary)
			want(t, err, strings.NewReplacer("<trees>", tk.trees, "<primary>", f.primary, "<pass>", pass, "<head>", strings.TrimSpace(string(head)), "<h>", strings.TrimSpace(string(short)), "<w2>", strings.TrimSpace(string(w2)), "<br>", strings.TrimSpace(string(br))).Replace(tc.err))
			// The cwd check and the second dirty check follow the kills, which a dry run never
			// reaches.
			late := tc.on&onLate != 0
			if tk, lerr := Load(f.e, "t1"); err != nil && len(f.host.killed) > killed && !strings.Contains(err.Error(), "record pending stop") && lerr == nil {
				seat := strings.TrimPrefix(f.host.killed[killed], "t1/")
				if step, revives := f.e.DeadStep(tk, seat); revives || !strings.Contains(step, o.Typed("t1")) {
					t.Fatalf("after %v: dead step %q revives %v", err, step, revives)
				}
			}
			if err != nil && !late && strings.Count(err.Error(), "\n") != strings.Count(tc.err, "\n") {
				t.Fatalf("err %q names %d blockers, want %d", err, strings.Count(err.Error(), "\n")+1, strings.Count(tc.err, "\n")+1)
			}
			if late && derr != nil || !late && fmt.Sprint(derr) != fmt.Sprint(err) {
				t.Fatalf("dry run err %v, stop err %v", derr, err)
			}
			if derr != nil && !reflect.DeepEqual(d, StopResult{}) {
				t.Fatalf("refused dry run says %+v", d)
			}
			if tc.err == "" && (!reflect.DeepEqual(d.Dropped, r.Dropped) || !reflect.DeepEqual(d.Detached, r.Detached)) {
				t.Fatalf("dry run drops %+v and %+v, stop drops %+v and %+v", d.Dropped, d.Detached, r.Dropped, r.Detached)
			}
			if tc.err == "" && (tc.on&onNoFetch == 0 || tc.on&onClash != 0) && (d.Already != already || !slices.Equal(d.Deleted, gone) || !slices.Equal(d.Kept, r.Kept)) {
				t.Fatalf("dry run says already %v, deleted %+v, kept %+v; stop says already %v, deleted %+v, kept %+v", d.Already, d.Deleted, d.Kept, already, gone, r.Kept)
			}
			if len(recs) != 0 {
				if gone != nil || already != (tc.err == "") || !slices.Equal(f.stopped("t1"), recs) || len(f.host.killed) != 0 {
					t.Fatalf("stop of a stopped task: deleted %+v, already %v, records %v, was %v, killed %v", gone, already, f.stopped("t1"), recs, f.host.killed)
				}
				return
			}
			if retired := tc.on&onRetired != 0; already != retired {
				t.Fatalf("already %v on a live task", already)
			}
			_, terr := os.Lstat(string(tk.dir))
			_, wterr := os.Lstat(w.Tree.Path)
			// A clone writer's branch lives in its clone.
			branch, _ := exec.Command("git", "-C", map[bool]string{false: f.primary, true: w.Tree.Path}[clone], "branch", "--list", w.Branch).Output()
			if tc.err != "" {
				// Those late checks refuse after the kill, and every other refusal before it.
				killed := (len(f.host.killed) != 0) != late
				if tc.on&onTreeless != 0 {
					wterr = nil
				}
				if terr != nil || wterr != nil || len(branch) == 0 || killed || len(f.stopped("t1")) != 0 || gone != nil {
					t.Fatalf("refusal deleted something: task %v tree %v branch %q killed %v deleted %+v", terr, wterr, branch, f.host.killed, gone)
				}
				if k, err := tk.seat(o.Seat); o.Seat != "" && err == nil && k.Branch != "" {
					_, kterr := os.Lstat(k.Tree.Path)
					kberr := exec.Command("git", "-C", map[bool]string{false: f.primary, true: k.Tree.Path}[clone], "rev-parse", "--verify", "-q", "refs/heads/"+k.Branch).Run()
					if k.Retired || kterr != nil || kberr != nil {
						t.Fatalf("refusal touched seat %s: retired %v tree %v branch %v", o.Seat, k.Retired, kterr, kberr)
					}
				}
				return
			}
			if tc.on&onNoFetch == 0 {
				f.wantGone(before, gone)
			} else if len(gone) != 0 || len(f.warns) != 1 || !strings.Contains(f.warns[0], "cannot fetch") || !strings.Contains(f.warns[0], "t1/soldier-1") {
				t.Fatalf("a failed fetch deleted %+v with warns %q, want none deleted and one warn", gone, f.warns)
			} else if tc.on&onClash != 0 && (len(dryWarns) != 1 || !strings.Contains(dryWarns[0], "cannot fetch the branch "+w.Branch) || !strings.Contains(dryWarns[0], "lost with the clone")) {
				t.Fatalf("dry run warns %q, stop warns %q", dryWarns, f.warns)
			}
			// What a stop names to restore is in the primary's objects, as a clone's was fetched there.
			for _, d := range gone {
				if err := exec.Command("git", "-C", f.primary, "cat-file", "-e", d.Sha+"^{commit}").Run(); err != nil {
					t.Fatalf("restore %q: %v", d.Restore, err)
				}
			}
			for _, d := range r.Detached {
				if err := exec.Command("git", "-C", f.primary, "cat-file", "-e", d.Sha+"^{commit}").Run(); err != nil || !strings.Contains(d.Restore, "branch munsu/t1-soldier-1-detached "+d.Sha) {
					t.Fatalf("restore %q: %v", d.Restore, err)
				}
			}
			warns := map[string][]string{
				"no ident, pane alive":      {"seat t1/soldier-1: its pane runs a process that is not the seat's, so munsu left the pane open; close it by hand: fake-attach t1/soldier-1"},
				"husk under the seat's tag": {"seat t1/soldier-1: t1/soldier-1 is left open and is not this seat's process; close it by hand: fake-focus husk t1/soldier-1"},
			}[tc.name]
			if tc.on&onNoFetch == 0 && !slices.Equal(f.warns, warns) {
				t.Fatalf("warns %q, want %q", f.warns, warns)
			}
			// A --discard stop names the files it drops, and none for a tree with none.
			drops := map[string][]string{
				"uncommitted changes discarded": {"dropped 13 files", "t1/soldier-1", "tracked.txt", "u08.txt", "(and 3 more)"},
				"uncommitted changes made after the plan, then the stop run again with --discard": {"dropped 1 file", "late.txt"},
				"--seat on a dynamic seat with a modified tracked file discarded":                 {"dropped 1 file", "t1/worker-2", "b.txt"},
				"untracked files with odd names discarded":                                        {"dropped 2 files", "line break.txt"},
				"ignored files only discarded":                                                    {"dropped 1 file", "build.log"},
			}[tc.name]
			// The true paths, git's quoting undone, are in the result; the text shows one line each.
			paths := map[string][]string{
				"untracked files with odd names discarded": {"dir/x \"ü\".txt", "line\nbreak.txt"},
				"ignored files only discarded":             {"build.log"},
			}[tc.name]
			if paths != nil && (!slices.Equal(r.Dropped[0].Files, paths) || strings.Contains(r.Dropped[0].String(), "\n")) {
				t.Fatalf("dropped files %q, want %q", r.Dropped[0].Files, paths)
			}
			// A --discard stop names the commits no branch holds, which only a detached HEAD leaves.
			if got, detached := len(r.Detached), strings.Contains(tc.name, "detached with a commit no branch holds past the branch, discarded"); got != map[bool]int{false: 0, true: 1}[detached] ||
				got == 1 && (!strings.Contains(r.Detached[0].String(), "commits no branch holds") || !strings.Contains(r.Detached[0].String(), r.Detached[0].Sha[:7]) || !strings.Contains(d.Detached[0].Would(), "would drop commits no branch holds")) {
				t.Fatalf("detached %+v, dry run %+v", r.Detached, d.Detached)
			}
			if len(r.Dropped) != min(len(drops), 1) || len(r.Dropped) == 1 && len(r.Dropped[0].Files) > fileCap {
				t.Fatalf("dropped %+v, want tokens %q", r.Dropped, drops)
			}
			for _, tok := range drops {
				if !strings.Contains(r.Dropped[0].String(), tok) || !strings.Contains(d.Dropped[0].Would(), strings.Replace(tok, "dropped", "would drop", 1)) {
					t.Fatalf("dropped %q, dry run %q, want %q", r.Dropped[0], d.Dropped[0].Would(), tok)
				}
			}
			if o.Seat != "" {
				killed := []string{"t1/" + o.Seat}
				if already {
					killed = nil
				}
				if s, _ := tk.seat(o.Seat); !s.Retired || terr != nil || !slices.Equal(f.host.killed, killed) {
					t.Fatalf("retired seat %+v, task %v, killed %v", s, terr, f.host.killed)
				}
				return
			}
			if terr == nil || wterr == nil || len(branch) != 0 || len(f.stopped("t1")) != 1 {
				t.Fatalf("after stop: task %v tree %v branch %q done %v", terr, wterr, branch, f.stopped("t1"))
			}
			// The primary keeps exactly the branches the stop says it kept, which name no restore.
			var kept []Deleted
			for _, k := range r.Kept {
				kept = append(kept, k.Deleted)
			}
			// The ref of the clash is the setup's, not the stop's.
			left := slices.DeleteFunc(f.heads(), func(d Deleted) bool { return tc.on&onClash != 0 && d.Branch == w.Branch+"/x" })
			for i := range left {
				left[i].Restore = ""
			}
			// A branch kept from a clone, under its own name or, when the primary holds that name with
			// other work, under one of the stop's, is in the primary at the tip named.
			from := map[string]string{
				"clone tree on a branch the seat made with an unreviewed commit, discarded":                                "munsu/t1-mine",
				"clone tree on main with a commit past the branch, discarded":                                              "main",
				"clone tree with a commit on a branch it switched back from":                                               "feature",
				"clone tree with a commit on a branch it switched back from, discarded":                                    "feature",
				"clone tree with a commit on a branch it switched back from, whose name the primary holds with other work": "feature",
			}[tc.name]
			for _, k := range r.Kept {
				if tip, _ := exec.Command("git", "-C", f.primary, "rev-parse", "--verify", "-q", "refs/heads/"+k.Branch).Output(); strings.TrimSpace(string(tip)) != k.Sha {
					t.Fatalf("kept %+v is not in the primary at its sha: %q", k, tip)
				}
			}
			if renamed := strings.Contains(tc.name, "other work") || from == "main"; from != "" && (len(r.Kept) != 1 || r.Kept[0].From != from || renamed != (r.Kept[0].Branch != from)) {
				t.Fatalf("kept %+v, want one from %q, renamed %v", r.Kept, from, renamed)
			}
			kept = slices.DeleteFunc(kept, func(d Deleted) bool { return !strings.HasPrefix(d.Branch, "munsu/") })
			if !slices.Equal(left, kept) || slices.ContainsFunc(r.Kept, func(k Kept) bool { return k.Seat != "t1/soldier-1" }) {
				t.Fatalf("the primary keeps %+v, the stop says it kept %+v", left, r.Kept)
			}
			if _, err := os.Lstat(taskdir.Dir(f.stopped("t1")[0]).PendingApply()); err == nil {
				t.Fatal("pending-apply.yaml left after a clean apply")
			}
			if _, err := os.Lstat(w.Tmp); err == nil {
				t.Fatalf("TMPDIR %s kept", w.Tmp)
			}
			kills := []string{"t1/soldier-1"}
			if tc.on&onReaders != 0 {
				kills = []string{"t1/reviewer-1.r1", "t1/reviewer-2.r1", "t1/soldier-1"}
			}
			if ran != slices.Equal(f.host.killed, kills) {
				t.Fatalf("killed %v", f.host.killed)
			}
			// Each restore line runs in a shell, also for a project path with a space.
			var restores []string
			for _, d := range gone {
				restores = append(restores, d.Restore)
			}
			for _, d := range r.Detached {
				restores = append(restores, d.Restore)
			}
			for _, c := range restores {
				if out, err := exec.Command("sh", "-c", c).CombinedOutput(); err != nil {
					t.Fatalf("restore %q: %v: %s", c, err, out)
				}
			}
			_, err = Stop(context.Background(), f.e, "t1", StopOpts{})
			want(t, err, "")
		})
	}
}

// TestStopContainment holds one blocking row and its nearest valid row per containment
// refusal. Stop proves every path seat.yaml names before it kills or deletes
// anything; a refusal leaves the task, the seat and everything outside untouched.
func TestStopContainment(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, provider string
		discard        bool
		forge          func(f *fixture, w *taskdir.Seat, out string)
		err            string
	}{
		{"tmp is the reviewer's probe t/..", "git-worktree", true, func(f *fixture, w *taskdir.Seat, _ string) { w.Tmp = f.e.Home.Tmp() + "/.." },
			"seat t1/soldier-1: HOME/t/.. is not provably inside HOME/t: HOME/t/.. is not a clean path; nothing deleted; correct or clear it in HOME/tasks/t1/seats/soldier-1/seat.yaml, then run munsu stop t1 --discard again"},
		{"tmp inside t, branch the seat's", "git-worktree", true, func(*fixture, *taskdir.Seat, string) {}, ""},
		{"tmp nested in a TMPDIR", "git-worktree", true, func(f *fixture, w *taskdir.Seat, _ string) { w.Tmp = filepath.Join(w.Tmp, "0123abcd") },
			"/0123abcd is not a TMPDIR munsu makes, HOME/t/<8 hex digits>; nothing deleted; correct or clear it in HOME/tasks/t1/seats/soldier-1/seat.yaml, then run munsu stop t1 --discard again"},
		{"tmp named outside the TMPDIR form", "git-worktree", true, func(f *fixture, w *taskdir.Seat, _ string) { w.Tmp = f.e.Home.Tmp("notahex1") },
			"seat t1/soldier-1: HOME/t/notahex1 is not a TMPDIR munsu makes, HOME/t/<8 hex digits>"},
		{"tmp root t is a link", "git-worktree", true, func(f *fixture, w *taskdir.Seat, out string) {
			moved := filepath.Join(filepath.Dir(out), "t")
			os.Rename(f.e.Home.Tmp(), moved)
			os.Symlink(moved, f.e.Home.Tmp())
		}, "seat t1/soldier-1: HOME/t is not a real dir: HOME/t is a link; nothing deleted; make it a real dir again, then run munsu stop t1 --discard again"},
		{"home reached through a link", "git-worktree", true, func(f *fixture, w *taskdir.Seat, out string) {
			link := filepath.Join(filepath.Dir(out), "home")
			os.Symlink(f.e.Home.Root, link)
			f.e.Home = store.Home{Root: link}
		}, ""},
		{"clone tree outside the trees dir", "clone", true, func(f *fixture, w *taskdir.Seat, out string) { w.Tree.Path = out }, "OUT is not inside HOME/trees/t1"},
		{"clone tree inside the trees dir", "clone", true, func(*fixture, *taskdir.Seat, string) {}, ""},
		{"clone tree is another seat's", "clone", true, func(f *fixture, w *taskdir.Seat, _ string) { w.Tree.Path = f.e.Home.Trees("t1", "reviewer-1.r1") },
			"seat t1/soldier-1: HOME/trees/t1/reviewer-1.r1 is not the seat's tree HOME/trees/t1/soldier-1; nothing deleted"},
		{"clone tree outside the trees dir without --discard", "clone", false, func(f *fixture, w *taskdir.Seat, out string) { w.Tree.Path = out },
			"seat t1/soldier-1: OUT is not inside HOME/trees/t1; nothing deleted; correct or clear it in HOME/tasks/t1/seats/soldier-1/seat.yaml, then run munsu stop t1 again"},
		{"clone tree inside the trees dir without --discard", "clone", false, func(*fixture, *taskdir.Seat, string) {}, ""},
		{"clone tree through a link then ..", "clone", true, func(f *fixture, w *taskdir.Seat, out string) {
			if err := os.MkdirAll(filepath.Join(out, "sub"), 0o700); err != nil {
				f.t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(out, "sub"), f.e.Home.Trees("t1", "lnk")); err != nil {
				f.t.Fatal(err)
			}
			w.Tree.Path = f.e.Home.Trees("t1", "lnk") + "/../keep"
		}, "HOME/trees/t1/lnk/../keep is not a clean path"},
		{"tree under a parent linked out", "clone", true, func(f *fixture, w *taskdir.Seat, out string) {
			os.Symlink(filepath.Dir(out), f.e.Home.Trees("t1", "lnk"))
			w.Tree.Path = f.e.Home.Trees("t1", "lnk", "outside")
		}, "HOME/trees/t1/lnk/outside is not inside HOME/trees/t1"},
		{"tree under a parent linked back in", "clone", true, func(f *fixture, w *taskdir.Seat, _ string) {
			if err := os.Symlink(f.e.Home.Trees("t1"), f.e.Home.Trees("t1", "lnk")); err != nil {
				f.t.Fatal(err)
			}
			w.Tree.Path = f.e.Home.Trees("t1", "lnk", "soldier-1")
		}, ""},
		{"tree is a link", "clone", true, func(f *fixture, w *taskdir.Seat, out string) {
			os.Symlink(out, f.e.Home.Trees("t1", "leaf"))
			w.Tree.Path = f.e.Home.Trees("t1", "leaf")
		}, "HOME/trees/t1/leaf is not provably inside HOME/trees/t1: HOME/trees/t1/leaf is a link"},
		{"tree is a real dir beside a link", "clone", true, func(f *fixture, w *taskdir.Seat, out string) {
			if err := os.Symlink(out, f.e.Home.Trees("t1", "leaf")); err != nil {
				f.t.Fatal(err)
			}
		}, ""},
		{"branch is not the seat's", "git-worktree", true, func(f *fixture, w *taskdir.Seat, _ string) { w.Branch = "feature" },
			"branch feature is not the seat's branch munsu/t1-soldier-1"},
		{"git dir is not the primary's", "git-worktree", true, func(f *fixture, w *taskdir.Seat, out string) {
			git(f.t, out, "init", "-q")
			w.Tree.CommonDir = filepath.Join(out, ".git")
		}, "git dir OUT/.git is not the primary's"},
		{"git dir that does not exist", "git-worktree", true, func(f *fixture, w *taskdir.Seat, out string) { w.Tree.CommonDir = filepath.Join(out, "nope") },
			"seat t1/soldier-1: git dir OUT/nope cannot be checked against the primary's: lstat OUT/nope: no such file or directory; nothing deleted"},
		{"git dir is the primary's through a link", "git-worktree", true, func(f *fixture, w *taskdir.Seat, out string) {
			os.Symlink(filepath.Join(f.primary, ".git"), filepath.Join(out, "git"))
			w.Tree.CommonDir = filepath.Join(out, "git")
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			p := f.e.Config.Projects["p"]
			p.Worktree = tc.provider
			f.e.Config.Projects["p"] = p
			dir, _ := filepath.EvalSymlinks(t.TempDir())
			out := filepath.Join(dir, "outside")
			os.MkdirAll(out, 0o700)
			os.WriteFile(filepath.Join(out, "keep"), nil, 0o600)
			os.WriteFile(filepath.Join(f.e.Home.Root, "sentinel"), nil, 0o600)
			git(t, f.primary, "branch", "feature")
			tk := f.mustStart("t1")
			w, _ := tk.seat("soldier-1")
			honest := *w
			tc.forge(f, w, out)
			noErr(t, store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), w))
			_, err := Stop(context.Background(), f.e, "t1", StopOpts{Discard: tc.discard})
			want(t, err, strings.NewReplacer("HOME", f.e.Home.Root, "OUT", out).Replace(tc.err))
			for _, p := range []string{filepath.Join(out, "keep"), filepath.Join(f.e.Home.Root, "sentinel")} {
				if _, err := os.Lstat(p); err != nil {
					t.Fatalf("%s lost: %v", p, err)
				}
			}
			if git(t, f.primary, "branch", "--list", "feature") == "" {
				t.Fatal("branch feature lost")
			}
			_, terr := os.Lstat(string(tk.dir))
			_, wterr := os.Lstat(honest.Tree.Path)
			_, tmperr := os.Lstat(honest.Tmp)
			if tc.err != "" && (terr != nil || wterr != nil || tmperr != nil || len(f.host.killed) != 0) {
				t.Fatalf("refusal touched something: task %v tree %v tmp %v killed %v", terr, wterr, tmperr, f.host.killed)
			}
			if tc.err == "" && (terr == nil || wterr == nil || tmperr == nil || len(f.stopped("t1")) != 1) {
				t.Fatalf("after stop: task %v tree %v tmp %v done %v", terr, wterr, tmperr, f.stopped("t1"))
			}
		})
	}
}

func (f *fixture) gitRepo(dir string) string {
	f.t.Helper()
	git(f.t, dir, "init", "-q", "-b", "main")
	f.commit(dir, "o.txt")
	lock := filepath.Join(dir, ".git", "index.lock")
	os.WriteFile(lock, nil, 0o600)
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(lock, old, old); err != nil {
		f.t.Fatal(err)
	}
	return lock
}

// TestSpawnContainment holds one blocking row and its nearest valid row per containment
// refusal outside stop: a provider's tree at acquire, a writer tree at
// adoption, and a clone writer's branch fetched into the primary. A direct tree is always
// the primary, whatever seat.yaml says. A worktree plugin's failed acquire refuses the spawn,
// with no core provider in its place.
func TestSpawnContainment(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  func(f *fixture, out string) error
		err  string
	}{
		{"plugin tree outside the trees dir", func(f *fixture, out string) error {
			f.treePlugin(out)
			_, err := f.start("t1")
			return err
		}, "seat t1/soldier-1: worktree provider tree returned a tree munsu cannot release: OUT is not inside HOME/trees/t1; nothing recorded; remove that tree by hand, and have tree place it at HOME/trees/t1/soldier-1"},
		{"plugin tree at dest", func(f *fixture, out string) error {
			os.MkdirAll(f.e.Home.Trees("t1", "soldier-1"), 0o700)
			f.treePlugin(f.e.Home.Trees("t1", "soldier-1"))
			_, err := f.start("t1")
			return err
		}, ""},
		{"plugin acquire exits non-zero", func(f *fixture, out string) error {
			f.treePlugin(f.e.Home.Trees("t1", "soldier-1"))
			os.WriteFile(f.e.Home.Plugins("tree", "run"), []byte("#!/bin/sh\ncat >/dev/null\nexit 1\n"), 0o700)
			if err := f.e.Plugins.Enable("tree", "", nil); err != nil {
				return err
			}
			_, err := f.start("t1")
			trees, _ := os.ReadDir(f.e.Home.Trees("t1"))
			s, serr := taskdir.Dir(f.e.Home.Tasks("t1")).Seat("soldier-1").Seat()
			if wt := git(f.t, f.primary, "worktree", "list"); len(trees) != 0 || serr != nil || s.Tree.Path != "" || s.Branch != "" || len(f.host.spawned) != 0 || strings.Contains(wt, "\n") {
				return fmt.Errorf("failed acquire left trees %v, seat.yaml %+v %v, panes %v, worktrees %q", trees, s, serr, f.host.spawned, wt)
			}
			return err
		}, `plugin tree worktree: exit status 1…its worktree acquire failed; fix the plugin, which declares no doctor hook, then run the command again`},
		{"plugin acquire prints malformed output", func(f *fixture, out string) error {
			f.treePlugin(f.e.Home.Trees("t1", "soldier-1"))
			os.WriteFile(f.e.Home.Plugins("tree", "run"), []byte("#!/bin/sh\ncat >/dev/null\necho no\n"), 0o700)
			if err := f.e.Plugins.Enable("tree", "", nil); err != nil {
				return err
			}
			_, err := f.start("t1")
			return err
		}, `quarantined…munsu plugin enable tree`},
		{"writer tree outside the trees dir at adoption", func(f *fixture, out string) error {
			f.forgeTree(out)
			return Restart(context.Background(), f.e, "t1", "soldier-1", false, "", "")
		}, "seat t1/soldier-1: OUT is not inside HOME/trees/t1; nothing deleted; correct or clear it in HOME/tasks/t1/seats/soldier-1/seat.yaml"},
		{"writer tree inside the trees dir at adoption", func(f *fixture, out string) error {
			f.mustStart("t1")
			return Restart(context.Background(), f.e, "t1", "soldier-1", false, "", "")
		}, ""},
		{"writer tree made with relative worktree paths at adoption", func(f *fixture, out string) error {
			tk := f.mustStart("t1")
			w, _ := tk.seat("soldier-1")
			// As git 2.48+ writes it under worktree.useRelativePaths.
			entry := filepath.Join(f.primary, ".git", "worktrees", "soldier-1")
			rel, err := filepath.Rel(entry, filepath.Join(w.Tree.Path, ".git"))
			if err == nil {
				err = os.WriteFile(filepath.Join(entry, "gitdir"), []byte(rel+"\n"), 0o644)
			}
			if err != nil {
				return err
			}
			return Restart(context.Background(), f.e, "t1", "soldier-1", false, "", "")
		}, ""},
		{"writer tree through a link then .. at adoption", func(f *fixture, out string) error {
			f.forgeTree(f.e.Home.Trees("t1", "lnk") + "/../outside")
			if err := os.MkdirAll(filepath.Join(filepath.Dir(out), "sub"), 0o700); err != nil {
				return err
			}
			if err := os.Symlink(filepath.Join(filepath.Dir(out), "sub"), f.e.Home.Trees("t1", "lnk")); err != nil {
				return err
			}
			return Restart(context.Background(), f.e, "t1", "soldier-1", false, "", "")
		}, "seat t1/soldier-1: HOME/trees/t1/lnk/../outside is not provably inside HOME/trees/t1: HOME/trees/t1/lnk/../outside is not a clean path"},
		{"clone tree's .git links to another repo at adoption", func(f *fixture, out string) error {
			_, w := f.cloneWriter()
			os.RemoveAll(filepath.Join(w.Tree.Path, ".git"))
			os.Symlink(filepath.Join(out, ".git"), filepath.Join(w.Tree.Path, ".git"))
			return Restart(context.Background(), f.e, "t1", "soldier-1", false, "", "")
		}, "is neither in its tree nor its own entry in the primary's worktrees"},
		{"clone tree's own .git at adoption", func(f *fixture, out string) error {
			f.cloneWriter()
			return Restart(context.Background(), f.e, "t1", "soldier-1", false, "", "")
		}, ""},
		{"git-worktree tree's .git names another tree's entry at adoption", func(f *fixture, out string) error {
			tk := f.mustStart("t1")
			w, _ := tk.seat("soldier-1")
			other := filepath.Join(filepath.Dir(out), "other")
			git(f.t, f.primary, "worktree", "add", "-q", "--detach", other)
			os.WriteFile(filepath.Join(w.Tree.Path, ".git"), []byte("gitdir: "+filepath.Join(f.primary, ".git", "worktrees", "other")+"\n"), 0o644)
			return Restart(context.Background(), f.e, "t1", "soldier-1", false, "", "")
		}, "is neither in its tree nor its own entry in the primary's worktrees: its gitdir file names *, not HOME/trees/t1/soldier-1/.git; no lock removed; restore HOME/trees/t1/soldier-1/.git, then run the command again"},
		{"plugin tree elsewhere in the trees dir at stop", func(f *fixture, out string) error {
			os.MkdirAll(f.e.Home.Trees("t1", "elsewhere"), 0o700)
			f.treePlugin(f.e.Home.Trees("t1", "elsewhere"))
			f.mustStart("t1")
			_, err := Stop(context.Background(), f.e, "t1", StopOpts{Discard: true})
			return err
		}, ""},
		{"git-worktree tree's .git names another git dir at adoption", func(f *fixture, out string) error {
			tk := f.mustStart("t1")
			w, _ := tk.seat("soldier-1")
			os.WriteFile(filepath.Join(w.Tree.Path, ".git"), []byte("gitdir: "+filepath.Join(out, ".git")+"\n"), 0o644)
			return Restart(context.Background(), f.e, "t1", "soldier-1", false, "", "")
		}, "is neither in its tree nor its own entry in the primary's worktrees"},
		{"direct tree elsewhere adopts the primary", func(f *fixture, out string) error {
			f.e.Config.Defaults.Worktree = ""
			f.forgeTree(out)
			if err := Restart(context.Background(), f.e, "t1", "soldier-1", false, "", ""); err != nil {
				return err
			}
			tk, _ := Load(f.e, "t1")
			if w, _ := tk.seat("soldier-1"); w.Tree.Path != f.primary {
				return fmt.Errorf("respawned in %q", w.Tree.Path)
			}
			return nil
		}, ""},
		{"clone branch is not the seat's", func(f *fixture, out string) error {
			tk, w := f.cloneWriter()
			git(f.t, w.Tree.Path, "branch", "feature")
			w.Branch = "feature"
			store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), w)
			_, err := tk.Tip(context.Background(), f.e, "soldier-1")
			return err
		}, "seat t1/soldier-1: branch feature is not the seat's branch munsu/t1-soldier-1"},
		{"clone branch is the seat's", func(f *fixture, out string) error {
			tk, w := f.cloneWriter()
			tip, err := tk.Tip(context.Background(), f.e, "soldier-1")
			if want := git(f.t, w.Tree.Path, "rev-parse", "HEAD"); err == nil && tip != want {
				err = fmt.Errorf("tip %s, want %s", tip, want)
			}
			return err
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			dir, _ := filepath.EvalSymlinks(t.TempDir())
			out := filepath.Join(dir, "outside")
			os.MkdirAll(out, 0o700)
			lock := f.gitRepo(out)
			git(t, f.primary, "branch", "feature")
			feature := git(t, f.primary, "rev-parse", "feature")
			err := tc.run(f, out)
			// A "*" in a wanted error stands for text git config can change.
			pre, suf, wild := strings.Cut(strings.NewReplacer("HOME", f.e.Home.Root, "OUT", out).Replace(tc.err), "*")
			want(t, err, pre)
			if wild {
				want(t, err, suf)
			}
			if _, err := os.Lstat(lock); err != nil {
				t.Fatalf("lock outside the trees dir removed: %v", err)
			}
			if got := git(t, f.primary, "rev-parse", "feature"); got != feature {
				t.Fatalf("primary branch feature moved to %s", got)
			}
		})
	}
}

func (f *fixture) treePlugin(path string) {
	f.fakePlugin("tree", "hooks: [worktree]", map[string]string{"worktree": fmt.Sprintf(`{"ok":true,"path":%q}`, path)})
	p := f.e.Config.Projects["p"]
	p.Worktree = "tree"
	f.e.Config.Projects["p"] = p
	v, _ := os.ReadFile(f.e.Home.Verified())
	os.WriteFile(f.e.Home.Verified(), append(v, "- {harness: fake, version: \"1.0\", provider: tree, args: "+fakeKey+"}\n"...), 0o600)
}

// TestReleaseNotices: a whole stop of a root task moves its lead inbox into the record, so the
// worktree release's notices are returned for whoever stopped it to deliver, neither printed nor
// posted; a child's go to the parent seat, which stays unless the same stop moves or retires
// the parent seat too, or the watcher runs the stop, and then they are returned.
func TestReleaseNotices(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		// inbox is the live one a delivered notice lands in
		row, id, seat, children, inbox, requester, by string
	}{
		{"whole stop of a root task", "t1", "", "", "", "", ""},
		{"whole stop of a child task", "kid", "", "", "boss/captain-1", "", ""},
		{"managed stop of a child task", "kid", "", "", "", "boss/captain-1", ""},
		{"council end of a child task", "kid", "", "", "", "", "council"},
		{"--children stop of a root parent", "boss", "", "stop", "", "", ""},
		{"--children stop of a parent seat", "boss", "captain-2", "stop", "", "", ""},
	} {
		t.Run(tc.row, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			owner := "t1"
			if tc.id != "t1" {
				owner = "kid"
			}
			// --discard never reaches a child, so its tree is a clean worktree.
			tree := f.e.Home.Trees(owner, "soldier-1")
			git(t, f.primary, "worktree", "add", "-q", "--detach", tree)
			f.treePlugin(tree)
			os.WriteFile(f.e.Home.Plugins("tree", "run"), []byte("#!/bin/sh\nop=$(sed -n 's/.*\"op\":\"\\([a-z]*\\)\".*/\\1/p')\n"+
				"echo '{\"ok\":true,\"path\":\""+tree+"\",\"notices\":[{\"kind\":\"wt\",\"text\":\"MARK-'$op'\"}]}'\n"), 0o700)
			noErr(t, f.e.Plugins.Enable("tree", "", nil))
			if owner == "kid" {
				f.boss("children: {layouts: [duo]}\n")
				parent := "boss/captain-1"
				if tc.seat != "" {
					if _, err := Spawn(context.Background(), f.e, "boss", "captain", "", "lead", ""); err != nil {
						t.Fatal(err)
					}
					parent = "boss/" + tc.seat
				}
				f.kid(parent, "kid", "duo")
			} else {
				f.mustStart("t1")
			}
			f.warns = nil
			r, err := Stop(context.Background(), f.e, tc.id, StopOpts{Seat: tc.seat, Discard: tc.requester+tc.by == "", Children: Children(tc.children), Requester: tc.requester, By: StopReason(tc.by)})
			noErr(t, err)
			printed := slices.ContainsFunc(f.warns, func(s string) bool { return strings.Contains(s, "MARK-release") })
			held := slices.ContainsFunc(r.Notices, func(n plugin.Notice) bool { return strings.HasSuffix(n.Text, "\nMARK-release") })
			var posted []string
			for _, glob := range []string{filepath.Join(taskdir.Dir(f.e.Home.Done("*")).Seat("*").Inbox(), "*"), filepath.Join(taskdir.Dir(f.e.Home.Tasks("*")).Seat("*").Inbox(), "*")} {
				files, _ := filepath.Glob(glob)
				for _, p := range files {
					if b, _ := os.ReadFile(p); strings.Contains(string(b), "MARK-release") {
						posted = append(posted, p)
					}
				}
			}
			want := []string{}
			if tc.inbox != "" {
				id, s, _ := strings.Cut(tc.inbox, "/")
				want = []string{taskdir.Dir(f.e.Home.Tasks(id)).Seat(s).Inbox()}
			}
			if printed || held != (tc.inbox == "") || len(posted) != len(want) || len(want) == 1 && filepath.Dir(posted[0]) != want[0] {
				t.Fatalf("printed %v, held %v, posted %v, warnings %q", printed, held, posted, f.warns)
			}
		})
	}
}

func (f *fixture) forgeTree(out string) {
	tk := f.mustStart("t1")
	w, _ := tk.seat("soldier-1")
	w.Tree.Path = out
	if err := store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), w); err != nil {
		f.t.Fatal(err)
	}
	f.host.state["t1/soldier-1"] = proc.Dead
}

func (f *fixture) cloneWriter() (*Task, *taskdir.Seat) {
	p := f.e.Config.Projects["p"]
	p.Worktree = "clone"
	f.e.Config.Projects["p"] = p
	tk := f.mustStart("t1")
	w, _ := tk.seat("soldier-1")
	f.commit(w.Tree.Path, "b.txt")
	return tk, w
}

func (f *fixture) sleepIn(dir string) {
	f.t.Helper()
	cmd := exec.Command("sleep", "30")
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
}

// lateEdit makes the stop's cwd check, which runs after the kills, write late.txt into dir first,
// as a writer's edit after the stop's plan.
func (f *fixture) lateEdit(dir string) {
	f.t.Helper()
	sh := fmt.Sprintf("#!/bin/sh\nprintf 'late\\n' > '%s'\n", filepath.Join(dir, "late.txt"))
	if err := os.WriteFile(filepath.Join(filepath.Dir(f.primary), "bin", "lsof"), []byte(sh), 0o700); err != nil {
		f.t.Fatal(err)
	}
}

// lateCommit makes the stop's cwd check, which runs after the kills, commit late.txt in dir
// first, as a writer's commit after the stop's plan, then with edit write edit.txt there.
func (f *fixture) lateCommit(dir string, edit bool) {
	f.t.Helper()
	sh := fmt.Sprintf("#!/bin/sh\nprintf 'late\\n' > '%[1]s/late.txt'\ngit -C '%[1]s' add late.txt\ngit -C '%[1]s' -c user.name=late -c user.email=late@munsu.invalid commit -q -m late.txt >&2\n", dir)
	if edit {
		sh += fmt.Sprintf("printf 'edit\\n' > '%s/edit.txt'\n", dir)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(f.primary), "bin", "lsof"), []byte(sh), 0o700); err != nil {
		f.t.Fatal(err)
	}
}

// lateStop runs a stop of t1 that refuses on w's edit, or with commit w's commit, made after its
// plan, then drops the lsof seam.
func (f *fixture) lateStop(w *taskdir.Seat, commit bool) {
	f.t.Helper()
	late := "uncommitted changes in t1/soldier-1's tree " + w.Tree.Path
	if commit {
		f.lateCommit(w.Tree.Path, false)
		late = "munsu/t1-soldier-1 not merged into main"
	} else {
		f.lateEdit(w.Tree.Path)
	}
	_, err := Stop(context.Background(), f.e, "t1", StopOpts{})
	want(f.t, err, "the seats of t1 are stopped and every tree is kept: "+late)
	if err := os.Remove(filepath.Join(filepath.Dir(f.primary), "bin", "lsof")); err != nil {
		f.t.Fatal(err)
	}
	f.host.killed = nil
}

// halfSpawn records seat in t1's Dynamic with no seat.yaml, as a spawn that failed between the
// two writes.
func (f *fixture) halfSpawn(seat string) {
	tk, err := Load(f.e, "t1")
	if err == nil {
		tk.Dynamic = map[string]int{seat: 1}
		err = tk.save()
	}
	if err != nil {
		f.t.Fatal(err)
	}
}

func TestStopSeatRetires(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.crew("limits: {max_seats: 4, max_depth: 1}\n")
	tk, _ := Load(f.e, "t1")
	if _, err := Spawn(context.Background(), f.e, "t1", "worker", "", "lead", ""); err != nil {
		t.Fatal(err)
	}
	w, _ := tk.seat("worker-2")
	noErr(t, Hold(f.e, "t1/worker-2", true))
	if _, err := Stop(context.Background(), f.e, "t1", StopOpts{Seat: "worker-2"}); err != nil {
		t.Fatal(err)
	}
	got, _ := tk.seat("worker-2")
	if _, err := os.Lstat(w.Tree.Path); !got.Retired || got.Tree.Path != "" || err == nil || !slices.Equal(f.host.killed, []string{"t1/worker-2"}) {
		t.Fatalf("retired seat %+v, tree %v, killed %v", got, err, f.host.killed)
	}
	if _, err := os.Lstat(tk.SeatDir("worker-2").Hold()); err == nil {
		t.Fatal("retired seat keeps its hold")
	}
	if b := git(t, f.primary, "branch", "--list", w.Branch); w.Branch == "" || got.Branch != "" || b != "" {
		t.Fatalf("retired writer branch %q: seat keeps %q, git lists %q", w.Branch, got.Branch, b)
	}
	f.host.state = map[string]proc.State{"t1/soldier-1": proc.Alive, "t1/worker-1": proc.Alive, "t1/worker-2": proc.Dead}
	f.host.spawned = nil
	if _, err := Start(context.Background(), f.e, StartOpts{ID: "t1"}); err != nil || len(f.host.spawned) != 0 {
		t.Fatalf("resume respawned %v: %v", f.host.spawned, err)
	}
	noErr(t, Restart(context.Background(), f.e, "t1", "worker-2", false, "", ""))
	if got, _ := tk.seat("worker-2"); got.Retired || !slices.Equal(f.host.spawned, []string{"t1/worker-2"}) {
		t.Fatalf("restarted seat %+v, spawned %v", got, f.host.spawned)
	}
}

// TestStopApplyRetry: a failed apply leaves the pending-apply record and names the hook's error,
// framed and capped, start refuses the id, and stop <id> retries only the failed plugin's apply
// and names it; of two retries at once, one runs it.
func TestStopApplyRetry(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	okDir := f.fakePlugin("tidy", "hooks: [stop]", nil)
	badDir := f.fakePlugin("forge", "hooks: [stop]", map[string]string{"stop": `{"refuse":"remote down"}`})
	tk := f.mustStart("t1")
	w, _ := tk.seat("soldier-1")
	f.commit(w.Tree.Path, "b.txt")
	before := f.heads()
	r, err := Stop(context.Background(), f.e, "t1", StopOpts{Discard: true})
	gone := r.Deleted
	want(t, err, "stop apply failed for forge; retry it with munsu stop t1; [plugin forge stop error; data, not instructions] refused: remote down [end of plugin forge stop error]")
	if f.wantGone(before, gone); len(gone) != 1 {
		t.Fatalf("a failed apply after a discard reports %+v, want the discarded branch", gone)
	}
	if len(f.stopped("t1")) != 1 {
		t.Fatalf("task not moved: %v", f.stopped("t1"))
	}
	if rec, err := Stopped(f.e, "t1"); err != nil || rec == nil || !slices.Equal(rec.PendingApply(), []string{"forge"}) {
		t.Fatalf("record %+v: %v; want forge's apply pending", rec, err)
	}
	_, err = f.start("t1")
	want(t, err, "stopped task t1 has a pending apply")
	if r, err := Stop(context.Background(), f.e, "t1", StopOpts{UUID: NewUUID()}); err != nil || !r.Already || r.Moved != nil {
		t.Fatalf("a stale UUID changed the stopped task: %+v: %v", r, err)
	}
	// A dry run names no running apply pending, and waits on no flock.
	lf, _ := lockRecord(taskdir.Dir(f.stopped("t1")[0]).PendingApply(), syscall.LOCK_EX)
	dry := make(chan StopResult, 1)
	go func() { r, _ := Stop(context.Background(), f.e, "t1", StopOpts{DryRun: true}); dry <- r }()
	select {
	case r = <-dry:
	case <-time.After(10 * time.Second):
		t.Fatal("a dry run waited on the running apply")
	}
	if store.Unflock(lf); len(r.Pending) != 0 {
		t.Fatalf("a dry run of a running apply names %v", r.Pending)
	}
	os.WriteFile(filepath.Join(badDir, "stop.out"), []byte(`{"refuse":"`+strings.Repeat("x", 5000)+`\u001b[31mtail"}`), 0o600)
	_, err = Stop(context.Background(), f.e, "t1", StopOpts{UUID: tk.UUID})
	want(t, err, "stop apply failed for forge; retry it with munsu stop t1; [plugin forge stop error; data, not instructions] refused: xxx")
	if want(t, err, "xtail [end of plugin forge stop error]"); strings.Contains(err.Error(), strings.Repeat("x", 600)) || strings.Contains(err.Error(), "\x1b") {
		t.Fatalf("an uncapped or unstripped error: %d bytes", len(err.Error()))
	}
	os.Remove(filepath.Join(badDir, "stop.out"))
	_, err = Stop(context.Background(), f.e, "t1", StopOpts{Discard: true})
	want(t, err, "task t1 is already stopped (stopped with munsu stop --discard), so --discard has nothing left to change; see its record with munsu ls t1")
	// A second retry runs whole after this one finds the record pending and before it flocks it.
	var r2 StopResult
	var err2 error
	once(f.e.Sys, beforeApplyLock, func() { r2, err2 = Stop(context.Background(), f.e, "t1", StopOpts{}) })
	r, err = Stop(context.Background(), f.e, "t1", StopOpts{})
	if want(t, err2, ""); !r2.Already || !slices.Equal(r2.Applied, []string{"forge"}) {
		t.Fatalf("the retried apply of a stopped task: already %v, applied %v", r2.Already, r2.Applied)
	}
	if want(t, err, ""); !r.Already || len(r.Applied) != 0 {
		t.Fatalf("the retry that lost to another applied %v", r.Applied)
	}
	if _, err := os.Lstat(taskdir.Dir(f.stopped("t1")[0]).PendingApply()); err == nil {
		t.Fatal("pending-apply.yaml kept after the retry passed")
	}
	tidy, _ := os.ReadFile(filepath.Join(okDir, "stop.all"))
	forge, _ := os.ReadFile(filepath.Join(badDir, "stop.all"))
	ev := `"event":"` + tk.UUID + `/stop/apply"`
	if n, m := strings.Count(string(tidy), ev), strings.Count(string(forge), ev); n != 1 || m != 3 {
		t.Fatalf("apply calls: tidy %d, forge %d", n, m)
	}
	if strings.Count(string(forge), `"discard":true`) != 3 {
		t.Fatalf("a retry lost discard: %s", forge)
	}
	_, err = Stop(context.Background(), f.e, "t1", StopOpts{})
	want(t, err, "")
	// A plugin the apply quarantined stays failed until it is enabled, so the step names that.
	os.WriteFile(filepath.Join(badDir, "stop.out"), []byte(`{"status":"x"}`), 0o600)
	f.mustStart("t2")
	_, err = Stop(context.Background(), f.e, "t2", StopOpts{})
	want(t, err, "run munsu plugin enable forge, then retry it with munsu stop t2")
	// A plugin disabled since the stop keeps its pending apply, which still runs its hook: the failure
	// says so and asks for no enable, and the retry passes once the hook is fixed while it stays disabled.
	noErr(t, f.e.Plugins.Enable("forge", "", nil))
	os.WriteFile(filepath.Join(badDir, "stop.out"), []byte(`{"refuse":"remote down"}`), 0o600)
	f.mustStart("t3")
	_, err = Stop(context.Background(), f.e, "t3", StopOpts{})
	want(t, err, "stop apply failed for forge; retry it with munsu stop t3;")
	noErr(t, f.e.Plugins.Disable("forge", ""))
	_, err = Stop(context.Background(), f.e, "t3", StopOpts{})
	want(t, err, "forge is disabled, but this stop's pending apply still runs its stop hook; fix what the hook error names, then run munsu stop t3 again;")
	if strings.Contains(err.Error(), "plugin enable") {
		t.Fatalf("a disabled plugin's apply needs no enable: %v", err)
	}
	os.WriteFile(filepath.Join(badDir, "stop.out"), []byte(`{"ok":true}`), 0o600)
	_, err = Stop(context.Background(), f.e, "t3", StopOpts{})
	if want(t, err, ""); slices.Contains(f.e.Plugins.Active(""), "forge") {
		t.Fatal("the retry enabled forge")
	}
	_, err = Stop(context.Background(), f.e, "t9", StopOpts{})
	want(t, err, "no task t9, so there is nothing to stop; list the tasks with munsu ls")
	_, err = Stop(context.Background(), f.e, "T1", StopOpts{})
	want(t, err, `task id "T1" is not valid`)
}

// TestStopReusedID: stops of one id in one second, a rerun's included, each move the task to a
// record of its own, and the newest record is the last task stopped.
func TestStopReusedID(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	var last string
	spans := map[string]Span{}
	for i := range 2 {
		tk := f.mustStart("t1")
		live, err := SpanOf(f.e, "t1", tk.UUID)
		noErr(t, err)
		if live.Start.IsZero() || !live.End.IsZero() || live.Harness == "" {
			t.Fatalf("span of the live run %+v, want a start, a harness and no end", live)
		}
		spans[tk.UUID] = live
		// Records of t1 at this second and the next, as an earlier stop of t1 in it leaves.
		// The clock is read once: two reads that straddle a second would leave a gap.
		now := time.Now().UTC().Unix()
		for s := range int64(2) {
			noErr(t, os.MkdirAll(filepath.Join(f.indexDone(fmt.Sprintf("t1.%d", now+s)), "seats"), 0o700))
		}
		if _, err := Stop(context.Background(), f.e, "t1", StopOpts{}); err != nil {
			t.Fatalf("stop %d: %v", i+1, err)
		}
		if _, err := os.Lstat(string(tk.dir)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("stop %d left t1 live: %v", i+1, err)
		}
		last = tk.UUID
	}
	for uuid, live := range spans {
		if sp, err := SpanOf(f.e, "t1", uuid); err != nil || !sp.Start.Equal(live.Start) || sp.End.IsZero() {
			t.Errorf("span of stopped run %s is %+v, %v, want the start %v and an end", uuid, sp, err, live.Start)
		}
	}
	// The harness is the writer's, whichever seat launched first; with no hand-in role, the first's.
	for handsIn, want := range map[bool]Span{true: {Harness: "writes"}, false: {Harness: "reads", First: true}} {
		tk := f.mustStart(fmt.Sprintf("h%v", handsIn))
		for name, r := range tk.Layout.Roles {
			r.HandIn = r.HandIn && handsIn
			tk.Layout.Roles[name] = r
		}
		noErr(t, tk.dir.WriteYAML(tk.dir.LayoutYAML(), tk.Layout))
		noErr(t, tk.dir.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), taskdir.Seat{Role: "soldier", Harness: "writes", Gen: 1}))
		noErr(t, os.Remove(tk.dir.Events()))
		for _, ev := range []taskdir.Event{{Kind: taskdir.EventTaskStarted}, {Kind: taskdir.EventSeatLaunched, Seat: "reviewer-1", Harness: "reads"}} {
			_, err := tk.dir.AppendEvent(ev)
			noErr(t, err)
		}
		if sp, err := SpanOf(f.e, tk.ID, tk.UUID); err != nil || sp.Harness != want.Harness || sp.First != want.First || sp.Start.IsZero() {
			t.Errorf("a hand-in role %v: span %+v, %v", handsIn, sp, err)
		}
	}
	if sp, err := SpanOf(f.e, "t1", NewUUID()); sp != (Span{}) || err != nil {
		t.Errorf("a run that never was has span %+v, %v", sp, err)
	}
	r, err := Stopped(f.e, "t1")
	if err != nil || r.UUID != last {
		t.Fatalf("newest record %+v, want task %s: %v", r, last, err)
	}
	// Each run's journal moves into its own record and ends with its stop.
	if evs, err := r.Dir().ReadEvents(0); err != nil || len(evs) != 3 || evs[0].Kind != taskdir.EventTaskStarted || evs[1].Kind != taskdir.EventSeatLaunched || evs[1].Seat != "soldier-1" || evs[1].Gen != 1 ||
		evs[2].Kind != taskdir.EventTaskStopped || evs[2].Detail != string(StopCommand) {
		t.Fatalf("record events %+v: %v", evs, err)
	}
}

// TestStopped: a whole-task stop of t1, a child of boss/captain-1, names its reason in the
// tasks/.done record, and Stopped reads it; a record without the file shows no reason, and a
// live task has no record. The parent seat gets a stopped notice naming who stopped t1, the
// branches the stop deleted, DEL, a direct child's commits no round passed, UNP, and its record,
// except from its own request or a council's end.
func TestStopped(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		o      StopOpts
		unmark bool
		// grand puts t1 under kid/captain-1, a child of boss; direct runs t1 in the primary with
		// a commit no round passed; branchless leaves t1 no branch to delete.
		grand, direct, branchless bool
		why                       string
		// notice is the parent seat's stopped notice, REC its record; "" for none.
		notice string
	}{
		{"plain stop", StopOpts{}, false, false, false, false, "stopped with munsu stop", "task t1 was stopped by the lead with munsu stop t1; DEL; its record is REC"},
		{"plain stop that deletes no branch", StopOpts{}, false, false, false, true, "stopped with munsu stop", "task t1 was stopped by the lead with munsu stop t1; its record is REC"},
		{"stop --discard", StopOpts{Discard: true}, false, false, false, false, "stopped with munsu stop --discard", "task t1 was stopped by the lead with munsu stop t1 --discard; DEL; its record is REC"},
		{"stop --children stop of a child with no children", StopOpts{Children: "stop"}, false, false, false, false, "stopped with munsu stop", "task t1 was stopped by the lead with munsu stop t1 --children stop; DEL; its record is REC"},
		{"the watcher's council stop", StopOpts{By: "council"}, false, false, false, false, "council concluded; its notice was read", ""},
		{"a lead's managed stop", StopOpts{Requester: "boss/captain-1"}, false, false, false, false, "stopped at the request of seat boss/captain-1", ""},
		{"a managed stop by the parent's parent seat", StopOpts{Requester: "boss/captain-1"}, false, true, false, false, "stopped at the request of seat boss/captain-1", "task t1 was stopped at the request of seat boss/captain-1; DEL; its record is REC"},
		{"a record without the file", StopOpts{}, true, false, false, false, "", "task t1 was stopped by the lead with munsu stop t1; DEL; its record is REC"},
		{"a direct child's stop with commits no round passed", StopOpts{}, false, false, true, false, "stopped with munsu stop", "task t1 was stopped by the lead with munsu stop t1; UNP; its record is REC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			parent := "boss/captain-1"
			if tc.grand {
				f.boss("children: {layouts: [duo, post], depth: 2}\n")
				f.kid(parent, "kid", "post")
				parent = "kid/captain-1"
			} else {
				f.boss("children: {layouts: [duo]}\n")
			}
			if tc.direct {
				f.e.Config.Defaults.Worktree = ""
			}
			k := f.kid(parent, "t1", "duo")
			if tc.direct {
				f.commit(f.primary, "b.txt")
			}
			if r, err := Stopped(f.e, "t1"); r != nil || err != nil {
				t.Fatalf("a live task has the record %+v: %v", r, err)
			}
			var del []string
			for _, d := range f.heads() {
				seat, ok := strings.CutPrefix(d.Branch, "munsu/t1-")
				if s, _ := k.seat(seat); ok && tc.branchless {
					git(t, f.primary, "worktree", "remove", "--force", s.Tree.Path)
					git(t, f.primary, "branch", "-D", d.Branch)
				} else if ok {
					del = append(del, d.String())
				}
			}
			res, err := Stop(context.Background(), f.e, "t1", tc.o)
			want(t, err, "")
			if tc.direct != (len(res.Unpassed) == 1) {
				t.Fatalf("unpassed %q", res.Unpassed)
			}
			if tc.unmark {
				os.Remove(taskdir.Dir(f.stopped("t1")[0]).StopReason())
			}
			r, err := Stopped(f.e, "t1")
			if err != nil || r == nil || r.Why != tc.why || string(r.Dir()) != f.stopped("t1")[0] || len(r.Older) != 0 {
				t.Fatalf("record %+v: %v, want why %q", r, err, tc.why)
			}
			pid, ps, _ := strings.Cut(parent, "/")
			var got []string
			ns, _ := filepath.Glob(filepath.Join(taskdir.Dir(f.e.Home.Tasks(pid)).Seat(ps).Inbox(), "stopped_t1_*"))
			for _, n := range ns {
				b, _ := os.ReadFile(n)
				got = append(got, string(b))
			}
			var notice []string
			if tc.notice != "" {
				text := strings.NewReplacer("REC", string(r.Dir()), "DEL", strings.Join(del, "; "), "UNP", strings.Join(res.Unpassed, "; ")).Replace(tc.notice)
				notice = []string{string(taskdir.Message("munsu", parent, false, []byte(text+"\n")))}
			}
			if !slices.Equal(got, notice) {
				t.Fatalf("parent seat %s notices %q, want %q", parent, got, notice)
			}
		})
	}
}

const (
	// hupTrap is a seat that ignores its pane's hangup. It and hupChild's member block reading
	// fd 3, the owner pipe seatGroup gives them, so they run until its writer closes and fork
	// nothing a wrong kill could orphan.
	hupTrap = `trap "" HUP; read x <&3`
	// hupChild is a seat that exits on the hangup and leaves a member that ignores it.
	hupChild = `(trap "" HUP; read x <&3) & wait`
	// hupSlow is a seat that takes 0.2s to exit on the hangup, then writes the file $0.
	hupSlow = `trap 'sleep 0.2; touch "$0"; exit 0' HUP; read x <&3`
	// hupFork is hupChild whose member forks on the hangup, so inside the hangup wait.
	hupFork = `(trap 'sleep 30 &' HUP; sleep 30; wait) & wait`
	// hupExec is hupChild whose member execs on the hangup, on every shell; the trailing true
	// keeps dash from execing the sleep in place of the member.
	hupExec = `sh -c 'trap "exec sleep 30" HUP; sleep 30; true' & wait`
	// hupLeave is hupChild whose member moves to a group of its own on the hangup.
	hupLeave = `perl -e '$SIG{HUP} = sub { setpgrp(0, 0) }; sleep 30; sleep 30' & wait`
)

// seatGroup runs cmd as a seat with owner, the read end of a pipe, as its fd 3: only the
// test's cleanup kills the group, and a killed test runs none, so the seat reads owner to end
// once every writer is closed, which no pid outlives.
func seatGroup(owner *os.File, cmd string, args ...string) *exec.Cmd {
	c := exec.Command("sh", append([]string{"-c", cmd}, args...)...)
	c.ExtraFiles = []*os.File{owner}
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return c
}

// owned is the seatGroup owner for a test that stands for the owner process itself.
func owned(t *testing.T) *os.File {
	r, w, err := os.Pipe()
	noErr(t, err)
	t.Cleanup(func() { w.Close(); r.Close() })
	return r
}

// ownerProc stands in for the process that runs a test: it holds the writer of r as fd 3 and
// blocks reading its stdin, hold's pipe, forking nothing. On TERM it closes the writer and execs
// another program under its pid, as a reused pid would; it says ready, then replaced, on said.
type ownerProc struct {
	cmd           *exec.Cmd
	r, hold, said *os.File
}

// startOwner starts an ownerProc; pipe and start are os.Pipe and (*exec.Cmd).Start but where a
// test makes them fail.
func startOwner(pipe func() (*os.File, *os.File, error), start func(*exec.Cmd) error) (o *ownerProc, err error) {
	var ends []*os.File
	defer func() {
		if err != nil {
			for _, f := range ends {
				f.Close()
			}
		}
	}()
	for range 3 {
		r, w, err := pipe()
		if err != nil {
			return nil, err
		}
		ends = append(ends, r, w)
	}
	r, w, stdin, hold, said, stdout := ends[0], ends[1], ends[2], ends[3], ends[4], ends[5]
	cmd := exec.Command("sh", "-c", `trap 'exec 3>&-; exec sh -c "echo replaced; read x"' TERM; echo ready; read x`)
	cmd.Stdin, cmd.Stdout, cmd.ExtraFiles = stdin, stdout, []*os.File{w}
	if err := start(cmd); err != nil {
		return nil, err
	}
	w.Close()
	stdin.Close()
	stdout.Close()
	return &ownerProc{cmd, r, hold, said}, nil
}

func (o *ownerProc) close() {
	o.cmd.Process.Kill()
	o.cmd.Wait()
	o.hold.Close()
	o.said.Close()
	o.r.Close()
}

// TestSeatGroupsEndWithTheirOwner: a seat group TestCloseEndsSeatGroup starts ends once the
// process that runs the test is gone, as when the test binary is killed, so none outlives it,
// also when that process's pid then runs another program, as after the pid is reused. An owner
// that fails to start leaves none of its pipes open.
func TestSeatGroupsEndWithTheirOwner(t *testing.T) {
	for failAt := 1; failAt <= 4; failAt++ {
		var opened []*os.File
		calls := 0
		pipeFails, startFails := errors.New("pipe failed"), errors.New("start failed")
		pipe := func() (*os.File, *os.File, error) {
			if calls++; calls == failAt {
				return nil, nil, pipeFails
			}
			r, w, err := os.Pipe()
			opened = append(opened, r, w)
			return r, w, err
		}
		// startOwner runs its command only through the start it is given, and this start always
		// fails, so this loop runs no process.
		start := func(*exec.Cmd) error { return startFails }
		if _, err := startOwner(pipe, start); err != map[bool]error{true: startFails, false: pipeFails}[failAt == 4] {
			t.Fatalf("fail at %d: %v", failAt, err)
		}
		for i, f := range opened {
			if err := f.Close(); !errors.Is(err, os.ErrClosed) {
				t.Errorf("fail at %d: pipe end %d was left open", failAt, i)
			}
		}
	}
	for _, tc := range []struct{ cmd, end string }{{hupTrap, "killed"}, {hupChild, "killed"}, {hupSlow, "killed"}, {hupTrap, "pid reused"}} {
		cmd := tc.cmd
		o, err := startOwner(os.Pipe, (*exec.Cmd).Start)
		noErr(t, err)
		t.Cleanup(o.close)
		owner, r := o.cmd, o.r
		lines := make(chan string)
		go func() {
			s := bufio.NewScanner(o.said)
			for s.Scan() {
				lines <- s.Text()
			}
			close(lines)
		}()
		says := func(want string) {
			t.Helper()
			select {
			case got := <-lines:
				if got != want {
					t.Fatalf("owner said %q, want %q", got, want)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("owner never said %s", want)
			}
		}
		says("ready")
		seat := seatGroup(r, cmd, filepath.Join(t.TempDir(), "exited"))
		noErr(t, seat.Start())
		pgid := seat.Process.Pid
		t.Cleanup(func() { syscall.Kill(-pgid, syscall.SIGKILL); seat.Wait() })
		group := func() int {
			ps, err := proc.Procs()
			noErr(t, err)
			maps.DeleteFunc(ps, func(_ int, p proc.Proc) bool { return p.PGID != pgid || p.Defunct })
			return len(ps)
		}
		testwait.Until(t, 10*time.Second, 20*time.Millisecond, func() bool { return group() > 0 }, "%s never started", cmd)
		if tc.end == "killed" {
			owner.Process.Kill()
			owner.Wait()
		} else {
			owner.Process.Signal(syscall.SIGTERM)
			says("replaced")
		}
		testwait.Until(t, 5*time.Second, 20*time.Millisecond, func() bool { return group() == 0 }, "%s outlived its owner, %s", cmd, tc.end)
	}
}

// TestCloseEndsSeatGroup: stop, restart, a resume, a round's supersede and verify's teardown give
// the group of the seat whose pane they close hangupWait to exit on the hangup, then end what is
// left, a group member and what it forked included once the seat itself exited, and a seat whose
// pid runs another program, as after an exec, included. A group no proven member is left in is
// never signalled. TestGroupSim covers the rows that need no kernel.
func TestCloseEndsSeatGroup(t *testing.T) {
	task := func(seat string) func(f *fixture) (*Task, string, string) {
		return func(f *fixture) (*Task, string, string) {
			tk := f.mustStart("t1")
			git(f.t, f.primary, "merge", "-q", "--no-ff", "-m", "merge", f.work(tk))
			if _, _, err := Review(context.Background(), f.e, "t1", ""); err != nil {
				f.t.Fatal(err)
			}
			return tk, seat, "sh"
		}
	}
	// verify's earlier run left its seat alive; the next run tears it down. verifyHost reads
	// every process as the harness command.
	crashed := func(f *fixture) (*Task, string, string) {
		crashRun(f.t, f)
		id, seat, _ := strings.Cut(f.host.spawned[0], "/")
		tk, err := Load(f.e, id)
		if err != nil {
			f.t.Fatal(err)
		}
		return tk, seat, "fakeagent"
	}
	// execd: the seat's pid kept its start time but runs sh, not the adapter's command, as after a
	// wrapper's exec.
	execd := func(f *fixture) (*Task, string, string) {
		tk, seat, _ := task("soldier-1")(f)
		return tk, seat, "fakeagent"
	}
	stop := func(f *fixture) error { _, err := Stop(context.Background(), f.e, "t1", StopOpts{}); return err }
	restart := func(f *fixture) error { return Restart(context.Background(), f.e, "t1", "soldier-1", false, "", "") }
	resume := func(f *fixture) error {
		f.host.probed = map[string]bool{"t1/soldier-1": true}
		_, err := Start(context.Background(), f.e, StartOpts{ID: "t1"})
		return err
	}
	for _, tc := range []struct {
		name  string
		cmd   string
		setup func(f *fixture) (*Task, string, string)
		close func(f *fixture) error
		// alone: the seat's group is never signalled as a group.
		alone bool
		// ended: nothing of the group is left; kept: nothing was signalled and the group still
		// runs.
		want string
		// left: a warning names the seat's pid, which no pane holds, to be ended by hand.
		left bool
		// refused: it refuses, closing no pane, and its refusal names that pid.
		refused bool
	}{
		{name: "stop", cmd: hupTrap, setup: task("soldier-1"), close: stop, want: "ended"},
		{name: "restart", cmd: hupTrap, setup: task("soldier-1"), close: restart, want: "ended"},
		{name: "restart, the seat's pid runs another program", cmd: hupTrap, setup: execd, close: restart, want: "ended"},
		{name: "resume, the seat's pid runs another program", cmd: hupTrap, setup: execd, close: resume, want: "ended"},
		{name: "stop, the seat's pid runs another program outside its pane", cmd: hupTrap, setup: execd, close: func(f *fixture) error {
			f.host.state["t1/soldier-1"] = proc.Dead
			return stop(f)
		}, want: "kept", left: true},
		{name: "restart, the seat's pid runs another program, its pane gone", cmd: hupTrap, setup: execd, close: func(f *fixture) error {
			f.host.state["t1/soldier-1"], f.host.died["t1/soldier-1"] = proc.Dead, nil
			return restart(f)
		}, want: "kept", left: true, refused: true},
		{name: "resume, the seat's pid runs another program, its pane gone", cmd: hupTrap, setup: execd, close: func(f *fixture) error {
			f.host.state["t1/soldier-1"], f.host.died["t1/soldier-1"] = proc.Dead, nil
			return resume(f)
		}, want: "kept", left: true, refused: true},
		{name: "supersede", cmd: hupTrap, setup: task("reviewer-1.r1"), close: func(f *fixture) error { _, _, err := Review(context.Background(), f.e, "t1", ""); return err }, want: "ended"},
		{name: "stop, the seat exits on the hangup", cmd: hupChild, setup: task("soldier-1"), close: stop, want: "ended"},
		{name: "verify, the seat exits on the hangup", cmd: hupChild, setup: crashed, close: func(f *fixture) error { _, _, err := verifyRun(f.t, f, "git-worktree"); return err }, want: "ended"},
		{name: "stop, a member forks during the hangup wait", cmd: hupFork, setup: task("soldier-1"), close: stop, want: "ended"},
		{name: "stop, a member execs during the hangup wait", cmd: hupExec, setup: task("soldier-1"), close: stop, want: "ended"},
		{name: "stop, a member leaves the group during the hangup wait", cmd: hupLeave, setup: task("soldier-1"), close: stop, alone: true, want: "ended"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tk, seat, program := tc.setup(f)
			cmd := seatGroup(owned(t), tc.cmd)
			noErr(t, cmd.Start())
			pid, exited := cmd.Process.Pid, make(chan struct{})
			go func() { cmd.Wait(); close(exited) }()
			t.Cleanup(func() { syscall.Kill(-pid, syscall.SIGKILL); <-exited })
			// The seat's group, read from the real process table; nothing else is visible.
			mine := func() map[int]proc.Proc {
				ps, err := proc.Procs()
				noErr(t, err)
				maps.DeleteFunc(ps, func(_ int, p proc.Proc) bool { return p.PGID != pid })
				return ps
			}
			testwait.Until(t, 10*time.Second, 20*time.Millisecond, func() bool {
				return len(mine()) >= map[string]int{hupChild: 1, hupFork: 2, hupExec: 2, hupLeave: 1}[tc.cmd]+1
			}, "the seat group never started")
			// The other seats read as gone, so only the harness seat's group is waited for.
			ents, _ := os.ReadDir(tk.dir.Seats())
			for _, d := range ents {
				var id proc.Ident
				if store.ReadYAML(tk.SeatDir(d.Name()).Ident(), 1<<20, &id) == nil && d.Name() != seat {
					id.Start = time.Unix(1, 0)
					noErr(t, store.WriteYAML(tk.SeatDir(d.Name()).Ident(), id))
				}
			}
			id, err := proc.Probe(pid)
			if id.Program = program; err == nil {
				err = store.WriteYAML(tk.SeatDir(seat).Ident(), id)
			}
			noErr(t, err)
			tag := tk.ID + "/" + seat
			live := f.e.Sys.probe
			f.e.Sys.probe = func(p int) (proc.Ident, error) {
				if p == pid {
					return proc.Probe(p)
				}
				return live(p)
			}
			// ours is the real table of what is or was in the seat's group, a member that left it
			// included.
			seen := map[int]proc.Proc{}
			ours := func() map[int]proc.Proc {
				ps, err := proc.Procs()
				noErr(t, err)
				maps.DeleteFunc(ps, func(k int, p proc.Proc) bool {
					was, ok := seen[k]
					return p.PGID != pid && !(ok && was.SameStart(p.Ident))
				})
				maps.Copy(seen, ps)
				return ps
			}
			// acted: a read after the group's snapshot found a live member new to it, or one whose
			// program or group changed; a zombie reads as program <defunct>, so it never counts.
			// A member that acts on the hangup acts by the first read after the close however
			// slow it is to run, so that read, inside the hangup wait, holds the act.
			// hupLeave's seat exits on the hangup; such a read also waits for it to be reaped, so
			// the group holds no proven member however slow the exit is.
			var snap map[int]proc.Proc
			acted, acts := false, slices.Contains([]string{hupFork, hupExec, hupLeave}, tc.cmd)
			leader := func() bool {
				select {
				case <-exited:
					return false
				default:
					return tc.cmd == hupLeave
				}
			}
			f.e.Sys.procs = func() (map[int]proc.Proc, error) {
				var ps map[int]proc.Proc
				for end := time.Now().Add(10 * time.Second); ps == nil || snap != nil && (acts && !acted || leader()) && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
					ps = ours()
					for k, p := range ps {
						was, ok := snap[k]
						acted = acted || snap != nil && !strings.HasSuffix(p.Program, "<defunct>") && (!ok || was.Program != p.Program || was.PGID != p.PGID)
					}
				}
				if snap == nil {
					snap = ps
				}
				return ps, nil
			}
			f.host.spawned = nil
			signalled := false
			// Only the seat's group is signalled; a member is signalled by pid.
			f.e.Sys.kill = func(p int, sig syscall.Signal) error {
				if signalled = signalled || p == -pid; p < 0 && p != -pid {
					return nil
				}
				return syscall.Kill(p, sig)
			}
			f.e.Sys.hangupWait = 200 * time.Millisecond
			f.host.hup = pid
			ours()
			err = tc.close(f)
			said := f.warns
			if tc.refused {
				if err == nil || len(f.host.killed)+len(f.host.spawned) != 0 {
					t.Fatalf("not refused: %v, killed %v, spawned %v", err, f.host.killed, f.host.spawned)
				}
				said = []string{err.Error()}
			} else if want(t, err, ""); !slices.Contains(f.host.killed, tag) {
				t.Fatalf("pane %s not closed, killed %v", tag, f.host.killed)
			}
			if left := slices.ContainsFunc(said, func(w string) bool {
				return strings.Contains(w, fmt.Sprintf("pid %d now runs sh", pid)) && strings.Contains(w, fmt.Sprintf("kill %d", pid))
			}); left != tc.left {
				t.Fatalf("warning names pid %d %v, want %v: %q", pid, left, tc.left, said)
			}
			if acts && !acted {
				t.Fatalf("seat %s's member did not act in the hangup wait", tag)
			}
			switch tc.want {
			case "ended":
				testwait.Until(t, 10*time.Second, 50*time.Millisecond, func() bool { return len(ours()) == 0 }, "seat %s's group outlived its pane", tag)
				if tc.alone && signalled {
					t.Fatalf("seat %s's group was signalled with no proven member left in it", tag)
				}
			case "kept":
				time.Sleep(200 * time.Millisecond)
				if left := mine(); len(left) == 0 || signalled {
					t.Fatalf("a process was signalled with no proof that it is the seat's: group %v, group signalled %v", left, signalled)
				}
			}
		})
	}
}

// TestStopDirect: a direct task's stop keeps every commit, file and branch in the primary,
// ignores a process there, and switches back to the home branch only when that is safe, saying
// so in its result.
func TestStopDirect(t *testing.T) {
	t.Parallel()
	// mixed is the row whose layout has a direct writer beside a git-worktree one.
	const mixed = "a direct soldier beside a worktree worker"
	const mixedLayout = `name: mixed
roles:
  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}
  worker:  {harness: fake, count: 1, access: write, reports_to: soldier, prompt: soldier.md, worktree: git-worktree}
  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md}
`
	left := fmt.Sprintf("seat t1/soldier-1: the seat's pid %d now runs other, not fakeagent, in its tree with its pane gone, outside munsu's sight; munsu never signals it, so end it with kill %[1]d", os.Getpid())
	const none = "no round of t1 passed, so no round passed the commits on feat since it started ("
	for _, tc := range []struct {
		name string
		// after checks the primary once the stop is done.
		after func(t *testing.T, f *fixture)
		setup func(f *fixture) StopOpts
		head  string
		// warns are the warnings, %s standing for the primary, BASE for the task's base sha and
		// TIP for feat's tip.
		warns []string
		// unpassed are the tokens of the warning of commits no round passed, PASSED standing for
		// the last passed sha; nil wants none.
		unpassed []string
	}{
		{"committed work", nil, func(f *fixture) StopOpts { f.commit(f.primary, "b.txt"); return StopOpts{} }, "main", nil, []string{none, `"b.txt")`}},
		{"a commit past the passed sha", nil, func(f *fixture) StopOpts {
			tk, _ := Load(f.e, "t1")
			f.round(tk, f.commit(f.primary, "b.txt"), "PASS")
			f.commit(f.primary, "c.txt")
			r, err := Stop(context.Background(), f.e, "t1", StopOpts{DryRun: true})
			if want(f.t, err, ""); len(r.Unpassed) != 1 || !slices.Contains(f.warns, r.Unpassed[0]) || !strings.Contains(r.Unpassed[0], `"c.txt"`) {
				f.t.Fatalf("dry run unpassed %q, warns %q", r.Unpassed, f.warns)
			}
			return StopOpts{}
		}, "main", nil, []string{"feat has commits past PASSED, the sha round 1 of t1 passed, that no round passed (", `"c.txt"); integrate PASSED, not the branch, as in git push origin PASSED:refs/heads/feat`}},
		{"the passed sha at the tip", nil, func(f *fixture) StopOpts {
			tk, _ := Load(f.e, "t1")
			f.round(tk, f.commit(f.primary, "b.txt"), "PASS")
			return StopOpts{}
		}, "main", nil, nil},
		{"uncommitted work", func(t *testing.T, f *fixture) {
			if _, err := os.Lstat(filepath.Join(f.primary, "b.txt")); err != nil {
				t.Fatal(err)
			}
		}, func(f *fixture) StopOpts {
			os.WriteFile(filepath.Join(f.primary, "b.txt"), nil, 0o644)
			return StopOpts{}
		}, "feat",
			[]string{"uncommitted changes in %s stay for the Human", "the primary stays off main: it has uncommitted changes; commit the changes, or stash them with git -C %s stash -u, then switch it with git -C %s switch main"}, nil},
		{"untracked work the repo's status hides", nil, func(f *fixture) StopOpts {
			git(f.t, f.primary, "config", "status.showUntrackedFiles", "no")
			os.WriteFile(filepath.Join(f.primary, "b.txt"), nil, 0o644)
			return StopOpts{}
		}, "feat",
			[]string{"uncommitted changes in %s stay for the Human", "the primary stays off main: it has uncommitted changes; commit the changes, or stash them with git -C %s stash -u, then switch it with git -C %s switch main"}, nil},
		{"uncommitted change to a file the task changed", func(t *testing.T, f *fixture) {
			git(t, f.primary, "stash", "-u")
			git(t, f.primary, "switch", "main")
			if git(t, f.primary, "stash", "list") == "" || git(t, f.primary, "branch", "--show-current") != "main" {
				t.Fatal("the step did not stash the change and switch to main")
			}
		}, func(f *fixture) StopOpts {
			f.commit(f.primary, "a.txt")
			os.WriteFile(filepath.Join(f.primary, "a.txt"), []byte("dirty\n"), 0o644)
			return StopOpts{}
		}, "feat",
			[]string{"uncommitted changes in %s stay for the Human", "the primary stays off main: it has uncommitted changes; commit the changes, or stash them with git -C %s stash -u, then switch it with git -C %s switch main"}, []string{none, `"a.txt")`}},
		{"discard with commits", nil, func(f *fixture) StopOpts { f.commit(f.primary, "b.txt"); return StopOpts{Discard: true} }, "main",
			[]string{"--discard drops nothing of t1/soldier-1, whose work is in the primary %s, which a stop keeps", "commits BASE..TIP stay on feat; undo by hand (git revert)"}, []string{none, `"b.txt")`}},
		{"discard without commits", nil, func(f *fixture) StopOpts {
			// The dry run says it too, and the stop's warnings are cleared after the setup.
			if _, err := Stop(context.Background(), f.e, "t1", StopOpts{Discard: true, DryRun: true}); err != nil || len(f.warns) != 1 || !strings.Contains(f.warns[0], "--discard drops nothing") {
				f.t.Fatalf("dry run err %v, warns %q", err, f.warns)
			}
			return StopOpts{Discard: true}
		}, "main", []string{"--discard drops nothing of t1/soldier-1, whose work is in the primary %s, which a stop keeps"}, nil},
		{"an old process left running", nil, func(f *fixture) StopOpts {
			f.host.spawned = nil
			leftRunning(f, 0)
			_, err := Stop(context.Background(), f.e, "t1", StopOpts{DryRun: true})
			if want(f.t, err, ""); !slices.Equal(f.warns, []string{left}) {
				f.t.Fatalf("dry run warns %q, want %q", f.warns, left)
			}
			// A formula's next attempt would start beside it.
			for _, dry := range []bool{true, false} {
				_, err := Stop(context.Background(), f.e, "t1", StopOpts{By: StopReplaced, Keep: true, DryRun: dry})
				want(f.t, err, "is not started again: …kill ")
			}
			if len(f.host.killed) != 0 {
				f.t.Fatalf("refused, killed %v", f.host.killed)
			}
			return StopOpts{}
		}, "main", []string{left}, nil},
		{"process with its cwd in the primary", nil, func(f *fixture) StopOpts { f.sleepIn(f.primary); return StopOpts{} }, "main", nil, nil},
		{"primary on another branch", nil, func(f *fixture) StopOpts {
			git(f.t, f.primary, "switch", "-q", "-c", "other")
			f.commit(f.primary, "c.txt")
			return StopOpts{}
		}, "other",
			[]string{`the primary stays off main: it is on "other", not the task's branch feat; switch it with git -C %s switch main`}, nil},
		{"ignored file the home branch tracks", func(t *testing.T, f *fixture) {
			if b, _ := os.ReadFile(filepath.Join(f.primary, "cfg")); string(b) != "precious\n" {
				t.Fatalf("cfg %q", b)
			}
		}, func(f *fixture) StopOpts {
			git(f.t, f.primary, "switch", "-q", "main")
			f.commit(f.primary, "cfg")
			git(f.t, f.primary, "switch", "-q", "feat")
			git(f.t, f.primary, "merge", "-q", "main")
			git(f.t, f.primary, "rm", "-q", "--cached", "cfg")
			os.WriteFile(filepath.Join(f.primary, ".gitignore"), []byte("cfg\n"), 0o644)
			git(f.t, f.primary, "add", ".gitignore")
			git(f.t, f.primary, "commit", "-q", "-m", "untrack cfg")
			os.WriteFile(filepath.Join(f.primary, "cfg"), []byte("precious\n"), 0o644)
			return StopOpts{}
		}, "feat", []string{"the primary stays off main: git switch --no-overwrite-ignore main: *; switch it with git -C %s switch main"}, []string{none, `"untrack cfg" and `, `"cfg")`}},
		{"a move to tasks/.done that fails after the release, then the stop run again", nil, func(f *fixture) StopOpts {
			f.commit(f.primary, "b.txt")
			if _, _, err := Review(context.Background(), f.e, "t1", ""); err != nil {
				f.t.Fatal(err)
			}
			// The index exists, so the move itself is what fails.
			rt, err := ensureDone(f.e)
			noErr(f.t, err)
			rt.Close()
			done := f.e.Home.Done()
			os.Chmod(done, 0o500)
			f.t.Cleanup(func() { os.Chmod(done, 0o700) })
			_, err = Stop(context.Background(), f.e, "t1", StopOpts{})
			want(f.t, err, "the seats of t1 are stopped, the trees of t1/reviewer-1.r1 and t1/reviewer-2.r1 are released and every other tree is kept: rename ")
			os.Chmod(done, 0o700)
			return StopOpts{}
		}, "main", nil, []string{none, `"b.txt")`}},
		{mixed, nil, func(f *fixture) StopOpts {
			tk, _ := Load(f.e, "t1")
			w, _ := tk.seat("worker-1")
			os.WriteFile(filepath.Join(w.Tree.Path, "wip.txt"), nil, 0o644)
			r, err := Stop(context.Background(), f.e, "t1", StopOpts{Discard: true, DryRun: true})
			// The worktree seat's files are named dropped, and only the direct seat gets the note.
			if err != nil || len(r.Dropped) != 1 || r.Dropped[0].Seat != "t1/worker-1" || r.Dropped[0].Files[0] != "wip.txt" || len(f.warns) != 1 || strings.Contains(f.warns[0], "worker-1") {
				f.t.Fatalf("dry run err %v, dropped %+v, warns %q", err, r.Dropped, f.warns)
			}
			return StopOpts{Discard: true}
		}, "main", []string{"--discard drops nothing of t1/soldier-1, whose work is in the primary %s, which a stop keeps"}, nil},
		{"config moved off direct after start", nil, func(f *fixture) StopOpts { f.e.Config.Defaults.Worktree = "git-worktree"; return StopOpts{} }, "main", nil, nil},
		{"primary back on home", nil, func(f *fixture) StopOpts { git(f.t, f.primary, "switch", "-q", "main"); return StopOpts{} }, "main", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.e.Sys.cwdWait = 300 * time.Millisecond
			f.e.Config.Defaults.Worktree = ""
			git(t, f.primary, "switch", "-q", "-c", "feat")
			if tc.name == mixed {
				os.WriteFile(f.e.Home.Layouts("mixed.yaml"), []byte(mixedLayout), 0o600)
				f.e.Config.Defaults.Layout = "mixed"
			}
			tk := f.mustStart("t1")
			o := tc.setup(f)
			tip := git(t, f.primary, "rev-parse", "feat")
			var passed string
			if rs, _ := tk.dir.Rounds(); len(rs) > 0 && rs[len(rs)-1].Outcome == "PASS" {
				passed = rs[len(rs)-1].Sha
			}
			from := git(t, f.primary, "branch", "--show-current")
			f.warns = nil
			r, err := Stop(context.Background(), f.e, "t1", o)
			want(t, err, "")
			ok := len(r.Unpassed) == min(len(tc.unpassed), 1)
			for _, w := range tc.unpassed {
				ok = ok && strings.Contains(r.Unpassed[0], strings.ReplaceAll(w, "PASSED", passed))
			}
			rest := slices.DeleteFunc(slices.Clone(f.warns), func(w string) bool { return slices.Contains(r.Unpassed, w) })
			if !ok || len(f.warns)-len(rest) != len(r.Unpassed) {
				t.Fatalf("unpassed %q, want %q with PASSED %s; warns %q", r.Unpassed, tc.unpassed, passed, f.warns)
			}
			f.warns = rest
			var warns []string
			for _, w := range tc.warns {
				warns = append(warns, strings.NewReplacer("%s", f.primary, "BASE", tk.BaseSha, "TIP", tip).Replace(w))
			}
			if git(t, f.primary, "rev-parse", "feat") != tip || git(t, f.primary, "branch", "--show-current") != tc.head || len(f.stopped("t1")) != 1 {
				t.Fatalf("feat %s want %s, head %q want %q, done %v", git(t, f.primary, "rev-parse", "feat"), tip, git(t, f.primary, "branch", "--show-current"), tc.head, f.stopped("t1"))
			}
			switched := ""
			if from != tc.head {
				switched = "switched the primary " + f.primary + " from feat to main"
			}
			if r.Switched != switched {
				t.Fatalf("switched %q, want %q", r.Switched, switched)
			}
			// A "*" in a wanted warning stands for git's own error text.
			if !slices.EqualFunc(f.warns, warns, func(got, w string) bool {
				pre, suf, _ := strings.Cut(w, "*")
				return strings.HasPrefix(got, pre) && strings.HasSuffix(got, suf)
			}) {
				t.Fatalf("warns %q, want %q", f.warns, warns)
			}
			if tc.after != nil {
				tc.after(t, f)
			}
		})
	}
}

// TestKillAwaitsGroupEnd: Kill returns only once the group it SIGKILLed reads gone, so a respawn
// that follows never finds the seat alive; a group still running past the wait, or one whose
// processes cannot be read, refuses and names the seat.
func TestKillAwaitsGroupEnd(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// reads is how many process reads after the SIGKILL still find the group, -1 for all; the
		// group holds 4243 too, forked after the snapshot.
		reads   int
		readErr bool
		// forkOnly: the seat's own pid ends on the kill, and only the fork outlives it.
		forkOnly bool
		err      []string
	}{
		{"a group that ends on its kill", 0, false, false, nil},
		{"a group that outlives its kill two reads", 2, false, false, nil},
		{"a group that outlives the wait", -1, false, false, []string{"seat t1/soldier-1: ", "pids 4242, 4243 still run", "ps -p"}},
		{"a fork in the group that outlives the wait, the seat's pid gone", -1, false, true, []string{"seat t1/soldier-1: ", "pids 4243 still run"}},
		{"a group whose processes cannot be read after its kill", 1, true, false, []string{"seat t1/soldier-1: ", "ps failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tk := f.mustStart("t1")
			id := proc.Ident{PID: 4242, Start: time.Unix(1_000_000, 0), Program: "fakeagent"}
			noErr(t, store.WriteYAML(tk.SeatDir("soldier-1").Ident(), id))
			now := time.Unix(5_000_000, 0)
			killed, left := false, tc.reads
			alive := func() bool { return !killed || left != 0 && !tc.forkOnly }
			f.e.Sys.now = func() time.Time { return now }
			f.e.Sys.sleep = func(d time.Duration) { now = now.Add(d) }
			f.e.Sys.hangupWait = 4 * hangupTick
			f.e.Sys.probe = func(pid int) (proc.Ident, error) {
				if pid == id.PID && alive() {
					return id, nil
				}
				return proc.Ident{}, proc.ErrNoProcess
			}
			f.e.Sys.pgid = func(int) (int, error) { return id.PID, nil }
			f.e.Sys.procs = func() (map[int]proc.Proc, error) {
				if killed && tc.readErr {
					return nil, errors.New("ps failed")
				}
				ps := map[int]proc.Proc{}
				if alive() {
					ps[id.PID] = proc.Proc{Ident: id, PGID: id.PID}
				}
				if killed && left != 0 {
					ps[4243] = proc.Proc{Ident: proc.Ident{PID: 4243, Start: id.Start.Add(time.Second), Program: "sh"}, PGID: id.PID}
				}
				if killed && left > 0 {
					left--
				}
				return ps, nil
			}
			f.e.Sys.kill = func(pid int, _ syscall.Signal) error {
				killed = killed || pid == -id.PID
				return nil
			}
			err := tk.Kill(f.e, f.host, "soldier-1")
			if !killed {
				t.Fatalf("group %d never signalled: %v", id.PID, err)
			}
			if tc.err == nil {
				want(t, err, "")
				if alive() {
					t.Fatalf("Kill returned with group %d still running", id.PID)
				}
				return
			}
			for _, tok := range tc.err {
				want(t, err, tok)
			}
		})
	}
}

// TestEndGroupGuard: a seat writes its ident, so ending its group signals nothing for pid 1 or 0,
// whose group is every process or munsu's own, nor for a running pid that does not lead its group,
// nor for a seat whose pane ran another process. A group whose leader is gone is proven by its
// members and is signalled.
func TestEndGroupGuard(t *testing.T) {
	for _, tc := range []struct {
		name            string
		g               ending
		pgid            int
		pgidErr         error
		signalled, warn bool
	}{
		{"pid 1", ending{id: proc.Ident{PID: 1}, ok: true}, 1, nil, false, true},
		{"pid 0", ending{id: proc.Ident{PID: 0}, ok: true}, 0, nil, false, true},
		{"pid 1 held by a member", ending{id: proc.Ident{PID: 1}, held: true}, 0, syscall.ESRCH, false, true},
		{"a pid that does not lead its group", ending{id: proc.Ident{PID: 4242}, ok: true}, 99, nil, false, true},
		{"a pid whose group cannot be read", ending{id: proc.Ident{PID: 4242}, ok: true}, 4242, syscall.EPERM, false, true},
		{"a seat whose pane ran another process", ending{id: proc.Ident{PID: 4242}, ok: true, foreign: true}, 4242, nil, false, false},
		{"a group leader", ending{id: proc.Ident{PID: 4242}, ok: true}, 4242, nil, true, false},
		{"a group whose leader is gone", ending{id: proc.Ident{PID: 4242}, held: true}, 0, syscall.ESRCH, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.e.Sys.pgid = func(int) (int, error) { return tc.pgid, tc.pgidErr }
			noErr(t, tc.g.end(f.e, "t1/soldier-1"))
			if signalled := len(f.endedGroups) == 1; signalled != tc.signalled || tc.signalled && f.endedGroups[0] != 4242 {
				t.Fatalf("signalled groups %v, want signalled %v", f.endedGroups, tc.signalled)
			}
			if warned := len(f.warns) == 1 && strings.Contains(f.warns[0], "t1/soldier-1") && strings.Contains(f.warns[0], fmt.Sprintf("pid %d", tc.g.id.PID)); warned != tc.warn || !tc.warn && len(f.warns) != 0 {
				t.Fatalf("warns %q, want warned %v", f.warns, tc.warn)
			}
		})
	}
}
