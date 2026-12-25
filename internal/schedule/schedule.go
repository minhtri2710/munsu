package schedule

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"go.yaml.in/yaml/v3"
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
	Spec    `yaml:",inline"`
	State   `yaml:",inline"`
	Version string    `yaml:"-" json:"-"`
	Next    time.Time `json:"next_fire"`
	Error   string    `yaml:"-" json:"error,omitempty"`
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

// Runs says which harness a fire of s runs.
func (s Spec) Runs() string { return cmp.Or(s.Harness, "the harness each role names") }

// Add writes s and returns it as written: its harness, when a role of its layout names none, is
// resolved now as formula run resolves a step's, as no fire can. by says how: its Pick asks the
// Human, and its Unattended is the step of a caller with no agent or Human to take one from.
func Add(e task.Env, s Spec, by task.StartOpts) (Spec, error) {
	if err := s.Validate(); err != nil {
		return s, err
	}
	if err := e.Config.HasProject(s.Project); err != nil {
		return s, err
	}
	by.Project, by.Layout, by.Harness = s.Project, s.Layout, s.Harness
	h, err := by.ResolveLayoutHarness(e, "munsu schedule add", true)
	if err != nil {
		return s, err
	}
	s.Harness = cmp.Or(h, s.Harness)
	if err := os.MkdirAll(e.Home.Schedules(), 0o700); err != nil {
		return s, err
	}
	lock, err := store.LockDir(e.Home.Schedules())
	if err != nil {
		return s, err
	}
	defer lock.Unlock()
	rt, err := os.OpenRoot(e.Home.Schedules())
	if err != nil {
		return s, err
	}
	defer rt.Close()
	b, err := yaml.Marshal(s)
	if err != nil {
		return s, err
	}
	if err = store.WriteFileExclAt(rt, s.Name+".yaml", b, 0o600); err != nil {
		return s, err
	}
	return s, store.WriteYAML(e.Home.Schedules(s.Name+".state.yaml"), State{FirstSeen: time.Now()})
}

func Load(h store.Home, name string) (Spec, error) {
	s, _, err := readSpec(h, name)
	return s, err
}

func readSpec(h store.Home, name string) (Spec, []byte, error) {
	var s Spec
	if err := ValidateName(name); err != nil {
		return s, nil, err
	}
	data, err := store.ReadYAMLData(h.Schedules(name+".yaml"), 1<<20, &s)
	if err != nil {
		return s, data, err
	}
	if s.Name != name {
		return s, data, fmt.Errorf("schedule %s: name does not match filename", name)
	}
	return s, data, s.Validate()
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
	if err := ValidateName(name); err != nil {
		return State{}, err
	}
	st, _, _, err := readState(h, name, now)
	return st, err
}

func readState(h store.Home, name string, now time.Time) (st State, data []byte, fresh bool, err error) {
	data, err = store.ReadYAMLData(h.Schedules(name+".state.yaml"), 1<<20, &st)
	if errors.Is(err, fs.ErrNotExist) {
		st.FirstSeen = now
		return st, nil, true, nil
	}
	return st, data, false, err
}

// snapshot binds even malformed YAML to its bytes. Missing state is distinct
// from an empty file and independent of the provisional first-seen time.
func snapshot(h store.Home, name string, now time.Time) (Entry, bool, error) {
	s, spec, err := readSpec(h, name)
	s.Name = name
	entry := Entry{Spec: s}
	if spec == nil {
		return entry, false, err
	}
	st, state, fresh, stateErr := readState(h, name, now)
	if state != nil || fresh {
		key := fmt.Appendf(nil, "%s:%x:%t:%x", name, sha256.Sum256(spec), fresh, sha256.Sum256(state))
		entry.Version = fmt.Sprintf("%x", sha256.Sum256(key))
	}
	if err != nil {
		return entry, fresh, err
	}
	if stateErr != nil {
		return entry, fresh, stateErr
	}
	entry.State = st
	c, _ := Parse(s.Cron)
	base := st.LastFire
	if base.IsZero() {
		base = st.FirstSeen
	}
	entry.Next = c.Next(base)
	return entry, fresh, nil
}

