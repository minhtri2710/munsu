// Package plan turns steps an agent or the lead proposes into a plan: a formula file with a plan
// block, which the Human reads, approves once and runs as any formula.
package plan

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

const (
	// MaxText bounds the steps a caller proposes.
	MaxText  = 64 << 10
	maxBrief = 16 << 10
	maxSteps = 16
	// maxOpen is how many plans of one project may wait for their run.
	maxOpen = 20
	// maxFiles bounds the plan files a write reads to count them.
	maxFiles = 200
)

// Request is one write of a plan: a new one, or with Name and Digest a revision of that plan as
// it was read.
type Request struct {
	// ID is the caller's id for this write, a run ID. A new plan takes it as its only run ID, so
	// the same request written twice is one plan.
	ID            string
	Project, Goal string
	// Text is YAML holding only steps: [{id, needs, brief, layout, profile}].
	Text         []byte
	Name, Digest string
}

func refuse(step, why string, args ...any) error {
	return &refusal.Refusal{Why: fmt.Sprintf(why, args...), Step: step}
}

// shown refuses text of field that holds a character its reader would not see.
func shown(field, text string) error {
	if r, ok := esc.Hidden(text); ok {
		return refuse("retype it without that character", "%s holds %U, a control or invisible character", field, r)
	}
	return nil
}

// Parse reads the steps of text for project: task steps only, each with a layout a run of the
// project accepts, written by name, and a profile config.yaml holds. It refuses what it does
// not take and strips nothing.
func Parse(e task.Env, project string, text []byte) ([]formula.Step, error) {
	const form = "send only steps: [{id, needs, brief, layout, profile}]"
	if len(text) > MaxText {
		return nil, refuse("shorten the briefs", "the steps are %d bytes, over the %d a plan may hold", len(text), MaxText)
	}
	dec := yaml.NewDecoder(bytes.NewReader(text))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return nil, refuse(form, "the steps are not YAML: %v", err)
	}
	if n := shared(&doc); n != nil {
		return nil, refuse("write each value out where it is used", "line %d uses a YAML anchor, alias or merge key", n.Line)
	}
	var in struct {
		Steps []struct {
			ID      string   `yaml:"id"`
			Needs   []string `yaml:"needs"`
			Brief   string   `yaml:"brief"`
			Layout  string   `yaml:"layout"`
			Profile string   `yaml:"profile"`
		} `yaml:"steps"`
	}
	if err := store.DecodeYAML(text, &in); err != nil {
		return nil, refuse(form, "the steps do not read as a plan: %v", err)
	}
	if len(in.Steps) == 0 || len(in.Steps) > maxSteps {
		return nil, refuse("merge steps that one writer can do", "a plan has 1 to %d steps, not %d", maxSteps, len(in.Steps))
	}
	if err := shown("the steps' text", string(text)); err != nil {
		return nil, err
	}
	steps := make([]formula.Step, len(in.Steps))
	offered := map[string]error{}
	for i, s := range in.Steps {
		at := fmt.Sprintf("step %q", s.ID)
		for _, f := range [][2]string{{"id", s.ID}, {"needs", strings.Join(s.Needs, "\n")}, {"brief", s.Brief}, {"layout", s.Layout}, {"profile", s.Profile}} {
			if err := shown(at+": "+f[0], f[1]); err != nil {
				return nil, err
			}
			if strings.Contains(f[1], "${") {
				return nil, refuse("write the value out", "%s: %s holds ${, and a plan has no variables", at, f[0])
			}
		}
		if len(s.Brief) > maxBrief {
			return nil, refuse("shorten it, or split the step", "%s: its brief is %d bytes, over %d", at, len(s.Brief), maxBrief)
		}
		name := cmp.Or(s.Layout, e.Config.Layout(project))
		err, ok := offered[name]
		if !ok {
			err = offers(e, project, name)
			offered[name] = err
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", at, err)
		}
		if _, ok := e.Config.Profiles[s.Profile]; s.Profile != "" && !ok {
			return nil, refuse("name one of "+strings.Join(slices.Sorted(maps.Keys(e.Config.Profiles)), ", ")+", or none", "%s: no profile %q in config.yaml", at, s.Profile)
		}
		steps[i] = formula.Step{ID: s.ID, Needs: s.Needs, Brief: s.Brief, Layout: name, Profile: s.Profile}
	}
	if err := (formula.Definition{Name: "plan", Steps: steps}).Check(); err != nil {
		return nil, refuse("fix the steps and send them again", "%v", err)
	}
	return steps, nil
}

// shared is the first node of n that is an anchor, an alias or a merge key.
func shared(n *yaml.Node) *yaml.Node {
	if n.Kind == yaml.AliasNode || n.Anchor != "" || n.Tag == "!!merge" {
		return n
	}
	for _, c := range n.Content {
		if s := shared(c); s != nil {
			return s
		}
	}
	return nil
}

// offers is why a plan's step cannot name layout name in project: a run refuses it, or it
// reviews only on demand, and a plan has no gate that would ask.
func offers(e task.Env, project, name string) error {
	l, err := task.RunLayout(e, project, name)
	if err == nil && !l.ReviewOnDemand {
		return nil
	}
	var ok []string
	names, _ := layout.Layouts.List(e.Home.Layouts())
	for _, n := range names {
		if l, err := task.RunLayout(e, project, n); err == nil && !l.ReviewOnDemand {
			ok = append(ok, n)
		}
	}
	step := "name one of " + strings.Join(ok, ", ")
	if len(ok) == 0 {
		step = "no layout fits; ask the Human"
	}
	if r := (*refusal.Refusal)(nil); errors.As(err, &r) {
		return refuse(step, "%s", r.Why)
	} else if err != nil {
		return refusal.Lead("", err, step)
	}
	return refuse(step, "layout %s reviews only when asked, and a plan's step has nobody to ask", name)
}

