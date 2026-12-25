package layout

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/minhtri2710/munsu/internal/config"
)

type facts struct{}

func (facts) Isolates(h string) bool   { return h != "noiso" }
func (facts) Takes(h, key string) bool { return h != "bare" && (h != "nothink" || key == "model") }
func (facts) Headless(h string) bool   { return h != "nohead" }

const (
	w  = "w: {harness: a, count: 1, access: write, hand_in: true}\n"
	rd = "r: {harness: [a, b], count: 1, access: read}\n"
)

func roles(lines ...string) string { return "roles:\n  " + strings.Join(lines, "  ") }

// inOrder reports whether s holds want's "…"-separated tokens in order.
func inOrder(s, want string) bool {
	for _, tok := range strings.Split(want, "…") {
		i := strings.Index(s, tok)
		if i < 0 {
			return false
		}
		s = s[i+len(tok):]
	}
	return true
}

// One row per refusal blocks; the row after it is the nearest valid case (want "").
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
		{"headless worker", roles(w, "x: {harness: a, count: 1, access: write, headless: true, worktree: clone}\n", rd), "role x: headless needs access read, or access write with hand_in"},
		{"headless writer in no tree of its own", roles("w: {harness: a, count: 1, access: write, hand_in: true, headless: true}\n", rd), "role w: a headless writer sets worktree clone or git-worktree"},
		{"headless writer that cannot isolate", roles("w: {harness: noiso, count: 1, access: write, hand_in: true, headless: true, worktree: clone}\n", rd), "role w: harness noiso cannot isolate, which a headless writer needs"},
		{"reports_to a headless writer", roles("w: {harness: a, count: 1, access: write, hand_in: true, headless: true, worktree: clone}\n", "x: {harness: a, count: 1, access: write, reports_to: w}\n", rd), "role x: reports_to w is a headless role"},
		{"headless writer in a tree of its own", roles("w: {harness: a, count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree}\n", rd), ""},
		{"headless writer with project_config", roles("w: {harness: a, count: 1, access: write, hand_in: true, headless: true, worktree: clone, project_config: true}\n", rd), "role w: a headless writer takes no project_config or can_spawn"},
		{"headless writer with can_spawn", roles("w: {harness: a, count: 1, access: write, hand_in: true, headless: true, worktree: clone, can_spawn: [x]}\n", "x: {harness: a, count: 1, access: write}\n", rd), "role w: a headless writer takes no project_config or can_spawn"},
		{"pane writer with project_config and can_spawn", roles("w: {harness: a, count: 1, access: write, hand_in: true, worktree: clone, project_config: true, can_spawn: [x]}\n", "x: {harness: a, count: 1, access: write}\n", rd), ""},
		{"headless reader", roles(w, "r: {harness: a, count: 1, access: read, headless: true}\n"), ""},
		{"headless harness without the mode", roles(w, "r: {harness: [a, nohead], count: 1, access: read, headless: true}\n"), "role r: harness nohead has no headless block"},
		{"harness without the mode, not headless", roles(w, "r: {harness: [a, nohead], count: 1, access: read}\n"), ""},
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
		{"negative max_cost_usd", roles(w, rd) + "limits: {max_cost_usd: -0.01}\n", "max_cost_usd and max_tokens…finite and not negative"},
		{"NaN max_cost_usd", roles(w, rd) + "limits: {max_cost_usd: .nan}\n", "max_cost_usd and max_tokens…finite and not negative"},
		{"infinite max_cost_usd", roles(w, rd) + "limits: {max_cost_usd: .inf}\n", "max_cost_usd and max_tokens…finite and not negative"},
		{"negative max_tokens", roles(w, rd) + "limits: {max_tokens: -1}\n", "max_cost_usd and max_tokens…finite and not negative"},
		{"budget caps", roles(w, rd) + "limits: {max_cost_usd: 0.5, max_tokens: 1}\n", ""},
		{"negative review_timeout", roles(w, rd) + "watch: {review_timeout: -1m}\n", "watch silent_after and review_timeout…negative"},
		{"negative silent_after", roles(w, rd) + "watch: {silent_after: -1m}\n", "watch silent_after and review_timeout…negative"},
		{"unset watch durations", roles(w, rd) + "watch: {silent_after: 0s, review_timeout: 1m}\n", ""},
		{"no_nudge is a flag", roles(w, rd) + "watch: {no_nudge: yes please}\n", "cannot unmarshal !!str"},
		{"no_nudge on", roles(w, rd) + "watch: {no_nudge: true}\n", ""},
		{"negative children max", "standing: true\n" + roles("n: {harness: a, count: 1, access: none}\n") + "children: {max: -1}\n", "children max and depth…negative"},
		{"negative children depth", "standing: true\n" + roles("n: {harness: a, count: 1, access: none}\n") + "children: {depth: -1}\n", "children max and depth…negative"},
		{"unset children max and depth", "standing: true\n" + roles("n: {harness: a, count: 1, access: none}\n") + "children: {max: 0, depth: 1}\n", ""},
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
		{"reader clone provider", roles(w, "r: {harness: a, count: 1, access: read, worktree: clone}\n"), ""},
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
		{"can_plan outside standing", roles("n: {harness: a, count: 1, access: none, can_plan: true}\n", w, rd), "role n: can_plan needs a standing layout"},
		{"can_plan with two seats", "standing: true\n" + roles("n: {harness: a, count: 2, access: none, can_plan: true}\n"), "role n: can_plan needs…count 1"},
		{"can_plan with can_start", "standing: true\n" + roles("n: {harness: a, count: 1, access: none, can_plan: true, can_start: true}\n"), "role n: can_plan needs…no can_start"},
		{"two can_plan roles", "standing: true\n" + roles("n: {harness: a, count: 1, access: none, can_plan: true}\n", "o: {harness: a, count: 1, access: none, can_plan: true}\n"), "role o: a second can_plan role"},
		{"can_plan beside a role without it", "standing: true\n" + roles("n: {harness: a, count: 1, access: none, can_plan: true}\n", "o: {harness: a, count: 1, access: none}\n"), ""},
		{"can_plan in standing", "standing: true\n" + roles("n: {harness: a, count: 1, access: none, can_plan: true}\n"), ""},
		{"can_start in standing", "standing: true\n" + roles("n: {harness: a, count: 1, access: none, can_start: true}\n"), ""},
		{"review_on_demand with no hand-in", roles("r: {harness: a, count: 1, access: read}\n") + "review_on_demand: true\n", "review_on_demand needs a layout with a hand_in role"},
		{"review_on_demand with a hand-in", roles(w, rd) + "review_on_demand: true\n", ""},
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
			if c.want != "" && (err == nil || !inOrder(err.Error(), c.want)) {
				t.Fatalf("want refusal %q, got %v", c.want, err)
			}
		})
	}
	// A role keyed lead or "" is refused by its name alone: reports_to lead, or none, never
	// names that role.
	for _, c := range []struct{ name, yaml, want string }{
		{"a reader named lead", roles(w, rd, "lead: {harness: a, count: 1, access: read}\n", "x: {harness: a, count: 1, access: write, reports_to: lead}\n"), `role "lead"…reserved`},
		{"a reader keyed empty", roles(w, rd, `"": {harness: a, count: 1, access: read}`+"\n"), `role ""…must match ^[a-z][a-z0-9]{0,15}$`},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, err := Parse([]byte(c.yaml))
			if err == nil {
				err = l.Validate(facts{})
			}
			if err == nil || strings.Contains(err.Error(), "\n") || !inOrder(err.Error(), c.want) {
				t.Fatalf("want one violation %q, got %v", c.want, err)
			}
		})
	}
}

