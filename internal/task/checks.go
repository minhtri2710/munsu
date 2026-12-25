package task

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
)

const (
	defaultCheckTimeout = 2 * time.Minute
	maxCheckOutput      = 64 << 10
)

// RunChecks is the lead-only entry point that runs configured required_checks for task id at sha.
// If sha is empty, it resolves the latest round SHA, unreviewed hand-in SHA, or hand-in branch tip.
func RunChecks(ctx context.Context, e Env, id, sha string) (taskdir.CheckRecord, error) {
	return runChecks(ctx, e, TaskRef{ID: id}, "", sha)
}

// CheckHandIn runs only missing or stale checks of the workflow's current hand-in.
func CheckHandIn(ctx context.Context, e Env, ref TaskRef, workflow, sha string) error {
	if workflow == "" || ref.UUID == "" || sha == "" {
		return errors.New("a workflow check needs its attempt and hand-in")
	}
	_, err := runChecks(ctx, e, ref, workflow, sha)
	return err
}

// workflowHandIn checks ownership under the task lock, not at job submission.
func (t *Task) workflowHandIn(ref TaskRef, workflow, sha string) error {
	if workflow == "" || t.Workflow != workflow || t.UUID != ref.UUID || ref.UUID == "" || !taskdir.ValidSHA(sha) {
		return fmt.Errorf("task %s no longer matches the workflow attempt", ref.ID)
	}
	now, err := t.HandInSha()
	if err != nil {
		return err
	}
	if sha != now {
		return fmt.Errorf("task %s no longer has hand-in %s", ref.ID, sha)
	}
	return nil
}

func runChecks(ctx context.Context, e Env, ref TaskRef, workflow, sha string) (taskdir.CheckRecord, error) {
	id := ref.ID
	if e.Seat != "" {
		return taskdir.CheckRecord{}, &refusal.Refusal{
			Why:  fmt.Sprintf("only the lead runs required checks, and %s/%s is a seat", e.Task, e.Seat),
			Step: "hand in your commit with munsu done, or ask the lead to run checks",
		}
	}
	if err := ValidateID(id); err != nil {
		return taskdir.CheckRecord{}, err
	}
	// The flock is held only to read what the run is bound to and to record its result, so
	// other commands and watcher passes on the task go on while the checks run.
	lk, err := lockFor(e, id, "", "")
	if err != nil {
		return taskdir.CheckRecord{}, stopped(e, id, err)
	}
	t, at, err := checksOf(ctx, e, id, sha)
	if err == nil && workflow != "" {
		err = t.workflowHandIn(ref, workflow, sha)
		if err == nil {
			if g := t.Gate(e, sha); g.State != GateMissing && g.State != GateStale {
				lk.Unlock()
				return taskdir.CheckRecord{}, g.Err
			}
		}
	}
	lk.Unlock()
	if err != nil {
		return taskdir.CheckRecord{}, err
	}
	if len(e.Config.RequiredChecks(t.Project)) == 0 {
		return taskdir.CheckRecord{UUID: at.UUID, Sha: at.Sha, Passed: true, At: e.Sys.now().UTC()}, nil
	}
	rec, err := t.RunRequiredChecks(ctx, e, at.Sha)
	if err != nil {
		return rec, err
	}
	if lk, err = lockFor(e, id, "", ""); err != nil {
		return taskdir.CheckRecord{}, stopped(e, id, err)
	}
	defer lk.Unlock()
	t, now, err := checksOf(ctx, e, id, sha)
	if err == nil && workflow != "" {
		err = t.workflowHandIn(ref, workflow, sha)
		if err == nil {
			if g := t.Gate(e, sha); g.State != GateMissing && g.State != GateStale {
				return rec, g.Err
			}
		}
	}
	if err == nil && now.Sha != at.Sha {
		err = &StaleChecks{ID: id, Sha: at.Sha, Why: "the sha to check moved to " + now.Sha}
	}
	if err == nil {
		err = t.RecordChecks(e, at, rec)
	}
	if s := (*StaleChecks)(nil); errors.As(err, &s) {
		return taskdir.CheckRecord{}, &refusal.Refusal{Why: s.Error(), Step: "run munsu check --task " + id + " again", Cause: s}
	}
	return rec, err
}

