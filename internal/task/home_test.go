package task

import (
	"os"
	"slices"
	"syscall"
	"testing"

	"github.com/minhtri2710/munsu/internal/store"
)

func TestStrays(t *testing.T) {
	task := func(t *testing.T, h store.Home, n string) {
		if err := os.MkdirAll(h.Tasks(n), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(h.Tasks(n, "task.yaml"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		row           string
		setup         func(t *testing.T, h store.Home)
		isTask, stray bool
	}{
		{"a task", func(t *testing.T, h store.Home) { task(t, h, "x") }, true, false},
		{"a dot dir with task.yaml", func(t *testing.T, h store.Home) { task(t, h, ".x") }, false, false},
		{"a regular file", func(_ *testing.T, h store.Home) {
			os.MkdirAll(h.Tasks(), 0o700)
			os.WriteFile(h.Tasks("x"), nil, 0o600)
		}, false, true},
		{"a link to a task", func(t *testing.T, h store.Home) {
			task(t, h, ".real")
			os.Symlink(h.Tasks(".real"), h.Tasks("x"))
		}, false, true},
		{"a dir with no task.yaml", func(_ *testing.T, h store.Home) { os.MkdirAll(h.Tasks("x"), 0o700) }, false, true},
		{"a dir with no task.yaml a start holds", func(t *testing.T, h store.Home) {
			if err := os.MkdirAll(h.Tasks("x"), 0o700); err != nil {
				t.Fatal(err)
			}
			lk, err := store.LockTasks(h, []string{"x"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(lk.Unlock)
		}, false, false},
		{"a task a start holds", func(t *testing.T, h store.Home) {
			task(t, h, "x")
			f, err := os.Open(h.Tasks("x"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { f.Close() })
			if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
				t.Fatal(err)
			}
		}, true, false},
		{"no tasks dir", func(*testing.T, store.Home) {}, false, false},
	} {
		t.Run(tc.row, func(t *testing.T) {
			h := store.Home{Root: t.TempDir()}
			tc.setup(t, h)
			s, err := strays(h)
			if err != nil || IsTask(h, "x") != tc.isTask || slices.Equal(s, []string{"x"}) != tc.stray || !tc.stray && len(s) != 0 {
				t.Fatalf("IsTask %v, strays %q, %v", IsTask(h, "x"), s, err)
			}
		})
	}
}
