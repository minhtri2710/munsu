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

var rules = map[Hook]rule{
	Start:    {fail: Closed},
	Stop:     {},
	Done:     {fail: Retry, fields: []string{"retry"}},
	Tick:     {fields: []string{"status"}},
	Notice:   {quiet: true},
	Doctor:   {fields: []string{"checks"}},
	Worktree: {fail: Closed, fields: []string{"path", "git_dir", "common_dir"}},
}

var command = rule{fields: []string{"then"}}

func (h Hook) rule() rule {
	if h.command {
		return command
	}
	return rules[h]
}

func Named(name string) (Hook, bool) {
	h := Hook{name: name}
	_, ok := rules[h]
	return h, ok
}

func (h Hook) String() string { return h.name }

func (h Hook) IsCommand() bool { return h.command }

func (h Hook) Fail() Fail { return h.rule().fail }

func (h Hook) Allows(field string) bool {
	r := h.rule()
	return field == "ok" || field == "refuse" || field == "notices" && !r.quiet || slices.Contains(r.fields, field)
}

func (h Hook) Event(uuid, key string) string { return uuid + "/" + h.name + "/" + key }
