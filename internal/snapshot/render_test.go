package snapshot

import (
	"regexp"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/ui"
)

var ansi = regexp.MustCompile("\x1b\\[[0-9;:]*m")

func plain(s string) string { return ansi.ReplaceAllString(s, "") }

func TestLines(t *testing.T) {
	labels := map[string]string{"lead": "general"}
	for _, tc := range []struct{ got, want string }{
		{taskLine(labels, Task{ID: "a", Lead: "lead:%1"}), "general lead:%1"},
		{taskLine(labels, Task{ID: "a", Parent: "b/soldier-1"}), " · lead b/soldier-1"},
		{taskLine(labels, Task{ID: "a"}), "general has no pane"},
		{roundLine(Round{N: 2, Sha: "abc", Outcome: "PASS"}), "round 2  abc   ✓ PASS "},
		{roundLine(Round{N: 2, Outcome: "PASS"}), ui.Badge(ui.OK, "PASS")},
		{roundLine(Round{N: 2, Outcome: "STALLED"}), ui.Badge(ui.Failed, "STALLED")},
		{roundLine(Round{N: 2, Outcome: "open"}), ui.Badge(ui.Held, "OPEN")},
	} {
		if !strings.HasSuffix(tc.got, tc.want) && !strings.HasSuffix(plain(tc.got), tc.want) {
			t.Errorf("%q does not end in %q", tc.got, tc.want)
		}
	}
}

// TestPanelsWrap: ls <id> of a stopped task wraps each node to the columns its tree leaves, so
// every line fits and a wrapped line keeps the tree's guides, with the stopped record at depth 2
// and at depth 3.
func TestPanelsWrap(t *testing.T) {
	const path = "/var/x/.munsu/tasks/.done/old.task.1761290000"
	stopped := func(id, parent string) Task {
		return Task{ID: id, Project: "munsu", Layout: "solo", Parent: parent, Seats: []Seat{}, Rounds: []Round{}, Plugins: []Plugin{},
			Stopped: &Stopped{At: "2026-10-24T10:00:00Z", Why: "council", Path: path}}
	}
	for _, tc := range []struct {
		name  string
		w     int
		tasks []Task
	}{
		{"depth 2 at 40", 40, []Task{stopped("old.task", "")}},
		{"depth 2 and 3 at 40", 40, []Task{stopped("old.task", ""), stopped("old.kid", "old.task/soldier-1")}},
		{"depth 2 and 3 at 31", 31, []Task{stopped("old.task", ""), stopped("old.kid", "old.task/soldier-1")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var text strings.Builder
			lines := strings.Split(plain(panels(nil, Snapshot{Tasks: tc.tasks}, ui.R{W: tc.w})), "\n")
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

// TestClip: a cut line ends in an ellipsis; an uncut one is left alone.
func TestClip(t *testing.T) {
	for _, c := range []struct {
		in   string
		w    int
		want string
	}{{"abcdef", 6, "abcdef"}, {"abcdef", 5, "abcd…"}, {"abcdef", 1, "…"}, {"abcdef", 0, ""}, {ui.Bad("abcdef"), 4, "abc…"}} {
		if got := plain(Clip(c.in, c.w)); got != c.want {
			t.Errorf("Clip(%q, %d) = %q, want %q", c.in, c.w, got, c.want)
		}
	}
}
