package pane

import (
	"cmp"
	"fmt"

	"github.com/minhtri2710/munsu/internal/harness"
)

// LeadScreen is one LeadRead of a lead's pane: its visible screen, Lines, with SGR, whose hash
// the watcher keeps while it waits for quiet. Held is why it holds, for the log; "" rings once
// the screen is proven. pane is the host's own: the pane it read.
type LeadScreen struct {
	Held  string
	Lines []string
	pane  string
}

// leadRead holds unless herdr reads the agent it recognizes in the lead's pane idle or done, then
// reads its visible screen with SGR, held unless the pane's scroll offset reads 0 just before and
// just after it: a viewer scrolled up moves what the visible read shows. It holds too unless the
// adapter of that agent, the user's or the built-in, proves the composer empty.
func (h *herdr) leadRead(a Addr) (LeadScreen, error) {
	if !a.lead || a.id == "" {
		return LeadScreen{}, errBadTag
	}
	r, err := call[struct {
		Agent struct {
			Agent  *string `json:"agent"`
			Status string  `json:"agent_status"`
		} `json:"agent"`
	}](h, "agent", "get", a.id)
	switch {
	case answered(err, "agent_not_found") || err == nil && r.Agent.Agent == nil:
		return LeadScreen{Held: "herdr recognizes no agent in it"}, nil
	case err != nil:
		return LeadScreen{}, err
	case r.Agent.Status != "idle" && r.Agent.Status != "done":
		return LeadScreen{Held: "herdr reads its agent " + cmp.Or(r.Agent.Status, "unknown")}, nil
	}
	before, err := h.offset(a.id)
	if err != nil {
		return LeadScreen{}, err
	}
	out, err := h.hr("pane", "read", a.id, "--source", "visible", "--format", "ansi")
	if err != nil {
		return LeadScreen{}, err
	}
	after, err := h.offset(a.id)
	if err != nil {
		return LeadScreen{}, err
	}
	l := LeadScreen{Lines: screenLines(string(out)), pane: a.id}
	if before != 0 || after != 0 {
		l.Held = "a viewer has scrolled it"
	} else if ad, err := harness.Load(*r.Agent.Agent, h.harnesses); err != nil {
		l.Held = "no adapter of its agent " + *r.Agent.Agent
	} else if !ad.EmptyComposer(l.Lines) {
		l.Held = "its composer is not proven empty"
	}
	return l, nil
}

func (h *herdr) offset(id string) (int, error) {
	r, err := call[struct {
		Pane struct {
			Scroll struct {
				Offset *int `json:"offset_from_bottom"`
			} `json:"scroll"`
		} `json:"pane"`
	}](h, "pane", "get", id)
	if err == nil && r.Pane.Scroll.Offset == nil {
		err = fmt.Errorf("herdr pane %s reports no scroll offset", id)
	}
	if err != nil {
		return 0, err
	}
	return *r.Pane.Scroll.Offset, nil
}

// leadRing types the doorbell with agent prompt, which writes it and Enter as one submission and
// refuses before any byte while the agent waits at a dialog herdr recognizes. It is never
// retried: herdr says a timeout does not prove nothing was delivered.
func (h *herdr) leadRing(a Addr, l LeadScreen) error {
	if !a.lead || a.id == "" || a.id != l.pane {
		return ErrHeld
	}
	_, err := h.hr("agent", "prompt", l.pane, Doorbell)
	if answered(err, "agent_blocked") {
		return ErrHeld
	}
	return err
}
