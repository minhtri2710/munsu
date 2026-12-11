package esc

import "testing"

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
	for in, want := range map[string]string{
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
	} {
		if got := Strip(in); got != want {
			t.Errorf("Strip(%q) = %q, want %q", in, got, want)
		}
	}
}
