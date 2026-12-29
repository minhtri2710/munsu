package config

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/minhtri2710/munsu/internal/store"
)

func TestConfig(t *testing.T) {
	h := store.Home{Root: filepath.Join(t.TempDir(), ".munsu")}
	c, err := Load(h)
	if err != nil || c.MaxTasks != 16 || c.MaxRunTasks != 8 {
		t.Fatalf("missing config: %+v, %v", c, err)
	}
	c.Plugins.Enabled = []string{"acme-forge"}
	c.Plugins.Pins = map[string]Pin{"acme-forge": {Manifest: "aa", Exec: "bb", Quarantine: "exec changed"}}
	c.Projects = map[string]Project{"munsu": {
		Path: "/src/munsu", DisabledPlugins: []string{"notify"},
		CacheEnv: []string{"GOMODCACHE"}, PluginKeys: map[string]map[string]any{"acme-forge": {"repo": "o/r"}},
	}}
	if _, err := Update(h, func(got *Config) error { *got = *c; return nil }); err != nil {
		t.Fatal(err)
	}
	back, err := Load(h)
	if err != nil ||
		back.Projects["munsu"].PluginKeys["acme-forge"]["repo"] != "o/r" || back.Plugins.Pins["acme-forge"].Exec != "bb" ||
		back.Plugins.Pins["acme-forge"].Quarantine != "exec changed" || !slices.Equal(back.Projects["munsu"].DisabledPlugins, []string{"notify"}) {
		t.Fatalf("round trip: %+v, %v", back, err)
	}
	if w, l := back.Worktree("munsu"), back.Layout("munsu"); w != "direct" || l != DefaultLayout {
		t.Fatalf("unset effective worktree %q, layout %q; want direct and %s", w, l, DefaultLayout)
	}
	back.Defaults.Worktree, back.Defaults.Layout = "clone", "squad"
	if w, l := back.Worktree("munsu"), back.Layout("munsu"); w != "clone" || l != "squad" {
		t.Fatalf("defaults' effective worktree %q, layout %q; want clone and squad", w, l)
	}
	back.Projects["munsu"] = Project{Worktree: "git-worktree", Layout: "solo"}
	if w, l := back.Worktree("munsu"), back.Layout("munsu"); w != "git-worktree" || l != "solo" {
		t.Fatalf("project's effective worktree %q, layout %q; want git-worktree and solo", w, l)
	}

	for _, tc := range []struct {
		name, yaml, refuse string
	}{
		{"unknown project key refused", "projects:\n  p:\n    path: /p\n    cacheenv: [GOCACHE]\n", "line 4: cacheenv is not a key in a project"},
		{"known project key loads", "projects:\n  p:\n    path: /p\n    cache_env: [GOCACHE]\n", ""},
		{"copy_ignored of files loads", "projects: {p: {path: /p, copy_ignored: [.env, config/local.json, ..env]}}", ""},
		{"copy_ignored of an absolute path refused", "projects: {p: {copy_ignored: [/etc/passwd]}}", "projects.p.copy_ignored \"/etc/passwd\" is not a path inside the checkout; name one file by its exact path"},
		{"copy_ignored out of the checkout refused", "projects: {p: {copy_ignored: [a/../../x]}}", "is not a path inside the checkout"},
		{"copy_ignored of a dir refused", "projects: {p: {copy_ignored: [config/]}}", "is not the path of a file"},
		{"copy_ignored of nothing refused", "projects: {p: {copy_ignored: ['']}}", "is not a path inside the checkout"},
		{"copy_ignored of a pattern refused", "projects: {p: {copy_ignored: ['*.env']}}", "holds a character of a pattern"},
		{"copy_ignored in a git dir refused", "projects: {p: {copy_ignored: [sub/.GIT/config]}}", "is in a git dir"},
		{"copy_ignored twice refused", "projects: {p: {copy_ignored: [.env, .env]}}", "is there twice"},
		{"known disabled_plugins key loads", "projects:\n  p:\n    disabled_plugins: [notify]\n", ""},
		{"unknown top keys refused, one line each", "maxtasks: 3\nmaxload: 1\n", "config.yaml: yaml: line 1: maxtasks is not a key at the top level\nyaml: line 2: maxload is not a key at the top level"},
		{"top key under defaults refused", "defaults:\n  max_tasks: 3\n", "line 2: max_tasks is not a key under defaults; it goes at the top level"},
		{"known top key loads", "max_tasks: 3\n", ""},
		{"negative max_load refused", "max_load: -1\n", "max_load -1 is not a number >= 0; set a load per CPU such as 2, or remove it"},
		{"NaN max_load refused", "max_load: .nan\n", "max_load NaN is not a number >= 0"},
		{"infinite max_load refused", "max_load: .inf\n", "max_load +Inf is not a number >= 0"},
		{"negative budget", "budgets: {seat: {max_tokens: -1}}", "budgets.seat"},
		{"seat budget", "budgets: {seat: {max_tokens: 1}}", ""},
		{"nonfinite budget", "projects: {p: {budget: {max_cost_usd: .nan}}}", "projects.p.budget"},
		{"reset budget", "projects: {p: {budget: {max_cost_usd: 1, since: 2026-01-01T00:00:00Z}}}", ""},
		{"zero max_load loads", "max_load: 0\n", ""},
		{"negative max_run_tasks refused", "max_run_tasks: -1\n", "max_run_tasks -1 is below 0"},
		{"max_run_tasks loads", "max_run_tasks: 1\n", ""},
		{"negative run_rings refused", "defaults: {run_rings: -1}\n", "defaults.run_rings -1 is below 0; set how many unread rings munsu stops at, 0 for no ring"},
		{"zero run_rings loads", "defaults: {run_rings: 0}\n", ""},
		{"chat_model with a space refused", "defaults: {chat_model: p/a b}\n", "defaults.chat_model \"p/a b\" must match"},
		{"chat_model that is a flag refused", "defaults: {chat_model: --yolo}\n", "defaults.chat_model \"--yolo\" must match"},
		{"chat_model loads", "defaults: {chat_model: p/a-b}\n", ""},
		{"valid required_checks loads", "projects:\n  p:\n    required_checks:\n      - name: unit-tests\n        command: [go, test, ./...]\n        timeout: 30s\n", ""},
		{"unknown required_checks key refused", "projects:\n  p:\n    required_checks:\n      - name: unit\n        cmd: [true]\n", "cmd is not a key in a required_checks entry"},
		{"empty required_checks name refused", "projects:\n  p:\n    required_checks:\n      - name: \"\"\n        command: [true]\n", "not a valid check name"},
		{"path-traversal required_checks name refused", "projects:\n  p:\n    required_checks:\n      - name: ../evil\n        command: [true]\n", "not a valid check name"},
		{"duplicate required_checks name refused", "projects:\n  p:\n    required_checks:\n      - name: test\n        command: [true]\n      - name: test\n        command: [true]\n", "duplicate check name"},
		{"empty required_checks command refused", "projects:\n  p:\n    required_checks:\n      - name: test\n        command: []\n", "command must be non-empty"},
		{"profile loads", "profiles: {fast: {harness: claude, model: haiku, effort: low, use: small mechanical edits}}", ""},
		{"profile without harness refused", "profiles: {fast: {use: small edits}}", "profiles.fast: harness must name a harness"},
		{"profile without use refused", "profiles: {fast: {harness: claude}}", "profiles.fast: use must say when to pick it"},
		{"profile with a two-line use refused", "profiles: {fast: {harness: claude, use: \"a\\nb\"}}", "profiles.fast: use must say when to pick it"},
		{"profile with a text-direction mark in use refused", "profiles: {fast: {harness: claude, use: \"a\\u202Eb\"}}", "profiles.fast: use holds U+202E"},
		{"profile with a bad model refused", "profiles: {fast: {harness: claude, model: 'a b', use: x}}", "profiles.fast: model and effort must match"},
		{"profile with a bad name refused", "profiles: {Fast: {harness: claude, use: x}}", "profiles.Fast: its name must match"},
		{"unknown profile key refused", "profiles: {fast: {harness: claude, use: x, when: y}}", "when is not a key in a profile"},
		{"negative required_checks timeout refused", "projects:\n  p:\n    required_checks:\n      - name: test\n        command: [true]\n        timeout: -1s\n", "timeout -1s must be >= 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			os.WriteFile(h.Config(), []byte(tc.yaml), 0o600)
			_, err := Load(h)
			if tc.refuse == "" && err != nil {
				t.Fatal(err)
			}
			if tc.refuse != "" && (err == nil || !strings.Contains(err.Error(), tc.refuse)) {
				t.Fatalf("err %v, want %q", err, tc.refuse)
			}
		})
	}
}

