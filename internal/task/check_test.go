package task

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/store"
)

const keyed = "model: [--model, \"{model}\"]\neffort: [--effort, \"{effort}\"]\n"

// pass appends live passes of fake for adapter's fingerprint of each model and effort pair,
// under git-worktree and direct: duo's reader and, with no worktree in config.yaml, its writer.
func (f *fixture) pass(adapter string, keys ...[2]string) {
	v, _ := os.ReadFile(f.e.Home.Verified())
	for _, k := range keys {
		for _, p := range []string{"git-worktree", "direct", "clone"} {
			v = append(v, "- {harness: fake, version: \"1.0\", provider: "+p+", args: "+argsKey(adapter, k[0], k[1])+"}\n"...)
		}
	}
	if err := os.WriteFile(f.e.Home.Verified(), v, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// TestCheckConfigRoleKeys: a config role model or effort is a warning, never an error, when the
// harness the role resolves to, the layout's or the config's, has no key for it: start refuses
// it, but a write that adds it must not fail. A role whose model comes from config.yaml with no
// live pass for it warns, naming the fingerprint that model gives.
func TestCheckConfigRoleKeys(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, config, err string
		keys              string
		passed            [2]string // the model and effort fake has a live pass for, beside none
		noPass            string    // the fingerprint check's no-pass warning names
	}{
		{"project role model on a layout harness without the key", "projects: {p: {path: /r, roles: {reviewer: {model: m2}}}}\n",
			`projects.p.roles.reviewer: role reviewer: harness fake has no model key, and model "m2" comes from projects.p.roles.reviewer in config.yaml; drop it there or pick a harness that has one`, "", [2]string{"m2"}, ""},
		{"project role model on a layout harness with the key", "projects: {p: {path: /r, roles: {reviewer: {model: m2}}}}\n", "", keyed, [2]string{"m2"}, ""},
		{"project role model on a layout harness with the key and no live pass for it", "projects: {p: {path: /r, roles: {reviewer: {model: m2}}}}\n", "", keyed, [2]string{},
			argsKey(fakeHarness+keyed, "m2", "")},
		{"defaults role effort on its own harness without the key", "defaults: {roles: {captain: {harness: fake, effort: high}}}\n",
			`defaults.roles.captain: role captain: harness fake has no effort key, and effort "high" comes from defaults.roles.captain in config.yaml; drop it there or pick a harness that has one`, "", [2]string{}, ""},
		{"defaults role effort on its own harness with the key", "defaults: {roles: {captain: {harness: fake, effort: high}}}\n", "", keyed, [2]string{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(fakeHarness+tc.keys), 0o600)
			f.pass(fakeHarness+tc.keys, [2]string{}, tc.passed)
			errs, warns := CheckConfig(f.e, []byte(tc.config))
			if i := slices.IndexFunc(warns, func(w string) bool { return strings.HasPrefix(w, "harness fake has no live pass") }); (i >= 0) != (tc.noPass != "") ||
				i >= 0 && !strings.Contains(warns[i], " "+tc.noPass+";") {
				t.Fatalf("warnings %q, want a no-pass warning naming %q", warns, tc.noPass)
			} else if i >= 0 {
				warns = slices.Delete(warns, i, i+1)
			}
			want := []string{f.e.Home.Config() + ": " + tc.err}
			if len(errs) != 0 || tc.err == "" && len(warns) != 0 || tc.err != "" && !slices.Equal(warns, want) {
				t.Fatalf("errors %q, warnings %q, want warnings %q", errs, warns, want)
			}
		})
	}
}

