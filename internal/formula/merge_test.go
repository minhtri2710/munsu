package formula

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// mergeRig is a run over a real repo whose steps are live tasks with a tree each. The test commits
// and hands in for their writers, and pump does what the watcher's passes do.
type mergeRig struct {
	*testing.T
	e    task.Env
	repo string
	id   string
}

const mergeHarness = "name: fake\nversion_cmd: [echo, '1.0']\ncommand: [fakeagent]\nisolate: {argv: [--isolate]}\nmodel: [--model, '{model}']\nprompt_arg: ['{prompt}']\nheadless: {args: [--print], format: claude-stream-json}\n"

func newMerge(t *testing.T, checks []config.RequiredCheck, steps string) *mergeRig {
	t.Helper()
	return newMergeIn(t, "git-worktree", "", checks, steps)
}

// newMergeIn is newMerge with the writers' trees of provider and more in its layout.
func newMergeIn(t *testing.T, provider, more string, checks []config.RequiredCheck, steps string) *mergeRig {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	noErr(t, err)
	h := store.Home{Root: filepath.Join(dir, "home")}
	m := &mergeRig{T: t, repo: filepath.Join(dir, "repo"), e: task.Env{Home: h, Environ: append(os.Environ(), "HOME="+dir), Sys: task.OS(), RunHead: Head,
		Host: func(string) (pane.Host, error) { return noPane{}, nil }}}
	gitRepo(t, m.repo)
	noErr(t, os.WriteFile(filepath.Join(m.repo, "base.txt"), []byte("base\n"), 0o600))
	git(t, m.repo, "add", ".")
	git(t, m.repo, "commit", "-q", "-m", "base")
	var a harness.Adapter
	noErr(t, store.DecodeYAML([]byte(mergeHarness), &a))
	key := a.ArgsKey("", "", nil)
	for p, body := range map[string]string{
		h.Harnesses("fake.yaml"): mergeHarness,
		h.Verified():             "rows:\n- {harness: fake, version: '1.0', provider: git-worktree, args: " + key + ", headless: true}\n- {harness: fake, version: '1.0', provider: " + provider + ", args: " + key + ", headless: true, writer: true}\n",
		h.Layouts("one.yaml"): "name: one\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, headless: true, worktree: " + provider + ", prompt: soldier.md}\n" +
			"  reviewer: {harness: fake, count: 1, access: read, headless: true, prompt: reviewer.md}\n" + more,
		h.Formulas("f.yaml"): "name: f\nsteps:\n" + steps,
	} {
		noErr(t, os.MkdirAll(filepath.Dir(p), 0o700))
		noErr(t, os.WriteFile(p, []byte(body), 0o600))
	}
	m.e.Config = &config.Config{MaxTasks: 16, Defaults: config.Defaults{Layout: "one", Worktree: "git-worktree"},
		Projects: map[string]config.Project{"p": {Path: m.repo, RequiredChecks: checks}}}
	noErr(t, store.WriteYAML(h.Config(), m.e.Config))
	m.e.Plugins = plugin.Open(h, m.e.Config, m.e.Environ, plugin.CallerRunner())
	r, err := Instantiate(m.e, "f", nil, RunOptions{StartOpts: task.StartOpts{Project: "p"}})
	noErr(t, err)
	m.id = r.ID
	m.pump()
	return m
}

const diamond = "  - {id: a, brief: a}\n  - {id: b, needs: [a], brief: b}\n  - {id: c, needs: [a], brief: c}\n  - {id: d, needs: [b, c], brief: d}\n"

// pump runs passes until one finds no merge to make and no task to start.
func (m *mergeRig) pump() {
	m.Helper()
	for range 40 {
		var ls []Launch
		noErr(m, Advance(m.e, func(l Launch) { ls = append(ls, l) }))
		for _, l := range ls {
			_, err := l.Merge(context.Background(), m.e)
			noErr(m, err)
		}
		before := m.states()
		noErr(m, task.DispatchQueue(context.Background(), m.e))
		if len(ls) == 0 && m.states() == before {
			return
		}
	}
	m.Fatalf("still moving: %s", m.states())
}

func (m *mergeRig) run() *Run {
	m.Helper()
	r, err := ReadRun(m.e, m.id)
	noErr(m, err)
	return r
}

func (m *mergeRig) states() string {
	m.Helper()
	var out []string
	for _, s := range m.run().Steps {
		out = append(out, string(s.State))
	}
	return strings.Join(out, " ")
}

func (m *mergeRig) step(id string) RunStep {
	m.Helper()
	r := m.run()
	return r.Steps[stepIndex(r.Steps, id)]
}

func (m *mergeRig) tree(step string) string {
	m.Helper()
	return m.e.Home.Trees(m.step(step).Task, "soldier-1")
}

func (m *mergeRig) dir(step string) taskdir.Dir {
	return taskdir.Dir(m.e.Home.Tasks(m.step(step).Task))
}

// handIn commits file in the tree of step's writer and hands it in, as the watcher records one.
func (m *mergeRig) handIn(step, file, body string) string {
	m.Helper()
	noErr(m, os.WriteFile(filepath.Join(m.tree(step), file), []byte(body), 0o600))
	git(m, m.tree(step), "add", "-A")
	git(m, m.tree(step), "commit", "-q", "-m", file)
	t, err := task.Load(m.e, m.step(step).Task)
	noErr(m, err)
	sha, err := t.Tip(context.Background(), m.e, "soldier-1")
	noErr(m, err)
	m.round(step, sha, taskdir.RoundOpen)
	return sha
}

func (m *mergeRig) round(step, sha string, o taskdir.Outcome) {
	m.Helper()
	d := m.dir(step)
	rs, err := d.Rounds()
	noErr(m, err)
	n := len(rs)
	if o == taskdir.RoundOpen {
		n++
	}
	noErr(m, d.AppendRounds(taskdir.Round{N: n, Sha: sha, Outcome: o}))
}

// deliver hands file in, passes it and lets munsu merge it.
func (m *mergeRig) deliver(step, file, body string) string {
	m.Helper()
	sha := m.handIn(step, file, body)
	m.round(step, sha, taskdir.RoundPass)
	m.pump()
	return sha
}

