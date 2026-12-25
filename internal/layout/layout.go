package layout

import (
	"cmp"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sync"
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
	// ReviewOnDemand opens no review round on a hand-in: the hand-in waits unreviewed until
	// munsu review opens one, so a start runs no read role and needs no pass for one.
	ReviewOnDemand bool      `yaml:"review_on_demand,omitempty"`
	Children       *Children `yaml:",omitempty"`
	// Builtin is a layout Load read from the built-ins, not the user's layouts dir.
	Builtin bool `yaml:"-"`
}

type Role struct {
	Harness   config.Names `yaml:",omitempty"`
	Count     int          `yaml:"count"`
	Access    Access       `yaml:",omitempty"`
	HandIn    bool         `yaml:"hand_in,omitempty"`
	Prompt    string       `yaml:",omitempty"`
	ReportsTo string       `yaml:"reports_to,omitempty"`
	CanSpawn  []string     `yaml:"can_spawn,omitempty"`
	CanStart  bool         `yaml:"can_start,omitempty"`
	CanManage []Verb       `yaml:"can_manage,omitempty"`
	// CanPlan lets the role's one seat propose plans for its project and run those it proposed.
	CanPlan       bool     `yaml:"can_plan,omitempty"`
	Args          []string `yaml:",omitempty"`
	Model, Effort string   `yaml:",omitempty"`
	Worktree      string   `yaml:",omitempty"`
	ProjectConfig bool     `yaml:"project_config,omitempty"`
	// Headless runs each seat of the role with no pane: the watcher runs its harness's headless
	// mode once per generation and records its token usage. A read role's reply can give its
	// verdict; a hand-in writer, in a tree of its own, hands in only with munsu done.
	Headless bool `yaml:",omitempty"`

	HarnessFrom, ModelFrom, EffortFrom string `yaml:"-" json:"-"`
}

// NeedsIsolation reports whether a seat of r runs without the project's own agent config.
func (r Role) NeedsIsolation() bool {
	return r.Access == AccessRead || r.Access == AccessNone || r.Headless
}

func (r Role) Key(key string) (val, from string) {
	if key == "effort" {
		return r.Effort, r.EffortFrom
	}
	return r.Model, r.ModelFrom
}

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
	// MaxCostUSD and MaxTokens cap what a task's headless runs spent, in dollars and in input
	// plus output tokens: once a cap is reached no new review round opens. 0 is no cap.
	MaxCostUSD float64 `yaml:"max_cost_usd,omitempty"`
	MaxTokens  int64   `yaml:"max_tokens,omitempty"`
}