func TestCheckConfigRoles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, config, err, warn string
		// passed: the model and effort fake has a live pass for, beside none
		passed [2]string
	}{
		{"defaults role harness unknown", "defaults: {roles: {soldier: {harness: nope}}}\n", `defaults.roles.soldier: unknown harness "nope"; list adapters with munsu harness list`, "", [2]string{}},
		{"defaults role harness an adapter", "defaults: {roles: {soldier: {harness: [fake, claude]}}}\n", "", "", [2]string{}},
		{"project role model not a token", "projects: {p: {path: /r, roles: {reviewer: {model: -m}}}}\n", `projects.p.roles.reviewer: model "-m" must match ` + layout.TokenRE.String(), "", [2]string{"-m"}},
		{"project role model a token", "projects: {p: {path: /r, roles: {reviewer: {model: anthropic/opus}}}}\n", "", "", [2]string{"anthropic/opus"}},
		{"project role effort not a token", "projects: {p: {path: /r, roles: {reviewer: {effort: \"hi gh\"}}}}\n", `projects.p.roles.reviewer: effort "hi gh" must match ` + layout.TokenRE.String(), "", [2]string{"", "hi gh"}},
		{"project role effort a token", "projects: {p: {path: /r, roles: {reviewer: {effort: high}}}}\n", "", "", [2]string{"", "high"}},
		{"role in no layout", "defaults: {roles: {painter: {model: m1}}}\n", "", "defaults.roles.painter: no layout has role painter", [2]string{}},
		{"role in a layout", "defaults: {roles: {captain: {model: m1}}}\n", "", "", [2]string{}},
		{"negative max_tasks", "max_tasks: -1\n", "", "max_tasks -1 is not a number >= 1, so every child start is refused; set one such as 16, or remove it, with " + EditConfig, [2]string{}},
		{"positive max_tasks", "max_tasks: 1\n", "", "", [2]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(fakeHarness+keyed), 0o600)
			f.pass(fakeHarness+keyed, [2]string{}, tc.passed)
			errs, warns := CheckConfig(f.e, []byte(tc.config))
			at := f.e.Home.Config() + ": "
			for _, c := range []struct {
				got  []string
				want string
			}{{errs, tc.err}, {warns, tc.warn}} {
				if want := []string{at + c.want}; c.want == "" && len(c.got) != 0 || c.want != "" && !slices.Equal(c.got, want) {
					t.Fatalf("errors %q, warnings %q; want error %q, warning %q", errs, warns, tc.err, tc.warn)
				}
			}
		})
	}
}

func TestCheckLayoutSpawnRoom(t *testing.T) {
	t.Parallel()
	const step = "; raise limits.max_seats with munsu layout edit crew --file PATH, PATH holding the whole new layout, or with --editor; a task started after the edit gets it"
	for _, tc := range []struct{ name, limits, warn string }{
		{"max_seats unset", "", "role worker can spawn, but max_seats 0 leaves no seat past the layout's own 3" + step},
		{"max_seats the layout's own seats", "limits: {max_seats: 3}\n", "role worker can spawn, but max_seats 3 leaves no seat past the layout's own 3" + step},
		{"max_seats past the layout's own seats", "limits: {max_seats: 4}\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			path := f.e.Home.Layouts("crew.yaml")
			errs, warns := CheckLayout(f.e, "crew", []byte(crew+tc.limits))
			warns = slices.DeleteFunc(warns, func(w string) bool { return !strings.HasPrefix(w, path+": ") })
			var want []string
			if tc.warn != "" {
				want = []string{path + ": " + tc.warn}
			}
			if len(errs) != 0 || !slices.Equal(warns, want) {
				t.Fatalf("errors %q, warnings %q, want warnings %q", errs, warns, want)
			}
		})
	}
}

