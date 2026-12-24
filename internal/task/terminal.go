package task

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// Terminal is one seat of a live task as the lead's workbench shows it and types into it, with
// the typing session open on it. A session begins with its first input. Before each input it
// puts the seat on hold unless already held, so the watcher cannot ring into that input.
// EndTyping takes off only a hold the session put on and munsu hold has not taken over since.
// Each session's start and end go to the task's journal with counts, never the text. Once
// Close ends it, nothing more is typed through it. Its methods are safe for concurrent use.
type Terminal struct {
	ID, Seat, UUID string
	Gen            int // fixed for a pane; headless follows successive runs
	// Headless is a seat with no pane: View reads its run's activity, and nothing is typed.
	Headless bool
	// ReadOnly is why nothing can be typed into the seat whatever its state, nil when it can be.
	ReadOnly *refusal.Refusal

	// mark is what this terminal's hold file holds: workbenchHold and a nonce of its own.
	mark   []byte
	mu     sync.Mutex
	typing *typing
	closed bool
}

// workbenchHold starts the hold file a typing session writes; munsu hold writes an empty one.
const workbenchHold = "munsu serve's workbench holds the seat while the lead types"

// HeldByWorkbench reports whether seat's hold in task dir d is a typing session's of the
// workbench, not munsu hold's.
func HeldByWorkbench(d taskdir.Dir, seat string) bool {
	b, err := d.ReadFile(d.Seat(seat).Hold(), 4<<10)
	return err == nil && bytes.HasPrefix(b, []byte(workbenchHold))
}

type typing struct {
	start, last  time.Time
	bytes, sends int
	held         bool // the session put the seat on hold
}

// The ends of a typing session EndTyping records: no input for a while, the lead left the
// seat's terminal, or the lead's sign-in ended.
const (
	TypingIdle    = "idle"
	TypingLeft    = "left"
	TypingExpired = "expired"
)

// ErrStopped is the cause of a terminal's refusal once its task's run is stopped.
var ErrStopped = errors.New("task stopped")

// ErrRestarted ends a terminal when the pane seat changed generation.
var ErrRestarted = errors.New("seat restarted")

// ErrExited is the cause of a terminal's refusal once no process of the seat's runs.
var ErrExited = errors.New("seat exited")

// terminalOut is how much of a headless run's output a View reads from its end.
const terminalOut = 1 << 20

func (tm *Terminal) tag() string { return tm.ID + "/" + tm.Seat }

// OpenTerminal opens seat addr, <id>/<seat>, of a live task for the lead.
func OpenTerminal(e Env, addr string) (*Terminal, error) {
	if err := leadTerminal(e); err != nil {
		return nil, err
	}
	id, seat, ok := strings.Cut(addr, "/")
	if !ok {
		return nil, &refusal.Refusal{Why: fmt.Sprintf("%q is not a seat address <task>/<seat>", addr), Step: "pick the seat from munsu ls"}
	}
	if err := ValidateID(id); err != nil {
		return nil, err
	}
	t, err := Load(e, id)
	if errors.As(err, new(*store.NoTask)) {
		if why := stoppedWhy(e, id); why != "" {
			return nil, &refusal.Refusal{Why: "task " + id + " is stopped", Step: "read its record with munsu ls " + id, Cause: ErrStopped}
		}
	}
	if err != nil {
		return nil, err
	}
	// The role check keeps the name a seat's; the lead has no seat.yaml.
	if _, _, rerr := t.role(seat); rerr != nil || seat == taskdir.Lead {
		return nil, &refusal.Refusal{Why: fmt.Sprintf("task %s has no seat %s", id, seat), Step: "list its seats with munsu ls " + id}
	}
	st, err := t.seat(seat)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, t.unspawned(seat)
	}
	if err != nil {
		return nil, err
	}
	tm := &Terminal{ID: id, Seat: seat, UUID: t.UUID, Headless: t.Headless(seat), mark: []byte(workbenchHold + " " + rand.Text() + "\n")}
	if tm.Headless {
		tm.ReadOnly = &refusal.Refusal{Why: "seat " + tm.tag() + " runs headless and has no pane to type into", Step: "talk to it with munsu send " + tm.tag() + " TEXT"}
		return tm, nil
	}
	tm.Gen = st.Gen
	host, err := e.Host(t.Host)
	if err != nil {
		return nil, err
	}
	if host.Can().Type == nil {
		tm.ReadOnly = &refusal.Refusal{Why: "the pane host of task " + id + " cannot type into a seat's pane from here", Step: "type in it with munsu attach " + tm.tag()}
	}
	return tm, nil
}

