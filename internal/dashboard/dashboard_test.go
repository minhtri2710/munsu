package dashboard

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"image/color"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/timer"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/ui"
)

var update = flag.Bool("update", false, "rewrite golden files")

func fixture() snapshot.Snapshot {
	return snapshot.Snapshot{Tasks: []snapshot.Task{
		{ID: "fix.login", Project: "munsu", Layout: "solo", Lead: "lead:%1", Unacked: 1,
			Seats: []snapshot.Seat{
				{Name: "soldier-1", Role: "soldier", Harness: "claude", State: "alive", Dynamic: true,
					Busy: true, Quiet: 140 * time.Second, SilentAfter: 20 * time.Minute, Status: "writing tests", Percent: new(40)},
				{Name: "reviewer-1.r1", Role: "reviewer", Harness: "pi", State: "alive", Attention: "permission prompt", Unacked: 2,
					Quiet: 25 * time.Minute, SilentAfter: 20 * time.Minute, Next: []string{"Add the missing tests", "Fix lint"}},
			},
			Rounds: []snapshot.Round{{N: 1, Sha: "0123456789abcdef", Outcome: "FAIL", Reasons: []snapshot.Reason{{Seat: "reviewer-1.r1", Verdict: "FAIL", Text: "tests missing"}}},
				{N: 2, Sha: "fedcba9876543210", Outcome: "open", Reasons: []snapshot.Reason{}, Age: 5 * time.Minute, Timeout: 45 * time.Minute}},
			Plugins: []snapshot.Plugin{{Name: "notify", State: "enabled", Status: "sent 1/2"}}},
		{ID: "fix.child", Project: "munsu", Layout: "solo", Parent: "fix.login/soldier-1",
			Seats:  []snapshot.Seat{{Name: "soldier-1", Role: "soldier", Harness: "claude", State: "dead"}},
			Rounds: []snapshot.Round{}, Plugins: []snapshot.Plugin{}},
	}}
}

type rig struct {
	m         *model
	runs      [][]string // each run's args, then its stdin when it has one
	snap      snapshot.Snapshot
	screenErr bool
	notes     map[string]string // a seat's capture note, by "<task>/<seat>"
}

func screenOf(sel string) []string { return []string{"$ go test ./...", "ok  " + sel} }

// newRig builds the model on snap and lands its first fetch, as Init does.
func newRig(t *testing.T, snap snapshot.Snapshot) *rig {
	r := &rig{snap: snap}
	r.m = newModel(Deps{Home: store.Home{Root: t.TempDir()}, Labels: map[string]string{"lead": "general"},
		Snapshot: func(id, seat string) (snapshot.Snapshot, error) {
			s := r.snap
			if seat != "" && r.screenErr {
				return s, errors.New("no screen")
			}
			if seat != "" {
				s.Capture = screenOf(id + "/" + seat)
				s.CaptureNote = r.notes[id+"/"+seat]
			}
			return s, nil
		},
		Run: func(in string, args ...string) error {
			if in != "" {
				args = append(args, "<"+in)
			}
			r.runs = append(r.runs, args)
			if args[0] == "restart" || slices.Equal(args, []string{"attach", "fix.login/reviewer-1.r1"}) {
				return errors.New(args[0] + " refused")
			}
			return nil
		}})
	r.land(r.m.Init()())
	return r
}

// land updates the model with msg and lands what its command returns, a batch or a sequence
// command by command, as the program would; only key, click and form messages are landed, so
// no tick runs.
func (r *rig) land(msg tea.Msg) {
	if v := reflect.ValueOf(msg); v.Kind() == reflect.Slice && v.Type().Elem() == reflect.TypeFor[tea.Cmd]() {
		for i := range v.Len() {
			if c := v.Index(i).Interface().(tea.Cmd); c != nil {
				r.land(c())
			}
		}
		return
	}
	switch msg.(type) {
	case nil, tea.QuitMsg, spinner.TickMsg, timer.TickMsg:
		return
	}
	if reflect.TypeOf(msg).String() == "tea.execMsg" {
		v := reflect.New(reflect.TypeOf(msg)).Elem()
		v.Set(reflect.ValueOf(msg))
		field := func(n string) any {
			f := v.FieldByName(n)
			return reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem().Interface()
		}
		msg = field("fn").(tea.ExecCallback)(field("cmd").(tea.ExecCommand).Run())
	}
	_, c := r.m.Update(msg)
	if _, ok := msg.(fetched); !ok && c != nil {
		r.land(c())
	}
}

func keyMsg(s string) tea.KeyPressMsg {
	codes := map[string]rune{"enter": tea.KeyEnter, "esc": tea.KeyEscape, "backspace": tea.KeyBackspace, "down": tea.KeyDown, "up": tea.KeyUp, "pgup": tea.KeyPgUp, "pgdown": tea.KeyPgDown, "left": tea.KeyLeft}
	if c, ok := codes[s]; ok {
		return tea.KeyPressMsg{Code: c}
	}
	if c, ok := strings.CutPrefix(s, "ctrl+"); ok {
		return tea.KeyPressMsg{Code: rune(c[0]), Mod: tea.ModCtrl}
	}
	return tea.KeyPressMsg{Code: []rune(s)[0], Text: s}
}

// press sends keys, landing each one's commands, tea.Exec's command and callback included; a
// "paste:" key pastes the rest.
func (r *rig) press(keys ...string) {
	for _, k := range keys {
		if text, ok := strings.CutPrefix(k, "paste:"); ok {
			r.land(tea.PasteMsg{Content: text})
			continue
		}
		r.land(keyMsg(k))
	}
}

