package store

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"

	"github.com/minhtri2710/munsu/internal/refusal"
	"go.yaml.in/yaml/v3"
)

type Home struct{ Root string }

// Open is the home under env's $HOME.
func Open(env []string) (Home, error) {
	dir, _ := LookupEnv(env, "HOME")
	if dir == "" {
		return Home{}, errors.New("$HOME is not defined")
	}
	return Home{Root: filepath.Join(dir, ".munsu")}, nil
}

// LookupEnv is os.LookupEnv on env, a list of key=value; the last entry for key wins, as in a
// child's env.
func LookupEnv(env []string, key string) (string, bool) {
	for _, kv := range slices.Backward(env) {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v, true
		}
	}
	return "", false
}

func (h Home) join(elem ...string) string {
	return filepath.Join(append([]string{h.Root}, elem...)...)
}

func (h Home) Config() string      { return h.join("config.yaml") }
func (h Home) Verified() string    { return h.join("verified.yaml") }
func (h Home) TmuxSock() string    { return h.join("tmux.sock") }
func (h Home) HerdrRecord() string { return h.join("herdr.yaml") }
func (h Home) RexRecord() string   { return h.join("rex.yaml") }
func (h Home) SpawnLock() string   { return h.join("spawn.lock") }
func (h Home) VerifyLock() string  { return h.join("verify.lock") }
func (h Home) WatchLock() string   { return h.join("watch.lock") }
func (h Home) WatchPID() string    { return h.join("watch.pid") }
func (h Home) WatchBeat() string   { return h.join("watch.beat") }
func (h Home) WatchLog() string    { return h.join("watch.log") }
func (h Home) WatchNeeds() string  { return h.join("watch.needs") }

// Tasks is tasks/, which holds a dir per task, and elem under it.
func (h Home) Tasks(elem ...string) string { return h.join(append([]string{"tasks"}, elem...)...) }

// Done is tasks/.done/, which holds the stopped tasks, and elem under it.
func (h Home) Done(elem ...string) string { return h.Tasks(append([]string{".done"}, elem...)...) }

func (h Home) Trees(elem ...string) string { return h.join(append([]string{"trees"}, elem...)...) }

// Tmp is t/, which holds the seats' TMPDIRs, and elem under it.
func (h Home) Tmp(elem ...string) string     { return h.join(append([]string{"t"}, elem...)...) }
func (h Home) Cache(elem ...string) string   { return h.join(append([]string{"cache"}, elem...)...) }
func (h Home) Verify(elem ...string) string  { return h.join(append([]string{"verify"}, elem...)...) }
func (h Home) Layouts(elem ...string) string { return h.join(append([]string{"layouts"}, elem...)...) }
func (h Home) Harnesses(elem ...string) string {
	return h.join(append([]string{"harnesses"}, elem...)...)
}
func (h Home) Plugins(elem ...string) string { return h.join(append([]string{"plugins"}, elem...)...) }
func (h Home) Prompts(elem ...string) string { return h.join(append([]string{"prompts"}, elem...)...) }
func (h Home) Secrets(elem ...string) string { return h.join(append([]string{"secrets"}, elem...)...) }
func (h Home) Edits(elem ...string) string   { return h.join(append([]string{"edits"}, elem...)...) }

// SeatRoots are the home dirs that hold seat-writable paths.
func (h Home) SeatRoots() []string {
	return []string{h.Tasks(), h.Trees(), h.Tmp(), h.Cache(), h.Verify()}
}

// crashPoint lets tests stop WriteFile between fsync and rename.
var crashPoint = func() {}

// WriteFile replaces path whole: CreateTemp in the same dir, fsync, rename, then fsync the dir.
func WriteFile(path string, data []byte, perm fs.FileMode) error {
	name, err := writeTemp(path, data, perm)
	if err != nil {
		return err
	}
	crashPoint()
	if err = os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	syncDir(nil, filepath.Dir(path))
	return nil
}

// Link links newname to oldname, then fsyncs newname's dir, so the new entry survives a crash.
// An existing newname is fs.ErrExist, and its dir is fsynced too: the link that made it may have
// died before its fsync.
func Link(oldname, newname string) error {
	err := os.Link(oldname, newname)
	if err == nil || errors.Is(err, fs.ErrExist) {
		syncDir(nil, filepath.Dir(newname))
	}
	return err
}

// syncDir fsyncs dir, so the entry a rename or link just put in it, or took out of it, survives a
// crash, opening dir through rt when rt is not nil. Its error is dropped: the entry is in place
// once the rename or link succeeded, and the fsync only makes that durable sooner.
var syncDir = func(rt *os.Root, dir string) error {
	open := os.Open
	if rt != nil {
		open = rt.Open
	}
	d, err := open(dir)
	if err != nil {
		return err
	}
	return cmp.Or(d.Sync(), d.Close())
}

