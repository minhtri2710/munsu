package task

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestRequiredChecksGate verifies SHA-bound execution against a clean checkout (ignoring dirty
// uncommitted files), failure refusal, stale-SHA refusal, seat-authority refusal, and enforcement
// in Review, Dismiss, and Delivery.
func TestRequiredChecksGate(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.e.Config.Projects["p"] = config.Project{
		Path: f.primary,
		RequiredChecks: []config.RequiredCheck{
			{Name: "has-marker", Command: []string{"test", "-f", "ok.txt"}, Timeout: 10 * time.Second},
			// A linked worktree has a .git file; the checks' own clone has a .git dir.
			{Name: "own-repo", Command: []string{"test", "-d", ".git"}, Timeout: 10 * time.Second},
			// Checks run the hand-in's code, so they get a seat's env: the lead's secrets stay out
			// and the allowlisted HOME, with a private TMPDIR and no global gitconfig, stays in.
			{Name: "no-secret", Command: []string{"sh", "-c", `test -z "$GITHUB_TOKEN"`}, Timeout: 10 * time.Second},
			{Name: "seat-env", Command: []string{"sh", "-c", `test -n "$HOME" && test -d "$TMPDIR" && test "$GIT_CONFIG_NOSYSTEM" = 1 && test "$GIT_CONFIG_GLOBAL" = /dev/null`}, Timeout: 10 * time.Second},
		},
	}
	f.setenv("GITHUB_TOKEN", "lead-secret")
	tk := f.mustStart("t1")
	f.work(tk)
	sha1, err := tk.Tip(context.Background(), f.e, "soldier-1")
	noErr(t, err)
	noLeftover := func(run string) {
		t.Helper()
		tmp, err := filepath.EvalSymlinks(f.e.Home.Tmp())
		noErr(t, err)
		if got := git(t, f.primary, "worktree", "list", "--porcelain"); strings.Contains(got, "worktree "+tmp+"/") {
			t.Fatalf("%s run registered a worktree under %s:\n%s", run, tmp, got)
		}
		if left, _ := filepath.Glob(filepath.Join(f.e.Home.Tmp(), "checks-*")); len(left) > 0 {
			t.Fatalf("%s run left %v", run, left)
		}
	}

	// Seat cannot invoke RunChecks.
	seatEnv := f.e
	seatEnv.Task, seatEnv.Seat = "t1", "soldier-1"
	if _, err := RunChecks(context.Background(), seatEnv, "t1", sha1); err == nil || !strings.Contains(err.Error(), "only the lead runs required checks") {
		t.Fatalf("seat RunChecks = %v, want refusal", err)
	}

	// The checks fail closed on what they cannot check out, each refusal beside its valid case.
	withPath := func(path string) func() {
		p := f.e.Config.Projects["p"]
		q := p
		q.Path = path
		f.e.Config.Projects["p"] = q
		return func() { f.e.Config.Projects["p"] = p }
	}
	for _, c := range []struct {
		name, sha, path, refused string
	}{
		{"a short sha", sha1[:12], f.primary, "is not a valid 40-hex commit sha for required checks"},
		{"a project with no path", sha1, "", "project p has no path in config.yaml, so required checks cannot check out " + sha1},
		{"a commit the repository lacks", strings.Repeat("e", 40), f.primary, "commit " + strings.Repeat("e", 40) + " is not in project p's repository"},
		{"a full sha the project's repository holds", sha1, f.primary, ""},
	} {
		undo := withPath(c.path)
		_, err := RunChecks(context.Background(), f.e, "t1", c.sha)
		undo()
		want(t, err, c.refused)
		if _, rerr := tk.dir.ReadChecks(c.sha); c.refused != "" && taskdir.ValidSHA(c.sha) && rerr == nil {
			t.Errorf("%s: a refused run recorded checks", c.name)
		}
	}
	noErr(t, tk.dir.Remove(tk.dir.Checks(sha1)))

	// Dirty uncommitted ok.txt in primary must NOT satisfy required checks on sha1.
	noErr(t, os.WriteFile(filepath.Join(f.primary, "ok.txt"), []byte("dirty"), 0o600))
	rec, err := RunChecks(context.Background(), f.e, "t1", sha1)
	noErr(t, err)
	if rec.Passed || rec.Sha != sha1 || len(rec.Results) != 4 || rec.Results[0].OK || !rec.Results[1].OK || !rec.Results[2].OK || !rec.Results[3].OK {
		t.Fatalf("expected failed check on dirty-only file, got %+v", rec)
	}
	noLeftover("failing")
	noErr(t, os.Remove(filepath.Join(f.primary, "ok.txt")))

	// Review refuses when required checks fail for sha1.
	if _, _, err := Review(context.Background(), f.e, "t1", ""); err == nil || !strings.Contains(err.Error(), "required checks blocked") {
		t.Fatalf("Review with failing check = %v, want refusal", err)
	}

	// Commit ok.txt in soldier-1's tree -> sha2 passes checks and Review opens round 1.
	s, err := tk.seat("soldier-1")
	noErr(t, err)
	noErr(t, os.WriteFile(filepath.Join(s.Tree.Path, "ok.txt"), []byte("committed"), 0o600))
	git(t, s.Tree.Path, "add", "ok.txt")
	git(t, s.Tree.Path, "commit", "-m", "add ok.txt")
	sha2, err := tk.Tip(context.Background(), f.e, "soldier-1")
	noErr(t, err)

	if n, _, err := Review(context.Background(), f.e, "t1", ""); err != nil || n != 1 {
		t.Fatalf("Review on passing commit = %d, %v", n, err)
	}
	if err := tk.CheckGate(f.e, sha2); err != nil {
		t.Fatalf("CheckGate(sha2) = %v, want nil", err)
	}
	// Stale/missing SHA is still refused.
	if err := tk.CheckGate(f.e, sha1); err == nil || !strings.Contains(err.Error(), "required checks blocked") {
		t.Fatalf("CheckGate(sha1) = %v, want blocked", err)
	}
	// Gate names what the evidence of a sha is, and is green only for a passing record bound to
	// this run and sha, or no checks configured; each other state is beside its nearest green.
	rec1, err := tk.dir.ReadChecks(sha1)
	noErr(t, err)
	for _, c := range []struct {
		name  string
		set   func() func()
		sha   string
		state GateState
	}{
		{"a passing record of this run and sha", nil, sha2, GatePassed},
		{"a failing record", nil, sha1, GateFailed},
		{"no record", func() func() {
			noErr(t, tk.dir.Remove(tk.dir.Checks(sha1)))
			return func() { noErr(t, tk.dir.WriteChecks(rec1)) }
		}, sha1, GateMissing},
		{"a record of another run", func() func() {
			other := rec1
			other.UUID, other.Passed, other.Results = "another-run", true, []taskdir.CheckResult{}
			noErr(t, tk.dir.WriteChecks(other))
			return func() { noErr(t, tk.dir.WriteChecks(rec1)) }
		}, sha1, GateStale},
		{"a record that does not parse", func() func() {
			noErr(t, os.WriteFile(tk.dir.Checks(sha1), []byte("uuid: [\n"), 0o600))
			return func() { noErr(t, tk.dir.WriteChecks(rec1)) }
		}, sha1, GateUnreadable},
		{"no config.yaml", func() func() {
			c := f.e.Config
			f.e.Config = nil
			return func() { f.e.Config = c }
		}, sha2, GateUnknown},
		{"no checks configured", func() func() {
			p := f.e.Config.Projects["p"]
			q := p
			q.RequiredChecks = nil
			f.e.Config.Projects["p"] = q
			return func() { f.e.Config.Projects["p"] = p }
		}, sha1, GateNone},
	} {
		undo := func() {}
		if c.set != nil {
			undo = c.set()
		}
		g := tk.Gate(f.e, c.sha)
		undo()
		if g.State != c.state || g.Green() != (c.state == GatePassed || c.state == GateNone) || (g.Err == nil) != g.Green() {
			t.Errorf("%s: gate %+v, want %s", c.name, g, c.state)
		}
	}

	// Dismiss cannot lift round 1 to PASS if required checks evidence for sha2 is removed.
	noErr(t, tk.dir.AppendRounds(taskdir.Round{N: 1, Sha: sha2, Outcome: taskdir.RoundFail}))
	noErr(t, tk.SeatDir("reviewer-1.r1").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictFail, Rest: "q1"}))
	noErr(t, tk.SeatDir("reviewer-2.r1").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictPass, Rest: "q2"}))
	noErr(t, tk.dir.Remove(tk.dir.Checks(sha2)))
	if _, err := Dismiss(f.e, "t1", "reviewer-1.r1", sha2, "false positive"); err == nil || !strings.Contains(err.Error(), "required checks have not been recorded") {
		t.Fatalf("Dismiss without check evidence = %v, want refusal", err)
	}
	// Re-run checks for sha2 -> re-running Dismiss now lifts the round to PASS.
	rec2, err := RunChecks(context.Background(), f.e, "t1", sha2)
	noErr(t, err)
	if !rec2.Passed {
		t.Fatalf("RunChecks(sha2) = %+v, want passed", rec2)
	}
	noLeftover("passing")
	dres, err := Dismiss(f.e, "t1", "reviewer-1.r1", sha2, "false positive")
	noErr(t, err)
	if !dres.Passed {
		t.Fatalf("Dismiss after checks passed = %+v, want Passed=true", dres)
	}

	// Changing a check's command while keeping the same name causes CheckGate to refuse until re-run.
	p := f.e.Config.Projects["p"]
	p.RequiredChecks[0].Command = []string{"test", "-s", "ok.txt"}
	f.e.Config.Projects["p"] = p
	if g := tk.Gate(f.e, sha2); g.State != GateStale || g.Err == nil || !strings.Contains(g.Err.Error(), "command changed") {
		t.Fatalf("Gate after command drift = %+v, want a stale gate naming the changed command", g)
	}
	rec3, err := RunChecks(context.Background(), f.e, "t1", sha2)
	noErr(t, err)
	if !rec3.Passed {
		t.Fatalf("RunChecks after command change = %+v, want passed", rec3)
	}
	if err := tk.CheckGate(f.e, sha2); err != nil {
		t.Fatalf("CheckGate after re-run = %v, want nil", err)
	}

	// A run whose ctx ends mid-check, as a watcher's does on shutdown, records nothing, so the
	// passing evidence above stays and no failure is pinned on the commit.
	started := filepath.Join(t.TempDir(), "started")
	p.RequiredChecks = append(p.RequiredChecks, config.RequiredCheck{Name: "slow", Command: []string{"sh", "-c", "touch " + started + "; sleep 2"}, Timeout: time.Minute})
	f.e.Config.Projects["p"] = p
	// The fixture's kill signals nothing, so the check ends on its own; real kills are
	// runOneCheck's, which this row does not test.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			if _, err := os.Stat(started); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if _, err := RunChecks(ctx, f.e, "t1", sha2); err == nil || !strings.Contains(err.Error(), "cut short") {
		t.Fatalf("RunChecks on a cancelled run = %v, want cut short", err)
	}
	if rec, err := tk.dir.ReadChecks(sha2); err != nil || !rec.Passed {
		t.Fatalf("checks record after a cut run = %+v, %v; want the earlier pass kept", rec, err)
	}

	// With an empty sha, RunChecks prefers a newer unreviewed hand-in over an older round's sha.
	p.RequiredChecks = p.RequiredChecks[:1]
	f.e.Config.Projects["p"] = p
	noErr(t, os.WriteFile(filepath.Join(s.Tree.Path, "ok.txt"), []byte("v3"), 0o600))
	git(t, s.Tree.Path, "add", "ok.txt")
	git(t, s.Tree.Path, "commit", "-m", "v3")
	sha3, err := tk.Tip(context.Background(), f.e, "soldier-1")
	noErr(t, err)
	noErr(t, tk.TakeHandin(f.e, sha3))
	rec4, err := RunChecks(context.Background(), f.e, "t1", "")
	noErr(t, err)
	if rec4.Sha != sha3 || !rec4.Passed {
		t.Fatalf("RunChecks(empty sha) = %+v, want sha=%s passed", rec4, sha3)
	}
}

