package layout

import (
	"cmp"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"time"

	"github.com/minhtri2710/munsu/internal/asset"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
)

//go:embed builtin
var builtin embed.FS

type Layout struct {
	Name     string          `yaml:",omitempty"`
	Standing bool            `yaml:",omitempty"`
	Roles    map[string]Role `yaml:",omitempty"`
	Limits   Limits          `yaml:",omitempty"`
	Watch    Watch           `yaml:",omitempty"`
	Council  bool            `yaml:",omitempty"`
	Children *Children       `yaml:",omitempty"`
}

type Role struct {
	Harness       config.Names `yaml:",omitempty"`
	Count         int          `yaml:",omitempty"`
	Access        string       `yaml:",omitempty"`
	HandIn        bool         `yaml:"hand_in,omitempty"`
	Prompt        string       `yaml:",omitempty"`
	ReportsTo     string       `yaml:"reports_to,omitempty"`
	CanSpawn      []string     `yaml:"can_spawn,omitempty"`
	CanStart      bool         `yaml:"can_start,omitempty"`
	CanManage     []Verb       `yaml:"can_manage,omitempty"`
	Args          []string     `yaml:",omitempty"`
	Model, Effort string       `yaml:",omitempty"`
	Worktree      string       `yaml:",omitempty"`
	ProjectConfig bool         `yaml:"project_config,omitempty"`
	// HarnessFrom, ModelFrom and EffortFrom name the config.yaml key Apply took Harness, Model or
	// Effort from; empty when the layout set it.
	HarnessFrom, ModelFrom, EffortFrom string `yaml:"-" json:"-"`
}

// Key is r's model or effort (key) and the config.yaml key Apply took it from.
func (r Role) Key(key string) (val, from string) {
	if key == "effort" {
		return r.Effort, r.EffortFrom
	}
	return r.Model, r.ModelFrom
}

