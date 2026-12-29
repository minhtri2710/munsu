package harness

import (
	"slices"
	"strings"
)

// CapState is how far munsu can use a capability through an adapter.
type CapState string

const (
	CapSupported   CapState = "supported"
	CapRestricted  CapState = "restricted"
	CapUnsupported CapState = "unsupported"
	// CapUnknown is what the adapter's file cannot settle.
	CapUnknown CapState = "unknown"
)

// Capability is one thing munsu can or cannot do with a harness in one mode, and why. It speaks
// of what munsu drives, not of what the harness offers a person at its own screen.
type Capability struct {
	Name   string   `json:"name"`
	State  CapState `json:"state"`
	Detail string   `json:"detail"`
}

// capFact is a capability's state and detail before Capabilities names it.
type capFact struct {
	state  CapState
	detail string
}

// The modes a seat runs in.
const (
	ModePane     = "pane"
	ModeHeadless = "headless"
)

// ModeOf is the mode of a seat whose role is headless or not.
func ModeOf(headless bool) string {
	if headless {
		return ModeHeadless
	}
	return ModePane
}

// Resumes reports whether the adapter can take a seat's own conversation back.
func (a *Adapter) Resumes() bool { return len(a.SessionResume) > 0 }

// Forks reports whether the adapter can start a copy of a conversation.
func (a *Adapter) Forks() bool { return len(a.SessionFork) > 0 }

// Rewinds reports whether the adapter can start a conversation cut at an earlier turn.
func (a *Adapter) Rewinds() bool { return len(a.SessionRewind) > 0 }

// ReportsTurns reports whether the adapter's own args say that it writes a turn's start as well as
// its end, so that a turn it reported done means an idle seat.
func (a *Adapter) ReportsTurns() bool { return holds(a.Args, "-busy.") || holds(a.Args, "state=busy") }

// ReportsEnds reports whether the adapter's own args say that it writes a turn's end.
func (a *Adapter) ReportsEnds() bool { return a.ReportsTurns() || holds(a.Args, "state=done") }

// holds is whether one of argv holds s.
func holds(argv []string, s string) bool {
	return slices.ContainsFunc(argv, func(a string) bool { return strings.Contains(a, s) })
}

