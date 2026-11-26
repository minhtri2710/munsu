package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/minhtri2710/munsu/internal/worktree"
)

const mineYAML = `# my team
name: mine
roles:
  # the writer
  w: {harness: claude, count: 1, access: write, hand_in: true, prompt: soldier.md}
  r: {count: 1, access: read, prompt: reviewer.md} # reads
`

// failsYAML parses and fails validation, since no harness nosuch exists; brokenYAML does not parse.
const (
	failsYAML  = "name: fails\nroles:\n  r: {harness: nosuch, count: 1, access: read, prompt: reviewer.md}\n"
	brokenYAML = "name: broken\nroles: [\n"
)

// PATH holds no harness, so no models_cmd runs.
func layoutHome(t *testing.T, r *rig, config string) string {
	t.Helper()
	if config == "" {
		config = "projects: {app: {path: /src/app}, web: {path: /src/web, roles: {r: {harness: omp}}}}\n"
	}
	write(t, r.h.Config(), []byte(config))
	claude, err := harness.Load("claude", r.h.Harnesses())
	if err != nil {
		t.Fatal(err)
	}
	write(t, r.h.Verified(), []byte("rows:\n"+
		"- {harness: claude, version: \"1\", provider: direct, args: x, date: \"2026-10-23\"}\n"+
		"- {harness: pi, version: \"1\", provider: clone, args: x, date: \"2026-10-23\"}\n"+
		"- {harness: claude, version: \"0\", provider: direct, args: "+claude.ArgsKey("", "", nil)+", date: \"2026-10-23\"}\n"))
	write(t, r.h.Layouts("mine.yaml"), []byte(mineYAML))
	t.Setenv("PATH", t.TempDir()+":/usr/bin:/bin")
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "")
	return r.h.Layouts()
}

func fakeEditor(t *testing.T, edit, during, path string) {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "new.yaml"), []byte(edit))
	script := "cp " + filepath.Join(dir, "new.yaml") + " \"$1\"\n"
	if during != "" {
		write(t, filepath.Join(dir, "during.yaml"), []byte(during))
		script += "cp " + filepath.Join(dir, "during.yaml") + " " + path + "\n"
	}
	write(t, filepath.Join(dir, "ed"), []byte(script))
	t.Setenv("EDITOR", "sh "+filepath.Join(dir, "ed"))
}

func readDir(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		data, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		out[e.Name()] = string(data)
	}
	return out
}