// checksOf loads task id under the flock its caller holds and what a run of its checks on sha
// is bound to; an empty sha is the latest round's, else the unreviewed hand-in's, else the
// hand-in seat's tip.
func checksOf(ctx context.Context, e Env, id, sha string) (*Task, ChecksAt, error) {
	t, err := loadLocked(e, id)
	if err != nil {
		return nil, ChecksAt{}, err
	}
	if sha == "" {
		if sha, err = t.HandInSha(); err != nil {
			return nil, ChecksAt{}, err
		}
		if s := t.HandinSeat(); sha == "" && s != "" {
			if sha, err = t.Tip(ctx, e, s); err != nil {
				return nil, ChecksAt{}, err
			}
		}
	}
	if !taskdir.ValidSHA(sha) {
		return nil, ChecksAt{}, &refusal.Refusal{
			Why:  fmt.Sprintf("task %s: %q is not a valid 40-hex commit sha for required checks", id, esc.OneLine(sha)),
			Step: "pass a full 40-hex commit sha, or hand in a commit first",
		}
	}
	at, err := t.ChecksAt(sha)
	return t, at, err
}

// HandInSha is t's current hand-in: the latest one no round reviews, else the latest round's
// sha, "" for none.
func (t *Task) HandInSha() (string, error) {
	unrev, err := t.Unreviewed()
	if unrev != "" || err != nil {
		return unrev, err
	}
	rs, err := t.dir.Rounds()
	if len(rs) == 0 || err != nil {
		return "", err
	}
	return rs[len(rs)-1].Sha, nil
}

// ChecksAt is what a run of required checks is bound to, read under the task flock: the task
// run, the sha, and the round count and hand-in that the sha was current under.
type ChecksAt struct {
	UUID, Sha, HandedIn string
	Rounds              int
}

// ChecksAt reads what a run of t's checks on sha is bound to; its caller holds the task flock.
func (t *Task) ChecksAt(sha string) (ChecksAt, error) {
	rs, err := t.dir.Rounds()
	if err != nil {
		return ChecksAt{}, err
	}
	h, err := t.HandedIn()
	return ChecksAt{UUID: t.UUID, Sha: sha, HandedIn: h, Rounds: len(rs)}, err
}

// StaleChecks is a run of required checks whose task moved on while it ran: its result is
// discarded, never recorded or acted on.
type StaleChecks struct{ ID, Sha, Why string }

func (s *StaleChecks) Error() string {
	return fmt.Sprintf("required checks of task %s at %s were discarded as stale: %s while they ran", s.ID, s.Sha, s.Why)
}

// RecordChecks records rec, a run begun at at, in checks/<sha>.yaml and emits checks.passed or
// checks.failed, while t, loaded under the task flock its caller holds, is still the task run,
// round count and hand-in at names; otherwise it writes nothing and returns a *StaleChecks.
func (t *Task) RecordChecks(e Env, at ChecksAt, rec taskdir.CheckRecord) error {
	now, err := t.ChecksAt(at.Sha)
	if err != nil {
		return err
	}
	why := ""
	switch {
	case now.UUID != at.UUID:
		why = "the task was stopped and started again"
	case now.Rounds != at.Rounds:
		why = fmt.Sprintf("round %d opened", now.Rounds)
	case now.HandedIn != at.HandedIn:
		why = "hand-in " + now.HandedIn + " was recorded"
	}
	if why != "" {
		return &StaleChecks{ID: t.ID, Sha: at.Sha, Why: why}
	}
	if err := t.dir.WriteChecks(rec); err != nil {
		return err
	}
	kind, detail := taskdir.EventChecksPassed, rec.Sha
	if !rec.Passed {
		kind = taskdir.EventChecksFailed
		var failed []string
		for _, r := range rec.Results {
			if !r.OK {
				failed = append(failed, fmt.Sprintf("%s (exit %d)", r.Name, r.ExitCode))
			}
		}
		detail = fmt.Sprintf("%s: %s", rec.Sha, strings.Join(failed, ", "))
	}
	e.event(t.dir, taskdir.Event{Kind: kind, Detail: detail})
	return nil
}

// RunRequiredChecks is CheckCommit of t's commit sha in the primary.
func (t *Task) RunRequiredChecks(ctx context.Context, e Env, sha string) (taskdir.CheckRecord, error) {
	rec, err := CheckCommit(ctx, e, t.Project, e.Config.Projects[t.Project].Path, t.ID, sha)
	if err == nil {
		rec.UUID = t.UUID
	}
	return rec, err
}

