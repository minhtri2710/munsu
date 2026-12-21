package schedule

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

type Spec struct {
	Name    string `yaml:"name" json:"name"`
	Cron    string `yaml:"cron" json:"cron"`
	Project string `yaml:"project" json:"project"`
	Layout  string `yaml:"layout,omitempty" json:"layout,omitempty"`
	Harness string `yaml:"harness,omitempty" json:"harness,omitempty"`
	Brief   string `yaml:"brief" json:"brief"`
	Paused  bool   `yaml:"paused" json:"paused"`
}

type State struct {
	FirstSeen time.Time `yaml:"first_seen" json:"first_seen"`
	LastFire  time.Time `yaml:"last_fire" json:"last_fire"`
	LastTask  string    `yaml:"last_task" json:"last_task"`
	LastError string    `yaml:"last_error" json:"last_error"`
	Skipped   bool      `yaml:"skipped" json:"skipped"`
	Starting  time.Time `yaml:"starting,omitempty" json:"starting,omitempty"`
}

// Entry is one listed schedule. Error is why its spec or state does not load; such an entry has
// no next fire, and run, pause and resume refuse an unloadable spec until it is fixed or removed.
type Entry struct {
	Spec  `yaml:",inline"`
	State `yaml:",inline"`
	Next  time.Time `json:"next_fire"`
	Error string    `yaml:"-" json:"error,omitempty"`
}

func ValidateName(name string) error {
	if err := task.ValidateID(name); err != nil {
		return err
	}
	if len(name) > 26 || strings.HasSuffix(name, ".state") {
		return fmt.Errorf("invalid schedule name %q: use at most 26 characters and no .state suffix", name)
	}
	return nil
}

func (s Spec) Validate() error {
	if err := ValidateName(s.Name); err != nil {
		return err
	}
	if _, err := Parse(s.Cron); err != nil {
		return err
	}
	if s.Project == "" {
		return fmt.Errorf("schedule %s: project is required", s.Name)
	}
	if strings.TrimSpace(s.Brief) == "" {
		return fmt.Errorf("schedule %s: brief is required", s.Name)
	}
	return nil
}

func Load(h store.Home, name string) (Spec, error) {
	var s Spec
	if err := ValidateName(name); err != nil {
		return s, err
	}
	if err := store.ReadYAML(h.Schedules(name+".yaml"), 1<<20, &s); err != nil {
		return s, err
	}
	if s.Name != name {
		return s, fmt.Errorf("schedule %s: name does not match filename", name)
	}
	return s, s.Validate()
}

