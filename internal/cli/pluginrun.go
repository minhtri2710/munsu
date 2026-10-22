package cli

import (
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/spf13/cobra"
)

func (a *app) pluginRunCmd() *cobra.Command {
	return &cobra.Command{Use: "plugin-run <name> <args>...", Hidden: true, DisableFlagParsing: true, Args: args(1, 1<<10),
		RunE: func(_ *cobra.Command, as []string) error { return plugin.RunBuiltin(as[0], as[1:], a.in, a.out) }}
}
