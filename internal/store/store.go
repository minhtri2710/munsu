package store

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"unsafe"

	"github.com/minhtri2710/munsu/internal/refusal"
	"go.yaml.in/yaml/v3"
)

type Home struct{ Root string }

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

func (h Home) Config() string             { return h.join("config.yaml") }
func (h Home) Verified() string           { return h.join("verified.yaml") }
func (h Home) APIReceipts() string        { return h.join("api-receipts.yaml") }
func (h Home) APILock() string            { return h.join("api.lock") }
func (h Home) TmuxSock() string           { return h.join("tmux.sock") }
func (h Home) HerdrRecord() string        { return h.join("herdr.yaml") }
func (h Home) RexRecord() string          { return h.join("rex.yaml") }
func (h Home) SpawnLock() string          { return h.join("spawn.lock") }
func (h Home) ForeignLock() string        { return h.join("foreign.lock") }
func (h Home) QueueLock() string          { return h.join("queue.lock") }
func (h Home) Queue() string              { return h.join("queue.yaml") }
func (h Home) VerifyLock() string         { return h.join("verify.lock") }
func (h Home) WatchLock() string          { return h.join("watch.lock") }
func (h Home) WatchPID() string           { return h.join("watch.pid") }
func (h Home) WatchBeat() string          { return h.join("watch.beat") }
func (h Home) WatchLog() string           { return h.join("watch.log") }
func (h Home) WatchNeeds() string         { return h.join("watch.needs") }
func (h Home) WatchWake() string          { return h.join("watch.wake") }
func (h Home) ServeBeat() string          { return h.join("serve.beat") }
func (h Home) ServeLog() string           { return h.join("serve.log") }
func (h Home) Devices() string            { return h.join("devices.yaml") }
func (h Home) ConversationAccess() string { return h.join("conversations.yaml") }
func (h Home) DevicesLock() string        { return h.join("devices.lock") }

// TLS is serve's certificate dir, or a file in it: cert.pem and key.pem.
func (h Home) TLS(elem ...string) string { return h.join(append([]string{"tls"}, elem...)...) }

// WakeWatch touches h.WatchWake(), which ends the watcher's wait at once. It is best-effort and
// non-fatal: missing home dirs or transient errors are ignored.
func WakeWatch(h Home) {
	f, err := os.OpenFile(h.WatchWake(), os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write([]byte{1})
	_ = f.Close()
}

func (h Home) Tasks(elem ...string) string { return h.join(append([]string{"tasks"}, elem...)...) }

func (h Home) Schedules(elem ...string) string {
	return h.join(append([]string{"schedules"}, elem...)...)
}

func (h Home) Done(elem ...string) string { return h.Tasks(append([]string{".done"}, elem...)...) }

func (h Home) Trees(elem ...string) string { return h.join(append([]string{"trees"}, elem...)...) }

func (h Home) Tmp(elem ...string) string     { return h.join(append([]string{"t"}, elem...)...) }
func (h Home) Cache(elem ...string) string   { return h.join(append([]string{"cache"}, elem...)...) }
func (h Home) Verify(elem ...string) string  { return h.join(append([]string{"verify"}, elem...)...) }
func (h Home) Layouts(elem ...string) string { return h.join(append([]string{"layouts"}, elem...)...) }
func (h Home) Formulas(elem ...string) string {
	return h.join(append([]string{"formulas"}, elem...)...)
}
func (h Home) FormulaRuns(elem ...string) string {
	return h.join(append([]string{"formula-runs"}, elem...)...)
}
func (h Home) Chats(elem ...string) string { return h.join(append([]string{"chats"}, elem...)...) }
func (h Home) ChatsLock() string           { return h.join("chats.lock") }
func (h Home) Harnesses(elem ...string) string {
	return h.join(append([]string{"harnesses"}, elem...)...)
}
func (h Home) Plugins(elem ...string) string { return h.join(append([]string{"plugins"}, elem...)...) }
func (h Home) Prompts(elem ...string) string { return h.join(append([]string{"prompts"}, elem...)...) }
func (h Home) Secrets(elem ...string) string { return h.join(append([]string{"secrets"}, elem...)...) }
func (h Home) Edits(elem ...string) string   { return h.join(append([]string{"edits"}, elem...)...) }

func (h Home) SeatRoots() []string {
	return []string{h.Tasks(), h.Trees(), h.Tmp(), h.Cache(), h.Verify()}
}

// crashPoint lets tests stop WriteFile between fsync and rename.
var crashPoint = func() {}

// WriteFile writes path whole, through its own dir as the root: for a path no seat can reach. A
// path below a seat-writable root goes through WriteFileAt on a root a seat cannot replace.
func WriteFile(path string, data []byte, perm fs.FileMode) error {
	rt, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return writeErr(path, err)
	}
	defer rt.Close()
	return WriteFileAt(rt, filepath.Base(path), data, perm)
}

