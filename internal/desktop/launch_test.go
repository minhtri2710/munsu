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
	const ready = `echo 'Open the workbench: http://127.0.0.1:7381/'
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
			if at, err := os.ReadFile(filepath.Join(root, "path")); err != nil || string(at) != "http://127.0.0.1:7381/" {
				t.Fatalf("opened %q, %v", at, err)
			}
		})
	}
}

func TestAddress(t *testing.T) {
	const at = "http://127.0.0.1:7381/"
	for _, tc := range []struct {
		at    string
		valid bool
	}{
		{"https://127.0.0.1:7381/", false}, {"http://192.0.2.1:7381/", false}, {"http://127.0.0.1:65536/", false}, {at + "x", false}, {at, true},
	} {
		if got, err := address("Open the workbench: " + tc.at); (err == nil) != tc.valid || tc.valid && got != at {
			t.Errorf("%s: %q, %v", tc.at, got, err)
		}
	}
}
