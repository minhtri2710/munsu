package formula

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

var runRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`) })

type Run struct {
	ID      string    `yaml:"id" json:"id"`
	Formula string    `yaml:"formula" json:"formula"`
	Project string    `yaml:"project" json:"project"`
	Steps   []RunStep `yaml:"steps" json:"steps"`
}

type RunStep struct {
	ID     string          `yaml:"id" json:"id"`
	Needs  []string        `yaml:"needs,omitempty" json:"needs,omitempty"`
	Layout string          `yaml:"layout,omitempty" json:"layout,omitempty"`
	Task   string          `yaml:"task" json:"task"`
	UUID   string          `yaml:"uuid" json:"-"`
	State  task.QueueState `yaml:"-" json:"state"`
	Error  string          `yaml:"-" json:"error,omitempty"`
}

func Instantiate(e task.Env, name string, assignments []string, opts task.StartOpts) (*Run, error) {
	d, err := Load(e.Home, name)
	if err != nil {
		return nil, err
	}
	steps, err := d.render(assignments)
	if err != nil {
		return nil, err
	}
	if p, ok := e.Config.Projects[opts.Project]; !ok || p.Path == "" {
		return nil, fmt.Errorf("no project %q in config.yaml; pass --project with a project munsu init recorded", opts.Project)
	}
	id := task.NewUUID()
	r := &Run{ID: id, Formula: name, Project: opts.Project}
	prefix := strings.ReplaceAll(id, "-", "")
	ids := make(map[string]string, len(steps))
	harnesses := make(map[string]string)
	batch := make([]task.QueueTask, len(steps))
	for i, s := range steps {
		ids[s.ID] = prefix + "." + strconv.Itoa(i+1)
	}
	for i, s := range steps {
		h, ok := harnesses[s.Layout]
		if !ok {
			opts.Layout = s.Layout
			h, err = opts.ResolveLayoutHarness(e, "munsu formula run")
			if err != nil {
				return nil, fmt.Errorf("step %q: %w", s.ID, err)
			}
			harnesses[s.Layout] = h
			if h != "" {
				opts.Harness = h
			}
		}
		ref := task.TaskRef{ID: ids[s.ID], UUID: task.NewUUID()}
		batch[i] = task.QueueTask{TaskRef: ref, Brief: s.Brief, Layout: s.Layout, Harness: h}
		for _, need := range s.Needs {
			batch[i].After = append(batch[i].After, ids[need])
		}
		r.Steps = append(r.Steps, RunStep{ID: s.ID, Needs: s.Needs, Layout: s.Layout,
			Task: ref.ID, UUID: ref.UUID, State: task.QueuePending})
	}
	if err := os.MkdirAll(e.Home.FormulaRuns(), 0o700); err != nil {
		return nil, err
	}
	dir := e.Home.FormulaRuns(id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	path := e.Home.FormulaRuns(id, "run.yaml")
	if err := store.WriteYAML(path, r); err != nil {
		os.Remove(dir)
		return nil, err
	}
	if err := task.EnqueueBatch(e, r.Project, batch); err != nil {
		os.Remove(path)
		os.Remove(dir)
		return nil, err
	}
	return r, nil
}

func ReadRun(e task.Env, id string) (*Run, error) {
	if !runRE().MatchString(id) {
		return nil, fmt.Errorf("invalid formula run ID %q; use the ID printed by munsu formula run", id)
	}
	var r Run
	if err := store.ReadYAML(e.Home.FormulaRuns(id, "run.yaml"), 32<<20, &r); err != nil {
		return nil, err
	}
	if r.ID != id {
		return nil, fmt.Errorf("formula run %s holds run %s", id, r.ID)
	}
	refs := make([]task.TaskRef, len(r.Steps))
	for i, s := range r.Steps {
		refs[i] = task.TaskRef{ID: s.Task, UUID: s.UUID}
	}
	progress, err := task.QueueProgressOf(e, refs)
	if err != nil {
		return nil, err
	}
	for i, p := range progress {
		r.Steps[i].State, r.Steps[i].Error = p.State, p.Error
	}
	return &r, nil
}

func (r *Run) State() task.QueueState {
	bad := false
	for _, s := range r.Steps {
		switch s.State {
		case task.QueuePending, task.QueueRunning:
			return task.QueueRunning
		case task.QueueBlocked, task.QueueFailed:
			bad = true
		}
	}
	if bad {
		return task.QueueFailed
	}
	return task.QueueDone
}
