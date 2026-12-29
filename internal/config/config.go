package config

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"go.yaml.in/yaml/v3"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// Budget counts whole task runs, excluding only those stopped before Since.
type Budget struct {
	MaxTokens  int64     `yaml:"max_tokens,omitempty"`
	MaxCostUSD float64   `yaml:"max_cost_usd,omitempty"`
	Since      time.Time `yaml:"since,omitempty"`
}

func (b Budget) Set() bool { return b.MaxTokens != 0 || b.MaxCostUSD != 0 }

func (b Budget) check(path string) error {
	if b.MaxTokens < 0 || b.MaxCostUSD < 0 || math.IsNaN(b.MaxCostUSD) || math.IsInf(b.MaxCostUSD, 0) {
		return badConfig{fmt.Errorf("%s: max_tokens and max_cost_usd must be finite and nonnegative", path), true}
	}
	return nil
}

type Budgets struct {
	Workspace, Workflow, Task, Seat Budget `yaml:",omitempty"`
}

type Config struct {
	Budgets  Budgets `yaml:",omitempty"`
	Defaults Defaults
	Labels   map[string]string
	MaxTasks int `yaml:"max_tasks"`
	// MaxRunTasks is how many live tasks one formula run may have; a step over it waits in the queue.
	MaxRunTasks int `yaml:"max_run_tasks,omitempty"`
	// MaxLoad is the 1-minute load average per CPU over which start and spawn refuse; 0 is unset.
	MaxLoad  float64 `yaml:"max_load"`
	Plugins  PluginConfig
	Projects map[string]Project
	Prompts  []Prompt
	Machines map[string]string `yaml:",omitempty"`
	// Profiles are the agents a formula step may name for its write roles.
	Profiles map[string]Profile `yaml:",omitempty"`
}

// Profile is one agent a step may run its write roles as. Use says when to pick it: a planner
// reads it, so it is one short line.
type Profile struct {
	Harness, Model, Effort string `yaml:",omitempty"`
	Use                    string `yaml:",omitempty"`
}

// maxUse bounds a profile's use note.
const maxUse = 200

// TokenPattern is the form of a harness name, a model and an effort.
const TokenPattern = `^[A-Za-z0-9][A-Za-z0-9._:/@\[\]-]{0,63}$`

