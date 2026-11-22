package formula

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

const (
	pending = "pending"
	running = "running"
	done    = "done"
	failed  = "failed"
	blocked = "blocked"
)

var runRE = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

type Run struct {
	ID      string    `yaml:"id" json:"id"`
	Formula string    `yaml:"formula" json:"formula"`
	Project string    `yaml:"project" json:"project"`
	Steps   []RunStep `yaml:"steps" json:"steps"`
}

type RunStep struct {
	ID      string   `yaml:"id" json:"id"`
	Needs   []string `yaml:"needs,omitempty" json:"needs,omitempty"`
	Layout  string   `yaml:"layout,omitempty" json:"layout,omitempty"`
	Harness string   `yaml:"harness,omitempty" json:"-"`
	Brief   string   `yaml:"brief" json:"-"`
	Task    string   `yaml:"task" json:"task"`
	UUID    string   `yaml:"uuid" json:"-"`
	State   string   `yaml:"state" json:"state"`
	Error   string   `yaml:"error,omitempty" json:"error,omitempty"`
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
	harnesses := make(map[string]string)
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
		r.Steps = append(r.Steps, RunStep{ID: s.ID, Needs: s.Needs, Layout: s.Layout, Harness: h, Brief: s.Brief,
			Task: prefix + "." + strconv.Itoa(i+1), UUID: task.NewUUID(), State: pending})
	}
	if err := os.MkdirAll(e.Home.FormulaRuns(), 0o700); err != nil {
		return nil, err
	}
	dir := e.Home.FormulaRuns(id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	if err := r.save(e.Home); err != nil {
		os.Remove(dir)
		return nil, err
	}
	return r, nil
}

func ReadRun(h store.Home, id string) (*Run, error) {
	if !runRE.MatchString(id) {
		return nil, fmt.Errorf("invalid formula run ID %q; use the ID printed by munsu formula run", id)
	}
	var r Run
	if err := store.ReadYAML(h.FormulaRuns(id, "run.yaml"), 32<<20, &r); err != nil {
		return nil, err
	}
	if r.ID != id {
		return nil, fmt.Errorf("formula run %s holds run %s", id, r.ID)
	}
	return &r, nil
}

func (r *Run) save(h store.Home) error {
	return store.WriteYAML(h.FormulaRuns(r.ID, "run.yaml"), r)
}

func (r *Run) State() string {
	bad := false
	for _, s := range r.Steps {
		switch s.State {
		case pending, running:
			return running
		case blocked, failed:
			bad = true
		}
	}
	if bad {
		return failed
	}
	return done
}

func Poll(ctx context.Context, e task.Env, log func(string)) {
	entries, err := readDir(e.Home.FormulaRuns())
	if err != nil {
		log(err.Error())
		return
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		if !entry.IsDir() || !runRE.MatchString(entry.Name()) {
			continue
		}
		r, err := ReadRun(e.Home, entry.Name())
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err == nil && r.State() == running:
			err = r.advance(ctx, e)
		}
		if err != nil {
			log(fmt.Sprintf("formula run %s: %v", entry.Name(), err))
		}
	}
}

func (r *Run) advance(ctx context.Context, e task.Env) error {
	byID := make(map[string]*RunStep, len(r.Steps))
	for i := range r.Steps {
		s := &r.Steps[i]
		byID[s.ID] = s
	}
	for i := range r.Steps {
		if ctx.Err() != nil {
			return nil
		}
		s := &r.Steps[i]
		switch s.State {
		case pending:
			ready := true
			for _, need := range s.Needs {
				n := byID[need]
				if n == nil {
					return fmt.Errorf("step %q needs missing step %q in run record", s.ID, need)
				}
				switch n.State {
				case failed, blocked:
					s.State, s.Error = blocked, "dependency "+need+" did not complete"
				case done:
				default:
					ready = false
				}
				if s.State == blocked {
					break
				}
			}
			if s.State == pending && ready {
				s.sync(ctx, e, r.Project)
			}
			if s.State == pending {
				continue
			}
		case running:
			s.sync(ctx, e, r.Project)
			if s.State == running {
				continue
			}
		default:
			continue
		}
		if err := r.save(e.Home); err != nil {
			return err
		}
	}
	return nil
}

func (s *RunStep) sync(ctx context.Context, e task.Env, project string) {
	// Dispatch writes the live record before removing the queue entry, so check the queue first.
	failure, queued, queueErr := task.QueuedAs(e.Home, s.Task, s.UUID)
	if queued {
		s.State, s.Error = running, ""
		if failure != "" {
			s.State, s.Error = failed, failure
		}
		return
	}
	t, err := task.Load(e, s.Task)
	if err == nil && t.UUID == s.UUID {
		s.State = running
		return
	}
	record, recordErr := task.StoppedAs(e, s.Task, s.UUID)
	switch {
	case recordErr != nil:
		s.State, s.Error = failed, recordErr.Error()
	case record != nil && record.Reason == task.StopCommand:
		s.State, s.Error = running, ""
		if record.StopApplied() {
			s.State = done
		}
	case record != nil:
		s.State, s.Error = failed, "task ended without a normal munsu stop: "+record.Why
	case err == nil:
		s.State, s.Error = failed, "task ID is occupied by a different task"
	case !errors.As(err, new(*store.NoTask)):
		s.State, s.Error = failed, err.Error()
	case queueErr != nil:
		return
	case s.State == running:
		s.State, s.Error = failed, "task disappeared without a stop record"
	case ctx.Err() == nil:
		t, err := task.Start(ctx, e, task.StartOpts{ID: s.Task, UUID: s.UUID, Project: project, Layout: s.Layout, Harness: s.Harness, Brief: s.Brief, BriefGiven: true})
		switch {
		case t != nil:
			s.State = running
			if err != nil {
				s.Error = err.Error()
			}
		case err != nil && ctx.Err() == nil:
			s.State, s.Error = failed, err.Error()
		}
	}
}
