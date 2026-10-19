package dashboard

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"unsafe"

	tea "charm.land/bubbletea/v2"
	"github.com/minhtri2710/munsu/internal/store"
)

var update = flag.Bool("update", false, "rewrite golden files")

func fixture() Snapshot {
	return Snapshot{Unconfined: true, Tasks: []Task{
		{ID: "fix.login", Project: "munsu", Layout: "solo", Lead: "lead:%1", Unacked: 1,
			Seats: []Seat{
				{Name: "soldier-1", Role: "soldier", Harness: "claude", State: "alive", Level: "strict", Fenced: true},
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
	m    *model
	runs [][]string
}

func newRig(t *testing.T) *rig {
	r := &rig{}
	h := store.Home{Root: t.TempDir()}
	r.m = &model{w: 80, h: 24, d: Deps{Home: h, Labels: map[string]string{"lead": "general"},
		Snapshot: func(id, seat string) (Snapshot, error) {
			s := fixture()
			if seat != "" {
				s.Screen = []string{"$ go test ./...", "ok  " + id + "/" + seat}
			}
			return s, nil
		},
		Run: func(args ...string) error {
			r.runs = append(r.runs, args)
			if args[0] == "restart" {
				return errors.New("restart refused")
			}
			return nil
		}}}
	r.m.Update(r.m.fetch()())
	return r
}

func key(s string) tea.KeyPressMsg {
	codes := map[string]rune{"enter": tea.KeyEnter, "esc": tea.KeyEscape, "backspace": tea.KeyBackspace, "down": tea.KeyDown, "up": tea.KeyUp}
	if c, ok := codes[s]; ok {
		return tea.KeyPressMsg{Code: c}
	}
	return tea.KeyPressMsg{Code: []rune(s)[0], Text: s}
}

// press sends keys and runs each command synchronously, attach's through tea.Exec.
func (r *rig) press(t *testing.T, keys ...string) {
	for _, k := range keys {
		_, cmd := r.m.Update(key(k))
		if cmd == nil {
			continue
		}
		msg := cmd()
		if reflect.TypeOf(msg).String() == "tea.execMsg" {
			v := reflect.New(reflect.TypeOf(msg)).Elem()
			v.Set(reflect.ValueOf(msg))
			f := v.FieldByName("cmd")
			f = reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem()
			msg = ran{note: "attach: " + errString(f.Interface().(tea.ExecCommand).Run())}
		}
		if _, ok := msg.(tea.QuitMsg); !ok {
			r.m.Update(msg)
		}
	}
}

func errString(err error) string {
	if err != nil {
		return err.Error()
	}
	return "ok"
}

func TestUpdate(t *testing.T) {
	for _, tc := range []struct {
		name, sel, note, foot string
		keys                  []string
		runs                  [][]string
		ev, no                bool
	}{
		{name: "first seat selected", sel: "fix.login/soldier-1"},
		{name: "down walks the tree into the child", keys: []string{"j", "down"}, sel: "fix.child/soldier-1"},
		{name: "down stops at the last seat", keys: []string{"j", "j", "j", "j"}, sel: "fix.child/soldier-1"},
		{name: "up stops at the first seat", keys: []string{"k", "up"}, sel: "fix.login/soldier-1"},
		{name: "e and n toggle the panes", keys: []string{"e", "n", "n"}, sel: "fix.login/soldier-1", ev: true},
		{name: "enter attaches", keys: []string{"enter"}, sel: "fix.login/soldier-1", runs: [][]string{{"attach", "fix.login/soldier-1"}}, note: "attach: ok"},
		{name: "r reviews the seat's task", keys: []string{"j", "r"}, sel: "fix.login/reviewer-1.r1", runs: [][]string{{"review", "fix.login"}}, note: "fix.login review opened"},
		{name: "R restarts and shows the refusal", keys: []string{"R"}, sel: "fix.login/soldier-1", runs: [][]string{{"restart", "fix.login/soldier-1"}}, note: "restart refused"},
		{name: "s sends the typed text", keys: []string{"s", "h", "i", "x", "backspace", " ", "q", "enter"}, sel: "fix.login/soldier-1",
			runs: [][]string{{"send", "fix.login/soldier-1", "hi q"}}, note: "sent to fix.login/soldier-1"},
		{name: "esc drops the typed text", keys: []string{"s", "h", "esc"}, sel: "fix.login/soldier-1"},
		{name: "typing shows in the footer", keys: []string{"s", "h"}, sel: "fix.login/soldier-1", foot: "send to fix.login/soldier-1: h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.press(t, tc.keys...)
			if r.m.sel != tc.sel || r.m.note != tc.note || r.m.showEv != tc.ev || r.m.showNo != tc.no || !reflect.DeepEqual(r.runs, tc.runs) {
				t.Errorf("sel %q note %q ev %v no %v runs %q", r.m.sel, r.m.note, r.m.showEv, r.m.showNo, r.runs)
			}
			if !strings.HasPrefix(plain(r.m.footer()), tc.foot) {
				t.Errorf("footer %q", plain(r.m.footer()))
			}
		})
	}
}

// TestStopNeedsY: x only asks; y alone, or any other answer, never stops.
func TestStopNeedsY(t *testing.T) {
	for _, tc := range []struct {
		keys []string
		runs [][]string
	}{
		{keys: []string{"x", "n"}},
		{keys: []string{"x", "esc"}},
		{keys: []string{"x", "x"}},
		{keys: []string{"x", "enter"}},
		{keys: []string{"y"}},
		{keys: []string{"x", "q", "y"}},
		{keys: []string{"x", "y"}, runs: [][]string{{"stop", "fix.login", "--seat", "soldier-1"}}},
	} {
		r := newRig(t)
		r.press(t, tc.keys...)
		if !reflect.DeepEqual(r.runs, tc.runs) {
			t.Errorf("%q ran %q", tc.keys, r.runs)
		}
	}
}

func TestQuitAndSnapshotError(t *testing.T) {
	r := newRig(t)
	if _, cmd := r.m.Update(key("q")); cmd == nil || reflect.TypeOf(cmd()).String() != "tea.QuitMsg" {
		t.Error("q does not quit")
	}
	r.m.d.Snapshot = func(string, string) (Snapshot, error) { return Snapshot{}, errors.New("home unreadable") }
	if _, cmd := r.m.Update(r.m.fetch()()); r.m.err == nil || cmd == nil {
		t.Error("a snapshot error does not end the dashboard")
	}
}

var ansi = regexp.MustCompile("\x1b\\[[0-9;:]*m")

func plain(s string) string { return ansi.ReplaceAllString(s, "") }

func TestGolden(t *testing.T) {
	for _, tc := range []struct {
		name string
		w, h int
		keys []string
	}{
		{"80x24", 80, 24, []string{"j"}},
		{"150x32", 150, 32, []string{"e", "n"}},
		{"empty", 80, 24, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			if tc.name == "empty" {
				r.m.d.Snapshot = func(string, string) (Snapshot, error) { return Snapshot{Tasks: []Task{}}, nil }
			}
			h := r.m.d.Home
			write(t, h.Path("watch.log"), strings.Repeat("x", 9000)+"\nrequest a.yaml refused: unknown kind\nnotice exit_fix.login_soldier-1 sent\n")
			write(t, h.Path("tasks", "fix.login", "seats", "lead", "inbox", "attention_fix.login_reviewer-1.r1"), "")
			write(t, h.Path("tasks", "fix.login", "seats", "lead", "inbox", "exit_fix.login_soldier-2"), "")
			write(t, h.Path("tasks", "fix.login", "seats", "lead", "ack", "exit_fix.login_soldier-2"), "")
			write(t, h.Path("tasks", "fix.login", "seats", "lead", "inbox", "0b6e2f4a-1c2d-4e5f-8a9b-0c1d2e3f4a5b"), "")
			r.m.Update(tea.WindowSizeMsg{Width: tc.w, Height: tc.h})
			r.m.Update(r.m.fetch()())
			r.press(t, tc.keys...)
			r.m.Update(r.m.fetch()())
			got := plain(r.m.render()) + "\n"
			path := filepath.Join("testdata", tc.name+".golden")
			if *update {
				write(t, path, got)
			}
			want, _ := os.ReadFile(path)
			if got != string(want) {
				t.Errorf("view differs from %s; rerun with -update and diff\n%s", path, got)
			}
			for i, l := range strings.Split(strings.TrimSuffix(got, "\n"), "\n") {
				if w := len([]rune(l)); w != tc.w || i >= tc.h {
					t.Fatalf("line %d is %d wide, frame is %dx%d", i, w, tc.w, tc.h)
				}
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