func TestRoute(t *testing.T) {
	l, err := Parse([]byte("name: t\n" + roles(w, "x: {harness: a, count: 2, access: write, reports_to: w}\n", "y: {harness: a, count: 1, access: write}\n", rd)))
	noErr(t, err)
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
	builtins, err := Layouts.List(filepath.Join(t.TempDir(), "absent"))
	if err != nil || len(builtins) == 0 {
		t.Fatalf("List of an absent dir = %v, %v; want the built-ins", builtins, err)
	}
	// A layouts path that is a file, not a dir, lists the built-ins and its error.
	file := filepath.Join(t.TempDir(), "layouts")
	noErr(t, os.WriteFile(file, nil, 0o600))
	if names, err := Layouts.List(file); err == nil || !slices.Equal(names, builtins) {
		t.Errorf("List of a file = %v, %v; want the built-ins and an error", names, err)
	}
	for _, name := range builtins {
		l, err := Load(name, t.TempDir())
		noErr(t, err)
		dangling := t.TempDir()
		noErr(t, os.Symlink(filepath.Join(dangling, "gone"), filepath.Join(dangling, name+".yaml")))
		if _, isBuiltin, err := Source(name, dangling); err != nil || !isBuiltin {
			t.Errorf("%s past a dangling user link: built-in %v, %v; want built-in", name, isBuiltin, err)
		}
		if l.Name != name || l.Watch != (Watch{SilentAfter: 20 * time.Minute, ReviewTimeout: 45 * time.Minute}) {
			t.Errorf("%s: name %q watch %+v", name, l.Name, l.Watch)
		}
		for rn, r := range l.Roles {
			if len(r.Harness) > 0 || r.Model != "" || r.Effort != "" {
				t.Errorf("%s: role %s sets harness %v model %q effort %q; built-in roles inherit them", name, rn, r.Harness, r.Model, r.Effort)
			}
			if p, err := Prompt(r.Prompt, t.TempDir()); err != nil || len(p) == 0 {
				t.Errorf("%s: role %s prompt %s: %v", name, rn, r.Prompt, err)
			}
		}
	}
	writer := func(readers int) func(*Layout) bool {
		return func(l *Layout) bool {
			n := 0
			for _, r := range l.Roles {
				if r.Access == AccessRead {
					n += r.Count
				}
			}
			s := l.Seats()
			return n == readers && len(s) == 1 && strings.HasSuffix(s[0], "-1")
		}
	}
	council := func(readers int) func(*Layout) bool {
		return func(l *Layout) bool {
			return l.Council && l.Slots() == readers && l.Limits.MaxSeats == readers && len(l.Seats()) == 0
		}
	}
	for name, ok := range map[string]func(*Layout) bool{
		"solo": func(l *Layout) bool { return writer(1)(l) && !l.ReviewOnDemand },
		"writer": func(l *Layout) bool {
			return writer(1)(l) && l.ReviewOnDemand && !l.Starts("reviewer") && l.Starts("soldier")
		},
		"council-review": writer(3),
		"isolated": func(l *Layout) bool {
			return writer(1)(l) && !l.ReviewOnDemand && l.Roles["soldier"].Worktree == "git-worktree"
		},
		"squad": func(l *Layout) bool {
			return slices.Equal(l.Seats(), []string{"sergeant-1", "soldier-1"}) && l.Slots() == 5 && l.Limits == (Limits{MaxSeats: 8, MaxDepth: 1}) &&
				l.Roles["sergeant"].HandIn && l.Roles["soldier"].Worktree == ""
		},
		"fleet": func(l *Layout) bool {
			c, ch := l.Roles["captain"], l.Children
			return l.Standing && len(l.Roles) == 1 && c.Access == AccessNone && c.CanStart && c.ReportsTo == "lead" && slices.Equal(c.CanManage, []Verb{"review", "restart", "stop"}) &&
				ch != nil && slices.Equal(ch.Layouts, []string{"solo", "council-review", "squad", "scout"}) && ch.Max == 4 && ch.Depth == 1
		},
		"council": council(3),
		"scout":   council(1),
		"advisor": council(1),
	} {
		l, err := Load(name, t.TempDir())
		noErr(t, err)
		if err := l.Validate(facts{}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !ok(l) {
			t.Errorf("%s: %+v roles %+v children %+v, seats %v, %d slots", name, *l, l.Roles, l.Children, l.Seats(), l.Slots())
		}
	}
}

func TestApply(t *testing.T) {
	l, err := Parse([]byte(roles("w: {harness: a, count: 1, access: write, hand_in: true, model: own}\n", "r: {count: 1, access: read}\n", "x: {count: 1, access: read}\n")))
	noErr(t, err)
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
	if r := l.Roles["r"]; len(r.Harness) > 0 || r.Model != "" || r.Effort != "" {
		t.Errorf("Apply changed the layout it was called on: role r %+v", r)
	}
	// A profile replaces what a write role had, its unset model included, and no read role's.
	p, err := a.Profile("fast", config.Profile{Harness: "h", Effort: "low"})
	noErr(t, err)
	if w, r := p.Roles["w"], p.Roles["r"]; !slices.Equal(w.Harness, config.Names{"h"}) || w.Model != "" || w.Effort != "low" || w.HarnessFrom != "profiles.fast" ||
		!slices.Equal(r.Harness, config.Names{"p", "q"}) || r.Model != "dm" {
		t.Errorf("Profile: writer %+v, reader %+v", w, r)
	}
	if w := a.Roles["w"]; w.Model != "own" {
		t.Errorf("Profile changed the layout it was called on: role w %+v", w)
	}
	// Args on a read role do not stop a profile; on a write role they do.
	for role, refused := range map[string]bool{"r": false, "w": true} {
		withArgs := *a
		withArgs.Roles = map[string]Role{"w": a.Roles["w"], "r": a.Roles["r"]}
		r := withArgs.Roles[role]
		r.Args = []string{"--limit"}
		withArgs.Roles[role] = r
		if _, err := withArgs.Profile("fast", config.Profile{Harness: "h"}); (err != nil) != refused || refused && !strings.Contains(err.Error(), "sets args") {
			t.Errorf("Profile over args on role %s: %v, want refused %v", role, err, refused)
		}
	}
}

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
			noErr(t, err)
			err = l.Apply(&c.cfg, "p").Validate(facts{})
			if c.want == "" && err != nil {
				t.Fatalf("refused the valid case: %v", err)
			}
			if c.want != "" && (err == nil || !inOrder(err.Error(), c.want)) {
				t.Fatalf("want refusal %q, got %v", c.want, err)
			}
		})
	}
}

