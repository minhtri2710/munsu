package task

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/redact"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
	"go.yaml.in/yaml/v3"
)

const (
	firstLine   = "Read $MUNSU_ROLE and $MUNSU_BRIEF; begin."
	forkLine    = "Forked: you are now in another task and worktree, and paths in the earlier conversation belong to the old one. Re-read $MUNSU_ROLE, $MUNSU_BRIEF, git status, munsu inbox; continue."
	restartLine = "Restarted: re-read $MUNSU_ROLE, $MUNSU_BRIEF, git status, munsu inbox; continue."
	rewindLine  = "Rewound: your conversation was taken back to an earlier point. Files and commits were not, and may hold later work. Re-read $MUNSU_ROLE, $MUNSU_BRIEF, git status, git log, munsu inbox; continue."
	startLine   = " Run munsu ls first."
)

const panePoll = 500 * time.Millisecond

// hangupTick paces the reads of closed seats' groups in their hangup wait.
const hangupTick = 50 * time.Millisecond

// UncertainLaunch is a pane spawn whose ident check failed while its harness may run: its launch
// is recorded uncertain, which a resume never replays, so only the lead's restart launches it
// again. An ident written later clears it (CheckLaunch).
type UncertainLaunch struct {
	Seat string
	Err  error
}

func (u *UncertainLaunch) Error() string {
	return fmt.Sprintf("%v; its launch is uncertain, so no resume starts another harness beside it: once its pane is closed or proven idle, run munsu restart %s", u.Err, u.Seat)
}

func (u *UncertainLaunch) Unwrap() error { return u.Err }

// errExitedBeforeIdent marks a seat whose pane exited before exec-seat wrote its ident, proving
// the harness never ran so its Launch record can be cleared safely for resume.
var errExitedBeforeIdent = errors.New("exited before it wrote its ident")

