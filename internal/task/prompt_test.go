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
		name string
		make func(path string)
		err  string // {dir} is the prompts dir
	}{
		{"prompts file missing", func(string) {}, "config.yaml prompts file rules.md for role reviewer: rules.md is not in {dir}/; add it there, or drop it from prompts with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor"},
		{"prompts file is a symlink", func(p string) { os.Symlink("/etc/hosts", p) },
			"config.yaml prompts file rules.md for role reviewer: {dir}/rules.md is a symbolic link, not a regular file; replace it with a regular file"},
		{"prompts file present", func(p string) { os.WriteFile(p, []byte("rules"), 0o600) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.e.Config.Prompts = []store.Prompt{{File: "rules.md", Roles: []string{"reviewer"}}}
			dir := f.e.Home.Path("prompts")
			os.MkdirAll(dir, 0o700)
			tc.make(filepath.Join(dir, "rules.md"))
			_, err := f.e.rolePrompt("reviewer", nil)
			if want := strings.ReplaceAll(tc.err, "{dir}", dir); want == "" && err != nil || want != "" && (err == nil || err.Error() != want) {
				t.Fatalf("err %v, want %q", err, want)
			}
		})
	}
}
