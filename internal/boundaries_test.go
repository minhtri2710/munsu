// Package internal holds munsu's architecture gate: a default-deny dependency table for every Go
// package of the module and the allowlist of packages that may start processes. A new package
// fails TestPackageLayers until it is placed in the table, so every boundary is a reviewed choice.
package internal

import (
	"bufio"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// layers maps each package, module-relative ("." is the module root), to the module packages it
// may import. Standard library and third-party imports are governed by deps_test.go and the
// process rules below.
var layers = map[string][]string{
	".": {"internal/cli"},
	// The desktop launcher opens the bundled serve, never a second host implementation.
	"cmd/munsu-desktop": {"internal/desktop"},
	// The paired client speaks HTTPS; it cannot load host packages.
	"cmd/munsu-client": {"internal/esc"},
	// Leaves: they know nothing of the module.
	"internal/refusal":     {},
	"internal/esc":         {},
	"internal/asset":       {},
	"internal/ui":          {},
	"internal/desktop":     {},
	"internal/plugin/hook": {},
	"internal/testwait":    {},
	"internal/qr":          {},
	// mcp speaks the protocol and enforces each role's tool scope; the CLI binds the tools' work.
	"internal/mcp": {},
	// sdk is the plugin wire contract, importable by plugins outside the module; example is one.
	"sdk":         {},
	"sdk/example": {"sdk"},
	// proc owns processes: identity, the process table, running and exec'ing commands.
	"internal/proc":  {},
	"internal/store": {"internal/refusal"},
	// device pairs LAN devices with serve: codes, device tokens and serve's certificate.
	"internal/device":   {"internal/store"},
	"internal/beat":     {"internal/proc", "internal/store"},
	"internal/worktree": {"internal/proc", "internal/refusal", "internal/store"},
	"internal/config":   {"internal/esc", "internal/refusal", "internal/store", "internal/worktree"},
	"internal/taskdir":  {"internal/esc", "internal/proc", "internal/store", "internal/worktree"},
	// redact judges text alone, so nothing it hides depends on a task; worktree tells it a git sha.
	"internal/redact":  {"internal/esc", "internal/worktree"},
	"internal/harness": {"internal/asset", "internal/proc", "internal/refusal", "internal/store"},
	"internal/layout":  {"internal/asset", "internal/config", "internal/refusal", "internal/store", "internal/taskdir", "internal/worktree"},
	"internal/pane":    {"internal/desktop", "internal/harness", "internal/proc", "internal/refusal", "internal/store"},
	"internal/service": {"internal/beat", "internal/pane", "internal/proc", "internal/store"},
	// First-party plugins see only the hook protocol and low-level helpers, never tasks.
	"plugins/gitdelivery":    {"internal/esc", "internal/plugin/hook", "internal/proc", "internal/worktree", "sdk"},
	"plugins/githubdelivery": {"internal/esc", "internal/plugin/hook", "internal/proc", "internal/worktree", "sdk"},
	"plugins/notify":         {"internal/desktop", "internal/plugin/hook", "internal/proc", "internal/store", "sdk"},
	"internal/plugin": {"internal/asset", "internal/config", "internal/esc", "internal/plugin/hook", "internal/proc", "internal/refusal",
		"internal/store", "internal/worktree", "plugins/gitdelivery", "plugins/githubdelivery", "plugins/notify", "sdk"},
	"internal/task": {"internal/asset", "internal/beat", "internal/config", "internal/esc", "internal/harness", "internal/layout",
		"internal/pane", "internal/plugin", "internal/plugin/hook", "internal/proc", "internal/redact", "internal/refusal", "internal/store",
		"internal/taskdir", "internal/worktree", "sdk"},
	// search reads the records task and taskdir name and shows only what redact leaves; task never
	// calls it.
	"internal/search": {"internal/esc", "internal/redact", "internal/refusal", "internal/store", "internal/task", "internal/taskdir"},
	// Schedule actions refuse stale views with a why and a step.
	"internal/schedule": {"internal/refusal", "internal/store", "internal/task"},
	// formula runs workflows on the queue; its gates refuse with a why and a step (refusal).
	"internal/formula": {"internal/esc", "internal/redact", "internal/refusal", "internal/store", "internal/task"},
	// plan writes proposed steps as a formula file; its refusals carry a why and a step.
	"internal/plan": {"internal/esc", "internal/formula", "internal/layout", "internal/refusal", "internal/store", "internal/task"},
	// chat owns the processes of the workbench's lead agents and wakes them for munsu mail: harness
	// starts and speaks to them, proc proves whose they are, task holds the chats' records and mail.
	"internal/chat": {"internal/harness", "internal/proc", "internal/refusal", "internal/store", "internal/task"},
	"internal/api":  {"internal/beat", "internal/proc", "internal/refusal", "internal/store", "internal/task", "internal/taskdir"},
	"internal/snapshot": {"internal/beat", "internal/esc", "internal/harness", "internal/layout", "internal/pane", "internal/plugin",
		"internal/proc", "internal/store", "internal/task", "internal/taskdir", "internal/ui"},
	"internal/dashboard": {"internal/esc", "internal/plugin", "internal/snapshot", "internal/store", "internal/task", "internal/ui"},
	// The workbench is a handler any host can mount: it reads tasks, never the CLI or a process.
	// It reads a task as munsu ls does (snapshot), names the journal's kinds (taskdir), maps a
	// refusal to its why and step (refusal), checks the watcher before a start or review (beat,
	// proc) and gives a page no pane host when config.yaml does not load (pane). It checks paired
	// devices and mints pairing codes (device), shown as a QR code (qr). It runs workflows and records decisions
	// (formula), and uses the same locked schedule operations as the CLI (schedule). It asks the
	// owner of the lead agents' processes to pass a message on (chat), and starts none itself. It
	// shows the plans a chat's agent proposed and records the Human's answer to one (plan). It
	// redacts the text of chats, plans and runs before a page shows it (redact), and searches
	// the records as munsu search does (search).
	"internal/web": {"internal/beat", "internal/chat", "internal/device", "internal/formula", "internal/pane", "internal/plan", "internal/proc", "internal/qr", "internal/redact", "internal/refusal", "internal/schedule", "internal/search", "internal/snapshot",
		"internal/store", "internal/task", "internal/taskdir"},
	// The watcher advances formula runs, as it runs schedules, before it dispatches the queue.
	"internal/watch": {"internal/beat", "internal/config", "internal/esc", "internal/formula", "internal/harness", "internal/layout", "internal/pane",
		"internal/plugin", "internal/plugin/hook", "internal/proc", "internal/redact", "internal/refusal", "internal/schedule", "internal/store",
		"internal/task", "internal/taskdir", "internal/worktree", "sdk"},
	// The CLI is the composition root.
	// cli's serve gives the chats' owner its life, which ends before serve does.
	"internal/cli": {"internal/api", "internal/asset", "internal/beat", "internal/chat", "internal/config", "internal/dashboard", "internal/device", "internal/esc",
		"internal/formula", "internal/harness", "internal/layout", "internal/mcp", "internal/pane", "internal/plan", "internal/plugin",
		"internal/plugin/hook", "internal/proc", "internal/qr", "internal/refusal", "internal/schedule", "internal/search", "internal/service", "internal/snapshot",
		"internal/store", "internal/task", "internal/taskdir", "internal/ui", "internal/watch", "internal/web", "internal/worktree", "sdk"},
}

// hostFree packages are embedded by hosts other than the CLI, so they may not import these
// third-party modules (or their subpackages) of the CLI's own.
var hostFree = map[string][]string{
	"internal/web": {"github.com/spf13/cobra", "github.com/spf13/pflag"},
}

// execAllowed may import os/exec or call procCalls. internal/task is not among them: it reaches
// processes only through proc, harness, pane and worktree.
var execAllowed = []string{
	"internal/proc",     // commands, lsof, ps, exec of a seat
	"internal/worktree", // git
	"internal/harness",  // version_cmd and its PATH lookup
	"internal/pane",     // tmux, herdr and rex
	"internal/desktop",  // the OS notifier and opener
	"internal/service",  // launchctl and systemctl
	"internal/plugin",   // plugin executables
	"internal/store",    // LookPath only
	"plugins/gitdelivery",
	"plugins/githubdelivery",
	"plugins/notify",
}

// procCalls start a process without os/exec; they are held to execAllowed too.
var procCalls = map[string][]string{
	"os":      {"StartProcess"},
	"syscall": {"StartProcess", "ForkExec", "Exec"},
}

func allowed(patterns []string, pkg string) bool { return slices.Contains(patterns, pkg) }

type goFile struct {
	pkg, path string // pkg is module-relative
	ast       *ast.File
}

// sources parses every non-test Go file of the module, skipping dot, underscore and testdata
// dirs as the go tool does.
func sources(t *testing.T) (string, []goFile) {
	t.Helper()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	mod := ""
	f, err := os.Open(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for sc := bufio.NewScanner(f); sc.Scan(); {
		if m, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "module "); ok {
			mod = strings.TrimSpace(m)
			break
		}
	}
	if mod == "" {
		t.Fatal("go.mod has no module line")
	}
	var files []goFile
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if p != root && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		af, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, filepath.Dir(p))
		files = append(files, goFile{filepath.ToSlash(rel), p, af})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no Go sources found")
	}
	return mod, files
}