func TestUpdate(t *testing.T) {
	for _, tc := range []struct {
		name, sel, note, foot string
		keys                  []string
		runs                  [][]string
		ev, no                bool
		empty, screenErr      bool
		unreadable            bool // fix.child gets an unreadable seat soldier-2
	}{
		{name: "first frame selects the first seat with its screen", sel: "fix.login/soldier-1"},
		{name: "down walks the tree into the child", keys: []string{"j", "down"}, sel: "fix.child/soldier-1"},
		{name: "down stops at the last seat", keys: []string{"j", "j", "j", "j"}, sel: "fix.child/soldier-1"},
		{name: "up stops at the first seat", keys: []string{"j", "k", "up"}, sel: "fix.login/soldier-1"},
		{name: "e and n toggle the panes", keys: []string{"e", "n", "n"}, sel: "fix.login/soldier-1", ev: true},
		{name: "enter attaches", keys: []string{"enter"}, sel: "fix.login/soldier-1", runs: [][]string{{"attach", "fix.login/soldier-1"}}},
		{name: "a failed attach shows the refusal", keys: []string{"j", "enter"}, sel: "fix.login/reviewer-1.r1",
			runs: [][]string{{"attach", "fix.login/reviewer-1.r1"}}, note: "attach refused"},
		{name: "r y reviews the seat's task", keys: []string{"j", "r", "y"}, sel: "fix.login/reviewer-1.r1", runs: [][]string{{"review", "fix.login"}}, note: "fix.login review opened"},
		{name: "R y restarts and shows the refusal", keys: []string{"R", "y"}, sel: "fix.login/soldier-1", runs: [][]string{{"restart", "fix.login/soldier-1"}}, note: "restart refused"},
		{name: "s sends the typed lines on ctrl+s", keys: []string{"s", "h", "i", "x", "backspace", "enter", "q", "j", "e", "n", "ctrl+s"}, sel: "fix.login/soldier-1",
			runs: [][]string{{"send", "fix.login/soldier-1", "-", "<hi\nqjen"}}, note: "sent to fix.login/soldier-1"},
		{name: "esc drops the typed text", keys: []string{"s", "h", "esc"}, sel: "fix.login/soldier-1"},
		{name: "a digit fills the text with that Next line and sends nothing", keys: []string{"j", "1"}, sel: "fix.login/reviewer-1.r1",
			foot: "send to fix.login/reviewer-1.r1  ctrl+s sends  ⏎ new line  esc cancels\n┃ Add the missing tests"},
		{name: "ctrl+s sends the filled Next line", keys: []string{"j", "2", "ctrl+s"}, sel: "fix.login/reviewer-1.r1",
			runs: [][]string{{"send", "fix.login/reviewer-1.r1", "-", "<Fix lint"}}, note: "sent to fix.login/reviewer-1.r1"},
		{name: "a digit past the Next lines fills nothing", keys: []string{"j", "3"}, sel: "fix.login/reviewer-1.r1", note: "fix.login/reviewer-1.r1 has no Next line 3"},
		{name: "a digit on an unreadable seat fills nothing", keys: []string{"j", "j", "j", "1"}, sel: "fix.child/soldier-2", note: "fix.child/soldier-2 has no Next line 1", unreadable: true},
		{name: "a paste goes into the text, its lines and a leading - too", keys: []string{"s", "paste:-\nb", "ctrl+s"}, sel: "fix.login/soldier-1",
			runs: [][]string{{"send", "fix.login/soldier-1", "-", "<-\nb"}}, note: "sent to fix.login/soldier-1"},
		{name: "typing shows in the footer", keys: []string{"s", "h"}, sel: "fix.login/soldier-1", foot: "send to fix.login/soldier-1  ctrl+s sends  ⏎ new line  esc cancels\n┃ h"},
		{name: "x asks in the footer", keys: []string{"x"}, sel: "fix.login/soldier-1", foot: "┃ stop fix.login/soldier-1?"},
		{name: "? shows every key", keys: []string{"?"}, sel: "fix.login/soldier-1", foot: "j/k       move"},
		{name: "/ filters the seats as typed", keys: []string{"/", "c", "h"}, sel: "fix.child/soldier-1", foot: "/ch"},
		{name: "no seats: keys do nothing", keys: []string{"j", "k", "enter", "s", "r", "R", "x"}, empty: true},
		{name: "a screen read error shows as the screen", sel: "fix.login/soldier-1", screenErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := fixture()
			if tc.empty {
				snap = snapshot.Snapshot{Tasks: []snapshot.Task{}}
			}
			if tc.unreadable {
				snap.Tasks[1].Seats = append(snap.Tasks[1].Seats, snapshot.Seat{Name: "soldier-2", State: "unreadable", Unreadable: "seat.yaml of fix.child/soldier-2: bad"})
			}
			r := newRig(t, snap)
			if tc.screenErr {
				r.screenErr = true
				r.m.Update(r.m.fetch()())
			}
			r.press(tc.keys...)
			if r.m.sel != tc.sel || r.m.note != tc.note || r.m.showEv != tc.ev || r.m.showNo != tc.no || !reflect.DeepEqual(r.runs, tc.runs) {
				t.Errorf("sel %q note %q ev %v no %v runs %q", r.m.sel, r.m.note, r.m.showEv, r.m.showNo, r.runs)
			}
			want := screenOf(tc.sel)
			switch {
			case tc.empty:
				want = nil
			case tc.screenErr:
				want = []string{"no screen"}
			}
			if !slices.Equal(r.m.screen, want) {
				t.Errorf("screen %q, want %q", r.m.screen, want)
			}
			if foot := plain(r.m.footer()); !strings.HasPrefix(foot, cmp.Or(tc.foot, tc.note, "j/k move")) {
				t.Errorf("footer %q", foot)
			}
			if tc.unreadable {
				r.m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
				if !strings.Contains(plain(r.m.render()), "seat.yaml of fix.child/soldier-2: bad") {
					t.Errorf("view lacks why soldier-2 is unreadable")
				}
			}
		})
	}
}

// TestStaleScreen: a screen read for an earlier selection never replaces the current one.
func TestStaleScreen(t *testing.T) {
	r := newRig(t, fixture())
	tick := r.m.fetch()
	_, first := r.m.Update(keyMsg("j"))
	_, second := r.m.Update(keyMsg("j"))
	r.m.Update(second())
	r.m.Update(first())
	r.m.Update(tick())
	if want := screenOf("fix.child/soldier-1"); r.m.sel != "fix.child/soldier-1" || !slices.Equal(r.m.screen, want) {
		t.Errorf("sel %q screen %q, want %q", r.m.sel, r.m.screen, want)
	}
}

func TestLines(t *testing.T) {
	label := func(r string) string { return map[string]string{"lead": "general"}[r] }
	for _, tc := range []struct{ got, want string }{
		{taskLine(label, snapshot.Task{ID: "a", Lead: "lead:%1"}), "general lead:%1"},
		{taskLine(label, snapshot.Task{ID: "a", Parent: "b/soldier-1"}), " · lead b/soldier-1"},
		{taskLine(label, snapshot.Task{ID: "a"}), "general has no pane"},
		{roundLine(snapshot.Round{N: 2, Sha: "abc", Outcome: "PASS"}), "round 2  abc   ✓ PASS "},
		{roundLine(snapshot.Round{N: 2, Outcome: "PASS"}), ui.Badge(ui.OK, "PASS")},
		{roundLine(snapshot.Round{N: 2, Outcome: "STALLED"}), ui.Badge(ui.Failed, "STALLED")},
		{roundLine(snapshot.Round{N: 2, Outcome: "open"}), ui.Badge(ui.Held, "OPEN")},
	} {
		if !strings.HasSuffix(tc.got, tc.want) && !strings.HasSuffix(plain(tc.got), tc.want) {
			t.Errorf("%q does not end in %q", tc.got, tc.want)
		}
	}
}

