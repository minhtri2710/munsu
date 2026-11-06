// Package esc strips terminal control bytes from text.
package esc

import (
	"strings"
	"unicode/utf8"
)

// Strip drops C0 controls but newline and tab, C1 controls, invalid UTF-8 bytes and every ESC
// sequence, SGR included.
func Strip(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == 0x1b:
			n = escLen(s[i:])
		case r == utf8.RuneError && n == 1, r < 0x20 && r != '\n' && r != '\t', r >= 0x80 && r <= 0x9f:
		default:
			b.WriteString(s[i : i+n])
		}
		i += n
	}
	return b.String()
}

// OneLine is s stripped, with each run of spaces, tabs and newlines one space.
func OneLine(s string) string { return strings.Join(strings.Fields(Strip(s)), " ") }

func escLen(s string) int {
	if len(s) < 2 {
		return len(s)
	}
	switch s[1] {
	case '[':
		for i := 2; i < len(s); i++ {
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i + 1
			}
		}
	case ']', 'P', '_', '^', 'X':
		for i := 2; i < len(s); i++ {
			if s[i] == 7 {
				return i + 1
			}
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
		}
	default:
		return 2
	}
	return len(s)
}
