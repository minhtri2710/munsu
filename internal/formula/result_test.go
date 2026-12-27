package formula

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

const other = "0123456789012345678901234567890123456789"

func (m *mergeRig) approve(e task.Env, sha string) error {
	_, err := ApproveRun(m.Context(), e, m.id, sha)
	return err
}

func (m *mergeRig) refused(err error, want string) {
	m.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		m.Fatalf("%v, want %q", err, want)
	}
}

// TestApproveRun: only the lead approves, only the exact head of an awaiting run whose branch is
// still there, once, and no ref moves.
func TestApproveRun(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, "  - {id: a, brief: a}\n")
	m.refused(m.approve(m.e, m.tip()), "is running")
	m.deliver("a", "a.txt", "a\n")
	head := m.tip()
	if st := m.run().State(); st != StateAwaiting {
		t.Fatalf("run %s", st)
	}
	if _, err := os.Lstat(m.e.Home.FormulaRuns(activeDir, m.id)); !os.IsNotExist(err) {
		t.Fatalf("an awaiting run is still active: %v", err)
	}
	seat := m.e
	seat.Task, seat.Seat = m.step("a").Task, "soldier-1"
	m.refused(m.approve(seat, head), "only the lead")
	m.refused(m.approve(m.e, head[:12]), head)
	projects := m.e.Config.Projects
	m.e.Config.Projects = map[string]config.Project{}
	m.refused(m.approve(m.e, head), "not in config.yaml")
	_, err := m.run().MergeCommand(t.Context(), m.e)
	m.refused(err, "not in config.yaml")
	_, err = Changes(t.Context(), m.e, m.id)
	m.refused(err, "not in config.yaml")
	m.e.Config.Projects = projects
	git(t, m.repo, "update-ref", "refs/heads/"+m.run().Branch, m.run().Base)
	m.refused(m.approve(m.e, head), "update-ref")
	git(t, m.repo, "update-ref", "refs/heads/"+m.run().Branch, head)
	if m.run().Approved != nil {
		t.Fatal("a refused approval was recorded")
	}

	refs := func() string { return git(t, m.repo, "for-each-ref") + git(t, m.repo, "rev-parse", "HEAD") }
	before := refs()
	errs := map[string]error{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, who := range []string{head, head + " ", other} {
		wg.Go(func() {
			err := m.approve(m.e, strings.TrimSpace(who))
			mu.Lock()
			defer mu.Unlock()
			errs[who] = err
		})
	}
	wg.Wait()
	if errs[head] != nil || errs[head+" "] != nil || errs[other] == nil {
		t.Fatalf("at once: %v", errs)
	}
	file := m.e.Home.FormulaRuns(m.id, "run.yaml")
	was, err := os.Stat(file)
	noErr(t, err)
	noErr(t, m.approve(m.e, head))
	now, err := os.Stat(file)
	if noErr(t, err); !os.SameFile(was, now) || !was.ModTime().Equal(now.ModTime()) {
		t.Fatal("the same approval again wrote the run")
	}
	if r := m.run(); r.State() != StateDone || r.Approved.Sha != head || refs() != before {
		t.Fatalf("run %s, approved %+v", r.State(), r.Approved)
	}
	m.refused(m.approve(m.e, other), head)
	r := m.run()
	if r.Head = other; r.State() != StateAwaiting {
		t.Fatalf("a run whose head is past the approved one is %s", r.State())
	}
}