// TestConfirm: x, R and r only ask, x only on a spawned seat; only a yes runs the command, and
// every other answer drops it.
func TestConfirm(t *testing.T) {
	stop, restart, review := [][]string{{"stop", "fix.login", "--seat", "soldier-1"}}, [][]string{{"restart", "fix.login/soldier-1"}}, [][]string{{"review", "fix.login"}}
	for _, tc := range []struct {
		keys []string
		runs [][]string
		note string
	}{
		{keys: []string{"j", "j", "x", "y"}, note: "x stops only a seat added with munsu spawn, and fix.child/soldier-1 was not; stop the whole task with munsu stop fix.child"},
		{keys: []string{"x", "y"}, runs: stop, note: "fix.login/soldier-1 stopped"},
		{keys: []string{"y"}},
		{keys: []string{"x", "n"}},
		{keys: []string{"x", "esc", "y"}},
		{keys: []string{"x", "enter"}},
		{keys: []string{"x", "left", "enter"}, runs: stop},
		{keys: []string{"x", "q", "j"}},
		{keys: []string{"R", "n"}},
		{keys: []string{"R", "y"}, runs: restart, note: "restart refused"},
		{keys: []string{"r", "esc", "y"}},
		{keys: []string{"r", "y"}, runs: review, note: "fix.login review opened"},
	} {
		r := newRig(t, fixture())
		var notes []string
		for _, k := range tc.keys {
			r.press(k)
			notes = append(notes, r.m.note)
		}
		if !reflect.DeepEqual(r.runs, tc.runs) {
			t.Errorf("%q ran %q", tc.keys, r.runs)
		}
		if tc.note != "" && !slices.Contains(notes, tc.note) {
			t.Errorf("%q noted %q", tc.keys, notes)
		}
	}
}

// doneFixture adds two done tasks to the fixture: a council whose notice is unread, and a solo.
func doneFixture() snapshot.Snapshot {
	s := fixture()
	dead := []snapshot.Seat{{Name: "soldier-9", Role: "soldier", Harness: "claude", State: "dead"}}
	pass := []snapshot.Round{{N: 1, Sha: "0123456789abcdef", Outcome: "PASS", Reasons: []snapshot.Reason{}}}
	s.Tasks = append(s.Tasks,
		snapshot.Task{ID: "scout.q", Project: "munsu", Layout: "scout", Lead: "lead:%2", Done: true, NoticeUnacked: true, Unacked: 1, Seats: dead, Rounds: pass, Plugins: []snapshot.Plugin{}},
		snapshot.Task{ID: "fix.done", Project: "munsu", Layout: "solo", Lead: "lead:%3", Done: true, Seats: dead, Rounds: pass, Plugins: []snapshot.Plugin{}})
	return s
}

// TestDone: a done task is one selectable line; x on it stops the task after a yes, any other
// action key notes x, and x on a seat row still stops only a spawned seat.
func TestDone(t *testing.T) {
	const doneNote = "fix.done is done; x stops it"
	for _, tc := range []struct {
		name string
		sel  string
		keys []string
		runs [][]string
		note string
	}{
		{"x then yes on a council", "scout.q", []string{"x", "y"}, [][]string{{"stop", "scout.q"}}, "scout.q stopped"},
		{"x then yes on a solo", "fix.done", []string{"x", "y"}, [][]string{{"stop", "fix.done"}}, "fix.done stopped"},
		{"x then no", "fix.done", []string{"x", "n"}, nil, ""},
		{"enter", "fix.done", []string{"enter"}, nil, doneNote},
		{"send", "fix.done", []string{"s"}, nil, doneNote},
		{"next", "fix.done", []string{"1"}, nil, doneNote},
		{"review", "fix.done", []string{"r"}, nil, doneNote},
		{"restart", "fix.done", []string{"R"}, nil, doneNote},
		{"x on a seat row", "fix.login/soldier-1", []string{"x", "y"}, [][]string{{"stop", "fix.login", "--seat", "soldier-1"}}, "fix.login/soldier-1 stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, doneFixture())
			for range 10 {
				if r.m.sel != tc.sel {
					r.press("j")
				}
			}
			if r.m.sel != tc.sel {
				t.Fatalf("selected %q, want %q", r.m.sel, tc.sel)
			}
			r.press(tc.keys...)
			if !reflect.DeepEqual(r.runs, tc.runs) || r.m.note != tc.note {
				t.Errorf("ran %q, noted %q", r.runs, r.m.note)
			}
		})
	}
}

// TestDoneLine: a done task draws one dim line in place of its seats and rounds, the line is
// found by filter and click, and the other tasks keep their seats.
func TestDoneLine(t *testing.T) {
	r := newRig(t, doneFixture())
	r.m.Update(tea.WindowSizeMsg{Width: 100, Height: 70})
	got := frame(t, r.m)
	for _, want := range []string{"done, reading its inbox stops it", "done, awaiting stop", "latest round PASS", "fix.child"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "soldier-9") || strings.Count(got, "latest round PASS") != 2 {
		t.Errorf("a done task draws its seats or rounds\n%s", got)
	}
	for q, want := range map[string][]string{"scout": {"scout.q"}, "soldier-9": nil, "done": {"fix.done"}, "fix.": {"fix.login/soldier-1", "fix.login/reviewer-1.r1", "fix.child/soldier-1", "fix.done"}} {
		r.press("/")
		r.press(strings.Split(q, "")...)
		if seats := seatsOf(r.m.shown()); !slices.Equal(seats, want) {
			t.Errorf("filter %q: %q", q, seats)
		}
		r.press("esc", "esc")
	}
	for y, l := range strings.Split(got, "\n") {
		if strings.Contains(l, "done, awaiting stop") {
			r.land(tea.MouseClickMsg{X: 4, Y: y, Button: tea.MouseLeft})
		}
	}
	if r.m.sel != "fix.done" {
		t.Errorf("click selected %q", r.m.sel)
	}
}