// TestRequiredChecksOffFlock: the checks run without the task flock, so another command takes it
// meanwhile, and their result is recorded only if the task's run, rounds and hand-in are still
// the ones they started under; a stale result is refused with its cause and records nothing.
func TestRequiredChecksOffFlock(t *testing.T) {
	t.Parallel()
	check := func(e Env, sha string) error { _, err := RunChecks(context.Background(), e, "t1", sha); return err }
	review := func(e Env, _ string) error { _, _, err := Review(context.Background(), e, "t1", ""); return err }
	// The run is read before the goroutine that reviews it starts.
	var run string
	reviewRun := func(e Env, _ string) error {
		e.Run = run
		_, _, err := Review(context.Background(), e, "t1", "")
		return err
	}
	moved := func(tk *Task, sha string) error { return tk.dir.WriteHandedIn(sha) }
	for _, tc := range []struct {
		name string
		run  func(e Env, sha string) error
		// meanwhile runs under the task flock while the checks run.
		meanwhile func(tk *Task, sha string) error
		err       string
	}{
		{"check: the hand-in moves while the checks run", check, moved, "discarded as stale…hand-in…was recorded while they ran…munsu check --task t1 again"},
		{"check: nothing moves while the checks run", check, func(*Task, string) error { return nil }, ""},
		{"review: the hand-in moves while the checks run", review, moved, "discarded as stale…hand-in…was recorded while they ran…munsu review t1 again"},
		{"review: nothing moves while the checks run", review, func(*Task, string) error { return nil }, ""},
		{"review of a run: the run is replaced while the checks run", reviewRun, func(tk *Task, _ string) error { tk.UUID = NewUUID(); return tk.save() }, "not the live run of task t1"},
		{"review of a run: nothing moves while the checks run", reviewRun, func(*Task, string) error { return nil }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tk := f.mustStart("t1")
			f.work(tk)
			sha, err := tk.Tip(context.Background(), f.e, "soldier-1")
			noErr(t, err)
			run = tk.UUID
			dir := t.TempDir()
			started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
			f.e.Config.Projects["p"] = config.Project{Path: f.primary, RequiredChecks: []config.RequiredCheck{{Name: "wait",
				Command: []string{"sh", "-c", "touch " + started + "; while [ ! -e " + release + " ]; do sleep 0.02; done"}, Timeout: time.Minute}}}
			done := make(chan error, 1)
			go func() { done <- tc.run(f.e, sha) }()
			for _, err := os.Stat(started); err != nil; _, err = os.Stat(started) {
				time.Sleep(10 * time.Millisecond)
			}
			lk, err := store.TryLockTasks(f.e.Home, []string{"t1"})
			if err != nil {
				t.Fatalf("the task flock is held while the checks run: %v", err)
			}
			err = tc.meanwhile(tk, git(t, f.primary, "rev-parse", "HEAD"))
			lk.Unlock()
			noErr(t, err)
			noErr(t, os.WriteFile(release, nil, 0o600))
			err = <-done
			want(t, err, tc.err)
			_, rerr := tk.dir.ReadChecks(sha)
			rs, _ := tk.dir.Rounds()
			if recorded := rerr == nil; recorded != (tc.err == "") || len(rs) > 0 && tc.err != "" {
				t.Fatalf("checks recorded %v (%v), rounds %v; want recorded %v and a stale run to open none", recorded, rerr, rs, tc.err == "")
			}
		})
	}
}