// A row with edit runs $EDITOR writing it over the layout, and during over mine.yaml while the
// editor runs; $HOME in args is the home.
func TestLayoutRefusals(t *testing.T) {
	const bad = "projects: {app: {path: /src/app}}\ndefaults: {layout: mine}\n"
	const zero = "name: mine\nroles:\n  w: {harness: claude, count: 0, access: write, hand_in: true, prompt: soldier.md}\n  r: {count: 1, access: read, prompt: reviewer.md}\n"
	const two = "name: mine\nroles:\n  w: {harness: claude, count: 1, access: write, hand_in: true, prompt: soldier.md}\n  r: {count: 2, access: read, prompt: reviewer.md}\n"
	for _, c := range []struct {
		name, config string
		files        map[string]string
		args         []string
		edit, during string
		refusal      string
	}{
		{"new on a built-in name", "", nil, []string{"new", "solo"}, "", "",
			"layout solo exists; pick another name, or change it with munsu layout edit solo --file PATH, PATH holding the whole new layout, or with --editor"},
		{"new on a user name", "", nil, []string{"new", "mine"}, "", "",
			"layout mine exists; pick another name, or change it with munsu layout edit mine --file PATH, PATH holding the whole new layout, or with --editor"},
		{"new on a free name", "", nil, []string{"new", "team"}, "", "", ""},
		{"new from a null source", "", map[string]string{"src.yaml": "null\n"}, []string{"new", "team", "--from", "src"}, "", "", "not a YAML mapping"},
		{"new from an empty source", "", map[string]string{"src.yaml": ""}, []string{"new", "team", "--from", "src"}, "", "", "not a YAML mapping"},
		{"new from a mapping source", "", map[string]string{"src.yaml": two}, []string{"new", "team", "--from", "src"}, "", "", ""},
		{"new from a source whose name is a list", "", map[string]string{"src.yaml": strings.Replace(two, "name: mine", "name: [x]", 1)},
			[]string{"new", "team", "--from", "src"}, "", "", ""},
		{"new from a source whose name holds a duplicate key", "", map[string]string{"src.yaml": strings.Replace(two, "name: mine", "name: {a: 1, a: 2}", 1)},
			[]string{"new", "team", "--from", "src"}, "", "", ""},
		{"new from a source with no name", "", map[string]string{"src.yaml": strings.Replace(two, "name: mine\n", "", 1)}, []string{"new", "team", "--from", "src"}, "", "", ""},
		{"new from a source with a top-level merge key", "", map[string]string{"src.yaml": "<<: {limits: {max_seats: 4}}\n" + two}, []string{"new", "team", "--from", "src"}, "", "", ""},
		{"new from a source with an unknown key", "", map[string]string{"src.yaml": two + "bogus: 1\n"}, []string{"new", "team", "--from", "src"}, "", "",
			"munsu check would report new errors"},
		{"new from a source with a second document", "", map[string]string{"src.yaml": two + "---\n" + two}, []string{"new", "team", "--from", "src"}, "", "", "a second document follows the first"},
		{"new on a 41-character name", "", nil, []string{"new", strings.Repeat("a", 41)}, "", "",
			`layout name "` + strings.Repeat("a", 41) + `" must match ^[a-z0-9][a-z0-9-]{0,39}$; pick one of lowercase letters, digits and dashes`},
		{"new on a 40-character name", "", nil, []string{"new", strings.Repeat("a", 40)}, "", "", ""},
		{"edit on a name with a capital", "", nil, []string{"edit", "Mine", "--editor"}, two, "",
			`layout name "Mine" must match ^[a-z0-9][a-z0-9-]{0,39}$`},
		{"edit on a lowercase name", "", nil, []string{"edit", "mine", "--editor"}, two, "", ""},
		{"rm on a name with a dot", "", nil, []string{"rm", "mine.yaml"}, "", "",
			`layout name "mine.yaml" must match ^[a-z0-9][a-z0-9-]{0,39}$`},
		{"rm on a name of dashes and digits", "", map[string]string{"my-2.yaml": "name: my-2\n"}, []string{"rm", "my-2"}, "", "", ""},
		{"edit without a terminal", "", nil, []string{"edit", "mine"}, "", "",
			"munsu layout edit asks in a form on a terminal; run it in one, or run munsu layout edit mine --file PATH with the whole new file, or --editor"},
		{"edit without a terminal in the editor", "", nil, []string{"edit", "mine", "--editor"}, two, "", ""},
		{"editor unset", "", nil, []string{"edit", "mine", "--editor"}, "", "",
			"--editor opens $VISUAL or $EDITOR and neither is set; set one, or run munsu layout edit mine --file PATH with the whole new file, or munsu layout edit mine on a terminal"},
		{"editor set", "", nil, []string{"edit", "mine", "--editor"}, two, "", ""},
		{"editor adds an error check reports", "", nil, []string{"edit", "mine", "--editor"}, zero, "",
			"mine.yaml not written; munsu check would report new errors:\n$HOME/.munsu/layouts/mine.yaml: role w: count must be at least 1\n"},
		{"editor keeps an error check already reports", "", map[string]string{"mine.yaml": zero}, []string{"edit", "mine", "--editor"},
			strings.Replace(zero, "count: 1", "count: 2", 1), "", ""},
		{"editor while mine.yaml changes", "", nil, []string{"edit", "mine", "--editor"}, two, mineYAML + "# meanwhile\n",
			"mine.yaml not written; it changed while you edited, and your edit is kept in "},
		{"editor while mine.yaml stays", "", nil, []string{"edit", "mine", "--editor"}, two, "", ""},
		{"file with the editor", "", map[string]string{"$HOME/cand.yaml": two}, []string{"edit", "mine", "--file", "$HOME/cand.yaml", "--editor"}, two, "",
			"--file and --editor each give the whole new file; run munsu layout edit mine --file $HOME/cand.yaml, or munsu layout edit mine --editor"},
		{"file without a terminal", "", map[string]string{"$HOME/cand.yaml": two}, []string{"edit", "mine", "--file", "$HOME/cand.yaml"}, "", "", ""},
		{"file names another layout", "", map[string]string{"$HOME/cand.yaml": strings.Replace(two, "name: mine", "name: other", 1)}, []string{"edit", "mine", "--file", "$HOME/cand.yaml"}, "", "",
			"mine.yaml: file mine.yaml names \"other\"; set name: mine in it"},
		{"file with no name", "", map[string]string{"$HOME/cand.yaml": strings.Replace(two, "name: mine\n", "", 1)}, []string{"edit", "mine", "--file", "$HOME/cand.yaml"}, "", "", ""},
		{"file adds an error check reports", "", map[string]string{"$HOME/cand.yaml": zero}, []string{"edit", "mine", "--file", "$HOME/cand.yaml"}, "", "",
			"mine.yaml not written; munsu check would report new errors:\n$HOME/.munsu/layouts/mine.yaml: role w: count must be at least 1\n$HOME/.munsu/layouts/mine.yaml: role w: the hand-in role needs count 1 and access write\nyour edit is kept in $HOME/.munsu/edits/mine-"},
		{"rm of a built-in", "", nil, []string{"rm", "solo"}, "", "",
			"no user layout solo in $HOME/.munsu/layouts/; rm removes user layouts only; list them with munsu layout list"},
		{"rm of a user layout", "", nil, []string{"rm", "mine"}, "", "", ""},
		{"rm of a layout config.yaml names", bad, nil, []string{"rm", "mine"}, "", "",
			"config.yaml names layout mine in defaults.layout, and no built-in has that name; set another layout there with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor, then run munsu layout rm mine"},
		{"rm of a layout a project names", "projects: {app: {path: /src/app, layout: mine}}\n", nil, []string{"rm", "mine"}, "", "",
			"config.yaml names layout mine in projects.app.layout, and no built-in has that name"},
		{"rm of an override config.yaml names", "projects: {app: {path: /src/app}}\ndefaults: {layout: solo}\n",
			map[string]string{"solo.yaml": "name: solo\n"}, []string{"rm", "solo"}, "", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			dir := layoutHome(t, r, c.config)
			for f, body := range c.files {
				if p, ok := strings.CutPrefix(f, "$HOME/"); ok {
					write(t, filepath.Join(r.home, p), []byte(body))
				} else {
					write(t, filepath.Join(dir, f), []byte(body))
				}
			}
			if c.edit != "" {
				fakeEditor(t, c.edit, c.during, filepath.Join(dir, "mine.yaml"))
				r.a.in = strings.NewReader("")
			}
			before := readDir(t, dir)
			args := []string{"layout"}
			for _, a := range c.args {
				args = append(args, strings.ReplaceAll(a, "$HOME", r.home))
			}
			code := r.run(args...)
			var got struct{ Error string }
			json.Unmarshal(r.err.Bytes(), &got)
			if c.refusal == "" {
				if code != 0 {
					t.Fatalf("exit %d: %s", code, r.err.String())
				}
				if cand, ok := c.files["$HOME/cand.yaml"]; ok && readDir(t, dir)["mine.yaml"] != cand {
					t.Errorf("mine.yaml is not the --file input:\n%s", readDir(t, dir)["mine.yaml"])
				}
				if c.args[0] == "new" {
					if l, err := layout.Load(c.args[1], dir); err != nil || l.Name != c.args[1] || len(l.Roles) == 0 ||
						len(c.args) > 2 && (len(l.Roles) != 2 || l.Roles["w"].Count != 1 || l.Roles["r"].Count != 2) ||
						strings.HasPrefix(c.files["src.yaml"], "<<:") && (l.Limits.MaxSeats != 4 || !strings.HasPrefix(readDir(t, dir)[c.args[1]+".yaml"], "<<: {limits: {max_seats: 4}}\n")) {
						t.Errorf("new %s: %v\n%s", c.args[1], err, readDir(t, dir)[c.args[1]+".yaml"])
					}
				}
				return
			}
			if errOut := strings.ReplaceAll(got.Error, r.home, "$HOME"); code != 1 || !strings.Contains(errOut, c.refusal) {
				t.Errorf("exit %d, want 1 and %q in %q", code, c.refusal, errOut)
			}
			if c.during != "" {
				before["mine.yaml"] = c.during
			}
			if after := readDir(t, dir); !reflect.DeepEqual(after, before) {
				t.Errorf("refused %v changed the layouts dir:\n%v\nwant\n%v", c.args, after, before)
			}
		})
	}
}