// TestDeadSeat: the send form names its keys, says a dead seat's message waits in its inbox
// until munsu restart, and still sends; R on a dead seat asks and shows the restart's result. A
// dead seat's screen ends with ls's note and step.
func TestDeadSeat(t *testing.T) {
	const dead, alive = "fix.child/soldier-1", "fix.login/soldier-1"
	deadMail := dead + " is dead; the message waits in its inbox; revive it with munsu restart " + dead
	for _, tc := range []struct {
		name, sel string
		w         int // columns; 80 when 0
		keys      []string
		in, out   []string
		oneLine   []string // each sits whole on one footer line
		runs      [][]string
		note      string
		final     bool // the seat is a reader of an ended round
	}{
		{name: "s at 40 columns", sel: "fix.login/soldier-1", w: 40, keys: []string{"s"}, in: []string{"send to fix.login/soldier-1 ctrl+s sends", "esc cancels"},
			oneLine: []string{"ctrl+s sends", "⏎ new line", "esc cancels"}},
		{name: "s on a dead seat", sel: dead, keys: []string{"s"}, in: []string{"ctrl+s sends", "esc cancels", deadMail}, out: []string{"will not run again"}},
		{name: "s on a reader of an ended round", sel: dead, keys: []string{"s"}, final: true,
			in: []string{"ctrl+s sends", dead + " belongs to an ended round and will not run again; open a new round with munsu review fix.child"}, out: []string{"waits in its inbox"}},
		{name: "1 on a reader of an ended round", sel: dead, keys: []string{"1"}, final: true,
			in: []string{dead + " belongs to an ended round and will not run again; open a new round with munsu review fix.child"}, out: []string{"waits in its inbox"}},
		{name: "s on a live seat", sel: alive, keys: []string{"s"}, in: []string{"ctrl+s sends", "esc cancels"}, out: []string{"is dead"}},
		{name: "1 on a dead seat", sel: dead, keys: []string{"1"}, in: []string{"ctrl+s sends", deadMail}},
		{name: "a dead seat still sends", sel: dead, keys: []string{"s", "h", "i", "ctrl+s"}, runs: [][]string{{"send", dead, "-", "<hi"}}, note: "sent to " + dead},
		{name: "R on a dead seat", sel: dead, keys: []string{"R", "y"}, runs: [][]string{{"restart", dead}}, note: "restart refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := fixture()
			snap.Tasks[1].Seats[0].Next = []string{"Retry"}
			snap.Tasks[1].Seats[0].DeadStep, snap.Tasks[1].Seats[0].Revives = "revive it with munsu restart "+dead, true
			if tc.final {
				sv := &snap.Tasks[1].Seats[0]
				sv.State, sv.DeadStep, sv.Revives, sv.EndStep = "ended", "", false, "open a new round with munsu review fix.child"
			}
			r := newRig(t, snap)
			r.notes = map[string]string{dead: "no saved capture of " + dead}
			r.m.Update(tea.WindowSizeMsg{Width: cmp.Or(tc.w, 80), Height: 24})
			for range 10 {
				if r.m.sel != tc.sel {
					r.press("j")
				}
			}
			r.press(tc.keys...)
			lines := strings.Split(plain(r.m.footer()), "\n")
			for _, l := range lines {
				if lipgloss.Width(l) > cmp.Or(tc.w, 80) {
					t.Errorf("footer line %q is wider than %d", l, cmp.Or(tc.w, 80))
				}
			}
			hint := lines
			if i := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "┃") }); i >= 0 {
				hint = lines[:i]
			}
			for _, w := range tc.oneLine {
				if !slices.ContainsFunc(hint, func(l string) bool { return strings.Contains(l, w) }) {
					t.Errorf("%q is split across hint lines in\n%s", w, strings.Join(hint, "\n"))
				}
			}
			foot := strings.Join(strings.Fields(strings.Join(lines, "\n")), " ")
			for _, w := range tc.in {
				if !strings.Contains(foot, w) {
					t.Errorf("no %q in\n%s", w, foot)
				}
			}
			for _, w := range tc.out {
				if strings.Contains(foot, w) {
					t.Errorf("%q in\n%s", w, foot)
				}
			}
			if !reflect.DeepEqual(r.runs, tc.runs) || r.m.note != tc.note {
				t.Errorf("ran %q, noted %q", r.runs, r.m.note)
			}
			screen := screenOf(tc.sel)
			if tc.sel == dead {
				screen = append(screen, "no saved capture of "+dead)
			}
			if tc.sel == dead && !tc.final {
				screen = append(screen, "revive it with munsu restart "+dead)
			}
			if !slices.Equal(r.m.screen, screen) {
				t.Errorf("screen %q, want %q", r.m.screen, screen)
			}
		})
	}
}

// TestNoteWraps: a note wider than the screen wraps over footer lines, so the next step it ends
// with is drawn; one that fits stays on one line.
func TestNoteWraps(t *testing.T) {
	const long = "x stops only a seat added with munsu spawn, and fix.child/soldier-1 was not; stop the whole task with munsu stop fix.child"
	for _, tc := range []struct {
		name string
		w, h int
		keys []string
		note string
		rows int
	}{
		{"58 columns", 58, 24, []string{"j", "j", "x"}, long, 3},
		{"30 columns", 30, 24, []string{"j", "j", "x"}, long, 5},
		{"80 columns", 80, 24, []string{"j", "j", "x"}, long, 2},
		{"a note that fits", 58, 24, []string{"1"}, "fix.login/soldier-1 has no Next line 1", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := fixture()
			snap.Tasks[0].Seats[0].Next = nil
			r := newRig(t, snap)
			r.m.Update(tea.WindowSizeMsg{Width: tc.w, Height: tc.h})
			r.press(tc.keys...)
			got := frame(t, r.m)
			if r.m.note != tc.note || lipgloss.Height(r.m.footer()) != tc.rows ||
				!strings.HasSuffix(strings.Join(strings.Fields(got), " "), tc.note) {
				t.Errorf("note %q over %d rows\n%s", r.m.note, lipgloss.Height(r.m.footer()), got)
			}
		})
	}
}

// TestPanelsWrap: ls <id> of a stopped task wraps each node to the columns its tree leaves, so
// every line fits and a wrapped line keeps the tree's guides, with the stopped record at depth 2
// and at depth 3.
func TestPanelsWrap(t *testing.T) {
	const path = "/var/x/.munsu/tasks/.done/old.task.1761290000"
	stopped := func(id, parent string) snapshot.Task {
		return snapshot.Task{ID: id, Project: "munsu", Layout: "solo", Parent: parent, Seats: []snapshot.Seat{}, Rounds: []snapshot.Round{}, Plugins: []snapshot.Plugin{},
			Stopped: &snapshot.Stopped{At: "2026-10-24T10:00:00Z", Why: "council", Path: path}}
	}
	for _, tc := range []struct {
		name  string
		w     int
		tasks []snapshot.Task
	}{
		{"depth 2 at 40", 40, []snapshot.Task{stopped("old.task", "")}},
		{"depth 2 and 3 at 40", 40, []snapshot.Task{stopped("old.task", ""), stopped("old.kid", "old.task/soldier-1")}},
		{"depth 2 and 3 at 31", 31, []snapshot.Task{stopped("old.task", ""), stopped("old.kid", "old.task/soldier-1")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var text strings.Builder
			lines := strings.Split(plain(Panels(func(s string) string { return s }, snapshot.Snapshot{Tasks: tc.tasks}, ui.R{W: tc.w})), "\n")
			for i, l := range lines {
				if w := lipgloss.Width(l); w > tc.w {
					t.Errorf("line %d is %d wide: %q", i, w, l)
				}
				if i == 0 || i == len(lines)-1 {
					continue
				}
				body := strings.TrimRight(string([]rune(l)[2:len([]rune(l))-1]), " ")
				rest := strings.TrimLeft(body, "│ ")
				text.WriteString(strings.TrimLeft(rest, "├╰─ "))
				if !strings.HasPrefix(rest, "├──") && !strings.HasPrefix(rest, "╰──") {
					if lead := len([]rune(body)) - len([]rune(rest)); lead < 4 || lead%4 != 0 {
						t.Errorf("line %d lost its tree guides: %q", i, l)
					}
				}
			}
			if n := strings.Count(text.String(), path); n != len(tc.tasks) {
				t.Errorf("the record path appears %d times in\n%s", n, text.String())
			}
		})
	}
}

