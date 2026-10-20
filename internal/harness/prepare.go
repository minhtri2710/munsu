package harness

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/store"
)

// ErrNoSession refuses a resume whose session_dir holds no session file: the harness would
// start an empty session and drop the seat's history (§7).
var ErrNoSession = errors.New("no session file to resume")

// Resumable refuses a resume whose session_dir holds no session file.
func (a *Adapter) Resumable(s Spawn) error {
	x := &expander{a: a, s: s}
	dir := x.expand(a.SessionDir)
	if x.err == nil && s.Resume && a.SessionDir != "" && !hasSession(s.CfgDir, dir) {
		x.err = fmt.Errorf("harness %s: %s: %w", a.Name, dir, ErrNoSession)
	}
	return x.err
}

// Prepare refuses a resume with no session file, then writes the assets the spawn's argv
// and env name into cfg/, builds each config_dir as links to the Human's entries, and
// runs its Go probe. cfg/ is seat-writable: dirs are re-made when they are not real dirs,
// and files are replaced by CreateTemp plus rename, so a planted link is never followed.
func (a *Adapter) Prepare(s Spawn) error {
	x := &expander{a: a, s: s}
	x.argv()
	x.env()
	if err := cmp.Or(x.err, a.Resumable(s)); err != nil {
		return err
	}
	if err := mkdirOwn(s.CfgDir); err != nil {
		return err
	}
	for _, name := range x.assets {
		if err := writeTree(a.assets, name, s.CfgDir); err != nil {
			return err
		}
	}
	for i, c := range a.ConfigDir {
		dir := x.dir(i)
		from, err := resolveFrom(c.From)
		if err == nil {
			err = mkdirOwn(dir)
		}
		for _, name := range c.Link {
			if err != nil {
				break
			}
			err = link(filepath.Join(from, name), filepath.Join(dir, name))
		}
		if err == nil {
			switch c.Probe {
			case "claude-config":
				err = claudeConfig(c, from, dir, s.Cwd)
			case "pi-agent":
				err = piAgent(from, dir)
			}
		}
		if err != nil {
			return fmt.Errorf("harness %s: %s: %w", a.Name, c.Env, err)
		}
	}
	return nil
}

// hasSession reports a regular *.jsonl file, the form omp names its sessions, in dir,
// reached from cfg without following a link.
func hasSession(cfg, dir string) bool {
	rel, err := filepath.Rel(cfg, dir)
	if err != nil {
		return false
	}
	for _, e := range strings.Split(rel, string(filepath.Separator)) {
		cfg = filepath.Join(cfg, e)
		if fi, err := os.Lstat(cfg); err != nil || !fi.IsDir() {
			return false
		}
	}
	ents, _ := os.ReadDir(cfg)
	return slices.ContainsFunc(ents, func(d fs.DirEntry) bool {
		return d.Type().IsRegular() && strings.HasSuffix(d.Name(), ".jsonl")
	})
}

var plantRe = regexp.MustCompile(`^\{asset:([^{}]+)/\}$`)

// Plant writes the isolate plant asset into dst; a `dot-` name prefix becomes `.`.
func (a *Adapter) Plant(dst string) error {
	m := plantRe.FindStringSubmatch(a.Isolate.Plant)
	if m == nil {
		return fmt.Errorf("harness %s: plant %q is not a dir asset", a.Name, a.Isolate.Plant)
	}
	sub, err := fs.Sub(a.assets, m[1])
	if err != nil {
		return err
	}
	return writeTree(sub, ".", dst)
}

func writeTree(fsys fs.FS, root, dst string) error {
	return fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		parts := strings.Split(p, "/")
		for i, e := range parts {
			if rest, ok := strings.CutPrefix(e, "dot-"); ok {
				parts[i] = "." + rest
			}
		}
		out := filepath.Join(dst, filepath.Join(parts...))
		if d.IsDir() {
			return mkdirOwn(out)
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		mode := fs.FileMode(0o644)
		if strings.HasSuffix(p, ".sh") {
			mode = 0o755
		}
		return store.WriteFile(out, data, mode)
	})
}

