package task

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/redact"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

const (
	// rewindPoints is the most turns a listing holds, the latest ones.
	rewindPoints = 200
	// rewindPrompt is the most characters of a turn's prompt a listing shows.
	rewindPrompt = 120
)

// TurnPoint is the end of one finished turn munsu rewind can take a seat's conversation back to.
type TurnPoint struct {
	ID string    `json:"id"`
	At time.Time `json:"at,omitzero"`
	// Prompt is the first line of what the turn answered, stripped, redacted and cut short; it
	// is still untrusted text.
	Prompt string `json:"prompt"`
	// End is a turn nothing follows: the conversation is there already.
	End bool `json:"end"`
	// Since is what the seat's tree holds that a rewind to this turn would leave newer than the
	// conversation; it is absent for a seat with no tree.
	Since *SinceRewind `json:"since,omitempty"`
}

// RewindList is the turns of a seat's conversation, oldest first.
type RewindList struct {
	Task    string      `json:"task"`
	UUID    string      `json:"uuid"`
	Seat    string      `json:"seat"`
	Gen     int         `json:"gen"`
	Harness string      `json:"harness"`
	Points  []TurnPoint `json:"points"`
	// Omitted is how many older turns the list leaves out.
	Omitted int `json:"omitted"`
	// Compacted is a conversation the harness compacted, whose turns before that are not offered.
	Compacted bool `json:"compacted"`
}

// SinceRewind is what a seat's tree holds that is newer than a point, none of which a rewind
// changes. It is absent for a seat with no tree.
type SinceRewind struct {
	// Commits is how many commits of the seat's branch over its base have a commit time later
	// than the point's.
	Commits     int `json:"commits"`
	Uncommitted int `json:"uncommitted"`
}

// Rewinding is what munsu rewind did, or with DryRun would do.
type Rewinding struct {
	Task   string    `json:"task"`
	UUID   string    `json:"uuid"`
	Seat   string    `json:"seat"`
	Point  TurnPoint `json:"point"`
	DryRun bool      `json:"dry_run"`
}

// rewindSource is a seat's conversation, as a rewind reads it.
type rewindSource struct {
	s    *taskdir.Seat
	a    *harness.Adapter
	ss   harness.Sessions
	path string
	conv harness.Conversation
}

// RewindPoints lists the turns of seat name of live task id, at pin. It writes nothing.
func RewindPoints(ctx context.Context, e Env, id, name string, pin Pin) (*RewindList, error) {
	t, unlock, err := rewindLock(e, id, name, pin)
	if err != nil {
		return nil, err
	}
	defer unlock()
	src, err := t.rewindSource(e, name)
	if err != nil {
		return nil, err
	}
	out := &RewindList{Task: t.ID, UUID: t.UUID, Seat: name, Gen: src.s.Gen, Harness: src.a.Name, Points: []TurnPoint{}, Compacted: src.conv.Compacted}
	out.Omitted = max(0, len(src.conv.Points)-rewindPoints)
	since, err := t.sinceRewind(ctx, e, name, src.s)
	if err != nil {
		return nil, err
	}
	for _, p := range src.conv.Points[out.Omitted:] {
		out.Points = append(out.Points, turnPoint(p, since))
	}
	return out, nil
}

