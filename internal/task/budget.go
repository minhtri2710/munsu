package task

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"go.yaml.in/yaml/v3"
)

// ErrBudget means admission refused before a chargeable effect. A queue waits
// on this rather than recording a failed launch or consuming a retry.
var ErrBudget = errors.New("budget refused admission")

// ErrRoundBudget only marks a refusal before a round or its readers change
// anything. A generation mismatch after AppendRounds must never undo a claim.
var ErrRoundBudget = errors.New("budget refused before opening round")

func beforeRound(err error) error {
	if errors.Is(err, ErrBudget) {
		return fmt.Errorf("%w: %w", ErrRoundBudget, err)
	}
	return err
}

// BudgetWait is a pre-effect refusal. Neither time nor a config edit
// authorizes a launch; they only let the watcher try admission again.
type BudgetWait struct {
	Reason  string    `yaml:"reason"`
	RetryAt time.Time `yaml:"retry_at"`
	// Config is the digest of the settings the refusing admission read (configDigest).
	Config string `yaml:"config"`
}

// configDigest names by content the settings an admission reads: budgets, defaults and projects.
// It never reads the whole config, whose plugin pins a quarantine writes in place. A reload
// replaces e.Config, and yaml sorts map keys, so equal settings give one digest.
func configDigest(e Env) string {
	var read struct {
		Budgets  config.Budgets
		Defaults config.Defaults
		Projects map[string]config.Project
	}
	if c := e.Config; c != nil {
		read.Budgets, read.Defaults, read.Projects = c.Budgets, c.Defaults, c.Projects
	}
	// Marshal cannot fail: a loaded config holds only plain fields and values the decoder made.
	data, _ := yaml.Marshal(read)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (w *BudgetWait) String() string {
	return w.Reason + "; retry after " + w.RetryAt.Format(time.RFC3339) + " or once config.yaml's budgets, defaults or projects change"
}

func (w *BudgetWait) Waiting(e Env) bool {
	return w != nil && time.Now().Before(w.RetryAt) && configDigest(e) == w.Config
}

// BudgetTimer times an admission with e, whose wait holds for e's config only.
func BudgetTimer(e Env) func(error) *BudgetWait {
	began := time.Now()
	return func(err error) *BudgetWait {
		return &BudgetWait{Reason: err.Error(), RetryAt: time.Now().Add(max(30*time.Second, 10*time.Since(began))).UTC(), Config: configDigest(e)}
	}
}

type BudgetScope struct {
	Scope      string        `json:"scope"`
	MaxTokens  int64         `json:"max_tokens,omitempty"`
	MaxCostUSD float64       `json:"max_cost_usd,omitempty"`
	Spent      taskdir.Usage `json:"spent"`
	Unknown    bool          `json:"unknown"`
	State      Budget        `json:"state"`
}

type capScope struct {
	BudgetScope
	since         time.Time
	key           string
	unknownRecord string
}

func (t *Task) budgetRun() string {
	if id, _, ok := strings.Cut(t.Workflow, "/"); ok {
		return id
	}
	return t.BudgetRun
}

func (t *Task) scopes(e Env, seats []string) []capScope {
	if e.Config == nil || t.vdir != "" {
		return nil
	}
	b := e.Config.Budgets
	var out []capScope
	add := func(scope, key string, c config.Budget) {
		if c.Set() {
			out = append(out, capScope{BudgetScope: BudgetScope{Scope: scope, MaxTokens: c.MaxTokens, MaxCostUSD: c.MaxCostUSD}, since: c.Since, key: key})
		}
	}
	add("workspace", "", b.Workspace)
	add("project", t.Project, e.Config.Projects[t.Project].Budget)
	if t.UUID != "" {
		if run := t.budgetRun(); run != "" {
			add("workflow", run, b.Workflow)
		}
		add("task", t.ID, b.Task)
		for _, s := range seats {
			add("seat", s, b.Seat)
		}
	}
	return out
}

func (c capScope) applies(t *Task, at time.Time) bool {
	if !at.IsZero() && at.Before(c.since) {
		return false
	}
	switch c.Scope {
	case "workspace":
		return true
	case "project":
		return t.Project == c.key
	case "workflow":
		return t.budgetRun() == c.key
	default:
		return false
	}
}

func (c *capScope) count(seats []seatCost) {
	for _, seat := range seats {
		if c.Scope == "seat" && c.key != seat.Name {
			continue
		}
		if !seat.Headless {
			c.Unknown = true
		}
		if seat.Spent != nil {
			c.Spent = c.Spent.Add(*seat.Spent)
		}
	}
}

func budgetStop(scope, why, step string) error {
	return &refusal.Refusal{Why: scope + " budget: " + why, Step: step + "; a batch can overshoot the cap", Cause: ErrBudget}
}

func (c *capScope) finish() {
	c.State = BudgetOf(layout.Limits{MaxCostUSD: c.MaxCostUSD, MaxTokens: c.MaxTokens}, c.Spent)
	if c.Unknown && c.State != BudgetCostSpent && c.State != BudgetTokensSpent {
		c.State = BudgetUnreadable
	}
	c.Unknown = c.Unknown || c.State == BudgetPending || c.State == BudgetTokensUnknown || c.State == BudgetCostUnknown
}

func (c capScope) refusal() error {
	if c.State == BudgetUnder {
		return nil
	}
	why := "unknown spend (unmetered or incomplete)"
	step := "inspect munsu ls --spend and adjust the cap or since in config.yaml"
	switch c.State {
	case BudgetPending:
		why = "a pending generation is not yet counted"
		step = "wait for collection or inspect munsu ls --spend; for a hung or uncertain run, verify its identity externally and stop the task with munsu stop <id>"
	case BudgetTokensSpent:
		why = fmt.Sprintf("max_tokens %d reached", c.MaxTokens)
	case BudgetCostSpent:
		why = fmt.Sprintf("max_cost_usd %g reached", c.MaxCostUSD)
	}
	if c.unknownRecord != "" {
		why += "; unknown spend in stopped record " + c.unknownRecord + " will not be collected"
		step = sinceStep
		if c.State == BudgetTokensSpent || c.State == BudgetCostSpent {
			step += "; if still spent, raise the cap in config.yaml"
		}
	}
	return budgetStop(strings.TrimSpace(c.Scope+" "+c.key), why, step)
}

func (t *Task) countFor(caps []capScope, at time.Time) error {
	var costs []seatCost
	for i, c := range caps {
		if !c.applies(t, at) {
			// A formula attempt from before explicit bindings cannot be attributed
			// by ID alone, even if it has the run's task prefix.
			if c.Scope == "workflow" && t.budgetRun() == "" && (at.IsZero() || !at.Before(c.since)) && strings.HasPrefix(t.ID, strings.ReplaceAll(c.key, "-", "")+".") {
				caps[i].Unknown = true
			}
			continue
		}
		if t.UUID == "" {
			return fmt.Errorf("%s has no UUID", t.ID)
		}
		if costs == nil {
			var err error
			costs, err = t.seatCosts()
			if err != nil {
				return err
			}
		}
		if !at.IsZero() && slices.ContainsFunc(costs, func(seat seatCost) bool {
			u := seat.Spent
			return !seat.Headless || u != nil && (u.Uncollected > 0 || c.MaxTokens > 0 && u.TokensIncomplete > 0 || c.MaxCostUSD > 0 && u.CostIncomplete > 0)
		}) {
			caps[i].Unknown = true
			caps[i].unknownRecord = filepath.Base(string(t.dir))
		}
		caps[i].count(costs)
	}
	return nil
}

const sinceStep = "verify the process has ended before setting since later than the record's stop second in config.yaml; this excludes every earlier stopped run as well"

func (t *Task) warnStoppedBudget(e Env) {
	caps := t.scopes(e, nil)
	if !slices.ContainsFunc(caps, func(c capScope) bool { return c.Scope != "task" }) {
		return
	}
	_, sec, _ := ParseDoneName(filepath.Base(string(t.dir)))
	if err := t.countFor(caps, time.Unix(sec, 0)); err != nil {
		e.warn(fmt.Sprintf("cannot read stopped spend in %s: %v", t.dir, err))
		return
	}
	for _, c := range caps {
		if c.unknownRecord != "" {
			c.finish()
			e.warn(c.refusal().Error())
		}
	}
}

func doneStamp(e Env) (store.Stamp, error) {
	fi, err := os.Lstat(e.Home.Done())
	if errors.Is(err, fs.ErrNotExist) {
		return store.Stamp{}, nil
	}
	if err != nil {
		return store.Stamp{}, err
	}
	return store.StampOf(fi), nil
}

type budgetSnapshot struct {
	stamp store.Stamp
	names map[string]bool
}

// Read every stopped record in the window before the spawn lock. If the
// directory changes, the lock holder only needs the new names.
func stoppedSpend(e Env, caps []capScope) (snap budgetSnapshot, err error) {
	now := time.Now()
	snap.stamp, err = doneStamp(e)
	if err != nil {
		return snap, err
	}
	if !snap.stamp.Settled(now) {
		snap.stamp = store.Stamp{}
	}
	snap.names = map[string]bool{}
	return snap, snap.addStopped(e, caps, nil)
}

func (snap budgetSnapshot) addStopped(e Env, caps []capScope, live map[TaskRef]bool) error {
	rt, err := openDone(e)
	if rt == nil {
		return err
	}
	defer rt.Close()
	names, err := readRootDirNames(rt, ".")
	if err != nil {
		return err
	}
	slices.Sort(names)
	for _, name := range names {
		if snap.names[name] {
			continue
		}
		id, sec, ok := ParseDoneName(name)
		if !ok {
			continue
		}
		at := time.Unix(sec, 0)
		if !slices.ContainsFunc(caps, func(c capScope) bool {
			return !at.Before(c.since) && (c.Scope == "workspace" || c.Scope == "project" || c.Scope == "workflow")
		}) {
			continue
		}
		if err := countStopped(e, caps, rt, id, name, at, live); err != nil {
			if _, moved := rt.Lstat(name); errors.Is(moved, fs.ErrNotExist) {
				continue
			}
			return fmt.Errorf("stopped record %s (repair it or move since past its stop): %w", name, err)
		}
		snap.names[name] = true
	}
	return nil
}

func countStopped(e Env, caps []capScope, rt *os.Root, id, name string, at time.Time, live map[TaskRef]bool) error {
	if _, err := rt.Lstat(filepath.Join(doneByIDDir, id, name)); err != nil {
		return err
	}
	if !doneDir(rt, name) {
		return fmt.Errorf("not a record directory")
	}
	t, err := LoadRecord(e, name)
	if err != nil {
		return err
	}
	if live[TaskRef{id, t.UUID}] {
		return nil
	}
	return t.countFor(caps, at)
}

var errBudgetMove = errors.New("task moved during admission")

func countLive(e Env, caps []capScope, owner *Task, seen map[TaskRef]bool) error {
	entries, err := os.ReadDir(e.Home.Tasks())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, d := range entries {
		id := d.Name()
		if !IsTask(e.Home, id) {
			continue
		}
		t, err := loadLocked(e, id)
		if err == nil {
			if owner != nil && owner.ID == id && owner.UUID == t.UUID {
				t.Admitted = owner.Admitted
			}
			err = t.countFor(caps, time.Time{})
		}
		if !IsTask(e.Home, id) {
			return fmt.Errorf("%s: %w", id, errBudgetMove)
		}
		if err != nil {
			return fmt.Errorf("task %s: %w", id, err)
		}
		if seen != nil {
			seen[TaskRef{id, t.UUID}] = true
		}
	}
	return nil
}

func liveSpend(e Env, caps []capScope, snap budgetSnapshot, owner *Task) error {
	live := map[TaskRef]bool{}
	if err := countLive(e, caps, owner, live); err != nil {
		return err
	}
	now, err := doneStamp(e)
	if err != nil {
		return err
	}
	if now != snap.stamp {
		return snap.addStopped(e, caps, live)
	}
	return nil
}

// ProjectBudgets reads workspace and project caps without reserving anything.
func ProjectBudgets(e Env, project string) ([]BudgetScope, error) {
	if e.Config == nil {
		return nil, errors.New("cannot read budgets without config.yaml")
	}
	caps := (&Task{Project: project}).scopes(e, nil)
	if len(caps) == 0 {
		return nil, nil
	}
	stamp, err := stoppedSpend(e, caps)
	if err != nil {
		return nil, err
	}
	if err := liveSpend(e, caps, stamp, nil); err != nil {
		return nil, err
	}
	out := make([]BudgetScope, len(caps))
	for i := range caps {
		caps[i].finish()
		out[i] = caps[i].BudgetScope
	}
	return out, nil
}

func (t *Task) capped(e Env, name string) bool {
	return t.vdir == "" && (len(t.scopes(e, []string{name})) > 0 || t.Headless(name) && BudgetOf(t.Layout.Limits, taskdir.Usage{}) != BudgetNone)
}

// admit judges a whole operation before the first mutation, while holding
// the task flock. For a start the task and the reservation publish together.
func (t *Task) admit(e Env, seats []string, what string, publish func() error) error {
	caps := t.scopes(e, seats)
	layoutCap := BudgetOf(t.Layout.Limits, taskdir.Usage{}) != BudgetNone
	if publish == nil && (len(seats) == 0 || len(caps) == 0 && !layoutCap) {
		return nil
	}
	var headless []string
	for _, name := range seats {
		if t.Headless(name) {
			headless = append(headless, name)
		} else if len(caps) > 0 {
			scope := caps[0].Scope
			key := "budgets." + scope
			if scope == "project" {
				key = "projects." + t.Project + ".budget"
			}
			return budgetStop(scope, "unknown spend for unmetered pane "+t.tag(name), "remove "+key+" in config.yaml before launching a pane")
		}
	}
	if len(headless) == 0 && publish == nil {
		return nil
	}
	if publish == nil && layoutCap {
		if err := t.overBudget(what); err != nil {
			return err
		}
	}
	shared := len(caps) > 0 && caps[0].Scope != "task" && caps[0].Scope != "seat"
	var stamp budgetSnapshot
	unread := func(err error) error {
		if errors.Is(err, errBudgetMove) {
			return budgetStop(caps[0].Scope, err.Error(), "try again")
		}
		return budgetStop(caps[0].Scope, "unknown spend: "+err.Error(), "repair the unreadable record or run munsu doctor")
	}
	if shared {
		// Live spend alone can refuse (never admit) without scanning .done.
		live := slices.Clone(caps)
		if err := countLive(e, live, t, nil); err != nil {
			return unread(err)
		}
		for _, c := range live {
			c.finish()
			if err := c.refusal(); err != nil {
				return err
			}
		}
		var err error
		stamp, err = stoppedSpend(e, caps)
		if err != nil {
			return unread(err)
		}
	}
	next := t.Admitted
	if !layoutCap && len(caps) == 0 {
		headless = nil
	}
	if len(headless) > 0 {
		next = maps.Clone(t.Admitted)
		if next == nil {
			next = map[string]int{}
		}
	}
	for _, name := range headless {
		gen := 1
		if publish == nil {
			s, err := t.seat(name)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return budgetStop("seat "+name, "unknown generation: "+err.Error(), "repair the unreadable seat record")
			}
			gen = s.Gen + 1
		}
		next[name] = gen
	}
	if publish == nil && slices.ContainsFunc(caps, func(c capScope) bool { return c.Scope == "task" || c.Scope == "seat" }) {
		costs, err := t.seatCosts()
		if err != nil {
			return unread(fmt.Errorf("task %s: %w", t.ID, err))
		}
		for i := range caps {
			if caps[i].Scope == "task" || caps[i].Scope == "seat" {
				caps[i].count(costs)
			}
		}
	}
	lk, err := lockSpawn(e)
	if err != nil {
		return err
	}
	defer store.Unflock(lk)
	if shared {
		if err := liveSpend(e, caps, stamp, t); err != nil {
			return unread(err)
		}
	}
	for i := range caps {
		caps[i].finish()
		if err := caps[i].refusal(); err != nil {
			return err
		}
	}
	old := t.Admitted
	t.Admitted = next
	if publish == nil {
		publish = t.save
	}
	if err := publish(); err != nil {
		t.Admitted = old
		return err
	}
	return nil
}

