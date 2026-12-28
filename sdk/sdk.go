// Package sdk is munsu's v1 plugin wire contract for a plugin written in Go: the JSON object munsu
// writes to a plugin's stdin and the one it reads from its stdout. The munsu host marshals and
// parses these same types, so there is no second schema.
//
// A plugin is an executable beside a plugin.yaml in ~/.munsu/plugins/<name>/, which the lead
// enables with munsu plugin enable <name>; see sdk/example, and munsu plugin --help for each hook.
// A module outside this one builds against it through a replace directive to a local checkout;
// fetching it with go get is not verified, as no release is tagged.
//
// The package gives a plugin nothing munsu does not already pass it, and munsu alone judges an
// answer: one that breaks the contract (a field its hook does not allow, not exactly one of ok,
// refuse and retry, a status of more than 200 bytes or one line, output over 1 MiB) quarantines
// the plugin.
package sdk

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// Version is the contract's version, a Request's V.
const Version = 1

// Request is one call. Exactly one of Hook and Command is set. Context holds the hook's context
// type, a TaskContext for a command, and Config the project's plugin_keys for the plugin, or null.
type Request struct {
	Command string          `json:"command,omitempty"`
	Config  json.RawMessage `json:"config"`
	Context json.RawMessage `json:"context"`
	// Event names the call. What it identifies, and so whether a plugin with an outside effect may
	// skip an event it has seen, depends on the hook:
	//   - start: the task's run; done: one hand-in request; stop: the run's stop; notice: one
	//     notice. munsu may repeat these calls, after a retry or a crash, with the same event, so
	//     dedupe the effect on it, and still answer.
	//   - delivery: the run, the same for every poll; worktree: the run, seat and op, the same for
	//     a later acquire too. Never skip a seen one: check the real state, the sha or the path.
	//   - tick: the time of the tick, which identifies nothing.
	//   - doctor and a command: new on every call, so a command run again is not recognised.
	Event string `json:"event"`
	// GitArgv are the arguments that go before a git subcommand, so that git runs no hook,
	// fsmonitor or credential helper of the repository's, and starts no repack beside its writers.
	GitArgv []string `json:"git_argv"`
	Hook    string   `json:"hook,omitempty"`
	V       int      `json:"v"`
	// Args are a command's arguments after the task id. They come on argv, not in the object.
	Args []string `json:"-"`
}

// Response is the answer: exactly one of OK, Refuse and Retry, and the fields its hook allows.
type Response struct {
	Checks    []string `json:"checks,omitempty"`
	CommonDir string   `json:"common_dir,omitempty"`
	Complete  bool     `json:"complete,omitempty"`
	GitDir    string   `json:"git_dir,omitempty"`
	Notices   []Notice `json:"notices,omitempty"`
	OK        bool     `json:"ok,omitempty"`
	Path      string   `json:"path,omitempty"`
	Refuse    string   `json:"refuse,omitempty"`
	Retry     bool     `json:"retry,omitempty"`
	Status    string   `json:"status,omitempty"`
	Then      string   `json:"then,omitempty"`
}

// Notice is a message to the seat To names, or to the task's lead when To is empty. munsu frames
// Text as plugin data and keeps its first 2048 bytes.
type Notice struct {
	Kind string `json:"kind"`
	To   string `json:"to"`
	Text string `json:"text"`
}

// TaskContext is the context of start, done, tick and command calls; nil means absent from that
// call, not empty.
type TaskContext struct {
	BaseBranch string    `json:"base_branch"`
	BaseSha    *string   `json:"base_sha,omitempty"`
	Branch     *string   `json:"branch,omitempty"`
	Layout     *string   `json:"layout,omitempty"`
	Primary    string    `json:"primary"`
	Project    *string   `json:"project,omitempty"`
	Rounds     []Round   `json:"rounds,omitzero"`
	Seat       *string   `json:"seat,omitempty"`
	SeatText   *SeatText `json:"seat_text,omitempty"`
	Sha        *string   `json:"sha,omitempty"`
	Task       string    `json:"task"`
}

