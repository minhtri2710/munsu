package store

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// TestWriteFileNamesTarget: a write into a missing dir names the file it writes, not its temp
// file, and is still a missing-file error.
func TestWriteFileNamesTarget(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct{ path, want string }{
		{filepath.Join(dir, "gone", "f"), "write " + filepath.Join(dir, "gone", "f") + ": no such file or directory"},
		{filepath.Join(dir, "f"), ""},
	} {
		err := WriteFile(c.path, nil, 0o600)
		if c.want == "" && err != nil || c.want != "" && (err == nil || err.Error() != c.want || !errors.Is(err, fs.ErrNotExist)) {
			t.Errorf("WriteFile(%s): %v, want %q", c.path, err, c.want)
		}
	}
}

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

	// Each write and move into place then fsyncs the dir that holds the new entry, and a move the
	// dir it left; each dir here is one call's own, so a call that drops its fsync is named. A
	// failed fsync comes after the entry is in place, so the call still succeeds.
	wd, ed, from, to, ld, xd := filepath.Join(dir, "w"), filepath.Join(dir, "e"), filepath.Join(dir, "from"), filepath.Join(dir, "to"), filepath.Join(dir, "l"), filepath.Join(dir, "x")
	for _, d := range []string{wd, ed, from, to, ld, xd, filepath.Join(dir, "empty")} {
		os.Mkdir(d, 0o700)
	}
	os.WriteFile(filepath.Join(from, "m"), nil, 0o600)
	os.WriteFile(filepath.Join(xd, "dup"), nil, 0o600)
	synced := map[string][]string{}
	sync := syncDir
	syncDir = func(rt *os.Root, d string) error {
		abs := d
		if rt != nil {
			abs = filepath.Join(rt.Name(), d)
		}
		abs, _ = filepath.EvalSymlinks(abs)
		ents, _ := os.ReadDir(abs)
		synced[abs] = []string{}
		for _, e := range ents {
			synced[abs] = append(synced[abs], e.Name())
		}
		return errors.New("fsync failed")
	}
	t.Cleanup(func() { syncDir = sync })
	if err := WriteFile(filepath.Join(wd, "f"), []byte("x\n"), 0o600); err != nil {
		t.Error(err)
	}
	if err := WriteFileExcl(filepath.Join(ed, "excl"), nil, 0o600); err != nil {
		t.Error(err)
	}
	if err := Rename(dir, filepath.Join(from, "m"), filepath.Join(to, "moved")); err != nil {
		t.Error(err)
	}
	if err := Link(filepath.Join(to, "moved"), filepath.Join(ld, "linked")); err != nil {
		t.Error(err)
	}
	// An existing name is fs.ErrExist; a link that made it may have died before its fsync.
	if err := Link(filepath.Join(to, "moved"), filepath.Join(xd, "dup")); !errors.Is(err, fs.ErrExist) {
		t.Errorf("link onto an existing name: %v, want fs.ErrExist", err)
	}
	// A dir at newpath, even an empty one rename(2) would replace, is fs.ErrExist: a stop takes
	// the next second for its record then.
	if err := Rename(dir, from, filepath.Join(dir, "empty")); !errors.Is(err, fs.ErrExist) || !strings.Contains(fmt.Sprint(err), "rename "+from+" "+filepath.Join(dir, "empty")) {
		t.Errorf("rename onto an empty dir: %v, want fs.ErrExist naming both paths", err)
	}
	rdir, _ := filepath.EvalSymlinks(dir)
	for d, want := range map[string]string{"w": "f", "e": "excl", "to": "moved", "from": "", "l": "linked", "x": "dup"} {
		names, ok := synced[filepath.Join(rdir, d)]
		if !ok || want != "" && !slices.Contains(names, want) || want == "" && len(names) != 0 {
			t.Errorf("dir %s: fsynced %v holding %v, want it fsynced holding %q", d, ok, names, want)
		}
	}
}