func (m *mergeRig) tip() string {
	m.Helper()
	return git(m, m.repo, "for-each-ref", "--format=%(objectname)", "refs/heads/munsu/run-"+m.id)
}

// want fails unless the step is in state, its error holding every one of words.
func (m *mergeRig) want(step string, state State, words ...string) RunStep {
	m.Helper()
	s := m.step(step)
	if s.State != state || slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(s.Error, w) }) {
		m.Fatalf("step %s is %s: %q, want %s with %q", step, s.State, s.Error, state, words)
	}
	return s
}

// TestMergeDiamond: each step starts from what the steps before it made, and nothing but the run's
// branch moves in the user's repo.
func TestMergeDiamond(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, diamond)
	look := func() string {
		return git(t, m.repo, "rev-parse", "HEAD", "main") + git(t, m.repo, "status", "--porcelain", "--branch") + git(t, m.repo, "ls-files", "-s")
	}
	before := look()
	if got := m.states(); got != "running pending pending pending" {
		t.Fatalf("at the start: %s", got)
	}
	m.handIn("a", "a.txt", "a\n")
	m.pump()
	if s := m.want("a", StateRunning); s.Integration != nil {
		t.Fatalf("an unreviewed hand-in was merged: %+v", s.Integration)
	}
	m.round("a", git(t, m.tree("a"), "rev-parse", "HEAD"), taskdir.RoundPass)
	m.pump()
	if got := m.states(); got != "done running running pending" {
		t.Fatalf("after a: %s", got)
	}
	m.deliver("b", "b.txt", "b\n")
	m.deliver("c", "c.txt", "c\n")
	for _, f := range []string{"a.txt", "b.txt", "c.txt", "base.txt"} {
		if _, err := os.Stat(filepath.Join(m.tree("d"), f)); err != nil {
			t.Errorf("the join starts without %s: %v", f, err)
		}
	}
	m.deliver("d", "d.txt", "d\n")
	r := m.run()
	if m.states() != "done done done done" || r.Head != m.tip() || r.Steps[3].Integration.Merge != r.Head || r.Steps[3].Integration.By != KindReview {
		t.Fatalf("%s, head %s, tip %s, last merge %+v", m.states(), r.Head, m.tip(), r.Steps[3].Integration)
	}
	if got := git(t, m.repo, "log", "--merges", "--format=%an <%ae> %cn", r.Base+".."+r.Head); got != strings.TrimSpace(strings.Repeat("munsu <munsu@localhost> munsu\n", 4)) {
		t.Errorf("merges by %q", got)
	}
	if after := look(); after != before {
		t.Errorf("the user's checkout or base changed from\n%s\nto\n%s", before, after)
	}
	if left, _ := os.ReadDir(m.e.Home.Tmp()); len(left) != 0 {
		t.Errorf("left in tmp: %v", left)
	}
}

// TestMergeHeld: what keeps a passed hand-in from being merged leaves the run's branch and the work
// where they are, says why, and is tried again once it is put right.
func TestMergeHeld(t *testing.T) {
	t.Parallel()
	const two = "  - {id: b, brief: b}\n  - {id: c, brief: c}\n  - {id: d, needs: [b, c], brief: d}\n"
	retry := func(m *mergeRig, want string) {
		m.Helper()
		_, err := Retry(m.e, m.id, "c", "", "")
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			m.Fatalf("retry: %v, want %q", err, want)
		}
		m.pump()
	}
	held := func(m *mergeRig, sha string, words ...string) {
		m.Helper()
		head := m.run().Head
		m.want("c", StateHeld, words...)
		if got := git(m, m.tree("c"), "rev-parse", "HEAD"); got != sha || m.want("d", StatePending).Task == "" {
			m.Fatalf("c's work is at %s, want %s", got, sha)
		}
		if b := m.step("b").Integration; b != nil && b.Merge != head {
			m.Fatalf("the head moved to %s past %s", head, b.Merge)
		}
	}
	t.Run("a conflict", func(t *testing.T) {
		t.Parallel()
		m := newMerge(t, nil, two)
		m.deliver("b", "same.txt", "b\n")
		held(m, m.deliver("c", "same.txt", "c\n"), "conflicts", "same.txt", "munsu/run-"+m.id, "munsu done")
		retry(m, "nothing moved")
		if tip := m.tip(); tip != m.run().Head {
			t.Fatalf("tip %s", tip)
		}
		git(t, m.tree("c"), "merge", "-q", "-s", "ours", "munsu/run-"+m.id, "-m", "merge the run")
		m.deliver("c", "same.txt", "both\n")
		m.want("c", StateDone)
		if got := git(t, m.repo, "show", m.tip()+":same.txt"); got != "both" {
			t.Fatalf("merged %q", got)
		}
	})
	t.Run("a required check that fails on the merge alone", func(t *testing.T) {
		t.Parallel()
		m := newMerge(t, []config.RequiredCheck{{Name: "apart", Command: []string{"sh", "-c", "echo saw both; ! test -f b.txt || ! test -f c.txt"}}}, two)
		m.deliver("b", "b.txt", "b\n")
		sha := m.deliver("c", "c.txt", "c\n")
		held(m, sha, "required check apart fails", "saw both", "munsu formula retry "+m.id+" c")
		if _, err := m.dir("c").ReadChecks(sha); !os.IsNotExist(err) {
			t.Errorf("the merge's checks were recorded as the hand-in's: %v", err)
		}
		m.e.Config.Projects["p"] = config.Project{Path: m.repo}
		retry(m, "")
		m.want("c", StateDone)
	})
	t.Run("a branch something else moved", func(t *testing.T) {
		t.Parallel()
		m := newMerge(t, nil, two)
		head := m.run().Head
		for _, to := range []string{git(t, m.repo, "commit-tree", head+"^{tree}", "-p", head, "-m", "x"), git(t, m.repo, "rev-parse", head+"^"), ""} {
			if to == "" {
				git(t, m.repo, "update-ref", "-d", "refs/heads/munsu/run-"+m.id)
			} else {
				git(t, m.repo, "update-ref", "refs/heads/munsu/run-"+m.id, to)
			}
			if m.step("c").Integration == nil {
				m.deliver("c", "c.txt", "c\n")
			} else {
				retry(m, "")
			}
			m.want("c", StateHeld, head, to, "something else moved it", "update-ref")
			if m.tip() != to {
				t.Fatalf("munsu moved the branch from %q to %q", to, m.tip())
			}
		}
		git(t, m.repo, "update-ref", "refs/heads/munsu/run-"+m.id, head)
		retry(m, "")
		m.want("c", StateDone)
	})
	t.Run("a branch checked out", func(t *testing.T) {
		t.Parallel()
		m := newMerge(t, nil, two)
		wt := filepath.Join(m.e.Home.Root, "look")
		git(t, m.repo, "worktree", "add", "-q", wt, "munsu/run-"+m.id)
		held(m, m.deliver("c", "c.txt", "c\n"), "checked out")
		git(t, m.repo, "worktree", "remove", wt)
		retry(m, "")
		m.want("c", StateDone)
	})
	t.Run("commits past the hand-in that passed", func(t *testing.T) {
		t.Parallel()
		m := newMerge(t, nil, two)
		sha := m.handIn("c", "c.txt", "c\n")
		git(t, m.tree("c"), "commit", "-q", "--allow-empty", "-m", "more")
		m.round("c", sha, taskdir.RoundPass)
		m.pump()
		held(m, git(t, m.tree("c"), "rev-parse", "HEAD"), sha)
		if m.tip() != m.run().Base {
			t.Fatalf("merged %s", m.tip())
		}
		// Handed in and not passed, it is merged no more than the first.
		later := m.handIn("c", "c2.txt", "c\n")
		m.pump()
		m.want("c", StateRunning)
		m.round("c", later, taskdir.RoundPass)
		m.pump()
		if s := m.want("c", StateDone); s.Integration.Sha != later {
			t.Fatalf("merged %s, want %s", s.Integration.Sha, later)
		}
	})
}

