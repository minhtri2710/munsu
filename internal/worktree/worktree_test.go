package worktree

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func tempDir(t *testing.T) string {
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// primary makes a repo with two commits; a.txt changes between them, so the first
// commit's blob is reachable only through that commit.
func primary(t *testing.T) (dir, first, second string) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@t")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@t")
	dir = filepath.Join(tempDir(t), "primary")
	git(t, tempDir(t), "init", "-q", "-b", "main", dir)
	for _, body := range []string{"one\n", "two\n"} {
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, dir, "add", "a.txt")
		git(t, dir, "commit", "-q", "-m", body)
		first, second = second, git(t, dir, "rev-parse", "HEAD")
	}
	return dir, first, second
}

// hostGit puts a wrapper in front of the real git that logs each call; at cleanup every
// logged call must start with the §8 prefix.
func hostGit(t *testing.T) (Git, string) {
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := tempDir(t)
	log := filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\nexec " + real + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		calls, _ := os.ReadFile(log)
		for _, c := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
			if !strings.HasPrefix(c, strings.Join(GitArgv(), " ")+" ") {
				t.Errorf("git call without the prefix: %q", c)
			}
		}
	})
	return Git{PATH: dir + ":" + os.Getenv("PATH")}, log
}

func TestRunPrefixFilteredPATHAndStrip(t *testing.T) {
	out := tempDir(t)
	good, seat, cwd := tempDir(t), tempDir(t), tempDir(t)
	fake := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$FAKE_OUT/argv\"\n/usr/bin/env > \"$FAKE_OUT/env\"\n"
	evil := "#!/bin/sh\n/usr/bin/touch \"$FAKE_OUT/evil\"\n"
	for dir, script := range map[string]string{good: fake, seat: evil, cwd: evil} {
		if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("FAKE_OUT", out)
	t.Setenv("GOMODCACHE", "/human/modcache")
	t.Setenv("GOCACHE", "/human/gocache")

	g := Git{Dir: cwd, PATH: seat + ":.::" + good, Roots: []string{seat}, Strip: []string{"GOMODCACHE"}}
	if _, err := g.Run(context.Background(), "status", "--porcelain"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, "evil")); err == nil {
		t.Fatal("ran a git from a seat root or a relative PATH entry")
	}
	argv, _ := os.ReadFile(filepath.Join(out, "argv"))
	want := append(GitArgv(), "status", "--porcelain")
	if got := strings.Split(strings.TrimSpace(string(argv)), "\n"); !slices.Equal(got, want) {
		t.Fatalf("argv %q, want %q", got, want)
	}
	if !slices.Equal(GitArgv(), []string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "credential.helper="}) {
		t.Fatalf("prefix %q", GitArgv())
	}
	env, _ := os.ReadFile(filepath.Join(out, "env"))
	lines := strings.Split(string(env), "\n")
	if slices.Contains(lines, "GOMODCACHE=/human/modcache") {
		t.Fatal("cache variable GOMODCACHE reached git")
	}
	if !slices.Contains(lines, "GOCACHE=/human/gocache") || !slices.Contains(lines, "PATH="+good) {
		t.Fatalf("env lost an unlisted variable or the filtered PATH:\n%s", env)
	}
}

