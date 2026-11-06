package store

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"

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

func (h Home) Path(elem ...string) string {
	return filepath.Join(append([]string{h.Root}, elem...)...)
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

// writeTemp writes data to a fsynced temp file beside path and returns its name.
func writeTemp(path string, data []byte, perm fs.FileMode) (name string, err error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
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

type notRegular struct {
	path string
	link bool
}

func (e notRegular) Error() string {
	if e.link {
		return e.path + " is a symbolic link, not a regular file; replace it with a regular file"
	}
	return e.path + " is not a regular file; replace it with a regular file"
}

func (notRegular) Is(target error) bool { return target == ErrNotRegular }

func (e notRegular) Unwrap() error {
	if e.link {
		return syscall.ELOOP
	}
	return nil
}

// OpenNoFollow opens the regular file at path without following a link or blocking on a fifo.
func OpenNoFollow(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, notRegular{path, true}
	}
	if err != nil {
		return nil, err
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, cmp.Or(err, error(notRegular{path, false}))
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

// NoTask is the refusal for a task ID with no task dir or task.yaml. Its step fits every verb;
// a verb with a truer one gives that instead.
type NoTask struct{ ID string }

func (n *NoTask) Error() string { return "no task " + n.ID + "; list the tasks with munsu ls" }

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
		f, err := os.OpenFile(h.Path("tasks", id), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
		if errors.Is(err, fs.ErrNotExist) {
			err = &NoTask{ID: id}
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

type Config struct {
	Defaults Defaults
	Labels   map[string]string
	MaxTasks int `yaml:"max_tasks"`
	// MaxLoad is the 1-minute load average per CPU over which start and spawn refuse; 0 is unset.
	MaxLoad  float64 `yaml:"max_load"`
	Plugins  PluginConfig
	Projects map[string]Project
	Prompts  []Prompt
}

// Prompt appends ~/.munsu/prompts/<File> to the prompt of each role in Roles, in every layout.
type Prompt struct {
	File  string
	Roles []string
}

type Defaults struct {
	Host, Worktree, Layout string
	Roles                  map[string]Role
}

// Role sets a layout role's harness, model and effort where the layout leaves them out.
type Role struct {
	Harness       Names  `yaml:",omitempty"`
	Model, Effort string `yaml:",omitempty"`
}

// Names decodes one name or a list of names.
type Names []string

func (n *Names) UnmarshalYAML(v *yaml.Node) error {
	if v.Kind == yaml.ScalarNode {
		*n = Names{v.Value}
		return nil
	}
	return v.Decode((*[]string)(n))
}

type PluginConfig struct {
	Enabled, Disabled []string
	Pins              map[string]Pin
}

// Pin holds the sha256 of a plugin's manifest and exec, and any quarantine cause.
// It detects a change to the plugin between enable and run; it is not a sandbox: whoever can
// write the plugin's dir can also rewrite its pin in config.yaml.
type Pin struct{ Manifest, Exec, Quarantine string }

type Project struct {
	Path, Base, Host, Worktree, Layout string
	CacheEnv                           []string `yaml:"cache_env"`
	Plugins                            []string
	DisabledPlugins                    []string                  `yaml:"disabled_plugins"`
	PluginKeys                         map[string]map[string]any `yaml:"plugin_keys"`
	Roles                              map[string]Role
}

// LoadConfig reads config.yaml; a missing or empty file is an empty config.
func LoadConfig(h Home) (*Config, error) {
	data, err := os.ReadFile(h.Path("config.yaml"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return ParseConfig(h, data)
}

// ErrBadConfig matches a config.yaml that was read but does not decode or holds a bad value.
var ErrBadConfig = errors.New("config.yaml does not decode or holds a bad value")

// ErrNextStep matches an error whose message already ends in its one next step, so a caller
// adds none.
var ErrNextStep = errors.New("the error names its next step")

type badConfig struct {
	error
	next bool
}

func (e badConfig) Is(target error) bool {
	return target == ErrBadConfig || e.next && target == ErrNextStep
}

// Place is where a type a YAML file decodes into sits in that file.
type Place struct {
	T     reflect.Type
	Where string
}

var configPlaces = []Place{
	{reflect.TypeFor[Config](), "at the top level"}, {reflect.TypeFor[Defaults](), "under defaults"},
	{reflect.TypeFor[Project](), "in a project"}, {reflect.TypeFor[Role](), "in a role"},
	{reflect.TypeFor[Prompt](), "in a prompts entry"}, {reflect.TypeFor[PluginConfig](), "under plugins"},
	{reflect.TypeFor[Pin](), "in a plugin pin"},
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

// ParseConfig decodes data as the content of h's config.yaml.
func ParseConfig(h Home, data []byte) (*Config, error) {
	c := &Config{}
	if err := DecodeYAML(data, c); err != nil && err != io.EOF {
		return nil, badConfig{fmt.Errorf("%s: %w", h.Path("config.yaml"), PlaceKeys(err, configPlaces)), false}
	}
	if c.MaxLoad < 0 || math.IsNaN(c.MaxLoad) || math.IsInf(c.MaxLoad, 0) {
		return nil, badConfig{fmt.Errorf("%s: max_load %g is not a number >= 0; set a load per CPU such as 2, or remove it", h.Path("config.yaml"), c.MaxLoad), true}
	}
	if c.MaxTasks == 0 {
		c.MaxTasks = 16
	}
	return c, nil
}

// HasProject refuses a project name that c does not hold; "" names the defaults.
func (c *Config) HasProject(name string) error {
	if _, ok := c.Projects[name]; name != "" && !ok {
		return fmt.Errorf("no project %q in config.yaml; list them with munsu config show", name)
	}
	return nil
}

// LockConfig flocks the home dir, which every config.yaml writer holds from its read to its
// write. It is a leaf lock: nothing else is locked while it is held.
func LockConfig(h Home) (*Lock, error) {
	if err := os.MkdirAll(h.Root, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(h.Root, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return &Lock{fds: []*os.File{f}}, nil
}

// ErrUpdateConfig matches an UpdateConfig failure to lock, read, decode or write config.yaml;
// a change error does not match.
var ErrUpdateConfig = errors.New("config.yaml not updated")

type updateConfig struct{ error }

func (updateConfig) Is(target error) bool { return target == ErrUpdateConfig }

func (e updateConfig) Unwrap() error { return e.error }

// UpdateConfig applies change to config.yaml as it is now, under LockConfig, and writes it
// through EditYAML when that changes it. A change error writes nothing and is returned as is.
func UpdateConfig(h Home, change func(*Config) error) (changed bool, err error) {
	l, err := LockConfig(h)
	if err != nil {
		return false, updateConfig{err}
	}
	defer l.Unlock()
	path := h.Path("config.yaml")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	var before, c *Config
	if err == nil {
		before, err = ParseConfig(h, data)
	}
	if err == nil {
		c, err = ParseConfig(h, data)
	}
	if err != nil {
		return false, updateConfig{err}
	}
	if err := change(c); err != nil {
		return false, err
	}
	out, err := EditYAML(data, before, c)
	if err == nil && !bytes.Equal(out, data) {
		changed, err = true, WriteFile(path, out, 0o600)
	}
	if err != nil {
		return false, updateConfig{err}
	}
	return changed, nil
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