func TestUpdate(t *testing.T) {
	refused := errors.New("refused")
	dropScout := func(project string) func(*Config) error {
		return func(c *Config) error { delete(c.Projects[project].PluginKeys["f"], "scout"); return nil }
	}
	merged := "projects:\n  web: {path: /src/web, plugin_keys: {f: &base {max_load: 1}}}\n# mine\n<<: *base\nmax_tasks: 2 # own\n"
	// The mode config.yaml starts with, 0600 for a row not here and 0 for no file; Update ends
	// every file it finds at 0600, changed or not, and makes none.
	start := map[string]os.FileMode{"no change tightens a group-readable file": 0o640, "a change tightens a world-readable file": 0o644, "no change makes no file": 0}
	for _, tc := range []struct {
		name, yaml string
		change     func(*Config) error
		err        error
		want       string
	}{
		{"config that does not decode is kept", "projects: [\n", func(c *Config) error { c.MaxTasks = 3; return nil }, ErrBad, "projects: [\n"},
		{"a second document is kept", "max_tasks: 2\n---\nmax_tasks: 9\n", func(c *Config) error { c.MaxTasks = 3; return nil }, ErrBad, "max_tasks: 2\n---\nmax_tasks: 9\n"},
		{"config that decodes is written", "max_tasks: 2\n", func(c *Config) error { c.MaxTasks = 3; return nil }, nil, "max_tasks: 3\n"},
		{"change error writes nothing", "max_tasks: 2\n", func(c *Config) error { c.MaxTasks = 3; return refused }, refused, "max_tasks: 2\n"},
		{"no change writes nothing", "max_tasks: 2\n", func(*Config) error { return nil }, nil, "max_tasks: 2\n"},
		{"no change tightens a group-readable file", "max_tasks: 2\n", func(*Config) error { return nil }, nil, "max_tasks: 2\n"},
		{"a change tightens a world-readable file", "max_tasks: 2\n", func(c *Config) error { c.MaxTasks = 3; return nil }, nil, "max_tasks: 3\n"},
		{"no change makes no file", "", func(*Config) error { return nil }, nil, ""},
		{"flow style and comments stay, only changed keys move", "# mine\ndefaults: {host: tmux}\nplugins:\n  enabled: [a]\nprojects:\n  app: {path: /src/app, plugin_keys: {f: {scout: off}}}\n",
			func(c *Config) error {
				p := c.Projects["app"]
				c.Defaults.Layout, p.Layout = "solo", "squad"
				c.Plugins.Enabled = append(c.Plugins.Enabled, "b")
				delete(p.PluginKeys["f"], "scout")
				c.Projects["app"] = p
				return nil
			}, nil, "# mine\ndefaults: {host: tmux, layout: solo}\nplugins:\n  enabled: [a, b]\nprojects:\n  app: {path: /src/app, plugin_keys: {f: {}}, layout: squad}\n"},
		{"a block sequence keeps its indent", "prompts:\n  - file: a.md\n    roles: [x]\nmax_tasks: 2\n", func(c *Config) error { c.MaxTasks = 3; return nil }, nil,
			"prompts:\n  - file: a.md\n    roles: [x]\nmax_tasks: 3\n"},
		{"an anchored block mapping keeps its indent", "labels: &l\n  lead: general\nmax_tasks: 2\n", func(c *Config) error { c.MaxTasks = 3; return nil }, nil,
			"labels: &l\n  lead: general\nmax_tasks: 3\n"},
		{"an emptied block mapping is written", "labels:\n  lead: general\nmax_tasks: 2\n", func(c *Config) error { delete(c.Labels, "lead"); return nil }, nil,
			"labels: {}\nmax_tasks: 2\n"},
		{"an anchored block sequence keeps its indent", "prompts: &p\n  - file: a.md\n    roles: [x]\nmax_tasks: 2\n", func(c *Config) error { c.MaxTasks = 3; return nil }, nil,
			"prompts: &p\n  - file: a.md\n    roles: [x]\nmax_tasks: 3\n"},
		{"a dropped anchor leaves its alias a plain value", "projects:\n  app: {path: /src/app, plugin_keys: {f: {scout: &o off}}}\n  web: {path: /src/web, plugin_keys: {f: {reviewer: *o}}}\n",
			dropScout("app"), nil, "projects:\n  app: {path: /src/app, plugin_keys: {f: {}}}\n  web: {path: /src/web, plugin_keys: {f: {reviewer: off}}}\n"},
		{"a change to an aliased value leaves the alias's project as it was", "projects:\n  app: {path: /src/app, plugin_keys: {f: &ro {scout: off}}}\n  web: {path: /src/web, plugin_keys: {f: *ro}}\n",
			func(c *Config) error { c.Projects["app"].PluginKeys["f"]["reviewer"] = "off"; return nil }, nil,
			"projects:\n  app: {path: /src/app, plugin_keys: {f: &ro {scout: off, reviewer: \"off\"}}}\n  web: {path: /src/web, plugin_keys: {f: {scout: off}}}\n"},
		{"a key from a merge key is dropped", "projects:\n  web: {path: /src/web, plugin_keys: {f: &fr {scout: off}}}\n  app: {path: /src/app, plugin_keys: {f: {<<: *fr}}}\n",
			dropScout("app"), nil, "projects:\n  web: {path: /src/web, plugin_keys: {f: &fr {scout: off}}}\n  app: {path: /src/app, plugin_keys: {f: {}}}\n"},
		{"a key beside a merge key is dropped alone", "projects:\n  web: {path: /src/web, plugin_keys: {f: &fr {scout: off}}}\n  app: {path: /src/app, plugin_keys: {f: {<<: *fr, reviewer: off}}}\n",
			func(c *Config) error { delete(c.Projects["app"].PluginKeys["f"], "reviewer"); return nil }, nil,
			"projects:\n  web: {path: /src/web, plugin_keys: {f: &fr {scout: off}}}\n  app: {path: /src/app, plugin_keys: {f: {<<: *fr}}}\n"},
		{"a key both written and given by a nested merge in a merge sequence is dropped",
			"projects:\n  web: {path: /src/web, plugin_keys: {f: &fr {scout: off}}}\n  api: {path: /src/api, plugin_keys: {f: &fa {<<: *fr, reviewer: off}}}\n  app: {path: /src/app, plugin_keys: {f: {<<: [*fa], scout: off}}}\n",
			dropScout("app"), nil,
			"projects:\n  web: {path: /src/web, plugin_keys: {f: &fr {scout: off}}}\n  api: {path: /src/api, plugin_keys: {f: &fa {<<: *fr, reviewer: off}}}\n  app: {path: /src/app, plugin_keys: {f: {reviewer: \"off\"}}}\n"},
		{"a mapping with a merge key changes only the key named", merged, func(c *Config) error { c.MaxTasks = 3; return nil }, nil,
			strings.Replace(merged, "max_tasks: 2", "max_tasks: 3", 1)},
		{"a mapping without a merge key changes only the key named", strings.Replace(merged, "<<: *base", "max_load: 1", 1), func(c *Config) error { c.MaxTasks = 3; return nil }, nil,
			strings.Replace(merged, "<<: *base\nmax_tasks: 2", "max_load: 1\nmax_tasks: 3", 1)},
		{"a key only a merge key gives is written over it", merged, func(c *Config) error { c.MaxLoad = 2; return nil }, nil, merged + "max_load: 2\n"},
		{"anchors, aliases and merge keys off the changed path stay", "defaults: &dd {host: &h tmux, worktree: *h}\nprojects:\n  app: {path: /src/app, plugin_keys: {f: &ro {scout: off}}}\n  web: {<<: *dd, path: /src/web, plugin_keys: {f: *ro}}\n",
			func(c *Config) error { p := c.Projects["app"]; p.Layout = "squad"; c.Projects["app"] = p; return nil }, nil,
			"defaults: &dd {host: &h tmux, worktree: *h}\nprojects:\n  app: {path: /src/app, plugin_keys: {f: &ro {scout: off}}, layout: squad}\n  web: {<<: *dd, path: /src/web, plugin_keys: {f: *ro}}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := store.Home{Root: t.TempDir()}
			mode, ok := start[tc.name]
			if !ok {
				mode = 0o600
			}
			if mode != 0 {
				if err := errors.Join(os.WriteFile(h.Config(), []byte(tc.yaml), 0o600), os.Chmod(h.Config(), mode)); err != nil {
					t.Fatal(err)
				}
			}
			var want []byte
			changed, err := Update(h, func(c *Config) error {
				err := tc.change(c)
				want, _ = yaml.Marshal(c)
				return err
			})
			got, _ := os.ReadFile(h.Config())
			if !errors.Is(err, tc.err) || (tc.err == nil) != (err == nil) || errors.Is(err, ErrUpdate) != (tc.err == ErrBad) || string(got) != tc.want || changed != (string(got) != tc.yaml) {
				t.Fatalf("changed %v, err %v, config.yaml:\n%s", changed, err, got)
			}
			if fi, serr := os.Stat(h.Config()); (mode != 0) != (serr == nil) || serr == nil && fi.Mode().Perm() != 0o600 {
				t.Fatalf("config.yaml was mode %04o; now %v, %v; want 0600, and no file only if there was none", mode, fi, serr)
			}
			if err == nil {
				c, err := Parse(h, got)
				if err != nil {
					t.Fatal(err)
				}
				if read, _ := yaml.Marshal(c); !bytes.Equal(read, want) {
					t.Errorf("config.yaml decodes to\n%s\nwant\n%s", read, want)
				}
			}
		})
	}
}

