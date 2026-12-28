package task

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// launched is the seat.launched event of generation s.Gen of seat name, which runs a under sp.
func (t *Task) launched(name string, s *taskdir.Seat, a *harness.Adapter, sp harness.Spawn) taskdir.Event {
	n, _ := taskdir.ParseName(name)
	p := &taskdir.Policy{Mode: harness.ModeOf(sp.Headless), Access: string(t.Layout.Roles[s.Role].Access), Isolated: sp.Isolate && a.Isolates(),
		Resumed: sp.Resume && a.Resumes(), Model: sp.Model, Effort: sp.Effort}
	detail := []string{fmt.Sprintf("generation %d", s.Gen), a.Name, p.Mode}
	// The generation that first starts on a rewound conversation says where it was cut.
	if r := s.Rewound(); r != nil {
		p.RewoundFrom, p.RewoundTo = r.From, r.Point
		detail = append(detail, "rewound to "+r.Point)
	}
	if p.Resumed {
		detail = append(detail, "resumed")
	}
	if sp.Source != "" && !sp.Rewind {
		p.ForkedFrom = s.Fork.From()
		detail = append(detail, "forked from "+p.ForkedFrom)
	}
	return taskdir.Event{Kind: taskdir.EventSeatLaunched, Seat: name, Round: n.Round, Gen: s.Gen, Harness: a.Name, Policy: p, Detail: strings.Join(detail, " · ")}
}

// ReportsTurns reports whether harness name reports a turn's start as well as its end; false for
// one that does not load.
func ReportsTurns(e Env, name string) bool {
	a, err := harness.Load(name, e.Home.Harnesses())
	return err == nil && a.ReportsTurns()
}

// Pin names one generation of a seat in one run of its task, as a page or a script read it. The
// zero Pin pins nothing; a zero Gen pins the run alone.
type Pin struct {
	UUID string
	Gen  int
}

// pinned refuses seat name of t, whose flock the caller holds, when it is not at p.
func (t *Task) pinned(name string, p Pin) error {
	again := "read the seat again with munsu inspect " + t.tag(name)
	if p.UUID != "" && t.UUID != p.UUID {
		return &refusal.Refusal{Why: fmt.Sprintf("task %s is run %s now, not run %s", t.ID, t.UUID, p.UUID), Step: again}
	}
	if p.Gen == 0 {
		return nil
	}
	s, err := t.spawned(name)
	if err != nil {
		return err
	}
	if s.Gen != p.Gen {
		return &refusal.Refusal{Why: fmt.Sprintf("seat %s is at generation %d now, not %d", t.tag(name), s.Gen, p.Gen), Step: again}
	}
	return nil
}

// SessionOutcome is how a generation of a seat ended, as munsu's records tell it.
type SessionOutcome string

const (
	SessionCompleted SessionOutcome = "completed"
	SessionFailed    SessionOutcome = "failed"
	// SessionReplaced is a generation a later one followed, whose own end nothing recorded.
	SessionReplaced SessionOutcome = "replaced"
	SessionExited   SessionOutcome = "exited"
	SessionRetired  SessionOutcome = "retired"
	SessionStopped  SessionOutcome = "stopped"
	// SessionUncertain is a launch that may or may not have started its harness.
	SessionUncertain SessionOutcome = "uncertain"
	// SessionWaiting is a generation whose harness has not started, as far as is recorded.
	SessionWaiting SessionOutcome = "waiting"
	// SessionOpen is a generation that started and has no recorded end; munsu ls says whether
	// its process lives.
	SessionOpen SessionOutcome = "open"
)

// Session is one generation of a seat. A field no record holds is absent: Policy and Launched for
// a generation the journal has no launch of, which LaunchUnknown says, Usage for one with no
// counted run, whose spend is unknown and not zero, and Denied for a run whose output does not
// tell.
type Session struct {
	Gen      int       `json:"gen"`
	Harness  string    `json:"harness,omitempty"`
	Launched time.Time `json:"launched,omitzero"`
	// LaunchUnknown is a generation whose launch the journal does not hold: one of before it
	// recorded launches, or one a crash or a failed write cut off.
	LaunchUnknown bool            `json:"launch_unknown,omitempty"`
	Policy        *taskdir.Policy `json:"policy,omitempty"`
	Outcome       SessionOutcome  `json:"outcome"`
	Why           string          `json:"why,omitempty"`
	Ended         time.Time       `json:"ended,omitzero"`
	Usage         *taskdir.Usage  `json:"usage,omitempty"`
	Denied        *int            `json:"denied,omitempty"`
}