// writeErr names path as the file a failed write was for.
func writeErr(path string, err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return &fs.PathError{Op: "write", Path: path, Err: pe.Err}
	}
	return err
}

// WriteFileAt writes name, relative to rt, whole: a fsynced temp file in its dir, renamed onto it,
// then the dir fsynced, so a reader sees the old file or the new one. rt keeps every step inside
// its root, so a link a seat plants in name's dirs after the call began cannot carry the temp
// file or the rename out; a link at name itself is replaced, never written through.
func WriteFileAt(rt *os.Root, name string, data []byte, perm fs.FileMode) error {
	tmp, err := writeTemp(rt, name, data, perm)
	if err != nil {
		return err
	}
	crashPoint()
	if err = rt.Rename(tmp, name); err != nil {
		rt.Remove(tmp)
		return writeErr(filepath.Join(rt.Name(), name), err)
	}
	syncDir(rt, filepath.Dir(name))
	return nil
}

// WriteFileAtNoSync writes name, relative to rt, atomically via a temp file and rename like
// WriteFileAt, but skips f.Sync() and dir fsync. Intended strictly for pre-commit staging files
// before an fsynced commit-point file (such as task.yaml) or ephemeral crash-reclaim markers.
func WriteFileAtNoSync(rt *os.Root, name string, data []byte, perm fs.FileMode) error {
	tmp, err := writeTempFile(rt, name, data, perm, false)
	if err != nil {
		return err
	}
	crashPoint()
	if err = rt.Rename(tmp, name); err != nil {
		rt.Remove(tmp)
		return writeErr(filepath.Join(rt.Name(), name), err)
	}
	return nil
}

// WriteFileNoSync writes path atomically like WriteFile, but skips f.Sync() and dir fsync.
func WriteFileNoSync(path string, data []byte, perm fs.FileMode) error {
	rt, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return writeErr(path, err)
	}
	defer rt.Close()
	return WriteFileAtNoSync(rt, filepath.Base(path), data, perm)
}

// LinkAt links newname to oldname, both relative to rt, then fsyncs newname's dir, so the new entry
// survives a crash. An existing newname, a link included, is fs.ErrExist, and its dir is fsynced
// too: the link that made it may have died before its fsync.
func LinkAt(rt *os.Root, oldname, newname string) error {
	err := rt.Link(oldname, newname)
	if err == nil || errors.Is(err, fs.ErrExist) {
		syncDir(rt, filepath.Dir(newname))
	}
	return err
}

// SyncDir fsyncs dir so newly created or renamed directory entries survive a crash.
func SyncDir(dir string) error { return syncDir(nil, dir) }

// syncDir fsyncs dir, so the entry a rename or link just put in it, or took out of it, survives a
// crash, opening dir through rt when rt is not nil. Its error is dropped by WriteFileAt, LinkAt,
// WriteFileExclAt and RenameAt: the entry is in place once the rename or link succeeded, and the
// fsync only makes that durable sooner.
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

// WriteFileExclAt creates name relative to rt whole, only while nothing is there: a fsynced
// temp file linked onto name, then the dir fsynced. rt keeps every step inside its root as
// WriteFileAt does. An existing name, a link included, is fs.ErrExist.
func WriteFileExclAt(rt *os.Root, name string, data []byte, perm fs.FileMode) error {
	tmp, err := writeTemp(rt, name, data, perm)
	if err != nil {
		return err
	}
	defer rt.Remove(tmp)
	if err = rt.Link(tmp, name); err != nil {
		var le *os.LinkError
		if errors.As(err, &le) {
			err = &fs.PathError{Op: "write", Path: filepath.Join(rt.Name(), name), Err: le.Err}
		}
		return err
	}
	syncDir(rt, filepath.Dir(name))
	return nil
}

