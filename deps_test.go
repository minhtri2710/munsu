package main

import (
	"os"
	"strings"
	"testing"
)

// allowedDeps is every module go.mod may require directly; AGENTS.md "Dependencies" says why.
var allowedDeps = map[string]bool{
	"github.com/spf13/cobra":  true,
	"github.com/spf13/pflag":  true,
	"charm.land/lipgloss/v2":  true,
	"charm.land/huh/v2":       true,
	"charm.land/bubbletea/v2": true,
	"charm.land/bubbles/v2":   true,
	"golang.org/x/term":       true,
	"go.yaml.in/yaml/v3":      true,
	"github.com/a-h/templ":    true,
}

// TestDependencies: each direct require of go.mod is in allowedDeps.
func TestDependencies(t *testing.T) {
	data, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	block, n := false, 0
	for _, l := range strings.Split(string(data), "\n") {
		l = strings.TrimSpace(l)
		switch {
		case l == "require (":
			block = true
			continue
		case block && l == ")":
			block = false
			continue
		case strings.HasPrefix(l, "require "):
			l = strings.TrimPrefix(l, "require ")
		case !block:
			continue
		}
		f := strings.Fields(l)
		if len(f) < 2 || strings.HasSuffix(l, "// indirect") {
			continue
		}
		n++
		if !allowedDeps[f[0]] {
			t.Errorf("go.mod requires %s directly; it is not an allowed dependency", f[0])
		}
	}
	if n == 0 {
		t.Fatal("go.mod has no direct require")
	}
}
