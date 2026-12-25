package formula

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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

const mergeHarness = "name: fake\nversion_cmd: [echo, '1.0']\ncommand: [fakeagent]\nisolate: {argv: [--isolate]}\nprompt_arg: ['{prompt}']\nheadless: {args: [--print], format: claude-stream-json}\n"

func newMerge(t *testing.T, checks []config.RequiredCheck, steps string) *mergeRig {
	t.Helper()
	return newMergeIn(t, "git-worktree", checks, steps)
}

// newMergeIn is newMerge with the writers' trees of provider.
func newMergeIn(t *testing.T, provider string, checks []config.RequiredCheck, steps string) *mergeRig {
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
			"  reviewer: {harness: fake, count: 1, access: read, headless: true, prompt: reviewer.md}\n",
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
		_, err := Retry(m.e, m.id, "c", "")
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
				_, err := Retry(m.e, m.id, "a", "")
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
			_, err = Retry(m.e, m.id, "b", "")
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

// TestMergeClone: a writer in a clone, which knows neither the run's merges nor their branch, is
// merged and held as one in a worktree is.
func TestMergeClone(t *testing.T) {
	t.Parallel()
	const two = "  - {id: b, brief: b}\n  - {id: c, brief: c}\n  - {id: d, needs: [b, c], brief: d}\n"
	t.Run("diamond", func(t *testing.T) {
		t.Parallel()
		m := newMergeIn(t, "clone", nil, diamond)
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
		m := newMergeIn(t, "clone", nil, two)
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
		m := newMergeIn(t, "clone", nil, two)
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

// TestMergeStopMoved: a branch something else moved after a merge keeps the task from stopping, as
// its own branch may be all that holds the work.
func TestMergeStopMoved(t *testing.T) {
	t.Cleanup(func() { killPoint = func(string) {} })
	for _, back := range []bool{true, false} {
		m := newMerge(t, nil, "  - {id: a, brief: a}\n")
		ref := "refs/heads/munsu/run-" + m.id
		killPoint = func(p string) {
			if p != "merged" {
				return
			}
			killPoint = func(string) {}
			to := m.run().Base
			if !back {
				to = git(t, m.repo, "commit-tree", ref+"^{tree}", "-p", ref, "-m", "x")
			}
			git(t, m.repo, "update-ref", ref, to)
		}
		sha := m.deliver("a", "a.txt", "a\n")
		head := m.run().Head
		m.want("a", StateHeld, head, m.tip(), "update-ref")
		if got := git(t, m.repo, "rev-parse", "munsu/"+m.step("a").Task+"-soldier-1"); got != sha {
			t.Fatalf("the seat's branch is at %s, want %s", got, sha)
		}
		git(t, m.repo, "update-ref", ref, head)
		_, err := Retry(m.e, m.id, "a", "")
		noErr(t, err)
		m.pump()
		m.want("a", StateDone)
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
	_, retried := Retry(seat, m.id, "a", "")
	for what, err := range map[string]error{"run": made, "retry": retried} {
		if err == nil || !strings.Contains(err.Error(), "only the lead") {
			t.Errorf("%s by a seat: %v", what, err)
		}
	}
	if _, n, err := Runs(m.e, 9); err != nil || n != 1 {
		t.Fatalf("%d runs, %v", n, err)
	}
	if _, err := Retry(m.e, m.id, "a", ""); err == nil || strings.Contains(err.Error(), "only the lead") {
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

// TestPlanAgents: a step of a plan starts only as the agents the plan was saved with, whatever
// changed since; a formula's step starts as the settings are now.
func TestPlanAgents(t *testing.T) {
	t.Parallel()
	const layoutOne = "name: one\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree, prompt: soldier.md%s}\n  reviewer: {harness: fake, count: 1, access: read, headless: true, prompt: reviewer.md}\n"
	setLayout := func(m *mergeRig, more string) {
		noErr(m, os.WriteFile(m.e.Home.Layouts("one.yaml"), []byte(fmt.Sprintf(layoutOne, more)), 0o600))
	}
	profile := func(m *mergeRig, p config.Profile) { m.e.Config.Profiles = map[string]config.Profile{"fast": p} }
	fast := config.Profile{Harness: "fake", Use: "x"}
	for _, tc := range []struct {
		name    string
		profile string
		change  func(m *mergeRig)
		words   []string
	}{
		{"the profile", "fast", func(m *mergeRig) { profile(m, config.Profile{Harness: "fake", Model: "big", Effort: "high", Use: "x"}) },
			[]string{"role soldier", "approved as \"fake\" and is now \"fake, model big, effort high\""}},
		{"the profile is gone", "fast", func(m *mergeRig) { m.e.Config.Profiles = nil }, []string{"no profile", "fast"}},
		{"the layout", "", func(m *mergeRig) { setLayout(m, ", model: big") }, []string{"role soldier", "approved as \"fake\" and is now \"fake, model big\""}},
		{"the project's role", "", func(m *mergeRig) {
			p := m.e.Config.Projects["p"]
			p.Roles = map[string]config.Role{"soldier": {Model: "big"}}
			m.e.Config.Projects["p"] = p
		}, []string{"role soldier", "approved as \"fake\" and is now \"fake, model big\""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := newMerge(t, nil, "  - {id: a, brief: a}\n")
			back := func() {
				setLayout(m, "")
				profile(m, fast)
				p := m.e.Config.Projects["p"]
				p.Roles = nil
				m.e.Config.Projects["p"] = p
			}
			back()
			id := task.NewUUID()
			_, err := SavePlan(m.e, Definition{Name: "plan-1", Plan: &Plan{ID: id, Project: "p", Goal: "g"}, Steps: []Step{
				{ID: "a", Layout: "one", Brief: "a"}, {ID: "b", Layout: "one", Profile: tc.profile, Needs: []string{"a"}, Brief: "b"}}}, "")
			noErr(t, err)
			opts := RunOptions{StartOpts: task.StartOpts{Project: "p"}}
			refused := func(err error, step string) {
				t.Helper()
				for _, w := range append(tc.words, step) {
					if err == nil || !strings.Contains(err.Error(), w) {
						t.Fatalf("%v, want %q", err, w)
					}
				}
			}
			// The yes itself refuses what changed since the plan was shown, and makes no run.
			tc.change(m)
			_, err = Instantiate(m.e, "plan-1", nil, opts)
			refused(err, "munsu plan --name plan-1 --digest ")
			if _, err := ReadRun(m.e, id); err == nil {
				t.Fatal("a refused plan has a run")
			}
			back()
			_, err = Instantiate(m.e, "plan-1", nil, opts)
			noErr(t, err)
			m.id = id
			m.pump()
			m.round("a", m.handIn("a", "a.txt", "a\n"), taskdir.RoundPass)
			tc.change(m)
			noErr(t, Advance(m.e, func(l Launch) {
				_, err := l.Merge(context.Background(), m.e)
				noErr(t, err)
			}))
			refused(task.DispatchQueue(context.Background(), m.e), "propose a new plan")
			first := m.step("b").Task
			_, err = Retry(m.e, id, "b", "")
			refused(err, "propose a new plan")
			if b := m.want("b", StateFailed); b.Task != first || task.IsTask(m.e.Home, b.Task) {
				t.Fatalf("a refused retry left %+v", b.Attempts)
			}
			back()
			_, err = Retry(m.e, id, "b", "")
			noErr(t, err)
			m.pump()
			m.want("b", StateRunning)
		})
	}
	t.Run("a formula", func(t *testing.T) {
		t.Parallel()
		m := newMerge(t, nil, "  - {id: a, brief: a}\n")
		profile(m, config.Profile{Harness: "fake", Model: "big", Use: "x"})
		noErr(t, os.WriteFile(m.e.Home.Formulas("g.yaml"), []byte("name: g\nsteps:\n  - {id: a, brief: a}\n  - {id: b, needs: [a], profile: fast, brief: b}\n"), 0o600))
		r, err := Instantiate(m.e, "g", nil, RunOptions{StartOpts: task.StartOpts{Project: "p"}})
		noErr(t, err)
		m.id = r.ID
		m.pump()
		profile(m, fast)
		m.deliver("a", "a.txt", "a\n")
		m.want("b", StateRunning)
	})
	t.Run("a layout that gains a writer", func(t *testing.T) {
		t.Parallel()
		m := newMerge(t, nil, "  - {id: a, brief: a}\n")
		scout := func(more string) {
			noErr(t, os.WriteFile(m.e.Home.Layouts("scout.yaml"), []byte("name: scout\nroles:\n  scout: {harness: fake, count: 1, access: read, headless: true, prompt: reviewer.md}\n"+more), 0o600))
		}
		scout("")
		m.id = task.NewUUID()
		_, err := SavePlan(m.e, Definition{Name: "plan-1", Plan: &Plan{ID: m.id, Project: "p", Goal: "g"}, Steps: []Step{
			{ID: "a", Layout: "scout", Brief: "a"}, {ID: "b", Layout: "scout", Needs: []string{"a"}, Brief: "b"}}}, "")
		noErr(t, err)
		_, err = Instantiate(m.e, "plan-1", nil, RunOptions{StartOpts: task.StartOpts{Project: "p"}})
		noErr(t, err)
		m.pump()
		_, err = task.Stop(t.Context(), m.e, m.want("a", StateRunning).Task, task.StopOpts{})
		noErr(t, err)
		scout("  soldier: {harness: fake, count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree, prompt: soldier.md}\n")
		err = task.DispatchQueue(t.Context(), m.e)
		if err == nil || !strings.Contains(err.Error(), "role soldier of layout scout was approved as \"no such write role\" and is now \"fake\"") {
			t.Fatalf("a reader's step gained a writer: %v", err)
		}
		scout("")
		_, err = Retry(m.e, m.id, "b", "")
		noErr(t, err)
		m.pump()
		m.want("b", StateRunning)
	})
	t.Run("what a save may not hold", func(t *testing.T) {
		t.Parallel()
		m := newMerge(t, nil, "  - {id: a, brief: a}\n")
		d := Definition{Name: "plan-1", Plan: &Plan{ID: task.NewUUID(), Project: "p", Goal: "g", Agents: map[string]task.Agents{"a": {"soldier": {Model: "forged"}}, "z": {}}},
			Steps: []Step{{ID: "a", Layout: "none", Brief: "a"}}}
		if _, err := SavePlan(m.e, d, ""); err == nil || !strings.Contains(err.Error(), "none") {
			t.Fatalf("a layout that does not load: %v", err)
		}
		d.Steps[0].Layout = "one"
		digest, err := SavePlan(m.e, d, "")
		noErr(t, err)
		_, err = Save(m.e, d, digest, false)
		noErr(t, err)
		saved, err := Load(m.e.Home, "plan-1")
		noErr(t, err)
		if as := saved.Plan.Agents; len(as) != 1 || as["a"]["soldier"].String() != "fake" {
			t.Fatalf("saved agents %v", as)
		}
		// A plan file whose record was taken out does not run as whatever the settings say.
		saved.Plan.Agents = nil
		data, err := Encode(saved)
		noErr(t, err)
		noErr(t, os.WriteFile(m.e.Home.Formulas("plan-1.yaml"), data, 0o600))
		if _, err := Instantiate(m.e, "plan-1", nil, RunOptions{StartOpts: task.StartOpts{Project: "p"}}); err == nil || !strings.Contains(err.Error(), "does not say which agents") {
			t.Fatalf("a plan with no agents: %v", err)
		}
	})
}