func Names(h store.Home) ([]string, error) {
	entries, err := os.ReadDir(h.Schedules())
	if errors.Is(err, fs.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, e := range entries {
		n := e.Name()
		if strings.HasSuffix(n, ".yaml") && !strings.HasSuffix(n, ".state.yaml") && !strings.HasPrefix(n, ".") {
			names = append(names, strings.TrimSuffix(n, ".yaml"))
		}
	}
	return names, nil
}

func ReadState(h store.Home, name string, now time.Time) (State, error) {
	st, _, err := readState(h, name, now)
	return st, err
}

// readState is ReadState, fresh when name has no state file yet and st is first seen at now.
func readState(h store.Home, name string, now time.Time) (st State, fresh bool, err error) {
	if err := ValidateName(name); err != nil {
		return st, false, err
	}
	err = store.ReadYAML(h.Schedules(name+".state.yaml"), 1<<20, &st)
	if errors.Is(err, fs.ErrNotExist) {
		st.FirstSeen = now
		return st, true, nil
	}
	return st, false, err
}

func List(h store.Home, now time.Time) ([]Entry, error) {
	names, err := Names(h)
	if err != nil {
		return nil, err
	}
	out := []Entry{}
	for _, name := range names {
		s, err := Load(h, name)
		if err != nil {
			s.Name = name
			out = append(out, Entry{Spec: s, Error: err.Error()})
			continue
		}
		st, err := ReadState(h, name, now)
		if err != nil {
			out = append(out, Entry{Spec: s, Error: err.Error()})
			continue
		}
		c, _ := Parse(s.Cron)
		base := st.LastFire
		if base.IsZero() {
			base = st.FirstSeen
		}
		out = append(out, Entry{Spec: s, State: st, Next: c.Next(base)})
	}
	return out, nil
}

type Starter func(context.Context, Spec, string) error

func TaskStarter(e task.Env) Starter {
	return func(ctx context.Context, s Spec, id string) error {
		_, err := task.Start(ctx, e, task.StartOpts{ID: id, Project: s.Project, Layout: s.Layout, Harness: s.Harness, Brief: s.Brief, BriefGiven: true})
		return err
	}
}

type Engine struct {
	Home  store.Home
	Now   func() time.Time
	Start Starter
	Live  func(string) bool
	Log   func(string)
}

const startLease = 15 * time.Minute

func (e Engine) Fire(ctx context.Context, name string, force bool) (State, error) {
	var st State
	lock, err := store.LockDir(e.Home.Schedules())
	if err != nil {
		return st, err
	}
	defer func() {
		if lock != nil {
			lock.Unlock()
		}
	}()
	s, err := Load(e.Home, name)
	if err != nil {
		return st, err
	}
	now := e.Now()
	st, fresh, err := readState(e.Home, name, now)
	if err != nil {
		return st, err
	}
	c, _ := Parse(s.Cron)
	base := st.LastFire
	if base.IsZero() {
		base = st.FirstSeen
	}
	next := c.Next(base)
	if !force && (s.Paused || next.IsZero() || next.After(now)) {
		if !fresh {
			return st, nil
		}
		return st, store.WriteYAML(e.Home.Schedules(name+".state.yaml"), st)
	}
	st.LastFire, st.LastError, st.Skipped = now, "", false
	starting := !st.Starting.IsZero() && now.Sub(st.Starting) < startLease
	if !starting {
		st.Starting = time.Time{}
	}
	if starting || st.LastTask != "" && e.Live(st.LastTask) {
		st.Skipped = true
		st.LastError = "skipped: previous task is still live"
	} else {
		st.LastTask = nextTaskID(name, now, st.LastTask)
		st.Starting = now
		// Persist the claim before starting: a crash must not replay a due window.
		if err := store.WriteYAML(e.Home.Schedules(name+".state.yaml"), st); err != nil {
			return st, err
		}
		lock.Unlock()
		lock = nil
		claim := st.Starting
		err = e.Start(ctx, s, st.LastTask)
		st.Starting = time.Time{}
		if err != nil {
			st.LastError = err.Error()
		}
		if e.Log != nil {
			e.Log(fmt.Sprintf("schedule %s: task=%s skipped=%t error=%s", name, st.LastTask, st.Skipped, st.LastError))
		}
		var lockErr error
		lock, lockErr = store.LockDir(e.Home.Schedules())
		if lockErr != nil {
			return st, lockErr
		}
		var current State
		if readErr := store.ReadYAML(e.Home.Schedules(name+".state.yaml"), 1<<20, &current); readErr != nil {
			if errors.Is(readErr, fs.ErrNotExist) {
				return st, err
			}
			return st, readErr
		}
		// A newer claim or removal wins over this start's late outcome.
		if !current.FirstSeen.Equal(st.FirstSeen) || current.LastTask != st.LastTask || !current.Starting.Equal(claim) {
			return st, err
		}
		save := st
		if !current.LastFire.Equal(st.LastFire) || current.Skipped {
			current.Starting = time.Time{}
			save = current
		}
		if writeErr := store.WriteYAML(e.Home.Schedules(name+".state.yaml"), save); writeErr != nil {
			return st, writeErr
		}
		return st, err
	}
	if st.Skipped && e.Log != nil {
		e.Log(fmt.Sprintf("schedule %s: task=%s skipped=%t error=%s", name, st.LastTask, st.Skipped, st.LastError))
	}
	if writeErr := store.WriteYAML(e.Home.Schedules(name+".state.yaml"), st); writeErr != nil {
		return st, writeErr
	}
	return st, err
}

// nextTaskID chooses the task id for a fire of name at now. The primary form is
// "<name>.<YYYYMMDD-HHMM>"; if that matches prev (for example on a forced re-run in the same
// minute or during a DST fall-back repeated hour) or has already been disambiguated for this
// minute, it advances a numeric suffix while staying within task.ValidateID's 40-char limit.
func nextTaskID(name string, now time.Time, prev string) string {
	stamp := now.Format("20060102-1504")
	base := name + "." + stamp
	compactStamp := now.Format("060102-1504")
	// Check whether prev belongs to this minute (either full base or compact fallback form).
	n := 0
	switch {
	case prev == base:
		n = 2
	case strings.HasPrefix(prev, base+"."):
		if k, err := strconv.Atoi(strings.TrimPrefix(prev, base+".")); err == nil && k >= 2 {
			n = k + 1
		}
	default:
		if idx := strings.Index(prev, "."+compactStamp+"."); idx > 0 {
			prefix := prev[:idx]
			rest := prev[idx+1+len(compactStamp)+1:]
			if strings.HasPrefix(name, prefix) || prefix == "s" {
				if k, err := strconv.Atoi(rest); err == nil && k >= 2 {
					n = k + 1
				}
			}
		}
	}
	if n == 0 {
		return base
	}
	for {
		suffix := "." + strconv.Itoa(n)
		if len(base)+len(suffix) <= 40 {
			cand := base + suffix
			if cand != prev && task.ValidateID(cand) == nil {
				return cand
			}
		} else {
			maxName := 40 - len(suffix) - 1 - len(compactStamp)
			head := name
			if len(head) > maxName {
				head = strings.TrimRight(head[:maxName], ".-")
				if head == "" {
					head = "s"
				}
			}
			cand := head + "." + compactStamp + suffix
			if cand != prev && task.ValidateID(cand) == nil {
				return cand
			}
		}
		n++
	}
}

func (e Engine) Pass(ctx context.Context) {
	names, err := Names(e.Home)
	if err != nil {
		if e.Log != nil {
			e.Log("schedules: " + err.Error())
		}
		return
	}
	for _, name := range names {
		if _, err := e.Fire(ctx, name, false); err != nil && e.Log != nil {
			e.Log("schedule " + name + ": " + err.Error())
		}
	}
}