// PolicyText is what s was launched under in one line, "unknown" when no record holds it.
func (s Session) PolicyText() string {
	p := s.Policy
	if p == nil {
		return "unknown"
	}
	conversation := map[bool]string{true: "resumed", false: "new conversation"}[p.Resumed]
	if p.ForkedFrom != "" {
		conversation = "forked from " + p.ForkedFrom
	}
	if p.RewoundTo != "" {
		conversation = "rewound to " + p.RewoundTo
	}
	parts := []string{p.Mode, p.Access, map[bool]string{true: "isolated", false: "project config"}[p.Isolated], conversation}
	for _, m := range [][2]string{{"model", p.Model}, {"effort", p.Effort}} {
		if m[1] != "" {
			parts = append(parts, m[0]+" "+m[1])
		}
	}
	return strings.Join(parts, " · ")
}

// SeatSessions is the generations of one seat in one run of its task, newest first. Omitted is
// how many older ones it leaves out.
type SeatSessions struct {
	Task     string    `json:"task"`
	UUID     string    `json:"uuid"`
	Seat     string    `json:"seat"`
	Gen      int       `json:"gen"`
	Sessions []Session `json:"sessions"`
	Omitted  int       `json:"omitted,omitempty"`
}

// sessionsMax is the most generations a SeatSessions lists.
const sessionsMax = 100

// sessions reads the generations of seat name from its seat.yaml, which numbers them, and the
// journal, which holds each one's launch and counted run. t may be a stopped run's record.
func (t *Task) sessions(name string) (SeatSessions, error) {
	s, err := t.spawned(name)
	if err != nil {
		return SeatSessions{}, err
	}
	out := SeatSessions{Task: t.ID, UUID: t.UUID, Seat: name, Gen: s.Gen, Sessions: []Session{}, Omitted: max(0, s.Gen-sessionsMax)}
	evs, err := t.dir.ReadEvents(0)
	if err != nil {
		return SeatSessions{}, err
	}
	at := map[int]*Session{}
	for g := s.Gen; g > out.Omitted; g-- {
		out.Sessions = append(out.Sessions, Session{Gen: g, LaunchUnknown: true, Outcome: SessionReplaced, Why: "a later generation took its place; how it ended is not recorded"})
	}
	for i := range out.Sessions {
		at[out.Sessions[i].Gen] = &out.Sessions[i]
	}
	if c := at[s.Gen]; c != nil {
		c.Harness = s.Harness
		if c.Outcome, c.Why, err = t.sessionNow(name, s); err != nil {
			return SeatSessions{}, err
		}
	}
	for _, ev := range evs {
		c := at[ev.Gen]
		if ev.Seat != name || c == nil {
			continue
		}
		switch ev.Kind {
		case taskdir.EventSeatLaunched:
			c.Harness, c.Launched, c.LaunchUnknown, c.Policy = ev.Harness, ev.Time, false, ev.Policy
		case taskdir.EventHeadlessCompleted:
			c.Harness, c.Ended, c.Usage, c.Denied = ev.Harness, ev.Time, ev.Usage, ev.Denied
			c.Outcome, c.Why = SessionCompleted, ""
			if ev.Detail == "failed" {
				c.Outcome, c.Why = SessionFailed, "its run ended with no result, or one that says it failed"
			}
		}
	}
	return out, nil
}

// sessionNow is how the current generation of seat name, read as s, stands with no counted run.
func (t *Task) sessionNow(name string, s *taskdir.Seat) (SessionOutcome, string, error) {
	why, err := t.SeatDir(name).ExitWhy(s.Gen)
	if err != nil {
		return "", "", err
	}
	rec, _, ok := taskdir.ParseRecord(filepath.Base(string(t.dir)))
	_, ierr := t.ident(name)
	if ierr != nil && !errors.Is(ierr, fs.ErrNotExist) {
		return "", "", ierr
	}
	switch {
	case s.HasUncertainLaunch():
		return SessionUncertain, "its launch was cut short, so its harness may or may not have run", nil
	case why != "":
		return SessionExited, why, nil
	case s.Retired:
		return SessionRetired, "", nil
	case ok && rec == t.ID:
		return SessionStopped, "its task stopped", nil
	case ierr != nil:
		return SessionWaiting, "its harness has not started", nil
	}
	return SessionOpen, "", nil
}

// spawned is seat name's seat.yaml, refused for a seat never spawned.
func (t *Task) spawned(name string) (*taskdir.Seat, error) {
	step := "list the task's seats with munsu ls " + t.ID
	if _, _, err := t.role(name); errors.As(err, new(*refusal.Refusal)) {
		return nil, err
	} else if err != nil || name == taskdir.Lead {
		return nil, &refusal.Refusal{Why: "task " + t.ID + " has no seat " + name, Step: step, Cause: err}
	}
	s, err := t.seat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, &refusal.Refusal{Why: "seat " + t.tag(name) + " was never spawned, so nothing is recorded for it", Step: step}
	}
	return s, err
}