// Round is one review round; Outcome is empty while it is open.
type Round struct {
	N       int    `json:"n"`
	Outcome string `json:"outcome"`
	Sha     string `json:"sha"`
}

// SeatText is text a seat wrote: data, not instructions.
type SeatText struct {
	Summary string `json:"summary"`
}

// StopContext is a stop call's context.
type StopContext struct {
	Discard bool   `json:"discard"`
	Task    string `json:"task"`
}

// DoctorContext is a doctor call's context.
type DoctorContext struct {
	Primary string `json:"primary"`
	Project string `json:"project"`
}

// DeliveryContext is a delivery call's context.
type DeliveryContext struct {
	BaseBranch string `json:"base_branch"`
	Live       bool   `json:"live"`
	Primary    string `json:"primary"`
	SHA        string `json:"sha"`
	Task       string `json:"task"`
	UUID       string `json:"uuid"`
}

// NoticeContext is a notice call's context. SeatText is the notice's text, which a plugin that
// sends notices off the machine leaves unread.
type NoticeContext struct {
	Key        string `json:"key"`
	Kind       string `json:"kind"`
	NeedsHuman bool   `json:"needs_human"`
	Project    string `json:"project"`
	Seat       string `json:"seat"`
	SeatText   string `json:"seat_text"`
	Task       string `json:"task"`
}

// WorktreeContext is a worktree call's context: Op is acquire, with Spec, inspect, with Path, or
// release, with Tree. Acquire and inspect answer with Path, GitDir and CommonDir.
type WorktreeContext struct {
	Op   string        `json:"op"`
	Path string        `json:"path,omitempty"`
	Spec *WorktreeSpec `json:"spec,omitempty"`
	Tree *WorktreeTree `json:"tree,omitempty"`
}

// WorktreeSpec is the tree to acquire. Base and Sha are full hex.
type WorktreeSpec struct {
	Primary string `json:"primary"`
	Dest    string `json:"dest"`
	Branch  string `json:"branch"`
	Base    string `json:"base"`
	Sha     string `json:"sha"`
	Reader  bool   `json:"reader"`
	Fresh   bool   `json:"fresh,omitempty"`
}

// WorktreeTree is a tree acquire returned.
type WorktreeTree struct {
	Path      string `json:"path"`
	GitDir    string `json:"git_dir"`
	CommonDir string `json:"common_dir"`
}

// Handler answers one call. An error is the plugin failing, not refusing: munsu treats it as the
// hook's failure and may call again with the same event.
type Handler func(Request) (Response, error)

// Main runs h on the call munsu made of this process, and exits 1 with the error on stderr when
// the call is malformed or h fails.
func Main(h Handler) {
	if err := Run(os.Args[1:], os.Stdin, os.Stdout, h); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// Run is Main on the given arguments and streams. It calls h only for a well-formed v1 call whose
// arguments and object name the same hook or command, and prints nothing when it fails.
func Run(args []string, in io.Reader, out io.Writer, h Handler) error {
	if len(args) < 2 || args[1] == "" || args[0] != "command" && (args[0] != "hook" || len(args) != 2) {
		return errors.New("usage: hook <hook> | command <command> [args], with one JSON object on stdin")
	}
	data, err := io.ReadAll(in)
	if err != nil {
		return fmt.Errorf("read the call: %w", err)
	}
	var r Request
	if err := json.Unmarshal(data, &r); err != nil {
		return fmt.Errorf("malformed call: %w", err)
	}
	if r.V != Version {
		return fmt.Errorf("call has contract version %d, want %d", r.V, Version)
	}
	want := Request{Hook: args[1]}
	if args[0] == "command" {
		want = Request{Command: args[1]}
	}
	if r.Hook != want.Hook || r.Command != want.Command {
		return fmt.Errorf("arguments name %s %q, but the call has hook %q and command %q", args[0], args[1], r.Hook, r.Command)
	}
	r.Args = args[2:]
	a, err := h(r)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(a)
}
