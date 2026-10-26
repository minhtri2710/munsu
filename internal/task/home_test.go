package task

import (
	"os"
	"slices"
	"syscall"
	"testing"

	"github.com/minhtri2710/munsu/internal/store"
)

// TestStrays: a task is a non-dot real dir holding task.yaml; every other non-dot name is a
// stray, except a dir a start holds by its flock.
func TestStrays(t *testing.T) {
	task := func(h store.Home, n string) {
		os.MkdirAll(h.Path("tasks", n), 0o700)
		os.WriteFile(h.Path("tasks", n, "task.yaml"), nil, 0o600)
	}
	for _, tc := range []struct {
		row           string
		setup         func(t *testing.T, h store.Home)
		isTask, stray bool
	}{
		{"a task", func(_ *testing.T, h store.Home) { task(h, "x") }, true, false},
		{"a dot dir with task.yaml", func(_ *testing.T, h store.Home) { task(h, ".x") }, false, false},
		{"a regular file", func(_ *testing.T, h store.Home) {
			os.MkdirAll(h.Path("tasks"), 0o700)
			os.WriteFile(h.Path("tasks", "x"), nil, 0o600)
		}, false, true},
		{"a link to a task", func(_ *testing.T, h store.Home) {
			task(h, ".real")
			os.Symlink(h.Path("tasks", ".real"), h.Path("tasks", "x"))
		}, false, true},
		{"a dir with no task.yaml", func(_ *testing.T, h store.Home) { os.MkdirAll(h.Path("tasks", "x"), 0o700) }, false, true},
		{"a dir with no task.yaml a start holds", func(t *testing.T, h store.Home) {
			os.MkdirAll(h.Path("tasks", "x"), 0o700)
			lk, err := store.LockTasks(h, []string{"x"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(lk.Unlock)
		}, false, false},
		{"a task a start holds", func(t *testing.T, h store.Home) {
			task(h, "x")
			f, _ := os.Open(h.Path("tasks", "x"))
			syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
			t.Cleanup(func() { f.Close() })
		}, true, false},
		{"no tasks dir", func(*testing.T, store.Home) {}, false, false},
	} {
		t.Run(tc.row, func(t *testing.T) {
			h := store.Home{Root: t.TempDir()}
			tc.setup(t, h)
			s, err := Strays(h)
			if err != nil || IsTask(h, "x") != tc.isTask || slices.Equal(s, []string{"x"}) != tc.stray || !tc.stray && len(s) != 0 {
				t.Fatalf("IsTask %v, Strays %q, %v", IsTask(h, "x"), s, err)
			}
		})
	}
}
