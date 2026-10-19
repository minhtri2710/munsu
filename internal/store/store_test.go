package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestWriteFileCrashBeforeRenameKeepsOldFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "task.yaml")
	if err := WriteFile(path, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	crashPoint = func() { panic("crash") }
	t.Cleanup(func() { crashPoint = func() {} })
	func() {
		defer func() { recover() }()
		WriteFile(path, []byte("new and much longer\n"), 0o600)
	}()
	if got, _ := os.ReadFile(path); string(got) != "old\n" {
		t.Fatalf("after crash: %q, want old content", got)
	}

	crashPoint = func() {}
	if err := WriteFile(path, []byte("new\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(path)
	got, _ := os.ReadFile(path)
	if string(got) != "new\n" || fi.Mode().Perm() != 0o640 {
		t.Fatalf("got %q %v", got, fi.Mode().Perm())
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 2 {
		t.Fatalf("want task.yaml plus the crashed write's temp file only: %v", ents)
	}
}

func TestReadNoFollow(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "verdict")
	os.WriteFile(file, []byte("PASS"), 0o600)
	link := filepath.Join(dir, "link")
	os.Symlink(file, link)

	for _, tc := range []struct {
		name, path string
		max        int64
		refuse     string
	}{
		{"symlink refused", link, 64, "too many levels of symbolic links"},
		{"regular file read", file, 64, ""},
		{"over cap refused", file, 3, "is over 3 bytes"},
		{"at cap read", file, 4, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := ReadNoFollow(tc.path, tc.max)
			if tc.refuse == "" {
				if err != nil || string(data) != "PASS" {
					t.Fatalf("got %q, %v", data, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.refuse) {
				t.Fatalf("err %v, want %q", err, tc.refuse)
			}
			if tc.path == link && !errors.Is(err, syscall.ELOOP) {
				t.Fatalf("symlink err %v is not ELOOP", err)
			}
		})
	}
}

func flockNB(t *testing.T, path string) (*os.File, bool) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		f.Close()
		return nil, false
	}
	return f, true
}

func TestLockTasksRootBeforeLeafAndBlocks(t *testing.T) {
	h := Home{Root: t.TempDir()}
	for _, id := range []string{"root", "leaf"} {
		os.MkdirAll(h.Path("tasks", id), 0o700)
	}
	leaf, ok := flockNB(t, h.Path("tasks", "leaf"))
	if !ok {
		t.Fatal("leaf not lockable")
	}

	got := make(chan *Lock)
	go func() {
		l, err := LockTasks(h, []string{"root", "leaf"})
		if err != nil {
			t.Error(err)
		}
		got <- l
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		f, ok := flockNB(t, h.Path("tasks", "root"))
		if !ok {
			break
		}
		f.Close()
		if time.Now().After(deadline) {
			t.Fatal("root never locked while leaf was held")
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-got:
		t.Fatal("LockTasks acquired leaf while another holder had it")
	case <-time.After(100 * time.Millisecond):
	}

	leaf.Close()
	l := <-got
	second := make(chan *Lock)
	go func() {
		l2, err := LockTasks(h, []string{"leaf"})
		if err != nil {
			t.Error(err)
		}
		second <- l2
	}()
	select {
	case <-second:
		t.Fatal("second LockTasks holder acquired leaf")
	case <-time.After(100 * time.Millisecond):
	}
	l.Unlock()
	(<-second).Unlock()
	for _, id := range []string{"root", "leaf"} {
		f, ok := flockNB(t, h.Path("tasks", id))
		if !ok {
			t.Fatalf("%s still locked after Unlock", id)
		}
		f.Close()
	}
}

func TestConfig(t *testing.T) {
	h := Home{Root: filepath.Join(t.TempDir(), ".munsu")}
	c, err := LoadConfig(h)
	if err != nil || c.MaxTasks != 16 {
		t.Fatalf("missing config: %+v, %v", c, err)
	}
	c.Plugins.Enabled = []string{"acme-forge"}
	c.Plugins.Pins = map[string]Pin{"acme-forge": {Manifest: "aa", Exec: "bb"}}
	c.Projects = map[string]Project{"munsu": {
		Path: "/src/munsu", Fence: "off", FenceRoles: map[string]string{"reviewer": "off"},
		CacheEnv: []string{"GOMODCACHE"}, PluginKeys: map[string]map[string]any{"acme-forge": {"repo": "o/r"}},
	}}
	if err := SaveConfig(h, c); err != nil {
		t.Fatal(err)
	}
	back, err := LoadConfig(h)
	if err != nil || back.Projects["munsu"].FenceRoles["reviewer"] != "off" ||
		back.Projects["munsu"].PluginKeys["acme-forge"]["repo"] != "o/r" || back.Plugins.Pins["acme-forge"].Exec != "bb" {
		t.Fatalf("round trip: %+v, %v", back, err)
	}

	for _, tc := range []struct {
		name, yaml, refuse string
	}{
		{"unknown project key refused", "projects:\n  p:\n    path: /p\n    fence_role: {reviewer: off}\n", "field fence_role not found"},
		{"known project key loads", "projects:\n  p:\n    path: /p\n    fence_roles: {reviewer: off}\n", ""},
		{"unknown top key refused", "maxtasks: 3\n", "field maxtasks not found"},
		{"known top key loads", "max_tasks: 3\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			os.WriteFile(h.Path("config.yaml"), []byte(tc.yaml), 0o600)
			_, err := LoadConfig(h)
			if tc.refuse == "" && err != nil {
				t.Fatal(err)
			}
			if tc.refuse != "" && (err == nil || !strings.Contains(err.Error(), tc.refuse)) {
				t.Fatalf("err %v, want %q", err, tc.refuse)
			}
		})
	}
}

func TestFilteredPATH(t *testing.T) {
	roots := []string{"/h/.munsu/tasks/t/seats/w/rw", "/h/.munsu/trees/t-w"}
	for _, tc := range []struct{ in, want string }{
		{"/usr/bin:.:/bin", "/usr/bin:/bin"},
		{"bin:/usr/bin", "/usr/bin"},
		{"/usr/bin::/bin:", "/usr/bin:/bin"},
		{"/h/.munsu/trees/t-w/bin:/usr/bin", "/usr/bin"},
		{"/h/.munsu/tasks/t/seats/w/rw:/usr/bin", "/usr/bin"},
		{"/h/.munsu/trees/t-w/../../../usr/bin", "/h/.munsu/trees/t-w/../../../usr/bin"},
		{"/h/.munsu/trees/t-wx/bin", "/h/.munsu/trees/t-wx/bin"},
		{"/h/.munsu/bin:/opt/bin", "/h/.munsu/bin:/opt/bin"},
	} {
		if got := FilteredPATH(tc.in, roots); got != tc.want {
			t.Errorf("FilteredPATH(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestPath(t *testing.T) {
	t.Setenv("HOME", "/x")
	h, err := Open()
	if err != nil || h.Path("tasks", "a") != "/x/.munsu/tasks/a" {
		t.Fatalf("%+v %v", h, err)
	}
}