func TestWriteFileExcl(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "done")
	if err := WriteFileExcl(path, []byte("first\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileExcl(path, []byte("second\n"), 0o640); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("second write: %v, want fs.ErrExist", err)
	}
	got, _ := os.ReadFile(path)
	fi, _ := os.Stat(path)
	if string(got) != "first\n" || fi.Mode().Perm() != 0o640 {
		t.Fatalf("got %q %v", got, fi.Mode().Perm())
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 1 {
		t.Fatalf("want done only: %v", ents)
	}
	if err := WriteFileExcl(filepath.Join(dir, "gone", "f"), nil, 0o600); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("write into a missing dir: %v", err)
	}
}

func TestReadNoFollow(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "verdict")
	os.WriteFile(file, []byte("PASS"), 0o600)
	link := filepath.Join(dir, "link")
	os.Symlink(file, link)
	done := filepath.Join(dir, "done")
	os.WriteFile(done, []byte("PASS"), 0o600)
	fifo := filepath.Join(dir, "busy")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, path string
		max        int64
		refuse     string
	}{
		{"symlink refused", link, 64, link + " is a symbolic link, not a regular file; replace it with a regular file"},
		{"regular file read", file, 64, ""},
		{"fifo refused", fifo, 64, fifo + " is not a regular file; replace it with a regular file"},
		{"regular seat file read", done, 64, ""},
		{"over cap refused", file, 3, "is over 3 bytes"},
		{"at cap read", file, 4, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var data []byte
			var err error
			read := make(chan struct{})
			go func() { data, err = ReadNoFollow(tc.path, tc.max); close(read) }()
			select {
			case <-read:
			case <-time.After(2 * time.Second):
				t.Fatal("ReadNoFollow blocked")
			}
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
	// A child forked while l is held keeps root's fd until its exec; Unlock frees root regardless.
	dup, _ := syscall.Dup(int(l.fds[0].Fd()))
	defer syscall.Close(dup)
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

func TestLockTasksRefusesNonDirectory(t *testing.T) {
	for _, tc := range []struct {
		name, id string
		refuse   []error
	}{
		// Linux reports ENOTDIR for a symlink opened with O_NOFOLLOW|O_DIRECTORY; darwin, ELOOP.
		{"symlink task refused", "link", []error{syscall.ELOOP, syscall.ENOTDIR}},
		{"file task refused", "file", []error{syscall.ENOTDIR}},
		{"directory task locks", "leaf", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := Home{Root: t.TempDir()}
			os.MkdirAll(h.Path("tasks", "root"), 0o700)
			os.MkdirAll(h.Path("tasks", "leaf"), 0o700)
			os.MkdirAll(h.Path("elsewhere"), 0o700)
			os.Symlink(h.Path("elsewhere"), h.Path("tasks", "link"))
			os.WriteFile(h.Path("tasks", "file"), nil, 0o600)
			l, err := LockTasks(h, []string{"root", tc.id})
			if tc.refuse == nil {
				if err != nil {
					t.Fatal(err)
				}
				l.Unlock()
				return
			}
			if err == nil {
				l.Unlock()
				t.Fatalf("LockTasks(root, %s) locked, want refused", tc.id)
			}
			if !slices.ContainsFunc(tc.refuse, func(e error) bool { return errors.Is(err, e) }) {
				t.Fatalf("err %v, want one of %v", err, tc.refuse)
			}
			f, ok := flockNB(t, h.Path("tasks", "root"))
			if !ok {
				t.Fatal("root still locked after refusal")
			}
			f.Close()
		})
	}
}

func TestConfig(t *testing.T) {
	h := Home{Root: filepath.Join(t.TempDir(), ".munsu")}
	c, err := LoadConfig(h)
	if err != nil || c.MaxTasks != 16 {
		t.Fatalf("missing config: %+v, %v", c, err)
	}
	c.Plugins.Enabled = []string{"acme-forge"}
	c.Plugins.Pins = map[string]Pin{"acme-forge": {Manifest: "aa", Exec: "bb", Quarantine: "exec changed"}}
	c.Projects = map[string]Project{"munsu": {
		Path: "/src/munsu", DisabledPlugins: []string{"notify"},
		CacheEnv: []string{"GOMODCACHE"}, PluginKeys: map[string]map[string]any{"acme-forge": {"repo": "o/r"}},
	}}
	if _, err := UpdateConfig(h, func(got *Config) error { *got = *c; return nil }); err != nil {
		t.Fatal(err)
	}
	back, err := LoadConfig(h)
	if err != nil ||
		back.Projects["munsu"].PluginKeys["acme-forge"]["repo"] != "o/r" || back.Plugins.Pins["acme-forge"].Exec != "bb" ||
		back.Plugins.Pins["acme-forge"].Quarantine != "exec changed" || !slices.Equal(back.Projects["munsu"].DisabledPlugins, []string{"notify"}) {
		t.Fatalf("round trip: %+v, %v", back, err)
	}

	for _, tc := range []struct {
		name, yaml, refuse string
	}{
		{"unknown project key refused", "projects:\n  p:\n    path: /p\n    cacheenv: [GOCACHE]\n", "line 4: cacheenv is not a key in a project"},
		{"known project key loads", "projects:\n  p:\n    path: /p\n    cache_env: [GOCACHE]\n", ""},
		{"known disabled_plugins key loads", "projects:\n  p:\n    disabled_plugins: [notify]\n", ""},
		{"unknown top keys refused, one line each", "maxtasks: 3\nmaxload: 1\n", "config.yaml: yaml: line 1: maxtasks is not a key at the top level\nyaml: line 2: maxload is not a key at the top level"},
		{"top key under defaults refused", "defaults:\n  max_tasks: 3\n", "line 2: max_tasks is not a key under defaults; it goes at the top level"},
		{"known top key loads", "max_tasks: 3\n", ""},
		{"negative max_load refused", "max_load: -1\n", "max_load -1 is not a number >= 0; set a load per CPU such as 2, or remove it"},
		{"NaN max_load refused", "max_load: .nan\n", "max_load NaN is not a number >= 0"},
		{"infinite max_load refused", "max_load: .inf\n", "max_load +Inf is not a number >= 0"},
		{"zero max_load loads", "max_load: 0\n", ""},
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
		{"/h/.munsu/trees:/usr/bin", "/h/.munsu/trees:/usr/bin"},
		{"/h/.munsu/trees/t-w/..bin:/usr/bin", "/usr/bin"},
		{"/h/.munsu/bin:/opt/bin", "/h/.munsu/bin:/opt/bin"},
	} {
		if got := FilteredPATH(tc.in, roots); got != tc.want {
			t.Errorf("FilteredPATH(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestPath(t *testing.T) {
	h, err := Open([]string{"HOME=/y", "HOME=/x"})
	if err != nil || h.Path("tasks", "a") != "/x/.munsu/tasks/a" {
		t.Fatalf("%+v %v", h, err)
	}
	if _, err := Open([]string{"HOME="}); err == nil {
		t.Fatal("an empty HOME opened a home")
	}
}

// TestInside: one blocking row and its nearest valid row per containment refusal. A refused
// RemoveAll removes nothing; a leaf link is refused by Inside, and RemoveAll unlinks it only.
func TestInside(t *testing.T) {
	for _, tc := range []struct {
		name, path, root string
		err, removeErr   string
		gone             string
	}{
		{"inside", "r/t/x", "r/t", "", "", "r/t/x"},
		{"the root itself", "r/t", "r/t", "R/t is not inside R/t", "is not inside", ""},
		{"the reviewer's probe t/..", "r/t/..", "r/t", "R/t/.. is not a clean path", "R/t/.. is not a clean path", ""},
		{"a link then ..", "r/t/out/../victim", "r/t", "R/t/out/../victim is not a clean path", "R/t/out/../victim is not a clean path", ""},
		{"parent is a link out", "r/t/out/keep", "r/t", "R/t/out/keep is not inside R/t", "is not inside", ""},
		{"parent is a link back in", "r/t/in/x", "r/t", "", "", "r/t/x"},
		{"leaf is a link", "r/t/leaf", "r/t", "R/t/leaf is not provably inside R/t: R/t/leaf is a link", "", "r/t/leaf"},
		{"root is a link", "r/rt/x", "r/rt", "R/rt is a link", "R/rt is a link", ""},
		{"root under a linked parent", "r/in/t/x", "r/in/t", "", "", "r/t/x"},
		{"relative path", "x", "r/t", "x is not an absolute path", "x is not an absolute path", ""},
		{"missing path", "r/t/none", "r/t", "no such file or directory", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _ := filepath.EvalSymlinks(t.TempDir())
			abs := func(p string) string {
				if p == "x" {
					return p
				}
				return dir + "/" + p
			}
			for _, d := range []string{"r/t/x", "o"} {
				os.MkdirAll(abs(d), 0o700)
			}
			os.WriteFile(abs("o/keep"), nil, 0o600)
			os.WriteFile(abs("r/sentinel"), nil, 0o600)
			os.MkdirAll(abs("victim"), 0o700)
			os.WriteFile(abs("victim/keep"), nil, 0o600)
			os.Symlink(abs("o"), abs("r/t/out"))
			os.Symlink(abs("r/t"), abs("r/t/in"))
			os.Symlink(abs("o"), abs("r/t/leaf"))
			os.Symlink(abs("r/t"), abs("r/rt"))
			os.Symlink(abs("r"), abs("r/in"))
			sub := strings.NewReplacer("R", abs("r"))
			check := func(err error, want string) {
				t.Helper()
				if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), sub.Replace(want))) {
					t.Fatalf("err %v, want %q", err, sub.Replace(want))
				}
			}
			got, err := Inside(abs(tc.path), abs(tc.root))
			check(err, tc.err)
			if err == nil && got != abs("r/t/x") {
				t.Fatalf("proven path %s, want %s", got, abs("r/t/x"))
			}
			if tc.name == "missing path" && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("missing path: %v is not fs.ErrNotExist", err)
			}
			check(RemoveAll(abs(tc.root), abs(tc.path)), tc.removeErr)
			for _, p := range []string{"r/t/x", "r/t/leaf", "o/keep", "r/sentinel", "victim/keep"} {
				if _, err := os.Lstat(abs(p)); (err == nil) == (p == tc.gone) {
					t.Errorf("%s: present %v, want gone %v", p, err == nil, p == tc.gone)
				}
			}
		})
	}
}