// imports maps each file-local import name to its path.
func imports(f *ast.File) map[string]string {
	out := map[string]string{}
	for _, imp := range f.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		out[name] = path
	}
	return out
}

// layerViolations is every import of a module package f's row does not allow, or f's package
// when it has no row.
func layerViolations(mod string, f goFile) []string {
	deps, known := layers[f.pkg]
	if !known {
		return []string{f.pkg + ": package is not in the boundary table (internal/boundaries_test.go); place it deliberately"}
	}
	var vs []string
	for _, path := range imports(f.ast) {
		if dep, ok := strings.CutPrefix(path, mod+"/"); ok && !allowed(deps, dep) {
			vs = append(vs, f.path+": "+f.pkg+" may not import "+dep)
		}
		for _, banned := range hostFree[f.pkg] {
			if path == banned || strings.HasPrefix(path, banned+"/") {
				vs = append(vs, f.path+": "+f.pkg+" is mounted by other hosts and may not import "+path)
			}
		}
	}
	return vs
}

// execViolations is every os/exec import and procCalls use in f when its package may not start
// processes.
func execViolations(f goFile) []string {
	if allowed(execAllowed, f.pkg) {
		return nil
	}
	imps := imports(f.ast)
	var vs []string
	for _, path := range imps {
		if path == "os/exec" {
			vs = append(vs, f.path+": imports os/exec; only "+strings.Join(execAllowed, ", ")+" may start processes")
		}
	}
	ast.Inspect(f.ast, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok && slices.Contains(procCalls[imps[id.Name]], sel.Sel.Name) {
				vs = append(vs, f.path+": "+id.Name+"."+sel.Sel.Name+" starts a process; only "+strings.Join(execAllowed, ", ")+" may")
			}
		}
		return true
	})
	return vs
}

