package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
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
// logged call must start with the GitArgv prefix.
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
	return Git{Env: slices.Concat(os.Environ(), []string{"PATH=" + dir + ":" + os.Getenv("PATH")})}, log
}

func TestRunPrefixAndEnv(t *testing.T) {
	out := tempDir(t)
	good, cwd := tempDir(t), tempDir(t)
	fake := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$FAKE_OUT/argv\"\n/usr/bin/env > \"$FAKE_OUT/env\"\n"
	if err := os.WriteFile(filepath.Join(good, "git"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_OUT", out)
	t.Setenv("GOCACHE", "/human/gocache")

	g := Git{Dir: cwd, Env: slices.Concat(os.Environ(), []string{"PATH=" + good})}
	if _, err := g.Run(context.Background(), "status", "--porcelain"); err != nil {
		t.Fatal(err)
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
	if !slices.Contains(lines, "GOCACHE=/human/gocache") || !slices.Contains(lines, "PATH="+good) {
		t.Fatalf("env lost a variable or the PATH:\n%s", env)
	}

	// A git cut at ctx's end gets TERM first, so it removes its lock file, as git's own handler does.
	lock := "#!/bin/sh\ntrap '/bin/mv \"$FAKE_OUT/lock\" \"$FAKE_OUT/termed\"; kill $!; exit 143' TERM\n: > \"$FAKE_OUT/lock\"\n/bin/sleep 30 & wait $!\n"
	if err := os.WriteFile(filepath.Join(good, "git"), []byte(lock), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := g.Run(ctx, "fetch"); err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("Run = %v after %s, want an error within 2s", err, time.Since(start))
	}
	if _, err := os.Stat(filepath.Join(out, "lock")); err == nil {
		t.Fatal("the lock file outlived the cancelled git")
	}
	if _, err := os.Stat(filepath.Join(out, "termed")); err != nil {
		t.Fatalf("git's TERM trap did not run: %v", err)
	}
}

// TestQueries: the git queries task asks, each one argv, with a detached HEAD read only from
// git's quiet exit; a dir that is no repo is an error, not a detached HEAD.
func TestQueries(t *testing.T) {
	ctx := context.Background()
	prim, first, second := primary(t)
	g, log := hostGit(t)
	g.Dir = prim
	none := Git{Dir: tempDir(t), Env: g.Env}
	branch := func(g Git) string { b, d, err := g.Branch(ctx); return fmt.Sprintf("%s %v %v", b, d, err != nil) }
	ref := func(g Git) string { r, d, err := g.HeadRef(ctx); return fmt.Sprintf("%s %v %v", r, d, err != nil) }
	changes := func() string { out, err := g.Changes(ctx); return fmt.Sprintf("%q %v", out, err) }
	count := func(args ...string) string { n, err := g.Count(ctx, args...); return Commits(n, err) }
	for _, tc := range []struct {
		name, got, want, argv string
	}{
		{"branch", branch(g), "main false false", "symbolic-ref --short -q HEAD"},
		{"ref", ref(g), "refs/heads/main false false", "symbolic-ref -q HEAD"},
		{"clean", changes(), `"" <nil>`, "--no-optional-locks status --porcelain --untracked-files=normal"},
		{"one commit", count(first + ".." + second), "1 commit", "rev-list --count " + first + ".." + second},
		{"two commits", count("HEAD"), "2 commits", "rev-list --count HEAD"},
		{"no commit", count(second + "..HEAD"), "0 commits", ""},
		{"uncountable", count("nosuch"), "commits that git cannot count (git rev-list --count nosuch: fatal: ", ""},
		{"no repo", branch(none), " false true", ""},
		{"no repo ref", ref(none), " false true", ""},
	} {
		if !strings.HasPrefix(tc.got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, tc.got, tc.want)
		}
		if calls, _ := os.ReadFile(log); tc.argv != "" && !strings.Contains(string(calls), strings.Join(GitArgv(), " ")+" "+tc.argv+"\n") {
			t.Errorf("%s: no call %q in\n%s", tc.name, tc.argv, calls)
		}
	}
	os.WriteFile(filepath.Join(prim, "new.txt"), nil, 0o644)
	if c := changes(); c != `"?? new.txt" <nil>` {
		t.Errorf("untracked: %s", c)
	}
	git(t, prim, "checkout", "-q", "--detach")
	if b, r := branch(g), ref(g); b != " true false" || r != " true false" {
		t.Errorf("detached: branch %q, ref %q", b, r)
	}
}

func TestRunLookGit(t *testing.T) {
	script := func(mode os.FileMode) func(string) error {
		return func(p string) error { return os.WriteFile(p, []byte("#!/bin/sh\n"), mode) }
	}
	tests := []struct {
		name          string
		make          func(path string) error
		nilEnv, noGit bool
	}{
		{"git on the PATH", script(0o755), false, false},
		{"git is a directory", func(p string) error { return os.Mkdir(p, 0o755) }, false, true},
		{"git is not executable", script(0o644), false, true},
		{"nil Env does not inherit the process PATH", script(0o755), true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := tempDir(t)
			if err := tt.make(filepath.Join(dir, "git")); err != nil {
				t.Fatal(err)
			}
			g := Git{Env: []string{"PATH=" + dir}}
			if tt.nilEnv {
				g = Git{}
			}
			_, err := g.Run(context.Background(), "status")
			if tt.noGit != errors.Is(err, ErrNoGit) || !tt.noGit && err != nil {
				t.Fatalf("err = %v, want ErrNoGit %v", err, tt.noGit)
			}
		})
	}
}

// TestCoreNames pins the core names and each provider's capabilities, which task, watch and cli
// read in place of the names.
func TestCoreNames(t *testing.T) {
	for _, tc := range []struct {
		name string
		core bool
		caps Caps
	}{
		{"direct", true, Caps{InPrimary: true}},
		{"git-worktree", true, Caps{Branches: true, AtSeat: true}},
		{"clone", true, Caps{Fetch: true, AtSeat: true}},
		{"plugprov", false, Caps{}},
		{"", false, Caps{}},
	} {
		if _, got := Core(tc.name, Git{}); got != tc.core {
			t.Errorf("Core(%q) = %v, want %v", tc.name, got, tc.core)
		}
		if got := CapsOf(tc.name); got != tc.caps {
			t.Errorf("CapsOf(%q) = %+v, want %+v", tc.name, got, tc.caps)
		}
		if got := slices.Contains(Names, tc.name); got != tc.core {
			t.Errorf("Names holds %q: %v, want %v", tc.name, got, tc.core)
		}
	}
}

func TestAcquireInspectRelease(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		provider string
		reader   bool
		branch   string // the writer's branch before Acquire: "", "base", "commit" past it, "held" by another worktree, or the "primary"'s
	}{
		{"git-worktree", false, ""},
		{"git-worktree", true, ""},
		{"git-worktree", false, "base"},
		{"git-worktree", false, "commit"},
		{"git-worktree", false, "held"},
		{"git-worktree", false, "primary"},
		{"clone", false, ""},
		{"clone", true, ""},
	} {
		prim, first, second := primary(t)
		dest := filepath.Join(tempDir(t), "tree")
		g, _ := hostGit(t)
		p, _ := Core(tc.provider, g)
		tip, held := second, filepath.Join(tempDir(t), "held")
		switch tc.branch {
		case "base":
			git(t, prim, "branch", "munsu/fix-soldier-1", second)
		case "commit":
			tip = git(t, prim, "commit-tree", "-p", second, "-m", "c", second+"^{tree}")
			git(t, prim, "branch", "munsu/fix-soldier-1", tip)
		case "held":
			git(t, prim, "worktree", "add", "-q", "-b", "munsu/fix-soldier-1", held, second)
		case "primary":
			git(t, prim, "switch", "-q", "-c", "munsu/fix-soldier-1")
			held = prim
		}
		tree, err := p.Acquire(ctx, Spec{Primary: prim, Dest: dest, Branch: "munsu/fix-soldier-1", Base: second, Sha: first, Reader: tc.reader})
		if step := map[string]string{"held": "; switch that worktree to another branch, or remove it", "primary": "; switch it to another branch"}[tc.branch]; step != "" {
			if err == nil || !strings.HasSuffix(err.Error(), "branch munsu/fix-soldier-1 is checked out in the worktree "+held+step) {
				t.Errorf("%s branch: err %v, want it named with %s and %q", tc.branch, err, held, step)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s reader=%v branch=%q: %v", tc.provider, tc.reader, tc.branch, err)
		}

		head, branch := git(t, dest, "rev-parse", "HEAD"), git(t, dest, "branch", "--show-current")
		if tc.reader && (head != first || branch != "") {
			t.Errorf("%s reader: HEAD %s on %q, want detached at the round sha %s", tc.provider, head, branch, first)
		}
		if !tc.reader && (head != tip || branch != "munsu/fix-soldier-1") {
			t.Errorf("%s writer, branch %q: HEAD %s on %q, want munsu/fix-soldier-1 at %s", tc.provider, tc.branch, head, branch, tip)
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