// CheckCommit checks out the exact commit sha of repo, project's primary or a clone of it, into an
// isolated local clone under e.Home.Tmp() and executes every configured required_check of project
// with checkEnv, for the task or run label names. It takes no flock and writes nothing: its caller
// records the result. A ctx that ends during the run returns its error.
func CheckCommit(ctx context.Context, e Env, project, repo, label, sha string) (taskdir.CheckRecord, error) {
	if !taskdir.ValidSHA(sha) {
		return taskdir.CheckRecord{}, &refusal.Refusal{
			Why:  fmt.Sprintf("task %s: %q is not a valid 40-hex commit sha", label, esc.OneLine(sha)),
			Step: "provide a full 40-hex git commit sha",
		}
	}
	checks := e.Config.RequiredChecks(project)
	now := e.Sys.now().UTC()
	if len(checks) == 0 {
		return taskdir.CheckRecord{Sha: sha, Passed: true, At: now}, nil
	}
	if repo == "" {
		return taskdir.CheckRecord{}, &refusal.Refusal{
			Why:  fmt.Sprintf("project %s has no path in config.yaml, so required checks cannot check out %s", project, sha),
			Step: "set the project path with " + EditConfig,
		}
	}
	if err := os.MkdirAll(e.Home.Tmp(), 0o700); err != nil {
		return taskdir.CheckRecord{}, err
	}
	tmpBase, err := os.MkdirTemp(e.Home.Tmp(), "checks-"+label+"-")
	if err != nil {
		return taskdir.CheckRecord{}, err
	}
	defer os.RemoveAll(tmpBase)

	g := e.Git(repo, e.Config.Projects[project].CacheEnv)
	if _, err := g.Run(ctx, "cat-file", "-e", sha+"^{commit}"); err != nil {
		return taskdir.CheckRecord{}, &refusal.Refusal{
			Why:  fmt.Sprintf("commit %s is not in project %s's repository (%s)", sha, project, repo),
			Step: "ensure the commit is fetched into the primary repository before running required checks",
		}
	}
	// The clone writes nothing into the primary's .git and owns the objects it checks, so a gc in
	// the primary cannot take them during the run.
	p, _ := worktree.Core(worktree.Clone, g, tmpBase)
	tree, err := p.Acquire(ctx, worktree.Spec{Primary: repo, Dest: filepath.Join(tmpBase, "tree"), Sha: sha, Reader: true})
	if err != nil {
		return taskdir.CheckRecord{}, fmt.Errorf("check out %s for required checks: %w", sha, err)
	}
	defer func() { _ = p.Release(ctx, tree) }()
	wtDir := tree.Path

	tmp := filepath.Join(tmpBase, "tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		return taskdir.CheckRecord{}, err
	}
	env := checkEnv(e, tmp)
	results := make([]taskdir.CheckResult, 0, len(checks))
	allOK := true
	for _, chk := range checks {
		res := runOneCheck(ctx, e, wtDir, env, chk)
		results = append(results, res)
		if !res.OK {
			allOK = false
		}
	}
	// A run ctx's end cut the checks short, which says nothing of the commit: no record.
	if err := ctx.Err(); err != nil {
		return taskdir.CheckRecord{}, fmt.Errorf("required checks of %s cut short: %w", sha, err)
	}
	return taskdir.CheckRecord{Sha: sha, Passed: allOK, Results: results, At: e.Sys.now().UTC()}, nil
}

// GateState is what the required-checks evidence of a task's commit says: none are configured,
// a record bound to the task run and sha passes or fails, or there is no record, a stale one or
// one that cannot be read. Unknown is a gate read with no config.yaml. Only none and passed let
// a commit on.
type GateState string

const (
	GateNone       GateState = "none"
	GatePassed     GateState = "passed"
	GateFailed     GateState = "failed"
	GateMissing    GateState = "missing"
	GateStale      GateState = "stale"
	GateUnreadable GateState = "unreadable"
	GateUnknown    GateState = "unknown"
)

// Gate is the required-checks gate of one commit: its state, and the refusal of any state but
// none or passed.
type Gate struct {
	State GateState
	Err   error
}

// Green is whether the gate lets the commit on; the zero Gate does not.
func (g Gate) Green() bool { return g.State == GateNone || g.State == GatePassed }

// CheckGate verifies that every configured required_check for t.Project has a recorded passing
// result bound to t.UUID and exact commit sha. When no required_checks are configured, it
// returns nil.
func (t *Task) CheckGate(e Env, sha string) error { return t.Gate(e, sha).Err }