// A crash can leave an admitted generation without its seat.yaml. Count it
// until recovery materializes it, or a stop makes a launch impossible.
func (t *Task) reservedGeneration(name string, st *taskdir.Seat, ran bool) (bool, error) {
	gen := t.Admitted[name]
	if gen <= 0 || gen <= st.Collected || gen < st.Gen || gen == st.Gen && (st.Retired || ran || st.Launch != nil && st.Launch.Gen == gen) {
		return false, nil
	}
	if filepath.Base(filepath.Dir(string(t.dir))) == ".done" {
		return false, nil
	}
	if n, _ := taskdir.ParseName(name); n.Round > 0 {
		rs, err := t.dir.Rounds()
		if err != nil {
			return false, err
		}
		if len(rs) >= n.Round && rs[n.Round-1].Outcome != taskdir.RoundOpen {
			return false, nil
		}
	}
	if gen == st.Gen {
		why, err := t.SeatDir(name).ExitWhy(gen)
		if err != nil || why != "" {
			return false, err
		}
	}
	return true, nil
}

func (t *Task) ensureAdmission(e Env, names []string, what string) error {
	var missing []string
	for _, name := range names {
		if !t.capped(e, name) {
			continue
		}
		s, err := t.seat(name)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if t.Admitted[name] != s.Gen+1 {
			missing = append(missing, name)
		}
	}
	return t.admit(e, missing, what, nil)
}

// Replacing a never-launched generation is safe under the task flock. A
// launch marker or ident still counts through Seat.Spent, even on restart.
func (t *Task) admitRestart(e Env, name string) error {
	old := t.Admitted
	if old[name] != 0 {
		t.Admitted = maps.Clone(old)
		delete(t.Admitted, name)
	}
	if err := t.admit(e, []string{name}, "seat "+t.tag(name)+" does not restart", nil); err != nil {
		t.Admitted = old
		return err
	}
	return nil
}
