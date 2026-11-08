package asset

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

type Kind struct {
	Builtin fs.FS
	Dir     string
	Ext     string
	Read    func(path string) ([]byte, error)
}

// BuiltIn is the source a built-in layout, harness or plugin is listed with.
const BuiltIn = "built-in"

var ErrNotPlain = fmt.Errorf("not a plain file name: %w", fs.ErrNotExist)

func Plain(name string) bool {
	return name != "" && !strings.Contains(name, "/") && !strings.HasPrefix(name, ".")
}

func (k Kind) Load(dir, name string) (data []byte, builtin bool, err error) {
	if !Plain(name) {
		return nil, false, ErrNotPlain
	}
	data, err = k.Read(filepath.Join(dir, name+k.Ext))
	if !errors.Is(err, fs.ErrNotExist) || k.Builtin == nil {
		return data, false, err
	}
	data, err = fs.ReadFile(k.Builtin, path.Join(k.Dir, name+k.Ext))
	return data, err == nil, err
}

func (k Kind) List(dir string) []string {
	user, _ := os.ReadDir(dir)
	return k.names(user)
}

func (k Kind) Builtins() []string { return k.names(nil) }

func (k Kind) names(user []fs.DirEntry) []string {
	ents, _ := fs.ReadDir(k.Builtin, k.Dir)
	var out []string
	for _, d := range append(ents, user...) {
		if n, ok := strings.CutSuffix(d.Name(), k.Ext); ok && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}