// Write saves r as a plan and returns it as stored, with its name and digest. A write that was
// already made returns the stored plan, so a replayed request gets its first answer. A plan the
// agent of a chat writes is a proposal in that chat too.
func Write(e task.Env, r Request) (formula.Definition, error) {
	d, err := write(e, r)
	if err == nil && e.Chat != "" {
		if err := propose(e.Home, e.Chat, d); err != nil {
			return d, fmt.Errorf("plan %s is written, but its chat cannot show it: %w", d.Name, err)
		}
	}
	return d, err
}

func write(e task.Env, r Request) (formula.Definition, error) {
	var none formula.Definition
	if err := shown("the goal", r.Goal); err != nil {
		return none, err
	}
	steps, err := Parse(e, r.Project, r.Text)
	if err != nil {
		return none, err
	}
	d := formula.Definition{Steps: steps, Plan: &formula.Plan{ID: r.ID, Project: r.Project, Goal: r.Goal}}
	if r.Name == "" {
		if !formula.ValidRunID(r.ID) || len(r.ID) < 8 {
			return none, fmt.Errorf("plan write has id %q, which is no run ID", r.ID)
		}
		d.Name = nameOf(r.ID)
		if err := room(e, r.Project, d.Name); err != nil {
			return none, err
		}
	} else {
		old, err := formula.Load(e.Home, r.Name)
		if err != nil {
			return none, err
		}
		if err := revises(old, r); err != nil {
			return none, err
		}
		d.Name, d.Plan.ID = old.Name, old.Plan.ID
	}
	digest, err := formula.SavePlan(e.Home, d, r.Digest)
	if errors.Is(err, formula.ErrExists) || errors.Is(err, formula.ErrStale) {
		if was, lerr := formula.Load(e.Home, d.Name); lerr == nil && same(was, d) {
			return was, nil
		}
	}
	if err != nil {
		return none, err
	}
	d.Digest = digest
	return d, nil
}

// nameOf is the name of a new plan whose run is id.
func nameOf(id string) string {
	return "plan-" + strings.ToLower(strings.ReplaceAll(id, "-", ""))[:8]
}

// Of is the plan whose only run is id, as its file holds it now, and fs.ErrNotExist when there is none.
func Of(h store.Home, id string) (formula.Definition, error) {
	if !formula.ValidRunID(id) || len(id) < 8 {
		return formula.Definition{}, fs.ErrNotExist
	}
	if _, err := os.Lstat(h.Formulas(nameOf(id) + ".yaml")); err != nil {
		return formula.Definition{}, err
	}
	d, err := formula.Load(h, nameOf(id))
	if err == nil && (d.Plan == nil || d.Plan.ID != id) {
		err = fs.ErrNotExist
	}
	return d, err
}

func same(a, b formula.Definition) bool {
	x, xerr := formula.Encode(a)
	y, yerr := formula.Encode(b)
	return xerr == nil && yerr == nil && bytes.Equal(x, y)
}

// revises refuses r as a revision of old: another project's plan, or one whose steps
// hold what a write of steps would drop.
func revises(old formula.Definition, r Request) error {
	switch p := old.Plan; {
	case p == nil:
		return refuse("propose the steps as a new plan", "formula %s is no plan", old.Name)
	case p.Project != r.Project:
		return refuse("propose a plan for this project", "plan %s is for project %s, not %s", old.Name, p.Project, r.Project)
	case r.Digest == "":
		return refuse("read it again and send its digest", "a revision of plan %s names the digest it was read at", old.Name)
	}
	for _, s := range old.Steps {
		if kept := (formula.Step{ID: s.ID, Needs: s.Needs, Brief: s.Brief, Layout: s.Layout, Profile: s.Profile}); !equal(s, kept) {
			return refuse("edit it in the workflow editor, or propose a new plan", "step %q of plan %s holds fields the Human set, which a write of steps would drop", s.ID, old.Name)
		}
	}
	return nil
}

func equal(a, b formula.Step) bool {
	return same(formula.Definition{Steps: []formula.Step{a}}, formula.Definition{Steps: []formula.Step{b}})
}

// room refuses a new plan name for project while maxOpen of its plans wait for their run. A plan
// file that does not load counts, and past maxFiles plan files none is added. It keeps the
// formulas directory from filling up and guards nothing else: no lock is held from the count to
// the save, so writes at the same moment can pass maxOpen by as many as they are.
func room(e task.Env, project, name string) error {
	names, err := formula.List(e.Home)
	if err != nil {
		return err
	}
	names = slices.DeleteFunc(names, func(n string) bool { return !strings.HasPrefix(n, "plan-") || n == name })
	if len(names) > maxFiles {
		return refuse("remove plan files that are no longer needed from "+e.Home.Formulas(), "%d plan files, over the %d a write reads", len(names), maxFiles)
	}
	open := 0
	for _, n := range names {
		d, err := formula.Load(e.Home, n)
		if err != nil {
			open++
		} else if d.Plan != nil && d.Plan.Project == project {
			// A plan's run is its record under the plan's id, as formula's saves read it.
			if _, err := os.Lstat(e.Home.FormulaRuns(d.Plan.ID, "run.yaml")); err != nil {
				open++
			}
		}
	}
	if open >= maxOpen {
		return refuse("run one, or remove one that is no longer wanted from "+e.Home.Formulas(), "project %s has %d plans that have not run, the most it may hold", project, open)
	}
	return nil
}
