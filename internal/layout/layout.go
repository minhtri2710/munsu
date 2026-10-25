package layout

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

//go:embed builtin
var builtin embed.FS

type Layout struct {
	Name     string          `yaml:",omitempty"`
	Standing bool            `yaml:",omitempty"`
	Roles    map[string]Role `yaml:",omitempty"`
	Limits   Limits          `yaml:",omitempty"`
	Watch    Watch           `yaml:",omitempty"`
	Council  *Council        `yaml:",omitempty"`
	Children *Children       `yaml:",omitempty"`
}

type Role struct {
	Harness       store.Names `yaml:",omitempty"`
	Count         int         `yaml:",omitempty"`
	Access        string      `yaml:",omitempty"`
	HandIn        bool        `yaml:"hand_in,omitempty"`
	Prompt        string      `yaml:",omitempty"`
	ReportsTo     string      `yaml:"reports_to,omitempty"`
	CanSpawn      []string    `yaml:"can_spawn,omitempty"`
	CanStart      bool        `yaml:"can_start,omitempty"`
	CanManage     []string    `yaml:"can_manage,omitempty"`
	Args          []string    `yaml:",omitempty"`
	Model, Effort string      `yaml:",omitempty"`
	Worktree      string      `yaml:",omitempty"`
	ProjectConfig bool        `yaml:"project_config,omitempty"`
	Fence         string      `yaml:",omitempty"`
	// ModelFrom and EffortFrom name the config.yaml key Apply took Model or Effort from; empty
	// when the layout set it.
	ModelFrom, EffortFrom string `yaml:"-" json:"-"`
}

// KeyMissing is the refusal for r's model or effort (key) on harness h, which has no key for
// it, naming where the value is set: the config.yaml key Apply took it from, else the layout.
func (r Role) KeyMissing(layout, role, h, key string) string {
	val, from := r.Model, r.ModelFrom
	if key == "effort" {
		val, from = r.Effort, r.EffortFrom
	}
	if from == "" {
		return fmt.Sprintf("role %s: harness %s has no %s key, and layout %s sets %s %q; drop %s there or pick a harness that has one", role, h, key, layout, key, val, key)
	}
	return fmt.Sprintf("role %s: harness %s has no %s key, and %s %q comes from %s in config.yaml; drop it there or pick a harness that has one", role, h, key, key, val, from)
}

type Limits struct {
	MaxSeats int `yaml:"max_seats,omitempty"`
	MaxDepth int `yaml:"max_depth,omitempty"`
}

type Watch struct {
	SilentAfter   time.Duration `yaml:"silent_after,omitempty"`
	ReviewTimeout time.Duration `yaml:"review_timeout,omitempty"`
}

type Council struct {
	Mode string `yaml:",omitempty"`
}

type Children struct {
	Layouts, Projects []string `yaml:",omitempty"`
	Max, Depth        int      `yaml:",omitempty"`
}

const (
	lead = "lead"
	// Chair is the reserved role of a synthesis council's chair.
	Chair = "chair"
)

