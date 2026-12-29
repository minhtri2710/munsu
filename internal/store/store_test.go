package store

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestWriteFileNamesTarget(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct{ path, want string }{
		{filepath.Join(dir, "gone", "f"), "write " + filepath.Join(dir, "gone", "f") + ":"},
		{filepath.Join(dir, "f"), ""},
	} {
		err := WriteFile(c.path, nil, 0o600)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want) || !errors.Is(err, fs.ErrNotExist)) {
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
	before, _ := os.ReadDir(dir)
	if err := WriteFile(path, []byte("new\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(path)
	got, _ := os.ReadFile(path)
	if string(got) != "new\n" || fi.Mode().Perm() != 0o640 {
		t.Fatalf("got %q %v", got, fi.Mode().Perm())
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if !slices.ContainsFunc(before, func(b fs.DirEntry) bool { return b.Name() == e.Name() }) {
			t.Fatalf("the write left %s behind", e.Name())
		}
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
	if err := SyncDir(wd); err == nil {
		t.Error("SyncDir dropped syncDir error, want error returned")
	}
	if err := Rename(dir, filepath.Join(from, "m"), filepath.Join(to, "moved")); err != nil {
		t.Error(err)
	}
	rt, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	if err := WriteFileExclAt(rt, "e/excl", nil, 0o600); err != nil {
		t.Error(err)
	}
	if err := LinkAt(rt, "to/moved", "l/linked"); err != nil {
		t.Error(err)
	}
	if err := LinkAt(rt, "to/moved", "x/dup"); !errors.Is(err, fs.ErrExist) {
		t.Errorf("link onto an existing name: %v, want fs.ErrExist", err)
	}
	// A dir at newpath, even an empty one rename(2) would replace, is fs.ErrExist: a stop takes
	// the next second for its record then.
	if err := Rename(dir, from, filepath.Join(dir, "empty")); !errors.Is(err, fs.ErrExist) || !strings.Contains(fmt.Sprint(err), "rename "+from+" "+filepath.Join(dir, "empty")) {
		t.Errorf("rename onto an empty dir: %v, want fs.ErrExist naming both paths", err)
	}
	// Rename into a missing parent dir refuses with ErrNotExist instead of renaming onto root.
	if err := Rename(dir, filepath.Join(to, "moved"), filepath.Join(dir, "no-such-parent", "x")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("rename into missing parent: %v, want fs.ErrNotExist", err)
	}
	// LockDir refuses a symlink rather than locking its target.
	symDir := filepath.Join(dir, "symdir")
	if err := os.Symlink(wd, symDir); err != nil {
		t.Fatal(err)
	}
	if lk, err := LockDir(symDir); err == nil {
		lk.Unlock()
		t.Error("LockDir followed a symlink")
	}
	rdir, _ := filepath.EvalSymlinks(dir)
	for d, want := range map[string]string{"w": "f", "e": "excl", "to": "moved", "from": "", "l": "linked", "x": "dup"} {
		names, ok := synced[filepath.Join(rdir, d)]
		if !ok || want != "" && !slices.Contains(names, want) || want == "" && len(names) != 0 {
			t.Errorf("dir %s: fsynced %v holding %v, want it fsynced holding %q", d, ok, names, want)
		}
	}
}

func TestWriteFileExclAt(t *testing.T) {
	dir := t.TempDir()
	rt, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	path := filepath.Join(dir, "done")
	if err := WriteFileExclAt(rt, "done", []byte("first\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileExclAt(rt, "done", []byte("second\n"), 0o640); !errors.Is(err, fs.ErrExist) {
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
	if err := WriteFileExclAt(rt, "gone/f", nil, 0o600); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("write into a missing dir: %v", err)
	}

	// RenameNoReplace keeps whatever is at its target, an empty dir or a link included, and moves
	// onto a free name.
	if err := errors.Join(os.Mkdir(filepath.Join(dir, "stage"), 0o700), os.Mkdir(filepath.Join(dir, "empty"), 0o700),
		os.Symlink("nowhere", filepath.Join(dir, "link"))); err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{"empty", "link", "done"} {
		if err := RenameNoReplace(dir, "stage", to); !errors.Is(err, fs.ErrExist) {
			t.Fatalf("rename onto %s: %v, want fs.ErrExist", to, err)
		}
	}
	if err := RenameNoReplace(dir, "stage", "free"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(filepath.Join(dir, "free")); err != nil || !fi.IsDir() {
		t.Fatalf("free after rename: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "stage")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stage after rename: %v, want gone", err)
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
			var data, prefix []byte
			var err, prefixErr error
			var opened bool
			read := make(chan struct{})
			go func() {
				data, err = ReadNoFollow(tc.path, tc.max)
				prefix, opened, prefixErr = ReadPrefixNoFollow(tc.path, tc.max)
				close(read)
			}()
			select {
			case <-read:
			case <-time.After(2 * time.Second):
				t.Fatal("ReadNoFollow blocked")
			}
			if tc.path == link || tc.path == fifo {
				if opened || prefix != nil || !errors.Is(prefixErr, ErrNotRegular) {
					t.Errorf("prefix got %q, opened %t, err %v", prefix, opened, prefixErr)
				}
			} else if !opened || prefixErr != nil || string(prefix) != "PASS"[:min(tc.max, 4)] {
				t.Errorf("prefix got %q, opened %t, err %v", prefix, opened, prefixErr)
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

func heldDir(t *testing.T, h Home, id string) bool {
	held, err := Held(h.Tasks(id), syscall.O_DIRECTORY)
	if err != nil {
		t.Error(err)
	}
	return held
}

func TestLockTasksRootBeforeLeafAndBlocks(t *testing.T) {
	h := Home{Root: t.TempDir()}
	for _, id := range []string{"root", "leaf"} {
		os.MkdirAll(h.Tasks(id), 0o700)
	}
	leaf, err := TryLockTasks(h, []string{"leaf"})
	if err != nil {
		t.Fatal(err)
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
	for !heldDir(t, h, "root") {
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

	leaf.Unlock()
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
		if heldDir(t, h, id) {
			t.Fatalf("%s still locked after Unlock", id)
		}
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
			os.MkdirAll(h.Tasks("root"), 0o700)
			os.MkdirAll(h.Tasks("leaf"), 0o700)
			os.MkdirAll(filepath.Join(h.Root, "elsewhere"), 0o700)
			os.Symlink(filepath.Join(h.Root, "elsewhere"), h.Tasks("link"))
			os.WriteFile(h.Tasks("file"), nil, 0o600)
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
			if heldDir(t, h, "root") {
				t.Fatal("root still locked after refusal")
			}
			if held, err := Held(h.Tasks(tc.id), syscall.O_DIRECTORY); held || (err == nil) != (tc.refuse == nil) {
				t.Fatalf("Held(%s) = %v, %v", tc.id, held, err)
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
	if err != nil || h.Tasks("a") != "/x/.munsu/tasks/a" {
		t.Fatalf("%+v %v", h, err)
	}
	if _, err := Open([]string{"HOME="}); err == nil {
		t.Fatal("an empty HOME opened a home")
	}
	// The names are the home's on-disk layout.
	for _, tc := range [][2]string{
		{h.Config(), "config.yaml"}, {h.Verified(), "verified.yaml"}, {h.TmuxSock(), "tmux.sock"}, {h.HerdrRecord(), "herdr.yaml"},
		{h.RexRecord(), "rex.yaml"}, {h.SpawnLock(), "spawn.lock"}, {h.ForeignLock(), "foreign.lock"}, {h.VerifyLock(), "verify.lock"}, {h.WatchLock(), "watch.lock"},
		{h.WatchPID(), "watch.pid"}, {h.WatchBeat(), "watch.beat"}, {h.WatchLog(), "watch.log"}, {h.WatchNeeds(), "watch.needs"}, {h.WatchWake(), "watch.wake"}, {h.ServeBeat(), "serve.beat"}, {h.ServeLog(), "serve.log"},
		{h.Done("a.1"), "tasks/.done/a.1"}, {h.Trees("a"), "trees/a"}, {h.Tmp("a"), "t/a"}, {h.Cache("a"), "cache/a"},
		{h.Verify("a"), "verify/a"}, {h.Layouts("a"), "layouts/a"}, {h.Harnesses("a"), "harnesses/a"}, {h.Plugins("a"), "plugins/a"},
		{h.Prompts("a"), "prompts/a"}, {h.Secrets("a"), "secrets/a"}, {h.Edits("a"), "edits/a"}, {h.APIReceipts(), "api-receipts.yaml"}, {h.APILock(), "api.lock"},
		{strings.Join(h.SeatRoots(), ":"), "tasks:/x/.munsu/trees:/x/.munsu/t:/x/.munsu/cache:/x/.munsu/verify"},
	} {
		if tc[0] != "/x/.munsu/"+tc[1] {
			t.Errorf("%s, want /x/.munsu/%s", tc[0], tc[1])
		}
	}
	// docs/footprint.md names every top-level entry a Home path method makes: a method with no
	// args, or only variadic ones, called bare.
	doc, err := os.ReadFile("../../docs/footprint.md")
	if err != nil {
		t.Fatal(err)
	}
	v := reflect.ValueOf(h)
	for i := range v.NumMethod() {
		m := v.Type().Method(i)
		if ft := m.Type; ft.NumIn() > 2 || ft.NumIn() == 2 && !ft.IsVariadic() || ft.NumOut() != 1 {
			continue
		}
		var paths []string
		switch out := v.Method(i).Call(nil)[0].Interface().(type) {
		case string:
			paths = []string{out}
		case []string:
			paths = out
		}
		for _, p := range paths {
			top, _, _ := strings.Cut(strings.TrimPrefix(p, h.Root+"/"), "/")
			if !strings.Contains(string(doc), "`"+top+"`") && !strings.Contains(string(doc), "`"+top+"/`") {
				t.Errorf("Home.%s makes %s, which docs/footprint.md does not name", m.Name, top)
			}
		}
	}
}

// TestInside: one blocking row and its nearest valid row per containment refusal.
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

// TestOneYAMLDocument: DecodeYAML and EditYAML, which would drop a second document with its
// comments, refuse it, a bare trailing "---" too; a leading "---" is no second document.
func TestOneYAMLDocument(t *testing.T) {
	for _, tc := range []struct {
		name, yaml string
		second     bool
	}{
		{"one document", "a: 1\n", false},
		{"a leading marker", "---\na: 1\n", false},
		{"a second document", "a: 1\n---\na: 2\n", true},
		{"a bare trailing marker", "a: 1\n---\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var v struct{ A int }
			derr := DecodeYAML([]byte(tc.yaml), &v)
			_, eerr := EditYAML([]byte(tc.yaml), map[string]int{"a": 1}, map[string]int{"a": 3})
			if tc.second != errors.Is(derr, ErrSecondDocument) || tc.second != errors.Is(eerr, ErrSecondDocument) || !tc.second && (derr != nil || eerr != nil) {
				t.Errorf("DecodeYAML: %v, EditYAML: %v; want a second document refused: %v", derr, eerr, tc.second)
			}
		})
	}
	if err := DecodeYAML(nil, &struct{}{}); err != io.EOF {
		t.Errorf("empty data: %v, want io.EOF", err)
	}
}

// TestPlaceKeys pins the text of yaml's unknown-field TypeError, which PlaceKeys cuts apart, so a
// yaml upgrade that changes it fails here and not only in the CLI's tokens.
func TestPlaceKeys(t *testing.T) {
	type inner struct{ Model string }
	type outer struct {
		Name  string
		Roles map[string]inner
	}
	places := []Place{{reflect.TypeFor[outer](), "at the top"}, {reflect.TypeFor[inner](), "in a role"}}
	var v outer
	err := DecodeYAML([]byte("name: x\nmodel: m\nroles: {r: {name: y}}\n"), &v)
	if te := (typeErrors)(nil); !errors.As(err, &te) || len(te) != 2 ||
		te[0] != "line 2: field model not found in type store.outer" || te[1] != "line 3: field name not found in type store.inner" {
		t.Fatalf("yaml's type errors changed: %q", err)
	}
	got := PlaceKeys(err, places).Error()
	for _, tok := range []string{"line 2: model is not a key at the top; it goes in a role", "line 3: name is not a key in a role; it goes at the top"} {
		if !strings.Contains(got, tok) {
			t.Fatalf("PlaceKeys: %q, want %q", got, tok)
		}
	}
}

func TestWakeWatch(t *testing.T) {
	// Missing home dir must be a silent no-op.
	missing := Home{Root: filepath.Join(t.TempDir(), "does-not-exist")}
	WakeWatch(missing)
	if _, err := os.Stat(missing.WatchWake()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("WakeWatch on missing dir: stat = %v, want ErrNotExist", err)
	}

	h := Home{Root: t.TempDir()}
	WakeWatch(h)
	fi, err := os.Stat(h.WatchWake())
	if err != nil {
		t.Fatalf("WatchWake not created: %v", err)
	}
	if fi.Mode().Perm() != 0o600 || fi.Size() != 1 {
		t.Fatalf("WatchWake mode=%v size=%d, want 0600 and 1", fi.Mode().Perm(), fi.Size())
	}

	// Symlink at watch.wake is not followed (O_NOFOLLOW).
	target := filepath.Join(h.Root, "target")
	os.Remove(h.WatchWake())
	os.Symlink(target, h.WatchWake())
	WakeWatch(h)
	if _, err := os.Stat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("WakeWatch followed symlink: target stat = %v, want ErrNotExist", err)
	}
}

func TestReadYAMLNamesPathOnce(t *testing.T) {
	dir := t.TempDir()
	file, link := filepath.Join(dir, "f.yaml"), filepath.Join(dir, "link.yaml")
	os.WriteFile(file, []byte("a: 1\n"), 0o600)
	os.Symlink(file, link)
	for _, c := range []struct{ path, want string }{
		{link, link + " is a symbolic link"},
		{file, ""},
	} {
		var v map[string]int
		err := ReadYAML(c.path, 64, &v)
		if c.want == "" && (err != nil || v["a"] != 1) || c.want != "" && (err == nil || !strings.HasPrefix(err.Error(), c.want)) {
			t.Errorf("ReadYAML(%s): %v, want %q", c.path, err, c.want)
		}
	}
}

func TestWriteFileNoSync(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	path := filepath.Join(dir, "staged.yaml")
	synced := false
	origSync := syncDir
	syncDir = func(*os.Root, string) error { synced = true; return nil }
	t.Cleanup(func() { syncDir = origSync })

	if err := WriteFileNoSync(path, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Crash before rename keeps old file intact.
	crashPoint = func() { panic("crash") }
	t.Cleanup(func() { crashPoint = func() {} })
	func() {
		defer func() { recover() }()
		WriteFileNoSync(path, []byte("new and longer\n"), 0o600)
	}()
	if got, _ := os.ReadFile(path); string(got) != "old\n" {
		t.Fatalf("after crash: %q, want old content", got)
	}
	crashPoint = func() {}

	if err := WriteYAMLNoSync(path, map[string]int{"k": 1}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("stat %v perm %v", err, fi.Mode().Perm())
	}
	if got, _ := os.ReadFile(path); string(got) != "k: 1\n" {
		t.Fatalf("WriteYAMLNoSync: %q, want k: 1", got)
	}
	if synced {
		t.Fatal("WriteFileNoSync / WriteYAMLNoSync called syncDir")
	}

	// os.Root confinement: symlinked subdir escaping root is refused, symlink at leaf is replaced.
	os.Symlink(outside, filepath.Join(dir, "escape"))
	outFile := filepath.Join(outside, "victim")
	os.WriteFile(outFile, []byte("keep\n"), 0o600)
	os.Symlink(outFile, filepath.Join(dir, "leaf"))
	rt, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	if err := WriteFileAtNoSync(rt, "escape/pwn", []byte("x"), 0o600); err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("escape write: %v, want escapes error", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "pwn")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("file landed outside root: %v", err)
	}
	if err := WriteFileAtNoSync(rt, "leaf", []byte("replaced\n"), 0o640); err != nil {
		t.Fatalf("leaf replace: %v", err)
	}
	if got, _ := os.ReadFile(outFile); string(got) != "keep\n" {
		t.Fatalf("leaf symlink followed: outside=%q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "leaf")); string(got) != "replaced\n" {
		t.Fatalf("leaf content=%q, want replaced", got)
	}
}
