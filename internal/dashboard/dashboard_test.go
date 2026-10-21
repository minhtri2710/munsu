package dashboard

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unsafe"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/store"
)

var update = flag.Bool("update", false, "rewrite golden files")

func fixture() Snapshot {
	return Snapshot{Unconfined: true, Tasks: []Task{
		{ID: "fix.login", Project: "munsu", Layout: "solo", Lead: "lead:%1", Unacked: 1,
			Seats: []Seat{
				{Name: "soldier-1", Role: "soldier", Harness: "claude", State: "alive", Level: "strict", Fenced: true, Dynamic: true},
				{Name: "reviewer-1.r1", Role: "reviewer", Harness: "pi", State: "alive", Level: "off", Attention: "permission prompt", Unacked: 2},
			},
			Rounds:  []Round{{N: 1, Sha: "0123456789abcdef", Outcome: "FAIL", Reasons: []Reason{{Seat: "reviewer-1.r1", Verdict: "FAIL", Text: "tests missing"}}}},
			Plugins: []Plugin{{Name: "fence", State: "enabled", Status: "fenced 1/2"}}},
		{ID: "fix.child", Project: "munsu", Layout: "solo", Parent: "fix.login/soldier-1",
			Seats:  []Seat{{Name: "soldier-1", Role: "soldier", Harness: "claude", State: "dead", Level: "strict", Fenced: true}},
			Rounds: []Round{}, Plugins: []Plugin{}},
	}}
}

type rig struct {
	m         *model
	runs      [][]string
	snap      Snapshot
	screenErr bool
}

func screenOf(sel string) []string { return []string{"$ go test ./...", "ok  " + sel} }

// newRig builds the model on snap and lands its first fetch, as Init does.
func newRig(t *testing.T, snap Snapshot) *rig {
	r := &rig{snap: snap}
	r.m = newModel(Deps{Home: store.Home{Root: t.TempDir()}, Labels: map[string]string{"lead": "general"},
		Snapshot: func(id, seat string) (Snapshot, error) {
			s := r.snap
			if seat != "" && r.screenErr {
				return s, errors.New("no screen")
			}
			if seat != "" {
				s.Screen = screenOf(id + "/" + seat)
			}
			return s, nil
		},
		Run: func(args ...string) error {
			r.runs = append(r.runs, args)
			if args[0] == "restart" || slices.Equal(args, []string{"attach", "fix.login/reviewer-1.r1"}) {
				return errors.New(args[0] + " refused")
			}
			return nil
		}})
	r.m.Update(r.m.Init()())
	return r
}

func keyMsg(s string) tea.KeyPressMsg {
	codes := map[string]rune{"enter": tea.KeyEnter, "esc": tea.KeyEscape, "backspace": tea.KeyBackspace, "down": tea.KeyDown, "up": tea.KeyUp, "pgup": tea.KeyPgUp, "pgdown": tea.KeyPgDown}
	if c, ok := codes[s]; ok {
		return tea.KeyPressMsg{Code: c}
	}
	if c, ok := strings.CutPrefix(s, "ctrl+"); ok {
		return tea.KeyPressMsg{Code: rune(c[0]), Mod: tea.ModCtrl}
	}
	return tea.KeyPressMsg{Code: []rune(s)[0], Text: s}
}

// press sends keys and lands each command's message, running tea.Exec's command and callback
// as the program would.
func (r *rig) press(keys ...string) {
	for _, k := range keys {
		_, c := r.m.Update(keyMsg(k))
		if c == nil {
			continue
		}
		msg := c()
		if reflect.TypeOf(msg).String() == "tea.execMsg" {
			v := reflect.New(reflect.TypeOf(msg)).Elem()
			v.Set(reflect.ValueOf(msg))
			field := func(n string) any {
				f := v.FieldByName(n)
				return reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem().Interface()
			}
			msg = field("fn").(tea.ExecCallback)(field("cmd").(tea.ExecCommand).Run())
		}
		if _, ok := msg.(tea.QuitMsg); !ok {
			r.m.Update(msg)
		}
	}
}