// Gate reads the required-checks gate of t at sha, as CheckGate enforces it.
func (t *Task) Gate(e Env, sha string) Gate {
	if e.Config == nil {
		return Gate{GateUnknown, &refusal.Refusal{Why: fmt.Sprintf("required checks for task %s at %s cannot be read: config.yaml does not load", t.ID, sha), Step: "munsu doctor names the step"}}
	}
	checks := e.Config.RequiredChecks(t.Project)
	if len(checks) == 0 {
		return Gate{State: GateNone}
	}
	if !taskdir.ValidSHA(sha) {
		return Gate{GateMissing, &refusal.Refusal{
			Why:  fmt.Sprintf("required checks for task %s cannot be verified: %q is not a valid 40-hex commit sha", t.ID, esc.OneLine(sha)),
			Step: fmt.Sprintf("run required checks on a valid commit sha for task %s", t.ID),
		}}
	}
	rec, err := t.dir.ReadChecks(sha)
	if errors.Is(err, fs.ErrNotExist) {
		return Gate{GateMissing, &refusal.Refusal{
			Why:  fmt.Sprintf("required checks have not been recorded for task %s at %s", t.ID, sha),
			Step: fmt.Sprintf("run required checks for %s at %s before proceeding", t.ID, sha),
		}}
	}
	if err != nil {
		return Gate{GateUnreadable, &refusal.Refusal{
			Why:   fmt.Sprintf("required checks evidence for task %s at %s cannot be read: %v", t.ID, sha, err),
			Step:  fmt.Sprintf("re-run required checks for %s at %s", t.ID, sha),
			Cause: err,
		}}
	}
	if rec.UUID != t.UUID || rec.Sha != sha {
		return Gate{GateStale, &refusal.Refusal{
			Why:  fmt.Sprintf("required checks evidence for task %s at %s is stale or mismatched (got uuid=%q sha=%q)", t.ID, sha, rec.UUID, rec.Sha),
			Step: fmt.Sprintf("re-run required checks for %s at %s", t.ID, sha),
		}}
	}
	byName := make(map[string]taskdir.CheckResult, len(rec.Results))
	for _, r := range rec.Results {
		byName[r.Name] = r
	}
	var missing, drifted, failed []string
	for _, chk := range checks {
		r, ok := byName[chk.Name]
		if !ok {
			missing = append(missing, chk.Name)
			continue
		}
		if !slices.Equal(r.Command, chk.Command) {
			drifted = append(drifted, fmt.Sprintf("%s (command changed)", chk.Name))
			continue
		}
		if !r.OK {
			failed = append(failed, fmt.Sprintf("%s (exit %d)", chk.Name, r.ExitCode))
		}
	}
	if len(missing) > 0 || len(drifted) > 0 || len(failed) > 0 || !rec.Passed {
		var parts []string
		if len(missing) > 0 {
			parts = append(parts, "missing: "+strings.Join(missing, ", "))
		}
		if len(drifted) > 0 {
			parts = append(parts, "drifted: "+strings.Join(drifted, ", "))
		}
		if len(failed) > 0 {
			parts = append(parts, "failed: "+strings.Join(failed, ", "))
		}
		if len(parts) == 0 {
			parts = append(parts, "record marked passed=false")
		}
		// A record that fails a check fails the commit; one that only lacks or ran another
		// command of a configured check is stale.
		state := GateStale
		if len(failed) > 0 || len(missing) == 0 && len(drifted) == 0 {
			state = GateFailed
		}
		return Gate{state, &refusal.Refusal{
			Why:  fmt.Sprintf("required checks blocked task %s at %s (%s)", t.ID, sha, strings.Join(parts, "; ")),
			Step: fmt.Sprintf("fix the failing checks, commit a new sha, or re-run required checks for %s", t.ID),
		}}
	}
	return Gate{State: GatePassed}
}

