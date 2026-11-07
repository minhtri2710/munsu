package pane

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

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
	} else if !emptyComposer(ad, l.Lines) {
		l.Held = "its composer is not proven empty"
	}
	return l, nil
}

// offset is how far a viewer has scrolled pane id up from its bottom.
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

// emptyComposer proves the composer of a's harness empty on a lead's screen as herdr's visible
// read gives it with SGR: its herdr_empty lines show in order as the last composer in the bottom
// harness.BottomLines, and no busy or attention marker shows anywhere on the screen. Lines that
// end in a border line may have lines below them but no other border line; any others must end
// the screen. herdr writes each styled run with its whole style after \e[0m and a run in the
// default style with none, so each of its lines reads as opening with \e[0m. Anything else, a
// draft, a suggestion, a dialog or a turn running, is not proof.
func emptyComposer(a *harness.Adapter, screen []string) bool {
	c := a.Composer
	want := c.HerdrEmpty
	if len(want) == 0 {
		return false
	}
	holds := slices.Clone(c.Busy)
	for _, ms := range a.Markers {
		holds = append(holds, ms...)
	}
	plain, raw, last := make([]string, len(screen)), make([]string, len(screen)), -1
	for i, l := range screen {
		plain[i], raw[i] = strings.TrimRightFunc(sgr.ReplaceAllString(l, ""), unicode.IsSpace), "\x1b[0m"+trimRaw(l)
		if plain[i] != "" {
			last = i
		}
	}
	if harness.ShowsAny(plain, holds) {
		return false
	}
	n := len(want)
	closed := c.Border != "" && want[n-1] == c.Border
	for i := last + 1 - n; i >= 0 && i > last-harness.BottomLines; i-- {
		if matches(c, want, plain[i:i+n], raw[i:i+n]) {
			below := plain[i+n : last+1]
			return len(below) == 0 || closed && !slices.ContainsFunc(below, func(l string) bool { return border(c, l) })
		}
	}
	return false
}

func matches(c harness.Composer, want, plain, raw []string) bool {
	for j, w := range want {
		switch {
		case c.Border != "" && w == c.Border:
			if !border(c, plain[j]) {
				return false
			}
		case strings.Contains(w, "\x1b"):
			if raw[j] != w {
				return false
			}
		case plain[j] != w:
			return false
		}
	}
	return true
}

// border reports a line drawn only of c's Border.
func border(c harness.Composer, l string) bool {
	return c.Border != "" && l != "" && strings.ReplaceAll(l, c.Border, "") == ""
}

// trimRaw trims a line read with SGR of trailing space and the escape sequences around it.
func trimRaw(l string) string {
	for {
		t := strings.TrimRightFunc(l, unicode.IsSpace)
		if loc := sgrEnd.FindStringIndex(t); loc != nil {
			t = t[:loc[0]]
		}
		if t == l {
			return l
		}
		l = t
	}
}

var sgrEnd = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]$")

// sgr is an escape sequence a screen read with SGR keeps: CSI, OSC, or a lone two-byte one.
var sgr = regexp.MustCompile(`\x1b(\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-_])`)