type layoutOut struct {
	Layout  string
	Changed bool
	Next    []string
}

func runLayout(t *testing.T, r *rig, args ...string) layoutOut {
	t.Helper()
	if code := r.run(append([]string{"layout"}, args...)...); code != 0 {
		t.Fatalf("%v: exit %d: %s", args, code, r.err.String())
	}
	// An accessible form prints on stdout too, before the JSON object.
	var out layoutOut
	if err := json.Unmarshal([]byte(r.out.String()[strings.LastIndex(r.out.String(), "{\n"):]), &out); err != nil {
		t.Fatalf("%v: %v\n%s", args, err, r.out.String())
	}
	return out
}

func verifySteps(name string, hp ...string) []string {
	var out []string
	for i := 0; i < len(hp); i += 2 {
		out = append(out, "munsu harness verify "+hp[i+1]+" --layout "+name+" --project "+hp[i])
	}
	return out
}

func TestLayoutWrites(t *testing.T) {
	r := newRig(t, false)
	dir := layoutHome(t, r, "projects: {app: {path: /src/app}, web: {path: /src/web, roles: {r: {harness: omp}}}}\n")
	os.RemoveAll(dir)

	out := runLayout(t, r, "new", "team")
	data, _ := os.ReadFile(filepath.Join(dir, "team.yaml"))
	if !strings.HasPrefix(string(data), "name: team\nroles:\n") || !strings.Contains(string(data), "prompt: soldier.md") {
		t.Errorf("team.yaml from solo:\n%s", data)
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("layouts dir %v %v", st.Mode(), err)
	}
	if st, err := os.Stat(filepath.Join(dir, "team.yaml")); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("team.yaml %v %v", st.Mode(), err)
	}
	if want := []string{}; !out.Changed || !reflect.DeepEqual(out.Next, want) {
		t.Errorf("new: %+v, want next %q", out, want)
	}

	write(t, filepath.Join(dir, "mine.yaml"), []byte(mineYAML))
	runLayout(t, r, "new", "copy", "--from", "mine")
	if data, _ := os.ReadFile(filepath.Join(dir, "copy.yaml")); string(data) != strings.Replace(mineYAML, "name: mine", "name: copy", 1) {
		t.Errorf("copy.yaml:\n%s", data)
	}

	// Accessible huh, roles in name order. Role r: harness none; count x, refused, then 2; the
	// rest kept; no copy. Role w: harness 4 toggles pi, 0 ends; count, access and hand-in kept;
	// model opus; effort 4 = high after default, low, medium; prompt kept; copy it, yes.
	r.a.in, r.a.prompt, r.a.accessible = iotest.OneByteReader(strings.NewReader("0\nx\n2\n\n\n\n\n\n\n4\n0\n\n\n\nopus\n4\n\ny\n")), true, true
	out = runLayout(t, r, "edit", "mine")
	want := `# my team
name: mine
roles:
  # the writer
  w: {harness: [claude, pi], count: 1, access: write, hand_in: true, prompt: mine-w.md, model: opus, effort: high}
  r: {count: 2, access: read, prompt: reviewer.md} # reads
`
	if data, _ := os.ReadFile(filepath.Join(dir, "mine.yaml")); string(data) != want {
		t.Errorf("mine.yaml after the form:\n%s\nwant\n%s", data, want)
	}
	builtin, err := layout.Prompt("soldier.md", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "mine-w.md")); err != nil || string(data) != string(builtin) {
		t.Errorf("mine-w.md is not soldier.md: %v\n%s", err, data)
	}
	if want := verifySteps("mine", "app", "claude", "app", "pi", "web", "omp"); !reflect.DeepEqual(out.Next, want) {
		t.Errorf("edit: next %q, want %q", out.Next, want)
	}
	if !strings.Contains(r.out.String(), "is not a whole number") {
		t.Errorf("count x: no refusal in\n%s", r.out.String())
	}

	// Keeping every answer, r's count a space, changes nothing and writes nothing.
	r.a.in = iotest.OneByteReader(strings.NewReader("0\n \n\n\n\n\n\n\n0\n\n\n\n\n\n\n"))
	if out = runLayout(t, r, "edit", "mine"); out.Changed || out.Next == nil || len(out.Next) != 0 || strings.Contains(r.out.String(), "is not a whole number") {
		t.Errorf("unchanged edit: %+v\n%s", out, r.out.String())
	}

	// The form writes through no alias: a's model is anchored and b's aliases it, or not; role b
	// is an alias of a's mapping. Each role keeps every answer but the one given.
	keep := "0\n\n\n\n\n\n\n\n"
	for _, c := range []struct {
		name, body, in string
		want           map[string]string
	}{
		{"anchored model", "name: alias\nroles:\n  a: {harness: claude, count: 1, access: write, hand_in: true, prompt: soldier.md, model: &m opus}\n" +
			"  b: {harness: claude, count: 1, access: read, prompt: reviewer.md, model: *m}\n", "0\n\n\n\nsonnet\n\n\n\n" + keep,
			map[string]string{"a": "1 sonnet", "b": "1 opus"}},
		{"plain model", "name: alias\nroles:\n  a: {harness: claude, count: 1, access: write, hand_in: true, prompt: soldier.md, model: opus}\n" +
			"  b: {harness: claude, count: 1, access: read, prompt: reviewer.md, model: opus}\n", "0\n\n\n\nsonnet\n\n\n\n" + keep,
			map[string]string{"a": "1 sonnet", "b": "1 opus"}},
		{"role with no count", "name: alias\nroles:\n  a: {harness: claude, access: write, hand_in: true, prompt: soldier.md, model: opus}\n" +
			"  b: {harness: claude, count: 1, access: read, prompt: reviewer.md, model: opus}\n", "0\n\n\n\nsonnet\n\n\n\n" + keep,
			map[string]string{"a": "0 sonnet", "b": "1 opus"}},
		{"aliased role", "name: alias\nroles:\n  a: &c {harness: claude, count: 1, access: read, prompt: reviewer.md}\n  b: *c\n" +
			"  w: {harness: claude, count: 1, access: write, hand_in: true, prompt: soldier.md}\n", keep + "0\n2\n\n\n\n\n\n\n" + keep,
			map[string]string{"a": "1 ", "b": "2 ", "w": "1 "}},
	} {
		t.Run(c.name, func(t *testing.T) {
			write(t, filepath.Join(dir, "alias.yaml"), []byte(c.body))
			r.a.in = iotest.OneByteReader(strings.NewReader(c.in))
			if out := runLayout(t, r, "edit", "alias"); !out.Changed {
				t.Errorf("unchanged: %+v", out)
			}
			data, _ := os.ReadFile(filepath.Join(dir, "alias.yaml"))
			l, err := layout.Load("alias", dir)
			if err != nil {
				t.Fatalf("%v:\n%s", err, data)
			}
			got := map[string]string{}
			for n, role := range l.Roles {
				got[n] = fmt.Sprint(role.Count, " ", role.Model)
			}
			if !reflect.DeepEqual(got, c.want) || strings.Contains(string(data), "count: 0") {
				t.Errorf("roles %v, want %v, and no count written for an unset one:\n%s", got, c.want, data)
			}
		})
	}
	os.Remove(filepath.Join(dir, "alias.yaml"))

	for body, token := range map[string]string{"{": "did not find expected node content", "null\n": "not a YAML mapping"} {
		write(t, filepath.Join(dir, "broken.yaml"), []byte(body))
		if code := r.run("layout", "edit", "broken"); code != 1 || !strings.Contains(r.err.String(), token) ||
			!strings.Contains(r.err.String(), "munsu layout edit broken --file PATH") || !strings.Contains(r.err.String(), "--editor") || !strings.Contains(r.err.String(), "munsu check") {
			t.Errorf("form on %q: exit %d %s", body, code, r.err.String())
		}
		if data, _ := os.ReadFile(filepath.Join(dir, "broken.yaml")); string(data) != body {
			t.Errorf("form on %q wrote:\n%s", body, data)
		}
	}
	os.Remove(filepath.Join(dir, "broken.yaml"))

	r.a.in, r.a.prompt, r.a.accessible = strings.NewReader(""), false, false
	solo := "# mine now\nname: solo\nroles:\n  soldier: {harness: pi, count: 1, access: write, hand_in: true, prompt: soldier.md}\n  reviewer: {count: 1, access: read, prompt: reviewer.md}\n"
	fakeEditor(t, solo, "", "")
	out = runLayout(t, r, "edit", "solo", "--editor")
	if data, _ := os.ReadFile(filepath.Join(dir, "solo.yaml")); string(data) != solo {
		t.Errorf("solo.yaml override:\n%s", data)
	}
	if want := verifySteps("solo", "app", "pi"); !reflect.DeepEqual(out.Next, want) {
		t.Errorf("edit --editor: next %q, want %q", out.Next, want)
	}

	if code := r.run("layout", "rm", "copy"); code != 0 || !strings.Contains(r.out.String(), `"removed": true`) {
		t.Fatalf("rm: exit %d %s%s", code, r.out.String(), r.err.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "copy.yaml")); !os.IsNotExist(err) {
		t.Errorf("copy.yaml still there: %v", err)
	}

	// A running task keeps its copy: edit and rm of its layout warn, name the task, and still succeed.
	r.fixture(t)
	fakeEditor(t, solo+"# again\n", "", "")
	for _, args := range [][]string{{"edit", "solo", "--editor"}, {"rm", "solo"}, {"rm", "mine"}} {
		code := r.run(append([]string{"layout"}, args...)...)
		if warned := strings.Contains(r.err.String(), "layout solo is in use by running task fix.login; each keeps the copy it started with"); code != 0 || warned != (args[1] == "solo") {
			t.Errorf("%v: exit %d, warned %v: %s%s", args, code, warned, r.out.String(), r.err.String())
		}
	}
}

