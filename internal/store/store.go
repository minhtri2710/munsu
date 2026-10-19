package store

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"go.yaml.in/yaml/v3"
)

type Home struct{ Root string }

func Open() (Home, error) {
	dir, err := os.UserHomeDir()
	if err != nil {
		return Home{}, err
	}
	return Home{Root: filepath.Join(dir, ".munsu")}, nil
}

func (h Home) Path(elem ...string) string {
	return filepath.Join(append([]string{h.Root}, elem...)...)
}

// crashPoint lets tests stop WriteFile between fsync and rename.
var crashPoint = func() {}

// WriteFile replaces path whole: CreateTemp in the same dir, fsync, then rename.
func WriteFile(path string, data []byte, perm fs.FileMode) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Chmod(perm); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	crashPoint()
	return os.Rename(f.Name(), path)
}

func ReadNoFollow(path string, max int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("%s is over %d bytes", path, max)
	}
	return data, nil
}

type Lock struct{ fds []*os.File }

// LockTasks flocks each task dir in chain order, root first, so ancestors are always
// taken before descendants (§5 Writes).
func LockTasks(h Home, chain []string) (*Lock, error) {
	l := &Lock{}
	for _, id := range chain {
		f, err := os.OpenFile(h.Path("tasks", id), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
		if err != nil {
			l.Unlock()
			return nil, err
		}
		l.fds = append(l.fds, f)
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			l.Unlock()
			return nil, err
		}
	}
	return l, nil
}

func (l *Lock) Unlock() {
	for i := len(l.fds) - 1; i >= 0; i-- {
		l.fds[i].Close()
	}
	l.fds = nil
}

type Config struct {
	Defaults Defaults
	Labels   map[string]string
	MaxTasks int `yaml:"max_tasks"`
	Plugins  PluginConfig
	Projects map[string]Project
}

type Defaults struct{ Host, Worktree, Layout string }

type PluginConfig struct {
	Enabled, Disabled []string
	Pins              map[string]Pin
}

// Pin holds the sha256 hex of a plugin's manifest bytes and of its exec, and the cause of
// a quarantine, which only a new pin clears (§9 Trust).
type Pin struct{ Manifest, Exec, Quarantine string }

type Project struct {
	Path, Base, Host, Worktree, Layout string
	CacheEnv                           []string `yaml:"cache_env"`
	Fence                              string
	FenceRoles                         map[string]string `yaml:"fence_roles"`
	Plugins                            []string
	DisabledPlugins                    []string                  `yaml:"disabled_plugins"`
	PluginKeys                         map[string]map[string]any `yaml:"plugin_keys"`
}

// LoadConfig reads config.yaml; a missing or empty file is an empty config.
func LoadConfig(h Home) (*Config, error) {
	c := &Config{}
	data, err := os.ReadFile(h.Path("config.yaml"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil && err != io.EOF {
		return nil, fmt.Errorf("%s: %w", h.Path("config.yaml"), err)
	}
	if c.MaxTasks == 0 {
		c.MaxTasks = 16
	}
	return c, nil
}

func SaveConfig(h Home, c *Config) error {
	data, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(h.Root, 0o700); err != nil {
		return err
	}
	return WriteFile(h.Path("config.yaml"), data, 0o600)
}

// FilteredPATH drops empty and relative entries and any entry under a seat-writable root (§8).
func FilteredPATH(path string, seatRoots []string) string {
	var keep []string
	for _, p := range filepath.SplitList(path) {
		if !filepath.IsAbs(p) || under(filepath.Clean(p), seatRoots) {
			continue
		}
		keep = append(keep, p)
	}
	return strings.Join(keep, string(filepath.ListSeparator))
}

func under(p string, roots []string) bool {
	for _, r := range roots {
		if rel, err := filepath.Rel(filepath.Clean(r), p); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