func TestRunLookGit(t *testing.T) {
	script := func(mode os.FileMode) func(string) error {
		return func(p string) error { return os.WriteFile(p, []byte("#!/bin/sh\n"), mode) }
	}
	tests := []struct {
		name string
		seat bool
		make func(path string) error
		want string
	}{
		{"git under a seat root", true, script(0o755), "not found on the filtered PATH"},
		{"git outside the seat roots", false, script(0o755), ""},
		{"git is a directory", false, func(p string) error { return os.Mkdir(p, 0o755) }, "not found on the filtered PATH"},
		{"git is not executable", false, script(0o644), "not found on the filtered PATH"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := tempDir(t)
			if err := tt.make(filepath.Join(dir, "git")); err != nil {
				t.Fatal(err)
			}
			g := Git{PATH: dir}
			if tt.seat {
				g.Roots = []string{dir}
			}
			_, err := g.Run(context.Background(), "status")
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestCoreNames(t *testing.T) {
	for name, ok := range map[string]bool{"direct": true, "git-worktree": true, "clone": true, "treehouse": false} {
		if _, got := Core(name, Git{}); got != ok {
			t.Errorf("Core(%q) = %v, want %v", name, got, ok)
		}
	}
}

func TestAcquireInspectRelease(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		provider string
		reader   bool
	}{
		{"git-worktree", false},
		{"git-worktree", true},
		{"clone", false},
		{"clone", true},
	} {
		prim, first, second := primary(t)
		dest := filepath.Join(tempDir(t), "tree")
		g, _ := hostGit(t)
		p, _ := Core(tc.provider, g)
		tree, err := p.Acquire(ctx, Spec{Primary: prim, Dest: dest, Branch: "munsu/fix-soldier-1", Base: second, Sha: first, Reader: tc.reader})
		if err != nil {
			t.Fatalf("%s reader=%v: %v", tc.provider, tc.reader, err)
		}

		head, branch := git(t, dest, "rev-parse", "HEAD"), git(t, dest, "branch", "--show-current")
		if tc.reader && (head != first || branch != "") {
			t.Errorf("%s reader: HEAD %s on %q, want detached at the round sha %s", tc.provider, head, branch, first)
		}
		if !tc.reader && (head != second || branch != "munsu/fix-soldier-1") {
			t.Errorf("%s writer: HEAD %s on %q, want munsu/fix-soldier-1 at %s", tc.provider, head, branch, second)
		}

		want := Tree{Path: dest, GitDir: filepath.Join(dest, ".git"), CommonDir: filepath.Join(dest, ".git")}
		if tc.provider == "git-worktree" {
			want.GitDir = filepath.Join(prim, ".git", "worktrees", "tree")
			want.CommonDir = filepath.Join(prim, ".git")
		}
		if got, err := p.Inspect(ctx, dest); err != nil || got != want || tree != want {
			t.Errorf("%s: Inspect %+v (%v), Acquire %+v, want %+v", tc.provider, got, err, tree, want)
		}

		if err := p.Release(ctx, tree); err != nil {
			t.Fatalf("%s release: %v", tc.provider, err)
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Errorf("%s: tree still present after Release: %v", tc.provider, err)
		}
		if list := git(t, prim, "worktree", "list"); strings.Contains(list, dest) {
			t.Errorf("%s: primary still lists the tree:\n%s", tc.provider, list)
		}
	}
}

// TestDirect pins that a direct tree is the primary itself, and that neither Acquire nor
// Release runs a git command that changes it.
func TestDirect(t *testing.T) {
	ctx := context.Background()
	prim, _, second := primary(t)
	g, log := hostGit(t)
	p, _ := Core("direct", g)
	tree, err := p.Acquire(ctx, Spec{Primary: prim, Dest: filepath.Join(tempDir(t), "tree"), Branch: "munsu/fix-soldier-1", Base: second})
	if want := (Tree{Path: prim, GitDir: filepath.Join(prim, ".git"), CommonDir: filepath.Join(prim, ".git")}); err != nil || tree != want {
		t.Fatalf("Acquire = %+v, %v; want %+v", tree, err, want)
	}
	if err := p.Release(ctx, tree); err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(log)
	if c := strings.TrimSpace(string(calls)); strings.Count(c, "\n") != 0 || !strings.Contains(c, " rev-parse ") {
		t.Errorf("git calls %q, want one rev-parse", c)
	}
	if b := git(t, prim, "branch", "--format=%(refname:short)"); b != "main" || git(t, prim, "status", "--porcelain") != "" {
		t.Errorf("primary changed: branches %q", b)
	}
}

func TestCloneRelease(t *testing.T) {
	p, _ := Core("clone", Git{})
	for _, tc := range []struct{ name, path, err string }{
		{"relative path", "tree", `"tree" is not an absolute path`},
		{"absolute path", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := tempDir(t)
			t.Chdir(dir)
			if err := os.Mkdir("tree", 0o700); err != nil {
				t.Fatal(err)
			}
			path := tc.path
			if path == "" {
				path = filepath.Join(dir, "tree")
			}
			err := p.Release(context.Background(), Tree{Path: path})
			_, stat := os.Stat(filepath.Join(dir, "tree"))
			if tc.err == "" && (err != nil || !os.IsNotExist(stat)) || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err) || stat != nil) {
				t.Errorf("err %v, tree stat %v, want %q", err, stat, tc.err)
			}
		})
	}
}

