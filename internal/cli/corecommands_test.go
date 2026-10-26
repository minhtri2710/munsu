package cli

import (
	"slices"
	"testing"

	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/spf13/cobra"
)

// TestCoreCommands: the names a plugin command may not take are exactly the root's commands,
// with the two completion commands cobra adds at Execute (§9 Trust, R-58).
func TestCoreCommands(t *testing.T) {
	names := []string{cobra.ShellCompRequestCmd, cobra.ShellCompNoDescRequestCmd}
	for _, c := range (&app{}).root().Commands() {
		names = append(names, c.Name())
	}
	got, want := slices.Sorted(slices.Values(names)), slices.Sorted(slices.Values(plugin.CoreCommands))
	if !slices.Equal(got, want) {
		t.Fatalf("root commands %v, plugin.CoreCommands %v", got, want)
	}
}