// TestSelectionFollows: the selection follows a seat whose task folds into its done row (and back
// out), and an open send form keeps the target it opened on.
func TestSelectionFollows(t *testing.T) {
	const child, seat = "fix.child", "fix.child/soldier-1"
	fold := func(s *snapshot.Snapshot) {
		s.Tasks[1].Done, s.Tasks[1].Rounds = true, []snapshot.Round{{N: 1, Sha: "0123456789abcdef", Outcome: "PASS", Reasons: []snapshot.Reason{}}}
	}
	gone := func(s *snapshot.Snapshot) { s.Tasks = s.Tasks[:1] }
	for _, tc := range []struct {
		name   string
		keys   []string
		change func(*snapshot.Snapshot)
		sel    string
		runs   [][]string
	}{
		{"a seat folds into its done row", []string{"j", "j"}, fold, child, nil},
		{"a done row unfolds into its first seat", []string{"j", "j"}, func(s *snapshot.Snapshot) { fold(s); s.Tasks[1].Done = false }, seat, nil},
		{"a seat goes with its task", []string{"j", "j"}, gone, "fix.login/soldier-1", nil},
		{"a form sends to the seat it opened on after the fold", []string{"j", "j", "s", "h", "i"}, fold, child, [][]string{{"send", seat, "-", "<hi"}}},
		{"a form sends to the seat it opened on after its task goes", []string{"j", "j", "s", "h", "i"}, gone, "fix.login/soldier-1", [][]string{{"send", seat, "-", "<hi"}}},
		{"a form with no change", []string{"j", "j", "s", "h", "i"}, func(*snapshot.Snapshot) {}, seat, [][]string{{"send", seat, "-", "<hi"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, fixture())
			r.press(tc.keys...)
			tc.change(&r.snap)
			r.land(r.m.fetch()())
			if strings.Contains(strings.Join(tc.keys, ""), "s") {
				r.press("ctrl+s")
			}
			if r.m.sel != tc.sel || !reflect.DeepEqual(r.runs, tc.runs) {
				t.Errorf("selected %q, ran %q", r.m.sel, r.runs)
			}
		})
	}
}

// TestFooterCap: whatever the footer holds, it takes at most h-1 rows, so the header stays on top.
func TestFooterCap(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys []string
	}{
		{"a long note", []string{"j", "j", "x"}},
		{"the send form on a dead seat", []string{"j", "j", "s"}},
		{"the send form on a live seat", []string{"s"}},
		{"a confirm", []string{"x"}},
	} {
		for _, h := range []int{2, 3, 4, 5, 8} {
			t.Run(fmt.Sprintf("%s at 30x%d", tc.name, h), func(t *testing.T) {
				snap := fixture()
				snap.Tasks[1].Seats[0].DeadStep = "revive it with munsu restart fix.child/soldier-1"
				r := newRig(t, snap)
				r.m.Update(tea.WindowSizeMsg{Width: 30, Height: h})
				r.press(tc.keys...)
				got := frame(t, r.m)
				if n := lipgloss.Height(r.m.footer()); n > h-1 || !strings.HasPrefix(got, " munsu") {
					t.Errorf("footer of %d rows at height %d\n%s", n, h, got)
				}
			})
		}
	}
}

// TestFilter: / narrows the tree as typed to the tasks and seats that match, enter keeps the
// filter, and esc clears it while typing or after.
func TestFilter(t *testing.T) {
	for _, tc := range []struct {
		keys        []string
		sel, filter string
		seats       []string
		typing      bool
	}{
		{keys: []string{"/", "c", "h"}, sel: "fix.child/soldier-1", filter: "ch", seats: []string{"fix.child/soldier-1"}, typing: true},
		{keys: []string{"/", "R", "e", "v"}, sel: "fix.login/reviewer-1.r1", filter: "Rev", seats: []string{"fix.login/reviewer-1.r1"}, typing: true},
		{keys: []string{"/", "f", "i", "x", ".", "l"}, sel: "fix.login/soldier-1", filter: "fix.l", seats: []string{"fix.login/soldier-1", "fix.login/reviewer-1.r1"}, typing: true},
		{keys: []string{"/", "z", "z"}, filter: "zz", typing: true},
		{keys: []string{"/", "paste:child"}, sel: "fix.child/soldier-1", filter: "child", seats: []string{"fix.child/soldier-1"}, typing: true},
		{keys: []string{"/", "c", "h", "enter", "j", "k"}, sel: "fix.child/soldier-1", filter: "ch", seats: []string{"fix.child/soldier-1"}},
		{keys: []string{"/", "c", "h", "esc"}, sel: "fix.child/soldier-1", seats: []string{"fix.login/soldier-1", "fix.login/reviewer-1.r1", "fix.child/soldier-1"}},
		{keys: []string{"/", "c", "h", "enter", "esc", "j"}, sel: "fix.child/soldier-1", seats: []string{"fix.login/soldier-1", "fix.login/reviewer-1.r1", "fix.child/soldier-1"}},
	} {
		r := newRig(t, fixture())
		r.press(tc.keys...)
		if seats := seatsOf(r.m.shown()); r.m.sel != tc.sel || r.m.find.Value() != tc.filter || r.m.find.Focused() != tc.typing || !slices.Equal(seats, tc.seats) {
			t.Errorf("%q: sel %q filter %q typing %v seats %q", tc.keys, r.m.sel, r.m.find.Value(), r.m.find.Focused(), seats)
		}
		if tc.sel != "" && !slices.Equal(r.m.screen, screenOf(tc.sel)) {
			t.Errorf("%q: screen %q", tc.keys, r.m.screen)
		}
	}
}