func TestCloneSharesObjectsWithoutHardlinks(t *testing.T) {
	prim, _, second := primary(t)
	dest := filepath.Join(tempDir(t), "reader")
	g, log := hostGit(t)
	p, _ := Core("clone", g)
	if _, err := p.Acquire(context.Background(), Spec{Primary: prim, Dest: dest, Sha: second, Reader: true}); err != nil {
		t.Fatal(err)
	}
	if calls, _ := os.ReadFile(log); !strings.Contains(string(calls), " clone --shared --no-checkout -- "+prim+" "+dest+"\n") {
		t.Fatalf("no clone --shared --no-checkout call in:\n%s", calls)
	}
	alt, err := os.ReadFile(filepath.Join(dest, ".git", "objects", "info", "alternates"))
	if err != nil || strings.TrimSpace(string(alt)) != filepath.Join(prim, ".git", "objects") {
		t.Fatalf("alternates %q (%v), want the primary's object store", alt, err)
	}
	inodes := func(root string) map[uint64]string {
		m := map[uint64]string{}
		filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				fi, _ := d.Info()
				m[fi.Sys().(*syscall.Stat_t).Ino] = path
			}
			return nil
		})
		return m
	}
	prims := inodes(filepath.Join(prim, ".git", "objects"))
	for ino, path := range inodes(filepath.Join(dest, ".git")) {
		if p, ok := prims[ino]; ok {
			t.Errorf("%s is hardlinked to the primary's %s", path, p)
		}
	}
}

func TestAdopt(t *testing.T) {
	ctx := context.Background()
	head := func(ref string) func(*testing.T, string, string) {
		return func(t *testing.T, prim, _ string) {
			if err := os.WriteFile(filepath.Join(prim, ".git", "worktrees", "tree", "HEAD"), []byte("ref: "+ref+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name string
		edit func(t *testing.T, prim, first string)
		err  string
	}{
		{"corrupted object store", func(t *testing.T, prim, first string) {
			blob := git(t, prim, "rev-parse", first+":a.txt")
			if err := os.Remove(filepath.Join(prim, ".git", "objects", blob[:2], blob[2:])); err != nil {
				t.Fatal(err)
			}
		}, "git fsck --connectivity-only"},
		{"clean object store", func(*testing.T, string, string) {}, ""},
		{"HEAD names a missing branch", head("refs/heads/missing"), "git rev-parse --verify HEAD"},
		{"HEAD names an existing branch", head("refs/heads/main"), ""},
	} {
		prim, first, _ := primary(t)
		g, _ := hostGit(t)
		p, _ := Core("git-worktree", g)
		dest := filepath.Join(tempDir(t), "tree")
		if _, err := p.Acquire(ctx, Spec{Primary: prim, Dest: dest, Branch: "munsu/fix-soldier-1", Base: first}); err != nil {
			t.Fatal(err)
		}
		tc.edit(t, prim, first)
		_, err := Adopt(ctx, g, p, dest)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: err %v, want %q", tc.name, err, tc.err)
		}
	}
}