// Rewind takes the conversation of seat name of live task id, at pin, back to the end of turn
// to: the seat goes on in a copy of it cut there, and the old one is kept. The copy is made and
// read back while the old process still runs, and anything that fails before the kill leaves
// the seat as it was. A Rewinding with an error is a seat that was rewound and whose launch is
// not proven.
func Rewind(ctx context.Context, e Env, id, name, to string, pin Pin, dryRun bool) (*Rewinding, error) {
	wake := false
	defer func() {
		if wake {
			store.WakeWatch(e.Home)
		}
	}()
	t, unlock, err := rewindLock(e, id, name, pin)
	if err != nil {
		return nil, err
	}
	defer unlock()
	src, err := t.rewindSource(e, name)
	if err != nil {
		return nil, err
	}
	s, tag := src.s, t.tag(name)
	list := "list its turns with munsu rewind " + tag
	i := slices.IndexFunc(src.conv.Points, func(p harness.Point) bool { return p.ID == to })
	if i < 0 {
		return nil, &refusal.Refusal{Why: fmt.Sprintf("%q is not the end of a finished turn of seat %s's conversation", to, tag), Step: list}
	}
	point := src.conv.Points[i]
	if point.End {
		return nil, &refusal.Refusal{Why: "seat " + tag + "'s conversation ends at " + to + " already", Step: list + " and pick an earlier one"}
	}
	if err := t.revivable(e, name); err != nil {
		return nil, err
	}
	if err := t.betweenTurns(e, name, s); err != nil {
		return nil, err
	}
	// A pane seat reserves no generation, so this only judges, as the restart will again.
	if err := t.admit(e, []string{name}, "seat "+tag+" does not restart", nil); err != nil {
		return nil, err
	}
	since, err := t.sinceRewind(ctx, e, name, s)
	if err != nil {
		return nil, err
	}
	out := &Rewinding{Task: t.ID, UUID: t.UUID, Seat: name, Point: turnPoint(point, since), DryRun: dryRun}
	if dryRun {
		return out, nil
	}

	// What the copy must hold, all of it and nothing more.
	want := src.conv.Entries[:slices.Index(src.conv.Entries, to)+1]
	rw := taskdir.Rewind{From: s.Session, Session: NewUUID(), Point: to, At: e.Sys.now().UTC(), Conversation: taskdir.ForkCopied}
	cut := t.SeatDir(name).Cut()
	if src.ss.CutsFile {
		rw.Conversation = taskdir.ForkPending
		if err := removeCut(cut); err != nil {
			return nil, err
		}
		if err := src.ss.Truncate(src.path, cut, to); err != nil {
			return nil, err
		}
	} else if cut, err = t.cutByHarness(ctx, e, name, src, rw); err != nil {
		return nil, err
	}
	used := false
	defer func() {
		// The copy munsu just made, under its own new id, is dropped when no seat record names it.
		if !used {
			_ = removeCut(cut)
		}
	}()
	got, err := src.ss.Read(cut)
	if err != nil {
		return nil, refusal.Lead("seat "+tag+": the copy cannot be read, so the seat is left as it is: ", err, "")
	}
	if !slices.Equal(got.Entries, want) {
		return nil, &refusal.Refusal{Why: fmt.Sprintf("the copy %s made of seat %s's conversation does not end at %s, so the seat is left as it is", src.a.Name, tag, to),
			Step: "check the version of " + src.a.Name + ", or start fresh with munsu restart " + tag + " --fresh"}
	}

	// The kill follows, so the seat must still be where the copy was taken from.
	recheck := func() error {
		if err := t.betweenTurns(e, name, s); err != nil {
			return err
		}
		now, err := src.ss.Read(src.path)
		if err != nil {
			return err
		}
		if !slices.Equal(now.Entries, src.conv.Entries) {
			return &refusal.Refusal{Why: "seat " + tag + "'s conversation went on while munsu copied it, so the seat is left as it is", Step: "wait for its turn to end, then try again"}
		}
		return nil
	}
	err = t.restart(ctx, e, name, false, "", nil, recheck, &rw)
	now, serr := t.seat(name)
	if serr != nil {
		// The record may name the copy, so it stays.
		used = true
		return nil, errors.Join(err, serr)
	}
	if now.Session != rw.Session {
		return nil, err
	}
	used = true
	wake = true
	if err != nil {
		return out, err
	}
	if src.ss.CutsFile {
		return out, t.proveRewind(ctx, e, name)
	}
	return out, nil
}

