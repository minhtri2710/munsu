// Package asset reads the files a user may add to a dir of the munsu home, each by a plain name,
// with munsu's built-in file of that name standing in when the user dir has none.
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

// Kind is one kind of file: its built-ins, if any, sit in Builtin under Dir; each file's name
// ends in Ext; Read reads a user file.
type Kind struct {
	Builtin fs.FS
	Dir     string
	Ext     string
	Read    func(path string) ([]byte, error)
}

// ErrNotPlain is the error for a name that is not a plain file name. It reads as missing: such a
// name is never looked up.
var ErrNotPlain = fmt.Errorf("not a plain file name: %w", fs.ErrNotExist)

// Plain says whether name is a plain file name: not empty, in no dir and not hidden.
func Plain(name string) bool {
	return name != "" && !strings.Contains(name, "/") && !strings.HasPrefix(name, ".")
}

// Load reads name's file from dir, or the built-in one when dir has none, and says whether what
// it read is the built-in one.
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

// List lists the names of the built-in files and dir's, sorted.
func (k Kind) List(dir string) []string {
	user, _ := os.ReadDir(dir)
	return k.names(user)
}

// Builtins lists the names of the built-in files, sorted.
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