// TestMergeFailedMeanwhile: a round that fails the hand-in while the checks run on its merge keeps
// the branch where it is.
func TestMergeFailedMeanwhile(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, "  - {id: a, brief: a}\n")
	sha := m.handIn("a", "a.txt", "a\n")
	m.round("a", sha, taskdir.RoundPass)
	m.e.Config.Projects["p"] = config.Project{Path: m.repo, RequiredChecks: []config.RequiredCheck{{Name: "late",
		Command: []string{"sh", "-c", fmt.Sprintf("printf '2 %s open\\n2 %s FAIL\\n' >> %s", sha, sha, m.dir("a").Round())}}}}
	m.pump()
	if s := m.want("a", StateRunning); s.Integration != nil || m.tip() != m.run().Base {
		t.Fatalf("merged %+v, tip %s", s.Integration, m.tip())
	}
}

// TestMergeHandInMeanwhile: a hand-in that comes after a pass read the gates is not merged on the
// approval of the one before it; it needs its own.
func TestMergeHandInMeanwhile(t *testing.T) {
	m := newMerge(t, nil, "  - {id: a, brief: a}\n  - {id: go, kind: approval, of: a}\n")
	approve := func(sha string) {
		t.Helper()
		req, err := Request(m.e, Ask{Run: m.id, Step: "go", Task: m.step("a").Task, Sha: sha, Revision: len(m.step("go").Attempts), Approve: true}, time.Now)
		noErr(t, err)
		_, err = Confirm(m.e, m.id, "go", req.ID, time.Now)
		noErr(t, err)
	}
	pass := func() (ls []Launch) {
		t.Helper()
		noErr(t, Advance(m.e, func(l Launch) { ls = append(ls, l) }))
		return ls
	}
	approve(m.handIn("a", "a.txt", "one\n"))
	var second string
	t.Cleanup(func() { killPoint = func(string) {} })
	killPoint = func(p string) {
		if p == "settled" {
			killPoint = func(string) {}
			second = m.handIn("a", "a.txt", "two\n")
		}
	}
	if ls := pass(); len(ls) != 0 || second == "" || m.tip() != m.run().Base || m.run().Head != m.run().Base {
		t.Fatalf("launched %+v on the approval of the commit before %s, tip %s", ls, second, m.tip())
	}
	if ls := pass(); len(ls) != 0 || m.want("go", StateRunning).Sha != second {
		t.Fatalf("launched %+v; the approval is of %s, want %s", ls, m.step("go").Sha, second)
	}
	approve(second)
	m.pump()
	if s := m.want("a", StateDone); s.Integration.Sha != second {
		t.Fatalf("merged %s, want %s", s.Integration.Sha, second)
	}
}

// TestMergeMovedMeanwhile: a commit put on the run's branch after munsu read it and before it moves
// it is never written over.
func TestMergeMovedMeanwhile(t *testing.T) {
	m := newMerge(t, nil, "  - {id: a, brief: a}\n")
	head := m.run().Head
	other := git(t, m.repo, "commit-tree", head+"^{tree}", "-p", head, "-m", "x")
	ref := "refs/heads/" + m.run().Branch
	t.Cleanup(func() { killPoint = func(string) {} })
	killPoint = func(p string) {
		if p == "moving" {
			git(t, m.repo, "update-ref", ref, other)
		}
	}
	sha := m.deliver("a", "a.txt", "a\n")
	killPoint = func(string) {}
	if s := m.want("a", StateHeld, other); m.tip() != other || m.run().Head != head || git(t, m.repo, "for-each-ref", "--points-at", sha, "refs/heads") == "" {
		t.Fatalf("tip %s, want %s; head %s, want %s; the work of a is on no branch: %+v", m.tip(), other, m.run().Head, head, s)
	}
	rep, err := Report(t.Context(), m.e, m.id)
	if noErr(t, err); len(rep.Steps[0].Next) != 1 || !strings.Contains(rep.Steps[0].Next[0].Command, "munsu formula retry "+m.id+" a") {
		t.Fatalf("no way on: %+v", rep.Steps[0].Next)
	}
	_, err = Retry(m.e, m.id, "a", "", "")
	noErr(t, err)
	m.pump()
	m.want("a", StateHeld, other, "something else moved it", "update-ref")
	git(t, m.repo, "update-ref", ref, head)
	_, err = Retry(m.e, m.id, "a", "", "")
	noErr(t, err)
	m.pump()
	if s := m.want("a", StateDone); m.tip() != s.Integration.Merge || m.run().Head != m.tip() {
		t.Fatalf("tip %s, merge %+v", m.tip(), s.Integration)
	}
}

