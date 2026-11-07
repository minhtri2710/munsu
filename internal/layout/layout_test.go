package layout

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
)

type facts struct{}

func (facts) Isolates(h string) bool   { return h != "noiso" }
func (facts) Takes(h, key string) bool { return h != "bare" && (h != "nothink" || key == "model") }

const (
	w  = "w: {harness: a, count: 1, access: write, hand_in: true}\n"
	rd = "r: {harness: [a, b], count: 1, access: read}\n"
)

func roles(lines ...string) string { return "roles:\n  " + strings.Join(lines, "  ") }

// One row per refusal blocks; the row after it is the nearest valid case (want ""). want's
// tokens are split at "…".
func TestValidateRefusals(t *testing.T) {
	cases := []struct{ name, yaml, want string }{
		{"role name regex", roles(w, "Rev: {harness: a, count: 1, access: read}\n"), `role "Rev": name must match`},
		{"role name regex ok", roles(w, "rev: {harness: a, count: 1, access: read}\n"), ""},
		{"role name too long", roles(w, "abcdefghijklmnopq: {harness: a, count: 1, access: read}\n"), `role "abcdefghijklmnopq": name must match`},
		{"role name 16 ok", roles(w, "abcdefghijklmnop: {harness: a, count: 1, access: read}\n"), ""},
		{"reserved lead", roles(w, "lead: {harness: a, count: 1, access: read}\n"), `role "lead": name is reserved`},
		{"reserved name ok", roles(w, "leads: {harness: a, count: 1, access: read}\n"), ""},
		{"reserved munsu", roles(w, "munsu: {harness: a, count: 1, access: read}\n"), `role "munsu": name is reserved`},
		{"unknown access", roles(w, rd, "n: {harness: a, count: 1, access: rw}\n"), `role n: access…not "rw"`},
		{"empty access", roles(w, rd, "n: {harness: a, count: 1}\n"), `role n: access…not ""`},
		{"access none", roles(w, rd, "n: {harness: a, count: 1, access: none}\n"), ""},
		{"count 0", roles(w, "r: {harness: a, count: 0, access: read}\n"), "role r: count…at least 1"},
		{"count omitted", roles(w, "r: {harness: a, access: read}\n"), "role r: count…at least 1"},
		{"count 1", roles(w, "r: {harness: a, count: 1, access: read}\n"), ""},
		{"harness empty name", roles(w, `r: {harness: "", count: 1, access: read}`+"\n"), "role r: harness…empty adapter"},
		{"harness omitted", roles(w, "r: {count: 1, access: read}\n"), ""},
		{"dangling reports_to", roles(w, "x: {harness: a, count: 1, access: write, reports_to: nobody}\n", rd), "role x: reports_to nobody…neither lead nor a role"},
		{"reports_to lead", roles(w, "x: {harness: a, count: 1, access: write, reports_to: lead}\n", rd), ""},
		{"writer reports_to a reader", roles(w, "x: {harness: a, count: 1, access: write, reports_to: r}\n", rd), "role x: reports_to r…read role"},
		{"none reports_to a reader", roles(w, "n: {harness: a, count: 1, access: none, reports_to: r}\n", rd), "role n: reports_to r…read role"},
		{"none reports_to a writer", roles(w, "n: {harness: a, count: 1, access: none, reports_to: w}\n", rd), ""},
		{"dangling can_spawn", roles("w: {harness: a, count: 1, access: write, hand_in: true, can_spawn: [nobody]}\n", "x: {harness: a, count: 1, access: write}\n", rd), "role w: can_spawn nobody…not a role"},
		{"can_spawn a reader", roles("w: {harness: a, count: 1, access: write, hand_in: true, can_spawn: [r]}\n", "x: {harness: a, count: 1, access: write}\n", rd), "role w: can_spawn names r…read or hand-in"},
		{"can_spawn the hand-in role", roles(w, "x: {harness: a, count: 1, access: write, can_spawn: [w]}\n", rd), "role x: can_spawn names w…read or hand-in"},
		{"can_spawn a worker role", roles("w: {harness: a, count: 1, access: write, hand_in: true, can_spawn: [x]}\n", "x: {harness: a, count: 1, access: write}\n", rd), ""},
		{"council mode", roles(rd) + "council: {mode: vote}\n", "cannot unmarshal !!map into bool"},
		{"council true", roles(rd) + "council: true\n", ""},
		{"negative max_seats", roles(w, rd) + "limits: {max_seats: -1}\n", "max_seats and max_depth…negative"},
		{"negative max_depth", roles(w, rd) + "limits: {max_depth: -1}\n", "max_seats and max_depth…negative"},
		{"unset limits", roles(w, rd) + "limits: {max_seats: 0, max_depth: 0}\n", ""},
		{"unknown key", roles(w, "r: {harness: a, count: 1, access: read, handin: true}\n"), "handin…not a key"},
		{"unknown key ok", roles(w, rd), ""},
		{"two hand-in roles", roles(w, "x: {harness: a, count: 1, access: write, hand_in: true}\n", rd), "2 hand_in roles…at most one"},
		{"one hand-in role", roles(w, "x: {harness: a, count: 1, access: write}\n", rd), ""},
		{"hand-in count 2", roles("w: {harness: a, count: 2, access: write, hand_in: true}\n", rd), "role w: the hand-in role…count 1 and access write"},
		{"hand-in count 1", roles(w, rd), ""},
		{"hand-in on a reader", roles(w, "r: {harness: a, count: 1, access: read, hand_in: true}\n"), "role r: the hand-in role…count 1 and access write"},
		{"writer without hand-in", roles("w: {harness: a, count: 1, access: write}\n", rd), "exactly one hand_in role…at least one read role"},
		{"write role without read role", roles(w), "exactly one hand_in role…at least one read role"},
		{"write role with read role", roles(w, rd), ""},
		{"reader reports_to", roles(w, "r: {harness: a, count: 1, access: read, reports_to: w}\n"), "role r: a read role…no reports_to or can_spawn"},
		{"reader can_spawn", roles(w, "r: {harness: a, count: 1, access: read, can_spawn: [w]}\n"), "role r: a read role…no reports_to or can_spawn"},
		{"reader project_config", roles(w, "r: {harness: a, count: 1, access: read, project_config: true}\n"), "role r: project_config…access write"},
		{"none project_config", roles(w, rd, "n: {harness: a, count: 1, access: none, project_config: true}\n"), "role n: project_config…access write"},
		{"writer project_config", roles("w: {harness: a, count: 1, access: write, hand_in: true, project_config: true}\n", rd), ""},
		{"reader non-isolate harness", roles(w, "r: {harness: [a, noiso], count: 2, access: read}\n"), "role r: harness noiso cannot isolate…access read"},
		{"writer non-isolate harness", roles("w: {harness: noiso, count: 1, access: write, hand_in: true}\n", rd), ""},
		{"none non-isolate harness", roles("n: {harness: noiso, count: 1, access: none}\n"), "role n: harness noiso cannot isolate…access none"},
		{"none isolate harness", roles("n: {harness: a, count: 1, access: none}\n"), ""},
		{"reader non-core provider", roles(w, "r: {harness: a, count: 1, access: read, worktree: plugprov}\n"), "role r: a read role…clone or git-worktree…not plugprov"},
		{"reader direct provider", roles(w, "r: {harness: a, count: 1, access: read, worktree: direct}\n"), "role r: a read role…clone or git-worktree…not direct"},
		{"reader core provider", roles(w, "r: {harness: a, count: 1, access: read, worktree: git-worktree}\n"), ""},
		{"cycle", roles("w: {harness: a, count: 1, access: write, hand_in: true, reports_to: x}\n", "x: {harness: a, count: 1, access: write, reports_to: w}\n", rd), "role w: reports_to…cycle"},
		{"no cycle", roles("w: {harness: a, count: 1, access: write, hand_in: true}\n", "x: {harness: a, count: 1, access: write, reports_to: w}\n", rd), ""},
		{"max_seats overflow", roles(w, rd) + "limits: {max_seats: 1}\n", "2 seats…max_seats 1"},
		{"max_seats fits", roles(w, rd) + "limits: {max_seats: 2}\n", ""},
		{"council with a writer", roles(w, rd) + "council: true\n", "council…no write role"},
		{"council without a writer", roles(rd) + "council: true\n", ""},
		{"council with only none roles", roles("n: {harness: a, count: 1, access: none}\n") + "council: true\n", "council needs a read role…access: read"},
		{"council with none and read roles", roles("n: {harness: a, count: 1, access: none}\n", rd) + "council: true\n", ""},
		{"standing council", "standing: true\n" + roles("n: {harness: a, count: 1, access: none}\n") + "council: true\n", "council needs a read role…access: read"},
		{"standing with a writer", "standing: true\n" + roles("n: {harness: a, count: 1, access: none}\n", w, rd), "role w: a standing layout…access none"},
		{"standing with a reader", "standing: true\n" + roles("n: {harness: a, count: 1, access: none}\n", rd), "role r: a standing layout…access none"},
		{"standing with none only", "standing: true\n" + roles("n: {harness: a, count: 1, access: none}\n"), ""},
		{"can_manage without can_start", "standing: true\n" + roles("n: {harness: a, count: 1, access: none, can_manage: [review]}\n"), "role n: can_manage needs can_start"},
		{"can_manage with can_start", "standing: true\n" + roles("n: {harness: a, count: 1, access: none, can_start: true, can_manage: [review, restart, stop]}\n"), ""},
		{"can_manage other verb", "standing: true\n" + roles("n: {harness: a, count: 1, access: none, can_start: true, can_manage: [review, merge]}\n"), "role n: can_manage…review, restart and stop…not merge"},
		{"can_manage outside standing", roles("n: {harness: a, count: 1, access: none, can_manage: [review]}\n"), "role n: can_start and can_manage…only in a standing layout"},
		{"can_start outside standing", roles("n: {harness: a, count: 1, access: none, can_start: true}\n"), "role n: can_start and can_manage…only in a standing layout"},
		{"can_start in standing", "standing: true\n" + roles("n: {harness: a, count: 1, access: none, can_start: true}\n"), ""},
		{"children outside standing", roles("n: {harness: a, count: 1, access: none}\n") + "children: {layouts: [solo]}\n", "children…only in a standing layout"},
		{"children in standing", "standing: true\n" + roles("n: {harness: a, count: 1, access: none}\n") + "children: {layouts: [solo]}\n", ""},
		{"model on a harness without the key", "name: t\n" + roles(w, "r: {harness: [a, bare], count: 2, access: read, model: opus}\n"), `role r: harness bare has no model key…layout t sets model "opus"…drop model`},
		{"model on harnesses with the key", roles(w, "r: {harness: [a, b], count: 2, access: read, model: opus}\n"), ""},
		{"effort on a harness without the key", "name: t\n" + roles(w, "r: {harness: [a, nothink], count: 2, access: read, model: m, effort: high}\n"), `role r: harness nothink has no effort key…layout t sets effort "high"…drop effort`},
		{"model alone on that harness", roles(w, "r: {harness: [a, nothink], count: 2, access: read, model: m}\n"), ""},
		{"model with a leading dash", roles(w, `r: {harness: a, count: 1, access: read, model: "--yolo"}`+"\n"), `role r: model "--yolo" must match`},
		{"model with a provider and a colon", roles(w, "r: {harness: a, count: 1, access: read, model: \"anthropic/claude-opus-5-5:high\"}\n"), ""},
		{"effort with a space", roles(w, `r: {harness: a, count: 1, access: read, effort: "high max"}`+"\n"), `role r: effort "high max" must match`},
		{"effort plain", roles(w, "r: {harness: a, count: 1, access: read, effort: xhigh}\n"), ""},
		{"model over 64 bytes", roles(w, "r: {harness: a, count: 1, access: read, model: "+strings.Repeat("m", 65)+"}\n"), "must match"},
		{"model of 64 bytes", roles(w, "r: {harness: a, count: 1, access: read, model: "+strings.Repeat("m", 64)+"}\n"), ""},
		{"model with a quote", roles(w, `r: {harness: a, count: 1, access: read, model: 'o"pus'}`+"\n"), "must match"},
		{"model with brackets", roles(w, "r: {harness: a, count: 1, access: read, model: \"opus[1m]\"}\n"), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l, err := Parse([]byte(c.yaml))
			if err == nil {
				err = l.Validate(facts{})
			}
			if c.want == "" && err != nil {
				t.Fatalf("refused the valid case: %v", err)
			}
			rest := fmt.Sprint(err)
			for _, tok := range strings.Split(c.want, "…") {
				i := strings.Index(rest, tok)
				if c.want != "" && (err == nil || i < 0) {
					t.Fatalf("want refusal %q, got %v", c.want, err)
				}
				rest = rest[i+len(tok):]
			}
		})
	}
	// A role keyed lead or "" is refused by its name alone: reports_to lead, or none, never
	// names that role. want's tokens, split at "…", are its one violation's.
	for _, c := range []struct{ name, yaml, want string }{
		{"a reader named lead", roles(w, rd, "lead: {harness: a, count: 1, access: read}\n", "x: {harness: a, count: 1, access: write, reports_to: lead}\n"), `role "lead"…reserved`},
		{"a reader keyed empty", roles(w, rd, `"": {harness: a, count: 1, access: read}`+"\n"), `role ""…must match ` + roleRE.String()},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, err := Parse([]byte(c.yaml))
			if err == nil {
				err = l.Validate(facts{})
			}
			bad := err == nil || strings.Contains(err.Error(), "\n")
			rest := fmt.Sprint(err)
			for _, tok := range strings.Split(c.want, "…") {
				i := strings.Index(rest, tok)
				if bad = bad || i < 0; bad {
					break
				}
				rest = rest[i+len(tok):]
			}
			if bad {
				t.Fatalf("want one violation %q, got %v", c.want, err)
			}
		})
	}
}