var (
	roleRE = regexp.MustCompile(`^[a-z][a-z0-9]{0,15}$`)
	// SeatRE is the form of a seat name: <role>-<n>, with .r<n> for a reader.
	SeatRE = regexp.MustCompile(`^([a-z][a-z0-9]{0,15})-[1-9][0-9]*(\.r[1-9][0-9]*)?$`)
	// TokenRE is the form of a role's model or effort.
	TokenRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@\[\]-]{0,63}$`)
	reserved = []string{lead, "munsu", Chair}
	verbs    = []string{"review", "restart", "stop"}
)

func Parse(data []byte) (*Layout, error) {
	l := &Layout{}
	if err := store.DecodeYAML(data, l); err != nil {
		return nil, err
	}
	if l.Watch.ReviewTimeout == 0 {
		l.Watch.ReviewTimeout = 45 * time.Minute
	}
	return l, nil
}

// Load reads <userDir>/<name>.yaml, or the built-in layout of that name.
func Load(name, userDir string) (*Layout, error) {
	data, _, err := Source(name, userDir)
	if err != nil {
		return nil, err
	}
	l, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("layout %s: %w", name, err)
	}
	return l, nil
}

// Source reads layout name's bytes from userDir, or the built-in ones, and reports whether
// they are built-in.
func Source(name, userDir string) (data []byte, isBuiltin bool, err error) {
	data, err = asset(userDir, "layouts", name+".yaml")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, noLayout{name, userDir}
	}
	_, uerr := os.Lstat(filepath.Join(userDir, name+".yaml"))
	return data, uerr != nil, err
}

// Prompt reads a role's prompt file from userDir, or the built-in one.
func Prompt(file, userDir string) ([]byte, error) {
	data, err := asset(userDir, "prompts", file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("no prompt %q in %s/ or the built-in prompts; add it there, or set the role's prompt to one that exists", file, userDir)
	}
	return data, err
}

// asset reads a plain file name from userDir, or the built-in one. A name that is not plain
// is never looked up and reads as missing.
func asset(userDir, kind, file string) ([]byte, error) {
	if file != filepath.Base(file) || strings.HasPrefix(file, ".") {
		return nil, fs.ErrNotExist
	}
	data, err := os.ReadFile(filepath.Join(userDir, file))
	if !errors.Is(err, fs.ErrNotExist) {
		return data, err
	}
	return builtin.ReadFile("builtin/" + kind + "/" + file)
}

// ErrNoLayout matches the error for a layout in neither the user dir nor the built-ins.
var ErrNoLayout = errors.New("no such layout")

type noLayout struct{ name, dir string }

func (e noLayout) Error() string {
	return fmt.Sprintf("no layout %q in %s/ or the built-in layouts; list them with munsu layout list", e.name, e.dir)
}

func (noLayout) Is(target error) bool { return target == ErrNoLayout }

// Facts are the harness and provider facts validation needs; the caller supplies them.
type Facts interface {
	Verified(harness string) bool
	Isolates(harness string) bool
	Takes(harness, key string) bool
}

// Validate applies §4 Validation and reports every violation.
func (l *Layout) Validate(f Facts) error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	var handIn, writers, readers int
	for _, name := range l.roleNames() {
		r := l.Roles[name]
		if !roleRE.MatchString(name) {
			bad("role %q: name must match %s", name, roleRE)
		}
		if slices.Contains(reserved, name) {
			bad("role %q: name is reserved", name)
		}
		if r.Count < 1 {
			bad("role %s: count must be at least 1", name)
		}
		if slices.Contains(r.Harness, "") {
			bad("role %s: harness names an empty adapter", name)
		}
		switch r.Access {
		case "write":
			writers++
		case "read":
			readers++
			if r.ReportsTo != "" || len(r.CanSpawn) > 0 {
				bad("role %s: a read role takes no reports_to or can_spawn", name)
			}
			if r.Worktree != "" && r.Worktree != "clone" && r.Worktree != "git-worktree" {
				bad("role %s: a read role uses only clone or git-worktree, not %s", name, r.Worktree)
			}
		case "none":
		default:
			bad("role %s: access must be write, read or none, not %q", name, r.Access)
		}
		if r.ProjectConfig && r.Access != "write" {
			bad("role %s: project_config needs access write", name)
		}
		if _, ok := l.Roles[r.ReportsTo]; r.ReportsTo != "" && r.ReportsTo != lead && !ok {
			bad("role %s: reports_to %s is neither lead nor a role", name, r.ReportsTo)
		}
		for _, s := range r.CanSpawn {
			if t, ok := l.Roles[s]; !ok {
				bad("role %s: can_spawn %s is not a role", name, s)
			} else if t.Access == "read" || t.HandIn {
				bad("role %s: can_spawn names %s, a read or hand-in role", name, s)
			}
		}
		if r.HandIn {
			handIn++
			if r.Count != 1 || r.Access != "write" {
				bad("role %s: the hand-in role needs count 1 and access write", name)
			}
		}
		for _, h := range r.Harness {
			if !f.Verified(h) {
				bad("role %s: harness %s has no live pass; run munsu harness verify %s", name, h, h)
			}
			if (r.Access == "read" || r.Access == "none") && !f.Isolates(h) {
				bad("role %s: harness %s cannot isolate, which access %s needs", name, h, r.Access)
			}
		}
		for _, o := range [][2]string{{"model", r.Model}, {"effort", r.Effort}} {
			if o[1] != "" && !TokenRE.MatchString(o[1]) {
				bad("role %s: %s %q must match %s", name, o[0], o[1], TokenRE)
			}
			for _, h := range r.Harness {
				if o[1] == "" || f.Takes(h, o[0]) {
					continue
				}
				bad("%s", r.KeyMissing(l.Name, name, h, o[0]))
			}
		}
		if l.cycles(name) {
			bad("role %s: reports_to forms a cycle", name)
		}
		if l.Standing && r.Access != "none" {
			bad("role %s: a standing layout uses only access none", name)
		}
		if !l.Standing && (r.CanStart || len(r.CanManage) > 0) {
			bad("role %s: can_start and can_manage appear only in a standing layout", name)
		}
		if len(r.CanManage) > 0 && !r.CanStart {
			bad("role %s: can_manage needs can_start", name)
		}
		for _, v := range r.CanManage {
			if !slices.Contains(verbs, v) {
				bad("role %s: can_manage holds only review, restart and stop, not %s", name, v)
			}
		}
	}
	if handIn > 1 {
		bad("%d hand_in roles; at most one", handIn)
	}
	if writers > 0 && (handIn != 1 || readers == 0) {
		bad("a layout with a write role needs exactly one hand_in role and at least one read role")
	}
	if l.Council != nil && writers > 0 {
		bad("council needs a layout with no write role")
	}
	if l.Council != nil && l.Council.Mode != "vote" && l.Council.Mode != "synthesis" {
		bad("council mode must be vote or synthesis, not %q", l.Council.Mode)
	}
	if l.Limits.MaxSeats < 0 || l.Limits.MaxDepth < 0 {
		bad("max_seats and max_depth must not be negative")
	}
	if l.Limits.MaxSeats > 0 && l.Slots() > l.Limits.MaxSeats {
		bad("%d seats do not fit in max_seats %d", l.Slots(), l.Limits.MaxSeats)
	}
	if l.Children != nil && !l.Standing {
		bad("children appears only in a standing layout")
	}
	return errors.Join(errs...)
}

func (l *Layout) cycles(start string) bool {
	seen := map[string]bool{}
	for name := start; ; {
		r, ok := l.Roles[name]
		if !ok {
			return false
		}
		if seen[name] {
			return true
		}
		seen[name] = true
		name = r.ReportsTo
	}
}

// Route says whether seat from may send to seat to, and why (§4 Routing).
func (l *Layout) Route(from, to string) (bool, string) {
	fr, err := l.SeatRole(from)
	if err != nil {
		return false, err.Error()
	}
	tr, err := l.SeatRole(to)
	if err != nil {
		return false, err.Error()
	}
	switch {
	case fr == lead:
		return true, "lead reaches every seat"
	case l.Roles[fr].Access == "read" && tr != lead:
		return false, from + " is a reader; readers reach only lead"
	case l.Roles[tr].Access == "read":
		return false, to + " is a reader; only lead reaches it"
	case l.parent(fr) == tr:
		return true, fr + " reports to " + tr
	case l.parent(tr) == fr:
		return true, tr + " reports to " + fr
	}
	return false, "no reports_to edge between " + fr + " and " + tr
}

func (l *Layout) parent(role string) string {
	if p := l.Roles[role].ReportsTo; p != "" {
		return p
	}
	return lead
}

// SeatRole maps lead, <role>-<i> (writer and none seats) or <role>-<i>.r<n> (readers) to its role.
func (l *Layout) SeatRole(seat string) (string, error) {
	if seat == lead {
		return lead, nil
	}
	m := SeatRE.FindStringSubmatch(seat)
	if m != nil {
		if r, ok := l.Roles[m[1]]; ok && (r.Access == "read") == (m[2] != "") {
			return m[1], nil
		}
	}
	return "", fmt.Errorf("%s is not a seat of layout %s", seat, l.Name)
}

// AddChair adds a synthesis council's chair as a read role on the first harness of the first
// read role, or none when that role has none, with chair.md. Validation runs before it, so the
// reserved name stays refused.
func (l *Layout) AddChair() {
	if l.Council == nil || l.Council.Mode != "synthesis" {
		return
	}
	for _, name := range l.roleNames() {
		if r := l.Roles[name]; r.Access == "read" {
			l.Roles[Chair] = Role{Harness: slices.Clone(r.Harness[:min(1, len(r.Harness))]), Count: 1, Access: "read", Prompt: "chair.md"}
			return
		}
	}
}

// Apply fills each role's harness, model and effort that the layout leaves out from the
// project's roles in c, then the defaults' roles (§4 Resolution).
func (l *Layout) Apply(c *store.Config, project string) {
	for name, r := range l.Roles {
		for _, o := range []struct {
			role store.Role
			key  string
		}{{c.Projects[project].Roles[name], "projects." + project + ".roles." + name}, {c.Defaults.Roles[name], "defaults.roles." + name}} {
			if len(r.Harness) == 0 {
				r.Harness = slices.Clone(o.role.Harness)
			}
			if r.Model == "" && o.role.Model != "" {
				r.Model, r.ModelFrom = o.role.Model, o.key
			}
			if r.Effort == "" && o.role.Effort != "" {
				r.Effort, r.EffortFrom = o.role.Effort, o.key
			}
		}
		l.Roles[name] = r
	}
}

// ChairSeat is the chair's seat once AddChair has run, or "".
func (l *Layout) ChairSeat() string {
	if _, ok := l.Roles[Chair]; ok {
		return Chair + "-1.r1"
	}
	return ""
}

// Slots counts the layout's own seats against max_seats: every role's count, plus a chair.
// AddChair's in-memory chair role is the same chair, so it is not counted again.
func (l *Layout) Slots() int {
	n := 0
	for name, r := range l.Roles {
		if name != Chair {
			n += r.Count
		}
	}
	if l.Council != nil && l.Council.Mode == "synthesis" {
		n++
	}
	return n
}

// Seats lists the seats start spawns: every writer and access none seat, <role>-<i> from 1.
// The hand-in seat comes first, since a worker's branch forks from its branch.
func (l *Layout) Seats() []string {
	var s []string
	for _, handIn := range []bool{true, false} {
		for _, name := range l.roleNames() {
			r := l.Roles[name]
			if r.Access == "read" || r.HandIn != handIn {
				continue
			}
			for i := 1; i <= r.Count; i++ {
				s = append(s, fmt.Sprintf("%s-%d", name, i))
			}
		}
	}
	return s
}

func (l *Layout) roleNames() []string { return slices.Sorted(maps.Keys(l.Roles)) }

// List lists the built-in and user layouts, sorted.
func List(userDir string) []string {
	ents, _ := fs.ReadDir(builtin, "builtin/layouts")
	user, _ := os.ReadDir(userDir)
	var out []string
	for _, d := range append(ents, user...) {
		if n, ok := strings.CutSuffix(d.Name(), ".yaml"); ok && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}