// TestMergeKilled ends the watcher at each point of a merge: the next one ends it once, never runs
// checks again that may have acted, and the branch and the record agree.
func TestMergeKilled(t *testing.T) {
	for _, point := range []string{"claimed", "checking", "moving", "moved", "merged"} {
		t.Run(point, func(t *testing.T) {
			ran := filepath.Join(t.TempDir(), "ran")
			m := newMerge(t, []config.RequiredCheck{{Name: "count", Command: []string{"sh", "-c", "echo x >> " + ran}}}, "  - {id: a, brief: a}\n  - {id: b, needs: [a], brief: b}\n")
			killPoint = func(p string) {
				if p == point {
					panic(p)
				}
			}
			t.Cleanup(func() { killPoint = func(string) {} })
			func() {
				defer func() {
					if p := recover(); p != point {
						t.Fatalf("ended with %v", p)
					}
				}()
				m.deliver("a", "a.txt", "a\n")
			}()
			killPoint = func(string) {}
			m.pump()
			if point == "checking" {
				m.want("a", StateHeld, "while the required checks ran", "munsu formula retry")
				if m.tip() != m.run().Base {
					t.Fatalf("moved to %s", m.tip())
				}
				_, err := Retry(m.e, m.id, "a", "", "")
				noErr(t, err)
				m.pump()
			}
			m.want("a", StateDone)
			m.want("b", StateRunning)
			r := m.run()
			log, err := os.ReadFile(ran)
			noErr(t, err)
			if n := git(t, m.repo, "rev-list", "--count", "--merges", r.Base+".."+m.tip()); n != "1" || r.Head != m.tip() || string(log) != "x\n" {
				t.Fatalf("%s merges, head %s, tip %s, checks ran %q", n, r.Head, m.tip(), log)
			}
			if _, err := os.Stat(filepath.Join(m.tree("b"), "a.txt")); err != nil {
				t.Fatalf("b starts without a's work: %v", err)
			}
		})
	}
}

// TestMergeRunsNoDriver: a merge driver the repo or the user's git config names is never run.
func TestMergeRunsNoDriver(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, "  - {id: b, brief: b}\n  - {id: c, brief: c}\n")
	ran := filepath.Join(m.e.Home.Root, "ran")
	global := filepath.Join(m.e.Home.Root, "gitconfig")
	noErr(t, os.WriteFile(global, []byte("[merge \"all\"]\n\tdriver = touch "+ran+"\n"), 0o600))
	m.e.Environ = append(m.e.Environ, "GIT_CONFIG_GLOBAL="+global)
	git(t, m.repo, "config", "merge.one.driver", "touch "+ran)
	lines := "1\n2\n3\n4\n5\n6\n7\n"
	for step, body := range map[string]string{"b": "b\n" + lines, "c": lines + "c\n"} {
		noErr(t, os.WriteFile(filepath.Join(m.tree(step), ".gitattributes"), []byte("one.txt merge=one\nall.txt merge=all\n"), 0o600))
		for _, f := range []string{"one.txt", "all.txt"} {
			noErr(t, os.WriteFile(filepath.Join(m.tree(step), f), []byte(body), 0o600))
		}
	}
	m.deliver("b", "b.txt", "b\n")
	m.deliver("c", "c.txt", "c\n")
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Fatalf("a configured merge driver ran: %v", err)
	}
	// Both added the files, so git's own merge conflicts, which a driver would have hidden.
	m.want("c", StateHeld, "all.txt", "one.txt")
}

// TestMergeStopRefused: a task that cannot be stopped once its hand-in is merged holds its step, and
// a later hand-in is merged only once it passes too.
func TestMergeStopRefused(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, "  - {id: a, brief: a}\n  - {id: b, needs: [a], brief: b}\n")
	once := filepath.Join(m.e.Home.Root, "once")
	m.e.Config.Projects["p"] = config.Project{Path: m.repo, RequiredChecks: []config.RequiredCheck{{Name: "dirty",
		Command: []string{"sh", "-c", fmt.Sprintf("test -e %s || { touch %s && echo more > %s; }", once, once, filepath.Join(m.tree("a"), "more.txt"))}}}}
	first := m.deliver("a", "a.txt", "a\n")
	s := m.want("a", StateHeld)
	if s.Error == "" || s.Integration.State != Merged || s.Integration.Sha != first || m.tip() != m.run().Head || m.want("b", StatePending).State != StatePending {
		t.Fatalf("held as %+v: %s", s.Integration, s.Error)
	}
	head := m.tip()
	later := m.handIn("a", "a2.txt", "a\n")
	m.pump()
	if m.want("a", StateRunning); m.tip() != head {
		t.Fatalf("an unreviewed hand-in moved the branch to %s", m.tip())
	}
	m.round("a", later, taskdir.RoundPass)
	m.pump()
	m.want("a", StateDone)
	r := m.run()
	if n := git(t, m.repo, "rev-list", "--count", "--merges", r.Base+".."+m.tip()); n != "2" || r.Head != m.tip() {
		t.Fatalf("%s merges, head %s, tip %s", n, r.Head, m.tip())
	}
	if _, err := os.Stat(filepath.Join(m.tree("b"), "more.txt")); err != nil {
		t.Fatalf("b starts without the second hand-in: %v", err)
	}
}

