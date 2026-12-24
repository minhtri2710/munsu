package task

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
)

const (
	// changeListCap bounds each git listing of the changed files, and changeFiles the files
	// Changes returns.
	changeListCap = 2 << 20
	changeFiles   = 2000
	// fileDiffLines and fileDiffLine bound the lines of one file's diff and each line's bytes.
	fileDiffLines = 5000
	fileDiffLine  = 2000
)

// ChangedFile is one file of a hand-in: Old is its path at the base when renamed. Add and Del
// are -1 when git's listing was cut before it counted the file.
type ChangedFile struct {
	Path     string `json:"path"`
	Old      string `json:"old,omitempty"`
	Status   string `json:"status"`
	Add      int    `json:"add"`
	Del      int    `json:"del"`
	Binary   bool   `json:"binary"`
	Unopened string `json:"unopened,omitempty"`
}

// HandInSha is one sha a task's hand-ins can be read at, with the latest round on it.
type HandInSha struct {
	Sha     string          `json:"sha"`
	Round   int             `json:"round,omitempty"`
	Outcome taskdir.Outcome `json:"outcome,omitempty"`
}

// Uncommitted is how many files of a writer's tree no commit holds; they are no part of a
// hand-in.
type Uncommitted struct {
	Seat  string `json:"seat"`
	Count int    `json:"count"`
	Error string `json:"error,omitempty"`
}

// ChangeSet is one hand-in of a run of a task, every part read for the same Sha. Sha is "" when
// the run has no hand-in. Latest is the hand-in the watcher took last.
type ChangeSet struct {
	ID, UUID, Base, Sha, Latest string
	Live                        bool
	Shas                        []HandInSha
	Files                       []ChangedFile
	// FilesCut says the list is not the whole change.
	FilesCut string
	// HandIn is the records of Sha, nil with no hand-in. Its diff is not read.
	HandIn      *HandInView
	Uncommitted []Uncommitted
}

// Changes is the files and records of hand-in sha of task id, of run uuid when set, as HandIn
// finds them; with no sha, of the latest hand-in, else of the latest round's sha.
func Changes(ctx context.Context, e Env, id, uuid, sha string) (ChangeSet, error) {
	t, err := changesTask(e, id, uuid)
	if err != nil {
		return ChangeSet{}, err
	}
	rs, err := t.dir.Rounds()
	if err != nil {
		return ChangeSet{}, err
	}
	latest, err := t.HandedIn()
	if err != nil {
		return ChangeSet{}, err
	}
	c := ChangeSet{ID: t.ID, UUID: t.UUID, Base: t.BaseSha, Latest: latest, Live: t.dir == placeOf(e.Home, id).dir, Shas: []HandInSha{}, Files: []ChangedFile{}}
	add := func(s HandInSha) {
		if !slices.ContainsFunc(c.Shas, func(have HandInSha) bool { return have.Sha == s.Sha }) {
			c.Shas = append(c.Shas, s)
		}
	}
	if latest != "" {
		s := HandInSha{Sha: latest}
		for _, r := range rs {
			if r.Sha == latest {
				s.Round, s.Outcome = r.N, r.Outcome
			}
		}
		add(s)
	}
	for _, r := range slices.Backward(rs) {
		add(HandInSha{Sha: r.Sha, Round: r.N, Outcome: r.Outcome})
	}
	if c.Live && e.Config != nil {
		c.Uncommitted = t.uncommitted(ctx, e)
	}
	if sha == "" {
		if len(c.Shas) == 0 {
			return c, nil
		}
		sha = c.Shas[0].Sha
	}
	_, v, err := handInRecords(e, id, t.UUID, sha)
	if err != nil {
		return ChangeSet{}, err
	}
	c.Sha, c.HandIn = sha, &v
	g, err := t.changeGit(ctx, e, sha)
	if err != nil {
		return ChangeSet{}, err
	}
	c.Files, c.FilesCut, err = changedFiles(ctx, g, t.BaseSha, sha)
	return c, err
}

// changesTask is the run uuid of task id, or with no uuid the live task, else its latest
// stopped record.
func changesTask(e Env, id, uuid string) (*Task, error) {
	if uuid != "" {
		return LoadAs(e, id, uuid)
	}
	t, err := Load(e, id)
	if errors.As(err, new(*store.NoTask)) {
		if r, _ := Stopped(e, id); r != nil {
			return r.Task, nil
		}
	}
	return t, err
}

