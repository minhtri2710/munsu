package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// osReaders and readers are the calls whose last result says a state read failed: os's by
// package, munsu's by name. Dropping it with _ reads an unreadable dir or file as empty, the bug
// class of 143aa0b and a5071f3. readers covers only the names listed, matched by name in any
// package; a reader not listed here, such as task.List or plugin's load, is not checked.
var osReaders = map[string]bool{"ReadDir": true, "ReadFile": true, "Stat": true, "Lstat": true, "Open": true}

var readers = map[string]bool{
	"SeatNames": true, "AllSeatNames": true, "ReadMark": true, "Rounds": true, "CurrentRound": true,
	"Spawns": true, "tasks": true, "Load": true, "ReadNoFollow": true,
	"Holder": true, "offer": true, "hasSession": true, "Entries": true, "Screen": true, "LatestBody": true,
	"LastScreen": true, "OutboxWaiting": true, "HandinWaits": true, "StoppedMail": true, "deadWhy": true,
	"Waits": true, "ExitWhy": true, "body": true,
}

// droppedReads gives the position of each reader call in src whose last result is _ or unused.
func droppedReads(fset *token.FileSet, f *ast.File) []token.Position {
	var out []token.Position
	reader := func(e ast.Expr) bool {
		c, ok := ast.Unparen(e).(*ast.CallExpr)
		if !ok {
			return false
		}
		switch fn := ast.Unparen(c.Fun).(type) {
		case *ast.Ident:
			return readers[fn.Name]
		case *ast.SelectorExpr:
			if x, ok := fn.X.(*ast.Ident); ok && x.Name == "os" {
				return osReaders[fn.Sel.Name]
			}
			return readers[fn.Sel.Name]
		}
		return false
	}
	blank := func(e ast.Expr) bool {
		id, ok := e.(*ast.Ident)
		return ok && id.Name == "_"
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.AssignStmt:
			if len(s.Rhs) == 1 && reader(s.Rhs[0]) && blank(s.Lhs[len(s.Lhs)-1]) {
				out = append(out, fset.Position(s.Rhs[0].Pos()))
			}
		case *ast.ValueSpec:
			if len(s.Values) == 1 && reader(s.Values[0]) && blank(s.Names[len(s.Names)-1]) {
				out = append(out, fset.Position(s.Values[0].Pos()))
			}
		case *ast.ExprStmt:
			if reader(s.X) {
				out = append(out, fset.Position(s.X.Pos()))
			}
		}
		return true
	})
	return out
}

// TestDroppedReads: no non-test code drops a reader's error result.
func TestDroppedReads(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		dropped    bool
	}{
		{"blank error", "ents, _ := os.ReadDir(d)", true},
		{"error kept", "ents, err := os.ReadDir(d)", false},
		{"multi-result blank error", "r, open, _ := t.CurrentRound()", true},
		{"multi-result error kept", "r, _, err := t.CurrentRound()", false},
		{"if-init blank error", "if m, _ := d.ReadMark(); m.Rest != \"\" {}", true},
		{"if-init error kept", "if m, err := d.ReadMark(); err == nil && m.Rest != \"\" {}", false},
		{"blank assign", "_ = os.Lstat(p)", true},
		{"error only", "_, err := os.Lstat(p)", false},
		{"var blank error", "var b, _ = store.ReadNoFollow(p, 1)", true},
		{"var error kept", "var b, err = store.ReadNoFollow(p, 1)", false},
		{"result unused", "w.tasks()", true},
		{"other call unused", "w.log(m)", false},
		{"ok dropped", "ts, _ := w.tasks()", true},
		{"ok kept", "ts, ok := w.tasks()", false},
		{"own package blank error", "t, _ := Load(e, id)", true},
		{"own package error kept", "t, err := Load(e, id)", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "x.go", "package x\nfunc f() {\n"+tc.body+"\n}\n", 0)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(droppedReads(fset, f)) > 0; got != tc.dropped {
				t.Fatalf("dropped = %v, want %v", got, tc.dropped)
			}
		})
	}
	n := 0
	err := filepath.WalkDir(".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".") && p != ".") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return err
		}
		n++
		for _, pos := range droppedReads(fset, f) {
			t.Errorf("%s: a reader's error result is dropped; return it, or name fs.ErrNotExist as empty", pos)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("no Go source scanned")
	}
}