var (
	profileRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`) })
	tokenRE   = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(TokenPattern) })
)

func (p Profile) check() string {
	switch {
	case !tokenRE().MatchString(p.Harness):
		return "harness must name a harness"
	case p.Model != "" && !tokenRE().MatchString(p.Model), p.Effort != "" && !tokenRE().MatchString(p.Effort):
		return "model and effort must match " + tokenRE().String()
	case strings.TrimSpace(p.Use) == "" || len(p.Use) > maxUse || strings.ContainsAny(p.Use, "\n\t"):
		return fmt.Sprintf("use must say when to pick it, in one line of at most %d bytes", maxUse)
	}
	if r, ok := esc.Hidden(p.Use); ok {
		return fmt.Sprintf("use holds %U, a character that does not show; retype the note", r)
	}
	return ""
}

type Prompt struct {
	File  string
	Roles []string
}

type Defaults struct {
	Host, Worktree, Layout string
	Roles                  map[string]Role
	RequiredChecks         []RequiredCheck `yaml:"required_checks,omitempty"`
	// RunRings is how many rings in a row for one formula run its lead may leave unread before munsu
	// rings no more for it: nil for DefaultRunRings, 0 for no ring at all.
	RunRings *int `yaml:"run_rings,omitempty"`
	// ChatModel is the model the agent of every chat of the workbench starts with, "" for the one its
	// harness picks.
	ChatModel string `yaml:"chat_model,omitempty"`
}

const DefaultRunRings = 5

// RunRings is how many rings for one formula run may stay unread.
func (c *Config) RunRings() int {
	if n := c.Defaults.RunRings; n != nil {
		return *n
	}
	return DefaultRunRings
}

type RequiredCheck struct {
	Name    string        `yaml:"name"`
	Command []string      `yaml:"command"`
	Timeout time.Duration `yaml:"timeout,omitempty"`
}

const DefaultRoles = "defaults.roles"

func ProjectRoles(project string) string { return "projects." + project + ".roles" }

type Role struct {
	Harness       Names  `yaml:",omitempty"`
	Model, Effort string `yaml:",omitempty"`
}

type Names []string

func (n *Names) UnmarshalYAML(v *yaml.Node) error {
	if v.Kind == yaml.ScalarNode {
		*n = Names{v.Value}
		return nil
	}
	return v.Decode((*[]string)(n))
}

type PluginConfig struct {
	Enabled, Disabled []string
	Pins              map[string]Pin
}

// Pin holds the sha256 of a plugin's manifest and exec, and any quarantine cause.
// It detects a change to the plugin between enable and run; it is not a sandbox: whoever can
// write the plugin's dir can also rewrite its pin in config.yaml.
type Pin struct{ Manifest, Exec, Quarantine string }

type Project struct {
	Budget                             Budget                    `yaml:",omitempty"`
	Path, Base, Host, Worktree, Layout string                    `yaml:",omitempty"`
	CacheEnv                           []string                  `yaml:"cache_env,omitempty"`
	CopyIgnored                        []string                  `yaml:"copy_ignored,omitempty"`
	Plugins                            []string                  `yaml:",omitempty"`
	DisabledPlugins                    []string                  `yaml:"disabled_plugins,omitempty"`
	PluginKeys                         map[string]map[string]any `yaml:"plugin_keys,omitempty"`
	Roles                              map[string]Role           `yaml:",omitempty"`
	RequiredChecks                     []RequiredCheck           `yaml:"required_checks,omitempty"`
}

func Load(h store.Home) (*Config, error) {
	c, err := Read(h)
	if errors.Is(err, fs.ErrNotExist) {
		return Parse(h, nil)
	}
	return c, err
}

func Read(h store.Home) (*Config, error) {
	data, err := ReadFile(h)
	if err != nil {
		return nil, err
	}
	return Parse(h, data)
}

// open opens config.yaml as every reader of it does: a regular file, or a link to one, so a fifo
// or a device is refused, never waited on. The refusal loses its own step, since each caller ends
// the error in the step that names its command.
func open(h store.Home) (*os.File, error) {
	f, err := store.OpenRegular(h.Config())
	if r := (*refusal.Refusal)(nil); errors.As(err, &r) {
		err = &refusal.Refusal{Why: r.Why, Cause: r.Cause}
	}
	return f, err
}

// ReadFile is the bytes of config.yaml.
func ReadFile(h store.Home) ([]byte, error) {
	f, err := open(h)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readAll(f)
}

// MaxSize is the most bytes of config.yaml that load; a file over it does not, so the watcher's
// read on every pass stays bounded.
const MaxSize = 1 << 20

// readAll reads one byte past MaxSize, enough for Parse to refuse a file over it.
func readAll(f *os.File) ([]byte, error) { return io.ReadAll(io.LimitReader(f, MaxSize+1)) }

// LooseMode is the mode of the config.yaml that ReadFile reads when group or others can read it,
// which can hold plugin settings such as an ntfy topic.
func LooseMode(h store.Home) (fs.FileMode, bool) {
	f, err := open(h)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	return looseMode(f)
}

func looseMode(f *os.File) (fs.FileMode, bool) {
	fi, err := f.Stat()
	if err != nil {
		return 0, false
	}
	return fi.Mode().Perm(), fi.Mode().Perm()&0o077 != 0
}

var ErrBad = errors.New("config.yaml does not decode or holds a bad value")

type badConfig struct {
	error
	next bool
}

func (e badConfig) Is(target error) bool {
	return target == ErrBad || e.next && target == store.ErrNextStep
}

var places = []store.Place{
	{T: reflect.TypeFor[Budgets](), Where: "under budgets"}, {T: reflect.TypeFor[Budget](), Where: "in a budget"},
	{T: reflect.TypeFor[Config](), Where: "at the top level"}, {T: reflect.TypeFor[Defaults](), Where: "under defaults"},
	{T: reflect.TypeFor[Project](), Where: "in a project"}, {T: reflect.TypeFor[Role](), Where: "in a role"},
	{T: reflect.TypeFor[Prompt](), Where: "in a prompts entry"}, {T: reflect.TypeFor[PluginConfig](), Where: "under plugins"},
	{T: reflect.TypeFor[Pin](), Where: "in a plugin pin"}, {T: reflect.TypeFor[Profile](), Where: "in a profile"}, {T: reflect.TypeFor[RequiredCheck](), Where: "in a required_checks entry"},
}

var checkNameRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`) })

