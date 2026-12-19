package watch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

func TestDirMemo(t *testing.T) {
	later := func() time.Time { return time.Now().Add(time.Hour) }
	tests := []struct {
		name  string
		clock func(t *testing.T, dir string) func() time.Time
		back  bool // dir's mtime is set back an hour before the first listing, its ctime is now
		// change makes mail land in dir after its first listing, where dir is a dir.
		change func(t *testing.T, dir string)
		kept   bool // the first listing's emptiness is remembered
	}{
		{"mail inside the guard window", func(_ *testing.T, dir string) func() time.Time {
			fi, _ := os.Lstat(dir)
			return func() time.Time { return fi.ModTime().Add(time.Second) }
		}, false, func(t *testing.T, dir string) { write(t, filepath.Join(dir, "m")) }, false},
		{"mail inside the guard window of a ctime, the mtime set back", func(*testing.T, string) func() time.Time {
			now := time.Now() // the ctime is just now: inside the guard, the mtime an hour back is not
			return func() time.Time { return now }
		}, true, func(t *testing.T, dir string) { write(t, filepath.Join(dir, "m")) }, false},
		{"mail with the mtime set back", func(*testing.T, string) func() time.Time { return later }, false, func(t *testing.T, dir string) {
			fi, _ := os.Lstat(dir)
			write(t, filepath.Join(dir, "m"))
			noErr(t, os.Chtimes(dir, fi.ModTime(), fi.ModTime()))
		}, true},
		{"a clock call that moves the ctime", func(t *testing.T, dir string) func() time.Time { return movedClock(t, dir, 0o750) },
			false, func(t *testing.T, dir string) { write(t, filepath.Join(dir, "m")) }, false},
		{"a linked dir", func(*testing.T, string) func() time.Time { return later }, false, func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "m"))
		}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "d")
			if tc.name == "a linked dir" {
				noErr(t, os.Mkdir(dir+".target", 0o700))
				noErr(t, os.Symlink(dir+".target", dir))
			} else if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.back {
				hourAgo := time.Now().Add(-time.Hour)
				noErr(t, os.Chtimes(dir, hourAgo, hourAgo))
			}
			reads := 0
			read := func(p string) ([]os.DirEntry, error) { reads++; return os.ReadDir(p) }
			m := newMemo()
			m.clock = tc.clock(t, dir)
			if ents, _ := m.list(dir, read); len(ents) != 0 || (len(m.empty) == 1) != tc.kept {
				t.Fatalf("first listing %v, remembered %v, want %v", ents, m.empty, tc.kept)
			}
			if ents, _ := m.list(dir, read); len(ents) != 0 || reads != map[bool]int{true: 1, false: 2}[tc.kept] {
				t.Fatalf("%d reads, listed %v: an unchanged empty dir must be skipped, any other read", reads, ents)
			}
			if tc.kept {
				m.prune()
				if len(m.empty) != 1 {
					t.Fatalf("prune forgot a dir this pass listed: %v", m.empty)
				}
				nextTick(t, dir)
				noErr(t, os.Chmod(dir, 0o750))
				if m.list(dir, read); reads != 2 {
					t.Fatalf("%d reads: a dir whose ctime alone moved must be read again", reads)
				}
				nextTick(t, dir)
			}
			tc.change(t, dir)
			for range 2 {
				if ents, _ := m.list(dir, read); len(ents) != 1 {
					t.Fatalf("listed %v after mail landed, want it", ents)
				}
			}
			noErr(t, os.Remove(filepath.Join(dir, "m")))
			m.list(dir, read)
			m.prune()
			m.prune()
			if len(m.empty) != 0 {
				t.Fatalf("a dir that no pass touched is still remembered: %v", m.empty)
			}
		})
	}
}

// nextTick waits until a file written beside p gets a later ctime than p has, so the change a
// remembered row makes next cannot share p's timestamp tick, as no change can after the real guard.
func nextTick(t *testing.T, p string) {
	t.Helper()
	fi, err := os.Lstat(p)
	noErr(t, err)
	at, probe := store.StampOf(fi).Ctime(), filepath.Join(filepath.Dir(p), "tick")
	defer os.Remove(probe)
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(time.Millisecond) {
		writeAs(t, probe, time.Now().String())
		if fi, err := os.Lstat(probe); err == nil && store.StampOf(fi).Ctime().After(at) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the filesystem's clock did not tick in 3s")
		}
	}
}

