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

func TestWrapWords(t *testing.T) {
	for _, c := range []struct {
		name, in string
		w        int
		want     string
	}{
		{"fits", "one two", 10, "one two"},
		{"breaks at a space", "one two three", 8, "one two\nthree"},
		{"a token wider than w stays whole", "see /a/very/long/path now", 8, "see\n/a/very/long/path\nnow"},
		{"leading indent is kept", "  indented code", 8, "  indented\ncode"},
		{"a leading space breaks no empty line", " lead", 4, " lead"},
		{"a trailing space breaks no empty line", "word ", 4, "word"},
		{"a tab counts as four columns", "a\tb c", 6, "a    b\nc"},
		{"blank lines stay", "a\n\nb", 4, "a\n\nb"},
		{"spaces inside a line stay", "a  b", 4, "a  b"},
		{"no row ends in a space", "aaaa  bbbb", 5, "aaaa\nbbbb"},
	} {
		if got := WrapWords(c.in, c.w); got != c.want {
			t.Errorf("%s: WrapWords(%q, %d) = %q, want %q", c.name, c.in, c.w, got, c.want)
		}
	}
}

// TestTilde: $HOME/ becomes ~/ only where it starts a path, never inside a longer path.
func TestTilde(t *testing.T) {
	t.Setenv("HOME", "/h/me")
	for _, c := range []struct{ name, in, want string }{
		{"a path under $HOME", "exec /h/me/run, or /h/me/b", "exec ~/run, or ~/b"},
		{"a path with $HOME inside it", "exec /private/h/me/run", "exec /private/h/me/run"},
	} {
		if got := Tilde(c.in); got != c.want {
			t.Errorf("%s: Tilde(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}