func leadTerminal(e Env) error {
	if e.Seat == "" {
		return nil
	}
	return &refusal.Refusal{Why: "a seat's terminal is the lead's alone, never a seat's", Step: Step(e.Up(), "ask %s")}
}

// live loads the task tm opened while the same run of it is live.
func (tm *Terminal) live(e Env, locked bool) (*Task, error) {
	t, err := load(e, tm.ID, locked)
	if errors.As(err, new(*store.NoTask)) || err == nil && t.UUID != tm.UUID {
		return nil, &refusal.Refusal{Why: "task " + tm.ID + " is stopped", Step: "read its record with munsu ls " + tm.ID, Cause: ErrStopped}
	}
	return t, err
}

// pane is the live task's seat pane, its host and the ident of the seat's process.
func (tm *Terminal) pane(e Env, locked bool) (*Task, pane.Host, proc.Ident, error) {
	t, err := tm.live(e, locked)
	if err != nil {
		return nil, nil, proc.Ident{}, err
	}
	host, err := e.Host(t.Host)
	if err != nil {
		return nil, nil, proc.Ident{}, err
	}
	st, err := t.seat(tm.Seat)
	if err != nil {
		return nil, nil, proc.Ident{}, err
	}
	if st.Gen != tm.Gen {
		return nil, nil, proc.Ident{}, &refusal.Refusal{Why: "seat " + tm.tag() + " restarted", Step: "open its terminal again", Cause: ErrRestarted}
	}
	id, err := t.ident(tm.Seat)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, proc.Ident{}, &refusal.Refusal{Why: "seat " + tm.tag() + " has not started", Step: "wait until munsu ls " + tm.tag() + " reads it alive"}
	}
	return t, host, id, err
}

// gone is the refusal for seat tm whose pane holds no process of the seat's.
func (tm *Terminal) gone(e Env, t *Task) error {
	step, _ := e.DeadStep(t, tm.Seat)
	return &refusal.Refusal{Why: "seat " + tm.tag() + " is not running: its process exited or its pane was closed", Step: step, Cause: ErrExited}
}

// LastScreen is the screen munsu last saved of the seat's pane in this generation, as plain
// text, up to ScreenLines of it, and none when it saved none. A seat can write its task dir, so
// the file is read as that dir's own and its escapes are dropped.
func (tm *Terminal) LastScreen(e Env) ([]string, error) {
	t, _, _, err := tm.pane(e, false)
	if err != nil {
		return nil, err
	}
	data, err := t.dir.ReadFile(t.SeatDir(tm.Seat).Screen(), 1<<20)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s := strings.TrimRight(esc.Strip(string(data)), "\n ")
	if s == "" {
		return nil, nil
	}
	l := strings.Split(s, "\n")
	return l[max(0, len(l)-ScreenLines):], nil
}

