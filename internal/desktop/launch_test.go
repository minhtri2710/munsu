package desktop

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLaunch(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	write := func(name, body string) string {
		p := filepath.Join(root, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	const ready = `echo 'Open the workbench: http://127.0.0.1:7381/open?code=ABCDEFGHIJKLMNOPQRSTUVWXYZ'
`
	for _, tc := range []struct{ name, serve, opener string }{
		{"serve exits", `while [ ! -s "$TMPDIR/path" ]; do sleep 0.01; done; exit 42`, "exec sleep 30"},
		{"opener fails", "read -r ignored", "exit 42"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			serve := write("munsu", ready+tc.serve)
			opener := write("opener", `printf '%s' "$1" > "$TMPDIR/path"
`+tc.opener)
			if err := launch(ctx, serve, opener); err == nil || !strings.Contains(err.Error(), "42") {
				t.Fatalf("launch: %v", err)
			}
			path, err := os.ReadFile(filepath.Join(root, "path"))
			if err != nil {
				t.Fatal(err)
			}
			if filepath.Ext(string(path)) != ".html" || strings.Contains(string(path), "code=") {
				t.Fatal("unsafe opener argument")
			}
			if _, err := os.Stat(string(path)); !os.IsNotExist(err) {
				t.Fatal("redirect remains")
			}
		})
	}
}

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
