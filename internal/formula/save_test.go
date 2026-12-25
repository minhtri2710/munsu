package formula

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

func TestSave(t *testing.T) {
	old := "name: ship\nsteps: [{id: a, brief: old}]\n"
	draft := func(brief string) Definition { return Definition{Name: "ship", Steps: []Step{{ID: "a", Brief: brief}}} }
	for _, tc := range []struct {
		name string
		// file is what stands before the save, "" for none; opened is what the editor read.
		file, opened string
		draft        Definition
		confirmed    bool
		want         error
		text         string
	}{
		{name: "create", draft: draft("new")},
		{name: "create over a file", file: old, draft: draft("new"), want: ErrExists},
		{name: "edit", file: old, opened: old, draft: draft("new")},
		{name: "changed since opened", file: old + "\n", opened: old, draft: draft("new"), want: ErrStale},
		{name: "removed since opened", opened: old, draft: draft("new"), want: ErrStale},
		{name: "invalid draft", file: old, opened: old, draft: draft("  "), text: "empty brief"},
		{name: "invalid name", draft: Definition{Name: "../ship", Steps: draft("x").Steps}, text: "invalid formula name"},
		{name: "not UTF-8", draft: draft("\xff"), text: "not UTF-8"},
		{name: "over the limit", draft: draft(strings.Repeat("x", maxFile)), text: "may hold"},
		{name: "near the limit", draft: draft(strings.Repeat("x", maxFile-100))},
		{name: "comment", file: "# why\n" + old, opened: "# why\n" + old, draft: draft("new"), text: "comments"},
		{name: "comment confirmed", file: "# why\n" + old, opened: "# why\n" + old, draft: draft("new"), confirmed: true},
		{name: "a # in a brief", file: "name: ship\nsteps:\n  - id: a\n    brief: |\n      # title\n      see #1 \"#\"\n  - {id: b, brief: 'x # y'}\n", draft: draft("new")},
		{name: "comment after a block", file: "name: ship\nsteps:\n  - id: a\n    brief: |\n      x\n# end\n", draft: draft("new"), text: "comments"},
		{name: "comment in an empty mapping", file: "name: ship\nvars: {\n  # none\n}\nsteps: [{id: a, brief: x}]\n", draft: draft("new"), text: "comments"},
		{name: "comment after the end", file: old + "... # done\n", draft: draft("new"), text: "comments"},
		{name: "alias", file: "name: ship\nsteps: [{id: a, brief: &b x}, {id: c, brief: *b}]\n", draft: draft("new"), text: "aliases"},
		{name: "alias confirmed", file: "name: ship\nsteps: [{id: a, brief: &b x}, {id: c, brief: *b}]\n", draft: draft("new"), confirmed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := store.Home{Root: t.TempDir()}
			path := h.Formulas("ship.yaml")
			opened := ""
			if tc.opened != "" {
				opened = digestOf([]byte(tc.opened))
			} else if tc.file != "" && tc.want != ErrExists {
				opened = digestOf([]byte(tc.file))
			}
			if tc.file != "" {
				noErr(t, os.MkdirAll(h.Formulas(), 0o700))
				noErr(t, os.WriteFile(path, []byte(tc.file), 0o640))
			}
			digest, err := Save(h, tc.draft, opened, tc.confirmed)
			got, readErr := os.ReadFile(path)
			if tc.want != nil || tc.text != "" {
				if err == nil || tc.want != nil && !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.text) {
					t.Fatalf("Save: %v, want %v %q", err, tc.want, tc.text)
				}
				if string(got) != tc.file || tc.file == "" && !os.IsNotExist(readErr) {
					t.Fatalf("file after refusal: %q, %v", got, readErr)
				}
				return
			}
			noErr(t, err)
			d, err := Load(h, "ship")
			noErr(t, err)
			if d.Digest != digest || d.Steps[0].Brief != tc.draft.Steps[0].Brief {
				t.Fatalf("saved %q, digest %s want %s", got, d.Digest, digest)
			}
			fi, err := os.Stat(path)
			noErr(t, err)
			if want := map[bool]os.FileMode{true: 0o640, false: 0o600}[tc.file != ""]; fi.Mode().Perm() != want {
				t.Fatalf("mode %v, want %v", fi.Mode().Perm(), want)
			}
			if ents, err := os.ReadDir(h.Formulas()); err != nil || len(ents) != 1 {
				t.Fatalf("formulas dir %v, %v", ents, err)
			}
			// A second save works from the digest the first returned.
			if _, err := Save(h, draft("again"), digest, false); err != nil {
				t.Fatalf("second save: %v", err)
			}
		})
	}
}