// View reads the seat's screen to draw it, with up to lines of scrollback: a pane seat's with
// its colors, and a headless seat's run as munsu view shows it, the last lines of its activity
// and of its stderr. It reads a host without a colored view as Read does. A pane kept open
// after the seat's process exited gives its last screen with the refusal that says so.
func (tm *Terminal) View(e Env, lines int) (pane.View, error) {
	if tm.Headless {
		t, err := tm.live(e, false)
		if err != nil {
			return pane.View{}, err
		}
		l, err := t.runLines(e, tm.Seat, lines)
		return pane.View{Lines: l, Rows: len(l), CursorY: -1}, err
	}
	t, host, id, err := tm.pane(e, false)
	if err != nil {
		return pane.View{}, err
	}
	var v pane.View
	if view := host.Can().View; view != nil {
		v, err = view(t.addr(tm.Seat), id, lines)
	} else {
		var s pane.Screen
		s, err = host.Read(t.addr(tm.Seat), id, lines)
		v = pane.View{Lines: s.Lines, Rows: s.Visible, CursorY: -1}
	}
	if errors.Is(err, pane.ErrGone) {
		return pane.View{}, tm.gone(e, t)
	}
	if err == nil && v.Dead {
		return v, tm.gone(e, t)
	}
	return v, err
}

// runLines is the end of headless seat name's current run: what harness.Activity shows of its
// output, which holds no reply, command or tool payload, then its stderr stripped of escapes.
func (t *Task) runLines(e Env, name string, lines int) ([]string, error) {
	sd := t.SeatDir(name)
	st, err := sd.Seat()
	if err != nil {
		return nil, err
	}
	a, err := harness.Load(st.Harness, e.Home.Harnesses())
	if err != nil {
		return nil, err
	}
	var out []string
	b, cut, err := store.Tail(sd.HeadlessOut(), terminalOut)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if cut {
		_, b, _ = bytes.Cut(b, []byte("\n"))
	}
	for l := range bytes.Lines(b) {
		out = append(out, harness.Activity(a.HeadlessFormat(), bytes.TrimRight(l, "\n"))...)
	}
	b, _, err = store.Tail(sd.HeadlessErr(), 16<<10)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if s := strings.TrimRight(esc.Strip(string(b)), "\n "); s != "" {
		out = append(append(out, "stderr:"), strings.Split(s, "\n")...)
	}
	return out[max(0, len(out)-lines):], nil
}

// Typing reports whether a typing session is open.
func (tm *Terminal) Typing() bool {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.typing != nil
}

// Type types input into the seat's pane, as its keys, only while the pane's process is the
// seat's own. The first input opens the session and records terminal.typing. If munsu hold
// --off removed the hold, the next input restores it before typing or types nothing.
func (tm *Terminal) Type(e Env, input []byte) error {
	if err := leadTerminal(e); err != nil {
		return err
	}
	if tm.ReadOnly != nil {
		return tm.ReadOnly
	}
	if len(input) == 0 {
		return nil
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if tm.closed {
		return &refusal.Refusal{Why: "this terminal of seat " + tm.tag() + " is closed, so nothing was typed", Step: "open the seat's terminal again"}
	}
	// Restart and stop take this flock too. A pane host may resolve a seat by name
	// alone, so keep the lock through the last byte, not just the generation check.
	lk, err := tryLockTask(e.Home, tm.ID)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return &refusal.Refusal{Why: "task " + tm.ID + " is busy, so nothing was typed", Step: "check the screen before typing again"}
	}
	if err != nil {
		return err
	}
	wake := false
	defer func() {
		lk.Unlock()
		if wake {
			store.WakeWatch(e.Home)
		}
	}()
	t, host, id, err := tm.pane(e, true)
	if err != nil {
		return err
	}
	at := t.addr(tm.Seat)
	switch host.Alive(at, id) {
	case proc.Alive:
	case proc.Unknown:
		return &refusal.Refusal{Why: "the state of seat " + tm.tag() + " is unknown, so nothing was typed", Step: "check it with munsu ls " + tm.tag()}
	default:
		return tm.gone(e, t)
	}
	if tm.typing == nil {
		wake, err = tm.open(e, t)
	} else {
		wake, err = t.holdLocked(tm.Seat, true, tm.mark)
		if wake {
			tm.typing.held = true
		}
	}
	if err != nil {
		return err
	}
	err = host.Can().Type(at, id, input)
	if errors.Is(err, proc.ErrNoProcess) || errors.Is(err, pane.ErrGone) {
		return tm.gone(e, t)
	}
	if err != nil {
		return err
	}
	tm.typing.bytes += len(input)
	tm.typing.sends++
	tm.typing.last = e.Sys.now()
	return nil
}

