// Package ui is the one theme and renderer of every styled munsu surface.
package ui

import (
	"image/color"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/progress"
	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/list"
	"charm.land/lipgloss/v2/table"
	"charm.land/lipgloss/v2/tree"
)

// Theme is the palette, light or dark.
type Theme struct {
	Fg, Dim, Border, Surface, Zebra       color.Color
	Accent, Accent2, OK, Fail, Warn, Held color.Color
	OnBadge                               color.Color
}

func NewTheme(dark bool) Theme {
	ld, c := lipgloss.LightDark(dark), lipgloss.Color
	return Theme{
		Fg:      ld(c("#343b58"), c("#c0caf5")),
		Dim:     ld(c("#7c82a3"), c("#6b7299")),
		Border:  ld(c("#aab0cc"), c("#4a5175")),
		Surface: ld(c("#e3e5ef"), c("#24283b")),
		Zebra:   ld(c("#ececf3"), c("#1d2030")),
		Accent:  ld(c("#2e64d6"), c("#7aa2f7")),
		Accent2: ld(c("#7847bd"), c("#bb9af7")),
		OK:      ld(c("#2f7d3a"), c("#9ece6a")),
		Fail:    ld(c("#c43b4c"), c("#f7768e")),
		Warn:    ld(c("#9a6200"), c("#e0af68")),
		Held:    ld(c("#007197"), c("#7dcfff")),
		OnBadge: ld(c("#ffffff"), c("#16161e")),
	}
}

var (
	mu      sync.Mutex
	theme   = NewTheme(true)
	in, out *os.File
	asked   bool
)

// Terminal names the terminal to ask for its background the first time a styled surface
// renders, so a command that styles nothing never queries it.
func Terminal(i, o *os.File) {
	mu.Lock()
	defer mu.Unlock()
	in, out, asked = i, o, false
}

// SetDark sets the palette from a background a caller already knows, as the dashboard learns it.
func SetDark(dark bool) {
	mu.Lock()
	defer mu.Unlock()
	theme, asked = NewTheme(dark), true
}

// T is the current palette: dark unless the terminal answers with a light background. Under
// NO_COLOR it never asks, since no color renders.
func T() Theme {
	mu.Lock()
	defer mu.Unlock()
	if !asked && in != nil && os.Getenv("NO_COLOR") == "" {
		theme, asked = NewTheme(lipgloss.HasDarkBackground(in, out)), true
	}
	return theme
}

// Kind is a state; each has a color and a glyph, so the word and glyph carry it without color.
type Kind int

const (
	OK Kind = iota
	Failed
	Warning
	Held
	Info
	Unset
)

func (k Kind) Glyph() string { return [...]string{"✓", "✕", "!", "‖", "→", "·"}[k] }

func (k Kind) Color() color.Color {
	t := T()
	return [...]color.Color{t.OK, t.Fail, t.Warn, t.Held, t.Accent, t.Dim}[k]
}

func Bold(s string) string { return lipgloss.NewStyle().Bold(true).Render(s) }
func Dim(s string) string  { return lipgloss.NewStyle().Foreground(T().Dim).Render(s) }
func Good(s string) string { return lipgloss.NewStyle().Foreground(T().OK).Render(s) }
func Warn(s string) string { return lipgloss.NewStyle().Foreground(T().Warn).Render(s) }
func Bad(s string) string  { return lipgloss.NewStyle().Foreground(T().Fail).Render(s) }

// Paint is s in state k's color.
func Paint(k Kind, s string) string { return lipgloss.NewStyle().Foreground(k.Color()).Render(s) }

// Badge is a filled pill " <glyph> WORD ".
func Badge(k Kind, word string) string {
	return lipgloss.NewStyle().Bold(true).Foreground(T().OnBadge).Background(k.Color()).Render(" " + k.Glyph() + " " + word + " ")
}

// Mark is a glyph and word in the state's color, for dense rows.
func Mark(k Kind, word string) string {
	return lipgloss.NewStyle().Foreground(k.Color()).Render(strings.TrimSpace(k.Glyph() + " " + word))
}