func TestRoute(t *testing.T) {
	l, err := Parse([]byte("name: t\n" + roles(w, "x: {harness: a, count: 2, access: write, reports_to: w}\n", "y: {harness: a, count: 1, access: write}\n", rd)))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		from, to string
		ok       bool
		why      string
	}{
		{"lead", "w-1", true, "lead reaches every seat"},
		{"lead", "r-1.r2", true, "lead reaches every seat"},
		{"r-1.r2", "lead", true, "r reports to lead"},
		{"r-1.r2", "w-1", false, "r-1.r2 is a reader; readers reach only lead"},
		{"w-1", "r-1.r2", false, "r-1.r2 is a reader; only lead reaches it"},
		{"w-1", "lead", true, "w reports to lead"},
		{"x-2", "w-1", true, "x reports to w"},
		{"w-1", "x-3", true, "x reports to w"},
		{"x-1", "x-2", false, "no reports_to edge between x and x"},
		{"x-1", "y-1", false, "no reports_to edge between x and y"},
		{"lead", "r-1", false, "r-1 is not a seat of layout t"},
		{"lead", "w-1.r1", false, "w-1.r1 is not a seat of layout t"},
		{"lead", "z-1", false, "z-1 is not a seat of layout t"},
		{"w-0", "lead", false, "w-0 is not a seat of layout t"},
	}
	for _, c := range cases {
		ok, why := l.Route(c.from, c.to)
		if ok != c.ok || why != c.why {
			t.Errorf("Route(%s, %s) = %v %q, want %v %q", c.from, c.to, ok, why, c.ok, c.why)
		}
	}
}