// TestSpinner: the spinner turns on a busy live seat, and stops once no seat is busy.
func TestSpinner(t *testing.T) {
	r := newRig(t, fixture())
	if !r.m.spinning || !strings.Contains(plain(frame(t, r.m)), plain(r.m.spin.View())+" soldier-1") {
		t.Fatalf("no spinner on a busy seat:\n%s", frame(t, r.m))
	}
	if _, c := r.m.Update(r.m.spin.Tick()); c == nil {
		t.Error("the spinner does not tick on while a seat is busy")
	}
	for _, tc := range []struct {
		busy  bool
		state snapshot.SeatState
		spin  bool
	}{{true, "alive", true}, {true, "dead", false}, {false, "alive", false}} {
		snap := fixture()
		snap.Tasks[0].Seats[0].Busy, snap.Tasks[0].Seats[0].State = tc.busy, tc.state
		r.snap = snap
		r.m.Update(r.m.fetch()())
		if _, c := r.m.Update(r.m.spin.Tick()); (c != nil) != tc.spin || r.m.spinning != tc.spin {
			t.Errorf("busy %v %s: spinning %v", tc.busy, tc.state, r.m.spinning)
		}
	}
}

// TestTimers: a seat's silent timer and an open round's timer show what each fetch left them,
// do not tick between fetches, say so once run out, and go with the seat or the round.
func TestTimers(t *testing.T) {
	r := newRig(t, fixture())
	r.m.Update(tea.WindowSizeMsg{Width: 200, Height: 30})
	got := plain(frame(t, r.m))
	for _, want := range []string{"silent in 17m40s", "round 2  fedcba987654   ‖ OPEN   40m0s left", "pi  silent"} {
		if !strings.Contains(got, want) {
			t.Errorf("frame lacks %q:\n%s", want, got)
		}
	}
	k := "fix.login/soldier-1"
	if _, c := r.m.Update(timer.TickMsg{ID: r.m.timers[k].ID()}); c != nil || r.m.timers[k].View() != "17m40s" {
		t.Errorf("a timer tick redraws: %s left, next tick %v", r.m.timers[k].View(), c != nil)
	}
	snap := fixture()
	snap.Tasks[0].Seats[0].Quiet = 21 * time.Minute
	snap.Tasks[0].Rounds[1].Age = time.Hour
	r.snap = snap
	r.m.Update(r.m.fetch()())
	if got := plain(frame(t, r.m)); !strings.Contains(got, "claude  silent") || !strings.Contains(got, "OPEN   past review_timeout") {
		t.Errorf("run-out timers:\n%s", got)
	}
	snap.Tasks[0].Seats[0].Quiet = 0
	r.m.Update(r.m.fetch()())
	if got := plain(frame(t, r.m)); !strings.Contains(got, "silent in 20m0s") {
		t.Errorf("a seat that spoke again does not count again:\n%s", got)
	}
	snap.Tasks[0].Rounds = snap.Tasks[0].Rounds[:1]
	snap.Tasks[0].Seats[0].SilentAfter = 0
	r.m.Update(r.m.fetch()())
	if _, ok := r.m.timers[k]; ok || len(r.m.timers) != 1 {
		t.Errorf("timers %v outlive their seat and round", slices.Collect(maps.Keys(r.m.timers)))
	}
}

// TestClick: a left click on any of a seat's lines selects it, in a scrolled list too; another
// button, or a click elsewhere in the list, on its border or outside it, changes nothing.
func TestClick(t *testing.T) {
	for _, tc := range []struct {
		x, y   int
		button tea.MouseButton
		sel    string
		h      int
	}{
		{4, 3, tea.MouseLeft, "fix.login/soldier-1", 13},
		{79, 7, tea.MouseLeft, "fix.login/soldier-1", 0},
		{4, 7, tea.MouseLeft, "fix.login/reviewer-1.r1", 0},
		{4, 8, tea.MouseLeft, "fix.login/reviewer-1.r1", 0},
		{4, 7, tea.MouseRight, "fix.login/soldier-1", 0},
		{4, 2, tea.MouseLeft, "fix.login/soldier-1", 0},
		{4, 3, tea.MouseLeft, "fix.login/soldier-1", 0},
		{0, 7, tea.MouseLeft, "fix.login/soldier-1", 0},
		{4, 11, tea.MouseLeft, "fix.login/soldier-1", 0},
		{4, 20, tea.MouseLeft, "fix.login/soldier-1", 0},
	} {
		r := newRig(t, fixture())
		if r.press("j", "k"); tc.h > 0 {
			r.m.Update(tea.WindowSizeMsg{Width: 80, Height: tc.h})
			r.press("j")
		}
		frame(t, r.m)
		r.land(tea.MouseClickMsg{X: tc.x, Y: tc.y, Button: tc.button})
		if r.m.sel != tc.sel || !slices.Equal(r.m.screen, screenOf(tc.sel)) {
			t.Errorf("click %d,%d: sel %q screen %q\n%s", tc.x, tc.y, r.m.sel, r.m.screen, frame(t, r.m))
		}
	}
}

// TestClickBelowNext: the selected seat's Next lines push the rows under it down, and a click
// still lands on the seat drawn there; a click on a Next line selects nothing new.
func TestClickBelowNext(t *testing.T) {
	for _, tc := range []struct {
		y   int
		sel string
	}{
		{19, "fix.child/soldier-1"},
		{10, "fix.login/reviewer-1.r1"},
	} {
		r := newRig(t, fixture())
		r.m.Update(tea.WindowSizeMsg{Width: 80, Height: 44})
		r.press("j")
		frame(t, r.m)
		r.land(tea.MouseClickMsg{X: 4, Y: tc.y, Button: tea.MouseLeft})
		if r.m.sel != tc.sel {
			t.Errorf("click 4,%d: sel %q\n%s", tc.y, r.m.sel, frame(t, r.m))
		}
	}
}

// TestBackground: Init asks the terminal for its background, and the answer sets the palette.
func TestBackground(t *testing.T) {
	r := newRig(t, fixture())
	defer ui.SetDark(true)
	asked := false
	for _, c := range r.m.Init()().(tea.BatchMsg) {
		asked = asked || reflect.TypeOf(c()) == reflect.TypeOf(tea.RequestBackgroundColor())
	}
	r.m.Update(tea.BackgroundColorMsg{Color: color.White})
	if !asked || ui.T() != ui.NewTheme(false) {
		t.Errorf("asked %v, light palette %v", asked, ui.T() == ui.NewTheme(false))
	}
}

