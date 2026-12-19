package formula

import (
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

const maxSteps = 999

var (
	nameRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`) })
	varRE  = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`) })
)

type Definition struct {
	Name  string              `yaml:"name" json:"name"`
	Vars  map[string]Variable `yaml:"vars,omitempty" json:"vars,omitempty"`
	Steps []Step              `yaml:"steps" json:"steps"`
}

type Variable struct {
	Default *string `yaml:"default,omitempty" json:"default,omitempty"`
}

type Step struct {
	ID     string   `yaml:"id" json:"id"`
	Needs  []string `yaml:"needs,omitempty" json:"needs,omitempty"`
	Layout string   `yaml:"layout,omitempty" json:"layout,omitempty"`
	Brief  string   `yaml:"brief" json:"brief"`
}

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
	var d Definition
	if !nameRE().MatchString(name) {
		return d, fmt.Errorf("invalid formula name %q; use lowercase letters, digits and hyphens", name)
	}
	path := h.Formulas(name + ".yaml")
	err := store.ReadYAML(path, 1<<20, &d)
	if errors.Is(err, fs.ErrNotExist) {
		return d, fmt.Errorf("no formula %q; create %s or run munsu formula list", name, path)
	}
	if err != nil {
		return d, err
	}
	if err := d.validate(name); err != nil {
		return d, fmt.Errorf("%s: %w", path, err)
	}
	return d, nil
}

func (d Definition) validate(name string) error {
	if d.Name != name {
		return fmt.Errorf("name %q does not match filename %q", d.Name, name+".yaml")
	}
	if len(d.Steps) == 0 || len(d.Steps) > maxSteps {
		return fmt.Errorf("define 1 to %d steps", maxSteps)
	}
	sample := make(map[string]string, len(d.Vars))
	for _, key := range slices.Sorted(maps.Keys(d.Vars)) {
		if !varRE().MatchString(key) {
			return fmt.Errorf("invalid variable name %q", key)
		}
		sample[key] = "value"
	}
	byID := make(map[string]Step, len(d.Steps))
	for _, s := range d.Steps {
		if !nameRE().MatchString(s.ID) {
			return fmt.Errorf("invalid step id %q; use lowercase letters, digits and hyphens", s.ID)
		}
		if _, ok := byID[s.ID]; ok {
			return fmt.Errorf("duplicate step %q", s.ID)
		}
		if _, err := s.render(sample); err != nil {
			return err
		}
		byID[s.ID] = s
	}
	onPath, done := map[string]bool{}, map[string]bool{}
	var visit func(Step) error
	visit = func(s Step) error {
		if onPath[s.ID] {
			return fmt.Errorf("dependency cycle at step %q", s.ID)
		}
		if done[s.ID] {
			return nil
		}
		onPath[s.ID] = true
		for _, id := range s.Needs {
			n, ok := byID[id]
			if !ok {
				return fmt.Errorf("step %q needs unknown step %q", s.ID, id)
			}
			if err := visit(n); err != nil {
				return err
			}
		}
		delete(onPath, s.ID)
		done[s.ID] = true
		return nil
	}
	for _, s := range d.Steps {
		if err := visit(s); err != nil {
			return err
		}
	}
	return nil
}

func (d Definition) render(assignments []string) ([]Step, error) {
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
		if _, ok := values[key]; ok {
			continue
		}
		v := d.Vars[key]
		if v.Default == nil {
			return nil, fmt.Errorf("missing variable %q; pass --var %s=VALUE", key, key)
		}
		values[key] = *v.Default
	}
	steps := make([]Step, 0, len(d.Steps))
	for _, s := range d.Steps {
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
