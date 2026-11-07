package snapshot

import (
	"testing"

	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/ui"
)

// TestKinds pins how ui shows every seat state, round outcome, verdict and plugin state, and a
// value outside each vocabulary.
func TestKinds(t *testing.T) {
	for s, want := range map[SeatState]ui.Kind{
		SeatAlive: ui.OK, SeatDead: ui.Failed, SeatUnknown: ui.Warning, SeatUnreadable: ui.Warning,
		SeatRetired: ui.Unset, SeatStarting: ui.Unset, SeatEnded: ui.Unset, SeatStopped: ui.Unset, "other": ui.Unset,
	} {
		if got := SeatKind(s); got != want {
			t.Errorf("SeatKind(%q) = %v, want %v", s, got, want)
		}
	}
	for o, want := range map[taskdir.Outcome]ui.Kind{
		taskdir.RoundPass: ui.OK, taskdir.RoundFail: ui.Failed, taskdir.RoundStalled: ui.Failed, taskdir.RoundOpen: ui.Held, "other": ui.Warning,
	} {
		if got := OutcomeKind(o); got != want {
			t.Errorf("OutcomeKind(%q) = %v, want %v", o, got, want)
		}
	}
	for v, want := range map[taskdir.Verdict]ui.Kind{
		taskdir.VerdictPass: ui.OK, taskdir.VerdictFail: ui.Failed, taskdir.VerdictBlocked: ui.Warning, taskdir.VerdictAbsent: ui.Warning, "other": ui.Warning,
	} {
		if got := VerdictKind(v); got != want {
			t.Errorf("VerdictKind(%q) = %v, want %v", v, got, want)
		}
	}
	for s, want := range map[plugin.State]ui.Kind{
		plugin.Enabled: ui.OK, plugin.Disabled: ui.Unset, plugin.Installed: ui.Unset, plugin.Quarantined: ui.Failed, plugin.Broken: ui.Failed,
		PluginUnknown: ui.Warning, PluginNotInConfig: ui.Warning, "other": ui.Warning,
	} {
		if got := PluginKind(s); got != want {
			t.Errorf("PluginKind(%q) = %v, want %v", s, got, want)
		}
	}
}