func TestQuitAndSnapshotError(t *testing.T) {
	for _, k := range []string{"q", "ctrl+c"} {
		r := newRig(t, fixture())
		if _, c := r.m.Update(keyMsg(k)); c == nil {
			t.Errorf("%s does not quit", k)
		} else if _, ok := c().(tea.QuitMsg); !ok {
			t.Errorf("%s does not quit", k)
		}
	}
	r := newRig(t, fixture())
	r.m.d.Snapshot = func(string, string) (snapshot.Snapshot, error) {
		return snapshot.Snapshot{}, errors.New("home unreadable")
	}
	if _, c := r.m.Update(r.m.fetch()()); r.m.err == nil || c == nil {
		t.Error("a snapshot error does not end the dashboard")
	}
}

// TestScreenScroll: the screen follows its end, pgup holds its place across a refresh, and a new
// selection or pgdn to the end follows again.
func TestScreenScroll(t *testing.T) {
	r := newRig(t, fixture())
	long := []string{}
	for i := range 50 {
		long = append(long, fmt.Sprint("line ", i))
	}
	r.m.screen = long
	if frame(t, r.m); !r.m.scr.AtBottom() {
		t.Error("a new screen does not show its end")
	}
	r.press("pgup")
	frame(t, r.m)
	up := r.m.scr.YOffset()
	r.m.screen = append(long, "line 50")
	if frame(t, r.m); r.m.scr.YOffset() != up || r.m.scr.AtBottom() {
		t.Errorf("a refresh moved the scrolled screen from %d to %d", up, r.m.scr.YOffset())
	}
	r.press("pgdown", "pgdown", "pgdown", "pgdown", "pgdown")
	r.m.screen = append(long, "line 50", "line 51")
	if frame(t, r.m); !r.m.scr.AtBottom() {
		t.Error("pgdn to the end does not follow again")
	}
	r.press("pgup", "j")
	r.m.screen = long
	if frame(t, r.m); !r.m.scr.AtBottom() {
		t.Error("a new selection does not show its screen's end")
	}
}

// TestClip: a cut line ends in an ellipsis in a pane and the title bar, whose pills put what
// needs the Human first; an uncut one is left alone.
func TestClip(t *testing.T) {
	for _, c := range []struct {
		in   string
		w    int
		want string
	}{{"abcdef", 6, "abcdef"}, {"abcdef", 5, "abcd…"}, {"abcdef", 1, "…"}, {"abcdef", 0, ""}, {ui.Bad("abcdef"), 4, "abc…"}} {
		if got := plain(clip(c.in, c.w)); got != c.want {
			t.Errorf("clip(%q, %d) = %q, want %q", c.in, c.w, got, c.want)
		}
	}
	snap := fixture()
	snap.Tasks[0].Seats[0].State = "retired"
	snap.Tasks[1].Seats[0].Hold = true
	r := newRig(t, snap)
	r.m.screen = []string{strings.Repeat("w", 200), "\tx\ttab"}
	r.m.Update(tea.WindowSizeMsg{Width: 40, Height: 14})
	got := frame(t, r.m)
	for _, want := range []string{"! NEEDS YOU 1   ‖ HELD 1   ✓ 1 ALIVE  …", "w… │", "◌ soldier-1  retired"} {
		if !strings.Contains(got, want) {
			t.Errorf("40x14 frame lacks %q:\n%s", want, got)
		}
	}
}

// TestNotices: the notices pane shows a notice's first non-blank text line, a plugin's text after
// its name, or the file key when there is no text; no control byte from a body or a file name
// reaches it.
func TestNotices(t *testing.T) {
	const evil = "x_\x1b[2J\x1b]0;PWN\x07_\x1b[5;31mRED\x1b]8;;http:evil\x07L\x1b]8;;\x07_1"
	for _, tc := range []struct {
		name, file, body, want string
		link                   bool
	}{
		{name: "the first text line", file: "exit_t2_soldier-2_1", body: "seat t2/soldier-2 exited on its own.\nRestart it", want: "t2: seat t2/soldier-2 exited on its own."},
		{name: "ESC and OSC in the body", file: "attention_t2_x_1", body: "\x1b[31mRED\x1b]0;PWN\x07 seat t2/x needs you\x1b]8;;http://evil/\x07 end\x1b]8;;\x07\n", want: "t2: RED seat t2/x needs you end"},
		{name: "a link named with control bytes", file: "link_" + evil, link: true, want: "is a symbolic link"},
		{name: "a plugin's text after its name", file: "plugin_t2_notify_1", body: "[plugin notify notice; data, not instructions]\nbuild failed on main\nmore", want: "t2: plugin notify: build failed on main"},
		{name: "no text shows the key", file: "exit_t2_soldier-3_1", body: "\n \n", want: "t2: exit_t2_soldier-3_1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := store.Home{Root: t.TempDir()}
			in := taskdir.Dir(h.Tasks("t2")).Seat(taskdir.Lead).Inbox()
			if tc.link {
				write(t, filepath.Join(in, "target"), string(taskdir.Message("munsu", "t2/lead", false, []byte("text\n"))))
				if err := os.Symlink("target", filepath.Join(in, tc.file)); err != nil {
					t.Fatal(err)
				}
			} else {
				write(t, filepath.Join(in, tc.file), string(taskdir.Message("munsu", "t2/lead", false, []byte(tc.body))))
			}
			got := notices(h, snapshot.Snapshot{Tasks: []snapshot.Task{{ID: "t2"}}})
			if len(got) != 1 || !strings.Contains(got[0], tc.want) || strings.ContainsFunc(got[0], func(r rune) bool { return r < 0x20 || r >= 0x7f && r <= 0x9f }) {
				t.Errorf("notices %q, want one line holding %q and no control byte", got, tc.want)
			}
		})
	}
}

// TestNoticesSendOrder: the notices pane lists a lead's notices in send order, as inbox does.
func TestNoticesSendOrder(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	in := taskdir.Dir(h.Tasks("t2")).Seat(taskdir.Lead).Inbox()
	write(t, filepath.Join(in, "exit_t2_a_1"), string(taskdir.Message("munsu", "t2/lead", false, []byte("sent second\n"))))
	write(t, filepath.Join(in, "exit_t2_b_1"), string(taskdir.Message("munsu", "t2/lead", false, []byte("sent first\n"))))
	if err := os.Chtimes(filepath.Join(in, "exit_t2_b_1"), time.Time{}, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got, want := notices(h, snapshot.Snapshot{Tasks: []snapshot.Task{{ID: "t2"}}}), []string{"t2: sent first", "t2: sent second"}; !slices.Equal(got, want) {
		t.Errorf("notices %q, want %q", got, want)
	}
}

func TestTail(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "small"), "a\nb\n")
	write(t, filepath.Join(dir, "big"), strings.Repeat("x", 20)+"\nc\n")
	for _, tc := range []struct {
		name string
		n    int64
		want []string
	}{
		{"missing", 8, nil},
		{".", 1 << 20, nil},
		{"small", 8, []string{"a", "b"}},
		{"big", 8, []string{"c"}},
	} {
		if got := tail(filepath.Join(dir, tc.name), tc.n); !slices.Equal(got, tc.want) {
			t.Errorf("tail %s = %q, want %q", tc.name, got, tc.want)
		}
	}
}