// TempPrefix starts the name of a file being written, which no reader of its dir takes.
const TempPrefix = ".tmp-"

// CreateTempAt creates a file in dir, relative to rt, that readers of dir skip until it is renamed
// or linked, and returns it with its name relative to rt.
func CreateTempAt(rt *os.Root, dir string) (*os.File, string, error) {
	for range 10000 {
		var b [8]byte
		rand.Read(b[:])
		name := filepath.Join(dir, TempPrefix+hex.EncodeToString(b[:]))
		f, err := rt.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if !errors.Is(err, fs.ErrExist) {
			return f, name, err
		}
	}
	return nil, "", &fs.PathError{Op: "createtemp", Path: filepath.Join(rt.Name(), dir, TempPrefix+"*"), Err: fs.ErrExist}
}

// writeTemp writes data to a fsynced temp file beside name, relative to rt, and returns its name.
func writeTemp(rt *os.Root, name string, data []byte, perm fs.FileMode) (tmp string, err error) {
	return writeTempFile(rt, name, data, perm, true)
}

func writeTempFile(rt *os.Root, name string, data []byte, perm fs.FileMode, sync bool) (tmp string, err error) {
	f, tmp, err := CreateTempAt(rt, filepath.Dir(name))
	if err != nil {
		return "", writeErr(filepath.Join(rt.Name(), name), err)
	}
	defer func() {
		if err != nil {
			f.Close()
			rt.Remove(tmp)
		}
	}()
	// Every step runs; on any error the deferred cleanup removes the temp file.
	_, err = f.Write(data)
	var syncErr error
	if sync {
		syncErr = f.Sync()
	}
	if err = cmp.Or(err, f.Chmod(perm), syncErr, f.Close()); err != nil {
		return "", err
	}
	return tmp, nil
}

var ErrNotRegular = errors.New("not a regular file")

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
	return regular(f, path, err)
}

// OpenNoFollowAt opens the regular file at rel inside rt without following symlinks (at rel or
// escaping rt) or blocking on a fifo. Errors name full when provided.
func OpenNoFollowAt(rt *os.Root, rel, full string) (*os.File, error) {
	if full == "" {
		full = filepath.Join(rt.Name(), rel)
	}
	// Check leaf symlink first so a leaf link (even one pointing outside rt) returns the
	// standard notRegular refusal instead of a generic path-escape error, while intermediate
	// symlinks escaping rt still fail through rt.Lstat / rt.OpenFile.
	if fi, lerr := rt.Lstat(rel); lerr == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return nil, notRegular(full, true)
	}
	f, err := rt.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, notRegular(full, true)
	}
	return regular(f, full, err)
}

// OpenRegular opens the regular file at path, or the one a link at path leads to, without
// blocking on a fifo. The kind is read from the open file, so the file checked is the file read.
func OpenRegular(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	return regular(f, path, err)
}

func regular(f *os.File, path string, err error) (*os.File, error) {
	if err != nil {
		return nil, err
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, cmp.Or(err, notRegular(path, false))
	}
	return f, nil
}

// ReadPrefixNoFollow returns up to n bytes, including any bytes read before an error.
// opened reports whether OpenNoFollow succeeded.
func ReadPrefixNoFollow(path string, n int64) (data []byte, opened bool, err error) {
	f, err := OpenNoFollow(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	data, err = io.ReadAll(io.LimitReader(f, n))
	return data, true, err
}

func ReadNoFollow(path string, max int64) ([]byte, error) {
	f, err := OpenNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readMax(f, path, max)
}

// ReadNoFollowAt is ReadNoFollow for rel inside rt, opened as OpenNoFollowAt opens it.
func ReadNoFollowAt(rt *os.Root, rel string, max int64) ([]byte, error) {
	path := filepath.Join(rt.Name(), rel)
	f, err := OpenNoFollowAt(rt, rel, path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readMax(f, path, max)
}

func readMax(f *os.File, path string, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("%s is over %d bytes", path, max)
	}
	return data, nil
}

// Tail is the last n bytes of the file at path, opened as OpenNoFollow opens it; cut is true
// when the file holds more.
func Tail(path string, n int64) (b []byte, cut bool, err error) {
	f, err := OpenNoFollow(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	b, err = io.ReadAll(io.NewSectionReader(f, max(0, fi.Size()-n), n))
	if err != nil {
		return nil, false, err
	}
	return b, fi.Size() > n, nil
}

type Lock struct{ fds []*os.File }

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

// Held probes, without blocking, whether another holds path's flock. A missing path is free; a
// path that cannot be opened or flocked otherwise is an error, never free.
func Held(path string, flag int) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|flag, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	defer Unflock(f)
	switch err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); {
	case errors.Is(err, syscall.EWOULDBLOCK):
		return true, nil
	case err != nil:
		return false, &fs.PathError{Op: "flock", Path: path, Err: err}
	}
	return false, nil
}