// checkEnv is the env required checks run with. They run the hand-in's own code, so it is a
// seat's: envAllow and LC_* of the lead's env and nothing else, a filtered PATH, tmp as TMPDIR
// and no system or global git config.
func checkEnv(e Env, tmp string) []string {
	var env []string
	for _, kv := range e.Environ {
		if k, _, _ := strings.Cut(kv, "="); k != "PATH" && (slices.Contains(envAllow, k) || strings.HasPrefix(k, "LC_")) {
			env = append(env, kv)
		}
	}
	path, _ := store.LookupEnv(e.Environ, "PATH")
	return append(env, "PATH="+store.FilteredPATH(path, e.Home.SeatRoots()), "TMPDIR="+tmp,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_ATTR_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
}

// resolveCheckCommand resolves cmd for a required check running in isolated worktree dir.
// Relative paths containing a separator resolve against dir and must stay inside dir both
// lexically and after symlink resolution; bare names and absolute paths resolve via LookPath.
func resolveCheckCommand(dir, cmd, path string) (string, int, error) {
	if !filepath.IsAbs(cmd) && (strings.ContainsRune(cmd, filepath.Separator) || strings.Contains(cmd, "/")) {
		cand := filepath.Join(dir, cmd)
		rel, err := filepath.Rel(dir, cand)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", 126, fmt.Errorf("command %q escapes check worktree", cmd)
		}
		realDir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return "", 126, fmt.Errorf("resolve check worktree %q: %v", dir, err)
		}
		if realCand, err := filepath.EvalSymlinks(cand); err == nil {
			realRel, relErr := filepath.Rel(realDir, realCand)
			if relErr != nil || realRel == ".." || strings.HasPrefix(realRel, ".."+string(filepath.Separator)) {
				return "", 126, fmt.Errorf("command %q resolves outside check worktree", cmd)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", 126, fmt.Errorf("resolve command %q in check worktree: %v", cmd, err)
		}
		bin, err := store.LookPath(cand, path)
		if err != nil {
			return "", 127, fmt.Errorf("command %q not found in check worktree: %v", cmd, err)
		}
		return bin, 0, nil
	}
	bin, err := store.LookPath(cmd, path)
	if err != nil {
		return "", 127, fmt.Errorf("command %q not found on filtered PATH: %v", cmd, err)
	}
	return bin, 0, nil
}

func runOneCheck(ctx context.Context, e Env, dir string, env []string, chk config.RequiredCheck) taskdir.CheckResult {
	timeout := chk.Timeout
	if timeout <= 0 {
		timeout = defaultCheckTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	path, _ := store.LookupEnv(env, "PATH")
	argv := slices.Clone(chk.Command)
	bin, code, err := resolveCheckCommand(dir, argv[0], path)
	if err != nil {
		return taskdir.CheckResult{
			Name:     chk.Name,
			Command:  slices.Clone(chk.Command),
			OK:       false,
			ExitCode: code,
			Output:   err.Error(),
			At:       e.Sys.now().UTC(),
		}
	}
	argv[0] = bin

	r, w, err := os.Pipe()
	if err != nil {
		return taskdir.CheckResult{
			Name:     chk.Name,
			Command:  slices.Clone(chk.Command),
			OK:       false,
			ExitCode: -1,
			Output:   err.Error(),
			At:       e.Sys.now().UTC(),
		}
	}
	pid, wait, err := proc.Start(argv, env, dir, nil, w, w)
	_ = w.Close()
	if err != nil {
		_ = r.Close()
		return taskdir.CheckResult{
			Name:     chk.Name,
			Command:  slices.Clone(chk.Command),
			OK:       false,
			ExitCode: -1,
			Output:   err.Error(),
			At:       e.Sys.now().UTC(),
		}
	}

	var buf bytes.Buffer
	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		ends := &proc.Ends{N: maxCheckOutput / 2}
		tmp := make([]byte, 4<<10)
		for {
			n, rerr := r.Read(tmp)
			if n > 0 {
				_, _ = ends.Write(tmp[:n])
			}
			if rerr != nil {
				break
			}
		}
		buf.Write(ends.Bytes())
	}()

	waitDone := make(chan error, 1)
	go func() { waitDone <- wait() }()

	var runErr error
	select {
	case runErr = <-waitDone:
	case <-cctx.Done():
		_ = e.Sys.kill(-pid, syscall.SIGTERM)
		select {
		case runErr = <-waitDone:
		case <-time.After(time.Second):
			_ = e.Sys.kill(-pid, syscall.SIGKILL)
			runErr = <-waitDone
		}
		if runErr == nil {
			runErr = cctx.Err()
		}
	}
	_ = r.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	<-outDone
	_ = r.Close()

	exitCode := 0
	ok := runErr == nil
	if runErr != nil {
		if code, has := proc.ExitCode(runErr); has {
			exitCode = code
		} else {
			exitCode = -1
		}
	}
	out := strings.TrimSpace(buf.String())
	timedOut := runErr != nil && cctx.Err() != nil
	if timedOut {
		if out != "" {
			out += "\n"
		}
		out += fmt.Sprintf("check %s timed out after %s", chk.Name, timeout)
	}
	return taskdir.CheckResult{
		Name:     chk.Name,
		Command:  slices.Clone(chk.Command),
		OK:       ok,
		ExitCode: exitCode,
		Output:   out,
		TimedOut: timedOut,
		At:       e.Sys.now().UTC(),
	}
}
