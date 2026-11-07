package task

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/store"
)

// TestLoadAvgReadsHost reads this host's load the way max_load does: /proc/loadavg on linux,
// sysctl vm.loadavg on darwin, in any locale of the caller.
func TestLoadAvgReadsHost(t *testing.T) {
	for _, lc := range []string{"C", "de_DE.UTF-8"} {
		t.Run(lc, func(t *testing.T) {
			t.Setenv("LC_ALL", lc)
			if l, err := loadAvg(); err != nil || l < 0 {
				t.Fatalf("load %v: %v", l, err)
			}
		})
	}
}

func TestRolePrompt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, file string
		make       func(path string)
		err        string // {dir} is the prompts dir
	}{
		{"prompts file missing", "rules.md", func(string) {}, "prompts file rules.md for role reviewer…rules.md is not in {dir}/…munsu config edit"},
		{"prompts file is a symlink", "rules.md", func(p string) { os.Symlink("/etc/hosts", p) }, "prompts file rules.md for role reviewer…{dir}/rules.md is a symbolic link"},
		{"prompts file present", "rules.md", func(p string) { os.WriteFile(p, []byte("rules"), 0o600) }, ""},
		{"prompts file named by a bare slash", "/", func(string) {}, `prompts file / for role reviewer…"/" is not a plain file name in {dir}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.e.Config.Prompts = []store.Prompt{{File: tc.file, Roles: []string{"reviewer"}}}
			dir := f.e.Home.Path("prompts")
			os.MkdirAll(dir, 0o700)
			tc.make(filepath.Join(dir, tc.file))
			_, err := f.e.rolePrompt("reviewer", nil)
			want(t, err, strings.ReplaceAll(tc.err, "{dir}", dir))
		})
	}
}