func TestLoadUserOverride(t *testing.T) {
	dir := t.TempDir()
	if _, err := Load("nope", dir); err == nil {
		t.Fatal("missing layout loaded")
	}
	for _, c := range []struct {
		name, body, want string
	}{
		{"malformed", "nmae: x\n", "solo.yaml: yaml: line 1: "},
		{"the file's name", "name: solo\nwatch: {silent_after: 7m}\n", ""},
		{"no name", "watch: {silent_after: 7m}\n", ""},
		{"another name", "name: mine\nwatch: {silent_after: 7m}\n", `solo.yaml names "mine"; set name: solo`},
	} {
		noErr(t, os.WriteFile(filepath.Join(dir, "solo.yaml"), []byte(c.body), 0o600))
		l, err := Load("solo", dir)
		switch {
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: err %v, want %q", c.name, err, c.want)
		case c.want == "" && (err != nil || l.Name != "solo" || l.Watch.SilentAfter != 7*time.Minute):
			t.Errorf("%s: override not used: %+v %v", c.name, l, err)
		}
	}
}

func TestDefaults(t *testing.T) {
	for in, want := range map[string][5]int{
		"name: x\n":                                    {45, 20, 1, 4, 1},
		"watch: {review_timeout: 10m}\n":               {10, 20, 1, 4, 1},
		"watch: {silent_after: 5m}\n":                  {45, 5, 1, 4, 1},
		"limits: {max_depth: 3}\nchildren: {max: 2}\n": {45, 20, 3, 2, 1},
		"children: {depth: 2}\n":                       {45, 20, 1, 4, 2},
	} {
		l, err := Parse([]byte(in))
		noErr(t, err)
		got := [5]int{int(l.Watch.ReviewTimeout / time.Minute), int(l.Watch.SilentAfter / time.Minute), l.MaxDepth(), l.ChildMax(), l.ChildDepth()}
		if got != want {
			t.Errorf("Parse(%q): review, silent, max depth, child max, child depth %v, want %v", in, got, want)
		}
		if in == "name: x\n" && (l.Limits.MaxDepth != 0 || l.Children != nil) {
			t.Errorf("Parse(%q) filled an unset key: %+v %+v", in, l.Limits, l.Children)
		}
	}
}

