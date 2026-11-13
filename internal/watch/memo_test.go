package watch

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDirMemo(t *testing.T) {
	later := func() time.Time { return time.Now().Add(time.Hour) }
	tests := []struct {
		name  string
		clock func(dir string) func() time.Time
		// change makes mail land in dir after its first empty listing, where dir is a dir.
		change func(t *testing.T, dir string)
		kept   bool // the first listing's emptiness is remembered
	}{
		{"mail after an empty skip", func(string) func() time.Time { return later }, func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "m"))
		}, true},
		{"mail inside the guard window", func(dir string) func() time.Time {
			fi, _ := os.Lstat(dir)
			return func() time.Time { return fi.ModTime().Add(time.Second) }
		}, func(t *testing.T, dir string) { write(t, filepath.Join(dir, "m")) }, false},
		{"mail with the mtime set back", func(string) func() time.Time { return later }, func(t *testing.T, dir string) {
			fi, _ := os.Lstat(dir)
			write(t, filepath.Join(dir, "m"))
			if err := os.Chtimes(dir, fi.ModTime(), fi.ModTime()); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"a linked dir", func(string) func() time.Time { return later }, func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "m"))
		}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "d")
			if tc.name == "a linked dir" {
				if err := os.Mkdir(dir+".target", 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(dir+".target", dir); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			reads := 0
			read := func(p string) ([]os.DirEntry, error) { reads++; return os.ReadDir(p) }
			m := newMemo()
			m.clock = tc.clock(dir)
			if ents, _ := m.list(dir, read); len(ents) != 0 || (len(m.empty) == 1) != tc.kept {
				t.Fatalf("first listing %v, remembered %v, want %v", ents, m.empty, tc.kept)
			}
			if _, _ = m.list(dir, read); reads != map[bool]int{true: 1, false: 2}[tc.kept] {
				t.Fatalf("%d reads: an unchanged empty dir must be skipped, a fresh one read", reads)
			}
			tc.change(t, dir)
			if ents, _ := m.list(dir, read); len(ents) != 1 {
				t.Fatalf("listed %v after mail landed, want it", ents)
			}
			if m.prune(); len(m.empty) != 0 {
				t.Fatalf("a dir that held mail is still remembered as empty: %v", m.empty)
			}
		})
	}
}

func write(t *testing.T, p string) {
	t.Helper()
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestFileMemo(t *testing.T) {
	later := func(string) func() time.Time { return func() time.Time { return time.Now().Add(time.Hour) } }
	tests := []struct {
		name   string
		clock  func(p string) func() time.Time
		link   bool
		change func(t *testing.T, p string)
		kept   bool // the first read is remembered
	}{
		{"rewritten after a remembered read", later, false, func(t *testing.T, p string) { writeAs(t, p, "b") }, true},
		{"rewritten to the same size with the mtime set back", later, false, func(t *testing.T, p string) {
			fi, _ := os.Lstat(p)
			writeAs(t, p, "b")
			if err := os.Chtimes(p, fi.ModTime(), fi.ModTime()); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"rewritten inside the guard window", func(p string) func() time.Time {
			fi, _ := os.Lstat(p)
			return func() time.Time { return fi.ModTime().Add(time.Second) }
		}, false, func(t *testing.T, p string) { writeAs(t, p, "b") }, false},
		{"a linked file", later, true, func(t *testing.T, p string) { writeAs(t, p, "b") }, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "f")
			writeAs(t, p, "a")
			if tc.link {
				if err := os.Rename(p, p+".target"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(p+".target", p); err != nil {
					t.Fatal(err)
				}
			}
			reads := 0
			read := func() (string, error) { reads++; b, err := os.ReadFile(p); return string(b), err }
			m := newMemo()
			m.clock = tc.clock(p)
			if v, _ := readFile(m, p, read); v != "a" || (len(m.files) == 1) != tc.kept {
				t.Fatalf("first read %q, remembered %v, want %v", v, m.files, tc.kept)
			}
			if _, _ = readFile(m, p, read); reads != map[bool]int{true: 1, false: 2}[tc.kept] {
				t.Fatalf("%d reads: an unchanged remembered file must not be read again, any other must", reads)
			}
			tc.change(t, p)
			if v, _ := readFile(m, p, read); v != "b" {
				t.Fatalf("read %q after the rewrite, want b", v)
			}
		})
	}
}

func writeAs(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}