// TestPlan: munsu alone writes a plan's block, a plan's run closes it, and it runs once, in its
// project, for the lead or the seat that proposed it.
func TestPlan(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	gitRepo(t, h.Root)
	e := task.Env{Home: h, Config: &config.Config{Defaults: config.Defaults{Worktree: "git-worktree"}, Projects: map[string]config.Project{"app": {Path: h.Root}, "other": {Path: h.Root}}}, Host: func(string) (pane.Host, error) { return noPane{}, nil }}
	e.Environ = os.Environ()
	fakePass(t, h, "")
	seat := Supervisor{Task: "sup-app", UUID: "u-1", Seat: "supervisor-1"}
	plan := func(change func(*Plan)) Definition {
		p := Plan{ID: "838a01ea-7517-4c05-a4f8-c92aba805da1", Project: "app", Goal: " fix: the #1 loader\n", By: &seat}
		if change != nil {
			change(&p)
		}
		return Definition{Name: "plan-1", Plan: &p, Steps: []Step{{ID: "a", Brief: "x"}, {ID: "ok", Kind: KindApproval, Of: "a"}}}
	}
	plain := plan(nil)
	plain.Plan = nil
	refused := func(what string, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", what, err, want)
		}
	}
	_, err := Save(h, plan(nil), "", false)
	refused("a formula save making a plan", err, "plan block")
	_, err = SavePlan(h, plain, "")
	refused("a plan with no block", err, "plan block")
	for _, bad := range []func(*Plan){func(p *Plan) { p.ID = "x" }, func(p *Plan) { p.Project = "" }, func(p *Plan) { p.Goal = " " },
		func(p *Plan) { p.Goal = strings.Repeat("g", maxGoal+1) }, func(p *Plan) { p.By = &Supervisor{Task: "sup-app"} }} {
		_, err := SavePlan(h, plan(bad), "")
		refused("a malformed block", err, "plan ")
	}
	digest, err := SavePlan(h, plan(nil), "")
	noErr(t, err)
	if d, err := Load(h, "plan-1"); err != nil || !reflect.DeepEqual(d.Plan, plan(nil).Plan) {
		t.Fatalf("loaded %+v, %v", d.Plan, err)
	}
	later := seat
	later.UUID = "u-2"
	for _, tc := range []struct {
		what   string
		change func(*Plan)
		// revise is whether a revision by munsu may make the change.
		revise bool
	}{
		{"id", func(p *Plan) { p.ID = task.NewUUID() }, false},
		{"project", func(p *Plan) { p.Project = "other" }, false},
		{"seat", func(p *Plan) { p.By = &later }, false},
		{"no seat", func(p *Plan) { p.By = nil }, false},
		{"goal", func(p *Plan) { p.Goal = "g" }, true},
	} {
		_, err := Save(h, plan(tc.change), digest, true)
		refused("a save changing the "+tc.what, err, "plan block")
		if !tc.revise {
			_, err = SavePlan(h, plan(tc.change), digest)
			refused("a revision changing the "+tc.what, err, "plan block")
			continue
		}
		digest, err = SavePlan(h, plan(tc.change), digest)
		noErr(t, err)
	}
	_, err = Save(h, plain, digest, true)
	refused("a save removing the block", err, "plan block")
	formula := plain
	formula.Name = "ship"
	old, err := Save(h, formula, "", false)
	noErr(t, err)
	formula.Plan = plan(nil).Plan
	_, err = Save(h, formula, old, true)
	refused("a save adding a block", err, "plan block")
	_, err = SavePlan(h, formula, old)
	refused("a revision adding a block", err, "plan block")
	edited := plan(func(p *Plan) { p.Goal = "g" })
	edited.Steps = append(edited.Steps, Step{ID: "b", Brief: "y"}, Step{ID: "ok2", Kind: KindApproval, Of: "b"})
	digest, err = Save(h, edited, digest, false)
	noErr(t, err)

	seen := digest
	run := func(name, project, id string, by *Supervisor) error {
		_, err := Instantiate(e, name, nil, RunOptions{StartOpts: task.StartOpts{Project: project, Harness: "fake"}, ID: id, Digest: seen, Supervisor: by})
		return err
	}
	refused("another project", run("plan-1", "other", "", nil), "for project app")
	refused("another run ID", run("plan-1", "app", task.NewUUID(), nil), "runs once")
	refused("an earlier run's plan", run("plan-1", "app", "", &later), "earlier run")
	seen = ""
	refused("a seat's run with no digest", run("plan-1", "app", "", &seat), "no digest")
	seen = old
	refused("a formula by a seat", run("ship", "app", "", &seat), "no plan")
	if err := run("plan-1", "app", "", &seat); !errors.Is(err, ErrChanged) {
		t.Errorf("a plan changed since it was shown: %v", err)
	}
	seen = digest
	if ents, err := os.ReadDir(h.FormulaRuns()); !os.IsNotExist(err) {
		t.Fatalf("runs after the refusals: %v, %v", ents, err)
	}
	// A save between the plan's load and its lock.
	killPoint = func(p string) {
		if p == "loaded" {
			killPoint = func(string) {}
			later := edited
			later.Steps = later.Steps[:2]
			digest, err = Save(h, later, digest, false)
			noErr(t, err)
		}
	}
	t.Cleanup(func() { killPoint = func(string) {} })
	if err := run("plan-1", "app", "", &seat); !errors.Is(err, ErrChanged) {
		t.Fatalf("a plan saved while its run was made: %v", err)
	}
	if _, n, err := Runs(e, 1); err != nil || n != 0 {
		t.Fatalf("%d runs after it, %v", n, err)
	}
	digest, err = Save(h, edited, digest, false)
	noErr(t, err)
	noErr(t, run("plan-1", "app", "", &seat))
	seen = ""
	if err := run("plan-1", "app", edited.Plan.ID, nil); !errors.Is(err, ErrRunExists) {
		t.Fatalf("second run by the plan's ID with no digest: %v", err)
	}
	seen = digest
	if err := run("plan-1", "app", "", nil); !errors.Is(err, ErrRunExists) || !strings.Contains(err.Error(), edited.Plan.ID) {
		t.Fatalf("second run: %v", err)
	}
	if _, n, err := Runs(e, 1); err != nil || n != 1 {
		t.Fatalf("%d runs, %v", n, err)
	}
	if _, err := Save(h, edited, digest, true); !errors.Is(err, ErrPlanRan) {
		t.Fatalf("save after the run: %v", err)
	}
	if _, err := SavePlan(h, edited, digest); !errors.Is(err, ErrPlanRan) {
		t.Fatalf("revision after the run: %v", err)
	}
	again := edited
	again.Name = "plan-2"
	if _, err := SavePlan(h, again, ""); !errors.Is(err, ErrPlanRan) {
		t.Fatalf("a new plan under the run's ID: %v", err)
	}
	if _, err := SavePlan(h, edited, ""); !errors.Is(err, ErrExists) {
		t.Fatalf("a replayed write after the run: %v", err)
	}
}