type Watch struct {
	SilentAfter   time.Duration `yaml:"silent_after,omitempty"`
	ReviewTimeout time.Duration `yaml:"review_timeout,omitempty"`
	// NoNudge turns off the reminder a seat gets when its turn ends while it owes a hand-in or
	// a verdict.
	NoNudge bool `yaml:"no_nudge,omitempty"`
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

func (l *Layout) MaxDepth() int { return cmp.Or(l.Limits.MaxDepth, DefaultMaxDepth) }

func (l *Layout) ChildMax() int { return cmp.Or(cmp.Or(l.Children, &Children{}).Max, DefaultChildMax) }

func (l *Layout) ChildDepth() int {
	return cmp.Or(cmp.Or(l.Children, &Children{}).Depth, DefaultChildDepth)
}

type Access string

const (
	AccessWrite Access = "write"
	AccessRead  Access = "read"
	AccessNone  Access = "none"
)

var Accesses = []Access{AccessWrite, AccessRead, AccessNone}

func (a Access) CheckHandin(seat string, h taskdir.Handin) error {
	switch {
	case len(h.Body) > taskdir.MaxBody:
		return fmt.Errorf("the body is over the %d KiB cap; shorten it, or write it to a file in your tree and name that path", taskdir.MaxBody>>10)
	case a == AccessRead && (h.Sha != "" || !slices.Contains(taskdir.Verdicts, taskdir.Verdict(h.Verdict))):
		return errors.New("a reader ends with munsu done PASS|FAIL|BLOCKED -m reasons")
	case a == AccessWrite && h.Verdict != "":
		return errors.New("a writer hands in with munsu done -m summary, without a verdict")
	case a != AccessRead && a != AccessWrite:
		return fmt.Errorf("seat %s has access %s, which refuses munsu done", seat, a)
	}
	return nil
}

const Solo = "solo"

const lead = taskdir.Lead

type lazyRegexp struct {
	pat string
	re  func() *regexp.Regexp
}

func (l *lazyRegexp) MatchString(s string) bool { return l.re().MatchString(s) }
func (l *lazyRegexp) String() string            { return l.pat }

var (
	roleRE   = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^` + taskdir.RolePattern + `$`) })
	TokenRE  = &lazyRegexp{pat: config.TokenPattern, re: sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(config.TokenPattern) })}
	reserved = []string{lead, "munsu"}
	verbs    = []Verb{VerbReview, VerbRestart, VerbStop}
)

type Verb string

const (
	VerbReview  Verb = "review"
	VerbRestart Verb = "restart"
	VerbStop    Verb = "stop"
)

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

// ParseNamed is Parse for the layout in file name: an absent name: takes the file name, and a
// different one is refused.
func ParseNamed(name string, data []byte) (*Layout, error) {
	l, err := Parse(data)
	if err != nil {
		return nil, err
	}
	if l.Name == "" {
		l.Name = name
	} else if l.Name != name {
		return nil, NameMismatch{name, l.Name}
	}
	return l, nil
}

// NameMismatch is the file File.yaml whose name: is Name, not File. Its text already gives the step.
type NameMismatch struct{ File, Name string }

func (e NameMismatch) Error() string {
	return fmt.Sprintf("file %s.yaml names %q; set name: %s in it", e.File, e.Name, e.File)
}

func Load(name, userDir string) (*Layout, error) {
	data, isBuiltin, err := Source(name, userDir)
	if err != nil {
		return nil, err
	}
	l, err := ParseNamed(name, data)
	if err != nil && isBuiltin {
		return nil, fmt.Errorf("built-in layout %s: %w", name, err)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(userDir, name+".yaml"), err)
	}
	l.Builtin = isBuiltin
	return l, nil
}

var (
	Layouts = asset.Kind{Builtin: builtin, Dir: "builtin/layouts", Ext: ".yaml", Read: os.ReadFile}
	prompts = asset.Kind{Builtin: builtin, Dir: "builtin/prompts", Read: os.ReadFile}
)

func Source(name, userDir string) (data []byte, isBuiltin bool, err error) {
	data, isBuiltin, err = Layouts.Load(userDir, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, &refusal.Refusal{Why: fmt.Sprintf("no layout %q in %s/ or the built-in layouts", name, userDir), Step: "list them with munsu layout list", Cause: ErrNoLayout}
	}
	return data, isBuiltin, err
}

func Prompt(file, userDir string) ([]byte, error) {
	data, _, err := prompts.Load(userDir, file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, &refusal.Refusal{Why: fmt.Sprintf("no prompt %q in %s/ or the built-in prompts", file, userDir), Step: "add it there, or set the role's prompt to one that exists"}
	}
	return data, err
}

var ErrNoLayout = errors.New("no such layout")

// Isolates and Takes both hold for a harness that does not load, whose load error the caller
// reports instead.
type Facts interface {
	Isolates(harness string) bool
	Takes(harness, key string) bool
	Headless(harness string) bool
}

func (l *Layout) Validate(f Facts) error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	var handIn, writers, readers, planners int
	for _, name := range l.roleNames() {
		r := l.Roles[name]
		if !roleRE().MatchString(name) {
			bad("role %q: name must match %s", name, roleRE())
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
		case AccessWrite:
			writers++
		case AccessRead:
			readers++
			if r.ReportsTo != "" || len(r.CanSpawn) > 0 {
				bad("role %s: a read role takes no reports_to or can_spawn", name)
			}
			if r.Worktree != "" && !worktree.CapsOf(r.Worktree).AtSeat {
				bad("role %s: a read role uses only clone or git-worktree, a tree of its own at its round's sha, not %s", name, r.Worktree)
			}
		case AccessNone:
		default:
			bad("role %s: access must be write, read or none, not %q", name, r.Access)
		}
		if r.ProjectConfig && r.Access != AccessWrite {
			bad("role %s: project_config needs access write", name)
		}
		switch {
		case !r.Headless || r.Access == AccessRead:
		case r.Access != AccessWrite || !r.HandIn:
			bad("role %s: headless needs access read, or access write with hand_in", name)
		case !worktree.CapsOf(r.Worktree).AtSeat:
			bad("role %s: a headless writer sets worktree clone or git-worktree, a tree of its own", name)
		case r.ProjectConfig || len(r.CanSpawn) > 0:
			bad("role %s: a headless writer takes no project_config or can_spawn", name)
		}
		for _, h := range r.Harness {
			if r.Headless && !f.Headless(h) {
				bad("role %s: harness %s has no headless block, which headless needs", name, h)
			}
		}
		if r.ReportsTo != "" && r.ReportsTo != lead {
			if t, ok := l.Roles[r.ReportsTo]; !ok {
				bad("role %s: reports_to %s is neither lead nor a role", name, r.ReportsTo)
			} else if t.Access == AccessRead && (r.Access == AccessWrite || r.Access == AccessNone) {
				bad("role %s: reports_to %s is a read role; a read role takes no reports", name, r.ReportsTo)
			} else if t.Headless {
				bad("role %s: reports_to %s is a headless role, which reads no mail while it runs", name, r.ReportsTo)
			}
		}
		for _, s := range r.CanSpawn {
			if t, ok := l.Roles[s]; !ok {
				bad("role %s: can_spawn %s is not a role", name, s)
			} else if t.Access == AccessRead || t.HandIn {
				bad("role %s: can_spawn names %s, a read or hand-in role", name, s)
			}
		}
		if r.HandIn {
			handIn++
			if r.Count != 1 || r.Access != AccessWrite {
				bad("role %s: the hand-in role needs count 1 and access write", name)
			}
		}
		// An unattended writer, as a reader, runs without the project's own agent config.
		needs := "access " + string(r.Access)
		if r.Headless && r.Access == AccessWrite {
			needs = "a headless writer"
		}
		for _, h := range r.Harness {
			if r.NeedsIsolation() && !f.Isolates(h) {
				if r.HarnessFrom == "" {
					bad("role %s: harness %s cannot isolate, which %s needs", name, h, needs)
				} else {
					errs = append(errs, &refusal.Refusal{Why: fmt.Sprintf("role %s: harness %s, from %s in config.yaml, cannot isolate, which %s needs", name, h, r.HarnessFrom, needs), Step: "drop it there or pick a harness that isolates"})
				}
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
		if l.Standing && r.Access != AccessNone {
			bad("role %s: a standing layout uses only access none", name)
		}
		if !l.Standing && (r.CanStart || len(r.CanManage) > 0) {
			bad("role %s: can_start and can_manage appear only in a standing layout", name)
		}
		if r.CanPlan && (!l.Standing || r.Count != 1 || r.CanStart) {
			bad("role %s: can_plan needs a standing layout, count 1 and no can_start", name)
		}
		if r.CanPlan {
			if planners++; planners == 2 {
				bad("role %s: a second can_plan role; a layout has one planning seat", name)
			}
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
	if l.ReviewOnDemand && handIn != 1 {
		bad("review_on_demand needs a layout with a hand_in role")
	}
	if l.Council && readers == 0 {
		bad("a council needs a read role; give a role access: read")
	}
	if l.Limits.MaxSeats < 0 || l.Limits.MaxDepth < 0 {
		bad("max_seats and max_depth must not be negative")
	}
	if c := l.Limits.MaxCostUSD; c < 0 || math.IsNaN(c) || math.IsInf(c, 0) || l.Limits.MaxTokens < 0 {
		bad("max_cost_usd and max_tokens must be finite and not negative; 0 or leaving one out is no cap")
	}
	if l.Watch.SilentAfter < 0 || l.Watch.ReviewTimeout < 0 {
		bad("watch silent_after and review_timeout must not be negative; 0 or leaving one out takes the default")
	}
	if l.Children != nil && (l.Children.Max < 0 || l.Children.Depth < 0) {
		bad("children max and depth must not be negative; 0 or leaving one out takes the default")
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
	case l.Roles[fr].Access == AccessRead && tr != lead:
		return false, from + " is a reader; readers reach only lead"
	case l.Roles[tr].Access == AccessRead:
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

func (l *Layout) SeatRole(seat string) (string, error) {
	if seat == lead {
		return lead, nil
	}
	if n, ok := taskdir.ParseName(seat); ok {
		if r, ok := l.Roles[n.Role]; ok && (r.Access == AccessRead) == (n.Round > 0) {
			return n.Role, nil
		}
	}
	return "", fmt.Errorf("%s is not a seat of layout %s", seat, l.Name)
}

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

// Profile is l with every write role run as profile name of config.yaml: its harness, and its
// model and effort, which replace the role's own even when the profile sets none. Read roles keep
// theirs, so a step does not choose who reviews it. A write role with args of its own is
// refused: they were written for the layout's harness and may hold limits, so they are neither
// passed to another harness nor dropped.
func (l *Layout) Profile(name string, p config.Profile) (*Layout, error) {
	applied := *l
	applied.Roles = maps.Clone(l.Roles)
	for _, rn := range l.roleNames() {
		r := applied.Roles[rn]
		if r.Access != AccessWrite {
			continue
		}
		if len(r.Args) > 0 {
			return nil, &refusal.Refusal{Why: fmt.Sprintf("profile %s cannot run role %s of layout %s, which sets args %q", name, rn, l.Name, r.Args), Step: "name a layout whose write roles set no args, or drop the profile"}
		}
		from := "profiles." + name
		r.Harness, r.Model, r.Effort = config.Names{p.Harness}, p.Model, p.Effort
		r.HarnessFrom, r.ModelFrom, r.EffortFrom = from, from, from
		applied.Roles[rn] = r
	}
	return &applied, nil
}

// Plans reports whether a role of l has can_plan.
func (l *Layout) Plans() bool {
	for _, r := range l.Roles {
		if r.CanPlan {
			return true
		}
	}
	return false
}

func (l *Layout) Slots() int {
	n := 0
	for _, r := range l.Roles {
		n += r.Count
	}
	return n
}

// The hand-in seat comes first, since a worker's branch forks from its branch.
func (l *Layout) Seats() []string {
	var s []string
	for _, handIn := range []bool{true, false} {
		for _, name := range l.roleNames() {
			r := l.Roles[name]
			if r.Access == AccessRead || r.HandIn != handIn {
				continue
			}
			for i := 1; i <= r.Count; i++ {
				s = append(s, taskdir.Name{Role: name, Index: i}.String())
			}
		}
	}
	return s
}

// Starts is whether a start of l runs role name, and so needs a live pass for it: every role but
// a read role of a review_on_demand layout, which only munsu review runs.
func (l *Layout) Starts(name string) bool {
	return !l.ReviewOnDemand || l.Roles[name].Access != AccessRead
}

func (l *Layout) roleNames() []string { return slices.Sorted(maps.Keys(l.Roles)) }