// WriteFileExcl creates path whole, only while nothing is there: the same fsynced temp file as
// WriteFile, linked onto path, then the dir fsynced, so a reader never sees a partial file and a
// second writer gets fs.ErrExist.
func WriteFileExcl(path string, data []byte, perm fs.FileMode) error {
	name, err := writeTemp(path, data, perm)
	if err != nil {
		return err
	}
	defer os.Remove(name)
	if err = os.Link(name, path); err != nil {
		var le *os.LinkError
		if errors.As(err, &le) {
			err = &fs.PathError{Op: "write", Path: path, Err: le.Err}
		}
		return err
	}
	syncDir(nil, filepath.Dir(path))
	return nil
}

// TempPrefix starts the name of a file being written, which no reader of its dir takes.
const TempPrefix = ".tmp-"

// writeTemp writes data to a fsynced temp file beside path and returns its name.
func writeTemp(path string, data []byte, perm fs.FileMode) (name string, err error) {
	f, err := os.CreateTemp(filepath.Dir(path), TempPrefix+"*")
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return "", &fs.PathError{Op: "write", Path: path, Err: pe.Err}
	}
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	// Every step runs; on any error the deferred cleanup removes the temp file.
	_, err = f.Write(data)
	if err = cmp.Or(err, f.Chmod(perm), f.Sync(), f.Close()); err != nil {
		return "", err
	}
	return f.Name(), nil
}

// ErrNotRegular matches the refusal for a path that is a symbolic link or another non-regular file.
var ErrNotRegular = errors.New("not a regular file")

// notRegular is the refusal for path, a symbolic link when link, else another non-regular file.
func notRegular(path string, link bool) error {
	why, cause := path+" is not a regular file", ErrNotRegular
	if link {
		why, cause = path+" is a symbolic link, not a regular file", fmt.Errorf("%w: %w", ErrNotRegular, syscall.ELOOP)
	}
	return &refusal.Refusal{Why: why, Step: "replace it with a regular file", Cause: cause}
}

// OpenNoFollow opens the regular file at path without following a link or blocking on a fifo.
func OpenNoFollow(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, notRegular(path, true)
	}
	if err != nil {
		return nil, err
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, cmp.Or(err, notRegular(path, false))
	}
	return f, nil
}

func ReadNoFollow(path string, max int64) ([]byte, error) {
	f, err := OpenNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("%s is over %d bytes", path, max)
	}
	return data, nil
}

type Lock struct{ fds []*os.File }

// NoTask is the cause of Missing's refusal: task ID has no task dir or task.yaml.
type NoTask struct{ ID string }

func (n *NoTask) Error() string { return "no task " + n.ID }

// Missing is the refusal for a task id with no task dir or task.yaml. Its step fits every verb;
// a verb with a truer one gives that instead.
func Missing(id string) error {
	return &refusal.Refusal{Why: "no task " + id, Step: "list the tasks with munsu ls", Cause: &NoTask{ID: id}}
}

// LockTasks flocks each task dir in chain order, root first, so ancestors are always
// taken before descendants.
func LockTasks(h Home, chain []string) (*Lock, error) { return lockTasks(h, chain, syscall.LOCK_EX) }

// TryLockTasks is LockTasks without the wait: it fails with syscall.EWOULDBLOCK while another
// holds one of the flocks.
func TryLockTasks(h Home, chain []string) (*Lock, error) {
	return lockTasks(h, chain, syscall.LOCK_EX|syscall.LOCK_NB)
}

func lockTasks(h Home, chain []string, how int) (*Lock, error) {
	l := &Lock{}
	for _, id := range chain {
		f, err := os.OpenFile(h.Tasks(id), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
		if errors.Is(err, fs.ErrNotExist) {
			err = Missing(id)
		}
		if err != nil {
			l.Unlock()
			return nil, err
		}
		l.fds = append(l.fds, f)
		if err := syscall.Flock(int(f.Fd()), how); err != nil {
			l.Unlock()
			return nil, err
		}
	}
	return l, nil
}

func (l *Lock) Unlock() {
	for i := len(l.fds) - 1; i >= 0; i-- {
		Unflock(l.fds[i])
	}
	l.fds = nil
}

// Held probes, without blocking, for a flock another holder has on path, opened with flag.
func Held(path string, flag int) bool {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|flag, 0)
	if err != nil {
		return false
	}
	defer Unflock(f)
	return errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK)
}

