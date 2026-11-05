package task

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestNextLines(t *testing.T) {
	var many []string
	for i := range 11 {
		many = append(many, fmt.Sprintf("- step %d", i+1))
	}
	for _, tc := range []struct {
		name, body string
		want       []string
	}{
		{"markers go, any number", "## Next\n- a\n* b\n10. c\n1.5 kept\n\n  d  \n", []string{"a", "b", "c", "1.5 kept", "d"}},
		{"a later level 2 heading ends it", "## Next\n- a\n### more\n#599 fixed\n## Remember\n- c\n", []string{"a", "### more", "#599 fixed"}},
		{"no section, no lines", "## Nextish\n- a\n", nil},
		{"control bytes are stripped", "## Next\n- \x1b[31mred\x1b[0m\r\n", []string{"red"}},
		{"nine at most", "## Next\n" + strings.Join(many, "\n"), []string{"step 1", "step 2", "step 3", "step 4", "step 5", "step 6", "step 7", "step 8", "step 9"}},
	} {
		if got := NextLines(tc.body); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestWithout: a seat's text leaves a Remember section out up to the next level 1 or 2 heading.
func TestWithout(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"a ### heading stays inside", "a\n## Remember\n- c\n### more\n- d\n", "a"},
		{"## Next ends it", "a\n## Remember\n- c\n## Next\n- d\n", "a\n## Next\n- d\n"},
	} {
		if got := Without(tc.body, "Remember"); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestStatus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, seat string
		gone       bool
		err        string
	}{
		{"seat gone", "soldier-1", true, "seat t1/soldier-1 no longer exists, so there is no status to set; check the task with munsu ls"},
		{"seat name with an escape", "soldier-1\x1b[2J", false, "seat t1/soldier-1 no longer exists"},
		{"live seat", "soldier-1", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tk := f.mustStart("t1")
			if tc.gone {
				os.RemoveAll(string(tk.SeatDir("soldier-1")))
			}
			e := f.e
			e.Task, e.Seat = "t1", tc.seat
			want(t, Status(e, "working", nil), tc.err)
		})
	}
}
