package task

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"go.yaml.in/yaml/v3"
)

// RequestKind is a seat request's kind: key.
type RequestKind string

const (
	RequestSpawn  RequestKind = "spawn"
	RequestStart  RequestKind = "start"
	RequestManage RequestKind = "manage"
	RequestPlan   RequestKind = "plan"
)

// PlanReq is a kind: plan request of a can_plan seat, for its task's project. Do is write, which
// proposes Text's steps for Goal as a new plan, or with Name and Digest as a revision of that
// plan; or run, which runs plan Name as the Human approved it at Digest.
type PlanReq struct {
	Kind   RequestKind `yaml:"kind"`
	Do     string      `yaml:"do"`
	Goal   string      `yaml:"goal,omitempty"`
	Text   string      `yaml:"text,omitempty"`
	Name   string      `yaml:"name,omitempty"`
	Digest string      `yaml:"digest,omitempty"`
}

const (
	PlanWrite = "write"
	PlanRun   = "run"
)

// ManageReq is a kind: manage request: one can_manage verb over a descendant.
type ManageReq struct {
	Kind    RequestKind `yaml:"kind"`
	Verb    layout.Verb `yaml:"verb"`
	Target  string      `yaml:"target"`
	Fresh   bool        `yaml:"fresh,omitempty"`
	Harness string      `yaml:"harness,omitempty"`
	Seat    string      `yaml:"seat,omitempty"`
	// DryRun, Discard and Children are the lead's: a seat's munsu writes them so the watcher
	// refuses them with the step to ask up.
	DryRun   bool   `yaml:"dry_run,omitempty"`
	Discard  bool   `yaml:"discard,omitempty"`
	Children string `yaml:"children,omitempty"`
}

func (m ManageReq) TaskSeat() (task, seat string) {
	task, seat, _ = strings.Cut(m.Target, "/")
	return task, seat
}

// SpawnReq is a kind: spawn request: munsu spawn <id> <role> [-m T] in a seat.
type SpawnReq struct {
	Kind RequestKind `yaml:"kind"`
	ID   string      `yaml:"id"`
	Role string      `yaml:"role"`
	Text string      `yaml:"text,omitempty"`
}

// StartReq is a kind: start request: munsu start <id> --layout L -m T [--project P]
// [--harness H] in a can_start seat.
type StartReq struct {
	Kind    RequestKind `yaml:"kind"`
	ID      string      `yaml:"id"`
	Layout  string      `yaml:"layout"`
	Project string      `yaml:"project,omitempty"`
	Harness string      `yaml:"harness,omitempty"`
	Text    string      `yaml:"text,omitempty"`
	// BriefGiven is set when the seat passed -m or --brief, even an empty one.
	BriefGiven bool `yaml:"brief_given,omitempty"`
	// DryRun is the lead's, as ManageReq's is.
	DryRun bool `yaml:"dry_run,omitempty"`
}

// Request is a seat request decoded once: its kind, its body of that kind, the keys it sets,
// and the size and body decode error that Validate refuses.
type Request struct {
	Kind   RequestKind
	Spawn  SpawnReq
	Start  StartReq
	Manage ManageReq
	Plan   PlanReq
	keys   map[string]any
	size   int
	bad    error
}

// DecodeRequest decodes request data. The kind and the keys decode leniently, keeping what
// decodes, as they only pick which check refuses the request: a body that does not decode as
// its kind's strictly is held for Validate, so no request whose bytes do not decode is valid.
func DecodeRequest(data []byte) Request {
	q := Request{size: len(data)}
	if q.size > taskdir.MaxRequest {
		return q
	}
	var head struct{ Kind RequestKind }
	_ = yaml.Unmarshal(data, &head)
	q.Kind = head.Kind
	_ = yaml.Unmarshal(data, &q.keys)
	switch q.Kind {
	case RequestSpawn:
		q.bad = store.DecodeYAML(data, &q.Spawn)
	case RequestStart:
		q.bad = store.DecodeYAML(data, &q.Start)
	case RequestManage:
		q.bad = store.DecodeYAML(data, &q.Manage)
	case RequestPlan:
		q.bad = store.DecodeYAML(data, &q.Plan)
	}
	return q
}