func TestSaveFollowsNoLink(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	out := t.TempDir()
	body := []byte("name: ship\nsteps: [{id: a, brief: x}]\n")
	noErr(t, os.WriteFile(out+"/ship.yaml", body, 0o600))
	d := Definition{Name: "ship", Steps: []Step{{ID: "a", Brief: "new"}}}
	noErr(t, os.MkdirAll(h.Formulas(), 0o700))
	noErr(t, os.Symlink(out+"/ship.yaml", h.Formulas("ship.yaml")))
	for _, tc := range []struct {
		opened string
		want   error
	}{{"", ErrExists}, {digestOf(body), store.ErrNotRegular}} {
		if _, err := Save(h, d, tc.opened, true); !errors.Is(err, tc.want) {
			t.Errorf("save over a link, opened %q: %v, want %v", tc.opened, err, tc.want)
		}
	}
	noErr(t, os.RemoveAll(h.Formulas()))
	noErr(t, os.Symlink(out, h.Formulas()))
	var r *refusal.Refusal
	if _, err := Save(h, d, digestOf(body), true); !errors.As(err, &r) || !errors.Is(err, store.ErrNotRegular) {
		t.Errorf("save into a linked dir: %v", err)
	}
	if got, err := os.ReadFile(out + "/ship.yaml"); err != nil || string(got) != string(body) {
		t.Errorf("linked file %q, %v", got, err)
	}
}