// Unflock drops f's flock, then closes f. A close alone leaves the flock held while a child
// forked meanwhile still has f open before its exec.
func Unflock(f *os.File) {
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	f.Close()
}

// ErrNextStep matches an error whose message already ends in its one next step, so a caller
// adds none.
var ErrNextStep = errors.New("the error names its next step")

// Place is where a type a YAML file decodes into sits in that file.
type Place struct {
	T     reflect.Type
	Where string
}

// PlaceKeys rewrites each unknown-key error of a decode into places to name the key's place in
// the file instead of a Go type, and where the key goes when another place takes it.
func PlaceKeys(err error, places []Place) error {
	var te typeErrors
	if !errors.As(err, &te) {
		return err
	}
	out := slices.Clone(te)
	for i, e := range out {
		line, rest, _ := strings.Cut(e, ": field ")
		key, typ, ok := strings.Cut(rest, " not found in type ")
		at := slices.IndexFunc(places, func(p Place) bool { return p.T.String() == typ })
		if !ok || at < 0 {
			continue
		}
		var goes []string
		for _, p := range places {
			for f := range p.T.Fields() {
				name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
				if f.IsExported() && cmp.Or(name, strings.ToLower(f.Name)) == key {
					goes = append(goes, p.Where)
				}
			}
		}
		out[i] = fmt.Sprintf("%s: %s is not a key %s", line, key, places[at].Where)
		if len(goes) > 0 {
			out[i] += "; it goes " + strings.Join(goes, " or ")
		}
	}
	return out
}

// LockDir flocks dir, waiting for another holder.
func LockDir(dir string) (*Lock, error) {
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return &Lock{fds: []*os.File{f}}, nil
}

// EditYAML writes into data, a YAML document whose value encodes as before, only the values
// that differ in after: its flow style, comments and aliases stay, though the encoder may
// re-indent it and drop blank lines. An alias whose value no longer matches its anchor is
// written out in full. data is returned as is when before and after encode the same.
func EditYAML(data []byte, before, after any) ([]byte, error) {
	var doc, was, now yaml.Node
	if err := cmp.Or(yaml.Unmarshal(data, &doc), was.Encode(before), now.Encode(after)); err != nil {
		return nil, err
	}
	if sameNode(&was, &now) {
		return data, nil
	}
	if len(doc.Content) == 0 {
		doc.Kind, doc.Content = yaml.DocumentNode, []*yaml.Node{{Kind: yaml.MappingNode}}
	}
	var aliases []yaml.Node
	expand(&doc, &aliases)
	mergeNode(doc.Content[0], &was, &now)
	restore(&doc, aliases)
	untagMerge(&doc)
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(indentOf(doc.Content[0]))
	if err := enc.Encode(&doc); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// expand makes each alias under n a copy of its anchor's node with no anchor, so an edit reaches
// only the place the change names, and appends each alias as it was to aliases.
func expand(n *yaml.Node, aliases *[]yaml.Node) {
	if n.Kind == yaml.AliasNode {
		*aliases = append(*aliases, *n)
		c := copyNode(n.Alias)
		c.HeadComment, c.LineComment, c.FootComment = n.HeadComment, n.LineComment, n.FootComment
		*n = *c
		(*aliases)[len(*aliases)-1].Content = []*yaml.Node{n}
	}
	for _, c := range n.Content {
		expand(c, aliases)
	}
}

// restore turns each copy expand made back into its alias, in reverse document order, while its
// anchor's node is still in doc and holds the same value.
func restore(doc *yaml.Node, aliases []yaml.Node) {
	in := map[*yaml.Node]bool{}
	var walk func(*yaml.Node)
	walk = func(n *yaml.Node) {
		in[n] = true
		for _, c := range n.Content {
			walk(c)
		}
	}
	walk(doc)
	for i := len(aliases) - 1; i >= 0; i-- {
		a := aliases[i]
		n := a.Content[0]
		if in[a.Alias] && sameNode(n, a.Alias) {
			a.Content = nil
			*n = a
		}
	}
}

// untagMerge clears the tag of each merge key under n that the file did not tag itself, which
// yaml's encoder would print as !!merge.
func untagMerge(n *yaml.Node) {
	if n.Tag == "!!merge" && n.Style&yaml.TaggedStyle == 0 {
		n.Tag = ""
	}
	for _, c := range n.Content {
		untagMerge(c)
	}
}

func copyNode(n *yaml.Node) *yaml.Node {
	c := *n
	c.Anchor, c.Content = "", make([]*yaml.Node, len(n.Content))
	for i, k := range n.Content {
		c.Content[i] = copyNode(k)
	}
	return &c
}

// mergeNode writes into d, the file's node of a value that encoded as was, what differs in now:
// a mapping changes key by key, and a replaced value keeps d's comments and its flow style. A
// changed key that d gets only through a merge key is written into d over it. A mapping that
// drops a key its merge key gives is replaced whole, since only that can drop it.
func mergeNode(d, was, now *yaml.Node) {
	if was != nil && sameNode(was, now) {
		return
	}
	if d.Kind != yaml.MappingNode || now.Kind != yaml.MappingNode || dropsMerged(d, was, now) {
		style := now.Style
		if d.Kind == now.Kind {
			style |= d.Style & yaml.FlowStyle
		}
		d.Kind, d.Style, d.Tag, d.Value, d.Content, d.Alias = now.Kind, style, now.Tag, now.Value, now.Content, nil
		return
	}
	for i := 0; i+1 < len(now.Content); i += 2 {
		w, v := mapValue(was, now.Content[i].Value), now.Content[i+1]
		if dv := mapValue(d, now.Content[i].Value); dv != nil {
			mergeNode(dv, w, v)
		} else if w == nil || !sameNode(w, v) {
			d.Content = append(d.Content, now.Content[i], v)
		}
	}
	for i := 0; i+1 < len(d.Content); {
		if k := d.Content[i].Value; mapValue(now, k) == nil && mapValue(was, k) != nil {
			d.Content = slices.Delete(d.Content, i, i+2)
		} else {
			i += 2
		}
	}
}

func sameNode(a, b *yaml.Node) bool {
	return a.Kind == b.Kind && a.Tag == b.Tag && a.Value == b.Value && slices.EqualFunc(a.Content, b.Content, sameNode)
}

// dropsMerged reports whether now drops a key of was that mapping d gets through a merge key.
func dropsMerged(d, was, now *yaml.Node) bool {
	for i := 0; was != nil && i+1 < len(was.Content); i += 2 {
		if k := was.Content[i].Value; mapValue(now, k) == nil && inherits(d, k) {
			return true
		}
	}
	return false
}

// inherits reports whether mapping m gets key through a merge key.
func inherits(m *yaml.Node, key string) bool {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Tag != "!!merge" {
			continue
		}
		from := []*yaml.Node{m.Content[i+1]}
		if from[0].Kind == yaml.SequenceNode {
			from = from[0].Content
		}
		for _, f := range from {
			if mapValue(f, key) != nil || inherits(f, key) {
				return true
			}
		}
	}
	return false
}