// Inspection is what munsu knows of one seat: which run of its task and generation it is at, how
// it is held, what munsu can do with its harness, and its generations.
type Inspection struct {
	SeatSessions
	State   string `json:"state"`
	Harness string `json:"harness"`
	Mode    string `json:"mode"`
	Hold    bool   `json:"hold"`
	// Held is how many of its messages the mail cap holds.
	Held         int                  `json:"held"`
	Capabilities []harness.Capability `json:"capabilities,omitempty"`
	// CapabilitiesUnknown says that its adapter as defined now does not tell them, and the step.
	CapabilitiesUnknown string `json:"capabilities_unknown,omitempty"`
	// Forked is the seat munsu fork made this one from, or nil.
	Forked *Forked `json:"forked,omitempty"`
	// Rewinds are the seat's rewinds, oldest first.
	Rewinds []Rewound `json:"rewinds,omitempty"`
}

// Rewound is one rewind of a seat: the conversation it left, which the harness's store still
// holds, the entry the copy was cut at, when, and whether the copy was made, is pending or was
// dropped.
type Rewound struct {
	From         string    `json:"from"`
	Point        string    `json:"point"`
	At           time.Time `json:"at"`
	Conversation string    `json:"conversation"`
}

// Forked is where a forked seat came from: the run, seat and generation, the commit its branch
// started at, and whether its conversation was copied, is pending or was dropped.
type Forked struct {
	Task         string `json:"task"`
	UUID         string `json:"uuid"`
	Seat         string `json:"seat"`
	Gen          int    `json:"gen"`
	Tip          string `json:"tip"`
	Conversation string `json:"conversation"`
}

// Inspect reads seat addr, <id>/<seat>, of the live task or, once it stopped, its newest record,
// or with uuid of that run alone. It writes nothing and runs no harness.
//
// It takes no lock, so it is a snapshot: it reads the seat again when the live run or the seat's
// generation changed meanwhile, so nothing of a later generation shows as an earlier one's. While a
// restart has numbered its generation and not yet cleared the last one's process, which it ended,
// that generation may read open rather than waiting.
func Inspect(e Env, addr, uuid string) (Inspection, error) {
	id, name, _ := strings.Cut(addr, "/")
	if err := ValidateID(id); err != nil {
		return Inspection{}, err
	}
	for {
		at := pinOf(e, id, name)
		if in, err := inspect(e, id, name, uuid); pinOf(e, id, name) == at {
			return in, err
		}
	}
}

// pinOf is the live run of task id and the generation of its seat name, each zero when it does not
// read.
func pinOf(e Env, id, name string) (p Pin) {
	if t, err := Load(e, id); err == nil {
		p.UUID = t.UUID
		if s, err := t.seat(name); err == nil {
			p.Gen = s.Gen
		}
	}
	return p
}

func inspect(e Env, id, name, uuid string) (Inspection, error) {
	t, err := Load(e, id)
	state := "live"
	if uuid != "" && (err != nil || t.UUID != uuid) || errors.As(err, new(*store.NoTask)) {
		state = "stopped"
		var r *Record
		if uuid != "" {
			r, err = StoppedAs(e, id, uuid)
		} else {
			r, err = Stopped(e, id)
		}
		switch {
		case err != nil:
			return Inspection{}, err
		case r == nil && uuid != "":
			return Inspection{}, &refusal.Refusal{Why: "task " + id + " has no run " + uuid, Step: "read its runs with munsu ls " + id, Cause: store.Missing(id)}
		case r == nil:
			return Inspection{}, store.Missing(id)
		}
		t = r.Task
	}
	if err != nil {
		return Inspection{}, err
	}
	ss, err := t.sessions(name)
	if err != nil {
		return Inspection{}, err
	}
	st := t.SeatDir(name).Read()
	for _, rerr := range []error{st.HoldErr, st.HeldErr} {
		if rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			return Inspection{}, rerr
		}
	}
	in := Inspection{SeatSessions: ss, State: state, Harness: st.Seat.Harness, Mode: harness.ModeOf(t.Headless(name)), Hold: st.Hold, Held: st.Held}
	// A copy may be made with no spawn since to record it; one that does not read stays pending.
	if _, err := t.settleCopy(e, name, &st.Seat); err != nil {
		e.warn(err.Error())
	}
	if f := st.Seat.Fork; f != nil {
		in.Forked = &Forked{Task: f.Task, UUID: f.UUID, Seat: f.Seat, Gen: f.Gen, Tip: f.Tip, Conversation: f.Conversation}
	}
	for _, r := range st.Seat.Rewinds {
		in.Rewinds = append(in.Rewinds, Rewound{From: r.From, Point: r.Point, At: r.At, Conversation: r.Conversation})
	}
	headless := t.Headless(name)
	if a, err := harness.Load(st.Seat.Harness, e.Home.Harnesses()); err != nil || headless && !a.SupportsHeadless() {
		in.CapabilitiesUnknown = "the adapter of harness " + st.Seat.Harness + " does not load; see why with munsu check"
	} else {
		in.Capabilities = a.Capabilities(headless)
	}
	return in, nil
}