// TestSaveRoundTrip saves every field and the free texts yaml.v3 styles badly on its own.
func TestSaveRoundTrip(t *testing.T) {
	texts := []string{"x", " x", "x ", "\tx", "\nx", " x\ny", "\tx\ny", "\n x\n", "x\n  y\n\n", "x \ny ", "x\r\ny", "a # b: c", "- x", "<<", "null", "true", "1", "~", "'\"", "é 😀", "x\u2028y\n", "\ufeffx", "x\x00\x1b", "|", ">\n", "... \n---\n"}
	d := Definition{Name: "all", Vars: map[string]Variable{"none": {}}}
	for i, s := range texts {
		v := s
		d.Vars[fmt.Sprintf("v%d", i)] = Variable{Default: &v}
		// A brief may not be blank, and layouts carry the same texts.
		d.Steps = append(d.Steps, Step{ID: fmt.Sprintf("s%d", i), Layout: s, Brief: s + "."})
	}
	// Names YAML would read as another type unless quoted.
	empty := ""
	d.Vars["null"], d.Vars["true"] = Variable{Default: &empty}, Variable{}
	d.Steps = append(d.Steps, Step{ID: "null", Brief: "x"}, Step{ID: "1", Needs: []string{"null"}, Brief: "x"})
	d.Steps = append(d.Steps,
		Step{ID: "check", Kind: KindCheck, Of: "s0", Trigger: true},
		Step{ID: "review", Kind: KindReview, Of: "s0", Needs: []string{}},
		Step{ID: "ok", Kind: KindApproval, Of: "s0", Needs: []string{"check", "review"}, Join: JoinAll},
		Step{ID: "next", Kind: KindTask, Needs: []string{"ok", "s1"}, Join: JoinAny, When: &When{Step: "ok", Outcome: OutcomeApproved}, Retry: 2, Brief: "go"},
		Step{ID: "fixed", Brief: "x", Repair: 1},
		Step{ID: "gate", Kind: KindReview, Of: "fixed", Trigger: true},
		Step{ID: "sign", Kind: KindApproval, Of: "fixed", Needs: []string{"gate"}},
	)
	h := store.Home{Root: t.TempDir()}
	digest, err := Save(h, d, "", false)
	noErr(t, err)
	got, err := Load(h, "all")
	noErr(t, err)
	want := d.canonical()
	want.Digest = digest
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("loaded %+v\nwant %+v", got, want)
	}
	if d.Steps[len(texts)+3].Needs == nil {
		t.Fatal("Save changed the draft")
	}
}

func TestOpen(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	noErr(t, os.MkdirAll(h.Formulas(), 0o700))
	for _, tc := range []struct{ name, body, invalid, err string }{
		{"valid", "name: valid\nsteps: [{id: a, brief: x}]\n", "", ""},
		{"cycle", "name: cycle\nsteps: [{id: a, brief: x, needs: [a]}]\n", "dependency cycle", ""},
		{"renamed", "name: other\nsteps: [{id: a, brief: x}]\n", "does not match filename", ""},
		{"unknown-field", "name: unknown-field\nsteps: [{id: a, brief: x, color: red}]\n", "", "color"},
		{"not-yaml", "[", "", "yaml"},
	} {
		noErr(t, os.WriteFile(h.Formulas(tc.name+".yaml"), []byte(tc.body), 0o600))
		d, invalid, err := Open(h, tc.name)
		has := func(got error, want string) bool {
			return want == "" && got == nil || want != "" && got != nil && strings.Contains(got.Error(), want)
		}
		if !has(invalid, tc.invalid) || !has(err, tc.err) || d.Digest != digestOf([]byte(tc.body)) || tc.err == "" && (d.Name != tc.name || len(d.Steps) != 1) {
			t.Errorf("Open(%s) = %+v, %v, %v", tc.name, d, invalid, err)
		}
	}
}