// KeyMissing is the refusal for r's model or effort (key) on harness h, which has no key for
// it, naming where the value is set: the config.yaml key Apply took it from, else the layout.
func (r Role) KeyMissing(layout, role, h, key string) string {
	val, from := r.Key(key)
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

type Children struct {
	Layouts, Projects []string `yaml:",omitempty"`
	Max, Depth        int      `yaml:",omitempty"`
}

// The defaults of the keys a layout leaves out. Parse fills the watch keys; the others stay
// zero, which marks them unset, and are read through MaxDepth, ChildMax and ChildDepth.
const (
	DefaultSilentAfter   = 20 * time.Minute
	DefaultReviewTimeout = 45 * time.Minute
	DefaultMaxDepth      = 1
	DefaultChildMax      = 4
	DefaultChildDepth    = 1
)

// MaxDepth is limits.max_depth, how deep spawned seats may spawn.
func (l *Layout) MaxDepth() int { return cmp.Or(l.Limits.MaxDepth, DefaultMaxDepth) }

// ChildMax is children.max, how many live descendants a standing task may have.
func (l *Layout) ChildMax() int { return cmp.Or(cmp.Or(l.Children, &Children{}).Max, DefaultChildMax) }

// ChildDepth is children.depth, how deep a standing task's children may start their own.
func (l *Layout) ChildDepth() int {
	return cmp.Or(cmp.Or(l.Children, &Children{}).Depth, DefaultChildDepth)
}

// Accesses are a role's access values.
var Accesses = []string{"write", "read", "none"}

// Solo is the built-in layout init sets and layout new copies when none is named.
const Solo = "solo"

const lead = taskdir.Lead

var (
	roleRE = regexp.MustCompile(`^` + taskdir.RolePattern + `$`)
	// TokenRE is the form of a role's model or effort.
	TokenRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@\[\]-]{0,63}$`)
	reserved = []string{lead, "munsu"}
	verbs    = []Verb{VerbReview, VerbRestart, VerbStop}
)

// Verb is what a role's can_manage grants over a descendant.
type Verb string

const (
	VerbReview  Verb = "review"
	VerbRestart Verb = "restart"
	VerbStop    Verb = "stop"
)

// places are where the types a layout file decodes into sit in it.
var places = []store.Place{{T: reflect.TypeFor[Layout](), Where: "at the top level"}, {T: reflect.TypeFor[Role](), Where: "in a role"},
	{T: reflect.TypeFor[Limits](), Where: "under limits"}, {T: reflect.TypeFor[Watch](), Where: "under watch"},
	{T: reflect.TypeFor[Children](), Where: "under children"}}

func Parse(data []byte) (*Layout, error) {
	l := &Layout{}
	if err := store.DecodeYAML(data, l); err != nil {
		return nil, store.PlaceKeys(err, places)
	}
	l.Watch.SilentAfter = cmp.Or(l.Watch.SilentAfter, DefaultSilentAfter)
	l.Watch.ReviewTimeout = cmp.Or(l.Watch.ReviewTimeout, DefaultReviewTimeout)
	return l, nil
}

// Load reads <userDir>/<name>.yaml, or the built-in layout of that name.
func Load(name, userDir string) (*Layout, error) {
	data, isBuiltin, err := Source(name, userDir)
	if err != nil {
		return nil, err
	}
	l, err := Parse(data)
	if err != nil && isBuiltin {
		return nil, fmt.Errorf("built-in layout %s: %w", name, err)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(userDir, name+".yaml"), err)
	}
	return l, nil
}

var (
	// Layouts are the layout files: <name>.yaml in the user dir, else built in.
	Layouts = asset.Kind{Builtin: builtin, Dir: "builtin/layouts", Ext: ".yaml", Read: os.ReadFile}
	// prompts are the role prompt files, which sit beside the layouts in the user dir.
	prompts = asset.Kind{Builtin: builtin, Dir: "builtin/prompts", Read: os.ReadFile}
)

// Source reads layout name's bytes from userDir, or the built-in ones, and reports whether
// they are built-in.
func Source(name, userDir string) (data []byte, isBuiltin bool, err error) {
	data, isBuiltin, err = Layouts.Load(userDir, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, &refusal.Refusal{Why: fmt.Sprintf("no layout %q in %s/ or the built-in layouts", name, userDir), Step: "list them with munsu layout list", Cause: ErrNoLayout}
	}
	return data, isBuiltin, err
}

// Prompt reads a role's prompt file from userDir, or the built-in one.
func Prompt(file, userDir string) ([]byte, error) {
	data, _, err := prompts.Load(userDir, file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, &refusal.Refusal{Why: fmt.Sprintf("no prompt %q in %s/ or the built-in prompts", file, userDir), Step: "add it there, or set the role's prompt to one that exists"}
	}
	return data, err
}

// ErrNoLayout matches the error for a layout in neither the user dir nor the built-ins.
var ErrNoLayout = errors.New("no such layout")

// Facts are the harness and provider facts validation needs; the caller supplies them. Both
// hold for a harness that does not load, whose load error the caller reports instead.
type Facts interface {
	Isolates(harness string) bool
	Takes(harness, key string) bool
}

// Validate reports every violation.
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
			if r.Worktree != "" && r.Worktree != worktree.Clone && r.Worktree != worktree.GitWorktree {
				bad("role %s: a read role uses only clone or git-worktree, not %s", name, r.Worktree)
			}
		case "none":
		default:
			bad("role %s: access must be write, read or none, not %q", name, r.Access)
		}
		if r.ProjectConfig && r.Access != "write" {
			bad("role %s: project_config needs access write", name)
		}
		if r.ReportsTo != "" && r.ReportsTo != lead {
			if t, ok := l.Roles[r.ReportsTo]; !ok {
				bad("role %s: reports_to %s is neither lead nor a role", name, r.ReportsTo)
			} else if t.Access == "read" && (r.Access == "write" || r.Access == "none") {
				bad("role %s: reports_to %s is a read role; a read role takes no reports", name, r.ReportsTo)
			}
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
	if l.Council && writers > 0 {
		bad("council needs a layout with no write role")
	}
	if l.Council && readers == 0 {
		bad("a council needs a read role; give a role access: read")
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
	for name := start; name != "" && name != lead; {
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
	return false
}

// Route says whether seat from may send to seat to, and why.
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

// Up is the seat that seat reports to, as munsu send names it: lead, or the first seat of its
// reports_to role, which count keeps and no stop retires.
func (l *Layout) Up(seat string) string {
	role, _ := l.SeatRole(seat)
	if p := l.parent(role); p != lead {
		return p + "-1"
	}
	return lead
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
	if n, ok := taskdir.ParseName(seat); ok {
		if r, ok := l.Roles[n.Role]; ok && (r.Access == "read") == (n.Round > 0) {
			return n.Role, nil
		}
	}
	return "", fmt.Errorf("%s is not a seat of layout %s", seat, l.Name)
}

// Apply returns a copy of l with each role's harness, model and effort that the layout leaves
// out filled from the project's roles in c, then the defaults' roles.
func (l *Layout) Apply(c *config.Config, project string) *Layout {
	applied := *l
	applied.Roles = maps.Clone(l.Roles)
	for name, r := range applied.Roles {
		for _, o := range []struct {
			role config.Role
			key  string
		}{{c.Projects[project].Roles[name], config.ProjectRoles(project) + "." + name}, {c.Defaults.Roles[name], config.DefaultRoles + "." + name}} {
			if len(r.Harness) == 0 && len(o.role.Harness) > 0 {
				r.Harness, r.HarnessFrom = slices.Clone(o.role.Harness), o.key
			}
			if r.Model == "" && o.role.Model != "" {
				r.Model, r.ModelFrom = o.role.Model, o.key
			}
			if r.Effort == "" && o.role.Effort != "" {
				r.Effort, r.EffortFrom = o.role.Effort, o.key
			}
		}
		applied.Roles[name] = r
	}
	return &applied
}

// Slots counts the layout's own seats against max_seats: every role's count.
func (l *Layout) Slots() int {
	n := 0
	for _, r := range l.Roles {
		n += r.Count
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
				s = append(s, taskdir.Name{Role: name, Index: i}.String())
			}
		}
	}
	return s
}

func (l *Layout) roleNames() []string { return slices.Sorted(maps.Keys(l.Roles)) }
