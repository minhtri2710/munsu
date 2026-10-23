package task

import (
	"os"
	"testing"
)

// TestReviewNoHandin: a layout without a hand-in seat has nothing to open a round on, and the
// refusal says how its task ends: a council when the lead reads its notice.
func TestReviewNoHandin(t *testing.T) {
	scout := "name: board\nroles:\n  scout: {harness: fake, count: 1, access: read, prompt: reviewer.md}\n"
	for _, tc := range []struct {
		name, layout string
		roles        map[string]string
		err          string
	}{
		{"a council", board, map[string]string{"advisor": "off", "chair": "off"}, "task t1 has no hand-in seat to review; a council ends once the lead has read its notice: run munsu inbox t1, or end it now with munsu stop t1"},
		{"readers only", scout, map[string]string{"scout": "off"}, "task t1 has no hand-in seat to review; end the task with munsu stop t1"},
		{"a hand-in seat", duo, map[string]string{"reviewer": "off"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			os.WriteFile(f.e.Home.Path("layouts", "board.yaml"), []byte(tc.layout), 0o600)
			p := f.e.Config.Projects["p"]
			p.FenceRoles = tc.roles
			f.e.Config.Projects["p"] = p
			if _, err := Start(f.e, StartOpts{ID: "t1", Brief: "which way?", Project: "p", Layout: "board"}); err != nil {
				t.Fatal(err)
			}
			_, err := Review(f.e, "t1", false)
			want(t, err, tc.err)
		})
	}
}