// TestStepStart: what changed after the step before was merged keeps the next one from starting,
// and a retry starts it once that is put back.
func TestStepStart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		spoil func(m *mergeRig, ref, head string)
		words []string
	}{
		{"the run's branch moved forward", func(m *mergeRig, ref, head string) {
			git(m, m.repo, "update-ref", ref, git(m, m.repo, "commit-tree", head+"^{tree}", "-p", head, "-m", "x"))
		}, []string{"update-ref"}},
		{"moved back", func(m *mergeRig, ref, head string) { git(m, m.repo, "update-ref", ref, head+"^") }, []string{"update-ref"}},
		{"deleted", func(m *mergeRig, ref, head string) { git(m, m.repo, "update-ref", "-d", ref) }, []string{"is gone", "update-ref"}},
		{"the project works in its primary again", func(m *mergeRig, _, _ string) {
			noErr(m, os.WriteFile(m.e.Home.Layouts("one.yaml"), []byte("name: one\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}\n  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md}\n"), 0o600))
			m.e.Config.Defaults.Worktree = ""
		}, []string{"projects.p.worktree"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := newMerge(t, nil, "  - {id: a, brief: a}\n  - {id: b, needs: [a], brief: b}\n")
			m.round("a", m.handIn("a", "a.txt", "a\n"), taskdir.RoundPass)
			noErr(t, Advance(m.e, func(l Launch) {
				_, err := l.Merge(context.Background(), m.e)
				noErr(t, err)
			}))
			head, ref := m.run().Head, "refs/heads/munsu/run-"+m.id
			one, err := os.ReadFile(m.e.Home.Layouts("one.yaml"))
			noErr(t, err)
			tc.spoil(m, ref, head)
			err = task.DispatchQueue(context.Background(), m.e)
			if err == nil || slices.ContainsFunc(tc.words, func(w string) bool { return !strings.Contains(err.Error(), w) }) {
				t.Fatalf("%v, want %q", err, tc.words)
			}
			if task.IsTask(m.e.Home, m.step("b").Task) || m.run().Head != head {
				t.Fatalf("b started, or the head left %s: %+v", head, m.run())
			}
			git(t, m.repo, "update-ref", ref, head)
			noErr(t, os.WriteFile(m.e.Home.Layouts("one.yaml"), one, 0o600))
			m.e.Config.Defaults.Worktree = "git-worktree"
			_, err = Retry(m.e, m.id, "b", "", "")
			noErr(t, err)
			m.pump()
			m.want("b", StateRunning)
			if got := git(t, m.tree("b"), "rev-parse", "HEAD"); got != head {
				t.Fatalf("b starts at %s, want %s", got, head)
			}
		})
	}
}

// TestMergeNoHandIn: a step whose layout hands nothing in is done once stopped, and merges nothing.
// TestStepSeatFailed: a step whose writer or reader met a provider's error is held until that seat
// starts again, with munsu's words for a known kind and the provider's for another. It is never
// retried, no reader's failure is a verdict, and what is handed in is not held. A model it cannot
// use ends with a new attempt on another.
func TestStepSeatFailed(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, "  - {id: a, brief: a}\n  - {id: b, needs: [a], brief: b}\n")
	// fail ends seat's run gen as its collect and its exit notice leave it.
	fail := func(seat, class string, kept bool) {
		t.Helper()
		sd := m.dir("a").Seat(seat)
		st, _, err := sd.ReadSeat()
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		if st == nil || st.Role == "" {
			st = &taskdir.Seat{Role: "reviewer", Harness: "fake", Gen: 1}
		}
		st.Collected, st.Failure = st.Gen, &taskdir.Failure{Gen: st.Gen, Class: class, Text: "said the provider\n" + strings.Repeat("x", 400)}
		noErr(t, os.MkdirAll(filepath.Dir(sd.SeatYAML()), 0o700))
		noErr(t, m.dir("a").WriteYAML(sd.SeatYAML(), st))
		if kept {
			noErr(t, sd.KeepExit(st.Gen, taskdir.ExitedOwn))
		}
	}
	fail("soldier-1", harness.FailedLimit, false)
	m.want("a", StateRunning)
	if _, err := Retry(m.e, m.id, "a", m.uuid("a"), ""); err == nil || m.step("a").Attempts[0].Replaced != nil {
		t.Fatalf("a running step that waits on nobody was given up: %v", err)
	}
	fail("soldier-1", harness.FailedLimit, true)
	s := m.want("a", StateHeld, "/soldier-1: ", "wait until it ends", "munsu restart "+m.step("a").Task+"/soldier-1")
	m.wantTold("step a held, attempt 1, on seat soldier-1, generation 1")
	// The report names the restart of that seat at that generation, and none where it would not help.
	next := func() []Next {
		t.Helper()
		rep, err := Report(context.Background(), m.e, m.id)
		noErr(t, err)
		return rep.Steps[0].Next
	}
	if n := next(); len(n) != 1 || n[0] != (Next{"munsu restart " + s.Task + "/soldier-1 --uuid " + s.uuid() + " --gen 1", false}) {
		t.Fatalf("next of a failed seat: %+v", n)
	}
	if _, err := Retry(m.e, m.id, "a", "", ""); s.SeatFailed.Seat != "soldier-1" || s.SeatFailed.Gen != 1 || strings.Contains(s.Error, "provider") || err == nil || len(m.step("a").Attempts) != 1 {
		t.Fatalf("held as %q, retry %v", s.Error, err)
	}
	fail("soldier-1", harness.FailedUnknown, true)
	if _, said, _ := strings.Cut(m.want("a", StateHeld).Error, "It said: "); said != "said the provider "+strings.Repeat("x", 300-len("said the provider ")) {
		t.Fatalf("the provider's words are %q", said)
	}
	m.wantTold("step a held, attempt 1, on seat soldier-1, generation 1")
	fail("soldier-1", harness.FailedModel, true)
	m.want("a", StateHeld, "munsu formula retry "+m.id+" a --attempt "+s.uuid()+" --profile P")
	if n := next(); len(n) != 0 {
		t.Fatalf("next of a model the seat cannot use: %+v", n)
	}
	var ad harness.Adapter
	noErr(t, store.DecodeYAML([]byte(mergeHarness), &ad))
	for p, edit := range map[string][2]string{
		m.e.Home.Layouts("one.yaml"): {"write, hand_in", "write, model: m2, hand_in"},
		m.e.Home.Verified():          {"rows:\n", "rows:\n- {harness: fake, version: '1.0', provider: git-worktree, args: " + ad.ArgsKey("m2", "", nil) + ", headless: true, writer: true}\n"},
	} {
		b, err := os.ReadFile(p)
		noErr(t, err)
		noErr(t, os.WriteFile(p, []byte(strings.Replace(string(b), edit[0], edit[1], 1)), 0o600))
	}
	kept := m.handIn("a", "kept.txt", "k\n")
	fail("soldier-1", harness.FailedModel, true)
	_, err := Retry(m.e, m.id, "a", s.uuid(), "")
	noErr(t, err)
	// Its seat's failure no longer holds it.
	m.want("a", StateRunning, "then starts a new attempt")
	m.pump()
	s = m.want("a", StateRunning)
	if b := s.Attempts[0].Replaced.Branches; len(b) != 1 || git(t, m.repo, "rev-parse", b[0]) != kept {
		t.Fatalf("kept %v, want one at %s", b, kept)
	}
	if tk, err := task.Load(m.e, s.Task); err != nil || tk.Layout.Roles["soldier"].Model != "m2" || len(s.Attempts) != 2 {
		t.Fatalf("attempts %+v, %v", s.Attempts, err)
	}
	// Each failed generation is told once.
	last := func(want string) {
		t.Helper()
		noErr(t, Advance(m.e, nil))
		if told := m.told(); told[len(told)-1] != want {
			t.Fatalf("told %q, want %q last", told, want)
		}
	}
	fail("soldier-1", harness.FailedBilling, true)
	m.want("a", StateHeld)
	last("step a held, attempt 2, on seat soldier-1, generation 1")
	noErr(t, task.Restart(context.Background(), m.e, s.Task, "soldier-1", false, "", ""))
	m.want("a", StateRunning)
	// The restarted run's end is its own, not the failure of the run before it.
	noErr(t, m.dir("a").Seat("soldier-1").KeepExit(2, taskdir.ExitedOwn))
	m.want("a", StateRunning)

	sha := m.handIn("a", "a.txt", "a\n")
	fail("reviewer-1.r1", harness.FailedLogin, true)
	m.want("a", StateHeld, "/reviewer-1.r1: ", "log in")
	if rs, err := m.dir("a").Rounds(); err != nil || rs[len(rs)-1].Outcome != taskdir.RoundOpen {
		t.Fatalf("rounds %+v, %v", rs, err)
	}
	fail("reviewer-1.r1", harness.FailedModel, true)
	if s := m.want("a", StateHeld, "in its layout, then munsu formula retry "+m.id+" a --attempt "+m.uuid("a")+" starts"); strings.Contains(s.Error, "--profile") {
		t.Fatalf("a profile is named for a reader: %s", s.Error)
	}
	rd := m.dir("a").Seat("reviewer-1.r1")
	gone, _, err := rd.ReadSeat()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	for _, retired := range []bool{true, false} {
		gone.Retired = retired
		noErr(t, m.dir("a").WriteYAML(rd.SeatYAML(), gone))
		m.want("a", map[bool]State{true: StateRunning, false: StateHeld}[retired])
	}
	noErr(t, m.dir("a").Seat("reviewer-1.r1").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictPass}))
	m.want("a", StateRunning)
	fail("soldier-1", harness.FailedLimit, true)
	m.want("a", StateHeld, "/soldier-1: ")
	last("step a held, attempt 2, on seat soldier-1, generation 2")
	st, _, err := m.dir("a").Seat("soldier-1").ReadSeat()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		noErr(t, err)
	}
	in := m.dir("a").Seat("soldier-1").AnsweredHandin()
	noErr(t, os.MkdirAll(in, 0o700))
	noErr(t, m.dir("a").WriteYAML(filepath.Join(in, "h1"), taskdir.Answer{Handin: taskdir.Handin{Sha: sha, Gen: st.Gen}, Result: "ok"}))
	m.want("a", StateRunning)
	m.round("a", sha, taskdir.RoundPass)
	m.pump()
	m.want("a", StateDone)
	m.want("b", StateRunning)
}

