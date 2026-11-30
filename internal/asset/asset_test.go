package asset

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/fstest"
)

func TestPlainAndLoad(t *testing.T) {
	for _, tc := range []struct {
		name string
		ok   bool
	}{
		{"solo", true},
		{"my-layout_1", true},
		{"", false},
		{".hidden", false},
		{"../escape", false},
		{"a/b", false},
	} {
		if got := Plain(tc.name); got != tc.ok {
			t.Errorf("Plain(%q) = %v, want %v", tc.name, got, tc.ok)
		}
	}

	k := Kind{
		Builtin: fstest.MapFS{"builtin/solo.yaml": {Data: []byte("builtin-solo")}, "builtin/squad.yaml": {Data: []byte("builtin-squad")}},
		Dir:     "builtin",
		Ext:     ".yaml",
		Read:    os.ReadFile,
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "solo.yaml"), []byte("user-solo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "custom.yaml"), []byte("user-custom"), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, builtin, err := k.Load(dir, "solo"); err != nil || builtin || string(data) != "user-solo" {
		t.Fatalf("user override: %q builtin=%v err=%v", data, builtin, err)
	}
	if data, builtin, err := k.Load(dir, "squad"); err != nil || !builtin || string(data) != "builtin-squad" {
		t.Fatalf("builtin fallback: %q builtin=%v err=%v", data, builtin, err)
	}
	if _, _, err := k.Load(dir, "../solo"); !errors.Is(err, ErrNotPlain) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("non-plain name: %v", err)
	}
	// A non-NotExist read error must not silently fall back to the embedded asset.
	if err := os.Mkdir(filepath.Join(dir, "squad.yaml"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := k.Load(dir, "squad"); err == nil {
		t.Fatal("directory at user path silently fell back to builtin")
	}

	if got := k.Builtins(); !slices.Equal(got, []string{"solo", "squad"}) {
		t.Errorf("Builtins() = %v", got)
	}
	if got, err := k.List(dir); err != nil || !slices.Equal(got, []string{"custom", "solo", "squad"}) {
		t.Errorf("List(dir) = %v, %v", got, err)
	}
	if got, err := k.List(filepath.Join(dir, "missing")); err != nil || !slices.Equal(got, []string{"solo", "squad"}) {
		t.Errorf("List(missing) = %v, %v", got, err)
	}
}
