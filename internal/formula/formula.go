package formula

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/minhtri2710/munsu/internal/store"
)

const (
	maxSteps = 999
	// maxFile bounds a formula file, read or written.
	maxFile = 1 << 20
)

var (
	nameRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`) })
	varRE  = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`) })
)

type Definition struct {
	Digest string              `yaml:"-" json:"-"`
	Name   string              `yaml:"name" json:"name"`
	Plan   *Plan               `yaml:"plan,omitempty" json:"plan,omitempty"`
	Vars   map[string]Variable `yaml:"vars,omitempty" json:"vars,omitempty"`
	Steps  []Step              `yaml:"steps" json:"steps"`
}

// Plan marks a definition an agent or the lead proposed for one run in Project. munsu writes it,
// and no save but SavePlan adds, changes or removes it. ID is the only run ID the plan may have.
type Plan struct {
	ID      string `yaml:"id" json:"id"`
	Project string `yaml:"project" json:"project"`
	// Goal is checked here for size only: whoever takes it from a seat refuses its control and
	// invisible characters, and whoever draws it strips them.
	Goal string `yaml:"goal" json:"goal"`
	// By is the seat that proposed it, nil for the lead.
	By *Supervisor `yaml:"by,omitempty" json:"by,omitempty"`
}

// Supervisor is the seat of one run of a task that proposes plans.
type Supervisor struct {
	Task string `yaml:"task" json:"task"`
	UUID string `yaml:"uuid" json:"uuid"`
	Seat string `yaml:"seat" json:"seat"`
}

const maxGoal = 2 << 10

func (p *Plan) validate() error {
	switch {
	case !ValidRunID(p.ID):
		return fmt.Errorf("plan has id %q, which is no run ID", p.ID)
	case p.Project == "":
		return errors.New("plan names no project")
	case strings.TrimSpace(p.Goal) == "" || len(p.Goal) > maxGoal:
		return fmt.Errorf("plan needs a goal of at most %d bytes", maxGoal)
	case p.By != nil && (p.By.Task == "" || p.By.UUID == "" || p.By.Seat == ""):
		return errors.New("plan names an incomplete seat")
	}
	return nil
}

// same is whether p and q are one plan, whatever their goals.
func (p *Plan) same(q *Plan) bool {
	return p.ID == q.ID && p.Project == q.Project && p.By.same(q.By)
}

func (s *Supervisor) same(o *Supervisor) bool {
	return s == o || s != nil && o != nil && *s == *o
}

type Variable struct {
	Default *string `yaml:"default,omitempty" json:"default,omitempty"`
}

// Step is one node of a formula graph. A task step runs a brief as a queued task, which counts
// as done only once munsu stop ended it normally and its stop applied. A check, review or
// approval step is a gate on the hand-in of the task step Of names: its outcome is typed, and a
// step consumes it through When, never through text or elapsed time.
type Step struct {
	ID      string   `yaml:"id" json:"id"`
	Trigger bool     `yaml:"trigger,omitempty" json:"trigger,omitempty"`
	Kind    Kind     `yaml:"kind,omitempty" json:"kind,omitempty"`
	Needs   []string `yaml:"needs,omitempty" json:"needs,omitempty"`
	Join    Join     `yaml:"join,omitempty" json:"join,omitempty"`
	When    *When    `yaml:"when,omitempty" json:"when,omitempty"`
	Of      string   `yaml:"of,omitempty" json:"of,omitempty"`
	// Retry is how many more attempts of a task step the watcher makes on its own after one
	// failed for good: its launch failed, or it stopped other than with munsu stop. An attempt
	// whose end is unknown, or that was cancelled, is never repeated on its own.
	Retry int `yaml:"retry,omitempty" json:"retry,omitempty"`
	// Repair is how often the watcher restarts a task step's headless writer on a commit its
	// triggered checks or review fail, counted over all its attempts; 0 is never.
	Repair int    `yaml:"repair,omitempty" json:"repair,omitempty"`
	Layout string `yaml:"layout,omitempty" json:"layout,omitempty"`
	// Profile is the profile of config.yaml a task step's write roles run as.
	Profile string `yaml:"profile,omitempty" json:"profile,omitempty"`
	Brief   string `yaml:"brief,omitempty" json:"brief,omitempty"`
}