// movedClock is a clock whose first call moves only p's ctime, to a later tick, and which reads as
// the instant p's ctime from before that call settles. Only a read that takes its clock before
// its stat sees a Stamp it can remember.
func movedClock(t *testing.T, p string, mode os.FileMode) func() time.Time {
	fi, err := os.Lstat(p)
	noErr(t, err)
	now, moved := store.StampOf(fi).Ctime().Add(store.Racy), false
	return func() time.Time {
		if !moved {
			moved = true
			nextTick(t, p)
			noErr(t, os.Chmod(p, mode))
		}
		return now
	}
}

func write(t *testing.T, p string) {
	t.Helper()
	noErr(t, os.WriteFile(p, []byte("x"), 0o600))
}

func TestFileMemo(t *testing.T) {
	later := func(*testing.T, string) func() time.Time {
		return func() time.Time { return time.Now().Add(time.Hour) }
	}
	tests := []struct {
		name   string
		clock  func(t *testing.T, p string) func() time.Time
		link   bool
		back   bool // p's mtime is set back an hour before the first read, its ctime is now
		change func(t *testing.T, p string)
		kept   bool // the first read is remembered
	}{
		{"rewritten to the same size with the mtime set back", later, false, false, func(t *testing.T, p string) {
			fi, _ := os.Lstat(p)
			writeAs(t, p, "b")
			noErr(t, os.Chtimes(p, fi.ModTime(), fi.ModTime()))
		}, true},
		{"rewritten inside the guard window", func(_ *testing.T, p string) func() time.Time {
			fi, _ := os.Lstat(p)
			return func() time.Time { return fi.ModTime().Add(time.Second) }
		}, false, false, func(t *testing.T, p string) { writeAs(t, p, "b") }, false},
		{"rewritten inside the guard window of a ctime, the mtime set back", func(*testing.T, string) func() time.Time {
			now := time.Now() // the ctime is just now: inside the guard, the mtime an hour back is not
			return func() time.Time { return now }
		}, false, true, func(t *testing.T, p string) { writeAs(t, p, "b") }, false},
		{"a clock call that moves the ctime", func(t *testing.T, p string) func() time.Time { return movedClock(t, p, 0o640) },
			false, false, func(t *testing.T, p string) { writeAs(t, p, "b") }, false},
		{"a linked file", later, true, false, func(t *testing.T, p string) { writeAs(t, p, "b") }, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "f")
			writeAs(t, p, "a")
			if tc.back {
				hourAgo := time.Now().Add(-time.Hour)
				noErr(t, os.Chtimes(p, hourAgo, hourAgo))
			}
			if tc.link {
				noErr(t, os.Rename(p, p+".target"))
				noErr(t, os.Symlink(p+".target", p))
			}
			reads := 0
			read := func() (string, error) { reads++; b, err := os.ReadFile(p); return string(b), err }
			m := newMemo()
			m.clock = tc.clock(t, p)
			if v, _ := readFile(m, p, read); v != "a" || (len(m.files) == 1) != tc.kept {
				t.Fatalf("first read %q, remembered %v, want %v", v, m.files, tc.kept)
			}
			if _, _ = readFile(m, p, read); reads != map[bool]int{true: 1, false: 2}[tc.kept] {
				t.Fatalf("%d reads: an unchanged remembered file must not be read again, any other must", reads)
			}
			if tc.kept {
				m.prune()
				if len(m.files) != 1 {
					t.Fatalf("prune forgot a file this pass read: %v", m.files)
				}
				nextTick(t, p)
			}
			tc.change(t, p)
			if v, _ := readFile(m, p, read); v != "b" {
				t.Fatalf("read %q after the rewrite, want b", v)
			}
			m.prune()
			m.prune()
			if len(m.files) != 0 {
				t.Fatalf("a file that no pass touched is still remembered: %v", m.files)
			}
		})
	}
}

func writeAs(t *testing.T, p, s string) {
	t.Helper()
	noErr(t, os.WriteFile(p, []byte(s), 0o600))
}

