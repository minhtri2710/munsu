package formula

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

// gc runs GC over runs of any age and wants m's run removed, or kept for each of why.
func (m *mergeRig) gc(dry bool, why ...string) Collected {
	m.Helper()
	got, err := GC(m.Context(), m.e, 0, dry)
	noErr(m, err)
	i := slices.IndexFunc(got, func(c Collected) bool { return c.Run == m.id })
	if i < 0 {
		m.Fatalf("run %s is not in %+v", m.id, got)
	}
	c := got[i]
	if (c.Why != "") != (len(why) > 0) {
		m.Fatalf("collected %+v, want %q", c, why)
	}
	for _, s := range why {
		if !strings.Contains(c.Why+"; "+c.Next, s) {
			m.Fatalf("collected %+v, want %q", c, s)
		}
	}
	if there := m.there(); (c.Why != "" || dry) != there {
		m.Fatalf("after %+v the run is there: %v", c, there)
	}
	return c
}

func (m *mergeRig) there() bool {
	_, err := os.Lstat(m.e.Home.FormulaRuns(m.id))
	return err == nil
}

func (m *mergeRig) rings() int {
	ents, _ := os.ReadDir(m.e.Home.FormulaRuns(".ring"))
	return len(ents)
}

// TestGC: a run goes, with its branch and what it owes the lead, only once it ended, nothing of it
// runs and the base branch holds its head; until then it is kept whole, with why.
func TestGC(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, "  - {id: a, brief: a}\n")
	m.gc(false, "it is running", "munsu formula status "+m.id)
	m.deliver("a", "a.txt", "a\n")
	m.gc(false, "awaits your approval")
	git(t, m.repo, "update-ref", "-d", "refs/heads/"+m.run().Branch)
	m.gc(false, "awaits your approval")
	git(t, m.repo, "update-ref", "refs/heads/"+m.run().Branch, m.run().Head)
	records := func(want int, dry bool, runs ...string) {
		t.Helper()
		if gone, _, err := task.GC(m.e, -time.Hour, dry, runs...); err != nil || len(gone) != want {
			t.Fatalf("gc of the records: %+v, %v; want %d", gone, err, want)
		}
	}
	records(0, false)
	m.want("a", StateDone)
	records(1, true, m.id)
	head, branch := m.tip(), m.run().Branch
	noErr(t, m.approve(m.e, head))
	m.gc(false, "main does not hold its head "+head)
	git(t, m.repo, "merge", "-q", "--squash", head)
	git(t, m.repo, "commit", "-q", "-m", "squash")
	m.gc(false, "main does not hold its head "+head, "branch -D "+branch)
	git(t, m.repo, "branch", "-q", "-D", branch)
	if c := m.gc(true); c.Lost != head {
		t.Fatalf("the head that goes is not named: %+v", c)
	}
	git(t, m.repo, "branch", branch, head)
	git(t, m.repo, "merge", "-q", "--no-ff", "-m", "whole", head)

	seat := m.e
	seat.Task, seat.Seat = "t", "soldier-1"
	if _, err := GC(t.Context(), seat, 0, false); err == nil || !strings.Contains(err.Error(), "only the lead") {
		t.Fatalf("a seat's gc: %v", err)
	}
	if got, err := GC(t.Context(), m.e, time.Hour, false); err != nil || len(got) != 0 {
		t.Fatalf("a run that ended just now: %+v, %v", got, err)
	}
	lk, err := lockRun(m.e, m.id)
	noErr(t, err)
	m.gc(false, "in use")
	store.Unflock(lk)
	active := m.e.Home.FormulaRuns(activeDir, m.id)
	noErr(t, os.WriteFile(active, nil, 0o600))
	m.gc(false, "can still move")
	noErr(t, os.Remove(active))
	noErr(t, task.EnqueueBatch(m.e, "p", "", []task.QueueTask{{TaskRef: task.TaskRef{ID: "late", UUID: task.NewUUID()}, Brief: "x", Workflow: m.id + "/a"}}))
	m.gc(false, "munsu queue cancel late")
	noErr(t, os.Remove(m.e.Home.Queue()))
	git(t, m.repo, "update-ref", "refs/heads/"+branch, m.run().Base)
	m.gc(false, "something else moved it")
	git(t, m.repo, "update-ref", "refs/heads/"+branch, head)
	tree := filepath.Join(t.TempDir(), "look")
	git(t, m.repo, "worktree", "add", "-q", tree, branch)
	m.gc(false, "checked out")
	git(t, m.repo, "worktree", "remove", tree)
	projects := m.e.Config.Projects
	m.e.Config.Projects = map[string]config.Project{}
	m.gc(false, "not in config.yaml")
	m.e.Config.Projects = projects
	file := m.e.Home.FormulaRuns(m.id, "run.yaml")
	data, err := os.ReadFile(file)
	noErr(t, err)
	noErr(t, os.WriteFile(file, append(data, "nosuch: 1\n"...), 0o600))
	m.gc(false, "nosuch", "fix it")
	noErr(t, os.WriteFile(file, data, 0o600))

	noErr(t, task.TellRun(m.e, m.id, "p", "lead:%1", 9, "x"))
	other := task.NewUUID()
	noErr(t, os.MkdirAll(m.e.Home.FormulaRuns(other), 0o700))
	noErr(t, os.WriteFile(m.e.Home.FormulaRuns(activeDir, other), nil, 0o600))
	noErr(t, task.TellRun(m.e, other, "p", "lead:%1", 1, "x"))
	if c := m.gc(true); c.Unacked != 2 || m.tip() != head || m.rings() != 2 {
		t.Fatalf("dry: %+v, branch at %s, %d rings", c, m.tip(), m.rings())
	}
	// The plan file of that name of another run stays.
	formula, err := os.ReadFile(m.e.Home.Formulas("f.yaml"))
	noErr(t, err)
	noErr(t, os.WriteFile(m.e.Home.Formulas("f.yaml"), append(slices.Clone(formula), "plan: {id: "+other+", project: p, goal: g}\n"...), 0o600))
	noErr(t, m.run().dropPlan(m.e))
	if _, err := os.Lstat(m.e.Home.Formulas("f.yaml")); err != nil {
		t.Fatalf("another run's plan went: %v", err)
	}
	noErr(t, os.WriteFile(m.e.Home.Formulas("f.yaml"), formula, 0o600))
	main := git(t, m.repo, "rev-parse", "main")
	m.gc(false)
	records(1, false)
	if refs := git(t, m.repo, "for-each-ref", "--format=%(refname)", "refs/heads"); strings.Contains(refs, "munsu/run-") || git(t, m.repo, "rev-parse", "main") != main || m.rings() != 1 {
		t.Fatalf("branches %q, main %s, %d rings", refs, git(t, m.repo, "rev-parse", "main"), m.rings())
	}
	if _, err := os.Lstat(m.e.Home.Formulas("f.yaml")); err != nil {
		t.Fatalf("the formula went with its run: %v", err)
	}
	// What a creation cut short left is kept while the watcher may still drop it.
	m.id = other
	m.gc(false, "its creation did not end")
	noErr(t, os.Remove(m.e.Home.FormulaRuns(activeDir, other)))
	noErr(t, os.Remove(m.e.Home.FormulaRuns(other, "run.lock")))
	m.gc(true)
	if _, err := os.Lstat(m.e.Home.FormulaRuns(other, "run.lock")); err == nil {
		t.Fatal("a dry run made a file, so the dir is young again")
	}
	m.gc(false)
}

