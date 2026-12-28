package formula

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
)

func TestLayout(t *testing.T) {
	task := func(id string, needs ...string) Step { return Step{ID: id, Needs: needs} }
	for _, tc := range []struct {
		name  string
		steps []Step
		boxes []Box
		edges []Edge
	}{
		{"none", nil, []Box{}, nil},
		{"gate and branches", []Step{
			task("build"),
			{ID: "review", Kind: KindReview, Of: "build"},
			{ID: "ship", Needs: []string{"review"}, When: &When{"review", OutcomePass}},
			{ID: "fix", Needs: []string{"review"}, When: &When{"review", OutcomeFail}},
			{ID: "end", Needs: []string{"ship", "fix", "build"}, Join: JoinAny},
		}, []Box{{0, 0}, {1, 0}, {2, 0}, {2, 1}, {3, 0}}, []Edge{
			{From: 0, To: 1, Of: true},
			{From: 1, To: 2, Outcome: OutcomePass},
			{From: 1, To: 3, Outcome: OutcomeFail},
			{From: 2, To: 4}, {From: 3, To: 4}, {From: 0, To: 4},
		}},
		{"defined before what it needs", []Step{task("b", "a"), task("c"), task("a")}, []Box{{1, 0}, {0, 0}, {0, 1}}, []Edge{{From: 2, To: 0}}},
		{"of that is also needed", []Step{task("a"), {ID: "g", Of: "a", Needs: []string{"a", "a"}}}, []Box{{0, 0}, {1, 0}}, []Edge{{From: 0, To: 1, Of: true}}},
		{"cycle, self and unknown", []Step{task("a", "b", "a", "gone"), task("b", "a"), {ID: "a", Of: "gone", When: &When{"gone", OutcomePass}}},
			[]Box{{1, 0}, {0, 0}, {0, 1}}, []Edge{{From: 1, To: 0}, {From: 0, To: 0, Back: true}, {From: 0, To: 1, Back: true}}},
	} {
		g := Layout(tc.steps)
		if !slices.Equal(g.Boxes, tc.boxes) || !slices.Equal(g.Edges, tc.edges) || !reflect.DeepEqual(g, Layout(tc.steps)) {
			t.Errorf("%s: %+v", tc.name, g)
		}
	}
	// The most a draft can hold, every step needing every other: one long chain of layers once
	// the edges that close cycles are set aside.
	steps := make([]Step, maxSteps)
	ids := make([]string, maxSteps)
	for i := range steps {
		ids[i] = fmt.Sprintf("s%d", i)
	}
	for i := range steps {
		steps[i] = task(ids[i], ids...)
	}
	if g := Layout(steps); g.Depth != maxSteps || g.Width != 1 || len(g.Edges) != maxSteps*maxSteps {
		t.Errorf("%d steps: depth %d width %d edges %d", maxSteps, g.Depth, g.Width, len(g.Edges))
	}
}

// TestWaves: a wave holds the steps that wait only on earlier ones, a hand-in's gates among them, and
// says when a result decides which of its steps run.
func TestWaves(t *testing.T) {
	task := func(id string, needs ...string) Step { return Step{ID: id, Needs: needs} }
	gate := func(id, of string, needs ...string) Step { return Step{ID: id, Kind: KindReview, Of: of, Needs: needs} }
	on := func(s Step, o Outcome) Step { s.When = &When{s.Needs[0], o}; return s }
	for _, tc := range []struct {
		name  string
		steps []Step
		want  []Wave
	}{
		{"one", []Step{task("a")}, []Wave{{Steps: []int{0}}}},
		{"a chain, written backwards", []Step{task("c", "b"), task("b", "a"), task("a")}, []Wave{{Steps: []int{2}}, {Steps: []int{1}}, {Steps: []int{0}}}},
		{"a fan-out and join", []Step{task("a"), task("b", "a"), task("c", "a"), task("d", "b", "c"), task("e", "a", "c")},
			[]Wave{{Steps: []int{0}}, {Steps: []int{1, 2}}, {Steps: []int{3, 4}}}},
		// test needs build alone, and still starts after build's gate, which waits on lint.
		{"a gate that holds up what needs its step", []Step{task("build"), task("lint"), gate("ok", "build", "lint"), task("test", "build"), task("fmt", "lint")},
			[]Wave{{Steps: []int{0, 1}}, {Steps: []int{2, 4}}, {Steps: []int{3}}}},
		{"steps after a gate no step branches on", []Step{task("build"), gate("ok", "build"), task("a", "ok"), task("b", "ok")},
			[]Wave{{Steps: []int{0}}, {Steps: []int{1}}, {Steps: []int{2, 3}}}},
		{"branches, one of them unsaid, and their join", []Step{task("build"), gate("rv", "build"), task("ship", "rv"), on(task("fix", "rv"), OutcomeFail),
			{ID: "end", Needs: []string{"ship", "fix"}, Join: JoinAny}, task("free")},
			[]Wave{{Steps: []int{0, 5}}, {Steps: []int{1}}, {Steps: []int{2, 3}, Branched: true}, {Steps: []int{4}, Branched: true}}},
		{"any of steps that all run", []Step{task("a"), task("b"), {ID: "c", Needs: []string{"a", "b"}, Join: JoinAny}, task("d", "a")},
			[]Wave{{Steps: []int{0, 1}}, {Steps: []int{2, 3}}}},
	} {
		if err := validateGraph(tc.steps); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if got := Waves(tc.steps); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
