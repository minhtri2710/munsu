package hook

import (
	"path"
	"slices"
	"strings"
)

type Hook struct {
	name    string
	command bool
}

var (
	Start    = Hook{name: "start"}
	Stop     = Hook{name: "stop"}
	Done     = Hook{name: "done"}
	Tick     = Hook{name: "tick"}
	Delivery = Hook{name: "delivery"}
	Notice   = Hook{name: "notice"}
	Doctor   = Hook{name: "doctor"}
	Worktree = Hook{name: "worktree"}
)

func Command(name string) Hook { return Hook{name: name, command: true} }

// StatusCap is the most bytes of a plugin's one-line status; the host refuses a longer one.
const StatusCap = 200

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
	// call: the event's key is "<subject>.<call>", built by CallEvent and read by Call.
	call    bool
	repeats bool
}

type entry struct {
	hook Hook
	rule rule
}

var rules = []entry{
	{Start, rule{fail: Closed}},
	{Done, rule{fail: Retry, fields: []string{"retry"}}},
	{Tick, rule{fields: []string{"status"}, repeats: true}},
	{Delivery, rule{fields: []string{"status", "complete"}, quiet: true, repeats: true}},
	{Notice, rule{quiet: true}},
	{Stop, rule{}},
	{Doctor, rule{fields: []string{"checks"}}},
	{Worktree, rule{fail: Closed, fields: []string{"path", "git_dir", "common_dir"}, call: true}},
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

// CallEvent is the event of call on subject, for a hook whose event names its call.
func (h Hook) CallEvent(uuid, subject, call string) string {
	return h.Event(uuid, subject+"."+call)
}

// Call is the call event names, with its subject when subject is set, or "" for a hook whose
// event names no call.
func (h Hook) Call(event string, subject bool) string {
	if !h.rule().call {
		return ""
	}
	c := path.Base(event)
	if !subject {
		c = c[strings.LastIndex(c, ".")+1:]
	}
	return c
}

// DeliveryContext is a delivery call's context. Its fields are in key order, as a map of them
// marshals.
type DeliveryContext struct {
	BaseBranch string `json:"base_branch"`
	Live       bool   `json:"live"`
	Primary    string `json:"primary"`
	SHA        string `json:"sha"`
	Task       string `json:"task"`
	UUID       string `json:"uuid"`
}

// NoticeContext is a notice call's context, in key order. SeatText is the notice's text, which
// a plugin that sends notices off the machine leaves unread.
type NoticeContext struct {
	Key        string `json:"key"`
	Kind       string `json:"kind"`
	NeedsHuman bool   `json:"needs_human"`
	Project    string `json:"project"`
	Seat       string `json:"seat"`
	SeatText   string `json:"seat_text"`
	Task       string `json:"task"`
}

// Response is the answer fields a plugin prints, in key order, each omitted when unset, as a
// hook allows only some of them.
type Response struct {
	Checks   []string `json:"checks,omitempty"`
	Complete bool     `json:"complete,omitempty"`
	OK       bool     `json:"ok,omitempty"`
	Refuse   string   `json:"refuse,omitempty"`
	Retry    bool     `json:"retry,omitempty"`
	Status   string   `json:"status,omitempty"`
	Then     string   `json:"then,omitempty"`
}

// Repeats reports whether the hook's event changes on every call, as tick's time does, so it
// tells no two notices apart.
func (h Hook) Repeats() bool { return h.rule().repeats }