// TestStepRoundsUp: a plan's step stops at three failed hand-ins and is held until the lead
// allows one more; a formula's has no limit its layout does not set.
func TestStepRoundsUp(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, plan, layout string
		held               int
	}{
		{"a plan", "plan: {id: 838a01ea-7517-4c05-a4f8-c92aba805da1, project: p, goal: g}\n", "", 3},
		{"a plan whose layout sets it", "plan: {id: 838a01ea-7517-4c05-a4f8-c92aba805da1, project: p, goal: g}\n", "limits: {max_rounds: 1}\n", 1},
		{"a formula", "", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := newMergeIn(t, "git-worktree", tc.layout, nil, "  - {id: a, brief: a}\n  - {id: b, needs: [a], brief: b}\n"+tc.plan)
			var sha string
			for n := 1; n <= 4; n++ {
				m.want("a", StateRunning)
				sha = m.handIn("a", fmt.Sprint(n), "x\n")
				m.round("a", sha, taskdir.RoundFail)
				if n == tc.held {
					break
				}
			}
			if tc.held == 0 {
				m.want("a", StateRunning)
				return
			}
			s := m.want("a", StateHeld, "max_rounds", "munsu review "+m.step("a").Task+" --one-more "+sha)
			if _, err := Retry(m.e, m.id, "a", "", ""); err == nil {
				t.Fatal("a step at its max_rounds was retried")
			}
			rep, err := Report(context.Background(), m.e, m.id)
			noErr(t, err)
			if n := rep.Steps[0].Next; len(n) != 1 || n[0] != (Next{"munsu review " + s.Task + " --one-more " + sha, false}) {
				t.Fatalf("next at max_rounds: %+v", n)
			}
			m.pump()
			m.want("b", StatePending)
			noErr(t, task.OneMore(m.e, s.Task, sha))
			m.want("a", StateRunning)
			m.deliver("a", "last", "x\n")
			m.want("a", StateDone)
		})
	}
}

// TestApprovedAtMaxRounds: a hand-in the Human approved is merged though its review used up the
// rounds, and its step is not shown as held meanwhile.
func TestApprovedAtMaxRounds(t *testing.T) {
	t.Parallel()
	m := newMergeIn(t, "git-worktree", "limits: {max_rounds: 1}\n", nil, "  - {id: a, brief: a}\n  - {id: go, kind: approval, of: a}\n")
	m.round("a", m.handIn("a", "a.txt", "a\n"), taskdir.RoundFail)
	m.want("a", StateHeld, "max_rounds")
	m.decide("go", true)
	m.want("a", StateRunning)
	m.pump()
	m.want("a", StateDone)
}

