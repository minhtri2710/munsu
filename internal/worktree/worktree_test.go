package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/testwait"
)

func tempDir(t *testing.T) string {
	d, err := filepath.EvalSymlinks(t.TempDir())
	noErr(t, err)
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
		noErr(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte(body), 0o644))
		git(t, dir, "add", "a.txt")
		git(t, dir, "commit", "-q", "-m", body)
		first, second = second, git(t, dir, "rev-parse", "HEAD")
	}
	return dir, first, second
}

func hostGit(t *testing.T) (Git, string) {
	real, err := exec.LookPath("git")
	noErr(t, err)
	dir := tempDir(t)
	log := filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\nexec " + real + " \"$@\"\n"
	noErr(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755))
	t.Cleanup(func() {
		calls, _ := os.ReadFile(log)
		for _, c := range strings.Fields(strings.ReplaceAll(string(calls), " ", "\x00")) {
			c = strings.ReplaceAll(c, "\x00", " ")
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
	noErr(t, os.WriteFile(filepath.Join(good, "git"), []byte(fake), 0o755))
	t.Setenv("FAKE_OUT", out)
	t.Setenv("GOCACHE", "/human/gocache")
	t.Setenv("LC_ALL", "vi_VN.UTF-8")

	g := Git{Dir: cwd, Env: slices.Concat(os.Environ(), []string{"PATH=" + good})}
	if _, err := g.Run(context.Background(), "status", "--porcelain"); err != nil {
		t.Fatal(err)
	}
	argv, _ := os.ReadFile(filepath.Join(out, "argv"))
	want := append(GitArgv(), "status", "--porcelain")
	if got := strings.Split(strings.TrimSpace(string(argv)), "\n"); !slices.Equal(got, want) {
		t.Fatalf("argv %q, want %q", got, want)
	}
	if !slices.Equal(GitArgv(), []string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "credential.helper=", "-c", "maintenance.auto=false"}) {
		t.Fatalf("prefix %q", GitArgv())
	}
	env, _ := os.ReadFile(filepath.Join(out, "env"))
	lines := strings.Split(string(env), "\n")
	if !slices.Contains(lines, "GOCACHE=/human/gocache") || !slices.Contains(lines, "PATH="+good) || !slices.Contains(lines, "LC_ALL=C") || slices.Contains(lines, "LC_ALL=vi_VN.UTF-8") {
		t.Fatalf("env lost a variable or the PATH, or kept the Human's locale:\n%s", env)
	}

	// A git that exited 0 has succeeded with what it wrote, and Run returns a second after it with no
	// deadline on ctx, though a child of git holds its stdout and writes later.
	late := "#!/bin/sh\n" + testwait.NewHold(t, "echo late").Sh + "echo out\n"
	noErr(t, os.WriteFile(filepath.Join(good, "git"), []byte(late), 0o755))
	start := time.Now()
	if out, err := g.Run(context.Background(), "worktree", "remove"); err != nil || out != "out" || time.Since(start) > 3*time.Second {
		t.Fatalf("Run = %q, %v after %s, want out and no error within 3s", out, err, time.Since(start))
	}

	// A git cut at ctx's end gets TERM first, so it removes its lock file, as git's own handler
	// does. ctx ends once the fake has its trap set, as its lock file shows; its loop sleeps in the
	// foreground, so the trap runs within one sleep, which a TERM just before a wait can miss.
	lock := "#!/bin/sh\ntrap '/bin/mv \"$FAKE_OUT/lock\" \"$FAKE_OUT/termed\"; exit 143' TERM\n: > \"$FAKE_OUT/lock\"\ni=0; while [ $i -lt 600 ]; do /bin/sleep 0.05; i=$((i+1)); done\n"
	noErr(t, os.WriteFile(filepath.Join(good, "git"), []byte(lock), 0o755))
	// The fake marks when it is ready, and the cut waits for that, so it lands where a row means it
	// to and not on the fake shell's own start, which load can stretch.
	cutAt := func(ready string) (context.Context, <-chan time.Time) {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		cut := make(chan time.Time, 1)
		go func() {
			for range 1000 {
				if _, err := os.Stat(ready); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
			cut <- time.Now()
		}()
		return ctx, cut
	}
	ctx, cut := cutAt(filepath.Join(out, "lock"))
	if _, err := g.Run(ctx, "fetch"); err == nil || time.Since(<-cut) > 1500*time.Millisecond {
		t.Fatalf("Run = %v, want an error within 1.5s of ctx's end", err)
	}
	if _, err := os.Stat(filepath.Join(out, "lock")); err == nil {
		t.Fatal("the lock file outlived the cancelled git")
	}
	if _, err := os.Stat(filepath.Join(out, "termed")); err != nil {
		t.Fatalf("git's TERM trap did not run: %v", err)
	}

	// A git deaf to TERM is killed a second after ctx's end, and Run returns then, though a child of
	// it holds its pipes: within 1.5s of ctx's end, as on main, where the kill closed them.
	h := testwait.NewHold(t, "")
	deaf := "#!/bin/sh\ntrap '' TERM\n" + h.Sh + ": > \"$FAKE_OUT/deaf\"\n" + h.Block + "\n"
	noErr(t, os.WriteFile(filepath.Join(good, "git"), []byte(deaf), 0o755))
	ctx, cut = cutAt(filepath.Join(out, "deaf"))
	if _, err := g.Run(ctx, "fetch"); err == nil || time.Since(<-cut) > 1500*time.Millisecond {
		t.Fatalf("Run on a git deaf to TERM = %v, want an error within 1.5s of ctx's end", err)
	}
}

// TestRunLimit keeps at most limit bytes of git's stdout: a git that writes past it, as a real
// git diff or one that never stops, is stopped and reported truncated with no error, whether it
// dies of SIGPIPE or ignores it; output within the limit is whole and trimmed as Run's; a failing
// git keeps Run's error.
func TestRunLimit(t *testing.T) {
	ctx := context.Background()
	prim, first, second := primary(t)
	big := strings.Repeat("0123456789abcdef\n", 64<<10)
	noErr(t, os.WriteFile(filepath.Join(prim, "big.txt"), []byte(big), 0o644))
	git(t, prim, "add", "big.txt")
	git(t, prim, "commit", "-q", "-m", "big")
	g, _ := hostGit(t)
	g.Dir = prim
	fakes := tempDir(t)
	fake := func(name, body string) Git {
		dir := filepath.Join(fakes, name)
		noErr(t, os.Mkdir(dir, 0o755))
		noErr(t, os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\n"+body), 0o755))
		return Git{Env: slices.Concat(os.Environ(), []string{"PATH=" + dir})}
	}
	for _, tc := range []struct {
		name  string
		g     Git
		limit int
		args  []string
		// out is the output whole, or its start when cut.
		out string
		cut bool
		err string
	}{
		{"a real diff past the limit", g, 4000, []string{"diff", second, "HEAD"}, "diff --git a/big.txt b/big.txt\nnew file mode", true, ""},
		{"a real diff within the limit", g, 4 << 20, []string{"diff", "--stat", first, second}, "a.txt | 2 +-\n 1 file changed, 1 insertion(+), 1 deletion(-)", false, ""},
		{"a git that never stops", fake("yes", "exec /usr/bin/yes 0123456789\n"), 100, nil, strings.Repeat("0123456789\n", 10)[:100], true, ""},
		{"a git deaf to SIGPIPE", fake("deaf", "trap '' PIPE\nwhile :; do echo 0123456789 || :; done\n"), 100, nil, strings.Repeat("0123456789\n", 10)[:100], true, ""},
		{"negative limit clamps to zero", fake("neg", "printf 'abc\\n'\n"), -5, nil, "", true, ""},
		{"exactly the limit", fake("exact", "printf 'abc\\n'\n"), 4, nil, "abc", false, ""},
		{"a git that fails", fake("fail", "echo partial; echo 'fatal: bad revision' >&2; exit 128\n"), 100, []string{"diff", "x"}, "", false, "git diff x: fatal: bad revision"},
	} {
		start := time.Now()
		out, cut, err := tc.g.RunLimit(ctx, tc.limit, tc.args...)
		took := time.Since(start)
		switch {
		case tc.err != "" && (err == nil || err.Error() != tc.err):
			t.Errorf("%s: err %v, want %q", tc.name, err, tc.err)
		case tc.err == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case cut != tc.cut || tc.cut && (len(out) != max(tc.limit, 0) || !strings.HasPrefix(out, tc.out)) || !tc.cut && out != tc.out:
			t.Errorf("%s: cut %v, %d bytes %.80q, want cut %v and %.80q", tc.name, cut, len(out), out, tc.cut, tc.out)
		case took > 3*time.Second:
			t.Errorf("%s: returned after %s", tc.name, took)
		}
	}
}

func TestQueries(t *testing.T) {
	ctx := context.Background()
	prim, first, second := primary(t)
	g, log := hostGit(t)
	g.Dir = prim
	none := Git{Dir: tempDir(t), Env: g.Env}
	branch := func(g Git) string { b, d, err := g.Branch(ctx); return fmt.Sprintf("%s %v %v", b, d, err != nil) }
	ref := func(g Git) string { r, d, err := g.HeadRef(ctx); return fmt.Sprintf("%s %v %v", r, d, err != nil) }
	changes := func() string { out, err := g.Changes(ctx); return fmt.Sprintf("%q %v", out, err) }
	count := func(args ...string) string { n, err := g.Count(ctx, args...); return fmt.Sprintf("%s %v", n, err) }
	for _, tc := range []struct {
		name, got, want, argv string
	}{
		{"branch", branch(g), "main false false", "symbolic-ref --short -q HEAD"},
		{"ref", ref(g), "refs/heads/main false false", "symbolic-ref -q HEAD"},
		{"clean", changes(), `"" <nil>`, "--no-optional-locks status --porcelain --untracked-files=normal"},
		{"one commit", count(first + ".." + second), "1 <nil>", "rev-list --count " + first + ".." + second},
		{"two commits", count("HEAD"), "2 <nil>", "rev-list --count HEAD"},
		{"no commit", count(second + "..HEAD"), "0 <nil>", ""},
		{"uncountable", count("nosuch"), " git rev-list --count nosuch: fatal: ", ""},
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
			noErr(t, tt.make(filepath.Join(dir, "git")))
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
		if _, got := Core(tc.name, Git{}, ""); got != tc.core {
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
		// branch: the writer's branch before Acquire: "", "base", "commit" past it, "held" by
		// another worktree, the "primary"'s, or "nobase", a first acquire from a base the
		// checkout cannot find; "leftover" is an acquire that a cut-off spawn never recorded, and
		// "leftover-commit" one that also holds a commit of the writer
		branch string
	}{
		{"git-worktree", false, ""},
		{"git-worktree", true, ""},
		{"git-worktree", false, "base"},
		{"git-worktree", false, "commit"},
		{"git-worktree", false, "held"},
		{"git-worktree", false, "primary"},
		{"clone", false, ""},
		{"clone", true, ""},
		{"clone", false, "nobase"},
		{"git-worktree", false, "leftover"},
		{"git-worktree", true, "leftover"},
		{"git-worktree", false, "leftover-commit"},
		{"clone", false, "leftover"},
		{"clone", true, "leftover"},
		{"clone", false, "leftover-commit"},
		{"clone", false, "leftover-corrupt-gitdir"},
		{"clone", false, "leftover-corrupt-ref"},
		{"clone", false, "leftover-absent-branch"},
	} {
		prim, first, second := primary(t)
		dest := filepath.Join(tempDir(t), "tree")
		g, _ := hostGit(t)
		p, _ := Core(tc.provider, g, filepath.Dir(dest))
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
		spec := Spec{Primary: prim, Dest: dest, Branch: "munsu/fix-soldier-1", Base: second, Sha: first, Reader: tc.reader}
		if tc.branch == "nobase" {
			bad := spec
			bad.Base = strings.Repeat("0", 40)
			_, err := p.Acquire(ctx, bad)
			if _, serr := os.Stat(dest); err == nil || !os.IsNotExist(serr) {
				t.Errorf("%s failed checkout: err %v, dest left %v", tc.provider, err, serr)
			}
		}
		// A worktree of the primary that is registered and gone is not the retry's to drop.
		bystander := filepath.Join(tempDir(t), "bystander")
		if strings.HasPrefix(tc.branch, "leftover") {
			if _, err := p.Acquire(ctx, spec); err != nil {
				t.Fatalf("%s first acquire: %v", tc.provider, err)
			}
			if tc.provider == "git-worktree" {
				git(t, prim, "worktree", "add", "-q", "--detach", bystander, second)
				os.RemoveAll(bystander)
			}
			switch tc.branch {
			case "leftover-commit":
				git(t, dest, "commit", "--allow-empty", "-q", "-m", "work")
				tip = git(t, dest, "rev-parse", "HEAD")
			case "leftover-corrupt-gitdir":
				noErr(t, os.Remove(filepath.Join(dest, ".git", "HEAD")))
			case "leftover-corrupt-ref":
				noErr(t, os.WriteFile(filepath.Join(dest, ".git", "refs", "heads", spec.Branch), []byte("not-a-sha\n"), 0o644))
			case "leftover-absent-branch":
				git(t, dest, "checkout", "-q", "--detach", second)
				git(t, dest, "branch", "-q", "-D", spec.Branch)
			}
		}
		tree, err := p.Acquire(ctx, spec)
		if tc.branch == "leftover-commit" && tc.provider == "clone" {
			if err == nil || !strings.Contains(err.Error(), "holds commits") || git(t, dest, "rev-parse", "HEAD") != tip {
				t.Errorf("clone with a commit only in it: err %v, want a refusal that leaves the commit %s", err, tip)
			}
			continue
		}
		if (tc.branch == "leftover-corrupt-gitdir" || tc.branch == "leftover-corrupt-ref") && tc.provider == "clone" {
			if err == nil || !strings.Contains(err.Error(), "nothing removed") {
				t.Errorf("%s: err %v, want fail-closed refusal", tc.branch, err)
			}
			if _, serr := os.Stat(dest); serr != nil {
				t.Errorf("%s: dest removed on refusal: %v", tc.branch, serr)
			}
			continue
		}
		if step := map[string]string{"held": "; switch that worktree to another branch, or remove it", "primary": "; switch it to another branch"}[tc.branch]; step != "" {
			if err == nil || !strings.HasSuffix(err.Error(), "branch munsu/fix-soldier-1 is checked out in the worktree "+held+step) {
				t.Errorf("%s branch: err %v, want it named with %s and %q", tc.branch, err, held, step)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s reader=%v branch=%q: %v", tc.provider, tc.reader, tc.branch, err)
		}

		if list := git(t, prim, "worktree", "list", "--porcelain"); strings.HasPrefix(tc.branch, "leftover") && tc.provider == "git-worktree" && !strings.Contains(list, "bystander") {
			t.Errorf("the retry dropped another worktree's registration:\n%s", list)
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

// TestGitWorktreeConcurrent: tasks that acquire and release git-worktree trees of one repo at once
// all succeed and leave no registration behind. Without LockRepo about half the runs of this test
// fail: one git worktree add reads another's half-made .git/worktrees entry ("failed to read
// .git/worktrees/<name>/commondir").
// TestLocal: a named file reaches a new tree as a private copy only while it is one that git ignores
// and no link leads to, and Place replaces nothing the tree has.
func TestLocal(t *testing.T) {
	for _, tc := range []struct {
		name, file string
		set        func(t *testing.T, dir string)
		want       string
	}{
		{"an ignored file", ".env", nil, ""},
		{"an ignored file in a dir the tree lacks", "conf/l.env", nil, ""},
		{"a missing file", "gone.env", nil, "gone.env: "},
		{"a dir", "conf", nil, "conf: "},
		{"a tracked file", "a.txt", nil, "a.txt: git tracks it"},
		{"an untracked file git does not ignore", "new.txt", nil, "new.txt: git does not ignore it"},
		{"a file the base alone tracks", ".env", func(t *testing.T, dir string) {
			git(t, dir, "add", "-f", ".env")
			git(t, dir, "commit", "-qm", "env")
			git(t, dir, "rm", "-q", "--cached", ".env")
		}, ".env: git tracks it"},
		{"a link", "link.env", nil, "link.env is a link"},
		{"a file in a linked dir", "to/l.env", nil, "to is a link"},
		{"a file at the size bound", ".env", func(t *testing.T, dir string) { noErr(t, os.Truncate(filepath.Join(dir, ".env"), LocalMax)) }, ""},
		{"a file over the size bound", ".env", func(t *testing.T, dir string) { noErr(t, os.Truncate(filepath.Join(dir, ".env"), LocalMax+1)) }, ".env: it is over"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _, _ := primary(t)
			put := func(name, text string, mode fs.FileMode) {
				noErr(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755))
				noErr(t, os.WriteFile(filepath.Join(dir, name), []byte(text), mode))
			}
			put(".gitignore", "*.env\nto\n", 0o644)
			git(t, dir, "add", ".")
			git(t, dir, "commit", "-qm", "a")
			put(".env", "TOKEN=sesame", 0o644)
			put("conf/l.env", "TOKEN=sesame", 0o750)
			put("new.txt", "x", 0o644)
			noErr(t, os.Symlink(".env", filepath.Join(dir, "link.env")))
			noErr(t, os.Symlink("conf", filepath.Join(dir, "to")))
			if tc.set != nil {
				tc.set(t, dir)
			}
			ls, err := ReadLocal(context.Background(), Git{Dir: dir, Env: os.Environ()}, "HEAD", []string{tc.file})
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "sesame") {
					t.Fatalf("err %v, want %q", err, tc.want)
				}
				return
			}
			noErr(t, err)
			tree, out := t.TempDir(), t.TempDir()
			noErr(t, Place(tree, ls))
			src, _ := os.ReadFile(filepath.Join(dir, tc.file))
			got, err := os.ReadFile(filepath.Join(tree, tc.file))
			sf, _ := os.Stat(filepath.Join(dir, tc.file))
			fi, serr := os.Lstat(filepath.Join(tree, tc.file))
			if err != nil || serr != nil || !bytes.Equal(got, src) || fi.Mode() != sf.Mode()&^0o077 || os.SameFile(fi, sf) {
				t.Fatalf("the copy: %v %v %v", fi, err, serr)
			}
			if err := Place(tree, ls); !errors.Is(err, fs.ErrExist) {
				t.Errorf("a second copy over the first: %v, want ErrExist", err)
			}
			first, _, _ := strings.Cut(tc.file, "/")
			linked := t.TempDir()
			noErr(t, os.Symlink(out, filepath.Join(linked, first)))
			if err := Place(linked, ls); err == nil || !strings.Contains(err.Error(), "is a link") {
				t.Errorf("a copy through a link in the tree: %v", err)
			}
			if ents, _ := os.ReadDir(out); len(ents) != 0 {
				t.Errorf("a copy left the tree: %v", ents)
			}
		})
	}
}

func TestGitWorktreeConcurrent(t *testing.T) {
	ctx := context.Background()
	prim, _, second := primary(t)
	g, _ := hostGit(t)
	trees := filepath.Join(tempDir(t), "trees")
	var wg sync.WaitGroup
	errs := make([]error, 16)
	for i := range errs {
		wg.Go(func() {
			root := filepath.Join(trees, fmt.Sprintf("t%d", i))
			if errs[i] = os.MkdirAll(root, 0o700); errs[i] != nil {
				return
			}
			p, _ := Core(GitWorktree, g, root)
			for j := range 3 {
				s := Spec{Primary: prim, Dest: filepath.Join(root, "soldier-1"), Branch: fmt.Sprintf("munsu/t%d-%d", i, j), Base: second, Sha: second, Reader: (i+j)%2 == 0, Fresh: true}
				tree, err := p.Acquire(ctx, s)
				if err == nil {
					err = p.Release(ctx, tree)
				}
				if err != nil {
					errs[i] = fmt.Errorf("tree %d/%d: %w", i, j, err)
					return
				}
			}
		})
	}
	wg.Wait()
	noErr(t, errors.Join(errs...))
	if ents, err := os.ReadDir(filepath.Join(prim, ".git", "worktrees")); len(ents) != 0 || err != nil && !os.IsNotExist(err) {
		t.Fatalf("left %d registrations (%v):\n%s", len(ents), err, git(t, prim, "worktree", "list"))
	}
	if locks, _ := filepath.Glob(filepath.Join(trees, ".wt-*.lock")); len(locks) != 1 {
		t.Fatalf("lock files %v, want one beside the task roots", locks)
	}
	// checkDest refuses a leaf symlink outside root rather than reporting it as inside.
	outside := tempDir(t)
	outLink := filepath.Join(outside, "escape-link")
	noErr(t, os.Symlink(outside, outLink))
	if _, _, err := checkDest(trees, outLink); err == nil {
		t.Fatal("checkDest accepted a leaf symlink outside root")
	}
}

func TestDirect(t *testing.T) {
	ctx := context.Background()
	prim, _, second := primary(t)
	g, _ := hostGit(t)
	p, _ := Core("direct", g, "")
	tree, err := p.Acquire(ctx, Spec{Primary: prim, Dest: filepath.Join(tempDir(t), "tree"), Branch: "munsu/fix-soldier-1", Base: second})
	if want := (Tree{Path: prim, GitDir: filepath.Join(prim, ".git"), CommonDir: filepath.Join(prim, ".git")}); err != nil || tree != want {
		t.Fatalf("Acquire = %+v, %v; want %+v", tree, err, want)
	}
	noErr(t, p.Release(ctx, tree))
	if b := git(t, prim, "branch", "--format=%(refname:short)"); b != "main" || git(t, prim, "status", "--porcelain") != "" {
		t.Errorf("primary changed: branches %q", b)
	}
}

// TestCloneOwnsObjects: a reader's clone at a sha only a branch holds adds no ref and writes nothing
// in the primary's .git, and still reads that commit once the branch is deleted and the primary
// prunes with gc --prune=now.
func TestCloneOwnsObjects(t *testing.T) {
	prim, _, _ := primary(t)
	git(t, prim, "switch", "-q", "-c", "gone")
	noErr(t, os.WriteFile(filepath.Join(prim, "b.txt"), []byte("kept\n"), 0o644))
	git(t, prim, "add", "b.txt")
	git(t, prim, "commit", "-q", "-m", "gone")
	sha := git(t, prim, "rev-parse", "HEAD")
	git(t, prim, "switch", "-q", "main")
	gitdir := func() string {
		var b strings.Builder
		filepath.WalkDir(filepath.Join(prim, ".git"), func(path string, d os.DirEntry, err error) error {
			if fi, ierr := d.Info(); err == nil && ierr == nil && path != filepath.Join(prim, ".git", "index") {
				fmt.Fprintln(&b, path, fi.Size(), fi.ModTime().UnixNano())
			}
			return nil
		})
		return git(t, prim, "for-each-ref") + "\n" + b.String()
	}
	before := gitdir()
	dest := filepath.Join(tempDir(t), "reader")
	g, _ := hostGit(t)
	p, _ := Core("clone", g, filepath.Dir(dest))
	if _, err := p.Acquire(context.Background(), Spec{Primary: prim, Dest: dest, Sha: sha, Reader: true}); err != nil {
		t.Fatal(err)
	}
	if after := gitdir(); after != before {
		t.Fatalf("the clone changed the primary's .git:\n%s\nwant\n%s", after, before)
	}
	git(t, prim, "branch", "-q", "-D", "gone")
	git(t, prim, "reflog", "expire", "--all", "--expire=now", "--expire-unreachable=now")
	git(t, prim, "gc", "-q", "--prune=now")
	if _, err := exec.Command("git", "-C", prim, "cat-file", "-e", sha).CombinedOutput(); err == nil {
		t.Fatalf("the primary's gc kept %s; the row proves nothing", sha)
	}
	git(t, dest, "cat-file", "-e", sha)
	if head := git(t, dest, "log", "-1", "--format=%H"); head != sha {
		t.Fatalf("log -1 = %s, want %s", head, sha)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "b.txt")); err != nil || string(b) != "kept\n" {
		t.Fatalf("b.txt = %q, %v", b, err)
	}
}

// TestCloneRepack: a repack of the primary while git clones it, which fails the clone or leaves it
// short of objects with exit 0, costs one more clone; the same failure over a primary nothing
// changed is final, with git's error, at the first. The wanted commit is on no ref.
func TestCloneRepack(t *testing.T) {
	const repack, short, fail = "\"$real\" -C \"$src\" repack -adkq\n", "\"$real\" \"$@\" || exit\nrm -rf \"$dest\"/.git/objects/??\n", "mkdir -p \"$dest/.git\"; echo 'fatal: nonsense-token' >&2; exit 128\n"
	for _, tc := range []struct {
		name, first string
		clones      int
		err         string
	}{
		{"the clone fails", repack + fail, 2, ""},
		{"the clone lacks objects", short + repack + "exit 0\n", 2, ""},
		{"the clone fails over an unchanged primary", fail, 1, "nonsense-token"},
	} {
		prim, _, second := primary(t)
		sha := git(t, prim, "commit-tree", "-p", second, "-m", "loose", second+"^{tree}")
		dest := filepath.Join(tempDir(t), "tree")
		real, err := exec.LookPath("git")
		noErr(t, err)
		bin := tempDir(t)
		script := "#!/bin/sh\nreal='" + real + "'\nfor a; do src=$dest dest=$a; done\ncase \" $* \" in *' clone '*)\necho >> '" + bin + "/clones'\nif mkdir '" + bin + "/first' 2>/dev/null; then\n" + tc.first + "fi;; esac\nexec \"$real\" \"$@\"\n"
		noErr(t, os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755))
		p, _ := Core(Clone, Git{Env: append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))}, filepath.Dir(dest))
		_, err = p.Acquire(context.Background(), Spec{Primary: prim, Dest: dest, Sha: sha, Reader: true})
		if n, _ := os.ReadFile(filepath.Join(bin, "clones")); len(n) != tc.clones {
			t.Errorf("%s: %d clones, want %d", tc.name, len(n), tc.clones)
		}
		if tc.err != "" {
			if _, serr := os.Lstat(dest); err == nil || !strings.Contains(err.Error(), tc.err) || !errors.Is(serr, fs.ErrNotExist) {
				t.Errorf("%s: err %v, dest %v; want %q and no dest", tc.name, err, serr, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		git(t, dest, "rev-list", "--objects", sha)
		if b, err := os.ReadFile(filepath.Join(dest, "a.txt")); err != nil || string(b) != "two\n" {
			t.Errorf("%s: a.txt = %q, %v", tc.name, b, err)
		}
	}
}

func TestAdopt(t *testing.T) {
	ctx := context.Background()
	head := func(ref string) func(*testing.T, string, string) {
		return func(t *testing.T, prim, _ string) {
			noErr(t, os.WriteFile(filepath.Join(prim, ".git", "worktrees", "tree", "HEAD"), []byte("ref: "+ref+"\n"), 0o644))
		}
	}
	for _, tc := range []struct {
		name string
		edit func(t *testing.T, prim, first string)
		err  string
	}{
		{"corrupted object store", func(t *testing.T, prim, first string) {
			blob := git(t, prim, "rev-parse", first+":a.txt")
			noErr(t, os.Remove(filepath.Join(prim, ".git", "objects", blob[:2], blob[2:])))
		}, "git fsck --connectivity-only"},
		{"clean object store", func(*testing.T, string, string) {}, ""},
		{"HEAD names a missing branch", head("refs/heads/missing"), "git rev-parse --verify HEAD"},
		{"HEAD names an existing branch", head("refs/heads/main"), ""},
	} {
		prim, first, _ := primary(t)
		g, log := hostGit(t)
		dest := filepath.Join(tempDir(t), "tree")
		p, _ := Core("git-worktree", g, filepath.Dir(dest))
		if _, err := p.Acquire(ctx, Spec{Primary: prim, Dest: dest, Branch: "munsu/fix-soldier-1", Base: first}); err != nil {
			t.Fatal(err)
		}
		tc.edit(t, prim, first)
		// VerifyFast checks worktree registration and HEAD without running fsck.
		noErr(t, os.Truncate(log, 0))
		_, ferr := VerifyFast(ctx, g, p, dest)
		calls, _ := os.ReadFile(log)
		if strings.Contains(string(calls), "fsck") {
			t.Errorf("%s: VerifyFast ran fsck: %s", tc.name, calls)
		}
		if tc.err == "git rev-parse --verify HEAD" {
			if ferr == nil || !strings.Contains(ferr.Error(), tc.err) {
				t.Errorf("%s: VerifyFast err %v, want %q", tc.name, ferr, tc.err)
			}
		} else if ferr != nil {
			t.Errorf("%s: VerifyFast err %v, want nil", tc.name, ferr)
		}
		_, err := Adopt(ctx, g, p, dest)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: err %v, want %q", tc.name, err, tc.err)
		}
	}
}

func TestContainmentRoot(t *testing.T) {
	ctx := context.Background()
	prim, _, second := primary(t)
	root, outside := tempDir(t), filepath.Join(tempDir(t), "escape")
	noErr(t, os.MkdirAll(outside, 0o700))
	keep := filepath.Join(outside, "keep")
	noErr(t, os.WriteFile(keep, []byte("ok"), 0o600))
	missingParent := filepath.Join(tempDir(t), "no-such-parent", "escape")
	outsideLink := filepath.Join(tempDir(t), "escape-link")
	noErr(t, os.Symlink(outside, outsideLink))
	g, _ := hostGit(t)
	for _, name := range []string{GitWorktree, Clone} {
		p, _ := Core(name, g, root)
		for _, dest := range []string{outside, missingParent, outsideLink} {
			if _, err := p.Acquire(ctx, Spec{Primary: prim, Dest: dest, Branch: "munsu/fix-soldier-1", Base: second}); err == nil || !strings.Contains(err.Error(), "not inside") {
				t.Errorf("%s Acquire(%s) outside root: err %v, want containment refusal", name, dest, err)
			}
		}
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("%s Acquire damaged outside dir: %v", name, err)
		}
		if _, err := os.Lstat(outsideLink); err != nil {
			t.Fatalf("%s Acquire removed outside symlink: %v", name, err)
		}
		if _, err := os.Stat(missingParent); !os.IsNotExist(err) {
			t.Fatalf("%s Acquire created dir outside root: %v", name, err)
		}
		// A leftover leaf symlink inside root is unlinked without following it to outside.
		insideLink := filepath.Join(root, "seat-"+name)
		noErr(t, os.Symlink(outside, insideLink))
		tree, err := p.Acquire(ctx, Spec{Primary: prim, Dest: insideLink, Sha: second, Reader: true})
		if err != nil {
			t.Fatalf("%s Acquire over inside symlink: %v", name, err)
		}
		if err := p.Release(ctx, tree); err != nil {
			t.Fatalf("%s Release: %v", name, err)
		}
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("%s Acquire followed inside symlink and damaged outside dir: %v", name, err)
		}
	}
	// A worktree git has registered outside root, which git itself would remove.
	registered := filepath.Join(tempDir(t), "registered")
	git(t, prim, "worktree", "add", "-q", "--detach", registered, second)
	for _, name := range []string{GitWorktree, Clone} {
		p, _ := Core(name, g, root)
		if err := p.Release(ctx, Tree{Path: registered, CommonDir: filepath.Join(prim, ".git")}); err == nil || !strings.Contains(err.Error(), "not inside") {
			t.Errorf("%s Release outside root: err %v, want containment refusal", name, err)
		}
		if _, err := os.Stat(registered); err != nil {
			t.Fatalf("%s Release removed outside dir: %v", name, err)
		}
	}
}