// webActions are the task functions the CLI's start, stop, review, dismiss, send and inbox call,
// and the hand-in read, which the workbench's actions must call too rather than a path of their
// own.
var webActions = []string{"Start", "Stop", "Review", "DismissFinding", "Send", "Inbox", "Ack", "Changes", "ChangedFileDiff"}

// calls is every pkg.Name selector in f whose pkg is the import path path.
func calls(f *ast.File, path string) []string {
	imps := imports(f)
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok && imps[id.Name] == path {
				out = append(out, sel.Sel.Name)
			}
		}
		return true
	})
	return out
}

func TestBoundaries(t *testing.T) {
	mod, files := sources(t)
	var vs []string
	seen := map[string]bool{}
	var webCalls []string
	for _, f := range files {
		seen[f.pkg] = true
		if f.pkg == "internal/web" {
			webCalls = append(webCalls, calls(f.ast, mod+"/internal/task")...)
		}
		for _, v := range layerViolations(mod, f) {
			if !slices.Contains(vs, v) {
				vs = append(vs, v)
			}
		}
		vs = append(vs, execViolations(f)...)
	}
	for pkg := range layers {
		if !seen[pkg] {
			vs = append(vs, pkg+": in the boundary table but has no Go source; drop its row")
		}
	}
	for _, fn := range webActions {
		if !slices.Contains(webCalls, fn) {
			vs = append(vs, "internal/web: no call of task."+fn+"; its action must call what the CLI calls")
		}
	}
	slices.Sort(vs)
	for _, v := range vs {
		t.Error(v)
	}

	// The gate is live: each rule blocks a synthetic file, and its nearest valid case passes.
	const m = "example.com/m"
	parse := func(pkg, src string) goFile {
		af, err := parser.ParseFile(token.NewFileSet(), "x.go", src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		return goFile{pkg, "x.go", af}
	}
	for _, c := range []struct {
		name, pkg, src string
		layer, exec    bool
	}{
		{"an unlisted package", "internal/brandnew", "package x\n", true, false},
		{"a listed package", "internal/refusal", "package x\n", false, false},
		{"a plugin reaching tasks", "plugins/notify", "package x\nimport _ \"" + m + "/internal/task\"\n", true, false},
		{"a plugin reaching the hook protocol", "plugins/notify", "package x\nimport _ \"" + m + "/internal/plugin/hook\"\n", false, false},
		{"task importing os/exec", "internal/task", "package x\nimport _ \"os/exec\"\n", false, true},
		{"task calling an aliased syscall.Exec", "internal/task", "package x\nimport sc \"syscall\"\nvar _ = sc.Exec\n", false, true},
		{"task exec'ing through proc", "internal/task", "package x\nimport \"" + m + "/internal/proc\"\nimport \"syscall\"\nvar _, _ = proc.Exec, syscall.Getpgid\n", false, false},
		{"proc importing os/exec", "internal/proc", "package x\nimport _ \"os/exec\"\n", false, false},
		{"web reaching the CLI", "internal/web", "package x\nimport _ \"" + m + "/internal/cli\"\n", true, false},
		{"web reaching the API", "internal/web", "package x\nimport _ \"" + m + "/internal/api\"\n", true, false},
		{"web importing pflag", "internal/web", "package x\nimport _ \"github.com/spf13/pflag\"\n", true, false},
		{"web importing cobra", "internal/web", "package x\nimport _ \"github.com/spf13/cobra\"\n", true, false},
		{"web importing os/exec", "internal/web", "package x\nimport _ \"os/exec\"\n", false, true},
		{"web reading tasks with templ", "internal/web", "package x\nimport _ \"" + m + "/internal/task\"\nimport _ \"github.com/a-h/templ\"\n", false, false},
	} {
		f := parse(c.pkg, c.src)
		if got := len(layerViolations(m, f)) > 0; got != c.layer {
			t.Errorf("%s: layer violation %v, want %v", c.name, got, c.layer)
		}
		if got := len(execViolations(f)) > 0; got != c.exec {
			t.Errorf("%s: process violation %v, want %v", c.name, got, c.exec)
		}
	}
	// The call check is live: an aliased import's call counts, another package's same name does not.
	for _, c := range []struct {
		name, src string
		want      bool
	}{
		{"an aliased task.Stop", "package x\nimport tk \"" + m + "/internal/task\"\nvar _ = tk.Stop\n", true},
		{"another package's Stop", "package x\nimport task \"" + m + "/internal/other\"\nvar _ = task.Stop\n", false},
	} {
		if got := slices.Contains(calls(parse("internal/web", c.src).ast, m+"/internal/task"), "Stop"); got != c.want {
			t.Errorf("%s: counted %v, want %v", c.name, got, c.want)
		}
	}
}