func TestNotFound(t *testing.T) {
	dir := t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(dir, "broken.yaml"), []byte("roles: [\n"), 0o600))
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
		if (c.want == "") != (err == nil) || !inOrder(fmt.Sprint(err), c.want) || errors.Is(err, ErrNoLayout) != missing {
			t.Errorf("%s %q: %v, want %q", c.kind, c.name, err, c.want)
		}
	}
}

func TestSeats(t *testing.T) {
	l, err := Parse([]byte(roles(w, "x: {harness: a, count: 2, access: write}\n", "n: {harness: a, count: 1, access: none}\n", rd)))
	noErr(t, err)
	if got, want := l.Seats(), []string{"w-1", "n-1", "x-1", "x-2"}; !slices.Equal(got, want) {
		t.Fatalf("Seats() = %v, want %v", got, want)
	}
}

// TestFrozenLayoutRoundTrip: a task's layout.yaml is the marshalled layout, so the omitted zero
// keys must parse back to the same layout: for every built-in, a layout setting every key and one
// setting only a role.
func TestFrozenLayoutRoundTrip(t *testing.T) {
	const full = `name: full
standing: true
council: true
roles:
  soldier: {harness: [pi], count: 1, access: write, hand_in: true, prompt: soldier.md, args: [--a], model: m, effort: high,
    worktree: clone, project_config: true, can_start: true, can_spawn: [helper], can_manage: [helper], reports_to: lead}
  helper: {count: 2, access: read}
limits: {max_seats: 3, max_depth: 2, max_cost_usd: 1.5, max_tokens: 100000}
watch: {silent_after: 10m, review_timeout: 1h}
children: {layouts: [solo], projects: [app], max: 2, depth: 2}
`
	const minimal = "roles: {soldier: {count: 1, access: write, hand_in: true}}\n"
	docs := map[string][]byte{"full": []byte(full), "minimal": []byte(minimal)}
	for _, n := range Layouts.Builtins() {
		data, _, err := Source(n, t.TempDir())
		noErr(t, err)
		docs[n] = data
	}
	for n, data := range docs {
		l, err := Parse(data)
		if err != nil {
			t.Fatalf("%s: %v", n, err)
		}
		frozen, err := yaml.Marshal(l)
		noErr(t, err)
		back, err := Parse(frozen)
		if err != nil || !reflect.DeepEqual(l, back) {
			t.Errorf("%s: parsed back %+v, %v; want %+v\n%s", n, back, err, l, frozen)
		}
	}
}

func noErr(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestRoleNeedsIsolation(t *testing.T) {
	for _, tc := range []struct {
		name string
		role Role
		want bool
	}{
		{"pane writer", Role{Access: AccessWrite}, false},
		{"headless writer", Role{Access: AccessWrite, Headless: true}, true},
		{"reader", Role{Access: AccessRead}, true},
		{"access none", Role{Access: AccessNone}, true},
	} {
		if got := tc.role.NeedsIsolation(); got != tc.want {
			t.Errorf("%s: NeedsIsolation() = %v, want %v", tc.name, got, tc.want)
		}
	}
}