// Validate refuses request q of seat of t that no lead command would take from it: over
// MaxRequest bytes, of no known kind, a body that does not decode, a flag that is the lead's,
// or one its role does not grant; a manage request also names a live descendant, or for a stop
// one with a record that the stop checks descent against. A refusal whose step a seat can run
// asks the seat it reports to.
func (q Request) Validate(e Env, t *Task, seat string) *refusal.Refusal {
	if q.size > taskdir.MaxRequest {
		return &refusal.Refusal{Why: fmt.Sprintf("the request is over %d bytes", taskdir.MaxRequest)}
	}
	_, dry := q.keys["dry_run"]
	ask := Step(t.Layout.Up(seat), "ask %s")
	role, _ := t.Layout.SeatRole(seat)
	r := t.Layout.Roles[role]
	bad := func() *refusal.Refusal { return &refusal.Refusal{Why: esc.OneLine(q.bad.Error())} }
	switch q.Kind {
	case RequestSpawn:
		if q.bad != nil {
			return bad()
		}
		if s := q.Spawn; s.ID != t.ID || !slices.Contains(r.CanSpawn, s.Role) {
			return &refusal.Refusal{Why: fmt.Sprintf("role %s may not spawn %s in task %s", role, s.Role, s.ID)}
		}
		return nil
	case RequestStart:
		switch {
		case dry:
			return &refusal.Refusal{Why: "a seat cannot dry-run start", Step: ask}
		case q.bad != nil:
			return bad()
		case !r.CanStart:
			return &refusal.Refusal{Why: fmt.Sprintf("role %s may not start tasks", role)}
		}
		return nil
	case RequestPlan:
		switch p := q.Plan; {
		case q.bad != nil:
			return bad()
		case !r.CanPlan:
			return &refusal.Refusal{Why: fmt.Sprintf("role %s may not plan", role)}
		case p.Do == PlanWrite && p.Goal != "" && p.Text != "" && (p.Name == "") == (p.Digest == ""):
		case p.Do == PlanRun && p.Name != "" && p.Digest != "" && p.Goal == "" && p.Text == "":
		default:
			return &refusal.Refusal{Why: "a plan request is do: write with goal and text, and name and digest to revise, or do: run with name and digest", Step: "send it again in that form"}
		}
		return nil
	case RequestManage:
	default:
		return &refusal.Refusal{Why: fmt.Sprintf("kind %q is not spawn, start, manage or plan", q.Kind)}
	}
	m := q.Manage
	if q.bad != nil {
		return bad()
	}
	for _, k := range []string{"discard", "children"} {
		if _, ok := q.keys[k]; ok {
			return &refusal.Refusal{Why: "--discard and --children are the lead's (never manageable)", Step: ask}
		}
	}
	if dry {
		return &refusal.Refusal{Why: "a seat cannot dry-run " + cmp.Or(string(m.Verb), string(q.Kind)), Step: ask}
	}
	id, target := m.TaskSeat()
	// A task never descends from its own seat, so only its lead retires one of its seats.
	own := ""
	if m.Verb == layout.VerbStop && m.Seat != "" && id == t.ID {
		own = ", and only the lead retires a seat of task " + id
	}
	_, err := os.Lstat(e.Home.Tasks(id))
	exists := !errors.Is(err, fs.ErrNotExist)
	switch {
	case !slices.Contains(r.CanManage, m.Verb):
		return &refusal.Refusal{Why: fmt.Sprintf("role %s may not manage %stask %s%s", role, strings.TrimPrefix(string(m.Verb)+" on ", " on "), id, own)}
	case m.Verb != layout.VerbRestart && (m.Fresh || m.Harness != ""), m.Verb != layout.VerbStop && m.Seat != "":
		return &refusal.Refusal{Why: "flags are closed: restart takes fresh and harness, stop takes seat"}
	case (m.Verb == layout.VerbRestart) != (target != ""):
		return &refusal.Refusal{Why: "restart names <id>/<seat>", Step: "review and stop name <id>"}
	// A stop of a stopped task goes on to Stop, which answers it as the lead's stop does and
	// checks descent against its record.
	case !exists && m.Verb != layout.VerbStop:
		return &refusal.Refusal{Why: cmp.Or(stoppedWhy(e, id), fmt.Sprintf("task %s does not exist", id))}
	case exists && !descends(e, id, t.tag(seat)):
		return &refusal.Refusal{Why: fmt.Sprintf("task %s does not descend from %s%s", id, t.tag(seat), own)}
	}
	return nil
}

// plainArg is a request field the lead's command quotes as is.
var plainArg = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,63}$`) })

// LeadCommand is the lead's own command for valid request q of a seat of a task in project,
// with TEXT in place of its text, which reaches only a brief; "" when a field is not a plain
// word. A start names the project, which the seat's start takes from its task.
func (q Request) LeadCommand(project string) string {
	cmd, plain, text := "munsu", true, false
	arg := func(flag, v string) {
		if v == "" {
			return
		}
		if flag != "" {
			cmd += " " + flag
		}
		cmd += " " + v
		plain = plain && plainArg().MatchString(v)
	}
	switch q.Kind {
	case RequestSpawn:
		s := q.Spawn
		cmd += " spawn"
		arg("", s.ID)
		arg("", s.Role)
		text = s.Text != ""
	case RequestStart:
		s := q.Start
		cmd += " start"
		arg("", s.ID)
		arg("--layout", s.Layout)
		arg("--project", cmp.Or(s.Project, project))
		arg("--harness", s.Harness)
		text = s.Text != "" || s.BriefGiven
	case RequestPlan:
		return ""
	case RequestManage:
		m := q.Manage
		arg("", string(m.Verb))
		arg("", m.Target)
		if m.Fresh {
			cmd += " --fresh"
		}
		arg("--harness", m.Harness)
		arg("--seat", m.Seat)
	}
	if !plain {
		return ""
	}
	if text {
		cmd += " -m TEXT, TEXT being the request's text"
	}
	return cmd
}