// changeGit is git in t's project repo, which holds t's base and sha.
func (t *Task) changeGit(ctx context.Context, e Env, sha string) (worktree.Git, error) {
	if !taskdir.ValidSHA(t.BaseSha) {
		return worktree.Git{}, &refusal.Refusal{Why: fmt.Sprintf("task %s records no base sha, so its change has nothing to diff from", t.ID), Step: "munsu doctor names the step"}
	}
	if e.Config == nil || e.Config.Projects[t.Project].Path == "" {
		return worktree.Git{}, &refusal.Refusal{Why: fmt.Sprintf("project %s has no path in config.yaml, so munsu cannot read the diff of %s", t.Project, sha), Step: "set the project path with " + EditConfig}
	}
	// A seat that works in the primary can rewrite its .git, so git reads it only once proven.
	primary, _, err := t.provenPrimary(ctx, e)
	if err != nil {
		if !errors.As(err, new(*refusal.Refusal)) {
			err = refusal.Lead("project "+t.Project+": ", err, "nothing read; restore the .git of "+e.Config.Projects[t.Project].Path)
		}
		return worktree.Git{}, err
	}
	g := e.Git(primary, e.Config.Projects[t.Project].CacheEnv)
	for _, c := range []string{t.BaseSha, sha} {
		if _, err := g.Run(ctx, "cat-file", "-e", c+"^{commit}"); err != nil {
			return worktree.Git{}, &refusal.Refusal{Why: fmt.Sprintf("commit %s is not in project %s's repository (%s)", c, t.Project, primary), Step: "fetch it into the primary repository, then open the hand-in again", Cause: err}
		}
	}
	return g, nil
}

// diffArgs are git diff's fixed options: no user's diff driver, filter or color runs.
func diffArgs(more ...string) []string {
	return append([]string{"--literal-pathspecs", "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--find-renames", "--submodule=short"}, more...)
}

// nulFields is the whole NUL-ended fields of s.
func nulFields(s string) []string {
	f := strings.Split(s, "\x00")
	return f[:len(f)-1]
}

var changeStatus = map[byte]string{'A': "added", 'M': "modified", 'D': "deleted", 'R': "renamed", 'C': "copied", 'T': "type changed"}

// changedFiles lists the files between base and sha, and says why when the list is not whole.
func changedFiles(ctx context.Context, g worktree.Git, base, sha string) ([]ChangedFile, string, error) {
	raw, rawCut, err := g.RunRaw(ctx, changeListCap, diffArgs("--raw", "-z", base, sha)...)
	if err != nil {
		return nil, "", err
	}
	num, _, err := g.RunRaw(ctx, changeListCap, diffArgs("--numstat", "-z", base, sha)...)
	if err != nil {
		return nil, "", err
	}
	type count struct {
		add, del int
		binary   bool
	}
	counts := map[string]count{}
	for f := nulFields(num); len(f) > 0; {
		p := strings.SplitN(f[0], "\t", 3)
		f = f[1:]
		if len(p) != 3 {
			return nil, "", fmt.Errorf("git diff --numstat printed %q", p)
		}
		path := p[2]
		if path == "" { // a rename: the old and new paths follow
			if len(f) < 2 {
				break
			}
			path, f = f[1], f[2:]
		}
		c := count{binary: p[0] == "-"}
		if !c.binary {
			c.add, _ = strconv.Atoi(p[0])
			c.del, _ = strconv.Atoi(p[1])
		}
		counts[path] = c
	}
	out := []ChangedFile{}
	total := 0
	for f := nulFields(raw); len(f) > 1; {
		head := strings.Fields(f[0])
		if len(head) != 5 || head[4] == "" {
			return nil, "", fmt.Errorf("git diff --raw printed %q", f[0])
		}
		st := head[4][0]
		cf := ChangedFile{Path: f[1], Status: changeStatus[st], Add: -1, Del: -1}
		f = f[2:]
		if st == 'R' || st == 'C' {
			if len(f) == 0 {
				break
			}
			cf.Old, cf.Path, f = cf.Path, f[0], f[1:]
		}
		if total++; total > changeFiles {
			continue
		}
		if c, ok := counts[cf.Path]; ok {
			cf.Add, cf.Del, cf.Binary = c.add, c.del, c.binary
		}
		// A page's JSON cannot carry such a name back.
		if !utf8.ValidString(cf.Path) || !utf8.ValidString(cf.Old) {
			cf.Unopened = "its name is not UTF-8, so its diff opens only in git"
		}
		out = append(out, cf)
	}
	switch {
	case rawCut:
		return out, fmt.Sprintf("the list is cut: git prints more than %d KiB of names; git diff --stat %s %s shows all of it", changeListCap>>10, base, sha), nil
	case total > changeFiles:
		return out, fmt.Sprintf("the first %d of %d files; git diff --stat %s %s shows all of them", changeFiles, total, base, sha), nil
	}
	return out, "", nil
}