// open opens a typing session on the seat of t. A journal that cannot be written opens none,
// and takes back the hold it put on.
func (tm *Terminal) open(e Env, t *Task) (bool, error) {
	s := &typing{start: e.Sys.now(), last: e.Sys.now()}
	held, err := t.holdLocked(tm.Seat, true, tm.mark)
	if err != nil {
		return false, err
	}
	detail := "the seat was on hold already, and stays on it"
	if s.held = held; held {
		detail = "the workbench put the seat on hold while the lead types"
	}
	if _, err := t.dir.AppendEvent(taskdir.Event{Kind: taskdir.EventTerminalTyping, Seat: tm.Seat, Time: s.start, Detail: detail}); err != nil {
		if s.held {
			_, herr := t.holdLocked(tm.Seat, false, tm.mark)
			err = errors.Join(err, herr)
		}
		return held, fmt.Errorf("the journal of task %s cannot record the typing, so nothing was typed: %w", tm.ID, err)
	}
	tm.typing = s
	return held, nil
}

// EndTyping ends the open typing session, if any, for end, one of the Typing ends: it takes
// the seat off a hold the session put on, and records terminal.typed with what the session
// typed, counted.
func (tm *Terminal) EndTyping(e Env, end string) error {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.end(e, end)
}

// Close ends the open typing session, if any, as EndTyping does, and closes tm: Type refuses
// from then on. Whoever drops the last reference to a terminal closes it, so no input that
// raced the drop opens a session nobody ends.
func (tm *Terminal) Close(e Env, end string) error {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	tm.closed = true
	return tm.end(e, end)
}

// EndIdle ends the open typing session as TypingIdle once its last input is idle old, and
// reports whether it did.
func (tm *Terminal) EndIdle(e Env, idle time.Duration) (bool, error) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if tm.typing == nil || e.Sys.now().Sub(tm.typing.last) < idle {
		return false, nil
	}
	return true, tm.end(e, TypingIdle)
}

func (tm *Terminal) end(e Env, end string) error {
	s := tm.typing
	if s == nil {
		return nil
	}
	tm.typing = nil
	note, dir := "it stays on the hold it had", taskdir.Dir("")
	var err error
	t, lerr := tm.live(e, false)
	switch {
	case lerr == nil:
		dir = t.dir
		if s.held {
			note = "hold taken off"
			if off, herr := hold(e, tm.tag(), tm.UUID, false, tm.mark); herr != nil {
				note, err = "hold not taken off: "+esc.OneLine(herr.Error()), herr
			} else if !off {
				note = "the hold was no longer the workbench's, as munsu hold took it over or off, so it was left as it is"
			}
		}
	case errors.Is(lerr, ErrStopped):
		// A stopped task's record keeps its journal; its stop took the hold off.
		r, rerr := StoppedAs(e, tm.ID, tm.UUID)
		if rerr != nil || r == nil {
			return errors.Join(lerr, rerr)
		}
		dir, note = r.dir, "the task stopped"
	default:
		return lerr
	}
	detail := fmt.Sprintf("ended %s: %s in %s over %s; %s", end, Count(s.bytes, "byte"), Count(s.sends, "send"),
		e.Sys.now().Sub(s.start).Round(time.Second), note)
	if _, jerr := dir.AppendEvent(taskdir.Event{Kind: taskdir.EventTerminalTyped, Seat: tm.Seat, Time: e.Sys.now(), Detail: detail}); jerr != nil {
		err = errors.Join(err, fmt.Errorf("the journal of task %s cannot record the end of the typing: %w", tm.ID, jerr))
	}
	return err
}
