package harness

import (
	"cmp"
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
// and env name into cfg/. cfg/ is seat-writable: dirs are re-made when they are not real
// dirs, and files are replaced by CreateTemp plus rename, so a planted link is never followed.
func (a *Adapter) Prepare(s Spawn) error {
	x := &expander{a: a, s: s}
	x.argv()
	x.env(nil) // an env_pass value names no asset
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
	return nil
}

// Lead writes the assets lead_args names into dir, a dir under the home no seat writes, and
// returns the argv munsu lead runs: command, then lead_args.
func (a *Adapter) Lead(dir string) ([]string, error) {
	x := &expander{a: a, s: Spawn{CfgDir: dir}}
	argv := x.all(slices.Concat(a.Command, a.LeadArgs))
	if x.err != nil {
		return nil, x.err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	for _, name := range x.assets {
		if err := writeTree(a.assets, name, dir); err != nil {
			return nil, err
		}
	}
	return argv, nil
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
		return store.WriteFile(out, data, 0o644)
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