func (t *Task) uncommitted(ctx context.Context, e Env) []Uncommitted {
	seats, err := t.seats()
	var out []Uncommitted
	if err != nil {
		out = append(out, Uncommitted{Error: err.Error()})
	}
	for _, name := range seats {
		_, r, err := t.role(name)
		if err != nil || r.Access != layout.AccessWrite {
			continue
		}
		s, err := t.seat(name)
		if errors.Is(err, fs.ErrNotExist) || err == nil && s.Tree.Path == "" {
			continue
		}
		u := Uncommitted{Seat: name}
		var tree string
		if err == nil {
			tree, err = t.provenTree(ctx, e, name, s)
		}
		if err == nil && tree == "" {
			continue
		}
		if err == nil {
			var files []string
			files, err = e.Git(tree, e.Config.Projects[t.Project].CacheEnv).Files(ctx, false)
			u.Count = len(files)
		}
		if err != nil {
			u.Error = err.Error()
		}
		if u.Count > 0 || u.Error != "" {
			out = append(out, u)
		}
	}
	return out
}

// DiffLine is one line of a file's diff: K is hunk, add, del, ctx or meta, O and N its line
// numbers at the base and at the hand-in, 0 where it has none.
type DiffLine struct {
	K string `json:"k"`
	O int    `json:"o,omitempty"`
	N int    `json:"n,omitempty"`
	T string `json:"t"`
}

// FileDiff is the diff of one file of a hand-in. Cut says what of it is left out.
type FileDiff struct {
	UUID  string      `json:"uuid"`
	Base  string      `json:"base"`
	Sha   string      `json:"sha"`
	File  ChangedFile `json:"file"`
	Lines []DiffLine  `json:"lines"`
	Cut   string      `json:"cut,omitempty"`
}

// ChangedFileDiff is the diff of path at hand-in sha of run uuid of task id. git is given path
// only once it is one of that hand-in's changed files.
func ChangedFileDiff(ctx context.Context, e Env, id, uuid, sha, path string) (FileDiff, error) {
	t, _, err := handInRecords(e, id, uuid, sha)
	if err != nil {
		return FileDiff{}, err
	}
	g, err := t.changeGit(ctx, e, sha)
	if err != nil {
		return FileDiff{}, err
	}
	files, _, err := changedFiles(ctx, g, t.BaseSha, sha)
	if err != nil {
		return FileDiff{}, err
	}
	i := slices.IndexFunc(files, func(f ChangedFile) bool { return f.Path == path && f.Unopened == "" })
	if i < 0 {
		return FileDiff{}, &refusal.Refusal{Why: fmt.Sprintf("%q is not a changed file of hand-in %s", path, sha), Step: "open a file from the hand-in's list"}
	}
	d := FileDiff{UUID: t.UUID, Base: t.BaseSha, Sha: sha, File: files[i]}
	args := diffArgs(t.BaseSha, sha, "--", d.File.Path)
	if d.File.Old != "" {
		args = append(args, d.File.Old)
	}
	out, cut, err := g.RunRaw(ctx, HandInDiffCap, args...)
	if err != nil {
		return FileDiff{}, err
	}
	// A path also matches what a directory of that name holds, on either side.
	out, cut, err = fileSection(ctx, g, args, d.File, out, cut)
	if err != nil {
		return FileDiff{}, err
	}
	if cut {
		out = cutLines(out, HandInDiffCap)
		d.Cut = fmt.Sprintf("%s of a diff over %d KiB", CutAt(HandInDiffCap), HandInDiffCap>>10)
	}
	var long bool
	d.Lines, long = diffLines(out)
	if len(d.Lines) > fileDiffLines {
		d.Lines = d.Lines[:fileDiffLines]
		d.Cut = fmt.Sprintf("the first %d lines", fileDiffLines)
	}
	if long {
		d.Cut = strings.TrimPrefix(d.Cut+"; lines over "+strconv.Itoa(fileDiffLine)+" bytes are cut", "; ")
	}
	if d.Cut != "" {
		d.Cut += "; git diff " + t.BaseSha + " " + sha + " shows all of it"
	}
	return d, nil
}

