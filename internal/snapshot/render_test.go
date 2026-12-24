package snapshot

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/ui"
)

var ansi = regexp.MustCompile("\x1b\\[[0-9;:]*m")

func init() { time.Local = time.FixedZone("", 7*3600) }

func plain(s string) string { return ansi.ReplaceAllString(s, "") }

func TestLines(t *testing.T) {
	var b strings.Builder
	Render(&b, Snapshot{Tasks: []Task{
		{ID: "a", Lead: "lead:%1", Rounds: []Round{{N: 2, Sha: "abc", Outcome: "PASS", Usage: &taskdir.Usage{InputTokens: 7, OutputTokens: 3, CostUSD: 0.5}}},
			Usage: &taskdir.Usage{InputTokens: 9, OutputTokens: 4, CostIncomplete: 1, Uncollected: 1}},
		{ID: "u", Unreviewed: "0123456789abcdef"},
		{ID: "b", Parent: "x/soldier-1", Rounds: []Round{{N: 3, Outcome: "open", Reasons: []Reason{{Seat: "reviewer-1.r3", Unreadable: "verdict of b/reviewer-1.r3: EACCES"}}}}},
		{ID: "c", Queued: 2, RoundsUnreadable: "round file /r: EIO", Exchanges: []Exchange{
			{ID: "0b7c9a52-6c1e", From: "lead", Subject: "which config?", Legs: 2, Pending: []string{"helper-1"}, Deadline: time.Date(2026, 12, 1, 0, 10, 0, 0, time.UTC)}}},
	}}, "", map[string]string{"lead": "general"}, ui.R{W: 120})
	got := plain(b.String())
	for _, want := range []string{"general lead:%1", " · lead x/soldier-1", "general has no pane", "round 2  abc   ✓ PASS   7 in · 3 out tokens · $0.5000", "usage  at least 9 in · 4 out tokens · $0.0000 · incomplete: 1 with cost unknown, 1 not yet counted", "round 3     ‖ OPEN ", "handed in  0123456789ab   ! UNREVIEWED   munsu review u", "u handed in 0123456789abcdef, unreviewed: munsu review u", "2 queued for the watcher", "reviewer-1.r3  ✕ verdict of b/reviewer-1.r3: EACCES", "✕ round file /r: EIO", "0b7c9a52  lead asks \"which config?\"  1 of 2 open: helper-1 · by 2026-12-01 07:10:00 +07:00"} {
		if !strings.Contains(got, want) {
			t.Errorf("ls lacks %q:\n%s", want, got)
		}
	}
	b.Reset()
	RenderSpend(&b, "a", task.Spend{Unmetered: []string{"reviewer-1.r1"}, Unreadable: []string{"soldier-2"}})
	for _, want := range []string{"reviewer-1.r1 run in a pane", "unknown, not zero", "soldier-2 cannot be read"} {
		if !strings.Contains(plain(b.String()), want) {
			t.Errorf("ls --spend lacks %q:\n%s", want, b.String())
		}
	}
}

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
