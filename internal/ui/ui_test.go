package ui

import (
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
)

// TestGrid: under 120 columns cells stack at full width; at 120 two share a row at equal height.
func TestGrid(t *testing.T) {
	short := func(w, h int) string { return R{}.Panel("a", "one", w, h) }
	tall := func(w, h int) string { return R{}.Panel("b", "one\ntwo\nthree", w, h) }
	for _, c := range []struct {
		w, lines, width int
	}{
		{80, 3 + 5, 80},
		{120, 5, 120},
	} {
		got := R{W: c.w}.Grid(short, tall)
		if lipgloss.Height(got) != c.lines || lipgloss.Width(got) != c.width {
			t.Errorf("w=%d: %dx%d, want %dx%d:\n%s", c.w, lipgloss.Width(got), lipgloss.Height(got), c.width, c.lines, got)
		}
	}
}

func TestBar(t *testing.T) {
	for _, c := range []struct {
		percent int
		want    string
	}{{-5, "  0%"}, {40, " 40%"}, {140, "100%"}} {
		if got := Bar(c.percent, 20); !strings.HasSuffix(got, c.want) || lipgloss.Width(got) != 20 {
			t.Errorf("Bar(%d) = %q, width %d", c.percent, got, lipgloss.Width(got))
		}
	}
}
