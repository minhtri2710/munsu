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
	"sync"

	"github.com/minhtri2710/munsu/internal/store"
)

// ErrNoSession refuses a resume whose session_dir holds no session file: the harness would
// start an empty session and drop the seat's history.
var ErrNoSession = errors.New("no session file to resume")

func (a *Adapter) Resumable(s Spawn) error {
	x := &expander{a: a, s: s}
	dir := x.expand(a.SessionDir)
	if x.err != nil || !s.Resume || a.SessionDir == "" {
		return x.err
	}
	if ok, err := hasSession(s.CfgDir, dir); err != nil {
		return fmt.Errorf("harness %s: %w", a.Name, err)
	} else if !ok {
		return fmt.Errorf("harness %s: %s: %w", a.Name, dir, ErrNoSession)
	}
	return nil
}

// cfg/ is seat-writable: dirs are re-made when they are not real dirs, and files are replaced
// by a temp file plus rename. Every step goes through rt, a root that holds s.CfgDir and that no
// seat can replace (the task dir), so a link a seat plants or swaps in, in cfg/ or above it,
// cannot carry a write out of rt.
func (a *Adapter) Prepare(s Spawn, rt *os.Root) error {
	x := &expander{a: a, s: s}
	x.argv()
	x.env(nil) // an env_pass value names no asset
	if err := cmp.Or(x.err, a.Resumable(s)); err != nil {
		return err
	}
	return a.writeAssets(rt, s.CfgDir, x.assets)
}

// PrepareCut is the command that writes the cut copy s asks for: the adapter's command, the
// seat's isolation and session_rewind, with none of the args that install munsu's hooks in a
// seat. It writes the files that isolation names, as a launch does.
func (a *Adapter) PrepareCut(s Spawn, rt *os.Root) ([]string, error) {
	x := &expander{a: a, s: s}
	var iso []string
	if s.Isolate {
		iso = a.Isolate.Argv
	}
	argv := x.all(slices.Concat(a.Command, iso, a.SessionRewind))
	if x.err != nil {
		return nil, x.err
	}
	return argv, a.writeAssets(rt, s.CfgDir, x.assets)
}

// writeAssets writes the named assets into cfg dir dir, which is inside rt.
func (a *Adapter) writeAssets(rt *os.Root, dir string, names []string) error {
	cfg, err := filepath.Rel(rt.Name(), dir)
	if err != nil || !filepath.IsLocal(cfg) {
		return fmt.Errorf("harness %s: cfg dir %s is not inside %s", a.Name, dir, rt.Name())
	}
	if err := mkdirOwn(rt, cfg); err != nil {
		return err
	}
	for _, name := range names {
		if err := writeTree(rt, a.assets, name, cfg); err != nil {
			return err
		}
	}
	return nil
}

// hasSession reports a regular *.jsonl file, the form omp names its sessions, in dir,
// reached from cfg without following a link. A dir it cannot read gives its error, never no
// session, so a resume is not refused toward --fresh, which drops the seat's history.
func hasSession(cfg, dir string) (bool, error) {
	rel, err := filepath.Rel(cfg, dir)
	if err != nil || !filepath.IsLocal(rel) {
		return false, fmt.Errorf("session dir %s is not inside %s", dir, cfg)
	}
	for _, e := range strings.Split(rel, string(filepath.Separator)) {
		cfg = filepath.Join(cfg, e)
		if fi, err := os.Lstat(cfg); errors.Is(err, fs.ErrNotExist) || err == nil && !fi.IsDir() {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	ents, err := os.ReadDir(cfg)
	return slices.ContainsFunc(ents, func(d fs.DirEntry) bool {
		return d.Type().IsRegular() && strings.HasSuffix(d.Name(), ".jsonl")
	}), err
}

var plantRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^\{asset:([^{}]+)/\}$`) })

// Plant writes the plant asset into the root rt.
func (a *Adapter) Plant(rt *os.Root) error {
	m := plantRe().FindStringSubmatch(a.Isolate.Plant)
	if m == nil {
		return fmt.Errorf("harness %s: plant %q is not a dir asset", a.Name, a.Isolate.Plant)
	}
	sub, err := fs.Sub(a.assets, m[1])
	if err != nil {
		return err
	}
	return writeTree(rt, sub, ".", ".")
}

// writeTree writes the files of fsys below root into dst, relative to rt.
func writeTree(rt *os.Root, fsys fs.FS, root, dst string) error {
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
			return mkdirOwn(rt, out)
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		return store.WriteFileAt(rt, out, data, 0o644)
	})
}

// mkdirOwn makes dir, relative to rt, a real dir: whatever else is there, a link included, is
// removed first.
func mkdirOwn(rt *os.Root, dir string) error {
	fi, err := rt.Lstat(dir)
	switch {
	case err == nil && fi.IsDir():
		return nil
	case err == nil:
		if err := rt.Remove(dir); err != nil {
			return err
		}
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	return rt.Mkdir(dir, 0o700)
}