// mapValue is the value of key in mapping m, or nil.
func mapValue(m *yaml.Node, key string) *yaml.Node {
	for i := 0; m != nil && m.Kind == yaml.MappingNode && i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// indentOf is the indent of root's first nested block mapping or indented block sequence as the
// file wrote it, else yaml's 4. It reads the first entry's column, less a sequence item's "- ",
// since an anchor or a tag moves the node's own.
func indentOf(root *yaml.Node) int {
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		if (v.Kind != yaml.MappingNode && v.Kind != yaml.SequenceNode) || v.Style&yaml.FlowStyle != 0 || len(v.Content) == 0 {
			continue
		}
		col := v.Content[0].Column
		if v.Kind == yaml.SequenceNode {
			col -= 2
		}
		if col > k.Column {
			return col - k.Column
		}
	}
	return 4
}

// DecodeYAML decodes data into v, refusing unknown fields. Empty data returns io.EOF.
func DecodeYAML(data []byte, v any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	err := dec.Decode(v)
	if te := (*yaml.TypeError)(nil); errors.As(err, &te) {
		return typeErrors(te.Errors)
	}
	return err
}

// typeErrors are a decode's type errors, each "line N: ...", which read one per line as
// yaml's other errors do, so each counts once.
type typeErrors []string

func (t typeErrors) Error() string {
	lines := make([]string, len(t))
	for i, e := range t {
		lines[i] = "yaml: " + e
	}
	return strings.Join(lines, "\n")
}

// ReadYAML decodes the regular file at path, read without following links, into v.
func ReadYAML(path string, max int64, v any) error {
	data, err := ReadNoFollow(path, max)
	if err != nil {
		return err
	}
	if err := DecodeYAML(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func WriteYAML(path string, v any) error {
	data, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFile(path, data, 0o600)
}

// FilteredPATH drops empty and relative entries and any entry under a seat-writable root.
func FilteredPATH(path string, seatRoots []string) string {
	var keep []string
	for _, p := range filepath.SplitList(path) {
		if filepath.IsAbs(p) && !Under(filepath.Clean(p), seatRoots) {
			keep = append(keep, p)
		}
	}
	return strings.Join(keep, string(filepath.ListSeparator))
}

// LookPath is exec.LookPath on path instead of the process PATH: a name with a slash is
// checked as it is, and a bare name is looked up in path's absolute entries.
func LookPath(name, path string) (string, error) {
	if strings.Contains(name, "/") {
		return exec.LookPath(name)
	}
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}
		if p, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return p, nil
		}
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}