func TestBuiltins(t *testing.T) {
	for _, name := range Layouts.List(t.TempDir()) {
		l, err := Load(name, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		// A dangling link of its name in the user dir reads as missing, so the layout read is the
		// built-in one.
		dangling := t.TempDir()
		if err := os.Symlink(filepath.Join(dangling, "gone"), filepath.Join(dangling, name+".yaml")); err != nil {
			t.Fatal(err)
		}
		if _, isBuiltin, err := Source(name, dangling); err != nil || !isBuiltin {
			t.Errorf("%s past a dangling user link: built-in %v, %v; want built-in", name, isBuiltin, err)
		}
		// Every built-in runs the default watch keys, which the files leave to Parse.
		if l.Name != name || l.Watch != (Watch{SilentAfter: 20 * time.Minute, ReviewTimeout: 45 * time.Minute}) {
			t.Errorf("%s: name %q watch %+v", name, l.Name, l.Watch)
		}
		for rn, r := range l.Roles {
			if len(r.Harness) > 0 || r.Model != "" || r.Effort != "" {
				t.Errorf("%s: role %s sets harness %v model %q effort %q; built-in roles inherit them", name, rn, r.Harness, r.Model, r.Effort)
			}
		}
	}
	for name, readers := range map[string]int{"solo": 1, "council-review": 3} {
		l, err := Load(name, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := l.Validate(facts{}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		n := 0
		for _, r := range l.Roles {
			if r.Access == "read" {
				n += r.Count
			}
			if p, err := Prompt(r.Prompt, t.TempDir()); err != nil || len(p) == 0 {
				t.Errorf("%s: prompt %s: %v", name, r.Prompt, err)
			}
		}
		if n != readers {
			t.Errorf("%s: %d readers, want %d", name, n, readers)
		}
		if s := l.Seats(); len(s) != 1 || !strings.HasSuffix(s[0], "-1") {
			t.Errorf("%s: seats %v, want one writer seat", name, s)
		}
	}
}

// TestApply: a role's own value wins, then the project's roles, then the defaults' roles, each
// key on its own; a role no config names keeps nothing.
func TestApply(t *testing.T) {
	l, err := Parse([]byte(roles("w: {harness: a, count: 1, access: write, hand_in: true, model: own}\n", "r: {count: 1, access: read}\n", "x: {count: 1, access: read}\n")))
	if err != nil {
		t.Fatal(err)
	}
	a := l.Apply(&config.Config{
		Defaults: config.Defaults{Roles: map[string]config.Role{"w": {Harness: config.Names{"d"}, Model: "dm", Effort: "de"}, "r": {Harness: config.Names{"d"}, Model: "dm", Effort: "de"}}},
		Projects: map[string]config.Project{"p": {Roles: map[string]config.Role{"r": {Harness: config.Names{"p", "q"}, Effort: "pe"}}}},
	}, "p")
	for name, want := range map[string]Role{
		"w": {Harness: config.Names{"a"}, Model: "own", Effort: "de"},
		"r": {Harness: config.Names{"p", "q"}, Model: "dm", Effort: "pe"},
		"x": {},
	} {
		if r := a.Roles[name]; !slices.Equal(r.Harness, want.Harness) || r.Model != want.Model || r.Effort != want.Effort {
			t.Errorf("role %s: harness %v model %q effort %q, want %v %q %q", name, r.Harness, r.Model, r.Effort, want.Harness, want.Model, want.Effort)
		}
	}
	// Apply returns a copy: the layout it was called on keeps its own values.
	if r := l.Roles["r"]; len(r.Harness) > 0 || r.Model != "" || r.Effort != "" {
		t.Errorf("Apply changed the layout it was called on: role r %+v", r)
	}
}

// TestValueSource: a model or effort the harness lacks names where it came from: the layout, or
// the config.yaml key Apply took it from. A config value on a harness that has the key is the
// nearest valid case.
func TestValueSource(t *testing.T) {
	for _, c := range []struct {
		name, harness string
		cfg           config.Config
		want          string
	}{
		{"from projects roles", "bare", config.Config{Projects: map[string]config.Project{"p": {Roles: map[string]config.Role{"r": {Model: "m2"}}}}},
			`role r: harness bare has no model key…model "m2" comes from projects.p.roles.r…drop it there`},
		{"from defaults roles", "nothink", config.Config{Defaults: config.Defaults{Roles: map[string]config.Role{"r": {Effort: "high"}}}},
			`role r: harness nothink has no effort key…effort "high" comes from defaults.roles.r…drop it there`},
		{"projects roles win over defaults", "bare", config.Config{Projects: map[string]config.Project{"p": {Roles: map[string]config.Role{"r": {Model: "m2"}}}},
			Defaults: config.Defaults{Roles: map[string]config.Role{"r": {Model: "m3"}}}}, `model "m2" comes from projects.p.roles.r`},
		{"from the layout", "bare", config.Config{}, `role r: harness bare has no model key…layout t sets model "own"…drop model`},
		{"a harness that has the key", "a", config.Config{Projects: map[string]config.Project{"p": {Roles: map[string]config.Role{"r": {Model: "m2"}}}}}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			own := ""
			if c.name == "from the layout" {
				own = ", model: own"
			}
			l, err := Parse([]byte("name: t\n" + roles(w, "r: {harness: "+c.harness+", count: 1, access: read"+own+"}\n")))
			if err != nil {
				t.Fatal(err)
			}
			err = l.Apply(&c.cfg, "p").Validate(facts{})
			if c.want == "" && err != nil {
				t.Fatalf("refused the valid case: %v", err)
			}
			rest := fmt.Sprint(err)
			for _, tok := range strings.Split(c.want, "…") {
				i := strings.Index(rest, tok)
				if c.want != "" && (err == nil || i < 0) {
					t.Fatalf("want refusal %q, got %v", c.want, err)
				}
				rest = rest[i+len(tok):]
			}
		})
	}
}

// TestSquad: the sergeant hand-in seat spawns first, and the 3 reader slots stay reserved in
// max_seats 8, leaving room for 3 spawned soldiers.
func TestSquad(t *testing.T) {
	l, err := Load("squad", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Validate(facts{}); err != nil {
		t.Fatal(err)
	}
	if s := l.Seats(); !slices.Equal(s, []string{"sergeant-1", "soldier-1"}) || l.Slots() != 5 || l.Limits != (Limits{8, 1}) {
		t.Fatalf("seats %v slots %d limits %+v", s, l.Slots(), l.Limits)
	}
	if !l.Roles["sergeant"].HandIn || l.Roles["soldier"].Worktree != "" {
		t.Fatalf("roles %+v", l.Roles)
	}
	for _, r := range l.Roles {
		if p, err := Prompt(r.Prompt, t.TempDir()); err != nil || len(p) == 0 {
			t.Errorf("prompt %s: %v", r.Prompt, err)
		}
	}
}

// TestFleet: the fleet built-in is the standing template: one access none captain that
// starts children of the listed layouts and manages review, restart and stop.
func TestFleet(t *testing.T) {
	l, err := Load("fleet", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Validate(facts{}); err != nil {
		t.Fatal(err)
	}
	c, ch := l.Roles["captain"], l.Children
	if !l.Standing || len(l.Roles) != 1 || c.Access != "none" || !c.CanStart || c.ReportsTo != "lead" || !slices.Equal(c.CanManage, []string{"review", "restart", "stop"}) ||
		ch == nil || !slices.Equal(ch.Layouts, []string{"solo", "council-review", "squad", "scout"}) || ch.Max != 4 || ch.Depth != 1 {
		t.Fatalf("fleet %+v children %+v", l, ch)
	}
	if p, err := Prompt(c.Prompt, t.TempDir()); err != nil || len(p) == 0 {
		t.Fatalf("prompt %s: %v", c.Prompt, err)
	}
}

func TestLoadUserOverride(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "solo.yaml"), []byte("name: mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if l, err := Load("solo", dir); err != nil || l.Name != "mine" {
		t.Fatalf("override not used: %v %v", l, err)
	}
	if _, err := Load("nope", dir); err == nil {
		t.Fatal("missing layout loaded")
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.yaml"), []byte("nmae: x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load("bad", dir); err == nil || !strings.HasPrefix(err.Error(), filepath.Join(dir, "bad.yaml")+": yaml: line 1: ") {
		t.Fatalf("malformed override: %v", err)
	}
}

// TestDefaults: Parse fills the watch keys a layout leaves out; max_depth and children's max and
// depth stay unset, and their methods give the default.
func TestDefaults(t *testing.T) {
	for in, want := range map[string][5]int{
		"name: x\n":                                    {45, 20, 1, 4, 1},
		"watch: {review_timeout: 10m}\n":               {10, 20, 1, 4, 1},
		"watch: {silent_after: 5m}\n":                  {45, 5, 1, 4, 1},
		"limits: {max_depth: 3}\nchildren: {max: 2}\n": {45, 20, 3, 2, 1},
		"children: {depth: 2}\n":                       {45, 20, 1, 4, 2},
	} {
		l, err := Parse([]byte(in))
		if err != nil {
			t.Fatal(err)
		}
		got := [5]int{int(l.Watch.ReviewTimeout / time.Minute), int(l.Watch.SilentAfter / time.Minute), l.MaxDepth(), l.ChildMax(), l.ChildDepth()}
		if got != want {
			t.Errorf("Parse(%q): review, silent, max depth, child max, child depth %v, want %v", in, got, want)
		}
		if in == "name: x\n" && (l.Limits.MaxDepth != 0 || l.Children != nil) {
			t.Errorf("Parse(%q) filled an unset key: %+v %+v", in, l.Limits, l.Children)
		}
	}
}

// TestNotFound: a layout or prompt in neither the user dir nor the built-ins, or whose name is
// not a plain file name, names where munsu looked and the next step. Only a missing layout is
// ErrNoLayout; a broken one is not.
func TestNotFound(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "broken.yaml"), []byte("roles: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// want's tokens are split at "…".
	for _, c := range []struct {
		kind, name, want string
	}{
		{"layout", "nope", `no layout "nope" in ` + dir + "/…built-in layouts…munsu layout list"},
		{"layout", "solo", ""},
		{"layout", "broken", dir + "/broken.yaml…did not find expected node content"},
		{"layout", "../solo", `no layout "../solo" in ` + dir + "/…built-in layouts…munsu layout list"},
		{"layout", ".solo", `no layout ".solo" in ` + dir + "/…built-in layouts…munsu layout list"},
		{"prompt", "nope.md", `no prompt "nope.md" in ` + dir + "/…built-in prompts…set the role's prompt"},
		{"prompt", "soldier.md", ""},
		{"prompt", "../soldier.md", `no prompt "../soldier.md" in ` + dir + "/…built-in prompts…set the role's prompt"},
		{"layout", "/", `no layout "/" in ` + dir + "/…built-in layouts…munsu layout list"},
		{"prompt", "/", `no prompt "/" in ` + dir + "/…built-in prompts…set the role's prompt"},
	} {
		var err error
		if c.kind == "layout" {
			_, err = Load(c.name, dir)
		} else {
			_, err = Prompt(c.name, dir)
		}
		missing := c.kind == "layout" && strings.HasPrefix(c.want, "no layout")
		bad := (c.want == "") != (err == nil)
		rest := fmt.Sprint(err)
		for _, tok := range strings.Split(c.want, "…") {
			i := strings.Index(rest, tok)
			if bad = bad || i < 0; bad {
				break
			}
			rest = rest[i+len(tok):]
		}
		if bad || errors.Is(err, ErrNoLayout) != missing {
			t.Errorf("%s %q: %v, want %q", c.kind, c.name, err, c.want)
		}
	}
}

func TestSeats(t *testing.T) {
	l, err := Parse([]byte(roles(w, "x: {harness: a, count: 2, access: write}\n", "n: {harness: a, count: 1, access: none}\n", rd)))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := l.Seats(), []string{"w-1", "n-1", "x-1", "x-2"}; !slices.Equal(got, want) {
		t.Fatalf("Seats() = %v, want %v", got, want)
	}
}

func TestCouncilBuiltins(t *testing.T) {
	for _, c := range []struct {
		name    string
		readers int
	}{{"council", 3}, {"scout", 1}, {"advisor", 1}} {
		l, err := Load(c.name, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := l.Validate(facts{}); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if !l.Council || l.Slots() != c.readers || l.Limits.MaxSeats != c.readers || len(l.Seats()) != 0 {
			t.Errorf("%s: council %v, %d slots, max_seats %d, seats %v", c.name, l.Council, l.Slots(), l.Limits.MaxSeats, l.Seats())
		}
		for name, r := range l.Roles {
			if p, err := Prompt(r.Prompt, t.TempDir()); err != nil || len(p) == 0 {
				t.Errorf("%s: role %s prompt %s: %v", c.name, name, r.Prompt, err)
			}
		}
	}
}