// Tilde writes the paths under $HOME in s as ~. $HOME/ counts only where it starts a path, so
// a resolved path such as /private$HOME/x keeps it.
func Tilde(s string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return regexp.MustCompile(`(^|[^\w./~-])`+regexp.QuoteMeta(home)+`/`).ReplaceAllString(s, "${1}~/")
	}
	return s
}

// WrapWords wraps the lines of s to w columns at spaces only; a tab counts as the four columns
// it renders in. A line keeps its indent, and a token wider than w stays whole on a line of its
// own, so a path in s can be copied.
func WrapWords(s string, w int) string {
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(s, "\t", "    "), "\n") {
		body := strings.TrimLeft(l, " ")
		cur := l[:len(l)-len(body)]
		for i, tok := range strings.Split(body, " ") {
			switch {
			case i == 0:
				cur += tok
			case lipgloss.Width(cur)+1+lipgloss.Width(tok) <= w:
				cur += " " + tok
			case tok != "":
				out, cur = append(out, strings.TrimRight(cur, " ")), tok
			}
		}
		out = append(out, strings.TrimRight(cur, " "))
	}
	return strings.Join(out, "\n")
}

// Src is a dim [source] tag, such as [set], [default] or [built-in].
func Src(s string) string { return Dim("[" + s + "]") }

// R renders at a terminal width.
type R struct{ W int }

// Header is the title bar: the munsu and title pills, a dim subtitle, and right-aligned pills,
// which wrap to a second bar line when the width is short.
func (r R) Header(title, sub string, right ...string) string {
	t := T()
	bar := lipgloss.NewStyle().Background(t.Surface)
	pill := lipgloss.NewStyle().Bold(true).Foreground(t.OnBadge)
	left := pill.Background(t.Accent).Render(" munsu ") + pill.Background(t.Accent2).Render(" "+title+" ")
	if sub != "" {
		left += bar.Foreground(t.Dim).Render("  " + sub)
	}
	rs := strings.Join(right, bar.Render(" "))
	fill := func(s string) string { return s + bar.Render(strings.Repeat(" ", max(0, r.W-lipgloss.Width(s)))) }
	if rs == "" {
		return fill(left)
	}
	if gap := r.W - lipgloss.Width(left) - lipgloss.Width(rs) - 1; gap >= 1 {
		return left + bar.Render(strings.Repeat(" ", gap)) + rs + bar.Render(" ")
	}
	return fill(left) + "\n" + fill(rs)
}

// Panel is a rounded box of width w and at least height h, its title in the top border, colored
// by k when given.
func (r R) Panel(title, body string, w, h int, k ...Kind) string {
	t := T()
	bc, tc := t.Border, t.Accent
	if len(k) > 0 {
		bc, tc = k[0].Color(), k[0].Color()
	}
	box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderTop(false).BorderForeground(bc).Padding(0, 1).Width(w)
	if h > 1 {
		box = box.Height(h - 1)
	}
	bs := lipgloss.NewStyle().Foreground(bc)
	top := bs.Render("╭─ ") + lipgloss.NewStyle().Bold(true).Foreground(tc).Render(title) +
		bs.Render(" "+strings.Repeat("─", max(0, w-5-lipgloss.Width(title)))+"╮")
	return top + "\n" + box.Render(body)
}

// Cell renders at width w and at least height h.
type Cell func(w, h int) string

// Grid places cells two to a row, of equal height, at 120 columns or more, and one to a row below.
func (r R) Grid(cells ...Cell) string {
	var rows []string
	if r.W < 120 {
		for _, c := range cells {
			rows = append(rows, c(r.W, 0))
		}
		return strings.Join(rows, "\n")
	}
	lw := (r.W - 1) / 2
	rw := r.W - 1 - lw
	for i := 0; i < len(cells); i += 2 {
		if i+1 == len(cells) {
			rows = append(rows, cells[i](r.W, 0))
			break
		}
		h := max(lipgloss.Height(cells[i](lw, 0)), lipgloss.Height(cells[i+1](rw, 0)))
		rows = append(rows, lipgloss.JoinHorizontal(lipgloss.Top, cells[i](lw, h), " ", cells[i+1](rw, h)))
	}
	return strings.Join(rows, "\n")
}

