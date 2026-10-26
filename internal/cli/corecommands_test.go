package cli

import (
	"slices"
	"testing"

	"github.com/minhtri2710/munsu/internal/plugin"
)

// TestCoreCommands: the names a plugin command may not take are exactly the root's commands
// (§9 Trust, R-58).
func TestCoreCommands(t *testing.T) {
	var names []string
	for _, c := range (&app{}).root().Commands() {
		names = append(names, c.Name())
	}
	got, want := slices.Sorted(slices.Values(names)), slices.Sorted(slices.Values(plugin.CoreCommands))
	if !slices.Equal(got, want) {
		t.Fatalf("root commands %v, plugin.CoreCommands %v", got, want)
	}
}