// Capabilities is what munsu can do with a in a pane, or in its headless mode, read from the
// adapter's definition alone: it runs nothing, and a live pass is what proves the mode works. The
// names and their order are the same for every adapter and mode. An adapter with no headless
// block has no headless capabilities.
func (a *Adapter) Capabilities(headless bool) []Capability {
	if headless && a.Headless == nil {
		return nil
	}
	none := func(detail string) capFact { return capFact{CapUnsupported, detail} }
	isolation := none("the adapter has no isolate block, so a role that must run without the project's agent config cannot use it")
	if a.Isolates() {
		isolation = capFact{CapSupported, "runs without the project's own agent config where the role needs it"}
	}
	var interactive, resume, adopt, lineage, fork, rewind, steer, interrupt, permissions, activity, usage, cost capFact
	if headless {
		f := headlessFormats[a.Headless.Format]
		interactive = none("a headless run has no pane; it is one turn")
		resume = none("each headless run starts a new conversation")
		adopt = none("a headless run takes over no conversation")
		fork = none("munsu forks no headless run's conversation")
		rewind = none("munsu rewinds no headless run's conversation")
		steer = none("the prompt is fixed when the run starts; a message waits in the inbox for munsu inbox or the next run")
		lineage = none("munsu keeps no id of the run's conversation")
		if a.Headless.Format != FormatACP && takesSession(a.Command, a.Headless.Args, a.Args) {
			lineage = capFact{CapRestricted, "munsu gives each run a conversation id and keeps the latest alone, with no parent"}
		}
		interrupt, permissions, activity, usage, cost = f.interrupt, f.permissions, f.reports, f.usage, f.cost
	} else {
		interactive = capFact{CapSupported, "runs in a pane a person can read and type in"}
		if a.HeadlessFormat() == FormatACP && len(a.Headless.Args) == 0 {
			interactive = capFact{CapUnknown, "the bare command is an ACP agent on stdio, and the adapter does not say whether it has a screen"}
		}
		resume, lineage, adopt = a.paneResume(), a.paneLineage(), a.paneAdopt()
		fork = none("the adapter has no session_fork, so munsu fork is refused")
		if a.Forks() {
			fork = capFact{CapSupported, "munsu fork starts a new task from a copy of the seat's conversation"}
		}
		rewind = none("the adapter has no session_rewind, so munsu rewind is refused; a git branch or a restart is not a rewind")
		if a.Rewinds() {
			rewind = capFact{CapSupported, "munsu rewind takes the conversation back to the end of an earlier turn; files and commits stay"}
		}
		steer = none("munsu send --steer types a doorbell into the pane for mail; the harness has no steer call munsu makes")
		interrupt = none("the adapter names no interrupt key; a person can press the harness's own key in the pane, and a restart ends the process")
		if a.Interrupt != "" {
			interrupt = capFact{CapRestricted, "the workbench presses the harness's interrupt key, on a host that can type, and says stopped only when the session file shows it"}
		}
		permissions = none("the adapter's and role's args decide what is allowed; munsu flags a dialog it recognizes and answers none")
		activity = none("a pane gives a screen and at most a busy or idle state, not structured events")
		usage = none("munsu does not meter a pane seat: its tokens are unknown, not zero")
		cost = none("munsu does not meter a pane seat: its cost is unknown, not zero")
	}
	var out []Capability
	for _, c := range []struct {
		name string
		f    capFact
	}{{"interactive", interactive}, {"resume", resume}, {"adopt", adopt}, {"lineage", lineage}, {"fork", fork}, {"rewind", rewind},
		{"steer", steer}, {"interrupt", interrupt}, {"permissions", permissions}, {"isolation", isolation},
		{"activity", activity}, {"usage", usage}, {"cost", cost}} {
		out = append(out, Capability{c.name, c.f.state, c.f.detail})
	}
	return out
}

// takesSession reports whether one of argvs passes the harness the conversation id munsu made.
func takesSession(argvs ...[]string) bool {
	return holds(slices.Concat(argvs...), "{session}")
}

func (a *Adapter) paneResume() capFact {
	switch {
	case !a.Resumes():
		return capFact{CapUnsupported, "the adapter has no session_resume, so a restart starts a new conversation"}
	case takesSession(a.Command, a.SessionResume, a.Args):
		return capFact{CapSupported, "a restart takes the seat's conversation back by its id"}
	case a.SessionDir != "":
		return capFact{CapSupported, "a restart takes back the latest conversation in the seat's own session dir, and is refused when it holds none"}
	}
	return capFact{CapRestricted, "session_resume names neither the conversation nor a session_dir, so the harness picks which one a restart takes back"}
}

func (a *Adapter) paneLineage() capFact {
	switch {
	case takesSession(a.Command, a.SessionNew, a.Args):
		return capFact{CapRestricted, "munsu keeps the current conversation's id, where an adopted or forked one came from and the one a rewind left; it keeps no other earlier one of the seat"}
	case a.SessionDir != "":
		return capFact{CapRestricted, "the seat's own session dir holds its conversations; munsu knows no id or parent of them"}
	}
	return capFact{CapUnsupported, "munsu gives the harness no conversation id, so it knows none"}
}

func (a *Adapter) paneAdopt() capFact {
	ss, ok := SessionsOf(a)
	switch {
	case !a.Resumes():
		return capFact{CapUnsupported, "the adapter has no session_resume to take a conversation over with"}
	case !ok:
		return capFact{CapUnsupported, "the adapter names no session_store, so munsu cannot find a pane's conversation"}
	case ss.Limit != "":
		return capFact{CapRestricted, ss.Limit}
	}
	return capFact{CapSupported, "munsu adopt takes over the conversation of a pane it did not launch"}
}
