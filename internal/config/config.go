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
	"reflect"

	"go.yaml.in/yaml/v3"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/worktree"
)

type Config struct {
	Defaults Defaults
	Labels   map[string]string
	MaxTasks int `yaml:"max_tasks"`
	// MaxLoad is the 1-minute load average per CPU over which start and spawn refuse; 0 is unset.
	MaxLoad  float64 `yaml:"max_load"`
	Plugins  PluginConfig
	Projects map[string]Project
	Prompts  []Prompt
}

// Prompt appends ~/.munsu/prompts/<File> to the prompt of each role in Roles, in every layout.
type Prompt struct {
	File  string
	Roles []string
}

type Defaults struct {
	Host, Worktree, Layout string
	Roles                  map[string]Role
}

// DefaultRoles is the config.yaml key path of the defaults' roles.
const DefaultRoles = "defaults.roles"

// ProjectRoles is the config.yaml key path of project's roles.
func ProjectRoles(project string) string { return "projects." + project + ".roles" }

// Role sets a layout role's harness, model and effort where the layout leaves them out.
type Role struct {
	Harness       Names  `yaml:",omitempty"`
	Model, Effort string `yaml:",omitempty"`
}

// Names decodes one name or a list of names.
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
	Path, Base, Host, Worktree, Layout string
	CacheEnv                           []string `yaml:"cache_env"`
	Plugins                            []string
	DisabledPlugins                    []string                  `yaml:"disabled_plugins"`
	PluginKeys                         map[string]map[string]any `yaml:"plugin_keys"`
	Roles                              map[string]Role
}

// Load reads config.yaml; a missing or empty file is an empty config.
func Load(h store.Home) (*Config, error) {
	c, err := Read(h)
	if errors.Is(err, fs.ErrNotExist) {
		return Parse(h, nil)
	}
	return c, err
}

// Read reads config.yaml as it is now; a missing file is an fs.ErrNotExist error.
func Read(h store.Home) (*Config, error) {
	data, err := os.ReadFile(h.Config())
	if err != nil {
		return nil, err
	}
	return Parse(h, data)
}

// ErrBad matches a config.yaml that was read but does not decode or holds a bad value.
var ErrBad = errors.New("config.yaml does not decode or holds a bad value")

type badConfig struct {
	error
	next bool
}

func (e badConfig) Is(target error) bool {
	return target == ErrBad || e.next && target == store.ErrNextStep
}

var places = []store.Place{
	{T: reflect.TypeFor[Config](), Where: "at the top level"}, {T: reflect.TypeFor[Defaults](), Where: "under defaults"},
	{T: reflect.TypeFor[Project](), Where: "in a project"}, {T: reflect.TypeFor[Role](), Where: "in a role"},
	{T: reflect.TypeFor[Prompt](), Where: "in a prompts entry"}, {T: reflect.TypeFor[PluginConfig](), Where: "under plugins"},
	{T: reflect.TypeFor[Pin](), Where: "in a plugin pin"},
}

// Parse decodes data as the content of h's config.yaml.
func Parse(h store.Home, data []byte) (*Config, error) {
	c := &Config{}
	if err := store.DecodeYAML(data, c); err != nil && err != io.EOF {
		return nil, badConfig{fmt.Errorf("%s: %w", h.Config(), store.PlaceKeys(err, places)), false}
	}
	if c.MaxLoad < 0 || math.IsNaN(c.MaxLoad) || math.IsInf(c.MaxLoad, 0) {
		return nil, badConfig{fmt.Errorf("%s: max_load %g is not a number >= 0; set a load per CPU such as 2, or remove it", h.Config(), c.MaxLoad), true}
	}
	if c.MaxTasks == 0 {
		c.MaxTasks = DefaultMaxTasks
	}
	return c, nil
}

// DefaultMaxTasks is max_tasks when config.yaml leaves it out.
const DefaultMaxTasks = 16

// Layout is the layout project starts on: its own, else the defaults'; "" when neither sets one.
func (c *Config) Layout(project string) string {
	return cmp.Or(c.Projects[project].Layout, c.Defaults.Layout)
}

// Worktree is the writer provider project's tasks get: its own, else the defaults', else direct.
func (c *Config) Worktree(project string) string {
	return cmp.Or(c.Projects[project].Worktree, c.Defaults.Worktree, worktree.Direct)
}

// HasProject refuses a project name that c does not hold; "" names the defaults.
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

// ErrUpdate matches an Update failure to lock, read, decode or write config.yaml;
// a change error does not match.
var ErrUpdate = errors.New("config.yaml not updated")

type updateConfig struct{ error }

func (updateConfig) Is(target error) bool { return target == ErrUpdate }

func (e updateConfig) Unwrap() error { return e.error }

// Update applies change to config.yaml as it is now, under Lock, and writes it
// through store.EditYAML when that changes it. A change error writes nothing and is returned as is.
func Update(h store.Home, change func(*Config) error) (changed bool, err error) {
	l, err := Lock(h)
	if err != nil {
		return false, updateConfig{err}
	}
	defer l.Unlock()
	path := h.Config()
	data, err := os.ReadFile(path)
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
	if err == nil && !bytes.Equal(out, data) {
		changed, err = true, store.WriteFile(path, out, 0o600)
	}
	if err != nil {
		return false, updateConfig{err}
	}
	return changed, nil
}
