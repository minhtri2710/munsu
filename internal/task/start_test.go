package task

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestStartBaseFast(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	wantSha := git(t, f.primary, "rev-parse", "HEAD")

	tk := &Task{ID: "tfast"}
	branch, sha, ok := tk.startBaseFast(f.primary, "")
	if !ok || branch != "main" || sha != wantSha {
		t.Fatalf("startBaseFast(default) = (%q, %q, %v), want (main, %s, true)", branch, sha, ok, wantSha)
	}

	// Explicit base branch matches the same commit.
	branch, sha, ok = tk.startBaseFast(f.primary, "main")
	if !ok || branch != "main" || sha != wantSha {
		t.Fatalf("startBaseFast(explicit) = (%q, %q, %v), want (main, %s, true)", branch, sha, ok, wantSha)
	}

	// Existing loose seat branch forces fallback to git so refusal reports exact commit count.
	git(t, f.primary, "branch", seatBranch("tfast", "soldier-1"), wantSha)
	if _, _, ok := tk.startBaseFast(f.primary, ""); ok {
		t.Fatalf("startBaseFast returned ok=true when loose seat branch exists")
	}
	git(t, f.primary, "branch", "-D", seatBranch("tfast", "soldier-1"))

	// Unrelated task's seat branch does not block tfast.
	git(t, f.primary, "branch", seatBranch("other", "soldier-1"), wantSha)
	if _, sha, ok := tk.startBaseFast(f.primary, ""); !ok || sha != wantSha {
		t.Fatalf("startBaseFast with unrelated seat branch = (%q, %v), want (%s, true)", sha, ok, wantSha)
	}

	// A formula run's branch is no seat's of a task with id run, whose own seat branch still is.
	runBranch := "munsu/run-a38a01ea-7517-4c05-a4f8-192168805231"
	git(t, f.primary, "branch", runBranch, wantSha)
	if _, _, ok := (&Task{ID: "run"}).startBaseFast(f.primary, ""); !ok || isSeatBranch("run", runBranch) || !isSeatBranch("run", seatBranch("run", "soldier-1")) {
		t.Fatalf("a run's branch is taken for a seat's of task run")
	}

	// Packed-refs resolution works when loose ref is packed, and conflicting packed seat branch falls back.
	git(t, f.primary, "pack-refs", "--all")
	if _, sha, ok := tk.startBaseFast(f.primary, ""); !ok || sha != wantSha {
		t.Fatalf("startBaseFast after pack-refs = (%q, %v), want (%s, true)", sha, ok, wantSha)
	}
	git(t, f.primary, "branch", seatBranch("tfast", "soldier-1"), wantSha)
	git(t, f.primary, "pack-refs", "--all")
	if _, _, ok := tk.startBaseFast(f.primary, ""); ok {
		t.Fatalf("startBaseFast returned ok=true when packed seat branch exists")
	}
	git(t, f.primary, "branch", "-D", seatBranch("tfast", "soldier-1"))

	// Missing base branch falls back.
	if _, _, ok := tk.startBaseFast(f.primary, "nonexistent"); ok {
		t.Fatalf("startBaseFast returned ok=true for missing branch")
	}

	// Detached HEAD falls back.
	git(t, f.primary, "checkout", "--detach", wantSha)
	if _, _, ok := tk.startBaseFast(f.primary, ""); ok {
		t.Fatalf("startBaseFast returned ok=true on detached HEAD")
	}
}

func TestParseGlobalGitConfigFast(t *testing.T) {
	t.Parallel()
	d := t.TempDir()

	simple := filepath.Join(d, "simple")
	noErr(t, os.WriteFile(simple, []byte(
		"# comment\n"+
			"[user]\n"+
			"\tname = Alice Example\n"+
			"\temail = alice@example.com\n"+
			"\tsigningkey = ABC\n"+
			"[core]\n"+
			"\teditor = vim\n"+
			"[alias]\n"+
			"\tco = checkout\n"+
			"\tSt = status -sb\n",
	), 0o600))
	got, ok := parseGlobalGitConfigFast([]string{simple})
	want := [][2]string{
		{"user.name", "Alice Example"},
		{"user.email", "alice@example.com"},
		{"alias.co", "checkout"},
		{"alias.st", "status -sb"},
	}
	if !ok || !slices.Equal(got, want) {
		t.Fatalf("parseGlobalGitConfigFast(simple) = (%v, %v), want (%v, true)", got, ok, want)
	}

	for _, tc := range []struct {
		name string
		body string
	}{
		{"include section", "[include]\n\tpath = ~/.other\n[user]\n\tname = A\n"},
		{"includeIf subsection", "[includeIf \"gitdir:~/work/\"]\n\tpath = ~/.work\n"},
		{"dotted include", "[include.work]\n\tpath = ~/.work\n"},
		{"alias subsection", "[alias \"sub\"]\n\tx = status\n"},
		{"quoted value", "[alias]\n\tq = \"!echo hi\"\n"},
		{"line continuation", "[alias]\n\tml = !echo a \\\n\tb\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(d, tc.name)
			noErr(t, os.WriteFile(p, []byte(tc.body), 0o600))
			if _, ok := parseGlobalGitConfigFast([]string{p}); ok {
				t.Fatalf("parseGlobalGitConfigFast(%s) = ok, want fallback", tc.name)
			}
		})
	}
}