func TestLayoutLead(t *testing.T) {
	t.Setenv("CLICOLOR_FORCE", "1")
	t.Setenv("COLORTERM", "truecolor")
	t.Setenv("TERM", "xterm-256color")
	r := newRig(t, true)
	write(t, r.h.Config(), config.Config{})
	for _, args := range [][]string{{"layout", "show", "solo"}, {"layout", "list"}} {
		if code := r.run(args...); code != 0 || !strings.Contains(r.out.String(), ui.Dim("lead")) {
			t.Errorf("%v: exit %d, no dim lead:\n%q", args, code, r.out.String())
		}
	}
}

func TestConfigEditRoles(t *testing.T) {
	r := newRig(t, false)
	layoutHome(t, r, "labels: {lead: general}\n")
	os.Remove(r.h.Layouts("mine.yaml"))
	// The role form follows, accessible huh: role 4 = reviewer after none, advisor and captain;
	// harness 4 = pi, 1 = claude, 0 ends; model empty; effort 4 = high after default, low and
	// medium. Then 5 = clear role reviewer, listed after it.
	settings := settingsIn(layout.Layouts.List(r.h.Layouts()), false, pane.Tmux, worktree.Direct, "solo")
	for _, c := range []struct {
		in   string
		want map[string]config.Role
	}{
		{settings + "4\n4\n1\n0\n\n4\n", map[string]config.Role{"reviewer": {Harness: config.Names{"claude", "pi"}, Effort: "high"}}},
		{settings + "5\n", nil},
	} {
		r.a.in, r.a.prompt, r.a.accessible = iotest.OneByteReader(strings.NewReader(c.in)), true, true
		if code := r.run("config", "edit"); code != 0 {
			t.Fatalf("exit %d: %s", code, r.err.String())
		}
		got, err := config.Load(r.h)
		if err != nil || len(got.Defaults.Roles)+len(c.want) > 0 && !reflect.DeepEqual(got.Defaults.Roles, c.want) {
			t.Errorf("roles %+v %v, want %+v", got.Defaults.Roles, err, c.want)
		}
	}
}

func TestStartHarness(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	if code := r.run("start", "t2", "--project", "app", "--layout", "solo", "-m", "x", "--dry-run", "--harness", "nope"); code != 1 ||
		!strings.Contains(r.err.String(), `unknown harness \"nope\"`) {
		t.Errorf("--harness nope: exit %d %s", code, r.err.String())
	}
	if r.run("start", "t2", "--project", "app", "--layout", "solo", "-m", "x", "--dry-run", "--harness", "pi"); strings.Contains(r.err.String(), "unknown harness") {
		t.Errorf("--harness pi: %s", r.err.String())
	}
	r.a.in, r.a.accessible = iotest.OneByteReader(strings.NewReader("2\n")), true
	if h, err := r.a.pick([]string{"claude", "pi"}); h != "pi" || err != nil {
		t.Errorf("pick %q %v, want pi", h, err)
	}
}
