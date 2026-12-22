package task

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestRepairQuote: untrusted text is redacted before it is cut, so a cut never shows part of a
// secret, and keeps its start and end within the bound, every line quoted.
func TestRepairQuote(t *testing.T) {
	t.Parallel()
	secret := "sk-live-" + strings.Repeat("a1", 30)
	for name, in := range map[string]string{
		"within the bound":        "first\nlast\x1b[2J",
		"a secret across a cut":   "first\n" + strings.Repeat("é", repairText/4-20) + " " + secret + " " + strings.Repeat("x\n", repairText) + "last",
		"a secret across the end": "first " + strings.Repeat("y ", repairText) + secret + " " + strings.Repeat("z", repairText/2-20) + " last",
	} {
		got := quoted(in, repairText)
		if len(got) > 2*repairText || !utf8.ValidString(got) || strings.Contains(got, "a1a1") || strings.Contains(got, "\x1b") || !strings.Contains(got, "first") || !strings.Contains(got, "last") {
			t.Errorf("%s: %d bytes %q", name, len(got), got)
		}
		for _, line := range strings.Split(strings.TrimSuffix(got, "\n"), "\n") {
			if !strings.HasPrefix(line, "> ") {
				t.Errorf("%s: unquoted line %q", name, line)
			}
		}
	}
}
