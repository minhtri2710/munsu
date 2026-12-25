package esc

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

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

// Hidden is the first character of s a reader of it cannot see, and whether there is one: a
// control character other than newline and tab, a format character (text direction, zero-width
// marks and joiners), a Unicode line or paragraph separator, or a byte that is not UTF-8.
func Hidden(s string) (rune, bool) {
	for i, r := range s {
		_, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 || r != '\n' && r != '\t' && unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return r, true
		}
	}
	return 0, false
}

func OneLine(s string) string { return strings.Join(strings.Fields(Strip(s)), " ") }

// Line is s on one line, still told apart from any other string: s itself when it is valid
// UTF-8 whose every rune prints, with no space at either end and no leading quote, else s
// Go-quoted, which escapes every control and format character.
func Line(s string) string {
	if utf8.ValidString(s) && !strings.HasPrefix(s, `"`) && strings.TrimSpace(s) == s &&
		strings.IndexFunc(s, func(r rune) bool { return !strconv.IsPrint(r) }) < 0 {
		return s
	}
	return strconv.Quote(s)
}

// Ends keeps the first head and last tail runes of s, joined by " ... " when it cuts.
func Ends(s string, head, tail int) string {
	r := []rune(s)
	if len(r) <= head+tail {
		return s
	}
	return string(r[:head]) + " ... " + string(r[len(r)-tail:])
}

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