// fileSection is f's own part of patch, the output of git with args, and whether the cap cut
// that part. git lists its patches in --raw's order, two for a type change.
func fileSection(ctx context.Context, g worktree.Git, args []string, f ChangedFile, patch string, cut bool) (string, bool, error) {
	raw, _, err := g.RunRaw(ctx, changeListCap, append([]string{args[0], args[1], "--raw", "-z"}, args[2:]...)...)
	if err != nil {
		return "", false, err
	}
	skip, take := 0, 0
	for e := nulFields(raw); len(e) > 1 && take == 0; {
		head := strings.Fields(e[0])
		if len(head) != 5 || head[4] == "" {
			return "", false, fmt.Errorf("git diff --raw printed %q", e[0])
		}
		old, path, n := "", e[1], 1
		e = e[2:]
		switch head[4][0] {
		case 'R', 'C':
			if len(e) == 0 {
				return "", false, fmt.Errorf("git diff --raw printed no new path for %q", path)
			}
			old, path, e = path, e[0], e[1:]
		case 'T':
			n = 2
		}
		if path == f.Path && old == f.Old {
			take = n
		} else {
			skip += n
		}
	}
	if take == 0 {
		return "", false, fmt.Errorf("git diff --raw of %q does not list it", f.Path)
	}
	var starts []int
	for at := 0; at < len(patch); {
		if strings.HasPrefix(patch[at:], "diff --git ") {
			starts = append(starts, at)
		}
		i := strings.IndexByte(patch[at:], '\n')
		if i < 0 {
			break
		}
		at += i + 1
	}
	switch {
	case skip >= len(starts):
		return "", cut, nil
	case skip+take < len(starts):
		return patch[starts[skip]:starts[skip+take]], false, nil
	}
	return patch[starts[skip]:], cut, nil
}

// diffLines numbers a patch's lines, and reports whether it cut a long one.
func diffLines(patch string) ([]DiffLine, bool) {
	out := []DiffLine{}
	var o, n int
	var hunk, long bool
	for _, l := range strings.Split(strings.TrimSuffix(patch, "\n"), "\n") {
		if patch == "" {
			break
		}
		d := DiffLine{K: "meta", T: l}
		switch {
		case strings.HasPrefix(l, "diff --git "):
			hunk = false
		case strings.HasPrefix(l, "@@ "):
			var ok bool
			if o, n, ok = hunkStart(l); ok {
				hunk, d.K = true, "hunk"
			}
		case !hunk:
		case strings.HasPrefix(l, "+"):
			d = DiffLine{K: "add", N: n, T: l[1:]}
			n++
		case strings.HasPrefix(l, "-"):
			d = DiffLine{K: "del", O: o, T: l[1:]}
			o++
		case strings.HasPrefix(l, " "):
			d = DiffLine{K: "ctx", O: o, N: n, T: l[1:]}
			o, n = o+1, n+1
		}
		if len(d.T) > fileDiffLine {
			d.T, long = d.T[:fileDiffLine], true
		}
		d.T = strings.ToValidUTF8(d.T, "\uFFFD")
		out = append(out, d)
	}
	return out, long
}

// hunkStart is the first base and new line numbers of a "@@ -a,b +c,d @@" header.
func hunkStart(l string) (int, int, bool) {
	f := strings.Fields(l)
	if len(f) < 3 || !strings.HasPrefix(f[1], "-") || !strings.HasPrefix(f[2], "+") {
		return 0, 0, false
	}
	start := func(s string) (int, error) {
		n, _, _ := strings.Cut(s[1:], ",")
		return strconv.Atoi(n)
	}
	o, oerr := start(f[1])
	n, nerr := start(f[2])
	return o, n, oerr == nil && nerr == nil
}