func List(h store.Home, now time.Time) ([]Entry, error) {
	lock, err := store.LockDir(h.Schedules())
	if errors.Is(err, fs.ErrNotExist) {
		return []Entry{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	names, err := Names(h)
	if err != nil {
		return nil, err
	}
	out := []Entry{}
	for _, name := range names {
		entry, _, err := snapshot(h, name, now)
		if err != nil {
			entry.Error = err.Error()
		}
		out = append(out, entry)
	}
	return out, nil
}

func (e Entry) check(expected *string) error {
	if expected != nil && (e.Version == "" || *expected != e.Version) {
		return &refusal.Refusal{Why: "schedule " + e.Name + " changed, fired or was removed since it was shown", Step: "refresh schedules and review it again"}
	}
	return nil
}

func Pause(h store.Home, name string, expected *string) error {
	paused := true
	return edit(h, name, expected, &paused)
}

func Resume(h store.Home, name string, expected *string) error {
	paused := false
	return edit(h, name, expected, &paused)
}

func Remove(h store.Home, name string, expected *string) error {
	return edit(h, name, expected, nil)
}

// Removal needs no decodable spec or state. A nil expected is an unbound CLI edit.
func edit(h store.Home, name string, expected *string, paused *bool) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	lock, err := store.LockDir(h.Schedules())
	if err != nil {
		return err
	}
	defer lock.Unlock()
	var spec Spec
	if expected != nil {
		entry, _, loadErr := snapshot(h, name, time.Now())
		if err := entry.check(expected); err != nil {
			return err
		}
		if paused != nil && loadErr != nil {
			return loadErr
		}
		spec = entry.Spec
	} else if paused != nil {
		spec, err = Load(h, name)
		if err != nil {
			return err
		}
	}
	if paused != nil {
		spec.Paused = *paused
		return store.WriteYAML(h.Schedules(name+".yaml"), spec)
	}
	if err := os.Remove(h.Schedules(name + ".yaml")); err != nil {
		return err
	}
	if err := os.Remove(h.Schedules(name + ".state.yaml")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

type Starter func(context.Context, Spec, string) error

func (s Spec) Start(ctx context.Context, e task.Env, id string) (*task.Task, error) {
	return task.Start(ctx, e, task.StartOpts{ID: id, Project: s.Project, Layout: s.Layout, Harness: s.Harness, Brief: s.Brief, BriefGiven: true,
		Unattended: "set harness: in " + e.Home.Schedules(s.Name+".yaml") + " (munsu harness list shows them)"})
}

func TaskStarter(e task.Env) Starter {
	return func(ctx context.Context, s Spec, id string) error {
		_, err := s.Start(ctx, e, id)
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

func (e Engine) Fire(ctx context.Context, name string, force bool, expected *string) (State, error) {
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
	now := e.Now()
	entry, fresh, err := snapshot(e.Home, name, now)
	if checkErr := entry.check(expected); checkErr != nil {
		return st, checkErr
	}
	if err != nil {
		return st, err
	}
	s, next := entry.Spec, entry.Next
	st = entry.State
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
		id, err := nextTaskID(name, now, st.LastTask)
		if err != nil {
			st.LastError = err.Error()
			if writeErr := store.WriteYAML(e.Home.Schedules(name+".state.yaml"), st); writeErr != nil {
				return st, writeErr
			}
			return st, err
		}
		st.LastTask = id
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

// repeatedLocalMinute reports whether now falls in the repeated wall-clock window after a
// backwards zone offset transition (such as a DST fall-back).
func repeatedLocalMinute(now time.Time) bool {
	start, _ := now.ZoneBounds()
	if start.IsZero() {
		return false
	}
	_, curOff := now.Zone()
	_, prevOff := start.Add(-time.Second).Zone()
	if prevOff <= curOff {
		return false
	}
	return now.Sub(start) < time.Duration(prevOff-curOff)*time.Second
}

// taskIDAt builds the seq-th (1-based) task id for a fire of name at now. Normal first fires use
// "<name>.<YYYYMMDD-HHMM>"; repeated DST fall-back minutes append "r" to the timestamp so they
// never collide with earlier fires from the first pass of the repeated hour, and seq >= 2 appends
// ".<seq>". Name is never trimmed, keeping the mapping injective across schedules.
func taskIDAt(name string, now time.Time, repeated bool, seq int) string {
	tag := ""
	if repeated {
		tag = "r"
	}
	suffix := ""
	if seq > 1 {
		suffix = "." + strconv.Itoa(seq)
	}
	return name + "." + now.Format("20060102-1504") + tag + suffix
}

// nextTaskID chooses the task id for a fire of name at now, advancing seq when prev already
// holds a canonical id for this minute, and failing closed if the id does not pass ValidateID.
func nextTaskID(name string, now time.Time, prev string) (string, error) {
	repeated := repeatedLocalMinute(now)
	seq := 1
	if prev == taskIDAt(name, now, repeated, 1) {
		seq = 2
	} else if i := strings.LastIndexByte(prev, '.'); i >= 0 {
		if k, err := strconv.Atoi(prev[i+1:]); err == nil && k >= 2 && k < math.MaxInt && prev == taskIDAt(name, now, repeated, k) {
			seq = k + 1
		}
	}
	id := taskIDAt(name, now, repeated, seq)
	if err := task.ValidateID(id); err != nil {
		return "", fmt.Errorf("schedule %s: generated task id %q is not valid: %w", name, id, err)
	}
	return id, nil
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
		if _, err := e.Fire(ctx, name, false, nil); err != nil && e.Log != nil {
			e.Log("schedule " + name + ": " + err.Error())
		}
	}
}