// Kind is what a step does; "" is a task.
type Kind string

const (
	KindTask     Kind = "task"
	KindCheck    Kind = "check"
	KindReview   Kind = "review"
	KindApproval Kind = "approval"
)

// Outcome is how a gate step ended.
type Outcome string

const (
	OutcomePass     Outcome = "pass"
	OutcomeFail     Outcome = "fail"
	OutcomeApproved Outcome = "approved"
	OutcomeRejected Outcome = "rejected"
)

// outcomes are each gate kind's outcomes, the one that lets an unconditioned step on first.
var outcomes = map[Kind][]Outcome{
	KindCheck:    {OutcomePass, OutcomeFail},
	KindReview:   {OutcomePass, OutcomeFail},
	KindApproval: {OutcomeApproved, OutcomeRejected},
}

func (k Kind) gate() bool { _, ok := outcomes[k]; return ok }

// Join is how a step with several needs settles: all runs it only when every need ran, any
// when at least one ran and the rest were skipped. Either way a failed need blocks it.
type Join string

const (
	JoinAll Join = "all"
	JoinAny Join = "any"
)

// When runs a step only if the gate step Step, one of its needs, ended with Outcome; otherwise
// the step is skipped.
type When struct {
	Step    string  `yaml:"step" json:"step"`
	Outcome Outcome `yaml:"outcome" json:"outcome"`
}

func (s Step) kind() Kind { return cmp.Or(s.Kind, KindTask) }

func List(h store.Home) ([]string, error) {
	entries, err := readDir(h.Formulas())
	names := []string{}
	for _, entry := range entries {
		if n, ok := strings.CutSuffix(entry.Name(), ".yaml"); ok && entry.Type().IsRegular() && nameRE().MatchString(n) {
			names = append(names, n)
		}
	}
	return names, err
}

func Load(h store.Home, name string) (Definition, error) {
	d, invalid, err := Open(h, name)
	return d, cmp.Or(err, invalid)
}

// Open reads formula name for editing. A file that reads as a definition but fails what Load
// checks comes back with invalid saying why, named name so that a save repairs it. A file that
// does not read as a definition, an unknown field included, is err and is left to a text editor.
// The digest is of the bytes read, whatever they hold.
func Open(h store.Home, name string) (d Definition, invalid, err error) {
	if err := validName(name); err != nil {
		return d, nil, err
	}
	path := h.Formulas(name + ".yaml")
	data, err := store.ReadYAMLData(path, maxFile, &d)
	d.Digest = digestOf(data)
	if errors.Is(err, fs.ErrNotExist) {
		return d, nil, fmt.Errorf("no formula %q; create %s or run munsu formula list", name, path)
	}
	if err != nil {
		return d, nil, err
	}
	if err := d.validate(name); err != nil {
		d.Name = name
		return d, fmt.Errorf("%s: %w", path, err), nil
	}
	return d, nil, nil
}

// Check is why d could not be saved, nil if Load would accept it under its name.
func (d Definition) Check() error {
	if err := validName(d.Name); err != nil {
		return err
	}
	return d.validate(d.Name)
}

func validName(name string) error {
	if !nameRE().MatchString(name) {
		return fmt.Errorf("invalid formula name %q; use lowercase letters, digits and hyphens", name)
	}
	return nil
}

