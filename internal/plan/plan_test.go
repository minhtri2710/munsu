package plan

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

func env(t *testing.T) task.Env {
	t.Helper()
	h := store.Home{Root: t.TempDir()}
	e := task.Env{Home: h, Environ: os.Environ(), Config: &config.Config{
		Defaults: config.Defaults{Worktree: "git-worktree", Layout: "team"}, Projects: map[string]config.Project{"app": {Path: h.Root}, "web": {Path: h.Root}},
		Profiles: map[string]config.Profile{"fast": {Harness: "fake", Use: "x"}}}}
	if err := os.MkdirAll(h.Layouts(), 0o700); err != nil {
		t.Fatal(err)
	}
	const roles = "roles:\n  w: {count: 1, access: write, hand_in: true}\n  r: {count: 1, access: read}\n"
	for name, body := range map[string]string{
		"team": roles, "other": roles, "lazy": roles + "review_on_demand: true\n",
		"stand": "standing: true\nroles:\n  c: {count: 1, access: none}\n",
	} {
		if err := os.WriteFile(h.Layouts(name+".yaml"), []byte("name: "+name+"\n"+body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

// want checks err against the tokens of sub, in order; "" is no error.
func want(t *testing.T, err error, sub string) {
	t.Helper()
	rest := fmt.Sprint(err)
	for _, tok := range strings.Split(sub, "…") {
		i := strings.Index(rest, tok)
		if (sub == "") != (err == nil) || i < 0 {
			t.Fatalf("err %v, want %q", err, sub)
		}
		rest = rest[i+len(tok):]
	}
}

func TestParse(t *testing.T) {
	e := env(t)
	steps := func(n int) string {
		var b strings.Builder
		b.WriteString("steps:\n")
		for i := range n {
			fmt.Fprintf(&b, "- {id: s%d, brief: x}\n", i)
		}
		return b.String()
	}
	brief := func(n int) string { return "steps: [{id: a, brief: " + strings.Repeat("b", n) + "}]\n" }
	padded := func(n int) string { s := steps(1); return s + "#" + strings.Repeat("c", n-len(s)-1) }
	for _, tc := range []struct{ name, text, err string }{
		{"two steps in order", "steps:\n- {id: a, brief: \"line one\\n\\tline two\", profile: fast}\n- {id: b, needs: [a], brief: x, layout: other}\n", ""},
		{"text one byte over", padded(MaxText + 1), "over the 65536"},
		{"text at the bound", padded(MaxText), ""},
		{"brief one byte over", brief(maxBrief + 1), `step "a": its brief is 16385 bytes`},
		{"brief at the bound", brief(maxBrief), ""},
		{"seventeen steps", steps(17), "1 to 16 steps, not 17"},
		{"sixteen steps", steps(16), ""},
		{"no steps", "steps: []\n", "1 to 16 steps, not 0"},
		{"a gate", "steps: [{id: a, brief: x}, {id: ok, kind: approval, of: a}]\n", "do not read as a plan…kind"},
		{"a name beside the steps", "name: mine\n" + steps(1), "do not read as a plan…name"},
		{"anchor and alias", "steps: [{id: a, brief: &b x}, {id: c, brief: *b}]\n", "line 1 uses a YAML anchor, alias or merge key"},
		{"merge key", "steps:\n- {id: a, brief: x}\n- {<<: {brief: x}, id: c}\n", "anchor, alias or merge key"},
		{"second document", steps(1) + "---\n" + steps(1), "a second document follows"},
		{"a variable", "steps: [{id: a, brief: \"run ${cmd}\"}]\n", `step "a": brief holds ${`},
		{"a dollar", "steps: [{id: a, brief: \"costs $5 {x}\"}]\n", ""},
		{"escape sequence in a brief", "steps: [{id: a, brief: \"x\\e[31m\"}]\n", `step "a": brief holds U+001B`},
		{"text direction mark in an id", "steps: [{id: \"a\\u202Eb\", brief: x}]\n", "id holds U+202E"},
		{"zero-width mark in a comment", steps(1) + "# a\u200bb\n", "the steps' text holds U+200B"},
		{"byte that is not UTF-8", "steps: [{id: a, brief: \"\xff\"}]\n", "not YAML"},
		{"standing layout", "steps: [{id: a, brief: x, layout: stand}]\n", `step "a": layout stand is standing, so a step with it never ends; name one of…other…team`},
		{"layout that reviews on demand", "steps: [{id: a, brief: x, layout: lazy}]\n", "layout lazy reviews only when asked…name one of…other…team"},
		{"layout nobody wrote", "steps: [{id: a, brief: x, layout: nope}]\n", "nope"},
		{"profile not in config", "steps: [{id: a, brief: x, profile: slow}]\n", `step "a": no profile "slow" in config.yaml; name one of fast, or none`},
		{"cycle", "steps: [{id: a, needs: [b], brief: x}, {id: b, needs: [a], brief: x}]\n", "cycle"},
		{"a step that needs itself", "steps: [{id: a, needs: [a], brief: x}]\n", "a"},
		{"two steps of one id", "steps: [{id: a, brief: x}, {id: a, brief: x}]\n", "a"},
		{"need nobody has", "steps: [{id: a, needs: [z], brief: x}]\n", "z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse(e, "app", []byte(tc.text))
			if tc.err == "" {
				want(t, err, "")
			} else if err == nil {
				t.Fatalf("no refusal, steps %+v", got)
			} else {
				want(t, err, tc.err)
			}
			if tc.err == "" && got[0].Layout != "team" {
				t.Errorf("layout %q, want the project's default by name", got[0].Layout)
			}
		})
	}
}

// A project whose writers work in its primary needs no config change for a plan: the built-in
// isolated gives the writer a tree of its own, and a layout that leaves it in the primary is
// refused with isolated among those that fit.
func TestParseDirectProject(t *testing.T) {
	e := env(t)
	e.Config.Projects["prim"] = config.Project{Path: e.Home.Root, Worktree: "direct"}
	_, err := Parse(e, "prim", []byte("steps: [{id: a, brief: x, layout: isolated}]\n"))
	want(t, err, "")
	_, err = Parse(e, "prim", []byte("steps: [{id: a, brief: x, layout: team}]\n"))
	want(t, err, "works in the primary checkout of project prim…name one of…isolated")
}

func TestWrite(t *testing.T) {
	e := env(t)
	h := e.Home
	req := Request{ID: task.NewUUID(), Project: "app", Goal: "ship it", Text: []byte("steps: [{id: a, brief: x}]\n")}
	ran := func(id string) {
		t.Helper()
		if err := errors.Join(os.MkdirAll(h.FormulaRuns(id), 0o700), os.WriteFile(h.FormulaRuns(id, "run.yaml"), nil, 0o600)); err != nil {
			t.Fatal(err)
		}
	}

	d, err := Write(e, req)
	want(t, err, "")
	if d.Name != "plan-"+strings.ReplaceAll(req.ID, "-", "")[:8] || d.Plan.ID != req.ID || d.Steps[0].Layout != "team" {
		t.Fatalf("plan %+v block %+v", d, d.Plan)
	}
	// The same request again is the same plan: a watcher killed after the save answers on replay.
	again, err := Write(e, req)
	want(t, err, "")
	if names, _ := formula.List(h); again.Digest != d.Digest || len(names) != 1 {
		t.Fatalf("replay gave digest %s for %s, files %v", again.Digest, d.Digest, names)
	}
	// The project's default changes: the plan names its layout, so file and digest stay.
	e.Config.Defaults.Layout = "other"
	if got, err := formula.Load(h, d.Name); err != nil || got.Digest != d.Digest || got.Steps[0].Layout != "team" {
		t.Fatalf("after a new default: %+v, %v", got, err)
	}
	e.Config.Defaults.Layout = "team"

	rev := req
	rev.ID, rev.Name, rev.Digest, rev.Text = task.NewUUID(), d.Name, d.Digest, []byte("steps: [{id: a, brief: y}]\n")
	d2, err := Write(e, rev)
	want(t, err, "")
	if d2.Digest == d.Digest || d2.Plan.ID != req.ID || d2.Name != d.Name {
		t.Fatalf("revision %+v block %+v", d2, d2.Plan)
	}
	replay, err := Write(e, rev)
	want(t, err, "")
	if replay.Digest != d2.Digest {
		t.Fatalf("replayed revision gave %s, want %s", replay.Digest, d2.Digest)
	}
	for _, tc := range []struct {
		name string
		edit func(r *Request)
		err  string
	}{
		{"digest it was not read at", func(r *Request) { r.Digest, r.Text = d.Digest, []byte("steps: [{id: a, brief: z}]\n") }, "changed since it was opened"},
		{"no digest", func(r *Request) { r.Digest = "" }, "names the digest it was read at"},
		{"another project", func(r *Request) { r.Project = "web" }, "plan " + d.Name + " is for project app, not web"},
		{"a formula that is no plan", func(r *Request) { r.Name = "plain" }, "formula plain is no plan"},
		{"goal with a text direction mark", func(r *Request) { r.Goal = "a\u202eb" }, "the goal holds U+202E"},
		{"goal one byte over", func(r *Request) { r.Goal = strings.Repeat("g", 2<<10+1) }, "goal of at most 2048"},
	} {
		r := rev
		r.Digest = d2.Digest
		tc.edit(&r)
		if tc.name == "a formula that is no plan" {
			_, err := formula.Save(h, formula.Definition{Name: "plain", Steps: []formula.Step{{ID: "a", Brief: "x"}}}, "", false)
			want(t, err, "")
		}
		if _, err := Write(e, r); err == nil {
			t.Fatalf("%s: no refusal", tc.name)
		} else {
			t.Run(tc.name, func(t *testing.T) { want(t, err, tc.err) })
		}
	}
	// A goal at the bound is taken, under a digest no earlier yes names.
	lead := rev
	lead.Digest, lead.Goal = d2.Digest, strings.Repeat("g", 2<<10)
	d3, err := Write(e, lead)
	want(t, err, "")
	if d3.Digest == d2.Digest {
		t.Fatalf("revision kept digest %s", d3.Digest)
	}
	// The Human adds a retry in the editor: a write of steps would drop it, so it is refused.
	d3.Steps[0].Retry = 1
	edited, err := formula.Save(h, d3, d3.Digest, false)
	want(t, err, "")
	rev.Digest = edited
	_, err = Write(e, rev)
	want(t, err, `step "a" of plan…holds fields the Human set`)
	d3.Steps[0].Retry = 0
	plain, err := formula.Save(h, d3, edited, false)
	want(t, err, "")
	rev.Digest = plain
	_, err = Write(e, rev)
	want(t, err, "")
	// Once the plan has its run it is closed.
	ran(req.ID)
	rev.Digest, rev.Text = d2.Digest, []byte("steps: [{id: a, brief: late}]\n")
	if _, err = Write(e, rev); !errors.Is(err, formula.ErrPlanRan) && !errors.Is(err, formula.ErrStale) {
		t.Fatalf("revision after the run: %v", err)
	}

	// maxOpen plans of the project wait; one more is refused until one has run.
	var last string
	for range maxOpen {
		r := req
		r.ID = task.NewUUID()
		last = r.ID
		_, err := Write(e, r)
		want(t, err, "")
	}
	over := req
	over.ID = task.NewUUID()
	_, err = Write(e, over)
	want(t, err, "project app has 20 plans that have not run")
	other := over
	other.ID, other.Project = task.NewUUID(), "web"
	_, err = Write(e, other)
	want(t, err, "")
	ran(last)
	_, err = Write(e, over)
	want(t, err, "")
}

// TestProposals: what the agent of a chat writes is kept with the chat, each revision as it was, and
// its state follows the plan's file and its run. A plan nobody's chat wrote is in none.
func TestProposals(t *testing.T) {
	e := env(t)
	h, chat := e.Home, task.NewUUID()
	req := Request{ID: task.NewUUID(), Project: "app", Goal: "ship it", Text: []byte("steps: [{id: a, brief: x}]\n")}
	other := req
	other.ID = task.NewUUID()
	_, err := Write(e, other)
	want(t, err, "")
	e.Chat = chat
	states := func(wants ...string) []Proposal {
		t.Helper()
		ps, err := Proposals(h, chat)
		want(t, err, "")
		var got []string
		for _, p := range ps {
			st, err := p.State(h)
			want(t, err, "")
			got = append(got, st)
		}
		if strings.Join(got, " ") != strings.Join(wants, " ") {
			t.Fatalf("states %q, want %q", got, wants)
		}
		return ps
	}
	states()
	d, err := Write(e, req)
	want(t, err, "")
	p := states(Waiting)[0]
	p.Decided, p.Why = p.At, "too big"
	want(t, Record(h, chat, p), "")
	// The same write again keeps the answer.
	_, err = Write(e, req)
	want(t, err, "")
	states(Declined)

	req.Name, req.Digest, req.Text = d.Name, d.Digest, []byte("steps: [{id: a, brief: y}]\n")
	d, err = Write(e, req)
	want(t, err, "")
	p = states(Replaced, Waiting)[1]
	p.Decided, p.Yes = p.At, true
	want(t, Record(h, chat, p), "")
	states(Replaced, Approved)

	// Another hand changes the file: what it holds now is asked for anew.
	file := h.Formulas(d.Name + ".yaml")
	was, err := os.ReadFile(file)
	want(t, err, "")
	want(t, os.WriteFile(file, []byte(strings.Replace(string(was), "brief: \"y\"", "brief: \"z\"", 1)+"# mine\n"), 0o600), "")
	states(Replaced, Replaced, Waiting)
	want(t, os.WriteFile(file, was, 0o600), "")

	want(t, os.MkdirAll(h.FormulaRuns(d.Plan.ID), 0o700), "")
	want(t, store.WriteYAML(h.FormulaRuns(d.Plan.ID, "run.yaml"), formula.Run{ID: d.Plan.ID, Digest: d.Digest}), "")
	states(Replaced, Ran)
	want(t, os.RemoveAll(h.FormulaRuns(d.Plan.ID)), "")
	want(t, os.Remove(file), "")
	states(Removed, Removed)
	want(t, os.WriteFile(h.Chats(chat, "plans", "plan-x.yaml"), []byte("digest: x\n"), 0o600), "")
	if ps, err := Proposals(h, chat); err == nil || len(ps) != 2 {
		t.Fatalf("a broken record: %d proposals, %v", len(ps), err)
	}
}
