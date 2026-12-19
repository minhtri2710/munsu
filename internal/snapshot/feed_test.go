package snapshot

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/harness"
)

// TestFeedScan: a Feed reads a line cut between two reads once, whole; skips the oldest bytes
// of a lag past feedRead and says so; starts over on output that shrank; and Take says how
// many lines it no longer keeps.
func TestFeedScan(t *testing.T) {
	p := filepath.Join(t.TempDir(), "headless.out")
	tool := `{"type":"tool_execution_start","toolName":"bash","args":{"command":"ls"}}` + "\n"
	f := &Feed{}
	f.Follow("t/s")
	scan := func(body string, appendIt bool) []string {
		t.Helper()
		flag := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
		if appendIt {
			flag = os.O_CREATE | os.O_WRONLY | os.O_APPEND
		}
		w, err := os.OpenFile(p, flag, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		w.WriteString(body)
		w.Close()
		r, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if err := f.scan(r, harness.FormatPi); err != nil {
			t.Fatal(err)
		}
		return f.Take()
	}
	for _, step := range []struct {
		name, body string
		appendIt   bool
		want       []string
	}{
		{"the first half of a line", tool[:20], false, nil},
		{"its second half", tool[20:], true, []string{"tool bash"}},
		{"a lag past feedRead, its cut line skipped", strings.Repeat("x", feedRead) + "\n" + tool, true, []string{"bytes of output skipped", "tool bash"}},
		{"output that shrank", tool, false, []string{"its output started over", "tool bash"}},
		{"more lines than it keeps", strings.Repeat(tool, feedKeep+3), true, []string{"3 lines this view did not keep", "tool bash"}},
	} {
		got := scan(step.body, step.appendIt)
		for _, w := range step.want {
			if !slices.ContainsFunc(got, func(l string) bool { return strings.Contains(l, w) }) {
				t.Fatalf("%s: read %q, want %q in it", step.name, got[:min(len(got), 4)], w)
			}
		}
		if step.want == nil && len(got) != 0 {
			t.Fatalf("%s: read %q", step.name, got)
		}
	}
}