// Unflock drops f's flock, then closes f. A close alone leaves the flock held while a child
// forked meanwhile still has f open before its exec.
func Unflock(f *os.File) {
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	f.Close()
}

// LockFile flocks with how the file open gives, closing it if the flock fails; Unflock releases
// it.
func LockFile(how int, open func() (*os.File, error)) (*os.File, error) {
	f, err := open()
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// ErrNextStep matches an error whose message already ends in its one next step, so a caller
// adds none.
var ErrNextStep = errors.New("the error names its next step")

type Place struct {
	T     reflect.Type
	Where string
}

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

func LockDir(dir string) (*Lock, error) {
	f, err := LockFile(syscall.LOCK_EX, func() (*os.File, error) {
		return os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	})
	if err != nil {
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
	if err := cmp.Or(oneDocument(data, &doc), was.Encode(before), now.Encode(after)); err != nil {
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

// oneDocument decodes data's only document into n, which stays empty for empty data, so EditYAML
// never drops a second one.
func oneDocument(data []byte, n *yaml.Node) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(n); err != nil {
		if err == io.EOF {
			return nil
		}
		return err
	}
	if dec.Decode(&yaml.Node{}) != io.EOF {
		return ErrSecondDocument
	}
	return nil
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

func dropsMerged(d, was, now *yaml.Node) bool {
	for i := 0; was != nil && i+1 < len(was.Content); i += 2 {
		if k := was.Content[i].Value; mapValue(now, k) == nil && inherits(d, k) {
			return true
		}
	}
	return false
}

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

// ErrSecondDocument is data with a second YAML document, even a bare "---" with nothing after it,
// which yaml reads as a document and EditYAML would drop with its comments.
var ErrSecondDocument = errors.New("yaml: a second document follows the first; keep one document and delete everything after its end")

// DecodeYAML decodes data into v, refusing unknown fields and a second document. Empty data
// returns io.EOF.
func DecodeYAML(data []byte, v any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	err := dec.Decode(v)
	if te := (*yaml.TypeError)(nil); errors.As(err, &te) {
		return typeErrors(te.Errors)
	}
	if err == nil && dec.Decode(&yaml.Node{}) != io.EOF {
		return ErrSecondDocument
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

func ReadYAML(path string, max int64, v any) error {
	_, err := ReadYAMLData(path, max, v)
	return err
}

// ReadYAMLData also returns the bytes decoded, even on a parse error, so a
// caller can bind an action to that exact read.
func ReadYAMLData(path string, max int64, v any) ([]byte, error) {
	data, err := ReadNoFollow(path, max)
	if err != nil {
		return nil, err
	}
	if err := DecodeYAML(data, v); err != nil {
		return data, &ParseError{path, err}
	}
	return data, nil
}

// ReadYAMLAt is ReadYAML for rel inside rt, read as ReadNoFollowAt reads it.
func ReadYAMLAt(rt *os.Root, rel string, max int64, v any) error {
	data, err := ReadNoFollowAt(rt, rel, max)
	if err != nil {
		return err
	}
	if err := DecodeYAML(data, v); err != nil {
		return &ParseError{filepath.Join(rt.Name(), rel), err}
	}
	return nil
}

// WriteYAMLAt is WriteYAML for name relative to rt, written as WriteFileAt writes it.
func WriteYAMLAt(rt *os.Root, name string, v any) error {
	data, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFileAt(rt, name, data, 0o600)
}

// ParseError is a file that was read and does not decode, which ReadYAML tells from a read that
// failed.
type ParseError struct {
	Path string
	Err  error
}

func (e *ParseError) Error() string { return e.Path + ": " + e.Err.Error() }

func (e *ParseError) Unwrap() error { return e.Err }

func WriteYAML(path string, v any) error {
	data, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFile(path, data, 0o600)
}

// WriteYAMLNoSync marshals v and writes it atomically without fsync via WriteFileNoSync.
func WriteYAMLNoSync(path string, v any) error {
	data, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFileNoSync(path, data, 0o600)
}

func FilteredPATH(path string, seatRoots []string) string {
	var keep []string
	for _, p := range filepath.SplitList(path) {
		if filepath.IsAbs(p) && !Under(filepath.Clean(p), seatRoots) {
			keep = append(keep, p)
		}
	}
	return strings.Join(keep, string(filepath.ListSeparator))
}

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
	r2, to, err := inside(newpath, root)
	if r2 == "" || (err != nil && !errors.Is(err, fs.ErrNotExist)) {
		return err
	}
	rt, err := os.OpenRoot(r)
	if err != nil {
		return err
	}
	defer rt.Close()
	if err := RenameAt(rt, from, to); err != nil {
		var le *os.LinkError
		if errors.As(err, &le) {
			err = &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: le.Err}
		}
		return err
	}
	return nil
}

// RenameAt moves from to to, both relative to rt, then fsyncs to's dir and, on a move between
// dirs, from's. A link at to is replaced, never followed.
func RenameAt(rt *os.Root, from, to string) error {
	if err := rt.Rename(from, to); err != nil {
		return err
	}
	syncDir(rt, filepath.Dir(to))
	if filepath.Dir(from) != filepath.Dir(to) {
		syncDir(rt, filepath.Dir(from))
	}
	return nil
}

// RenameNoReplace moves from to to, names in dir, only while nothing is at to: an existing to,
// an empty dir or a link included, is fs.ErrExist and stays as it was, which rename(2) does not
// promise for an empty dir. dir is opened without following a link, then fsynced.
func RenameNoReplace(dir, from, to string) error {
	for _, n := range []string{from, to} {
		if n != filepath.Base(n) || !filepath.IsLocal(n) {
			return fmt.Errorf("%s is not a name in %s", n, dir)
		}
	}
	d, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer d.Close()
	errno := syscall.ENOSYS
	if trap, flag := renameExcl(); trap != 0 {
		p0, err := syscall.BytePtrFromString(from)
		if err != nil {
			return err
		}
		p1, err := syscall.BytePtrFromString(to)
		if err != nil {
			return err
		}
		fd := d.Fd()
		_, _, errno = syscall.Syscall6(trap, fd, uintptr(unsafe.Pointer(p0)), fd, uintptr(unsafe.Pointer(p1)), flag, 0)
	}
	if errno != 0 {
		return &os.LinkError{Op: "rename", Old: filepath.Join(dir, from), New: filepath.Join(dir, to), Err: errno}
	}
	d.Sync()
	return nil
}

// renameExcl is the syscall that renames between dir fds without replacing the target, and its
// flag: renameatx_np with RENAME_EXCL on darwin, renameat2 with RENAME_NOREPLACE on linux. The
// numbers are golang.org/x/sys/unix's, which munsu does not require directly; trap is 0 where
// none is known, so the rename fails closed.
func renameExcl() (trap, flag uintptr) {
	if runtime.GOOS == "darwin" {
		return 488, 0x4
	}
	return map[string]uintptr{"amd64": 316, "arm64": 276, "386": 353, "arm": 382, "loong64": 276, "riscv64": 276,
		"ppc64": 357, "ppc64le": 357, "s390x": 347, "mips": 4351, "mipsle": 4351, "mips64": 5311, "mips64le": 5311}[runtime.GOARCH], 0x1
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

// ErrLink reports that a path checked for containment is itself a symbolic link.
var ErrLink = errors.New("is a link")

func notLink(p, named string) error {
	if fi, err := os.Lstat(p); err != nil || fi.Mode()&fs.ModeSymlink != 0 {
		return cmp.Or(err, fmt.Errorf("%s %w", named, ErrLink))
	}
	return nil
}