func TestMergeNoHandIn(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, "  - {id: a, brief: a}\n")
	noErr(t, os.WriteFile(m.e.Home.Layouts("scout.yaml"), []byte("name: scout\nroles:\n  scout: {harness: fake, count: 1, access: read, headless: true, prompt: reviewer.md}\n"), 0o600))
	noErr(t, os.WriteFile(m.e.Home.Formulas("look.yaml"), []byte("name: look\nsteps:\n  - {id: look, layout: scout, brief: x}\n  - {id: b, needs: [look], brief: b}\n"), 0o600))
	r, err := Instantiate(m.e, "look", nil, RunOptions{StartOpts: task.StartOpts{Project: "p"}})
	noErr(t, err)
	m.id = r.ID
	m.pump()
	_, err = task.Stop(context.Background(), m.e, m.want("look", StateRunning).Task, task.StopOpts{})
	noErr(t, err)
	m.pump()
	if s := m.want("look", StateDone); s.Integration != nil || m.tip() != r.Base {
		t.Fatalf("merged %+v, tip %s", s.Integration, m.tip())
	}
	m.want("b", StateRunning)
}

// TestMergeRunsNoHook: a hook of the repo neither runs on munsu's move of the branch nor stops it.
func TestMergeRunsNoHook(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, "  - {id: a, brief: a}\n")
	m.round("a", m.handIn("a", "a.txt", "a\n"), taskdir.RoundPass)
	hook := filepath.Join(m.repo, ".git", "hooks", "reference-transaction")
	noErr(t, os.MkdirAll(filepath.Dir(hook), 0o700))
	noErr(t, os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o700))
	m.pump()
	m.want("a", StateDone)
	if m.tip() != m.run().Head || m.tip() == m.run().Base {
		t.Fatalf("tip %s", m.tip())
	}
}

// TestMergeOldGit: a git with no merge-tree --write-tree refuses the run before it leaves anything.
func TestMergeOldGit(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, "  - {id: a, brief: a}\n")
	real, err := exec.LookPath("git")
	noErr(t, err)
	bin := t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nfor a; do [ \"$a\" = merge-tree ] && exit 129; done\nexec "+real+" \"$@\"\n"), 0o700))
	m.e.Environ = append(m.e.Environ, "PATH="+bin+":"+os.Getenv("PATH"))
	r, err := Instantiate(m.e, "f", nil, RunOptions{StartOpts: task.StartOpts{Project: "p"}})
	if err == nil || !strings.Contains(err.Error(), "2.38") || r != nil {
		t.Fatalf("run %+v: %v", r, err)
	}
	if refs := git(t, m.repo, "for-each-ref", "--format=%(refname)", "refs/heads/munsu/run-*"); refs != "refs/heads/munsu/run-"+m.id {
		t.Fatalf("branches %s", refs)
	}
}

// TestMergeRepack: a repack that leaves each first clone, the merge's own and the one its checks run
// in, short of objects with exit 0 keeps no hand-in from its merge.
func TestMergeRepack(t *testing.T) {
	t.Parallel()
	m := newMerge(t, []config.RequiredCheck{{Name: "whole", Command: []string{"cat", "a.txt", "base.txt"}}}, "  - {id: a, brief: a}\n")
	real, err := exec.LookPath("git")
	noErr(t, err)
	bin := t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nfor a; do src=$dest dest=$a; done\ncase \" $* \" in *' clone '*)\nif mkdir '"+bin+"'/\"${dest##*/}\" 2>/dev/null; then\n"+
		real+" \"$@\" || exit\nrm -rf \"$dest\"/.git/objects/??\nexec "+real+" -C \"$src\" repack -adkq\nfi;; esac\nexec "+real+" \"$@\"\n"), 0o700))
	m.e.Environ = append(m.e.Environ, "PATH="+bin+":"+os.Getenv("PATH"))
	m.deliver("a", "a.txt", "a\n")
	m.want("a", StateDone)
	if short, _ := os.ReadDir(bin); len(short) != 3 {
		t.Fatalf("the script and the clones it cut short: %v, want the merge's and its checks'", short)
	}
}

// TestMergeClone: a writer in a clone, which knows neither the run's merges nor their branch, is
// merged and held as one in a worktree is.
func TestMergeClone(t *testing.T) {
	t.Parallel()
	const two = "  - {id: b, brief: b}\n  - {id: c, brief: c}\n  - {id: d, needs: [b, c], brief: d}\n"
	t.Run("diamond", func(t *testing.T) {
		t.Parallel()
		m := newMergeIn(t, "clone", "", nil, diamond)
		for _, s := range []string{"a", "b", "c", "d"} {
			m.deliver(s, s+".txt", s+"\n")
			m.want(s, StateDone)
		}
		if got := git(t, m.repo, "ls-tree", "--name-only", m.tip()); got != "a.txt\nb.txt\nbase.txt\nc.txt\nd.txt" {
			t.Fatalf("merged %q", got)
		}
	})
	t.Run("a conflict", func(t *testing.T) {
		t.Parallel()
		m := newMergeIn(t, "clone", "", nil, two)
		m.deliver("b", "same.txt", "b\n")
		m.deliver("c", "same.txt", "c\n")
		m.want("c", StateHeld, "conflicts", "same.txt", "git fetch origin munsu/run-"+m.id)
		git(t, m.tree("c"), "fetch", "-q", "origin", "munsu/run-"+m.id)
		git(t, m.tree("c"), "merge", "-q", "-s", "ours", "FETCH_HEAD", "-m", "merge the run")
		m.deliver("c", "same.txt", "both\n")
		m.want("c", StateDone)
	})
	t.Run("commits past the hand-in that passed", func(t *testing.T) {
		t.Parallel()
		m := newMergeIn(t, "clone", "", nil, two)
		sha := m.handIn("c", "c.txt", "c\n")
		git(t, m.tree("c"), "commit", "-q", "--allow-empty", "-m", "more")
		m.round("c", sha, taskdir.RoundPass)
		m.pump()
		m.want("c", StateHeld, sha, "later commits")
		if m.tip() != m.run().Base {
			t.Fatalf("merged %s", m.tip())
		}
	})
}