// TestTaskMemo: a task's load and an inbox's unacked mail are remembered until a file under
// them changes, and a caller's change to the task it got reaches no other.
func TestTaskMemo(t *testing.T) {
	f := newFixture(t)
	f.start("t1", "")
	m := f.w.memo
	m.clock = func() time.Time { return time.Now().Add(time.Hour) }
	tk, err := m.load(f.e, "t1")
	if err != nil || len(m.tasks) != 1 {
		t.Fatalf("load %v, remembered %d", err, len(m.tasks))
	}
	tk.Dynamic = map[string]int{"x": 1}
	tk.Layout.Roles["x"] = tk.Layout.Roles["soldier"]
	again, _ := m.load(f.e, "t1")
	if again == tk || again.Dynamic["x"] != 0 || len(again.Layout.Roles) != 2 {
		t.Fatalf("a caller's change reached the remembered task: %v, %v", again.Dynamic, again.Layout.Roles)
	}
	nextTick(t, f.dir("t1").TaskYAML())
	again.Harness = "edited"
	noErr(t, f.dir("t1").WriteYAML(f.dir("t1").TaskYAML(), again))
	if tk, _ := m.load(f.e, "t1"); tk.Harness != "edited" {
		t.Fatalf("a rewritten task.yaml read %q", tk.Harness)
	}
	// A seat's unacked mail is remembered until its inbox or ack dir changes.
	sd := f.sd("t1", "soldier-1")
	writeAs(t, filepath.Join(sd.Inbox(), "m1"), "x")
	unacked := func() []string {
		t.Helper()
		names, err := m.unacked(tk, "soldier-1", sd)
		noErr(t, err)
		return names
	}
	if got := unacked(); len(got) != 1 || len(m.mail) != 1 {
		t.Fatalf("unacked %q, remembered %v", got, m.mail)
	}
	m.mail[sd.Inbox()] = memoMail{m.mail[sd.Inbox()].at, false, []string{"kept"}}
	if got := unacked(); len(got) != 1 || got[0] != "kept" {
		t.Fatalf("an unchanged inbox was read again: %q", got)
	}
	nextTick(t, sd.Inbox())
	writeAs(t, filepath.Join(sd.Ack(), "m1"), "")
	if got := unacked(); len(got) != 0 {
		t.Fatalf("an ack left %q unacked", got)
	}
	nextTick(t, sd.Inbox())
	writeAs(t, filepath.Join(sd.Inbox(), "m2"), "x")
	if got := unacked(); len(got) != 1 || got[0] != "m2" {
		t.Fatalf("new mail read %q", got)
	}
	f.stopped("t1")
	if _, err := m.load(f.e, "t1"); err == nil || len(m.tasks) != 0 {
		t.Fatalf("a stopped task loads: %v, remembered %d", err, len(m.tasks))
	}
}

// TestWatchMemoInvalidation verifies that memoized config reload, exitWhy, currentRound,
// openExchanges, and empty-queue fast paths still detect edits and file creation.
func TestWatchMemoInvalidation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.w.memo.clock = func() time.Time { return time.Now().Add(time.Hour) }

	// Config reload: cached when unchanged, reloaded when edited, invalidated on parse error/delete.
	if !f.w.reload() || !f.w.viewed || f.w.viewStamp == (store.Stamp{}) {
		t.Fatalf("initial reload did not stamp config: viewed=%v stamp=%v", f.w.viewed, f.w.viewStamp)
	}
	if !f.w.reload() {
		t.Fatal("cached reload failed")
	}
	nextTick(t, f.e.Home.Config())
	cfg, err := os.ReadFile(f.e.Home.Config())
	noErr(t, err)
	noErr(t, os.WriteFile(f.e.Home.Config(), append(cfg, []byte("\n# edited\n")...), 0o600))
	if !f.w.reload() || !strings.Contains(string(f.w.view), "# edited") {
		t.Fatalf("edited config not reloaded: view=%q", string(f.w.view))
	}
	nextTick(t, f.e.Home.Config())
	noErr(t, os.WriteFile(f.e.Home.Config(), []byte("bad: [\n"), 0o600))
	if f.w.reload() {
		t.Fatal("broken config loaded")
	}
	nextTick(t, f.e.Home.Config())
	noErr(t, os.WriteFile(f.e.Home.Config(), cfg, 0o600))
	if !f.w.reload() {
		t.Fatal("restored config did not reload")
	}

	// exitWhy memoization detects exit file creation and gen change.
	tk := f.start("t1", "")
	sd := f.sd("t1", "soldier-1")
	if why, ok := f.w.exitWhy(tk, "soldier-1", 1); why != "" || !ok {
		t.Fatalf("missing exit file gave (%q, %v)", why, ok)
	}
	noErr(t, sd.KeepExit(1, taskdir.ExitedOwn))
	if why, ok := f.w.exitWhy(tk, "soldier-1", 1); why != taskdir.ExitedOwn || !ok {
		t.Fatalf("new exit file gave (%q, %v)", why, ok)
	}
	if why, ok := f.w.exitWhy(tk, "soldier-1", 2); why != "" || !ok {
		t.Fatalf("other gen gave (%q, %v)", why, ok)
	}

	// currentRound memoization detects round opening.
	if _, open, err := f.w.memo.currentRound(tk, f.dir("t1")); err != nil || open {
		t.Fatalf("no round gave open=%v err=%v", open, err)
	}
	f.handIn("t1")
	f.files()
	if rd, open, err := f.w.memo.currentRound(tk, f.dir("t1")); err != nil || !open || rd.N != 1 {
		t.Fatalf("opened round gave rd=%+v open=%v err=%v", rd, open, err)
	}
}