// Under reports whether p is one of roots or inside one.
func Under(p string, roots []string) bool {
	for _, r := range roots {
		if rel, err := filepath.Rel(filepath.Clean(r), p); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// Inside proves that path, which munsu read from state, lies strictly inside root before
// munsu hands it to git or a worktree provider, and returns the proven path,
// which the caller acts on instead of path. path must be clean and absolute; root and path
// have their parents' links resolved, root itself is not inside it, and neither leaf may be a
// link, since git and a plugin may follow one. A missing path wraps fs.ErrNotExist and comes
// with its proven location when its parent exists.
func Inside(path, root string) (string, error) {
	r, rel, err := inside(path, root)
	if r == "" {
		return "", err
	}
	p := filepath.Join(r, rel)
	if err != nil {
		return p, err
	}
	if err := notLink(p, path); err != nil {
		return "", fmt.Errorf("%s is not provably inside %s: %w", path, root, err)
	}
	return p, nil
}

// RootError is a refusal caused by root itself, a link or not a dir, and not by the path.
type RootError struct{ error }

// RemoveAll removes path, inside root as Inside proves, through os.Root, so a link swapped in
// after the check still cannot take the removal out of root. A leaf link is removed, never
// followed. A missing path is not an error.
func RemoveAll(root, path string) error {
	r, rel, err := inside(path, root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	rt, err := os.OpenRoot(r)
	if err != nil {
		return err
	}
	defer rt.Close()
	return rt.RemoveAll(rel)
}

// Rename moves oldpath to newpath, both inside root, through os.Root as RemoveAll does, then
// fsyncs newpath's dir and, on a move between dirs, oldpath's. A failed move names both paths
// as given, not as relative to root.
func Rename(root, oldpath, newpath string) error {
	r, from, err := inside(oldpath, root)
	if err != nil {
		return err
	}
	_, to, err := inside(newpath, root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	rt, err := os.OpenRoot(r)
	if err != nil {
		return err
	}
	defer rt.Close()
	if err := rt.Rename(from, to); err != nil {
		var le *os.LinkError
		if errors.As(err, &le) {
			err = &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: le.Err}
		}
		return err
	}
	syncDir(rt, filepath.Dir(to))
	if filepath.Dir(from) != filepath.Dir(to) {
		syncDir(rt, filepath.Dir(from))
	}
	return nil
}

// inside returns the resolved root and path relative to it. The error wraps fs.ErrNotExist
// only when nothing is at path; r is empty then when path's parent is missing too.
func inside(path, root string) (string, string, error) {
	p, err := resolve(path)
	if p == "" && errors.Is(err, fs.ErrNotExist) {
		return "", "", err
	}
	if p == "" {
		return "", "", fmt.Errorf("%s is not provably inside %s: %v", path, root, err)
	}
	r, rerr := resolve(root)
	if rerr == nil {
		rerr = notLink(r, root)
	}
	if rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
		return "", "", RootError{fmt.Errorf("%s is not a real dir: %v", root, rerr)}
	}
	if rel, relErr := filepath.Rel(r, p); rerr == nil && relErr == nil && rel != "." && filepath.IsLocal(rel) {
		return r, rel, err
	}
	return "", "", fmt.Errorf("%s is not inside %s", path, root)
}

// resolve resolves a clean absolute path's parent links, never the leaf. A path that Clean
// would change refuses: the kernel walks .. after a link, not before it. It returns "" when
// the parent is missing, and the path with fs.ErrNotExist when only the leaf is.
func resolve(path string) (string, error) {
	switch {
	case !filepath.IsAbs(path):
		return "", fmt.Errorf("%s is not an absolute path", path)
	case filepath.Clean(path) != path:
		return "", fmt.Errorf("%s is not a clean path", path)
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, filepath.Base(path))
	_, err = os.Lstat(p)
	return p, err
}

func notLink(p, named string) error {
	if fi, err := os.Lstat(p); err != nil || fi.Mode()&fs.ModeSymlink != 0 {
		return cmp.Or(err, fmt.Errorf("%s is a link", named))
	}
	return nil
}
