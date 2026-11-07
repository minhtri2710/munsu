package refusal

import (
	"errors"
	"fmt"
	"testing"
)

// TestLead: a led error keeps its text, lead then err then step, and a seat reads lead then the
// why of the Refusal it holds, else lead then the whole text, a foreign "; " in it kept.
func TestLead(t *testing.T) {
	t.Parallel()
	in := &Refusal{Why: "w", Step: "s", Own: "o"}
	bare := &Refusal{Why: "w"}
	for _, tc := range []struct {
		name      string
		err       error
		step      string
		text, why string
		own       string
	}{
		{"a refusal", in, "t", "L: w; s; t", "L: w", "o"},
		{"a refusal, no step", in, "", "L: w; s", "L: w", "o"},
		{"a refusal with no step", bare, "t", "L: w; t", "L: w", ""},
		{"a join led by a refusal", errors.Join(in, errors.New("x; y")), "t", "L: w; s\nx; y; t", "L: w", "o"},
		{"a join led by a bare refusal", errors.Join(bare, errors.New("x")), "", "L: w\nx", "L: w\nx", ""},
		{"a refusal behind a prefix", fmt.Errorf("p: %w", in), "", "L: p: w; s", "L: p: w; s", ""},
		{"a foreign error", errors.New("a; b"), "t", "L: a; b; t", "L: a; b", ""},
	} {
		r := Lead("L: ", tc.err, tc.step)
		why, own := Reason(r)
		if r.Error() != tc.text || why != tc.why || own != tc.own || !errors.Is(r, tc.err) {
			t.Errorf("%s: text %q, reason %q own %q", tc.name, r.Error(), why, own)
		}
	}
}

// TestReason: a seat reads the why of the outermost Refusal whose text leads err's, else err's
// whole text.
func TestReason(t *testing.T) {
	t.Parallel()
	in := &Refusal{Why: "w", Step: "s", Own: "o"}
	for _, tc := range []struct {
		name     string
		err      error
		why, own string
	}{
		{"a refusal", in, "w", "o"},
		{"a refusal with a tail", fmt.Errorf("%w\nfix it", in), "w", "o"},
		{"a refusal behind a prefix", fmt.Errorf("p: %w", in), "p: w; s", ""},
		{"a foreign error", errors.New("a; b"), "a; b", ""},
	} {
		if why, own := Reason(tc.err); why != tc.why || own != tc.own {
			t.Errorf("%s: reason %q own %q", tc.name, why, own)
		}
	}
}