func (d Definition) validate(name string) error {
	if d.Name != name {
		return fmt.Errorf("name %q does not match filename %q", d.Name, name+".yaml")
	}
	if d.Plan != nil {
		if err := d.Plan.validate(); err != nil {
			return err
		}
	}
	sample := make(map[string]string, len(d.Vars))
	for _, key := range slices.Sorted(maps.Keys(d.Vars)) {
		if !varRE().MatchString(key) {
			return fmt.Errorf("invalid variable name %q", key)
		}
		sample[key] = "value"
	}
	if err := validateGraph(d.Steps); err != nil {
		return err
	}
	for _, st := range d.Steps {
		if st.kind() == KindTask {
			if _, err := st.render(sample); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateGraph checks every reference, field and type of steps, and that no step waits on itself,
// before anything runs; a run's frozen steps are checked again each time it is read.
func validateGraph(steps []Step) error {
	if len(steps) == 0 || len(steps) > maxSteps {
		return fmt.Errorf("define 1 to %d steps", maxSteps)
	}
	byID := make(map[string]Step, len(steps))
	for _, s := range steps {
		if !nameRE().MatchString(s.ID) {
			return fmt.Errorf("invalid step id %q; use lowercase letters, digits and hyphens", s.ID)
		}
		if _, ok := byID[s.ID]; ok {
			return fmt.Errorf("duplicate step %q", s.ID)
		}
		byID[s.ID] = s
	}
	for _, s := range steps {
		k := s.kind()
		switch {
		case k != KindTask && !k.gate():
			return fmt.Errorf("step %q has kind %q; use task, check, review or approval", s.ID, s.Kind)
		case s.Trigger && k != KindCheck && k != KindReview:
			return fmt.Errorf("step %q: trigger is only for check or review", s.ID)
		case k == KindTask && s.Of != "":
			return fmt.Errorf("task step %q takes no of; only a check, review or approval step does", s.ID)
		case k != KindTask && (s.Brief != "" || s.Layout != "" || s.Profile != ""):
			return fmt.Errorf("%s step %q takes no brief, layout or profile; it gates the hand-in of its of step", k, s.ID)
		case s.Profile != "" && !nameRE().MatchString(s.Profile):
			return fmt.Errorf("step %q has invalid profile %q; use the name of a profile in config.yaml", s.ID, s.Profile)
		case k != KindTask && s.Of == "":
			return fmt.Errorf("%s step %q needs of: the task step whose hand-in it gates", k, s.ID)
		case s.Retry < 0 || s.Retry >= maxAttempts:
			return fmt.Errorf("step %q has retry %d; use 0 to %d", s.ID, s.Retry, maxAttempts-1)
		case k != KindTask && s.Retry != 0:
			return fmt.Errorf("%s step %q takes no retry", k, s.ID)
		case s.Repair < 0 || s.Repair > maxRepairs:
			return fmt.Errorf("step %q has repair %d; use 0 to %d", s.ID, s.Repair, maxRepairs)
		case k != KindTask && s.Repair != 0:
			return fmt.Errorf("%s step %q takes no repair; set it on the task step it gates", k, s.ID)
		case s.Join != "" && s.Join != JoinAll && s.Join != JoinAny:
			return fmt.Errorf("step %q has join %q; use all or any", s.ID, s.Join)
		case s.Join == JoinAny && len(s.Needs) < 2:
			return fmt.Errorf("step %q joins any of fewer than 2 needs", s.ID)
		}
		if s.Of != "" {
			if o, ok := byID[s.Of]; !ok {
				return fmt.Errorf("step %q gates unknown step %q", s.ID, s.Of)
			} else if o.kind() != KindTask {
				return fmt.Errorf("step %q gates %s step %q; of names a task step", s.ID, o.kind(), s.Of)
			}
		}
		for i, id := range s.Needs {
			if slices.Contains(s.Needs[:i], id) {
				return fmt.Errorf("step %q needs %q twice", s.ID, id)
			}
			if _, ok := byID[id]; !ok {
				return fmt.Errorf("step %q needs unknown step %q", s.ID, id)
			}
		}
		if w := s.When; w != nil {
			c, ok := byID[w.Step]
			switch {
			case !slices.Contains(s.Needs, w.Step):
				return fmt.Errorf("step %q branches on %q, which is not one of its needs", s.ID, w.Step)
			case !ok || !c.kind().gate():
				return fmt.Errorf("step %q branches on task step %q; branch on a check, review or approval step", s.ID, w.Step)
			case !slices.Contains(outcomes[c.kind()], w.Outcome):
				o := outcomes[c.kind()]
				return fmt.Errorf("step %q branches on outcome %q of %s step %q; use %s or %s", s.ID, w.Outcome, c.kind(), w.Step, o[0], o[1])
			}
		}
	}
	for _, s := range steps {
		if s.Repair > 0 {
			if err := validateRepair(steps, s); err != nil {
				return err
			}
		}
	}
	// A step after a task step, or after a gate it passed, starts once that step is merged, which waits
	// on all its gates; merged+id stands for that. A gate itself waits for the hand-in alone.
	const merged = "+"
	waits := func(at string) (out []string) {
		if id, ok := strings.CutPrefix(at, merged); ok {
			out = append(out, id)
			for _, g := range steps {
				if g.Of == id {
					out = append(out, g.ID)
				}
			}
			return out
		}
		s := byID[at]
		for _, id := range s.Needs {
			n := byID[id]
			if n.kind() == KindTask {
				out = append(out, merged+id)
				continue
			}
			out = append(out, id)
			if s.buildsOn(n, func(id string) Step { return byID[id] }) {
				out = append(out, merged+n.Of)
			}
		}
		if s.Of != "" {
			out = append(out, s.Of)
		}
		return out
	}
	onPath, done := map[string]bool{}, map[string]bool{}
	var visit func(string) error
	visit = func(at string) error {
		if onPath[at] {
			return fmt.Errorf("dependency cycle at step %q; a gate cannot wait on a step that needs the step it gates", strings.TrimPrefix(at, merged))
		}
		if done[at] {
			return nil
		}
		onPath[at] = true
		for _, next := range waits(at) {
			if err := visit(next); err != nil {
				return err
			}
		}
		delete(onPath, at)
		done[at] = true
		return nil
	}
	for _, s := range steps {
		if err := visit(s.ID); err != nil {
			return err
		}
		if err := s.rests(func(id string) Step { return byID[id] }); err != nil {
			return err
		}
	}
	return nil
}

// edges are the steps s waits on: its needs, and the task step it gates.
func (s Step) edges() []string {
	if s.Of == "" || slices.Contains(s.Needs, s.Of) {
		return s.Needs
	}
	return append(slices.Clip(s.Needs), s.Of)
}

func (d Definition) render(assignments []string, requireNonEmpty bool) ([]Step, error) {
	values := make(map[string]string, len(d.Vars))
	for _, assignment := range assignments {
		key, value, ok := strings.Cut(assignment, "=")
		if !ok || key == "" {
			return nil, fmt.Errorf("invalid --var %q; use name=value", assignment)
		}
		if _, ok := d.Vars[key]; !ok {
			return nil, fmt.Errorf("unknown variable %q", key)
		}
		if _, ok := values[key]; ok {
			return nil, fmt.Errorf("variable %q was set twice", key)
		}
		values[key] = value
	}
	for _, key := range slices.Sorted(maps.Keys(d.Vars)) {
		value, set := values[key]
		v := d.Vars[key]
		if set && (!requireNonEmpty || value != "" || v.Default != nil) {
			continue
		}
		if v.Default == nil {
			return nil, fmt.Errorf("missing variable %q; pass --var %s=VALUE", key, key)
		}
		values[key] = *v.Default
	}
	steps := make([]Step, 0, len(d.Steps))
	for _, s := range d.Steps {
		if s.kind() != KindTask {
			steps = append(steps, s)
			continue
		}
		resolved, err := s.render(values)
		if err != nil {
			return nil, err
		}
		steps = append(steps, resolved)
	}
	return steps, nil
}

func (s Step) render(values map[string]string) (Step, error) {
	var err error
	s.Layout, err = expand(s.Layout, values)
	if err != nil {
		return s, fmt.Errorf("step %q layout: %w", s.ID, err)
	}
	s.Brief, err = expand(s.Brief, values)
	if err != nil {
		return s, fmt.Errorf("step %q brief: %w", s.ID, err)
	}
	if strings.TrimSpace(s.Brief) == "" {
		return s, fmt.Errorf("step %q has an empty brief", s.ID)
	}
	return s, nil
}

func expand(src string, values map[string]string) (string, error) {
	var out strings.Builder
	for {
		before, expr, ok := strings.Cut(src, "${")
		out.WriteString(before)
		if !ok {
			return out.String(), nil
		}
		key, rest, ok := strings.Cut(expr, "}")
		if !ok || !varRE().MatchString(key) {
			return "", fmt.Errorf("invalid variable reference; use ${name}")
		}
		v, ok := values[key]
		if !ok {
			return "", fmt.Errorf("unknown variable %q", key)
		}
		out.WriteString(v)
		src = rest
	}
}

func readDir(dir string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return entries, err
}