func validateRequiredChecks(path, where string, checks []RequiredCheck) error {
	seen := map[string]bool{}
	for i, chk := range checks {
		name := strings.TrimSpace(chk.Name)
		if name == "" || name != chk.Name || name == "." || name == ".." || !checkNameRE().MatchString(name) {
			return badConfig{fmt.Errorf("%s: %s[%d].name %q is not a valid check name; use 1-64 letters, digits, dots, underscores or hyphens", path, where, i, chk.Name), true}
		}
		if seen[name] {
			return badConfig{fmt.Errorf("%s: %s has duplicate check name %q", path, where, name), true}
		}
		seen[name] = true
		if len(chk.Command) == 0 || strings.TrimSpace(chk.Command[0]) == "" {
			return badConfig{fmt.Errorf("%s: %s[%d] (%s): command must be non-empty", path, where, i, name), true}
		}
		if chk.Timeout < 0 {
			return badConfig{fmt.Errorf("%s: %s[%d] (%s): timeout %s must be >= 0", path, where, i, name, chk.Timeout), true}
		}
	}
	return nil
}

// copyIgnored is what keeps f from naming one file of a checkout, "" for nothing.
func copyIgnored(f string) string {
	switch {
	case filepath.IsAbs(f) || !filepath.IsLocal(f):
		return "is not a path inside the checkout"
	case f == "." || filepath.Clean(f) != f:
		return "is not the path of a file"
	case strings.ContainsAny(f, "*?[\\") || strings.ContainsFunc(f, unicode.IsControl):
		return "holds a character of a pattern or a control character"
	case slices.ContainsFunc(strings.Split(f, "/"), func(p string) bool { return strings.EqualFold(p, ".git") }):
		return "is in a git dir"
	}
	return ""
}

func Parse(h store.Home, data []byte) (*Config, error) {
	if len(data) > MaxSize {
		return nil, badConfig{fmt.Errorf("%s is over %d bytes", h.Config(), MaxSize), false}
	}
	c := &Config{}
	if err := store.DecodeYAML(data, c); err != nil && err != io.EOF {
		return nil, badConfig{fmt.Errorf("%s: %w", h.Config(), store.PlaceKeys(err, places)), false}
	}
	if c.MaxLoad < 0 || math.IsNaN(c.MaxLoad) || math.IsInf(c.MaxLoad, 0) {
		return nil, badConfig{fmt.Errorf("%s: max_load %g is not a number >= 0; set a load per CPU such as 2, or remove it", h.Config(), c.MaxLoad), true}
	}
	b := c.Budgets
	for _, v := range []struct {
		name string
		cap  Budget
	}{{"workspace", b.Workspace}, {"workflow", b.Workflow}, {"task", b.Task}, {"seat", b.Seat}} {
		if err := v.cap.check(h.Config() + ": budgets." + v.name); err != nil {
			return nil, err
		}
	}
	if n := c.RunRings(); n < 0 {
		return nil, badConfig{fmt.Errorf("%s: defaults.run_rings %d is below 0; set how many unread rings munsu stops at, 0 for no ring, or remove it for %d", h.Config(), n, DefaultRunRings), true}
	}
	if m := c.Defaults.ChatModel; m != "" && !tokenRE().MatchString(m) {
		return nil, badConfig{fmt.Errorf("%s: defaults.chat_model %q must match %s; name a model as its harness does, or remove it for the harness's own choice", h.Config(), m, tokenRE()), true}
	}
	if err := validateRequiredChecks(h.Config(), "defaults.required_checks", c.Defaults.RequiredChecks); err != nil {
		return nil, err
	}
	for name, p := range c.Projects {
		if err := p.Budget.check(h.Config() + ": projects." + name + ".budget"); err != nil {
			return nil, err
		}
		if err := validateRequiredChecks(h.Config(), "projects."+name+".required_checks", p.RequiredChecks); err != nil {
			return nil, err
		}
		for i, f := range p.CopyIgnored {
			why := copyIgnored(f)
			if why == "" && slices.Contains(p.CopyIgnored[:i], f) {
				why = "is there twice"
			}
			if why != "" {
				return nil, badConfig{fmt.Errorf("%s: projects.%s.copy_ignored %q %s; name one file by its exact path from the project's checkout, such as .env", h.Config(), name, f, why), true}
			}
		}
	}
	for name, p := range c.Profiles {
		why := p.check()
		if !profileRE().MatchString(name) {
			why = "its name must match " + profileRE().String()
		}
		if why != "" {
			return nil, badConfig{fmt.Errorf("%s: profiles.%s: %s", h.Config(), name, why), true}
		}
	}
	if c.MaxTasks == 0 {
		c.MaxTasks = DefaultMaxTasks
	}
	if c.MaxRunTasks < 0 {
		return nil, badConfig{fmt.Errorf("%s: max_run_tasks %d is below 0; set how many live tasks one formula run may have, or remove it for %d", h.Config(), c.MaxRunTasks, DefaultMaxRunTasks), true}
	}
	if c.MaxRunTasks == 0 {
		c.MaxRunTasks = DefaultMaxRunTasks
	}
	return c, nil
}

