package hook

import "slices"

type Hook struct {
	name    string
	command bool
}

var (
	Start    = Hook{name: "start"}
	Stop     = Hook{name: "stop"}
	Done     = Hook{name: "done"}
	Tick     = Hook{name: "tick"}
	Notice   = Hook{name: "notice"}
	Doctor   = Hook{name: "doctor"}
	Worktree = Hook{name: "worktree"}
)

func Command(name string) Hook { return Hook{name: name, command: true} }

type Fail int

const (
	// Open: the failure is only reported.
	Open Fail = iota
	// Closed: the failure refuses the call.
	Closed
	// Retry: the failure asks for the call again, and a plugin's answer other than ok ends the
	// run; a failure that quarantines the plugin refuses.
	Retry
)

type rule struct {
	fail   Fail
	fields []string
	quiet  bool
}

type entry struct {
	hook Hook
	rule rule
}

var rules = []entry{
	{Start, rule{fail: Closed}},
	{Done, rule{fail: Retry, fields: []string{"retry"}}},
	{Tick, rule{fields: []string{"status"}}},
	{Notice, rule{quiet: true}},
	{Stop, rule{}},
	{Doctor, rule{fields: []string{"checks"}}},
	{Worktree, rule{fail: Closed, fields: []string{"path", "git_dir", "common_dir"}}},
}

var command = rule{fields: []string{"then"}}

func (h Hook) rule() rule {
	if h.command {
		return command
	}
	if i := h.index(); i >= 0 {
		return rules[i].rule
	}
	return rule{}
}

func (h Hook) index() int {
	return slices.IndexFunc(rules, func(r entry) bool { return r.hook == h })
}

func Named(name string) (Hook, bool) {
	h := Hook{name: name}
	return h, h.index() >= 0
}

// Names are the hooks' names, in their table's order.
func Names() []string {
	ns := make([]string, len(rules))
	for i, r := range rules {
		ns[i] = r.hook.name
	}
	return ns
}

func (h Hook) String() string { return h.name }

func (h Hook) IsCommand() bool { return h.command }

func (h Hook) Fail() Fail { return h.rule().fail }

func (h Hook) Allows(field string) bool {
	r := h.rule()
	return field == "ok" || field == "refuse" || field == "notices" && !r.quiet || slices.Contains(r.fields, field)
}

func (h Hook) Event(uuid, key string) string { return uuid + "/" + h.name + "/" + key }