// TestApproveTold: of an approval the agent of the chat that leads the run is told, unless it is its own,
// and no lead in a terminal, as that of a closed chat is.
func TestApproveTold(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, "  - {id: a, brief: a}\n")
	m.deliver("a", "a.txt", "a\n")
	made := func(closed time.Time) string {
		t.Helper()
		c, err := task.NewChat(m.e, "p", "fake")
		noErr(t, err)
		c.Closed = closed
		noErr(t, task.SaveChat(m.e.Home, c))
		return c.ID
	}
	open, closed := made(time.Time{}), made(time.Now())
	in, _ := task.RunInbox(m.e.Home, m.id)
	for _, tc := range []struct {
		name, lead, by string
		told           int
	}{
		{"a terminal", "lead:%1", "", 0},
		{"its chat", "chat:" + open, open, 0},
		{"a closed chat", "chat:" + closed, "", 0},
		{"another chat", "chat:" + open, closed, 1},
		{"the Human", "chat:" + open, "", 1},
	} {
		noErr(t, locked(m.e, m.id, func(r *Run) error {
			noErr(t, r.read(m.e))
			r.Lead, r.Approved = tc.lead, nil
			return r.write(m.e)
		}))
		was, err := os.ReadDir(in)
		noErr(t, err)
		e := m.e
		e.Chat = tc.by
		noErr(t, m.approve(e, m.tip()))
		noErr(t, m.approve(e, m.tip()))
		now, err := os.ReadDir(in)
		noErr(t, err)
		if n := len(now) - len(was); n != tc.told || m.run().State() != StateDone {
			t.Errorf("approved by %s: %d messages, want %d; run %s", tc.name, n, tc.told, m.run().State())
		}
	}
}

// TestApproveRunFailed: a run that failed has no result to approve, nor has one with no branch.
func TestApproveRunFailed(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, "  - {id: a, brief: a}\n")
	_, err := task.Stop(t.Context(), m.e, m.step("a").Task, task.StopOpts{Discard: true})
	noErr(t, err)
	m.pump()
	m.refused(m.approve(m.e, m.tip()), "is failed")
	noErr(t, locked(m.e, m.id, func(r *Run) error {
		noErr(t, r.read(m.e))
		r.Branch, r.Base, r.Head, r.Steps = "", "", "", r.Steps[:0]
		return r.write(m.e)
	}))
	m.refused(m.approve(m.e, ""), "no branch of its own")
}

// TestMergeCommand: the command is given once the result is approved, runs as printed from any
// state it does not warn of, and goes once the base branch holds the result.
func TestMergeCommand(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, reviewed)
	link := filepath.Join(filepath.Dir(m.repo), "it's here")
	noErr(t, os.Symlink(m.repo, link))
	p := m.e.Config.Projects["p"]
	p.Path = link
	m.e.Config.Projects["p"] = p
	gone := "branch -D munsu/run-" + m.id
	merge := func(command bool, notes ...string) string {
		t.Helper()
		got, err := m.run().MergeCommand(t.Context(), m.e)
		noErr(t, err)
		all := strings.Join(got.Notes, "\n")
		if (got.Command != "") != command || len(got.Notes) != len(notes) || slices.ContainsFunc(notes, func(n string) bool { return !strings.Contains(all, n) }) {
			t.Fatalf("command %q, notes %q, want %v and %q", got.Command, got.Notes, command, notes)
		}
		if (got.After != "") != command || command && !strings.Contains(got.After, gone) {
			t.Fatalf("command %q, after it %q", got.Command, got.After)
		}
		return got.Command
	}
	merge(false)
	bad := m.handIn("a", "bad.txt", "a\n")
	m.round("a", bad, taskdir.RoundFail)
	m.pump()
	m.deliver("fix", "fix.txt", "fix\n")
	for _, s := range m.run().Steps {
		if s.State == StateRunning && s.kind() == KindTask {
			m.deliver(s.ID, s.ID+".txt", "x\n")
		}
	}
	dropped := "step a is NOT in the result: rv ended fail on " + bad
	merge(false, dropped)
	noErr(t, m.approve(m.e, m.tip()))
	merge(true, dropped)

	noErr(t, os.WriteFile(filepath.Join(m.repo, "new.txt"), []byte("x"), 0o600))
	merge(true, dropped, "1 uncommitted")
	noErr(t, os.Remove(filepath.Join(m.repo, "new.txt")))
	git(t, m.repo, "checkout", "-q", "--detach")
	merge(false, dropped, "on no branch")
	git(t, m.repo, "checkout", "-q", "-b", "token=side123secret")
	on := "is on token=[redacted], "
	merge(true, dropped, on)
	main := git(t, m.repo, "rev-parse", "main")
	git(t, m.repo, "branch", "-q", "-D", "main")
	merge(false, dropped, on, "main is gone")
	r := m.run()
	r.BaseBranch = "token=base123secret"
	if got, err := r.MergeCommand(t.Context(), m.e); err != nil || !strings.Contains(strings.Join(got.Notes, "\n"), "branch token=[redacted] is gone") || strings.Contains(strings.Join(got.Notes, "\n"), "base123") {
		t.Fatalf("notes %q, %v", got.Notes, err)
	}
	git(t, m.repo, "commit", "-q", "--allow-empty", "-m", "moved")
	git(t, m.repo, "branch", "-q", "main")
	run := merge(true, dropped, on, "main moved from "+main)

	cmd := exec.Command("/bin/sh", "-c", run)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=h", "GIT_AUTHOR_EMAIL=h@x", "GIT_COMMITTER_NAME=h", "GIT_COMMITTER_EMAIL=h@x", "GIT_EDITOR=true")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", run, err, out)
	}
	if files := git(t, m.repo, "ls-tree", "--name-only", "main"); !strings.Contains(files, "fix.txt") || strings.Contains(files, "bad.txt") {
		t.Fatalf("main holds %q", files)
	}
	merge(false, dropped, "nothing to merge", gone)
	rep, err := Report(t.Context(), m.e, m.id)
	if noErr(t, err); rep.Merge == nil || len(rep.Merge.Notes) != 3 {
		t.Fatalf("reported %+v", rep.Merge)
	}
}

