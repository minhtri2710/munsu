package main

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestBudget is the spec §11 line budget: production wc -l per package against the table.
// go test -v -run TestBudget . prints the report; more than 25% over fails, since that goes
// to the council.
func TestBudget(t *testing.T) {
	spec, err := os.ReadFile("docs/spec.md")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(spec), "\n")
	i := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "| cli | task |") })
	if i < 0 || i+2 >= len(lines) {
		t.Fatal("docs/spec.md has no §11 budget table")
	}
	cols, budgets := cells(lines[i]), cells(lines[i+2])
	if len(cols) != len(budgets) {
		t.Fatalf("the budget table has %d columns and %d budgets", len(cols), len(budgets))
	}
	pkgs, _ := filepath.Glob("internal/*")
	core := 0
	for j, col := range cols {
		want, err := strconv.Atoi(budgets[j])
		if err != nil {
			t.Fatalf("budget for %s: %v", col, err)
		}
		got := core
		if col != "core total" {
			dir := "internal/" + strings.TrimSuffix(col, " host")
			pkgs = slices.DeleteFunc(pkgs, func(p string) bool { return p == dir })
			if got = count(t, dir); col != "dashboard" {
				core += got
			}
		}
		t.Logf("%-11s %5d / %5d  %+d", col, got, want, got-want)
		if 4*got > 5*want {
			t.Errorf("%s is %d lines against a budget of %d, more than 25%% over; it goes to the council", col, got, want)
		}
	}
	if len(pkgs) > 0 {
		t.Errorf("%v have no budget in spec §11", pkgs)
	}
}

func cells(row string) []string {
	f := strings.Split(strings.Trim(row, "| "), "|")
	for i := range f {
		f[i] = strings.TrimSpace(f[i])
	}
	return f
}

func count(t *testing.T, dir string) int {
	files, _ := filepath.Glob(dir + "/*.go")
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		n += strings.Count(string(data), "\n")
	}
	if len(files) == 0 {
		t.Fatalf("%s has no Go files", dir)
	}
	return n
}