// TestNonRegularConfig: every reader of config.yaml refuses what is not a regular file, without
// waiting on it, and follows a link to a regular file.
func TestNonRegularConfig(t *testing.T) {
	for _, tc := range []struct {
		name   string
		make   func(path string) error
		refuse bool
	}{
		{"fifo", func(path string) error { return syscall.Mkfifo(path, 0o600) }, true},
		{"link to a regular file", func(path string) error {
			target := path + ".real"
			return errors.Join(os.WriteFile(target, []byte("max_tasks: 3\n"), 0o600), os.Chmod(target, 0o644), os.Symlink(target, path))
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := store.Home{Root: t.TempDir()}
			if err := tc.make(h.Config()); err != nil {
				t.Fatal(err)
			}
			var errs [2]error
			var c *Config
			var loose bool
			done := make(chan struct{})
			go func() {
				c, errs[0] = Read(h)
				_, loose = LooseMode(h)
				_, errs[1] = Update(h, func(c *Config) error { return nil })
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("a reader of config.yaml blocked")
			}
			for i, err := range errs {
				if tc.refuse != errors.Is(err, store.ErrNotRegular) || (!tc.refuse && err != nil) {
					t.Errorf("reader %d: %v", i, err)
				}
			}
			// A link's target is the file read, so it is the file whose mode is checked and tightened.
			if fi, err := os.Stat(h.Config()); !tc.refuse && (c.MaxTasks != 3 || !loose || err != nil || fi.Mode().Perm() != 0o600) {
				t.Errorf("a link to a 0644 regular file read %+v, loose %v, then %v, %v", c, loose, fi, err)
			}
		})
	}
}