// TestRunChanges: the files of the whole run and each one's diff at the head shown, whatever their
// names are, with what is cut said.
func TestRunChanges(t *testing.T) {
	t.Parallel()
	m := newMerge(t, nil, "  - {id: a, brief: a}\n  - {id: b, needs: [a], brief: b}\n")
	names := []string{"--output=x", ":(top)y", "a\nb\x1b[31m", "it's $(id)"}
	for _, n := range names[1:] {
		noErr(t, os.WriteFile(filepath.Join(m.tree("a"), n), []byte("one\n"), 0o600))
	}
	m.deliver("a", names[0], "one\n")
	m.deliver("b", "long.txt", strings.Repeat("x\n", 6000))
	c, err := Changes(t.Context(), m.e, m.id)
	noErr(t, err)
	var got []string
	for _, f := range c.Files {
		got = append(got, f.Path)
	}
	slices.Sort(got)
	if want := append(slices.Clone(names), "long.txt"); !slices.Equal(got, want) || c.Sha != m.tip() || c.Base != m.run().Base || c.Cut != "" {
		t.Fatalf("changes %q of %+v", got, c)
	}
	for _, n := range names {
		d, err := Diff(t.Context(), m.e, m.id, c.Sha, n)
		if noErr(t, err); d.File.Path != n || d.Cut != "" || len(d.Lines) == 0 || d.Lines[len(d.Lines)-1].T != "one" {
			t.Fatalf("diff of %q: %+v", n, d)
		}
	}
	if d, err := Diff(t.Context(), m.e, m.id, c.Sha, "long.txt"); err != nil || !strings.Contains(d.Cut, "the first 5000 lines") || !strings.Contains(d.Cut, "git diff "+c.Base+" "+c.Sha) {
		t.Fatalf("cut %q: %v", d.Cut, err)
	}
	_, err = Diff(t.Context(), m.e, m.id, c.Sha, "base.txt")
	m.refused(err, "not a changed file")
	_, err = Diff(t.Context(), m.e, m.id, m.run().Base, "long.txt")
	m.refused(err, c.Sha)
	seat := m.e
	seat.Task, seat.Seat = m.step("a").Task, "soldier-1"
	_, err = Changes(t.Context(), seat, m.id)
	m.refused(err, "only the lead")
}