// rewindLock is live task id at pin, under its flock.
func rewindLock(e Env, id, name string, pin Pin) (*Task, func(), error) {
	if e.Seat != "" {
		return nil, nil, &refusal.Refusal{Why: "only the lead rewinds a seat", Step: Step(e.Up(), "ask %s")}
	}
	if err := ValidateID(id); err != nil {
		return nil, nil, err
	}
	lk, err := lockFor(e, id, "", "")
	if err != nil {
		return nil, nil, stopped(e, id, err)
	}
	t, err := loadLocked(e, id)
	if err == nil {
		err = t.pinned(name, pin)
	}
	if err != nil {
		lk.Unlock()
		return nil, nil, err
	}
	return t, func() { lk.Unlock() }, nil
}

// rewindSource reads the conversation of seat name of t, or refuses a seat munsu rewinds none of.
func (t *Task) rewindSource(e Env, name string) (*rewindSource, error) {
	tag := t.tag(name)
	refuse := func(why, step string) (*rewindSource, error) {
		return nil, &refusal.Refusal{Why: "seat " + tag + " " + why, Step: step}
	}
	s, err := t.spawned(name)
	if err != nil {
		return nil, err
	}
	_, r, err := t.role(name)
	if err != nil {
		return nil, err
	}
	const writers = "rewind a pane writer; munsu ls lists the seats"
	switch {
	case r.Access == layout.AccessRead:
		return refuse("is a reader, whose conversation munsu does not rewind", writers)
	case r.Headless:
		return refuse("runs headless, whose conversation munsu does not rewind", writers)
	}
	a, err := harness.Load(s.Harness, e.Home.Harnesses())
	if err != nil {
		return nil, err
	}
	ss, ok := harness.SessionsOf(a)
	if !a.Rewinds() || !ok {
		return refuse("runs "+a.Name+", which has no session_rewind, so munsu cannot rewind its conversation", "start fresh with munsu restart "+tag+" --fresh")
	}
	if _, err := t.settleCopy(e, name, s); err != nil {
		return nil, err
	}
	if s.Forking() || s.Rewinding() != nil {
		return refuse("has a copy of a conversation that has not been made yet", "restart it with munsu restart "+tag+", then try again")
	}
	const none = "rewind a seat that has finished a turn, or start fresh with munsu restart --fresh"
	if s.Session == "" {
		return refuse("has no conversation that has run", none)
	}
	path, err := sessionFile(e, a, t.harnessSpawn(name, s).Cwd, s.Session)
	if errors.Is(err, harness.ErrNoSessionFile) {
		return refuse("has no conversation that has run and that "+a.Name+" still holds", none)
	}
	if err != nil {
		return nil, err
	}
	conv, err := ss.Read(path)
	if err != nil {
		return nil, refusal.Lead("seat "+tag+": munsu cannot read the turns of its conversation: ", err, "")
	}
	return &rewindSource{s: s, a: a, ss: ss, path: path, conv: conv}, nil
}

// cutByHarness runs the adapter's session_rewind, which writes conversation rw.Session, and
// returns that conversation's file. It runs as the seat does, in its dir and isolation, with
// none of munsu's hooks and no hook-state file.
func (t *Task) cutByHarness(ctx context.Context, e Env, name string, src *rewindSource, rw taskdir.Rewind) (string, error) {
	sp := t.harnessSpawn(name, src.s)
	sp.Source, sp.Point, sp.Session, sp.Resume = rw.From, rw.Point, rw.Session, false
	env, err := t.seatEnv(e, name, src.s, src.a, sp)
	if err != nil {
		return "", err
	}
	delete(env, harness.BusyEnv)
	rt, err := t.dir.Root()
	if err != nil {
		return "", err
	}
	defer rt.Close()
	argv, err := src.a.PrepareCut(sp, rt)
	if err != nil {
		return "", err
	}
	failed := func(why string) error {
		return &refusal.Refusal{Why: fmt.Sprintf("seat %s: %s did not make the cut copy, so the seat is left as it is: %s", t.tag(name), src.a.Name, why),
			Step: "check the version of " + src.a.Name + " and that it is signed in, then try again"}
	}
	bin, err := store.LookPath(argv[0], env["PATH"])
	if err != nil {
		return "", failed(argv[0] + " is not an executable on the filtered PATH")
	}
	var list []string
	for k, v := range env {
		list = append(list, k+"="+v)
	}
	ctx, cancel := context.WithTimeout(ctx, e.Sys.rewindWait)
	defer cancel()
	if err := harness.RunCut(ctx, append([]string{bin}, argv[1:]...), list, sp.Cwd); err != nil {
		// A command that failed may have left part of a copy.
		if path, ferr := sessionFile(e, src.a, sp.Cwd, rw.Session); ferr == nil {
			_ = removeCut(path)
		}
		why := err.Error()
		var ce *harness.CutError
		if errors.As(err, &ce) && ce.Output != "" {
			why += ": " + esc.Ends(redact.Text(esc.OneLine(ce.Output)), 0, 300)
		}
		return "", failed(why)
	}
	path, err := sessionFile(e, src.a, sp.Cwd, rw.Session)
	if errors.Is(err, harness.ErrNoSessionFile) {
		return "", failed("it wrote no conversation")
	}
	return path, err
}