// TestRequiredChecksRelativeCommand verifies that relative required_checks commands resolve
// against the isolated SHA worktree regardless of caller CWD, and that lexical traversal and
// escaping symlinks fail closed.
func TestRequiredChecksRelativeCommand(t *testing.T) {
	// Not parallel because t.Chdir mutates the process working directory.
	f := newFixture(t)
	tk := f.mustStart("t1")
	s, err := tk.seat("soldier-1")
	noErr(t, err)

	scriptsDir := filepath.Join(s.Tree.Path, "scripts")
	noErr(t, os.MkdirAll(scriptsDir, 0o700))
	noErr(t, os.WriteFile(filepath.Join(scriptsDir, "check.sh"), []byte("#!/bin/sh\necho ok-from-commit\n"), 0o700))
	noErr(t, os.Symlink("/bin/echo", filepath.Join(scriptsDir, "escape.sh")))
	git(t, s.Tree.Path, "add", "scripts/check.sh", "scripts/escape.sh")
	git(t, s.Tree.Path, "commit", "-m", "add check scripts")
	sha, err := tk.Tip(context.Background(), f.e, "soldier-1")
	noErr(t, err)

	// Run from an unrelated caller CWD so relative resolution cannot rely on process CWD.
	t.Chdir(t.TempDir())

	f.e.Config.Projects["p"] = config.Project{
		Path: f.primary,
		RequiredChecks: []config.RequiredCheck{
			{Name: "rel-ok", Command: []string{"./scripts/check.sh"}, Timeout: 10 * time.Second},
			{Name: "rel-traversal", Command: []string{"../escape.sh"}, Timeout: 10 * time.Second},
			{Name: "rel-symlink", Command: []string{"./scripts/escape.sh"}, Timeout: 10 * time.Second},
		},
	}

	rec, err := RunChecks(context.Background(), f.e, "t1", sha)
	noErr(t, err)
	if rec.Passed || len(rec.Results) != 3 {
		t.Fatalf("RunChecks() = %+v, want Passed=false with 3 results", rec)
	}
	if !rec.Results[0].OK || rec.Results[0].ExitCode != 0 || !strings.Contains(rec.Results[0].Output, "ok-from-commit") {
		t.Fatalf("rel-ok = %+v, want OK=true ExitCode=0 Output containing ok-from-commit", rec.Results[0])
	}
	if rec.Results[1].OK || rec.Results[1].ExitCode != 126 || !strings.Contains(rec.Results[1].Output, "escapes") {
		t.Fatalf("rel-traversal = %+v, want OK=false ExitCode=126", rec.Results[1])
	}
	if rec.Results[2].OK || rec.Results[2].ExitCode != 126 || !strings.Contains(rec.Results[2].Output, "outside") {
		t.Fatalf("rel-symlink = %+v, want OK=false ExitCode=126", rec.Results[2])
	}
}
