package harness

import (
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
)

// EmptyComposer proves the composer of a's harness empty on a lead's screen as herdr's visible
// read gives it with SGR: its herdr_empty lines show in order as the last composer in the bottom
// BottomLines, and no busy or attention marker shows anywhere on the screen. Lines that end in a
// border line may have lines below them but no other border line; any others must end the screen.
// herdr writes each styled run with its whole style after \e[0m and a run in the default style
// with none, so each of its lines reads as opening with \e[0m. Anything else, a draft, a
// suggestion, a dialog or a turn running, is not proof.
func (a *Adapter) EmptyComposer(screen []string) bool {
	c := a.Composer
	want := c.HerdrEmpty
	if len(want) == 0 {
		return false
	}
	holds := slices.Clone(c.Busy)
	for _, ms := range a.Markers {
		holds = append(holds, ms...)
	}
	plain, raw, last := make([]string, len(screen)), make([]string, len(screen)), -1
	for i, l := range screen {
		plain[i], raw[i] = strings.TrimRightFunc(sgr().ReplaceAllString(l, ""), unicode.IsSpace), "\x1b[0m"+trimRaw(l)
		if plain[i] != "" {
			last = i
		}
	}
	if ShowsAny(plain, holds) {
		return false
	}
	n := len(want)
	closed := c.Border != "" && want[n-1] == c.Border
	for i := last + 1 - n; i >= 0 && i > last-BottomLines; i-- {
		if matches(c, want, plain[i:i+n], raw[i:i+n]) {
			below := plain[i+n : last+1]
			return len(below) == 0 || closed && !slices.ContainsFunc(below, func(l string) bool { return border(c, l) })
		}
	}
	return false
}

func matches(c Composer, want, plain, raw []string) bool {
	for j, w := range want {
		switch {
		case c.Border != "" && w == c.Border:
			if !border(c, plain[j]) {
				return false
			}
		case strings.Contains(w, "\x1b"):
			if raw[j] != w {
				return false
			}
		case plain[j] != w:
			return false
		}
	}
	return true
}

func border(c Composer, l string) bool {
	return c.Border != "" && l != "" && strings.ReplaceAll(l, c.Border, "") == ""
}

func trimRaw(l string) string {
	for {
		t := strings.TrimRightFunc(l, unicode.IsSpace)
		if loc := sgrEnd().FindStringIndex(t); loc != nil {
			t = t[:loc[0]]
		}
		if t == l {
			return l
		}
		l = t
	}
}

var sgrEnd = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]$") })

// sgr is an escape sequence a screen read with SGR keeps: CSI, OSC, or a lone two-byte one.
var sgr = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`\x1b(\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-_])`)
})