// TestMergeStopMoved: a run branch something else moved or deleted after a merge keeps the task from
// stopping, as its own branch may be all that holds the work, unless the base branch holds it.
func TestMergeStopMoved(t *testing.T) {
	t.Cleanup(func() { killPoint = func(string) {} })
	for _, tc := range []struct {
		name  string
		to    func(m *mergeRig, ref string) string
		stops bool
	}{
		{"back", func(m *mergeRig, _ string) string { return m.run().Base }, false},
		{"on", func(m *mergeRig, ref string) string {
			return git(m, m.repo, "commit-tree", ref+"^{tree}", "-p", ref, "-m", "x")
		}, false},
		{"gone", func(*mergeRig, string) string { return "" }, false},
		{"gone, squashed into the base", func(m *mergeRig, ref string) string {
			git(m, m.repo, "update-ref", "refs/heads/main", git(m, m.repo, "commit-tree", ref+"^{tree}", "-p", "main", "-m", "all"))
			return ""
		}, false},
		{"gone, merged into the base", func(m *mergeRig, ref string) string {
			git(m, m.repo, "update-ref", "refs/heads/main", ref)
			return ""
		}, true},
	} {
		m := newMerge(t, nil, "  - {id: a, brief: a}\n")
		ref := "refs/heads/munsu/run-" + m.id
		var tip string
		killPoint = func(p string) {
			if p != "merged" {
				return
			}
			killPoint = func(string) {}
			if tip = tc.to(m, ref); tip == "" {
				git(t, m.repo, "update-ref", "-d", ref)
			} else {
				git(t, m.repo, "update-ref", ref, tip)
			}
		}
		sha := m.deliver("a", "a.txt", "a\n")
		if tc.stops {
			m.want("a", StateDone)
			continue
		}
		head, branch := m.run().Head, "munsu/"+m.step("a").Task+"-soldier-1"
		s := m.want("a", StateHeld, cmp.Or(tip, "is gone"), "update-ref --no-deref "+ref+" "+head, "main is gone or does not hold "+branch, "squash", "munsu stop "+m.step("a").Task+" --discard")
		if drops := strings.Contains(s.Error, "drops what is there now"); drops != (tip != "") {
			t.Errorf("%s: %s", tc.name, s.Error)
		}
		if got := git(t, m.repo, "rev-parse", branch); got != sha {
			t.Fatalf("%s: the seat's branch is at %s, want %s", tc.name, got, sha)
		}
		git(t, m.repo, "update-ref", ref, head)
		_, err := Retry(m.e, m.id, "a", "", "")
		noErr(t, err)
		m.pump()
		m.want("a", StateDone)
	}
}

// TestStopWhileMerging: the lead stops a task that holds nothing past the run's head while another
// step's merge moves the branch: before the new head is recorded, and between the stop's two reads.
func TestStopWhileMerging(t *testing.T) {
	t.Cleanup(func() { killPoint = func(string) {} })
	for _, between := range []bool{false, true} {
		m := newMerge(t, nil, "  - {id: a, brief: a}\n  - {id: b, needs: [a], brief: b}\n  - {id: c, needs: [a], brief: c}\n")
		m.deliver("a", "a.txt", "a\n")
		old, err := Head(m.e, m.id)
		noErr(t, err)
		m.round("c", m.handIn("c", "c.txt", "c\n"), taskdir.RoundPass)
		e := m.e
		if between {
			m.pump()
			e.RunHead = func(e task.Env, id string) (task.RunHead, error) {
				h := old
				old, err = Head(e, id)
				return h, err
			}
		} else {
			killPoint = func(p string) {
				if p == "moved" {
					panic(p)
				}
			}
			func() {
				defer func() {
					killPoint = func(string) {}
					if recover() == nil {
						t.Fatal("nothing moved")
					}
				}()
				m.pump()
			}()
			if m.run().Head == m.tip() {
				t.Fatal("the new head is recorded")
			}
		}
		_, err = task.Stop(t.Context(), e, m.step("b").Task, task.StopOpts{})
		noErr(t, err)
	}
}

// TestMergeAlreadyIn: a hand-in the run's branch holds already is recorded as merged and moves nothing.
func TestMergeAlreadyIn(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, "  - {id: b, brief: b}\n  - {id: c, brief: c}\n")
	m.deliver("b", "b.txt", "b\n")
	head := m.tip()
	git(t, m.tree("c"), "merge", "-q", "--ff-only", head)
	m.round("c", head, taskdir.RoundOpen)
	m.round("c", head, taskdir.RoundPass)
	m.pump()
	if in := m.want("c", StateDone).Integration; in == nil || in.State != Merged || in.Merge != head || m.tip() != head || m.run().Head != head {
		t.Fatalf("integration %+v, tip %s, want %s", in, m.tip(), head)
	}
}

// TestRunLeadOnly: no seat makes a run or retries a step, whatever calls it; the lead does. A run
// with no branch of its own is refused, not read.
func TestRunLeadOnly(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, "  - {id: a, brief: a}\n")
	opts := RunOptions{StartOpts: task.StartOpts{Project: "p"}}
	seat := m.e
	seat.Task, seat.Seat = m.step("a").Task, "soldier-1"
	_, made := Instantiate(seat, "f", nil, opts)
	_, retried := Retry(seat, m.id, "a", "", "")
	for what, err := range map[string]error{"run": made, "retry": retried} {
		if err == nil || !strings.Contains(err.Error(), "only the lead") {
			t.Errorf("%s by a seat: %v", what, err)
		}
	}
	if _, n, err := Runs(m.e, 9); err != nil || n != 1 {
		t.Fatalf("%d runs, %v", n, err)
	}
	if _, err := Retry(m.e, m.id, "a", "", ""); err == nil || strings.Contains(err.Error(), "only the lead") {
		t.Errorf("retry of a running step by the lead: %v", err)
	}
	_, err := Instantiate(m.e, "f", nil, opts)
	noErr(t, err)

	var old map[string]any
	path := m.e.Home.FormulaRuns(m.id, "run.yaml")
	noErr(t, store.ReadYAML(path, 1<<20, &old))
	delete(old, "branch")
	noErr(t, store.WriteYAML(path, old))
	if _, err := ReadRun(m.e, m.id); err == nil || !strings.Contains(err.Error(), "run its formula again") {
		t.Errorf("a run with no branch: %v", err)
	}
}
