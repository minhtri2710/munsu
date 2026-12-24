package task

import (
	"fmt"
	"maps"
	"slices"
)

// StopLine is one line of what a stop did or, in a dry run, would do: Subject, the task it
// names when set, then Text, a warning when Warn. Child marks the line of a child task the stop
// stopped, which the error of a stop that then failed already names.
type StopLine struct {
	Subject, Text string
	Warn, Child   bool
}

// Lines is r as the lines a stop prints, or a dry run's when dry: the one place that picks the
// fields shown, their order and their words.
func (r StopResult) Lines(dry bool) []StopLine {
	var out []StopLine
	add := func(subject, text string, warn bool) {
		out = append(out, StopLine{Subject: subject, Text: text, Warn: warn})
	}
	for _, k := range slices.Sorted(slices.Values(r.Stopped)) {
		out = append(out, StopLine{Subject: k, Text: map[bool]string{true: "would stop with its parent", false: "stopped with its parent"}[dry], Child: true})
	}
	if dry {
		for _, d := range r.Deleted {
			add("", fmt.Sprintf("would delete branch %s at %s in %s", d.Branch, d.Sha, d.Repo), false)
		}
		for _, d := range r.Dropped {
			add("", d.Would(), true)
		}
		for _, d := range r.Detached {
			add("", d.Would(), true)
		}
		for _, k := range r.Kept {
			add("", k.Would(), false)
		}
	} else {
		for _, b := range r.Branches() {
			add("", b, false)
		}
		for _, d := range r.Dropped {
			add("", d.String(), true)
		}
		for _, d := range r.Detached {
			add("", d.String(), true)
		}
		if r.Switched != "" {
			add("", r.Switched, false)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(r.Reparented)) {
		add(k, map[bool]string{true: "would be handed to ", false: "handed to "}[dry]+r.Reparented[k], false)
	}
	for _, k := range r.Stuck {
		add(k, "is queued behind it and "+map[bool]string{true: "would never start", false: "never starts"}[dry]+" by itself; munsu ls names its step", true)
	}
	for _, u := range r.Unread {
		if dry {
			add("", u.Would(), true)
		} else {
			add("", u.String(), true)
		}
	}
	return out
}