// TestFreshAndVerify: a fresh Acquire runs no for-each-ref, only the lock's lookup before its add, and VerifyFast passes a HEAD git
// resolves, loose or packed, and refuses one it does not.
func TestFreshAndVerify(t *testing.T) {
	ctx := context.Background()

	t.Run("Acquire Fresh skips for-each-ref", func(t *testing.T) {
		prim, _, second := primary(t)
		dest := filepath.Join(tempDir(t), "tree")
		g, log := hostGit(t)
		p, _ := Core(GitWorktree, g, filepath.Dir(dest))

		tree, err := p.Acquire(ctx, Spec{
			Primary: prim,
			Dest:    dest,
			Branch:  "munsu/fresh-soldier-1",
			Base:    second,
			Fresh:   true,
		})
		if err != nil {
			t.Fatalf("Acquire(Fresh=true): %v", err)
		}
		want := Tree{
			Path:      dest,
			GitDir:    filepath.Join(prim, ".git", "worktrees", "tree"),
			CommonDir: filepath.Join(prim, ".git"),
		}
		if tree != want {
			t.Fatalf("Acquire(Fresh=true) = %+v, want %+v", tree, want)
		}
		calls, _ := os.ReadFile(log)
		lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
		if len(lines) < 2 || !strings.HasSuffix(lines[0], "rev-parse --path-format=absolute --git-common-dir") || !strings.Contains(lines[1], "worktree add -b munsu/fresh-soldier-1") || strings.Contains(string(calls), "credential.helper= for-each-ref") {
			t.Fatalf("Acquire(Fresh=true) ran, want the lock's common dir, then worktree add, and no for-each-ref:\n%s", calls)
		}
		if head := git(t, dest, "rev-parse", "HEAD"); head != second {
			t.Fatalf("HEAD = %s, want %s", head, second)
		}
		if br := git(t, dest, "branch", "--show-current"); br != "munsu/fresh-soldier-1" {
			t.Fatalf("branch = %q, want munsu/fresh-soldier-1", br)
		}
	})

	t.Run("VerifyFast loose packed and corrupt HEAD", func(t *testing.T) {
		prim, first, _ := primary(t)
		dest := filepath.Join(tempDir(t), "tree")
		g, _ := hostGit(t)
		p, _ := Core(GitWorktree, g, filepath.Dir(dest))
		if _, err := p.Acquire(ctx, Spec{Primary: prim, Dest: dest, Branch: "munsu/vf-soldier-1", Base: first, Fresh: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyFast(ctx, g, p, dest); err != nil {
			t.Fatalf("VerifyFast loose: %v", err)
		}
		git(t, dest, "checkout", "-q", "--detach", first)
		if _, err := VerifyFast(ctx, g, p, dest); err != nil {
			t.Fatalf("VerifyFast detached loose: %v", err)
		}
		git(t, dest, "checkout", "-q", "munsu/vf-soldier-1")
		git(t, prim, "gc", "-q", "--prune=now")
		if _, err := VerifyFast(ctx, g, p, dest); err != nil {
			t.Fatalf("VerifyFast packed: %v", err)
		}
		noErr(t, os.WriteFile(filepath.Join(prim, ".git", "worktrees", "tree", "HEAD"), []byte("not-a-sha\n"), 0o644))
		if _, err := VerifyFast(ctx, g, p, dest); err == nil || !strings.Contains(err.Error(), "git rev-parse") {
			t.Fatalf("VerifyFast corrupt HEAD = %v, want a git rev-parse error", err)
		}
	})
	// Inspect reads each tree as git does, checked against git's own answer, and refuses any
	// other layout; VerifyFast refuses a tree git reads otherwise.
	t.Run("Inspect parity and refusals", func(t *testing.T) {
		prim, first, _ := primary(t)
		dir := tempDir(t)
		at := func(name string) string { return filepath.Join(dir, name) }
		write := func(path, body string) { noErr(t, os.WriteFile(path, []byte(body), 0o644)) }
		linked := func(name string) string {
			git(t, prim, "worktree", "add", "-q", "--detach", at(name), first)
			return at(name)
		}
		// relative rewrites p's gitdir file and its git dir's commondir as relative names, as git
		// 2.48+ writes them with worktree.useRelativePaths.
		relative := func(p string) string {
			real, err := filepath.EvalSymlinks(p)
			noErr(t, err)
			gd := filepath.Join(prim, ".git", "worktrees", filepath.Base(p))
			rel, err := filepath.Rel(real, gd)
			noErr(t, err)
			write(filepath.Join(p, ".git"), "gitdir: "+rel+"\n")
			write(filepath.Join(gd, "commondir"), "../..\n")
			return p
		}
		for _, tc := range []struct {
			name      string
			make      func() string
			env       string
			err, verr string
		}{
			{"primary", func() string { return prim }, "", "", ""},
			{"linked worktree", func() string { return linked("linked") }, "", "", ""},
			{"clone", func() string { git(t, dir, "clone", "-q", prim, at("clone")); return at("clone") }, "", "", ""},
			{"relative gitdir", func() string { return relative(linked("rel")) }, "", "", ""},
			{"relative gitdir through a symlink a level up", func() string {
				noErr(t, os.MkdirAll(at("deep/er"), 0o755))
				noErr(t, os.Symlink(at("deep/er"), at("short")))
				git(t, prim, "worktree", "add", "-q", "--detach", at("deep/er/tree"), first)
				relative(at("deep/er/tree"))
				return at("short/tree")
			}, "", "", ""},
			{"CRLF gitdir and commondir", func() string {
				p := linked("crlf")
				write(filepath.Join(p, ".git"), "gitdir: "+filepath.Join(prim, ".git", "worktrees", "crlf")+"\r\n")
				write(filepath.Join(prim, ".git", "worktrees", "crlf", "commondir"), "../..\r\n")
				return p
			}, "", "", ""},
			{"symlinked path", func() string { noErr(t, os.Symlink(linked("target"), at("link"))); return at("link") }, "", "", ""},
			{"submodule .git file", func() string {
				git(t, prim, "-c", "protocol.file.allow=always", "submodule", "add", "-q", prim, "sub")
				return filepath.Join(prim, "sub")
			}, "", "", ""},
			{"garbage .git file", func() string { p := linked("garbage"); write(filepath.Join(p, ".git"), "nonsense-token\n"); return p }, "", "is not a gitdir file", ""},
			{"empty gitdir", func() string { p := linked("empty"); write(filepath.Join(p, ".git"), "gitdir: \n"); return p }, "", "is not a gitdir file", ""},
			{"two-line gitdir", func() string {
				p := linked("twoline")
				write(filepath.Join(p, ".git"), "gitdir: "+filepath.Join(prim, ".git", "worktrees", "twoline")+"\nnonsense-token\n")
				return p
			}, "", "is not a gitdir file", ""},
			{"gitdir naming a dir with no HEAD", func() string {
				p := linked("nohead")
				noErr(t, os.Mkdir(at("nohead.git"), 0o755))
				write(filepath.Join(p, ".git"), "gitdir: "+at("nohead.git")+"\n")
				return p
			}, "", "has no HEAD", ""},
			{"garbage commondir", func() string {
				p := linked("badcommon")
				write(filepath.Join(prim, ".git", "worktrees", "badcommon", "commondir"), "nonsense-token\nmore\n")
				return p
			}, "", "is not a commondir file", ""},
			{"a primary with no objects", func() string {
				c := at("noobj")
				git(t, dir, "clone", "-q", prim, c)
				noErr(t, os.RemoveAll(filepath.Join(c, ".git", "objects")))
				return c
			}, "", "has no objects dir", ""},
			{"gitdir naming nothing", func() string {
				p := linked("gone")
				write(filepath.Join(p, ".git"), "gitdir: "+at("nowhere")+"\n")
				return p
			}, "", "names no git dir", ""},
			{"missing commondir", func() string {
				p := linked("nocommon")
				write(filepath.Join(prim, ".git", "worktrees", "nocommon", "commondir"), "../../nowhere\n")
				return p
			}, "", "names no common dir", ""},
			{"bare", func() string { git(t, dir, "clone", "-q", "--bare", prim, at("bare.git")); return at("bare.git") }, "", "is a bare repository", ""},
			{"no .git", func() string { noErr(t, os.Mkdir(at("plain"), 0o755)); return at("plain") }, "", "has no .git", ""},
			{"GIT_DIR set", func() string { return prim }, "GIT_DIR=" + filepath.Join(prim, ".git"), "GIT_DIR is set", ""},
			{"GIT_DIR empty", func() string { return prim }, "GIT_DIR=", "GIT_DIR is set", ""},
			{"GIT_COMMON_DIR set", func() string { return prim }, "GIT_COMMON_DIR=" + filepath.Join(prim, ".git"), "GIT_COMMON_DIR is set", ""},
			{"GIT_WORK_TREE set", func() string { return prim }, "GIT_WORK_TREE=" + prim, "GIT_WORK_TREE is set", ""},
			{"another GIT_ variable", func() string { return prim }, "GIT_TERMINAL_PROMPT=0", "", ""},
			{"core.worktree", func() string {
				c := at("cw")
				git(t, dir, "clone", "-q", prim, c)
				git(t, c, "config", "core.worktree", linked("elsewhere"))
				return c
			}, "", "", "otherwise than munsu"},
		} {
			path := tc.make()
			g, log := hostGit(t)
			g.Env = append(g.Env, tc.env)
			p, _ := Core(GitWorktree, g, dir)
			noErr(t, os.WriteFile(log, nil, 0o644))
			got, err := p.Inspect(ctx, path)
			if calls, _ := os.ReadFile(log); len(calls) > 0 {
				t.Errorf("%s: Inspect ran git: %s", tc.name, calls)
			}
			if tc.env != "" {
				// An acquire refuses the environment before git changes the primary.
				for _, name := range []string{GitWorktree, Clone} {
					ap, _ := Core(name, g, dir)
					dest, branch := at("acq-"+name), "munsu/env-soldier-1"
					list := git(t, prim, "worktree", "list", "--porcelain")
					tree, err := ap.Acquire(ctx, Spec{Primary: prim, Dest: dest, Branch: branch, Base: first, Fresh: true})
					if tc.err == "" {
						if err != nil {
							t.Errorf("%s: %s Acquire: %v", tc.name, name, err)
						}
						noErr(t, ap.Release(ctx, tree))
						exec.Command("git", "-C", prim, "branch", "-D", branch).Run()
						continue
					}
					_, statErr := os.Lstat(dest)
					if err == nil || !strings.Contains(err.Error(), tc.err) || !errors.Is(statErr, fs.ErrNotExist) ||
						exec.Command("git", "-C", prim, "rev-parse", "--verify", "-q", "refs/heads/"+branch).Run() == nil ||
						git(t, prim, "worktree", "list", "--porcelain") != list || git(t, prim, "branch", "--show-current") != "main" {
						t.Errorf("%s: %s Acquire = %v, dest %v; want %q and the primary untouched", tc.name, name, err, statErr, tc.err)
					}
				}
				noErr(t, os.WriteFile(log, nil, 0o644))
			}
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) || strings.Contains(err.Error(), "nonsense-token") {
					t.Errorf("%s: Inspect = %+v, %v; want %q, and no file body", tc.name, got, err, tc.err)
				}
				continue
			}
			want := strings.Split(git(t, path, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir"), "\n")
			if err != nil || got != (Tree{Path: path, GitDir: want[0], CommonDir: want[1]}) {
				t.Errorf("%s: Inspect = %+v, %v; want git's %q", tc.name, got, err, want)
			}
			_, verr := VerifyFast(ctx, g, p, path)
			if calls, _ := os.ReadFile(log); strings.Count(string(calls), "\n") != 1 {
				t.Errorf("%s: VerifyFast ran git %d times, want once: %s", tc.name, strings.Count(string(calls), "\n"), calls)
			}
			if tc.verr == "" && verr != nil || tc.verr != "" && (verr == nil || !strings.Contains(verr.Error(), tc.verr)) {
				t.Errorf("%s: VerifyFast err %v, want %q", tc.name, verr, tc.verr)
			}
		}
		if _, err := (core{root: dir}).Inspect(ctx, at("missing")); !errors.Is(err, ErrNoDir) {
			t.Errorf("missing path: %v, want ErrNoDir", err)
		}
		for _, p := range []string{at("plain"), at("noobj")} {
			if _, err := (core{root: dir}).Inspect(ctx, p); !errors.Is(err, ErrNotRepo) {
				t.Errorf("%s: %v, want ErrNotRepo", p, err)
			}
		}
	})
}

func noErr(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