func TestUpdate(t *testing.T) {
	for _, tc := range []struct {
		name, sel, note, foot string
		keys                  []string
		runs                  [][]string
		ev, no                bool
		empty, screenErr      bool
	}{
		{name: "first frame selects the first seat with its screen", sel: "fix.login/soldier-1"},
		{name: "down walks the tree into the child", keys: []string{"j", "down"}, sel: "fix.child/soldier-1"},
		{name: "down stops at the last seat", keys: []string{"j", "j", "j", "j"}, sel: "fix.child/soldier-1"},
		{name: "up stops at the first seat", keys: []string{"j", "k", "up"}, sel: "fix.login/soldier-1"},
		{name: "e and n toggle the panes", keys: []string{"e", "n", "n"}, sel: "fix.login/soldier-1", ev: true},
		{name: "enter attaches", keys: []string{"enter"}, sel: "fix.login/soldier-1", runs: [][]string{{"attach", "fix.login/soldier-1"}}},
		{name: "a failed attach shows the refusal", keys: []string{"j", "enter"}, sel: "fix.login/reviewer-1.r1",
			runs: [][]string{{"attach", "fix.login/reviewer-1.r1"}}, note: "attach refused"},
		{name: "r reviews the seat's task", keys: []string{"j", "r"}, sel: "fix.login/reviewer-1.r1", runs: [][]string{{"review", "fix.login"}}, note: "fix.login review opened"},
		{name: "R restarts and shows the refusal", keys: []string{"R"}, sel: "fix.login/soldier-1", runs: [][]string{{"restart", "fix.login/soldier-1"}}, note: "restart refused"},
		{name: "s sends the typed text", keys: []string{"s", "h", "i", "x", "backspace", " ", "q", "j", "e", "n", "enter"}, sel: "fix.login/soldier-1",
			runs: [][]string{{"send", "fix.login/soldier-1", "hi qjen"}}, note: "sent to fix.login/soldier-1"},
		{name: "esc drops the typed text", keys: []string{"s", "h", "esc"}, sel: "fix.login/soldier-1"},
		{name: "typing shows in the footer", keys: []string{"s", "h"}, sel: "fix.login/soldier-1", foot: "send to fix.login/soldier-1: h"},
		{name: "x asks in the footer", keys: []string{"x"}, sel: "fix.login/soldier-1", foot: "stop fix.login/soldier-1? y stops it"},
		{name: "no seats: keys do nothing", keys: []string{"j", "k", "enter", "s", "r", "R", "x"}, empty: true},
		{name: "a screen read error shows as the screen", sel: "fix.login/soldier-1", screenErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := fixture()
			if tc.empty {
				snap = Snapshot{Tasks: []Task{}}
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
		{TaskLine(label, Task{ID: "a", Lead: "lead:%1"}), "general lead:%1"},
		{TaskLine(label, Task{ID: "a", Parent: "b/soldier-1"}), "general b/soldier-1"},
		{TaskLine(label, Task{ID: "a"}), "general has no pane"},
		{TaskLine(label, Task{ID: "a", Parent: "b/captain-1", FenceFloor: "strict"}), "general b/captain-1  fence floor strict"},
		{RoundLine(Round{N: 2, Sha: "abc", Outcome: "PASS"}), "round 2  abc  " + Good.Render("PASS")},
		{RoundLine(Round{N: 2, Outcome: "STALLED"}), Bad.Render("STALLED")},
		{RoundLine(Round{N: 2, Outcome: "open"}), Warn.Render("open")},
	} {
		if !strings.HasSuffix(tc.got, tc.want) {
			t.Errorf("%q does not end in %q", tc.got, tc.want)
		}
	}
}

// TestStopNeedsY: x only asks, and only on a spawned seat; y alone, or any other answer, never
// stops.
func TestStopNeedsY(t *testing.T) {
	for _, tc := range []struct {
		keys []string
		runs [][]string
		note string
	}{
		{keys: []string{"j", "j", "x", "y"}, note: "only a spawned seat can be stopped; stop the whole task with munsu stop fix.child"},
		{keys: []string{"x", "n"}},
		{keys: []string{"x", "esc"}},
		{keys: []string{"x", "x"}},
		{keys: []string{"x", "enter"}},
		{keys: []string{"y"}},
		{keys: []string{"x", "q", "y"}},
		{keys: []string{"x", "y"}, runs: [][]string{{"stop", "fix.login", "--seat", "soldier-1"}}, note: "fix.login/soldier-1 stopped"},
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
	r.m.d.Snapshot = func(string, string) (Snapshot, error) { return Snapshot{}, errors.New("home unreadable") }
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

// TestClip: a cut line ends in an ellipsis in every pane and the title, and keeps what needs the
// Human; an uncut one is left alone.
func TestClip(t *testing.T) {
	for _, c := range []struct {
		in   string
		w    int
		want string
	}{{"abcdef", 6, "abcdef"}, {"abcdef", 5, "abcd…"}, {"abcdef", 1, "…"}, {"abcdef", 0, ""}, {Bad.Render("abcdef"), 4, "abc…"}} {
		if got := plain(clip(c.in, c.w)); got != c.want {
			t.Errorf("clip(%q, %d) = %q, want %q", c.in, c.w, got, c.want)
		}
	}
	snap := fixture()
	snap.Tasks[0].Seats[0].State = "retired"
	r := newRig(t, snap)
	r.m.screen = []string{strings.Repeat("w", 200), "\tx\ttab"}
	r.m.Update(tea.WindowSizeMsg{Width: 40, Height: 14})
	got := frame(t, r.m)
	for _, want := range []string{"needs you: per…", "w… │", "◌ soldier-1  retired"} {
		if !strings.Contains(got, want) {
			t.Errorf("40x14 frame lacks %q:\n%s", want, got)
		}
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
	for i, l := range lines {
		if w := lipgloss.Width(l); w > max(m.w, 0) || i >= m.h {
			t.Errorf("%dx%d: line %d is %d wide: %q", m.w, m.h, i, w, l)
		}
		// a pane spans the full width, so each of its lines starts and ends on its border
		if r := []rune(l); len(r) > 0 && strings.ContainsRune("╭│╰┏┃┗", r[0]) && (lipgloss.Width(l) != m.w || !strings.ContainsRune("╮│╯┓┃┛", r[len(r)-1])) {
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
// last seat selected, and an empty one; every frame fits.
func TestAnySize(t *testing.T) {
	sizes := [][2]int{{0, 0}, {1, 1}, {1, 0}, {0, 1}, {3, 3}, {4, 4}, {80, 3}, {80, 5}, {80, 11}, {80, 17},
		{8, 9}, {9, 10}, {150, 5}, {150, 15}, {119, 30}, {120, 8}, {80, 24}, {1, 24}}
	for _, snap := range []Snapshot{fixture(), {Tasks: []Task{}}} {
		r := newRig(t, snap)
		r.press("e", "n", "j", "j")
		r.m.screen, r.m.events = []string{"\tx\ttab", strings.Repeat("w", 300)}, []string{"\tx"}
		for _, s := range sizes {
			r.m.Update(tea.WindowSizeMsg{Width: s[0], Height: s[1]})
			frame(t, r.m)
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
		{"150x32", 150, 32, []string{"e", "n"}},
		{"empty", 80, 24, nil},
		{"30x9", 30, 9, []string{"j", "j"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := fixture()
			if tc.name == "empty" {
				snap = Snapshot{Tasks: []Task{}}
			}
			r := newRig(t, snap)
			h := r.m.d.Home
			write(t, h.Path("watch.log"), strings.Repeat("x", 9000)+"\nrequest a.yaml refused: unknown kind\nnotice exit_fix.login_soldier-1 sent\n")
			write(t, h.Path("tasks", "fix.login", "seats", "lead", "inbox", "attention_fix.login_reviewer-1.r1"), "")
			write(t, h.Path("tasks", "fix.login", "seats", "lead", "inbox", "exit_fix.login_soldier-2"), "")
			write(t, h.Path("tasks", "fix.login", "seats", "lead", "ack", "exit_fix.login_soldier-2"), "")
			write(t, h.Path("tasks", "fix.login", "seats", "lead", "inbox", "0b6e2f4a-1c2d-4e5f-8a9b-0c1d2e3f4a5b"), "")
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
