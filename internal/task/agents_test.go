package task

import (
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/layout"
)

// TestAgentsHold: agents are compared part by part, not as the text that names them.
func TestAgentsHold(t *testing.T) {
	for _, tc := range []struct {
		name     string
		was, now Agent
		words    []string
	}{
		{"the same", Agent{config.Names{"fake"}, "high", ""}, Agent{config.Names{"fake"}, "high", ""}, nil},
		{"model and effort swapped", Agent{config.Names{"fake"}, "high", ""}, Agent{config.Names{"fake"}, "", "high"}, []string{"model high", "effort high"}},
		{"another order of harnesses", Agent{Harness: config.Names{"a", "b"}}, Agent{Harness: config.Names{"b", "a"}}, []string{"a or b", "b or a"}},
	} {
		l := &layout.Layout{Name: "one", Roles: map[string]layout.Role{"w": {Access: layout.AccessWrite, Harness: tc.now.Harness, Model: tc.now.Model, Effort: tc.now.Effort}}}
		err := Agents{"w": tc.was}.hold(l, nil)
		if (err != nil) != (tc.words != nil) {
			t.Errorf("%s: %v", tc.name, err)
		}
		for _, w := range tc.words {
			if err != nil && !strings.Contains(err.Error(), w) {
				t.Errorf("%s: %v, want %q", tc.name, err, w)
			}
		}
	}
}