const (
	DefaultMaxTasks    = 16
	DefaultMaxRunTasks = 8
)

// DefaultLayout is the layout of a project and home that set none: one writer, reviewed only
// when the lead asks.
const DefaultLayout = "writer"

func (c *Config) Host(project string) string {
	return cmp.Or(c.Projects[project].Host, c.Defaults.Host)
}

func (c *Config) Layout(project string) string {
	return cmp.Or(c.Projects[project].Layout, c.Defaults.Layout, DefaultLayout)
}

func (c *Config) Worktree(project string) string {
	return cmp.Or(c.Projects[project].Worktree, c.Defaults.Worktree, worktree.Direct)
}

func (c *Config) RequiredChecks(project string) []RequiredCheck {
	if cs := c.Projects[project].RequiredChecks; len(cs) > 0 {
		return slices.Clone(cs)
	}
	if len(c.Defaults.RequiredChecks) > 0 {
		return slices.Clone(c.Defaults.RequiredChecks)
	}
	return nil
}

func (c *Config) HasProject(name string) error {
	if _, ok := c.Projects[name]; name != "" && !ok {
		return fmt.Errorf("no project %q in config.yaml; list them with munsu config show", name)
	}
	return nil
}

// Lock flocks the home dir, which every config.yaml writer holds from its read to its
// write. It is a leaf lock: nothing else is locked while it is held.
func Lock(h store.Home) (*store.Lock, error) {
	if err := os.MkdirAll(h.Root, 0o700); err != nil {
		return nil, err
	}
	return store.LockDir(h.Root)
}

var ErrUpdate = errors.New("config.yaml not updated")

type updateConfig struct{ error }

func (updateConfig) Is(target error) bool { return target == ErrUpdate }

func (e updateConfig) Unwrap() error { return e.error }

func Update(h store.Home, change func(*Config) error) (changed bool, err error) {
	l, err := Lock(h)
	if err != nil {
		return false, updateConfig{err}
	}
	defer l.Unlock()
	path := h.Config()
	var data []byte
	f, err := open(h)
	if err == nil {
		defer f.Close()
		data, err = readAll(f)
	}
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	var before, c *Config
	if err == nil {
		before, err = Parse(h, data)
	}
	if err == nil {
		c, err = Parse(h, data)
	}
	if err != nil {
		return false, updateConfig{err}
	}
	if err := change(c); err != nil {
		return false, err
	}
	out, err := store.EditYAML(data, before, c)
	switch {
	case err != nil:
	case !bytes.Equal(out, data):
		changed, err = true, store.WriteFile(path, out, 0o600)
	case f != nil:
		// The file read, not the path again, so a link's target is the file checked and tightened.
		if _, loose := looseMode(f); loose {
			err = f.Chmod(0o600)
		}
	}
	if err != nil {
		return false, updateConfig{err}
	}
	return changed, nil
}