func mkdirOwn(dir string) error {
	fi, err := os.Lstat(dir)
	switch {
	case err == nil && fi.IsDir():
		return nil
	case err == nil:
		if err := os.Remove(dir); err != nil {
			return err
		}
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	return os.Mkdir(dir, 0o700)
}

// link points dst at src, replacing whatever dst holds; a missing src is skipped.
func link(src, dst string) error {
	if _, err := os.Lstat(src); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	return os.Symlink(src, dst)
}

var fromRe = regexp.MustCompile(`^\$\{([A-Za-z_][A-Za-z0-9_]*):-(.*)\}$`)

// resolveFrom expands "${VAR:-default}" and a leading "~"; the result must be absolute.
func resolveFrom(from string) (string, error) {
	if m := fromRe.FindStringSubmatch(from); m != nil {
		from = m[2]
		if v := os.Getenv(m[1]); v != "" {
			from = v
		}
	}
	if from == "~" || strings.HasPrefix(from, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		from = home + from[1:]
	}
	if !filepath.IsAbs(from) {
		return "", fmt.Errorf("from %q is not absolute", from)
	}
	return filepath.Clean(from), nil
}

func readJSON(path string) (map[string]json.RawMessage, error) {
	m := map[string]json.RawMessage{}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return m, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &m)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return m, nil
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return store.WriteFile(path, data, 0o600)
}

var claudeAccountKeys = []string{"hasCompletedOnboarding", "lastOnboardingVersion", "oauthAccount", "userID", "customApiKeyResponses"}

// claudeConfig writes the seat's .claude.json: the Human's account keys, and trust for
// the seat's cwd and its realpath. The Human's .claude.json sits inside the config dir
// only when the variable is set.
func claudeConfig(c ConfigDir, from, dir, cwd string) error {
	global := filepath.Join(from, ".claude.json")
	if os.Getenv(c.Env) == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		global = filepath.Join(home, ".claude.json")
	}
	src, err := readJSON(global)
	if err != nil {
		return err
	}
	out := map[string]any{}
	for _, k := range claudeAccountKeys {
		if v, ok := src[k]; ok {
			out[k] = v
		}
	}
	trust := map[string]bool{"hasTrustDialogAccepted": true}
	projects := map[string]any{cwd: trust}
	if real, err := filepath.EvalSymlinks(cwd); err == nil {
		projects[real] = trust
	}
	out["projects"] = projects
	return writeJSON(filepath.Join(dir, ".claude.json"), out)
}

var scheme = regexp.MustCompile(`^[a-z]+:`)

// piAgent writes the seat's settings.json: the Human's, with each plain local resource
// path made absolute, since pi resolves relative ones from the agent dir. Patterns
// (prefixed or globbed) and remote sources are kept as written.
func piAgent(from, dir string) error {
	s, err := readJSON(filepath.Join(from, "settings.json"))
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	abs := func(p string) string {
		if p == "" || scheme.MatchString(p) || strings.ContainsAny(p[:1], "!+-") || strings.ContainsAny(p, "*?") {
			return p
		}
		if p == "~" || strings.HasPrefix(p, "~/") {
			return home + p[1:]
		}
		if !filepath.IsAbs(p) {
			return filepath.Join(from, p)
		}
		return p
	}
	for _, key := range []string{"packages", "extensions", "skills", "prompts", "themes"} {
		raw, ok := s[key]
		if !ok {
			continue
		}
		var list []any
		if err := json.Unmarshal(raw, &list); err != nil {
			return fmt.Errorf("settings.json %s: %w", key, err)
		}
		for i, e := range list {
			switch e := e.(type) {
			case string:
				list[i] = abs(e)
			case map[string]any:
				if src, ok := e["source"].(string); ok {
					e["source"] = abs(src)
				}
			}
		}
		if s[key], err = json.Marshal(list); err != nil {
			return err
		}
	}
	return writeJSON(filepath.Join(dir, "settings.json"), s)
}