func TestLayoutVerifiesPerKey(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, worktree string
		want           []string
	}{
		{"same keys", "", []string{"munsu harness verify fake --layout duo --project p"}},
		{"another provider", "clone", []string{"munsu harness verify fake --layout duo --project p", "munsu harness verify fake --layout duo --project q"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			os.WriteFile(f.e.Home.Verified(), nil, 0o600)
			q := f.e.Config.Projects["p"]
			q.Worktree = tc.worktree
			f.e.Config.Projects["q"] = q
			if got := LayoutVerifies(f.e, "duo"); !slices.Equal(got, tc.want) {
				t.Fatalf("next %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCheckVerifyStep(t *testing.T) {
	t.Parallel()
	const chk = "name: chk\nroles:\n  soldier: {harness: h2, count: 1, access: write, hand_in: true, prompt: soldier.md}\n  checker: {harness: h2, count: 1, access: read, prompt: reviewer.md}\n"
	for _, tc := range []struct {
		name   string
		verify string
		// broken makes chk fail validation: a write role reports to its read role.
		broken bool
	}{
		{"a layout that loads", "harness h2 has no live pass; run munsu harness verify h2 --project p", false},
		{"a layout with errors", "harness h2 has no live pass; layout chk uses it and has errors; fix it, then run munsu check", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			os.WriteFile(f.e.Home.Harnesses("h2.yaml"), []byte(strings.Replace(fakeHarness, "name: fake", "name: h2", 1)), 0o600)
			l := chk
			if tc.broken {
				l = strings.Replace(chk, "prompt: soldier.md}", "prompt: soldier.md, reports_to: checker}", 1)
			}
			os.WriteFile(f.e.Home.Layouts("chk.yaml"), []byte(l), 0o600)
			if _, err := config.Update(f.e.Home, func(c *config.Config) error {
				p := c.Projects["p"]
				p.Layout = "chk"
				c.Projects["p"] = p
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			_, warns := CheckFiles(f.e)
			if !slices.Contains(warns, tc.verify) {
				t.Fatalf("warnings %q, want %q", warns, tc.verify)
			}
		})
	}
}

func TestCheckLeadHarness(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, version string
		// human: no agent runs munsu; unverified: no harness has a live pass.
		human, unverified bool
		warn              []string
	}{
		{"version_cmd not on PATH", "[munsu-no-such-bin, --version]", false, false, []string{"role soldier", "runs fake", "munsu-no-such-bin", "layout open", "--harness"}},
		{"version_cmd on PATH, a live pass", `[echo, "1.0"]`, false, false, nil},
		{"version_cmd on PATH, no live pass", `[echo, "1.0"]`, false, true, []string{"project p: role soldier: fake has no live pass", "munsu harness verify fake --layout open --project p"}},
		{"outside an agent, no harness installed", "[munsu-no-such-bin, --version]", true, true, []string{"no harness is installed", "munsu harness verify"}},
		{"outside an agent, no live pass", `[echo, "1.0"]`, true, true, []string{"no installed harness has a live pass", "munsu harness verify fake --project p"}},
		{"outside an agent, a live pass", `[echo, "1.0"]`, true, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.e.Sys.Ancestry = func() ([]string, error) { return []string{"fakeagent --session s"}, nil }
			if tc.human {
				f.noOtherHarness()
				f.e.Sys.Ancestry = func() ([]string, error) { return nil, nil }
			}
			if tc.unverified {
				noErr(t, os.WriteFile(f.e.Home.Verified(), nil, 0o600))
			}
			os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(strings.Replace(fakeHarness, `[echo, "1.0"]`, tc.version, 1)), 0o600)
			noErr(t, os.WriteFile(f.e.Home.Layouts("open.yaml"), []byte(strings.NewReplacer("name: duo", "name: open", "soldier:  {harness: fake, ", "soldier:  {").Replace(duo)), 0o600))
			if _, err := config.Update(f.e.Home, func(c *config.Config) error {
				p := c.Projects["p"]
				p.Layout = "open"
				c.Projects["p"] = p
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			c, err := config.Load(f.e.Home)
			noErr(t, err)
			warns := NoLeadHarness(f.e, c)
			if len(warns) != min(len(tc.warn), 1) || slices.ContainsFunc(tc.warn, func(tok string) bool { return !strings.Contains(warns[0], tok) }) {
				t.Fatalf("warnings %q, want one with %q", warns, tc.warn)
			}
		})
	}
}

func TestCheckLayoutHarness(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, harness, err string }{
		{"role names no adapter", "nope", `role soldier: unknown harness "nope"; list adapters with munsu harness list`},
		{"role names an adapter", "fake", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			path := f.e.Home.Layouts("board.yaml")
			noErr(t, os.WriteFile(path, []byte(strings.NewReplacer("name: duo", "name: board", "soldier:  {harness: fake", "soldier:  {harness: "+tc.harness).Replace(duo)), 0o600))
			errs, _ := CheckFiles(f.e)
			var want []string
			if tc.err != "" {
				want = []string{path + ": " + tc.err}
			}
			if !slices.Equal(errs, want) {
				t.Fatalf("errors %q, want %q", errs, want)
			}
		})
	}
}

// TestCheckUnreadableDir: a home dir check reads that is not a dir is an error naming it; one
// that is missing names none.
func TestCheckUnreadableDir(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		dir  func(store.Home) string
		file bool
	}{
		{"plugins a file", func(h store.Home) string { return h.Plugins() }, true},
		{"plugins missing", func(h store.Home) string { return h.Plugins() }, false},
		{"layouts a file", func(h store.Home) string { return h.Layouts() }, true},
		{"layouts missing", func(h store.Home) string { return h.Layouts() }, false},
		{"harnesses a file", func(h store.Home) string { return h.Harnesses() }, true},
		{"harnesses missing", func(h store.Home) string { return h.Harnesses() }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			dir := tc.dir(f.e.Home)
			noErr(t, os.RemoveAll(dir))
			if tc.file {
				noErr(t, os.WriteFile(dir, nil, 0o600))
			}
			errs, _ := CheckFiles(f.e)
			named := slices.ContainsFunc(errs, func(e string) bool { return strings.HasPrefix(e, dir+": ") })
			if named != tc.file || tc.file && !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, "not a directory") }) {
				t.Fatalf("errors %q", errs)
			}
		})
	}
}