// TestLockRunRemoved: who waited on the lock of a run gc removed holds the lock that is there now,
// so two creations of one ID never both go on.
func TestLockRunRemoved(t *testing.T) {
	e := task.Env{Home: store.Home{Root: t.TempDir()}}
	dir := e.Home.FormulaRuns("r")
	noErr(t, os.MkdirAll(dir, 0o700))
	gc, err := lockRun(e, "r")
	noErr(t, err)
	opened := make(chan struct{}, 9)
	killPoint = func(p string) {
		if p == "locking" {
			opened <- struct{}{}
		}
	}
	t.Cleanup(func() { killPoint = func(string) {} })
	got := make(chan *os.File)
	go func() {
		f, err := lockRun(e, "r")
		if err != nil {
			t.Error(err)
		}
		got <- f
	}()
	<-opened
	noErr(t, os.RemoveAll(dir))
	noErr(t, os.MkdirAll(dir, 0o700))
	noErr(t, os.WriteFile(filepath.Join(dir, "run.lock"), nil, 0o600))
	store.Unflock(gc)
	f := <-got
	defer store.Unflock(f)
	held, err := f.Stat()
	noErr(t, err)
	now, err := os.Lstat(filepath.Join(dir, "run.lock"))
	if noErr(t, err); !os.SameFile(held, now) {
		t.Fatal("it holds the lock file that is gone")
	}
}

// TestGCCrash: a gc cut anywhere is finished by the next, and the plan never runs again.
func TestGCCrash(t *testing.T) {
	for _, at := range []string{"", "unplanned", "collected", "removed"} {
		t.Run("at "+at, func(t *testing.T) {
			m := newMerge(t, nil, "  - {id: a, brief: a}\n")
			// A run that failed with nothing merged has nothing to lose.
			_, err := task.Stop(t.Context(), m.e, m.step("a").Task, task.StopOpts{Discard: true})
			noErr(t, err)
			m.pump()
			plan := m.e.Home.Formulas("f.yaml")
			data, err := os.ReadFile(plan)
			noErr(t, err)
			noErr(t, os.WriteFile(plan, append(data, "plan: {id: "+m.id+", project: p, goal: g}\n"...), 0o600))
			gone := func() bool { _, err := os.Lstat(plan); return os.IsNotExist(err) }
			killPoint = func(p string) {
				if p == at {
					runtime.Goexit()
				}
			}
			t.Cleanup(func() { killPoint = func(string) {} })
			done := make(chan struct{})
			go func() { defer close(done); GC(t.Context(), m.e, 0, false) }()
			<-done
			killPoint = func(string) {}
			if !gone() {
				t.Fatal("the plan can run again")
			}
			if at != "" {
				m.gc(false)
			}
			if m.there() || strings.Contains(git(t, m.repo, "for-each-ref"), "munsu/run-") {
				t.Fatal("the run or its branch is left")
			}
		})
	}
}