var ansi = regexp.MustCompile("\x1b\\[[0-9;:]*m")

func plain(s string) string { return ansi.ReplaceAllString(s, "") }

// frame checks a render is at most h lines of at most w cells, ending in the footer when h >= 2.
func frame(t *testing.T, m *model) string {
	t.Helper()
	got := plain(m.render())
	if m.h <= 0 {
		if got != "" {
			t.Errorf("%dx%d drew %q", m.w, m.h, got)
		}
		return got
	}
	lines := strings.Split(got, "\n")
	panes := len(lines) - lipgloss.Height(m.footer())
	for i, l := range lines {
		if w := lipgloss.Width(l); w > max(m.w, 0) || i >= m.h {
			t.Errorf("%dx%d: line %d is %d wide: %q", m.w, m.h, i, w, l)
		}
		// a pane spans the full width, so each of its lines starts and ends on its border
		if r := []rune(l); i < panes && len(r) > 0 && strings.ContainsRune("╭│╰┏┃┗", r[0]) && (lipgloss.Width(l) != m.w || !strings.ContainsRune("╮│╯┓┃┛", r[len(r)-1])) {
			t.Errorf("%dx%d: line %d does not span its pane: %q", m.w, m.h, i, l)
		}
	}
	if m.h >= 2 && m.w > 0 {
		foot := strings.Split(plain(m.footer()), "\n")
		for i, f := range foot {
			if l := strings.TrimRight(lines[len(lines)-len(foot)+i], " "); l == "" && f != "" || !strings.HasPrefix(f, l) {
				t.Errorf("%dx%d: the footer is not the last line:\n%s", m.w, m.h, got)
			}
		}
	}
	return got
}

// TestAnySize resizes one dashboard through tiny and odd sizes, with both panes open and the
// last seat selected, the send text area, the stop confirm or the filter open, and an empty
// one; every frame fits.
func TestAnySize(t *testing.T) {
	sizes := [][2]int{{0, 0}, {1, 1}, {1, 0}, {0, 1}, {3, 3}, {4, 4}, {80, 3}, {80, 5}, {80, 11}, {80, 17},
		{8, 9}, {9, 10}, {150, 5}, {150, 15}, {119, 30}, {120, 8}, {80, 24}, {1, 24}}
	for _, snap := range []snapshot.Snapshot{fixture(), {Tasks: []snapshot.Task{}}} {
		for _, open := range [][]string{{"j", "j"}, {"s", "a", "enter", "b"}, {"x"}, {"/", "f"}} {
			r := newRig(t, snap)
			r.press(open...)
			r.m.screen, r.m.events = []string{"\tx\ttab", strings.Repeat("w", 300)}, []string{"\tx"}
			for _, s := range sizes {
				r.m.Update(tea.WindowSizeMsg{Width: s[0], Height: s[1]})
				frame(t, r.m)
			}
		}
	}
}

func TestGolden(t *testing.T) {
	for _, tc := range []struct {
		name string
		w, h int
		keys []string
	}{
		{"80x24", 80, 24, []string{"j"}},
		{"120x32", 120, 32, nil},
		{"empty", 80, 24, nil},
		{"30x9", 30, 9, []string{"j", "j"}},
		{"send", 80, 24, []string{"s", "h", "i", "enter", "t", "h", "e", "r", "e"}},
		{"filter", 80, 24, []string{"/", "c", "h"}},
		{"confirm", 80, 24, []string{"x"}},
		{"done", 80, 24, []string{"j", "j", "j", "j"}},
		{"notices", 80, 24, []string{"n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := fixture()
			if tc.name == "done" {
				snap = doneFixture()
			}
			if tc.name == "empty" {
				snap = snapshot.Snapshot{Tasks: []snapshot.Task{}}
			}
			r := newRig(t, snap)
			h := r.m.d.Home
			write(t, h.WatchLog(), strings.Repeat("x", 9000)+"\nrequest a.yaml refused: unknown kind\nnotice exit_fix.login_soldier-1 sent\n")
			write(t, filepath.Join(taskdir.Dir(h.Tasks("fix.login")).Seat(taskdir.Lead).Inbox(), "attention_fix.login_reviewer-1.r1"),
				string(taskdir.Message("munsu", "fix.login/lead", false, []byte("seat fix.login/reviewer-1.r1 needs you: permission prompt\nRun munsu attach fix.login/reviewer-1.r1\n"))))
			write(t, filepath.Join(taskdir.Dir(h.Tasks("fix.login")).Seat(taskdir.Lead).Inbox(), "exit_fix.login_soldier-2"), "")
			write(t, filepath.Join(taskdir.Dir(h.Tasks("fix.login")).Seat(taskdir.Lead).Ack(), "exit_fix.login_soldier-2"), "")
			write(t, filepath.Join(taskdir.Dir(h.Tasks("fix.login")).Seat(taskdir.Lead).Inbox(), "0b6e2f4a-1c2d-4e5f-8a9b-0c1d2e3f4a5b"), "")
			r.m.Update(r.m.fetch()())
			r.m.Update(tea.WindowSizeMsg{Width: tc.w, Height: tc.h})
			r.press(tc.keys...)
			got := frame(t, r.m) + "\n"
			path := filepath.Join("testdata", tc.name+".golden")
			if *update {
				write(t, path, got)
			}
			if want, _ := os.ReadFile(path); got != string(want) {
				t.Errorf("view differs from %s; rerun with -update and diff\n%s", path, got)
			}
		})
	}
}

func write(t *testing.T, path, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestWatcherNote: a snapshot that carries a note and a step shows them in the header and the
// steps; one without shows neither.
func TestWatcherNote(t *testing.T) {
	for _, tc := range []struct{ name, note, step string }{
		{"note and step", "no watcher runs, so hand-ins and mail wait", "munsu inbox t1 --wait"},
		{"none", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := snapshot.Snapshot{Watcher: "stopped", WatcherNote: tc.note, WatcherStep: tc.step, Tasks: []snapshot.Task{{ID: "t1", State: "live"}}}
			head := newRig(t, s).m.header(ui.R{W: 120})
			if has := strings.Contains(head, tc.note+": "+tc.step); has != (tc.step != "") {
				t.Fatalf("header %q", head)
			}
			if has := slices.Contains(Steps(s), tc.step); has != (tc.step != "") {
				t.Fatalf("steps %q", Steps(s))
			}
		})
	}
}
