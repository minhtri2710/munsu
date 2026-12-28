package cli

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

// harnessCaps is one adapter's capabilities by mode. Installed is whether its program is on PATH,
// told without running it; HeadlessFormat is the format of its headless runs, "" for an adapter
// with no headless mode; Invalid is why its file does not load.
type harnessCaps struct {
	Harness        string                          `json:"harness"`
	Source         string                          `json:"source"`
	Installed      bool                            `json:"installed"`
	HeadlessFormat string                          `json:"headless_format,omitempty"`
	Modes          map[string][]harness.Capability `json:"modes,omitempty"`
	Invalid        string                          `json:"invalid,omitempty"`
}

func capsOf(name string, ad *harness.Adapter, err error) harnessCaps {
	hc := harnessCaps{Harness: name, Source: source(harness.Adapters, name, err == nil && ad.Builtin)}
	if err != nil {
		hc.Invalid = err.Error()
		return hc
	}
	hc.Installed, hc.HeadlessFormat, hc.Modes = ad.Installed() == nil, ad.HeadlessFormat(), map[string][]harness.Capability{}
	for _, headless := range []bool{false, true} {
		if cs := ad.Capabilities(headless); cs != nil {
			hc.Modes[harness.ModeOf(headless)] = cs
		}
	}
	return hc
}

func (a *app) capabilitiesCmd() *cobra.Command {
	return &cobra.Command{Use: "capabilities [<name>]", Short: "Show what munsu can do with each adapter",
		Long: "Show what munsu can do with each adapter in a pane and headless: with <name> only that adapter's. " +
			"Each capability is supported, restricted, unsupported or unknown, with why. It is read from the adapter's file as it is now and runs no harness; munsu harness verify is what proves a mode works.",
		Args: args(0, 1), Example: "munsu harness capabilities\nmunsu harness capabilities claude",
		RunE: func(_ *cobra.Command, as []string) error {
			dir := a.e.Home.Harnesses()
			if len(as) == 0 {
				names, err := harness.Adapters.List(dir)
				if err != nil {
					return err
				}
				out := make([]harnessCaps, len(names))
				for i, n := range names {
					ad, err := harness.Load(n, dir)
					out[i] = capsOf(n, ad, err)
				}
				a.emit(out, func(w io.Writer) { fmt.Fprintln(w, a.capsTable(out)) })
				return nil
			}
			ad, err := harness.Load(as[0], dir)
			if errors.Is(err, harness.ErrNoHarness) {
				return a.userAdapterAt(err)
			}
			if err != nil {
				return fmt.Errorf("%w; fix it, then run munsu check", err)
			}
			hc := capsOf(as[0], ad, nil)
			a.emit(hc, func(w io.Writer) {
				r := a.r()
				fmt.Fprintln(w, r.Header("harness "+esc.Strip(ad.Name), "["+hc.Source+"]", installedBadge(hc)))
				for _, mode := range []string{harness.ModePane, harness.ModeHeadless} {
					fmt.Fprintln(w, ui.Bold(" "+mode))
					if hc.Modes[mode] == nil {
						fmt.Fprintln(w, " "+ui.Mark(ui.Unset, "the adapter has no "+mode+" block"))
						continue
					}
					fmt.Fprintln(w, r.Table(capHeads, capRows(hc.Modes[mode])))
				}
			})
			return nil
		}}
}

func installedBadge(hc harnessCaps) string {
	if hc.Installed {
		return ui.Badge(ui.OK, "installed")
	}
	return ui.Badge(ui.Failed, "not installed")
}

var capHeads = []string{"CAPABILITY", "STATE", "WHY"}

func capKind(s harness.CapState) ui.Kind {
	switch s {
	case harness.CapSupported:
		return ui.OK
	case harness.CapRestricted, harness.CapUnknown:
		return ui.Warning
	case harness.CapUnsupported:
	}
	return ui.Unset
}

func capRows(cs []harness.Capability) [][]string {
	rows := make([][]string, len(cs))
	for i, c := range cs {
		rows[i] = []string{c.Name, ui.Mark(capKind(c.State), string(c.State)), c.Detail}
	}
	return rows
}

func (a *app) capsTable(hs []harnessCaps) string {
	var rows [][]string
	var notes []string
	installed := 0
	for _, h := range hs {
		name := esc.Strip(h.Harness)
		if h.Invalid != "" {
			rows = append(rows, []string{name, ui.Mark(ui.Failed, "invalid"), "", ""})
			notes = append(notes, ui.Tilde(esc.Strip(h.Invalid)))
			continue
		}
		if h.Installed {
			installed++
		} else {
			name += " (not installed)"
		}
		for _, mode := range []string{harness.ModePane, harness.ModeHeadless} {
			by := map[harness.CapState][]string{}
			for _, c := range h.Modes[mode] {
				by[c.State] = append(by[c.State], c.Name)
			}
			if len(by) == 0 {
				continue
			}
			partial := by[harness.CapRestricted]
			for _, n := range by[harness.CapUnknown] {
				partial = append(partial, n+" (unknown)")
			}
			rows = append(rows, []string{name, mode, strings.Join(by[harness.CapSupported], ", "), strings.Join(partial, ", ")})
		}
	}
	r := a.r()
	return strings.Join([]string{r.Header("harness capabilities", "", countBadge(ui.OK, installed, fmt.Sprint(installed, " installed"))), "",
		r.Table([]string{"HARNESS", "MODE", "SUPPORTED", "RESTRICTED"}, rows),
		r.Footer(notes, []string{"munsu harness capabilities <name> says why, and what is unsupported"})}, "\n")
}