// TestReadYAMLNamesPathOnce: a read refusal already names its path; only a decode error gets
// the path prefix.
func TestReadYAMLNamesPathOnce(t *testing.T) {
	dir := t.TempDir()
	file, link := filepath.Join(dir, "f.yaml"), filepath.Join(dir, "link.yaml")
	os.WriteFile(file, []byte("a: 1\n"), 0o600)
	os.Symlink(file, link)
	for _, c := range []struct{ path, want string }{
		{link, link + " is a symbolic link, not a regular file; replace it with a regular file"},
		{file, ""},
	} {
		var v map[string]int
		err := ReadYAML(c.path, 64, &v)
		if c.want == "" && (err != nil || v["a"] != 1) || c.want != "" && (err == nil || err.Error() != c.want) {
			t.Errorf("ReadYAML(%s): %v, want %q", c.path, err, c.want)
		}
	}
}

// TestUpdateConfig: UpdateConfig writes config.yaml only for a change that loads, succeeds and
// differs, and a config.yaml that does not decode is kept. Only its own failure matches
// ErrUpdateConfig, never a change error. The file written decodes to the changed config.
func TestUpdateConfig(t *testing.T) {
	refused := errors.New("refused")
	dropScout := func(project string) func(*Config) error {
		return func(c *Config) error { delete(c.Projects[project].PluginKeys["f"], "scout"); return nil }
	}
	merged := "projects:\n  web: {path: /src/web, plugin_keys: {f: &base {max_load: 1}}}\n# mine\n<<: *base\nmax_tasks: 2 # own\n"
	for _, tc := range []struct {
		name, yaml string
		change     func(*Config) error
		err        error
		want       string
	}{
		{"config that does not decode is kept", "projects: [\n", func(c *Config) error { c.MaxTasks = 3; return nil }, ErrBadConfig, "projects: [\n"},
		{"config that decodes is written", "max_tasks: 2\n", func(c *Config) error { c.MaxTasks = 3; return nil }, nil, "max_tasks: 3\n"},
		{"change error writes nothing", "max_tasks: 2\n", func(c *Config) error { c.MaxTasks = 3; return refused }, refused, "max_tasks: 2\n"},
		{"no change writes nothing", "max_tasks: 2\n", func(*Config) error { return nil }, nil, "max_tasks: 2\n"},
		{"flow style and comments stay, only changed keys move", "# mine\ndefaults: {host: tmux}\nplugins:\n  enabled: [a]\nprojects:\n  app: {path: /src/app, plugin_keys: {f: {scout: off}}}\n",
			func(c *Config) error {
				p := c.Projects["app"]
				c.Defaults.Layout, p.Layout = "solo", "fleet"
				c.Plugins.Enabled = append(c.Plugins.Enabled, "b")
				delete(p.PluginKeys["f"], "scout")
				c.Projects["app"] = p
				return nil
			}, nil, "# mine\ndefaults: {host: tmux, layout: solo}\nplugins:\n  enabled: [a, b]\nprojects:\n  app: {path: /src/app, plugin_keys: {f: {}}, layout: fleet}\n"},
		{"a block sequence keeps its indent", "prompts:\n  - file: a.md\n    roles: [x]\nmax_tasks: 2\n", func(c *Config) error { c.MaxTasks = 3; return nil }, nil,
			"prompts:\n  - file: a.md\n    roles: [x]\nmax_tasks: 3\n"},
		{"an anchored block mapping keeps its indent", "labels: &l\n  lead: general\nmax_tasks: 2\n", func(c *Config) error { c.MaxTasks = 3; return nil }, nil,
			"labels: &l\n  lead: general\nmax_tasks: 3\n"},
		{"an emptied block mapping is written", "labels:\n  lead: general\nmax_tasks: 2\n", func(c *Config) error { delete(c.Labels, "lead"); return nil }, nil,
			"labels: {}\nmax_tasks: 2\n"},
		{"an anchored block sequence keeps its indent", "prompts: &p\n  - file: a.md\n    roles: [x]\nmax_tasks: 2\n", func(c *Config) error { c.MaxTasks = 3; return nil }, nil,
			"prompts: &p\n  - file: a.md\n    roles: [x]\nmax_tasks: 3\n"},
		{"a dropped anchor leaves its alias a plain value", "projects:\n  app: {path: /src/app, plugin_keys: {f: {scout: &o off}}}\n  web: {path: /src/web, plugin_keys: {f: {reviewer: *o}}}\n",
			dropScout("app"), nil, "projects:\n  app: {path: /src/app, plugin_keys: {f: {}}}\n  web: {path: /src/web, plugin_keys: {f: {reviewer: off}}}\n"},
		{"a change to an aliased value leaves the alias's project as it was", "projects:\n  app: {path: /src/app, plugin_keys: {f: &ro {scout: off}}}\n  web: {path: /src/web, plugin_keys: {f: *ro}}\n",
			func(c *Config) error { c.Projects["app"].PluginKeys["f"]["reviewer"] = "off"; return nil }, nil,
			"projects:\n  app: {path: /src/app, plugin_keys: {f: &ro {scout: off, reviewer: \"off\"}}}\n  web: {path: /src/web, plugin_keys: {f: {scout: off}}}\n"},
		{"a key from a merge key is dropped", "projects:\n  web: {path: /src/web, plugin_keys: {f: &fr {scout: off}}}\n  app: {path: /src/app, plugin_keys: {f: {<<: *fr}}}\n",
			dropScout("app"), nil, "projects:\n  web: {path: /src/web, plugin_keys: {f: &fr {scout: off}}}\n  app: {path: /src/app, plugin_keys: {f: {}}}\n"},
		{"a key beside a merge key is dropped alone", "projects:\n  web: {path: /src/web, plugin_keys: {f: &fr {scout: off}}}\n  app: {path: /src/app, plugin_keys: {f: {<<: *fr, reviewer: off}}}\n",
			func(c *Config) error { delete(c.Projects["app"].PluginKeys["f"], "reviewer"); return nil }, nil,
			"projects:\n  web: {path: /src/web, plugin_keys: {f: &fr {scout: off}}}\n  app: {path: /src/app, plugin_keys: {f: {<<: *fr}}}\n"},
		{"a key both written and given by a nested merge in a merge sequence is dropped",
			"projects:\n  web: {path: /src/web, plugin_keys: {f: &fr {scout: off}}}\n  api: {path: /src/api, plugin_keys: {f: &fa {<<: *fr, reviewer: off}}}\n  app: {path: /src/app, plugin_keys: {f: {<<: [*fa], scout: off}}}\n",
			dropScout("app"), nil,
			"projects:\n  web: {path: /src/web, plugin_keys: {f: &fr {scout: off}}}\n  api: {path: /src/api, plugin_keys: {f: &fa {<<: *fr, reviewer: off}}}\n  app: {path: /src/app, plugin_keys: {f: {reviewer: \"off\"}}}\n"},
		{"a mapping with a merge key changes only the key named", merged, func(c *Config) error { c.MaxTasks = 3; return nil }, nil,
			strings.Replace(merged, "max_tasks: 2", "max_tasks: 3", 1)},
		{"a mapping without a merge key changes only the key named", strings.Replace(merged, "<<: *base", "max_load: 1", 1), func(c *Config) error { c.MaxTasks = 3; return nil }, nil,
			strings.Replace(merged, "<<: *base\nmax_tasks: 2", "max_load: 1\nmax_tasks: 3", 1)},
		{"a key only a merge key gives is written over it", merged, func(c *Config) error { c.MaxLoad = 2; return nil }, nil, merged + "max_load: 2\n"},
		{"anchors, aliases and merge keys off the changed path stay", "defaults: &dd {host: &h tmux, worktree: *h}\nprojects:\n  app: {path: /src/app, plugin_keys: {f: &ro {scout: off}}}\n  web: {<<: *dd, path: /src/web, plugin_keys: {f: *ro}}\n",
			func(c *Config) error { p := c.Projects["app"]; p.Layout = "fleet"; c.Projects["app"] = p; return nil }, nil,
			"defaults: &dd {host: &h tmux, worktree: *h}\nprojects:\n  app: {path: /src/app, plugin_keys: {f: &ro {scout: off}}, layout: fleet}\n  web: {<<: *dd, path: /src/web, plugin_keys: {f: *ro}}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := Home{Root: t.TempDir()}
			os.WriteFile(h.Path("config.yaml"), []byte(tc.yaml), 0o600)
			var want []byte
			changed, err := UpdateConfig(h, func(c *Config) error {
				err := tc.change(c)
				want, _ = yaml.Marshal(c)
				return err
			})
			got, _ := os.ReadFile(h.Path("config.yaml"))
			if !errors.Is(err, tc.err) || (tc.err == nil) != (err == nil) || errors.Is(err, ErrUpdateConfig) != (tc.err == ErrBadConfig) || string(got) != tc.want || changed != (string(got) != tc.yaml) {
				t.Fatalf("changed %v, err %v, config.yaml:\n%s", changed, err, got)
			}
			if err == nil {
				c, err := ParseConfig(h, got)
				if err != nil {
					t.Fatal(err)
				}
				if read, _ := yaml.Marshal(c); !bytes.Equal(read, want) {
					t.Errorf("config.yaml decodes to\n%s\nwant\n%s", read, want)
				}
			}
		})
	}
}