// proveRewind waits for the harness of a launched rewind to write the conversation it starts
// from munsu's cut file, and then drops that file.
func (t *Task) proveRewind(ctx context.Context, e Env, name string) error {
	s, err := t.seat(name)
	if err != nil {
		return err
	}
	var last error
	err = e.Sys.waitFor(e.Sys.rewindWait, e.Sys.identTick, func() (bool, error) {
		var made bool
		made, last = t.settleCopy(e, name, s)
		return made, ctx.Err()
	})
	if err != nil {
		return &refusal.Refusal{Why: fmt.Sprintf("seat %s was restarted on the cut copy, which its harness has not written yet: %v", t.tag(name), errors.Join(err, last)),
			Step: "look at it with munsu attach " + t.tag(name) + "; munsu starts it from the same copy until the harness writes it"}
	}
	if err := t.dir.WriteYAML(t.SeatDir(name).SeatYAML(), s); err != nil {
		return err
	}
	return removeCut(t.SeatDir(name).Cut())
}

func removeCut(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// tree is what a seat's tree holds beside its conversation: the commit time of each commit of its
// branch over its base, and how many files are uncommitted.
type tree struct {
	commits     []int64
	uncommitted int
}

// after is what of the tree is newer than at, nil for no tree.
func (tr *tree) after(at time.Time) *SinceRewind {
	if tr == nil {
		return nil
	}
	since := &SinceRewind{Uncommitted: tr.uncommitted}
	for _, ct := range tr.commits {
		if ct > at.Unix() {
			since.Commits++
		}
	}
	return since
}

// sinceRewind reads the tree of seat name, nil for a seat with none.
func (t *Task) sinceRewind(ctx context.Context, e Env, name string, s *taskdir.Seat) (*tree, error) {
	if s.Tree.Path == "" {
		return nil, nil
	}
	own, err := t.owned(ctx, e, name, s)
	if err != nil || own.Path == "" {
		return nil, err
	}
	g := e.treeGit(t.Project, own.Path)
	out, err := g.Run(ctx, "log", "--format=%ct", t.BaseSha+"..HEAD", "--")
	if err != nil {
		return nil, t.gone(e, err)
	}
	tr := &tree{}
	for _, f := range strings.Fields(out) {
		ct, err := strconv.ParseInt(f, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("git log gave commit time %q: %w", f, err)
		}
		tr.commits = append(tr.commits, ct)
	}
	dirty, err := g.Files(ctx, false)
	if err != nil {
		return nil, err
	}
	tr.uncommitted = len(dirty)
	return tr, nil
}

func turnPoint(p harness.Point, tr *tree) TurnPoint {
	line := redact.Text(esc.OneLine(strings.ReplaceAll(p.Prompt, "\r", " ")))
	if r := []rune(line); len(r) > rewindPrompt {
		line = string(r[:rewindPrompt]) + "..."
	}
	return TurnPoint{ID: p.ID, At: p.At.UTC(), Prompt: line, End: p.End, Since: tr.after(p.At)}
}
