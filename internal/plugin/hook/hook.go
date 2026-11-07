// Package hook is the plugin hook table: each hook's name, the rule for its failure, the output
// fields it may return, whether it may return notices, and its event key. A plugin command is a
// hook of its own name with the command rules.
package hook

import "slices"

// Hook is one plugin hook, or one plugin command.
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

// Command is the plugin command name.
func Command(name string) Hook { return Hook{name: name, command: true} }

// Fail is what a hook's failure does to the call it runs for.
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
	fail Fail
	// fields are the output fields it may return besides ok, refuse and notices.
	fields []string
	// quiet hooks may return no notices.
	quiet bool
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

// Named is the hook a manifest or a protocol argv names.
func Named(name string) (Hook, bool) {
	h := Hook{name: name}
	_, ok := rules[h]
	return h, ok
}

// String is its name, as manifests, argv and event keys give it.
func (h Hook) String() string { return h.name }

// IsCommand reports a plugin command.
func (h Hook) IsCommand() bool { return h.command }

func (h Hook) Fail() Fail { return h.rule().fail }

// Allows reports whether its output may hold field.
func (h Hook) Allows(field string) bool {
	r := h.rule()
	return field == "ok" || field == "refuse" || field == "notices" && !r.quiet || slices.Contains(r.fields, field)
}

// Event is the event key of a call of h for the task with that uuid: <uuid>/<name>/<key>.
func (h Hook) Event(uuid, key string) string { return uuid + "/" + h.name + "/" + key }
