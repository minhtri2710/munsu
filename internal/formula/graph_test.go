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
