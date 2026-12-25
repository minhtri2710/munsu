package task

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/refusal"
)

// Agent is the harnesses, none while the role leaves it to the start, model and effort of a role.
type Agent struct {
	Harness config.Names `yaml:"harness,omitempty" json:"harness,omitempty"`
	Model   string       `yaml:"model,omitempty" json:"model,omitempty"`
	Effort  string       `yaml:"effort,omitempty" json:"effort,omitempty"`
}

func (a Agent) String() string {
	return strings.Join(slices.DeleteFunc([]string{cmp.Or(strings.Join(a.Harness, " or "), "the harness of the start"), a.Model, a.Effort}, func(s string) bool { return s == "" }), " ")
}

// Agents is the Agent of each write role of a layout. A plan's step holds those the Human was
// shown, and starts with no others; nil, as in any other start, compares nothing.
type Agents map[string]Agent

// IsZero keeps the Agents of a layout with no write role in a file, apart from nil.
func (a Agents) IsZero() bool { return a == nil }

// StepAgents is the write roles' agents o would start now, or why they are not those of o.Agents.
func (o StartOpts) StepAgents(e Env) (Agents, error) {
	l, err := o.newLayout(e)
	if err != nil {
		return nil, err
	}
	if l, err = o.applied(e, l); err != nil {
		return nil, err
	}
	return agentsOf(l), nil
}

func agentsOf(l *layout.Layout) Agents {
	out := Agents{}
	for name, r := range l.Roles {
		if r.Access == layout.AccessWrite {
			out[name] = Agent{Harness: slices.Clone(r.Harness), Model: r.Model, Effort: r.Effort}
		}
	}
	return out
}

// hold refuses l, or err in its place, where it does not run the agents of a.
func (a Agents) hold(l *layout.Layout, err error) error {
	var why []string
	if r := (*refusal.Refusal)(nil); errors.As(err, &r) {
		why = append(why, r.Why)
	} else if err != nil {
		return err
	} else {
		now := agentsOf(l)
		all := maps.Clone(now)
		maps.Copy(all, a)
		say := func(as Agents, role string) string {
			if g, ok := as[role]; ok {
				return g.String()
			}
			return "no such write role"
		}
		for _, role := range slices.Sorted(maps.Keys(all)) {
			if was, is := say(a, role), say(now, role); was != is {
				why = append(why, fmt.Sprintf("role %s of layout %s was approved as %s and is now %s", role, l.Name, was, is))
			}
		}
	}
	if len(why) == 0 {
		return nil
	}
	return &refusal.Refusal{Why: "the plan's agents changed: " + strings.Join(why, "; "), Step: "put the settings in config.yaml or the layout back and start or retry it again, or propose a new plan"}
}