// Spawn adds a dynamic seat of role to task id. by is "lead" or the
// requesting seat, whose can_spawn grant the watcher has checked, and req the uuid of that
// seat's request: a request a seat of role was already spawned for gets that seat again. The
// seat is recorded before it spawns, so a failed spawn is retried by resuming.
func Spawn(ctx context.Context, e Env, id, role, text, by, req string) (string, error) {
	if err := ValidateID(id); err != nil {
		return "", err
	}
	wake := false
	defer func() {
		if wake {
			store.WakeWatch(e.Home)
		}
	}()
	lk, err := store.LockTasks(e.Home, []string{id})
	if errors.As(err, new(*store.NoTask)) {
		return "", &refusal.Refusal{Why: "no task " + id, Step: fmt.Sprintf("start it first with munsu start %s -m TEXT, then spawn into it", id)}
	}
	if err != nil {
		return "", err
	}
	defer lk.Unlock()
	t, err := loadLocked(e, id)
	if err != nil {
		return "", err
	}
	for s := range t.Dynamic {
		if st, err := t.seat(s); req != "" && err == nil && st.Request == req && st.Role == role {
			return s, nil
		}
	}
	if err := retired(e, id+"/"+by); err != nil {
		return "", err
	}
	again := "munsu spawn " + id + " " + role
	switch {
	case text == "":
	case by != taskdir.Lead || strings.Contains(text, "\n"):
		// A seat's text stays out of the watcher's log, and a TTY indents each line of an error.
		again += " -m TEXT, TEXT being the text given to -m"
	default:
		again += " -m " + ShellArg(text)
	}
	seat, depth, host, err := t.spawnPlan(e, role, by, again)
	if err != nil {
		return "", err
	}
	release, err := t.markSpawning(seat)
	if err != nil {
		return "", err
	}
	defer release()
	if err := t.dir.Mkdir(string(t.SeatDir(seat))); err != nil {
		return "", err
	}
	// A spawn that wrote the brief and was never recorded leaves it for this seat name.
	if err := t.dir.Remove(t.SeatDir(seat).Brief()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if text != "" {
		brief, err := os.ReadFile(t.dir.Brief())
		if err == nil {
			err = t.dir.WriteFile(t.SeatDir(seat).Brief(), append(brief, "\n"+text+"\n"...), 0o600)
		}
		if err != nil {
			return "", err
		}
	}
	if recorded, err := t.addSeat(ctx, e, host, seat, depth, &taskdir.Seat{Role: role, Request: req}); err != nil {
		// Only a recorded seat respawns on resume; one that failed its record is no seat.
		return map[bool]string{true: seat}[recorded], err
	}
	wake = true
	return seat, nil
}

// addSeat records seat, a new dynamic seat at spawn depth depth whose seat.yaml is s, and spawns
// it; a seat.yaml that names a session to resume, as munsu adopt writes, resumes it. recorded is
// whether task.yaml names the seat, so a resume respawns it.
func (t *Task) addSeat(ctx context.Context, e Env, host pane.Host, seat string, depth int, s *taskdir.Seat) (recorded bool, err error) {
	if t.Dynamic == nil {
		t.Dynamic = map[string]int{}
	}
	t.Dynamic[seat] = depth
	// seat.yaml goes first: a crash before the save leaves the name free, so a replay reuses it.
	if err := cmp.Or(t.dir.WriteYAML(t.SeatDir(seat).SeatYAML(), s), t.save()); err != nil {
		delete(t.Dynamic, seat)
		return false, err
	}
	if err := t.spawn(ctx, e, host, seat, false, false); err != nil {
		return true, fmt.Errorf("%w\nfix it, then resume with munsu start %s", err, t.ID)
	}
	return true, nil
}

// spawnPlan checks that role spawns a seat into t for by, again being the command that retries
// it, and names that seat, its spawn depth and its pane host.
func (t *Task) spawnPlan(e Env, role, by, again string) (string, int, pane.Host, error) {
	r, ok := t.Layout.Roles[role]
	lim, next := t.Layout.Limits, r.Count
	for s := range t.Dynamic {
		if n, ok := taskdir.ParseName(s); ok && n.Role == role && n.Round == 0 {
			next = max(next, n.Index)
		}
	}
	depth, maxDepth := t.Dynamic[by]+1, t.Layout.MaxDepth()
	_, full := t.full()
	switch {
	case !ok && !slices.ContainsFunc(slices.Collect(maps.Values(t.Layout.Roles)), func(r layout.Role) bool { return r.Access != layout.AccessRead && !r.HandIn }):
		return "", 0, nil, fmt.Errorf("layout %s has no role %s, and none of its roles can be spawned: a spawned role is a write role that does not hand in", t.Layout.Name, role)
	case !ok:
		return "", 0, nil, &refusal.Refusal{Why: fmt.Sprintf("layout %s has no role %s", t.Layout.Name, role), Step: "spawn one of its roles"}
	case r.Access == layout.AccessRead || r.HandIn:
		return "", 0, nil, &refusal.Refusal{Why: fmt.Sprintf("role %s is a read or hand-in role, which is never spawned", role), Step: "spawn a worker role"}
	case lim.MaxSeats == 0:
		return "", 0, nil, &refusal.Refusal{Why: fmt.Sprintf("layout %s sets no max_seats, so it spawns no seat", t.Layout.Name), Step: "set limits.max_seats with " + t.layoutEdit()}
	case full != nil:
		return "", 0, nil, full
	case depth > maxDepth:
		return "", 0, nil, &refusal.Refusal{Why: fmt.Sprintf("a seat spawned by %s would be at spawn depth %d, past max_depth %d of layout %s", by, depth, maxDepth, t.Layout.Name), Step: fmt.Sprintf("spawn it as the lead with munsu spawn %s %s, at depth 1", t.ID, role)}
	}
	if err := e.headroom(again); err != nil {
		return "", 0, nil, err
	}
	host, err := e.PaneHost(t, !r.Headless)
	if err != nil {
		return "", 0, nil, err
	}
	name := taskdir.Name{Role: role, Index: next + 1}.String()
	if err := t.ensureAdmission(e, []string{name}, "no new seat of role "+role+" spawns"); err != nil {
		return "", 0, nil, err
	}
	return name, depth, host, nil
}

// record writes each seat's role-only seat.yaml before any of them spawns, so mail to it queues
// until it runs, and a failed spawn is retried by resuming.
func (t *Task) record(seats ...string) error       { return t.recordSeats(true, seats...) }
func (t *Task) recordNoSync(seats ...string) error { return t.recordSeats(false, seats...) }

func (t *Task) recordSeats(syncWrite bool, seats ...string) error {
	write := t.dir.WriteYAMLNoSync
	if syncWrite {
		write = t.dir.WriteYAML
	}
	for _, s := range seats {
		role, _, err := t.role(s)
		if err == nil {
			err = t.dir.Mkdir(string(t.SeatDir(s)))
		}
		if err == nil {
			err = write(t.SeatDir(s).SeatYAML(), &taskdir.Seat{Role: role})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// full refuses one more live seat when the layout's slots and the live dynamic seats fill
// max_seats, and returns the live dynamic seat its step retires, if any. A dynamic seat whose
// seat.yaml cannot be read counts as live, and cannot be retired.
func (t *Task) full() (string, *refusal.Refusal) {
	used, live := t.Layout.Slots(), ""
	var unread []string
	for _, s := range slices.Sorted(maps.Keys(t.Dynamic)) {
		st, err := t.seat(s)
		switch {
		case err != nil:
			used++
			unread = append(unread, s)
		case !st.Retired:
			used++
			live = cmp.Or(live, s)
		}
	}
	if used < t.Layout.Limits.MaxSeats {
		return "", nil
	}
	why := fmt.Sprintf("%s %s max_seats %d", Count(used, "seat"), Plural(used, "fills", "fill"), t.Layout.Limits.MaxSeats)
	switch {
	case live != "":
		return live, &refusal.Refusal{Why: why, Step: fmt.Sprintf("retire one with munsu stop %s --seat %s", t.ID, live)}
	case len(unread) > 0:
		return "", &refusal.Refusal{Why: why, Step: fmt.Sprintf("munsu counts %s of task %s as live, since it cannot read their seat.yaml; raise limits.max_seats with %s", strings.Join(unread, ", "), t.ID, t.layoutEdit())}
	}
	return "", &refusal.Refusal{Why: why, Step: fmt.Sprintf("only a spawned seat can be retired, and task %s has none live; raise limits.max_seats with %s", t.ID, t.layoutEdit())}
}

// layoutEdit is how a limit of t's layout changes: a whole new layout, since the form edits
// roles only, and over a built-in it writes the user layout that overrides it. A running task
// keeps its own copy of the layout.
func (t *Task) layoutEdit() string {
	return fmt.Sprintf("munsu layout edit %s --file PATH, PATH holding the whole new layout, or with --editor; a task started after the edit gets it", t.Layout.Name)
}

// markSpawning holds each seat's marker, so it reads starting until release, which a crash does too.
// The caller holds the task flock and defers release. A seat this Task already holds is
// skipped, and release drops only the markers this call took, so a mark under another is
// a no-op.
func (t *Task) markSpawning(seats ...string) (release func(), err error) {
	var took []string
	release = func() {
		for _, s := range took {
			store.Unflock(t.claims[s])
			delete(t.claims, s)
		}
	}
	if len(seats) > 0 {
		if err := t.dir.Mkdir(filepath.Dir(t.dir.Spawning(seats[0]))); err != nil {
			return nil, err
		}
	}
	for _, s := range seats {
		if t.claims[s] != nil {
			continue
		}
		f, err := store.LockFile(syscall.LOCK_EX, func() (*os.File, error) {
			return t.dir.OpenFile(t.dir.Spawning(s), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
		})
		if err != nil {
			release()
			return nil, err
		}
		if t.claims == nil {
			t.claims = map[string]*os.File{}
		}
		t.claims[s], took = f, append(took, s)
	}
	return release, nil
}

// shouldResume reports whether seat s should resume its prior harness session: not a fresh
// restart, has run before (ident present or s.Ran), has a recorded session, and is not headless.
func (t *Task) shouldResume(s *taskdir.Seat, ran, fresh bool) bool {
	return !fresh && (ran || s.Ran) && s.Session != "" && !t.Layout.Roles[s.Role].Headless
}

// resumeSkips reports whether a resume leaves seat name, whose seat.yaml is s, as it is: it has an
// attention code, is retired, has a verdict, has an active or uncertain launch for its current
// generation, or is a headless writer that was spawned.
func (t *Task) resumeSkips(name string, s *taskdir.Seat) bool {
	if s.Launch != nil && s.Launch.Gen == s.Gen {
		return true
	}
	_, verr := os.Lstat(t.SeatDir(name).Verdict())
	// A headless writer's run is one chargeable turn the watcher starts; only a restart runs it
	// again, whose lead decides.
	_, r, _ := t.role(name)
	return s.Attention != "" || s.Retired || verr == nil || r.Headless && (r.Access == layout.AccessWrite || t.Admitted[name] == s.Gen && s.Collected < s.Gen) && s.Gen > 0
}

func unknownSeat(t *Task, name string) error {
	return &refusal.Refusal{Why: fmt.Sprintf("seat %s/%s: state unknown", t.ID, name), Step: "not respawned"}
}

// spawn starts one seat through exec-seat, unless it is alive. An unknown seat is
// never respawned. fresh is true only during initial createStart, where startBase already
// proved no seat branch exists.
func (t *Task) spawn(ctx context.Context, e Env, host pane.Host, name string, resume, fresh bool) error {
	release, err := t.markSpawning(name)
	if err != nil {
		return err
	}
	defer release()
	roleName, r, err := t.role(name)
	if err != nil {
		return err
	}
	s, err := t.seat(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if resume && t.resumeSkips(name, s) {
		return nil
	}
	// ran: exec-seat wrote an ident, now or before a spawn that failed, so the seat has a
	// session to resume and needs the restart line.
	id, err := t.ident(name)
	ran := err == nil || s.Ran
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return refusal.Lead(fmt.Sprintf("seat %s/%s: ", t.ID, name), err, "not respawned")
	}
	if err == nil {
		switch t.SeatAlive(e, host, name, id) {
		case proc.Alive:
			return nil
		case proc.Unknown:
			return unknownSeat(t, name)
		}
		if err := e.notLeft(t, host, name); err != nil {
			return err
		}
		// A resumed seat's pane may still be open, its pid running another program.
		if resume {
			if err := t.Kill(e, host, name); err != nil {
				return err
			}
		}
	}
	s.Role = roleName
	if s.Harness == "" {
		if len(r.Harness) == 0 {
			return &refusal.Refusal{Why: fmt.Sprintf("seat %s/%s: role %s has no harness in tasks/%s/layout.yaml", t.ID, name, roleName, t.ID), Step: "not respawned: set one there, or munsu stop " + t.ID}
		}
		n, _ := taskdir.ParseName(name)
		s.Harness = r.Harness[(n.Index-1)%len(r.Harness)]
	}
	sd := t.SeatDir(name)
	// The run of a headless seat that ran (or had an interrupted launch with partial output) and
	// is not yet counted is counted before its output goes, so a restart keeps what it spent.
	if r.Headless && s.Collected < s.Gen {
		hasLaunch := s.Launch != nil && s.Launch.Gen == s.Gen
		_, outErr := os.Lstat(sd.HeadlessOut())
		if id.PID != 0 || (hasLaunch && outErr == nil) {
			if _, _, _, err := t.Collect(e, name, s); err != nil {
				return fmt.Errorf("seat %s: count what its last run spent: %w", t.tag(name), err)
			}
		}
	}
	turn, cut := t.cut[name]
	if !cut {
		turn = t.openTurn(e, name, s)
	}
	t.tellAgain(e, name, turn)
	if t.capped(e, name) && (!r.Headless || t.Admitted[name] != s.Gen+1) {
		return budgetStop("seat "+t.tag(name), "generation was not admitted", "run munsu restart "+t.tag(name))
	}
	if s.Tmp == "" {
		s.Tmp = e.Home.Tmp(seatTmp())
	}
	rt, err := t.dir.Root()
	if err != nil {
		return err
	}
	defer rt.Close()
	for _, d := range []string{sd.Outbox(), sd.Ack(), sd.ReqIn(), sd.Inbox(), sd.Handin(), sd.Req(), sd.Files(), t.SeatDir(taskdir.Lead).Inbox()} {
		if err := mkdirAt(rt, t.dir, d); err != nil {
			return err
		}
	}
	if err := t.tree(ctx, e, name, s, resume, fresh); err != nil {
		return err
	}
	// Made after the tree, so a seat whose tree failed, and has no seat.yaml naming it, leaves
	// none.
	if err := cmp.Or(os.MkdirAll(e.Home.Tmp(), 0o700), taskdir.MkdirIn(e.Home.Tmp(), s.Tmp)); err != nil {
		return err
	}
	if copied, err := t.settleCopy(e, name, s); err != nil {
		return err
	} else if copied {
		ran, s.Ran = true, true
	}
	// A headless run is one turn: each takes a fresh session. A pending fork takes a fresh one
	// too, so no launch resumes the source's id or a copy that was never made. A pending rewind
	// keeps the id its cut copy goes into.
	if rewinding := s.Rewinding() != nil; rewinding {
		if err := t.rewindable(e, name, s); err != nil {
			return err
		}
		s.Resume = false
	} else if s.Resume = !s.Forking() && t.shouldResume(s, ran, false); !s.Resume {
		s.Session, s.Adopted = NewUUID(), nil
	}
	s.Ran = s.Resume
	s.Prompt = firstLine
	if ran {
		s.Prompt = restartLine
	}
	if s.Forking() {
		if err := t.forkable(e, s.Fork); err != nil {
			return refusal.Lead("seat "+t.tag(name)+" forks "+s.Fork.From()+": ", err, "")
		}
		s.Prompt = forkLine
	}
	// The conversation is told until one launch on the copy has started.
	rewound := s.Rewound()
	if rewound != nil {
		s.Prompt = rewindLine
	}
	if s.Prompt != firstLine && r.CanStart {
		s.Prompt += startLine
	}
	s.ClearLaunch()
	s.Gen++
	a, err := harness.Load(s.Harness, e.Home.Harnesses())
	if err != nil {
		return err
	}
	sp := t.harnessSpawn(name, s)
	if err := a.Prepare(sp, rt); err != nil {
		return t.resumeErr(name, err)
	}
	if _, err := t.seatEnv(e, name, s, a, sp); err != nil {
		return err
	}
	if err := t.gitconfig(ctx, e, rt, name); err != nil {
		return err
	}
	// On initial fresh createStart, the seat dir was just created so none of the prior run's
	// screen/ident files exist; skip five syscalls per seat.
	clearOld := func() error {
		if fresh {
			return nil
		}
		old := []string{sd.Ident(), sd.Last(), sd.Screen(), sd.HeadlessOut(), sd.HeadlessErr()}
		if s.Rewinding() == nil {
			old = append(old, sd.Cut())
		}
		for _, f := range old {
			if err := removeAt(rt, t.dir, f); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return nil
	}
	// A headless seat removes the prior generation's ident and output before writing the new
	// generation, so a crash or concurrent reader never pairs the new Gen with the old run's
	// ident/output (RunWaits ignores Collected >= Gen if a crash lands before SeatYAML writes).
	if r.Headless {
		if err := clearOld(); err != nil {
			return err
		}
		if err := writeYAMLAt(rt, t.dir, sd.SeatYAML(), s); err != nil {
			return err
		}
		e.event(t.dir, t.launched(name, s, a, sp))
		return nil
	}
	if err := writeYAMLAt(rt, t.dir, sd.SeatYAML(), s); err != nil {
		return err
	}
	e.event(t.dir, t.launched(name, s, a, sp))
	if err := clearOld(); err != nil {
		return err
	}
	// Persist pre-launch intent before calling host.Spawn so a crash mid-spawn is detectable.
	s.Launch = &taskdir.Launch{Gen: s.Gen, At: e.Sys.now().UTC(), Owner: e.selfIdent(), State: taskdir.LaunchPending}
	if err := t.dir.WriteYAML(sd.SeatYAML(), s); err != nil {
		return err
	}
	// Spawns take a home-wide lock: first-time tmux session creation and the herdr workspace
	// record race across tasks and processes.
	pid, err := func() (int, error) {
		lf, err := lockSpawn(e)
		if err != nil {
			return 0, err
		}
		defer store.Unflock(lf)
		return host.Spawn(t.addr(name), sp.Cwd, sd.Transcript(), []string{"munsu", "exec-seat", t.ID, name})
	}()
	if err != nil {
		s.ClearLaunch()
		_ = t.dir.WriteYAML(sd.SeatYAML(), s)
		return err
	}
	if err := t.awaitIdent(e, host, name, proc.Ident{PID: pid}); err != nil {
		// A pane that exited with no ident never ran its harness; any other failure leaves a
		// harness that may run, so its launch is uncertain, which no resume replays.
		if errors.Is(err, errExitedBeforeIdent) {
			s.ClearLaunch()
			_ = t.dir.WriteYAML(sd.SeatYAML(), s)
			return err
		}
		s.Launch.State = taskdir.LaunchUncertain
		if werr := t.dir.WriteYAML(sd.SeatYAML(), s); werr != nil {
			return errors.Join(err, werr)
		}
		return &UncertainLaunch{Seat: t.tag(name), Err: err}
	}
	s.ClearLaunch()
	if rewound != nil && rewound.Gen == 0 {
		rewound.Gen = s.Gen
	}
	return t.dir.WriteYAML(sd.SeatYAML(), s)
}

func relInDir(d taskdir.Dir, p string) (string, error) {
	rel, err := filepath.Rel(string(d), p)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%s is not inside task dir %s", p, d)
	}
	return rel, nil
}

func namedInDir(d taskdir.Dir, err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) && !filepath.IsAbs(pe.Path) {
		return &fs.PathError{Op: pe.Op, Path: filepath.Join(string(d), pe.Path), Err: pe.Err}
	}
	return err
}

func mkdirAt(rt *os.Root, d taskdir.Dir, p string) error {
	rel, err := relInDir(d, p)
	if err != nil {
		return err
	}
	return namedInDir(d, rt.MkdirAll(rel, 0o700))
}

func removeAt(rt *os.Root, d taskdir.Dir, p string) error {
	rel, err := relInDir(d, p)
	if err != nil {
		return err
	}
	return namedInDir(d, rt.Remove(rel))
}

func writeFileAtNoSync(rt *os.Root, d taskdir.Dir, p string, data []byte, perm fs.FileMode) error {
	rel, err := relInDir(d, p)
	if err != nil {
		return err
	}
	return namedInDir(d, store.WriteFileAtNoSync(rt, rel, data, perm))
}

func writeYAMLAt(rt *os.Root, d taskdir.Dir, p string, v any) error {
	rel, err := relInDir(d, p)
	if err != nil {
		return err
	}
	data, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	return namedInDir(d, store.WriteFileAt(rt, rel, data, 0o600))
}

func writeYAMLAtNoSync(rt *os.Root, d taskdir.Dir, p string, v any) error {
	rel, err := relInDir(d, p)
	if err != nil {
		return err
	}
	data, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	return namedInDir(d, store.WriteFileAtNoSync(rt, rel, data, 0o600))
}

func openFileAt(rt *os.Root, d taskdir.Dir, p string, flag int, perm fs.FileMode) (*os.File, error) {
	rel, err := relInDir(d, p)
	if err != nil {
		return nil, err
	}
	retryCreate := flag&os.O_CREATE != 0 && flag&os.O_EXCL == 0
	for attempt := 0; ; attempt++ {
		f, err := rt.OpenFile(rel, flag, perm)
		if !retryCreate || !errors.Is(err, fs.ErrNotExist) || attempt >= 7 {
			return f, namedInDir(d, err)
		}
		if parent := filepath.Dir(rel); parent != "." {
			if _, serr := rt.Stat(parent); serr != nil {
				return nil, namedInDir(d, err)
			}
		}
	}
}

// lockSpawn takes the home-wide spawn.lock; store.Unflock releases it.
func lockSpawn(e Env) (*os.File, error) { return lockFile(e.Home.SpawnLock()) }

func lockFile(path string) (*os.File, error) {
	return store.LockFile(syscall.LOCK_EX, func() (*os.File, error) {
		return os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	})
}

// seatBranch is the branch munsu makes for seat of task id; isSeatBranch tells whether branch
// is one of task id's.
func seatBranch(id, seat string) string { return "munsu/" + id + "-" + seat }

func isSeatBranch(id, branch string) bool {
	seat, ok := strings.CutPrefix(branch, seatBranch(id, ""))
	_, named := taskdir.ParseName(seat)
	return ok && named
}

// seatTmp names a seat's fresh TMPDIR under the home's tmp; tmpRE matches only such names, and
// tmpShape tells them.
func seatTmp() string { return hex.EncodeToString(random(4)) }

var tmpRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[0-9a-f]{8}$`) })

const tmpShape = "<8 hex digits>"

// tree acquires a writer's tree once and verifies or adopts it after (full Adopt with fsck on
// resume, VerifyFast on normal restart), and gives a reader a fresh tree of its own at its
// round's sha every spawn.
func (t *Task) tree(ctx context.Context, e Env, name string, s *taskdir.Seat, adopt, fresh bool) error {
	_, r, _ := t.role(name)
	proj := e.Config.Projects[t.Project]
	dest := filepath.Join(t.trees, name)
	if r.Access == layout.AccessNone {
		return t.dir.Mkdir(t.SeatDir(name).Work())
	}
	prov, p, err := t.provider(e, s.Provider, name, t.deliver(e))
	if err != nil {
		return err
	}
	s.Provider = prov
	inPrimary := s.Caps().InPrimary
	if r.Access == layout.AccessWrite && s.Tree.Path != "" {
		var path string
		if inPrimary {
			path, err = t.primary(e)
		} else {
			var tree worktree.Tree
			tree, err = t.owned(ctx, e, name, s)
			path = tree.Path
		}
		if err == nil && path == "" {
			err = fmt.Errorf("seat %s/%s tree failed adoption: %s is gone", t.ID, name, s.Tree.Path)
		}
		if err != nil {
			return err
		}
		verify := worktree.VerifyFast
		if adopt {
			verify = worktree.Adopt
		}
		if s.Tree, err = verify(ctx, e.Git("", proj.CacheEnv), p, path); err != nil {
			if inPrimary {
				err = t.gone(e, err)
			}
			return refusal.Lead(fmt.Sprintf("seat %s/%s tree failed adoption: ", t.ID, name), err, "")
		}
		gitDir, err := t.gitDir(ctx, e, name, s.Tree)
		if err != nil {
			return err
		}
		return clearLocks(e, gitDir)
	}
	spec := worktree.Spec{Primary: proj.Path, Dest: dest, Branch: seatBranch(t.ID, name), Base: t.BaseSha, Fresh: fresh && !adopt && s.Tree.Path == ""}
	var local []worktree.Local
	if r.Access == layout.AccessRead {
		rd, ok, err := t.ReaderRound(name)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("reader %s/%s is not in the open round", t.ID, name)
		}
		// Before the tree it has goes, so a file that cannot be copied costs it nothing.
		if local, err = e.Copied(ctx, t.Project, rd.Sha); err != nil {
			return err
		}
		if s.Tree.Path != "" {
			tree, err := t.owned(ctx, e, name, s)
			if err == nil {
				err = t.release(ctx, e, name, s, tree, t.deliver(e))
			}
			if err != nil {
				return err
			}
		}
		// Each spawn picks a reader's provider afresh, as its tree is fresh.
		if prov, p, err = t.provider(e, "", name, t.deliver(e)); err != nil {
			return err
		}
		s.Provider = prov
		spec = worktree.Spec{Primary: proj.Path, Dest: dest, Sha: rd.Sha, Reader: true}
	} else {
		if s.Branch = spec.Branch; inPrimary {
			s.Branch = t.BaseBranch
		}
		// A worker's branch forks from the hand-in seat's, which spawns first. A
		// harness verify task has writers and no hand-in seat.
		if hs := t.HandinSeat(); !r.HandIn && hs != "" {
			if spec.Base, err = t.Tip(ctx, e, hs); err != nil {
				return refusal.Lead(fmt.Sprintf("seat %s/%s forks from the hand-in seat's branch: ", t.ID, name), err, "")
			}
		}
		// A forked seat's branch starts at its source's commit; the task's base stays the
		// source's, so a hand-in's diff still shows the commits it inherited.
		if s.Fork != nil {
			spec.Base = s.Fork.Tip
		}
		if !inPrimary {
			if local, err = e.Copied(ctx, t.Project, spec.Base); err != nil {
				return err
			}
		}
	}
	// trees/ is munsu's own; the dirs below it are in a seat-writable root.
	if err := cmp.Or(os.MkdirAll(filepath.Dir(t.trees), 0o700), taskdir.MkdirIn(filepath.Dir(t.trees), filepath.Dir(dest))); err != nil {
		return err
	}
	if s.Tree, err = p.Acquire(ctx, spec); err != nil {
		return err
	}
	if !inPrimary {
		if _, err := store.Inside(s.Tree.Path, t.trees); err != nil {
			return refusal.Lead(fmt.Sprintf("seat %s/%s: worktree provider %s returned a tree munsu cannot release: ", t.ID, name, prov), err, fmt.Sprintf("nothing recorded; remove that tree by hand, and have %s place it at %s", prov, dest))
		}
	}
	if err := worktree.Place(s.Tree.Path, local); err != nil {
		// Nothing records the tree yet, so it goes, and the next spawn makes it again.
		err = errors.Join(err, p.Release(ctx, s.Tree))
		s.Tree = worktree.Tree{}
		return refusal.Lead(fmt.Sprintf("seat %s/%s: copy_ignored of project %s: ", t.ID, name, t.Project), err, fmt.Sprintf("take the file out of projects.%s.copy_ignored with %s, or free its place in the branch", t.Project, EditConfig))
	}
	// Persisted without fsync so a mid-spawn failure still records s.Tree for cleanup;
	// spawn's own WriteYAML performs the full fsynced commit.
	return t.dir.WriteYAMLNoSync(t.SeatDir(name).SeatYAML(), s)
}

// clearLocks removes the tree's git lock files older than boot.
func clearLocks(e Env, gitDir string) error {
	locks, _ := filepath.Glob(filepath.Join(gitDir, "*.lock"))
	if len(locks) == 0 {
		return nil
	}
	boot, err := e.Sys.probe(1)
	if err != nil {
		return err
	}
	for _, l := range locks {
		if fi, err := os.Lstat(l); err == nil && fi.ModTime().Before(boot.Start) {
			if err := store.RemoveAll(gitDir, l); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *Task) harnessSpawn(name string, s *taskdir.Seat) harness.Spawn {
	_, r, _ := t.role(name)
	var source string
	rewinding := s.Rewinding() != nil
	switch {
	case rewinding:
		source = t.SeatDir(name).Cut()
	case s.Forking():
		source = s.Fork.Session
	}
	return harness.Spawn{Source: source, Rewind: rewinding, Session: s.Session, Cwd: cmp.Or(s.Tree.Path, t.SeatDir(name).Work()), Prompt: t.prompt(name, s),
		CfgDir: t.SeatDir(name).Cfg(), Resume: s.Resume && !r.Headless, Isolate: r.Access != layout.AccessWrite || !r.ProjectConfig, RoleArgs: r.Args,
		Model: r.Model, Effort: r.Effort, Headless: r.Headless}
}

// headlessLine tells a headless reader how its run ends, as it has no pane to be rung in;
// headlessWriteLine tells a headless writer, whose reply hands in nothing.
const (
	headlessLine      = " Headless: end with munsu done PASS|FAIL|BLOCKED -m reasons (or start final reply with PASS|FAIL|BLOCKED + reasons)."
	headlessWriteLine = " Headless: commit and run munsu done -m summary before ending; reply alone hands in nothing."
)

// prompt is s's prompt for name: a headless seat's takes the line of its access.
func (t *Task) prompt(name string, s *taskdir.Seat) string {
	if _, r, _ := t.role(name); r.Headless && r.Access == layout.AccessWrite {
		return s.Prompt + headlessWriteLine
	} else if r.Headless {
		return s.Prompt + headlessLine
	}
	return s.Prompt
}

func (t *Task) resumeErr(name string, err error) error {
	if errors.Is(err, harness.ErrNoSession) {
		return refusal.Lead(fmt.Sprintf("seat %s/%s: ", t.ID, name), err, fmt.Sprintf("start it fresh with munsu restart %s/%s --fresh", t.ID, name))
	}
	return err
}

var envAllow = []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TERM", "LANG", "TZ"}

// seatEnv is the one core seat env: the spawner builds it to fail before the
// pane opens, and exec-seat execs with it.
func (t *Task) seatEnv(e Env, name string, s *taskdir.Seat, a *harness.Adapter, sp harness.Spawn) (map[string]string, error) {
	env := map[string]string{}
	for _, kv := range e.Environ {
		if k, v, _ := strings.Cut(kv, "="); slices.Contains(envAllow, k) || strings.HasPrefix(k, "LC_") {
			env[k] = v
		}
	}
	proj := e.Config.Projects[t.Project]
	for _, k := range proj.CacheEnv {
		env[k] = e.Home.Cache(t.ID, name, k)
		if err := cmp.Or(os.MkdirAll(e.Home.Cache(), 0o700), taskdir.MkdirIn(e.Home.Cache(), env[k])); err != nil {
			return nil, err
		}
	}
	if slices.Contains(proj.CacheEnv, "GOMODCACHE") {
		mc := cmp.Or(e.getenv("GOMODCACHE"), filepath.Join(cmp.Or(e.getenv("GOPATH"), filepath.Join(e.getenv("HOME"), "go")), "pkg", "mod"))
		env["GOPROXY"] = "file://" + mc + "/cache/download," + cmp.Or(e.getenv("GOPROXY"), "https://proxy.golang.org,direct")
		env["GOFLAGS"] = "-modcacherw"
	}
	ae, err := a.Env(sp, e.Environ)
	for k, v := range ae {
		env[k] = v
	}
	env[TaskEnv], env[SeatEnv], env[harness.GenEnv] = t.ID, name, strconv.Itoa(s.Gen)
	env["MUNSU_BRIEF"], env["MUNSU_ROLE"] = t.SeatDir(name).Brief(), t.dir.Role(s.Role)
	if _, err := os.Lstat(env["MUNSU_BRIEF"]); errors.Is(err, fs.ErrNotExist) {
		env["MUNSU_BRIEF"] = t.dir.Brief()
	} else if err != nil {
		return nil, err
	}
	env[harness.BusyEnv] = t.SeatDir(name).Busy()
	env["TMPDIR"] = s.Tmp
	maps.Copy(env, pane.Fence(s.Tmp))
	env["GIT_CONFIG_NOSYSTEM"], env["GIT_ATTR_NOSYSTEM"], env["GIT_CONFIG_GLOBAL"] = "1", "1", t.SeatDir(name).GitConfig()
	env[worktree.ConfigEnv] = "'" + worktree.NoMaintenance + "'"
	if t.Layout.Roles[s.Role].Access == layout.AccessWrite {
		n, m := t.Identity(name)
		env["GIT_AUTHOR_NAME"], env["GIT_AUTHOR_EMAIL"], env["GIT_COMMITTER_NAME"], env["GIT_COMMITTER_EMAIL"] = n, m, n, m
	}
	env["PATH"] = store.FilteredPATH(env["PATH"], e.Home.SeatRoots())
	return env, err
}

// gitconfig writes the munsu-made gitconfig: the Human's identity and aliases, the
// credential.helper reset and gc.auto=0. Its git calls run to completion past ctx's end.
// On restart, an existing gitconfig is reused without spawning git.
// globalGitConfigPaths returns the existing global gitconfig files in git's precedence order
// (XDG first, then ~/.gitconfig, or GIT_CONFIG_GLOBAL alone when set).
func globalGitConfigPaths(e Env) []string {
	if p := e.getenv("GIT_CONFIG_GLOBAL"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return []string{p}
		}
		return nil
	}
	home := e.getenv("HOME")
	if home == "" {
		return nil
	}
	var paths []string
	xdg := e.getenv("XDG_CONFIG_HOME")
	if xdg == "" {
		xdg = filepath.Join(home, ".config")
	}
	if p := filepath.Join(xdg, "git", "config"); func() bool { _, err := os.Stat(p); return err == nil }() {
		paths = append(paths, p)
	}
	if p := filepath.Join(home, ".gitconfig"); func() bool { _, err := os.Stat(p); return err == nil }() {
		paths = append(paths, p)
	}
	return paths
}

func hasGlobalGitConfig(e Env) bool {
	return len(globalGitConfigPaths(e)) > 0
}

// parseGlobalGitConfigFast extracts user.name, user.email, and alias.* entries from standard
// global gitconfig files in pure Go without spawning git. Any include/includeIf directive,
// continuation/escape/quote edge case, or unreadable file returns ok=false so gitconfig falls
// back to git config --global for exact parity.
func parseGlobalGitConfigFast(paths []string) ([][2]string, bool) {
	var kv [][2]string
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil || len(b) > 256<<10 {
			return nil, false
		}
		section := ""
		for line := range strings.Lines(string(b)) {
			s := strings.TrimSpace(line)
			if s == "" || s[0] == '#' || s[0] == ';' {
				continue
			}
			// Bail on line continuation so git handles multi-line values.
			if strings.HasSuffix(s, "\\") {
				return nil, false
			}
			if s[0] == '[' {
				end := strings.IndexByte(s, ']')
				if end < 0 {
					return nil, false
				}
				rest := strings.TrimSpace(s[end+1:])
				if rest != "" && rest[0] != '#' && rest[0] != ';' {
					return nil, false
				}
				hdr := strings.TrimSpace(s[1:end])
				// Subsection headers like [includeIf "..."] or [user "sub"]: bail on include*,
				// and ignore subsections of user/alias (user.name/email and alias.* have none).
				if sp := strings.IndexAny(hdr, " \t\"."); sp >= 0 {
					base := strings.ToLower(strings.TrimSpace(hdr[:sp]))
					if base == "include" || base == "includeif" || base == "alias" {
						return nil, false
					}
					section = ""
					continue
				}
				sec := strings.ToLower(hdr)
				if sec == "include" || sec == "includeif" {
					return nil, false
				}
				section = sec
				continue
			}
			if section != "user" && section != "alias" {
				continue
			}
			k, v, ok := strings.Cut(s, "=")
			if !ok {
				return nil, false
			}
			key := strings.ToLower(strings.TrimSpace(k))
			if section == "user" && key != "name" && key != "email" {
				continue
			}
			if key == "" {
				return nil, false
			}
			val := strings.TrimSpace(v)
			// Bail on quotes, escapes, or inline comments so git's exact unquoting runs.
			if strings.ContainsAny(val, "\"\\#;") {
				return nil, false
			}
			kv = append(kv, [2]string{section + "." + key, val})
		}
	}
	return kv, true
}

func (t *Task) gitconfig(ctx context.Context, e Env, rt *os.Root, name string) error {
	if _, err := os.Lstat(t.SeatDir(name).GitConfig()); err == nil {
		return nil
	}
	var kv [][2]string
	if paths := globalGitConfigPaths(e); len(paths) > 0 {
		if fast, ok := parseGlobalGitConfigFast(paths); ok {
			kv = fast
		} else {
			ctx = context.WithoutCancel(ctx)
			// With -z each entry is key, newline, value, then NUL, so a value may hold a newline.
			out, _ := e.Git("", nil).Run(ctx, "config", "--global", "-z", "--get-regexp", `^(user\.(name|email)|alias\..*)$`)
			for _, ent := range strings.Split(out, "\x00") {
				if k, v, ok := strings.Cut(ent, "\n"); ok {
					kv = append(kv, [2]string{k, v})
				}
			}
		}
	}
	kv = append(kv, [2]string{"credential.helper"}, [2]string{"gc.auto", "0"})
	text, err := gitconfigText(kv)
	if err != nil {
		return err
	}
	return writeFileAtNoSync(rt, t.dir, t.SeatDir(name).GitConfig(), []byte(text), 0o600)
}

// gitconfigText is kv as a config file: one section header and one quoted value per entry.
func gitconfigText(kv [][2]string) (string, error) {
	var b strings.Builder
	for _, c := range kv {
		first, last := strings.IndexByte(c[0], '.'), strings.LastIndexByte(c[0], '.')
		if first < 1 || last == len(c[0])-1 {
			return "", fmt.Errorf("git config key %q has no section and name", c[0])
		}
		section := c[0][:first]
		if last > first {
			section += ` "` + gitQuote(c[0][first+1:last]) + `"`
		}
		fmt.Fprintf(&b, "[%s]\n\t%s = \"%s\"\n", section, c[0][last+1:], gitQuote(c[1]))
	}
	return b.String(), nil
}

// gitQuote escapes s for the inside of a double-quoted git config value.
func gitQuote(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`).Replace(s)
}

type SpawnError struct {
	Seat string
	Err  error
}

func (e *SpawnError) Error() string { return e.Err.Error() }
func (e *SpawnError) Unwrap() error { return e.Err }

func spawnErr(seat string, err error) error {
	if err == nil {
		return nil
	}
	return &SpawnError{seat, err}
}

// KidError is the failed resume of a standing task's child ID; the seat spawns inside it are
// the child's.
type KidError struct {
	ID  string
	Err error
}

func (e *KidError) Error() string { return e.Err.Error() }
func (e *KidError) Unwrap() error { return e.Err }

// SpawnFailures lists the seat spawns inside err, however it joins or wraps them, but not inside
// a KidError.
func SpawnFailures(err error) []*SpawnError {
	switch e := err.(type) {
	case *SpawnError:
		return []*SpawnError{e}
	case *KidError:
		return nil
	case interface{ Unwrap() []error }:
		var out []*SpawnError
		for _, c := range e.Unwrap() {
			out = append(out, SpawnFailures(c)...)
		}
		return out
	case interface{ Unwrap() error }:
		return SpawnFailures(e.Unwrap())
	}
	return nil
}

// Unspawned lists the errors in err that are not a seat's failed spawn, each whole; a KidError
// is one.
func Unspawned(err error) []error {
	switch e := err.(type) {
	case nil, *SpawnError:
		return nil
	case *KidError:
		return []error{e}
	case interface{ Unwrap() []error }:
		var out []error
		for _, c := range e.Unwrap() {
			out = append(out, Unspawned(c)...)
		}
		return out
	case interface{ Unwrap() error }:
		if len(SpawnFailures(e.Unwrap())) > 0 {
			return Unspawned(e.Unwrap())
		}
	}
	return []error{err}
}

// awaitIdent checks the ident exec-seat writes against the pid of spawned, the pane Spawn made.
// A seat whose process has already exited is the watcher's to report as an exit. One
// whose pane died with no ident never ran its harness: exec-seat refused, and the pane's last
// screen, its wrapped lines joined where the host can, holds why, and is saved as the seat's
// last.txt, the screen ls reads. The pane, asked at most every panePoll, is read before the
// ident, so a seat that wrote one and then exited is not taken for one that never ran; an ident
// found is checked against a fresh ask, each tick until its pid runs the recorded program. A
// seat whose pid runs another one past identWait stands, as its ident is written, once its
// pane's pid has matched a fresh ask or the last ask's host did not fail.
func (t *Task) awaitIdent(e Env, host pane.Host, name string, spawned proc.Ident) error {
	var died, execing, matched bool
	var asked time.Time
	var unreadIdent, hostFail error
	err := e.Sys.waitFor(e.Sys.identWait, e.Sys.identTick, func() (bool, error) {
		if e.Sys.now().Sub(asked) >= panePoll {
			pid, err := host.PanePID(t.addr(name), spawned)
			died, asked = errors.Is(err, pane.ErrGone) || err == nil && pid == 0, e.Sys.now()
		}
		id, err := t.ident(name)
		// A read that fails keeps what the last one found; an ident gone proves no exec-seat.
		if unreadIdent = nil; errors.Is(err, fs.ErrNotExist) {
			execing = false
		} else if err != nil {
			unreadIdent = err
		}
		if err == nil {
			pid, err := host.PanePID(t.addr(name), spawned)
			dead := errors.Is(err, pane.ErrGone) || err == nil && pid == 0
			hostErr := err != nil && !dead
			if hostFail = nil; hostErr {
				err = fmt.Errorf("seat %s/%s: ask its pane's pid: %w", t.ID, name, err)
				hostFail = err
			}
			matched = matched || err == nil && pid == id.PID
			if err == nil && pid != id.PID {
				err = fmt.Errorf("seat %s/%s: ident pid %d is not the pane pid %d", t.ID, name, id.PID, pid)
			}
			// One probe: a zombie reaped between two would read neither defunct nor gone.
			got, perr := e.Sys.probe(id.PID)
			if err != nil && (errors.Is(perr, proc.ErrNoProcess) || dead && perr == nil && got.DefunctOf(id)) {
				return true, nil
			}
			// exec-seat writes the ident before it execs the harness, and a harness run through env
			// or an interpreter execs again, so a stop before the pid runs the recorded program would
			// prove one program and find another: the seat has started once it does. A defunct read
			// of its start is mid-exec too. A failed read proves nothing; a dead pane's is waited past
			// till its process reads gone or defunct.
			mid := got.Defunct || !proc.SameProgram(got.Program, id.Program)
			unread := perr != nil && !errors.Is(perr, proc.ErrNoProcess)
			if execing = unread && (err == nil || dead || hostErr) || (err == nil || hostErr) && perr == nil && got.SameStart(id) && mid; execing {
				return false, nil
			}
			return true, err
		}
		// A pane dead with no ident never ran its harness; an ident read that fails is waited past.
		if died && errors.Is(err, fs.ErrNotExist) {
			read := func(a pane.Addr, id proc.Ident, n int) ([]string, error) {
				s, err := host.Read(a, id, n)
				return s.Lines, err
			}
			if j := host.Can().ReadJoined; j != nil {
				read = j
			}
			screen, err := read(t.addr(name), spawned, ScreenLines)
			if err != nil || len(screen) == 0 {
				return true, fmt.Errorf("seat %s/%s %w, and its pane closed with it, so munsu could not read why", t.ID, name, errExitedBeforeIdent)
			}
			t.dir.WriteFile(t.SeatDir(name).Last(), []byte(strings.Join(screen, "\n")+"\n"), 0o600)
			ev := redact.Screen(screen)
			if ev == "" {
				return true, fmt.Errorf("seat %s/%s %w, and its screen is empty, so munsu could not read why", t.ID, name, errExitedBeforeIdent)
			}
			return true, fmt.Errorf("seat %s/%s %w:%s", t.ID, name, errExitedBeforeIdent, ev)
		}
		return false, nil
	})
	if errors.Is(err, errNotWithin) && execing && !matched && hostFail != nil {
		return hostFail
	}
	if errors.Is(err, errNotWithin) && execing {
		return nil
	}
	if errors.Is(err, errNotWithin) && unreadIdent != nil {
		return fmt.Errorf("seat %s/%s: read its ident: %w", t.ID, name, unreadIdent)
	}
	if errors.Is(err, errNotWithin) {
		look, err := host.AttachCmd(t.addr(name), spawned)
		if err != nil {
			look = "munsu attach " + t.tag(name)
		}
		return &refusal.Refusal{Why: fmt.Sprintf("seat %s/%s wrote no ident within %s", t.ID, name, e.Sys.identWait), Step: "look with " + look}
	}
	return err
}

// ExecSeat is the hidden exec-seat: build the allowlisted env, write ident, then exec the
// harness.
func ExecSeat(e Env, id, name string) error {
	if e.Seat != "" && (e.Task != id || e.Seat != name) {
		return &refusal.Refusal{
			Why:  fmt.Sprintf("seat %s/%s may not exec-seat %s/%s", e.Task, e.Seat, id, name),
			Step: "exec-seat is reserved for spawning the target seat itself",
		}
	}
	t, err := Load(e, id)
	if err != nil {
		return err
	}
	s, err := t.seat(name)
	if err != nil {
		return err
	}
	a, err := harness.Load(s.Harness, e.Home.Harnesses())
	if err != nil {
		return err
	}
	sp := t.harnessSpawn(name, s)
	env, err := t.seatEnv(e, name, s, a, sp)
	if err != nil {
		return err
	}
	argv, err := a.Argv(sp)
	if err != nil {
		return err
	}
	bin, err := store.LookPath(argv[0], env["PATH"])
	if err != nil {
		return &refusal.Refusal{Why: fmt.Sprintf("seat %s/%s cannot run %s, which is not an executable on the filtered PATH", t.ID, name, argv[0]), Step: fmt.Sprintf("install it, then run munsu restart %s/%s", t.ID, name)}
	}
	me, err := e.Sys.probe(os.Getpid())
	if err != nil {
		return err
	}
	me.Program = a.Command[0]
	if err := t.dir.WriteYAML(t.SeatDir(name).Ident(), me); err != nil {
		return err
	}
	var list []string
	for k, v := range env {
		list = append(list, k+"="+v)
	}
	return e.Sys.execve(bin, argv, list)
}

func (t *Task) Kill(e Env, host pane.Host, name string) error {
	_, _, err := t.kill(e, host, name)
	return err
}

// kill closes the panes of seats names in order, then ends what each seat started, which a seat
// that ignored its pane's hangup, or a member of its group that did, leaves running. A seat's
// group is read before its pane closes: the close proves the pane's process by its identity,
// which a process killed first would no longer have. Every closed seat's group then shares one
// hangup wait. kill returns how many seats, in order, had their panes closed, those of them whose
// groups it did not end, and the first failure: of a group's end, else of the next seat's close.
func (t *Task) kill(e Env, host pane.Host, names ...string) (int, []string, error) {
	var gs []*ending
	var err error
	for _, name := range names {
		id, ok, perr := t.proof(e, host, name)
		group, gerr := e.group(id, ok)
		if gerr = cmp.Or(perr, gerr); gerr != nil {
			err = refusal.Lead("seat "+t.tag(name)+": ", gerr, "")
			break
		}
		var foreign bool
		if !t.Headless(name) {
			if foreign, err = t.closePane(e, host, name, id); err != nil {
				break
			}
		}
		gs = append(gs, &ending{name: name, program: id.Program, group: group, foreign: foreign})
	}
	unended, gerr := t.endGroups(e, gs)
	return len(gs), unended, cmp.Or(gerr, err)
}

// proof is the ident that proves seat name's process for its kill, and whether that process
// still runs: the recorded one, or, when its pid keeps the recorded start time as another
// program, as after an exec, and is still its pane's own process, the recorded pid and start
// with that program. A seat that wrote no ident has the zero one.
func (t *Task) proof(e Env, host pane.Host, name string) (proc.Ident, bool, error) {
	rec, err := t.ident(name)
	if errors.Is(err, fs.ErrNotExist) {
		return proc.Ident{}, false, nil
	}
	if err != nil {
		return rec, false, err
	}
	id, s := proc.Now(rec, e.Sys.probe)
	if id.Program != rec.Program && t.SeatAlive(e, host, name, id) != proc.Alive {
		return rec, false, nil
	}
	return id, s == proc.Alive, nil
}

// closePane saves the screen and closes the seat's pane when id, its proof, matches the pane's
// process. A dead seat, or one that wrote no ident, only has a kept pane closed: an empty ident
// matches no live process, and a pane running another process is left open with a warning, as
// is any other pane under the seat's tag. An unknown one refuses. It reports whether the pane
// ran another process, whose seat's recorded group then proves nothing.
func (t *Task) closePane(e Env, host pane.Host, name string, id proc.Ident) (bool, error) {
	state := proc.Dead
	if id.PID != 0 {
		state = host.Alive(t.addr(name), id)
	}
	if list := host.Can().Husks; list != nil && state != proc.Unknown {
		husks, _ := list(t.addr(name), id)
		for _, cmd := range husks {
			e.warn(fmt.Sprintf("seat %s: %s is left open and is not this seat's process; close it by hand: %s", t.tag(name), t.tag(name), cmd))
		}
	}
	switch state {
	case proc.Dead:
		t.warnLeft(e, host, name)
		if err := host.Kill(t.addr(name), id); !errors.Is(err, pane.ErrMismatch) {
			return false, err
		}
		cmd, err := host.AttachCmd(t.addr(name), id)
		if err != nil {
			cmd = err.Error()
		}
		e.warn(fmt.Sprintf("seat %s: its pane runs a process that is not the seat's, so munsu left the pane open; close it by hand: %s", t.tag(name), cmd))
		return true, nil
	case proc.Unknown:
		return false, &refusal.Refusal{Why: fmt.Sprintf("seat %s/%s: identity unknown", t.ID, name), Step: "nothing signalled or deleted"}
	}
	if s, err := host.Read(t.addr(name), id, ScreenLines); err == nil {
		t.dir.WriteFile(t.SeatDir(name).Last(), []byte(strings.Join(s.Lines, "\n")+"\n"), 0o600)
	}
	return false, host.Kill(t.addr(name), id)
}

// warnLeft warns of the process seat name left running, which a stop never ends.
func (t *Task) warnLeft(e Env, host pane.Host, name string) {
	if id, err := t.ident(name); err == nil {
		if left, _ := e.left(t, host, name, id); left != nil {
			e.warn(fmt.Sprintf("seat %s: %s", t.tag(name), left))
		}
	}
}

// proven reads the seat's ident and reports whether it proves, as running program, the program
// its proof found, that the seat's pid is still the seat's process; a pid that is gone or held
// by another process proves nothing about its group.
func (t *Task) proven(e Env, name, program string) (proc.Ident, bool, error) {
	id, err := t.ident(name)
	if errors.Is(err, fs.ErrNotExist) {
		return id, false, nil
	}
	id.Program = program
	return id, err == nil && proc.Running(id, e.Sys.probe) == proc.Alive, err
}

// group snapshots the members of the process group of id, a seat's proof, while ok, it runs.
func (e Env) group(id proc.Ident, ok bool) ([]proc.Ident, error) {
	if !ok {
		return nil, nil
	}
	ps, err := e.Sys.procs()
	var g []proc.Ident
	for _, p := range ps {
		if p.PGID == id.PID {
			g = append(g, p.Ident)
		}
	}
	return g, err
}

// ending is a closed seat's group and the program its proof found, both read before the close,
// and what the last read of it found: whether its identity still proves its pid, whether a
// member is still in its group, and the members left, by pid. foreign: its pane ran another
// process, so nothing of the seat is signalled. killed: its end signalled its group or members,
// which must then be gone before the seat counts as ended.
type ending struct {
	name, program          string
	group                  []proc.Ident
	id                     proc.Ident
	ok, held, done, killed bool
	foreign                bool
	left                   []proc.Ident
}

var errNotWithin = errors.New("not within")

func (s *Sys) waitFor(wait, tick time.Duration, f func() (bool, error)) error {
	for end := s.now().Add(wait); ; s.sleep(tick) {
		if ok, err := f(); ok || err != nil {
			return err
		}
		if s.now().After(end) {
			return fmt.Errorf("%w %s", errNotWithin, wait)
		}
	}
}

// endGroups gives the groups of closed seats gs hangupWait, together, to exit on the hangup,
// then ends what is left of each, on its last read: the seat's process group while its identity
// proves it, or while a member of its group snapshot keeps its start time and is still in the
// seat's group, an exec'd one included, since it keeps the seat's pid in use as a group id;
// then, by pid, each member that keeps its start time and name, one that left the group
// included. Missed: a member that left the group and exec'd, and a late fork whose group holds
// no member. It returns the seats of gs it did not end, with the first failure. A failed read
// leaves its seat unended, ends the seats before it on their last read, and gives the seats
// after it a wait of their own, so a closed seat is left unended only by a failure of its own.
// A seat it signalled is ended only once a process read finds what it signalled gone or
// defunct, within a second hangupWait: SIGKILL returns before the kernel ends a process, and a
// respawn that read the seat still alive would skip it.
func (t *Task) endGroups(e Env, gs []*ending) ([]string, error) {
	n := len(gs)
	err := e.Sys.waitFor(e.Sys.hangupWait, hangupTick, func() (bool, error) {
		var ps map[int]proc.Proc
		read, all := false, true
		for i, g := range gs {
			if g.done {
				continue
			}
			var err error
			if g.id, g.ok, err = t.proven(e, g.name, g.program); err == nil && len(g.group) > 0 && !read {
				ps, err = e.Sys.procs()
				read = true
			}
			if err != nil {
				n = i
				return false, refusal.Lead("seat "+t.tag(g.name)+": ", err, "")
			}
			g.held, g.left = false, nil
			for _, m := range g.group {
				p, live := ps[m.PID]
				if !live || !p.SameStart(m) {
					continue
				}
				// An ident gone since the snapshot reads pid 0, and kill(0) is munsu's own group.
				g.held = g.held || g.id.PID > 0 && p.PGID == g.id.PID
				if p.Program == m.Program {
					g.left = append(g.left, m)
				}
			}
			g.done = !g.ok && !g.held && len(g.left) == 0
			all = all && g.done
		}
		return all, nil
	})
	var unended []string
	var first error
	fail := func(g *ending, err error) {
		unended, first = append(unended, g.name), cmp.Or[error](first, refusal.Lead("seat "+t.tag(g.name)+": ", err, ""))
	}
	var killed []*ending
	for _, g := range gs[:n] {
		if kerr := g.end(e, t.tag(g.name)); kerr != nil {
			fail(g, kerr)
		} else if g.killed {
			killed = append(killed, g)
		}
	}
	werr := e.Sys.waitFor(e.Sys.hangupWait, hangupTick, func() (bool, error) {
		if len(killed) == 0 {
			return true, nil
		}
		ps, err := e.Sys.procs()
		if err != nil {
			for _, g := range killed {
				fail(g, err)
			}
			killed = nil
			return true, nil
		}
		killed = slices.DeleteFunc(killed, func(g *ending) bool { return len(g.runs(ps)) == 0 })
		return len(killed) == 0, nil
	})
	if werr != nil {
		ps, _ := e.Sys.procs()
		for _, g := range killed {
			var pids []string
			for _, p := range g.runs(ps) {
				pids = append(pids, strconv.Itoa(p))
			}
			fail(g, &refusal.Refusal{Why: fmt.Sprintf("pids %s still run %s after their SIGKILL", strings.Join(pids, ", "), strings.TrimPrefix(werr.Error(), errNotWithin.Error()+" ")),
				Step: "check each with ps -p <pid> before you end it by hand"})
		}
	}
	if err != nil && !errors.Is(err, errNotWithin) {
		rest, rerr := t.endGroups(e, gs[n+1:])
		return slices.Concat(unended, []string{gs[n].name}, rest), cmp.Or(first, err, rerr)
	}
	return unended, first
}

// runs is what of ps, a read after g's kill, the kill signalled and still runs, not defunct, by
// pid: any process of the group it signalled, a fork after the snapshot included, since a group
// id stays in use while a member holds it, and each member it signalled by pid that keeps its
// start.
func (g *ending) runs(ps map[int]proc.Proc) []int {
	var out []int
	for _, p := range ps {
		if p.Defunct {
			continue
		}
		group := (g.ok || g.held) && p.PGID == g.id.PID
		left := slices.ContainsFunc(g.left, func(m proc.Ident) bool { return m.PID == p.PID && p.SameStart(m) })
		if group || left {
			out = append(out, p.PID)
		}
	}
	slices.Sort(out)
	return out
}

// end signals g's group and members, but never for pid 1 or 0, whose group is every process or
// munsu's own, nor for a pid that runs without leading its own group: the seat writes the ident.
// A group whose leader is gone is proven by its members, so only a running pid must lead.
func (g *ending) end(e Env, tag string) error {
	if g.foreign {
		return nil
	}
	if pid := g.id.PID; g.ok || g.held || len(g.left) > 0 {
		leader := pid > 1
		if leader && g.ok {
			pgid, err := e.Sys.pgid(pid)
			leader = err == nil && pgid == pid
		}
		if !leader {
			e.warn(fmt.Sprintf("seat %s: pid %d does not lead its own process group, so munsu signalled nothing of it", tag, pid))
			return nil
		}
	}
	if g.ok || g.held {
		if err := e.Sys.kill(-g.id.PID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
	}
	for _, m := range g.left {
		if err := e.Sys.kill(m.PID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
	}
	g.killed = g.ok || g.held || len(g.left) > 0
	return nil
}
