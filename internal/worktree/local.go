package worktree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/minhtri2710/munsu/internal/store"
)

// LocalMax is the most bytes a file ReadLocal reads may hold.
const LocalMax = 1 << 20

// Local is a file of the primary that git ignores there, as Place writes it in a tree.
type Local struct {
	name string
	data []byte
	mode fs.FileMode
}

// ReadLocal reads names, clean relative paths, from the checkout at g.Dir for a tree at sha: each a
// regular file reached through no link, that git ignores and neither the checkout nor sha tracks.
// An error names the file and never holds what is in it.
func ReadLocal(ctx context.Context, g Git, sha string, names []string) ([]Local, error) {
	if len(names) == 0 {
		return nil, nil
	}
	rt, err := os.OpenRoot(g.Dir)
	if err != nil {
		return nil, err
	}
	defer rt.Close()
	ls := make([]Local, 0, len(names))
	for _, n := range names {
		l, err := readLocal(rt, n)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", n, err)
		}
		out, err := g.Run(ctx, "--literal-pathspecs", "ls-files", "--", n)
		if err == nil && out == "" {
			out, err = g.Run(ctx, "ls-tree", "--name-only", sha, "--", n)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", n, err)
		}
		if out != "" {
			return nil, fmt.Errorf("%s: git tracks it, so a tree has it already", n)
		}
		if _, err := g.Run(ctx, "check-ignore", "-q", "--", n); NoRef(err) {
			return nil, fmt.Errorf("%s: git does not ignore it there, so a seat's commit could take it", n)
		} else if err != nil {
			return nil, fmt.Errorf("%s: %w", n, err)
		}
		ls = append(ls, l)
	}
	return ls, nil
}

func readLocal(rt *os.Root, name string) (Local, error) {
	if err := noLinks(rt, name); err != nil {
		return Local{}, err
	}
	f, err := store.OpenNoFollowAt(rt, name, "")
	if err != nil {
		return Local{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return Local{}, err
	}
	data, err := io.ReadAll(io.LimitReader(f, LocalMax+1))
	if err != nil {
		return Local{}, err
	}
	if len(data) > LocalMax {
		return Local{}, fmt.Errorf("it is over %d bytes", LocalMax)
	}
	return Local{name, data, fi.Mode().Perm() &^ 0o077}, nil
}

// noLinks refuses a link at name or on the way to it in rt; a part that is not there is none.
func noLinks(rt *os.Root, name string) error {
	for i := range len(name) + 1 {
		if i < len(name) && name[i] != '/' {
			continue
		}
		fi, err := rt.Lstat(name[:i])
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s is a link", name[:i])
		}
	}
	return nil
}

// Place writes ls in the new tree at path. It replaces nothing the tree has and follows no link.
func Place(path string, ls []Local) error {
	if len(ls) == 0 {
		return nil
	}
	rt, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer rt.Close()
	for _, l := range ls {
		err := noLinks(rt, l.name)
		if err == nil {
			err = rt.MkdirAll(filepath.Dir(l.name), 0o755)
		}
		var f *os.File
		if err == nil {
			f, err = rt.OpenFile(l.name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, l.mode)
		}
		if err == nil {
			_, err = f.Write(l.data)
			err = errors.Join(err, f.Close())
		}
		if err != nil {
			return fmt.Errorf("%s: %w", l.name, err)
		}
	}
	return nil
}

// Commits names the commits of rng that touch one of names, a file added and then removed included.
func (g Git) Commits(ctx context.Context, rng string, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	out, err := g.Run(ctx, append([]string{"--literal-pathspecs", "log", "--full-history", "--format=%h", rng, "--"}, names...)...)
	return strings.Fields(out), err
}
