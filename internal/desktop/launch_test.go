package desktop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRedirect(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	const origin = "http://127.0.0.1:7381"
	const code = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	var last string
	for _, tc := range []struct {
		base  string
		valid bool
	}{
		{"https://127.0.0.1:7381", false}, {"http://192.0.2.1:7381", false}, {"http://127.0.0.1:65536", false}, {origin, true},
	} {
		link := tc.base + "/open?code=" + code
		file, err := redirect("Open the workbench: " + link)
		if !tc.valid {
			if err == nil || strings.Contains(err.Error(), code) {
				t.Fatalf("unsafe redirect: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for path, mode := range map[string]os.FileMode{file: 0600, filepath.Dir(file): 0700} {
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != mode {
				t.Fatalf("not private: %s", path)
			}
		}
		if b, err := os.ReadFile(file); err != nil || !strings.Contains(string(b), link) {
			t.Fatal("missing local redirect")
		}
		last = file
	}
	then := time.Now().Add(-2 * lifetime)
	if err := os.Chtimes(last, then, then); err != nil {
		t.Fatal(err)
	}
	if _, err := redirect("Open the workbench: " + origin + "/open?code=" + code); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(last); !os.IsNotExist(err) {
		t.Fatal("expired redirect remains")
	}
}