// KV is aligned key and value rows at most w wide, keys dim; a value may already be styled, and
// one too long wraps under its own column.
func KV(w int, rows [][2]string) string {
	kw := 0
	for _, kv := range rows {
		kw = max(kw, lipgloss.Width(kv[0]))
	}
	t := table.New().Border(lipgloss.HiddenBorder()).BorderTop(false).BorderBottom(false).
		BorderLeft(false).BorderRight(false).BorderColumn(false).BorderHeader(false).
		StyleFunc(func(_, col int) lipgloss.Style {
			if col == 0 {
				return lipgloss.NewStyle().Foreground(T().Dim).PaddingRight(2)
			}
			return lipgloss.NewStyle()
		})
	for _, kv := range rows {
		t.Row(kv[0], lipgloss.Wrap(kv[1], max(10, w-kw-2), ""))
	}
	return t.String()
}

// Table is a rounded table with a header row and zebra rows, as wide as its content and at most
// r.W, wrapping cells past that.
func (r R) Table(headers []string, rows [][]string) string {
	th := T()
	t := table.New().Border(lipgloss.RoundedBorder()).BorderStyle(lipgloss.NewStyle().Foreground(th.Border)).
		BorderColumn(false).Wrap(true).Headers(headers...).Rows(rows...).
		StyleFunc(func(row, _ int) lipgloss.Style {
			s := lipgloss.NewStyle().Padding(0, 1)
			switch {
			case row == table.HeaderRow:
				return s.Bold(true).Foreground(th.Accent)
			case row%2 == 1:
				return s.Background(th.Zebra)
			}
			return s
		})
	if lipgloss.Width(t.String()) > r.W {
		t.Width(r.W)
	}
	return t.String()
}

// Tree is a rounded tree with border-colored branches.
func Tree(root string, kids ...any) *tree.Tree {
	b := lipgloss.NewStyle().Foreground(T().Border)
	return tree.Root(root).Child(kids...).Enumerator(tree.RoundedEnumerator).
		EnumeratorStyle(b.PaddingRight(1)).IndenterStyle(b.PaddingRight(1))
}

// List is items each led by k's glyph, wrapped to width w.
func List(k Kind, w int, items ...string) string {
	anys := make([]any, len(items))
	for i, it := range items {
		anys[i] = lipgloss.NewStyle().Width(max(10, w)).Render(WrapWords(it, max(10, w)))
	}
	return list.New(anys...).Enumerator(func(list.Items, int) string { return k.Glyph() }).
		EnumeratorStyle(lipgloss.NewStyle().Foreground(k.Color()).Bold(true).PaddingRight(1)).String()
}

// Footer is the one place for warnings and next steps, each shown once.
func (r R) Footer(notes, steps []string) string {
	var cells []Cell
	if len(notes) > 0 {
		cells = append(cells, func(w, h int) string { return r.Panel("Notes", List(Warning, w-6, notes...), w, h, Warning) })
	}
	if len(steps) > 0 {
		cells = append(cells, func(w, h int) string { return r.Panel("Next steps", List(Info, w-6, steps...), w, h, Info) })
	}
	return r.Grid(cells...)
}

// Bar is a static progress bar of width w with its percent, blended from accent to accent2.
func Bar(percent, w int) string {
	t := T()
	p := progress.New(progress.WithColors(t.Accent, t.Accent2), progress.WithWidth(w), progress.WithFillCharacters('█', progress.DefaultEmptyCharBlock))
	p.EmptyColor = t.Border
	return p.ViewAs(float64(min(100, max(0, percent))) / 100)
}

// Dur prints d without its zero minutes and seconds: 20m, 1h, 90s.
func Dur(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = s[:len(s)-2]
	}
	if strings.HasSuffix(s, "h0m") {
		s = s[:len(s)-2]
	}
	return s
}
