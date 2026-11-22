package task

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/minhtri2710/munsu/internal/store"
)

func isClaimed(t *testing.T, h store.Home, name, seat string) bool {
	held, err := Claimed(h, name, seat)
	if err != nil {
		t.Error(err)
	}
	return held
}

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

// TestScanBad: a task.yaml that does not parse leaves its dir out of Scan and List, beside the
// tasks that load, and a Load of its id names the record.
func TestScanBad(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		row, yaml, err string
		link           bool
	}{
		{"an empty task.yaml", "", "crash/task.yaml does not parse: EOF; fix or restore HOME/task.yaml; only if its seats no longer run, move HOME out of TASKS", false},
		{"a truncated task.yaml", "id: crash\nuuid: d43b5f99-dd", "crash/layout.yaml: no such file", false},
		{"another id", "id: other\n", "no task crash: HOME holds task other; if a seat asked, it outlived its task, so end it; otherwise if it is task other's own record, rename it to TASKS/other; otherwise only if its seats no longer run, move HOME out of TASKS", false},
		{"another id, whose dir exists", "id: t1\n", "holds task t1; if a seat asked, it outlived its task, so end it; otherwise it is a copy of task t1, whose own record stays; move HOME out of TASKS", false},
		{"a task.yaml that cannot be read", "id: crash\n", "crash/task.yaml is a symbolic link", true},
	} {
		t.Run(tc.row, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.mustStart("t1")
			real, rec := filepath.Join(f.e.Home.Root, "real.yaml"), f.e.Home.Tasks("crash", "task.yaml")
			err := errors.Join(os.MkdirAll(f.e.Home.Tasks("crash"), 0o700), os.WriteFile(real, []byte(tc.yaml), 0o600))
			if tc.link {
				err = errors.Join(err, os.Symlink(real, rec))
			} else {
				err = errors.Join(err, os.Rename(real, rec))
			}
			if err != nil {
				t.Fatal(err)
			}
			ts, bad, err := Scan(f.e)
			if err != nil || len(ts) != 1 || ts[0].ID != "t1" || len(bad) != 1 || bad[0].Dir != f.e.Home.Tasks("crash") {
				t.Fatalf("Scan = %d tasks, %+v, %v", len(ts), bad, err)
			}
			if ls, err := List(f.e); err != nil || len(ls) != 1 {
				t.Fatalf("List = %d tasks, %v", len(ls), err)
			}
			_, err = Load(f.e, "crash")
			want(t, err, strings.NewReplacer("HOME", f.e.Home.Tasks("crash"), "TASKS", f.e.Home.Tasks()).Replace(tc.err))
		})
	}
}
