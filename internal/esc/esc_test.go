package esc

import (
	"strings"
	"testing"
	"unicode/utf8"
)

var stripCases = map[string]string{
	"plain\ttext\n":            "plain\ttext\n",
	"\x1b[1;31mbold\x1b[0m":    "bold",
	"a\x1b]8;;http://x\x1b\\b": "ab",
	"a\x1bPq#0\x1b\\b":         "ab",
	"a\x1b7b":                  "ab",
	"a\x00\x07\x08\rb":         "ab",
	"a\u0085\u009bb":           "ab",
	"a\xffb":                   "ab",
	"unterminated\x1b]0;x":     "unterminated",
	"ünïcode":                  "ünïcode",
}

func TestLine(t *testing.T) {
	for in, want := range map[string]string{
		"/h/.munsu/schedules/a b.yaml": "/h/.munsu/schedules/a b.yaml",
		"bad\nname":                    `"bad\nname"`,
		"a\x1b[31mb":                   `"a\x1b[31mb"`,
		"a\u202eb":                     `"a\u202eb"`,
		"a\xffb":                       `"a\xffb"`,
		" a":                           `" a"`,
		`"a"`:                          `"\"a\""`,
	} {
		if got := Line(in); got != want {
			t.Errorf("Line(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestStrip(t *testing.T) {
	for in, want := range stripCases {
		if got := Strip(in); got != want {
			t.Errorf("Strip(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHidden(t *testing.T) {
	for in, want := range map[string]rune{
		"plain text\n\twith both": 0, "caf\u00e9 \u4e2d": 0, "a typed \ufffd": 0, "a\u2028b": 0x2028, "a\u2029b": 0x2029,
		"a\x1b[31m": 0x1b, "a\u009bb": 0x9b, "a\u202eb": 0x202e, "a\u200bb": 0x200b, "a\xffb": utf8.RuneError,
	} {
		if got, ok := Hidden(in); got != want || ok != (want != 0) {
			t.Errorf("Hidden(%q) = %U, %v; want %U", in, got, ok, want)
		}
	}
}

func FuzzStrip(f *testing.F) {
	for in := range stripCases {
		f.Add(in)
	}
	f.Fuzz(func(t *testing.T, in string) {
		out := Strip(in)
		if !utf8.ValidString(out) || strings.ContainsFunc(out, func(r rune) bool {
			return r < 0x20 && r != '\n' && r != '\t' || r >= 0x80 && r <= 0x9f
		}) {
			t.Fatalf("Strip(%q) = %q keeps a control byte", in, out)
		}
		if again := Strip(out); again != out {
			t.Fatalf("Strip(%q) = %q, again %q", in, out, again)
		}
	})
}
