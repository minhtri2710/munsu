package cli

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// A row with in runs on a terminal with that stdin; a row with editor sets $EDITOR to write that
// file. $HOME in args is the home.
func TestConfigRefusals(t *testing.T) {
	const prompts = "prompts: [{file: rules.md, roles: [soldier]}]\n"
	const project = "projects: {app: {path: /src/app}}\n"
	builtins := layout.Layouts.Builtins()
	for _, c := range []struct {
		name, config, in, editor string
		files                    map[string]string
		args                     []string
		refusal, wrote           string
		// during is written over config.yaml while the editor runs.
		during string
	}{
		{"form without a terminal", "", "", "", nil, nil,
			"munsu config edit asks in a form on a terminal; run it in one, or run munsu config edit --file PATH with the whole new file, or --editor", "", ""},
		{"form on a terminal", "", settingsIn(builtins, false, pane.Tmux, worktree.GitWorktree, "solo"), "", nil, nil, "", "worktree: git-worktree", ""},
		{"form left with ctrl+c", "", "\x03", "", nil, nil, "left the form; nothing was changed", "", ""},
		{"form for an unknown project", project, "1\n", "", nil, []string{"--project", "web"},
			`no project \"web\" in config.yaml; list them with munsu config show`, "", ""},
		{"form for a known project", project, settingsIn(builtins, true, pane.Tmux, "", ""), "", nil, []string{"--project", "app"}, "", "host: tmux", ""},
		{"form clears a project's host", "projects: {app: {path: /src/app, host: tmux}}\n", settingsIn(builtins, true, "", "", ""), "", nil, []string{"--project", "app"}, "", "projects: {app: {path: /src/app}}", ""},
		{"form keeps a project's hand-written empty host", "projects: {app: {path: /src/app, host: \"\"}}\n", settingsIn(builtins, true, "", "", "squad"), "", nil, []string{"--project", "app"}, "", `projects: {app: {path: /src/app, host: "", layout: squad}}`, ""},
		{"editor for an unknown project", project, "", project + "max_tasks: 3\n", nil, []string{"--editor", "--project", "web"},
			`no project \"web\" in config.yaml; list them with munsu config show`, "", ""},
		{"editor for a known project", project, "", project + "max_tasks: 3\n", nil, []string{"--editor", "--project", "app"}, "", "max_tasks: 3", ""},
		{"editor adds an error check reports", "", "", prompts, nil, []string{"--editor"},
			"config.yaml not written; munsu check would report new errors:\\n$HOME/.munsu/config.yaml: prompts[0] (rules.md): rules.md is not in $HOME/.munsu/prompts/; add it there, or drop it from prompts with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor", "", ""},
		{"editor keeps an error check already reports", prompts, "", prompts + "max_tasks: 3\n", nil, []string{"--editor"}, "", "max_tasks: 3", ""},
		{"editor names no layout", "", "", "defaults: {layout: nosuch}\n", nil, []string{"--editor"},
			`config.yaml not written; munsu check would report new errors:\n$HOME/.munsu/config.yaml: defaults.layout \"nosuch\" names no built-in or user layout; pick one from munsu layout list and set it with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor`, "", ""},
		{"editor names a built-in layout", "", "", "defaults: {layout: squad}\n", nil, []string{"--editor"}, "", "layout: squad", ""},
		{"file names a layout that fails validation", "", "", "", map[string]string{"layouts/fails.yaml": failsYAML, "$HOME/cand.yaml": "defaults: {layout: fails}\n"}, []string{"--file", "$HOME/cand.yaml"},
			`defaults.layout \"fails\" names a layout that does not load or fails validation`, "", ""},
		{"file names a layout that does not parse", "", "", "", map[string]string{"layouts/broken.yaml": brokenYAML, "$HOME/cand.yaml": "projects: {app: {path: /src/app, layout: broken}}\n"}, []string{"--file", "$HOME/cand.yaml"},
			`projects.app.layout \"broken\" names a layout that does not load or fails validation`, "", ""},
		{"file names a valid user layout", "", "", "", map[string]string{"layouts/mine.yaml": mineYAML, "$HOME/cand.yaml": "defaults: {layout: mine}\n"}, []string{"--file", "$HOME/cand.yaml"}, "", "layout: mine", ""},
		{"form with a plugin quarantined before", "plugins: {enabled: [p1]}\n", settingsIn(builtins, false, pane.Tmux, worktree.GitWorktree, "solo"), "",
			map[string]string{"plugins/p1/plugin.yaml": "name: p1\nhooks: [doctor]\n"}, nil, "", "host: tmux", ""},
		{"form with plugins a file", "", settingsIn(builtins, false, pane.Tmux, worktree.GitWorktree, "solo"), "", map[string]string{"plugins": ""}, nil,
			"the plugins to offer: open $HOME/.munsu/plugins: not a directory; make $HOME/.munsu/plugins a readable dir", "", ""},
		{"form with a config that does not parse", "projects: [\n", "", "", nil, nil,
			"$HOME/.munsu/config.yaml: yaml: line 1: did not find expected node content; fix it with munsu config edit --file PATH, PATH holding the whole fixed file, or with munsu config edit --editor, then run munsu check", "", ""},
		{"editor fixes a config that does not parse", "projects: [\n", "", "max_tasks: 3\n", nil, []string{"--editor"}, "", "max_tasks: 3", ""},
		{"form with a negative max_load", "max_load: -1\n", "", "", nil, nil,
			"$HOME/.munsu/config.yaml: max_load -1 is not a number >= 0; set a load per CPU such as 2, or remove it\"", "", ""},
		{"form with config.yaml a directory", "", "", "", map[string]string{"config.yaml/x": ""}, nil,
			"$HOME/.munsu/config.yaml is not a regular file; make it a readable file, then run munsu check\"", "", ""},
		{"editor with config.yaml a directory", "", "", "max_tasks: 3\n", map[string]string{"config.yaml/x": ""}, []string{"--editor"},
			"$HOME/.munsu/config.yaml is not a regular file; make it a readable file, then run munsu config edit --editor\"", "", ""},
		{"editor fixes a negative max_load", "max_load: -1\n", "", "max_load: 2\n", nil, []string{"--editor"}, "", "max_load: 2", ""},
		{"editor unset", "", "", "", nil, []string{"--editor"},
			"--editor opens $VISUAL or $EDITOR and neither is set; set one, or run munsu config edit --file PATH with the whole new file, or munsu config edit on a terminal", "", ""},
		{"editor set", "", "", "max_tasks: 3\n", nil, []string{"--editor"}, "", "max_tasks: 3", ""},
		{"editor with edits a file", "", "", "max_tasks: 3\n", map[string]string{"edits": ""}, []string{"--editor"},
			"not a directory; config.yaml is unchanged; fix that, then run munsu config edit --editor", "", ""},
		{"editor while config.yaml changes", "max_tasks: 2\n", "", "max_tasks: 3\n", nil, []string{"--editor"},
			"config.yaml not written; it changed while you edited, and your edit is kept in ", "", "max_tasks: 4\n"},
		{"editor while config.yaml stays", "max_tasks: 2\n", "", "max_tasks: 3\n", nil, []string{"--editor"}, "", "max_tasks: 3", ""},
		{"editor writes an unknown key", "", "", "max_lode: 3\n", nil, []string{"--editor"}, "line 1: max_lode is not a key at the top level", "", ""},
		{"editor writes a top-level key under defaults", "", "", "defaults: {max_tasks: 3}\n", nil, []string{"--editor"}, "line 1: max_tasks is not a key under defaults; it goes at the top level", "", ""},
		{"editor writes a known key", "", "", "max_load: 3\n", nil, []string{"--editor"}, "", "max_load: 3", ""},
		{"file with the editor", "", "", "max_tasks: 3\n", map[string]string{"$HOME/cand.yaml": "max_tasks: 3\n"}, []string{"--file", "$HOME/cand.yaml", "--editor"},
			"--file and --editor each give the whole new file; run munsu config edit --file $HOME/cand.yaml, or munsu config edit --editor", "", ""},
		{"file with a second document", "", "", "", map[string]string{"$HOME/cand.yaml": "max_tasks: 3\n---\nmax_tasks: 4\n"}, []string{"--file", "$HOME/cand.yaml"}, "a second document follows the first", "", ""},
		{"file without a terminal", "", "", "", map[string]string{"$HOME/cand.yaml": "max_tasks: 3\n"}, []string{"--file", "$HOME/cand.yaml"}, "", "max_tasks: 3", ""},
		{"file from stdin", "", "max_tasks: 3\n", "", nil, []string{"--file", "-"}, "", "max_tasks: 3", ""},
		{"file fixes a config that does not parse", "projects: [\n", "", "", map[string]string{"$HOME/cand.yaml": "max_tasks: 3\n"}, []string{"--file", "$HOME/cand.yaml"}, "", "max_tasks: 3", ""},
		{"file adds an error check reports", "", "", "", map[string]string{"$HOME/cand.yaml": prompts}, []string{"--file", "$HOME/cand.yaml"},
			"rules.md is not in $HOME/.munsu/prompts/; add it there, or drop it from prompts with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor\\nyour edit is kept in $HOME/.munsu/edits/config-", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			cfg := r.h.Config()
			if c.config != "" {
				write(t, cfg, []byte(c.config))
			}
			for f, body := range c.files {
				if p, ok := strings.CutPrefix(f, "$HOME/"); ok {
					write(t, filepath.Join(r.home, p), []byte(body))
				} else {
					write(t, filepath.Join(r.h.Root, f), []byte(body))
				}
			}
			t.Setenv("VISUAL", "")
			t.Setenv("EDITOR", "")
			if c.editor != "" {
				dir := t.TempDir()
				write(t, filepath.Join(dir, "new.yaml"), []byte(c.editor))
				script := "cp " + filepath.Join(dir, "new.yaml") + " \"$1\"\n"
				if c.during != "" {
					write(t, filepath.Join(dir, "during.yaml"), []byte(c.during))
					script += "cp " + filepath.Join(dir, "during.yaml") + " " + cfg + "\n"
				}
				write(t, filepath.Join(dir, "ed"), []byte(script))
				t.Setenv("EDITOR", "sh "+filepath.Join(dir, "ed"))
				r.a.in = strings.NewReader("")
			}
			if c.in != "" {
				r.a.in, r.a.prompt, r.a.accessible = iotest.OneByteReader(strings.NewReader(c.in)), true, c.in != "\x03"
			}
			args := []string{"config", "edit"}
			for _, a := range c.args {
				args = append(args, strings.ReplaceAll(a, "$HOME", r.home))
			}
			code := r.run(args...)
			got, _ := os.ReadFile(cfg)
			if c.refusal != "" {
				if errOut := strings.ReplaceAll(r.err.String(), r.home, "$HOME"); code != 1 || !strings.Contains(errOut, c.refusal) {
					t.Errorf("exit %d, want 1 and %q in %s", code, c.refusal, errOut)
				}
				if string(got) != cmp.Or(c.during, c.config) {
					t.Errorf("refused edit wrote config.yaml:\n%s", got)
				}
				return
			}
			if code != 0 || !strings.Contains(string(got), c.wrote) || !strings.Contains(r.out.String(), `"changed": true`) {
				t.Errorf("exit %d, want %q in config.yaml:\n%s\n%s%s", code, c.wrote, got, r.out.String(), r.err.String())
			}
			// A project form offers each key's default as the runtime takes it: with no defaults
			// set, host is unset, the worktree direct and the layout writer.
			if out := r.out.String(); c.in != "" && slices.Contains(c.args, "--project") &&
				(strings.Count(out, "default (unset)") != 1 || !strings.Contains(out, "default (direct)") || !strings.Contains(out, "default ("+config.DefaultLayout+")")) {
				t.Errorf("project form defaults, want host unset, worktree direct and layout %s:\n%s", config.DefaultLayout, out)
			}
		})
	}
}

// TestFifoConfig: a config.yaml that is a fifo is refused where each reader of it opens it, not
// waited on.
func TestFifoConfig(t *testing.T) {
	for _, args := range [][]string{{"config", "edit", "--file", "cand.yaml"}, {"config", "show", "--json"}} {
		r := newRig(t, false)
		if err := os.MkdirAll(r.h.Root, 0o700); err != nil || syscall.Mkfifo(r.h.Config(), 0o600) != nil {
			t.Fatal("cannot make the fifo", err)
		}
		write(t, filepath.Join(r.home, "cand.yaml"), []byte("max_tasks: 3\n"))
		args = slices.Clone(args)
		if args[len(args)-1] == "cand.yaml" {
			args[len(args)-1] = filepath.Join(r.home, "cand.yaml")
		}
		code := make(chan int, 1)
		go func() { code <- r.run(args...) }()
		select {
		case c := <-code:
			if c != 1 || !strings.Contains(r.err.String(), "not a regular file") {
				t.Errorf("%v: exit %d, stderr %s", args, c, r.err.String())
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%v waited on the fifo", args)
		}
	}
}

func TestFormKeepsConcurrentWrite(t *testing.T) {
	for _, args := range [][]string{{"config", "edit"}, {"init"}} {
		r := newRig(t, false)
		r.a.cwd = t.TempDir()
		cfg := r.h.Config()
		write(t, cfg, []byte("plugins: {enabled: [p1]}\n"))
		write(t, r.h.Plugins("p1", "plugin.yaml"), []byte("name: p1\nhooks: [doctor]\n"))
		quarantine := func() { write(t, cfg, []byte("plugins: {enabled: [p1], pins: {p1: {quarantine: exec changed}}}\n")) }
		in := settingsIn(layoutNames(t, r.h), false, pane.Tmux, worktree.Direct, "solo")
		r.a.in, r.a.prompt, r.a.accessible = &onRead{iotest.OneByteReader(strings.NewReader(in)), quarantine}, true, true
		code := r.run(args...)
		if got, _ := os.ReadFile(cfg); code != 0 || !strings.Contains(string(got), "quarantine: exec changed") || !strings.Contains(string(got), "host: tmux") {
			t.Errorf("%v: exit %d\n%s%s", args, code, got, r.err.String())
		}
	}
}

func TestRacedConfigNextStep(t *testing.T) {
	const bad, nan = "$HOME/.munsu/config.yaml: yaml: line 1: did not find expected node content",
		"$HOME/.munsu/config.yaml: max_load -1 is not a number >= 0; set a load per CPU such as 2, or remove it"
	for _, c := range []struct {
		args          []string
		during, error string
	}{
		{[]string{"config", "edit"}, "projects: [\n", bad + "; config.yaml is unchanged; fix that, then run munsu config edit again"},
		{[]string{"config", "edit"}, "max_load: -1\n", nan},
		{[]string{"init"}, "projects: [\n", bad + "; fix that, then run munsu init again"},
		{[]string{"init"}, "max_load: -1\n", nan},
		{[]string{"enable", "p1"}, "projects: [\n", bad + "; fix it, then run munsu plugin enable p1"},
		{[]string{"enable", "p1"}, "max_load: -1\n", nan},
		{[]string{"enable", "p1"}, "max_tasks: 3\n", ""},
		{[]string{"disable", "p1"}, "projects: [\n", bad + "; fix it, then run munsu plugin disable p1"},
		{[]string{"disable", "p1"}, "max_tasks: 3\n", ""},
	} {
		t.Run(strings.Join(c.args, " ")+" "+c.during, func(t *testing.T) {
			r := newRig(t, false)
			r.a.cwd = t.TempDir()
			r.plugin(t)
			cfg := r.h.Config()
			during := func() { write(t, cfg, []byte(c.during)) }
			var err error
			if c.args[0] == "config" || c.args[0] == "init" {
				in := settingsIn(layoutNames(t, r.h), false, pane.Tmux, worktree.Direct, "solo")
				r.a.in, r.a.prompt, r.a.accessible = &onRead{iotest.OneByteReader(strings.NewReader(in)), during}, true, true
				r.run(c.args...)
				var out struct{ Error string }
				json.Unmarshal(r.err.Bytes(), &out)
				err = errors.New(out.Error)
			} else {
				noErr(t, r.a.open(openConfig))
				during()
				cmd := r.a.pluginCmd()
				cmd.SetArgs(c.args)
				cmd.SetOut(io.Discard)
				cmd.SilenceErrors, cmd.SilenceUsage = true, true
				err = cmd.Execute()
			}
			if got := strings.ReplaceAll(fmt.Sprint(err), r.home, "$HOME"); got != cmp.Or(c.error, "<nil>") {
				t.Errorf("error %q, want %q", got, c.error)
			}
		})
	}
}

// layoutNames is the layouts h lists, which the forms offer.
func layoutNames(t *testing.T, h store.Home) []string {
	t.Helper()
	names, err := layout.Layouts.List(h.Layouts())
	noErr(t, err)
	return names
}

// settingsIn answers the accessible settings form, whose selects number their options from 1: the
// host, the provider and the layout, layouts listing the layout options. A project form offers
// each key's default first, and "" picks it.
func settingsIn(layouts []string, project bool, host, provider, lay string) string {
	var b strings.Builder
	for _, c := range []struct {
		opts []string
		v    string
	}{{pane.Hosts, host}, {worktree.Names, provider}, {layouts, lay}} {
		if project {
			c.opts = append([]string{""}, c.opts...)
		}
		i := slices.Index(c.opts, c.v)
		if i < 0 {
			panic(fmt.Sprintf("%q is not among %q", c.v, c.opts))
		}
		fmt.Fprintf(&b, "%d\n", i+1)
	}
	return b.String()
}

type onRead struct {
	r io.Reader
	f func()
}

func (o *onRead) Read(p []byte) (int, error) {
	if o.f != nil {
		o.f()
		o.f = nil
	}
	return o.r.Read(p)
}

func TestOffer(t *testing.T) {
	r := newRig(t, false)
	r.a.cwd = t.TempDir()
	r.plugin(t)
	write(t, r.h.Plugins("notify", "plugin.yaml"), []byte("name: notify\nhooks: [doctor]\n"))
	write(t, r.h.Config(), config.Config{})
	// The plugins select then takes 1, the first plugin offered, and 0 to end.
	in := settingsIn(layoutNames(t, r.h), false, pane.Tmux, worktree.Direct, "solo") + "1\n0\n"
	r.a.in, r.a.prompt, r.a.accessible = iotest.OneByteReader(strings.NewReader(in)), true, true
	if code := r.run("config", "edit"); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	got, err := config.Load(r.h)
	noErr(t, err)
	if !slices.Equal(got.Plugins.Enabled, []string{"p1"}) {
		t.Errorf("enabled %v, want [p1]", got.Plugins.Enabled)
	}
}

func TestConfigEditKeepsRefusedEdit(t *testing.T) {
	for _, c := range []struct {
		name, edit, during, refusal string
		args                        []string
	}{
		{"editor, check refuses", "max_lode: 3", "", "config.yaml not written; munsu check would report new errors", []string{"--editor"}},
		{"editor, config.yaml becomes a directory", "max_tasks: 3", "rm \"$HOME/.munsu/config.yaml\"; mkdir \"$HOME/.munsu/config.yaml\"\n",
			"$HOME/.munsu/config.yaml is not a regular file; config.yaml is unchanged and your edit is kept in ", []string{"--editor"}},
		{"file, check refuses", "max_lode: 3", "", "config.yaml not written; munsu check would report new errors", []string{"--file", "$IN"}},
		{"stdin, check refuses", "max_lode: 3", "", "config.yaml not written; munsu check would report new errors", []string{"--file", "-"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			cfg := r.h.Config()
			write(t, cfg, []byte("max_tasks: 2\n"))
			tmp, dir := t.TempDir(), t.TempDir()
			t.Setenv("TMPDIR", tmp)
			in := filepath.Join(dir, "cand.yaml")
			write(t, in, []byte(c.edit+"\n"))
			write(t, filepath.Join(dir, "ed"), []byte("echo '"+c.edit+"' > \"$1\"\n"+c.during))
			t.Setenv("VISUAL", "sh "+filepath.Join(dir, "ed"))
			if !slices.Contains(c.args, "$IN") {
				r.a.in = strings.NewReader(c.edit + "\n")
			}
			args := []string{"config", "edit"}
			for _, a := range c.args {
				args = append(args, strings.ReplaceAll(a, "$IN", in))
			}
			if code := r.run(args...); code != 1 || !strings.Contains(strings.ReplaceAll(r.err.String(), r.home, "$HOME"), c.refusal) {
				t.Fatalf("exit %d, want 1 and %q: %s", code, c.refusal, r.err.String())
			}
			_, after, _ := strings.Cut(r.err.String(), "your edit is kept in ")
			kept, _, _ := strings.Cut(after, ";")
			edits := r.h.Edits()
			data, err := os.ReadFile(kept)
			if err != nil || filepath.Dir(kept) != edits || string(data) != c.edit+"\n" {
				t.Fatalf("kept copy %q: %q %v", kept, data, err)
			}
			if !strings.Contains(r.err.String(), "then run munsu config edit --file "+kept) {
				t.Errorf("no --file retry of %s in %s", kept, r.err.String())
			}
			st, err := os.Stat(kept)
			dst, derr := os.Stat(edits)
			if err != nil || derr != nil || st.Mode().Perm() != 0o600 || dst.Mode().Perm() != 0o700 {
				t.Errorf("kept %v %v, edits/ %v %v", st, err, dst, derr)
			}
			if got, _ := os.ReadFile(cfg); c.during == "" && string(got) != "max_tasks: 2\n" {
				t.Errorf("refused edit wrote config.yaml:\n%s", got)
			}
			if got, err := os.ReadFile(in); err != nil || string(got) != c.edit+"\n" {
				t.Errorf("input changed: %q %v", got, err)
			}
			if ents, _ := os.ReadDir(tmp); len(ents) > 0 {
				t.Errorf("wrote %s in TMPDIR", ents[0].Name())
			}
		})
	}
}

// link is the link's target: "in" a dir in the home, "out" a dir out of it, "file" a file,
// "dangling" nothing; "fifo" puts a FIFO at edits, refused as a non-dir without opening it, and
// "" leaves a real dir.
func TestConfigEditEditsDir(t *testing.T) {
	for _, c := range []struct {
		name, link, edit string
		args             []string
		refusal          string
	}{
		{"editor with edits linked into the home", "in", "max_tasks: 3", []string{"--editor"}, ""},
		{"file with edits linked into the home", "in", "max_tasks: 3", []string{"--file", "$IN"}, ""},
		{"file refused with edits linked into the home", "in", "max_lode: 3", []string{"--file", "$IN"},
			"your edit is kept in $HOME/.munsu/edits/config-"},
		{"editor with edits linked out of the home", "out", "max_tasks: 3", []string{"--editor"}, ""},
		{"file with edits linked to a file", "file", "max_tasks: 3", []string{"--file", "$IN"}, ""},
		{"file with edits a dangling link", "dangling", "max_tasks: 3", []string{"--file", "$IN"}, ""},
		{"file with edits a real dir", "", "max_tasks: 3", []string{"--file", "$IN"}, ""},
		{"file with edits a FIFO", "fifo", "max_tasks: 3", []string{"--file", "$IN"},
			"keep the edit in $HOME/.munsu/edits: it is not a directory; config.yaml is unchanged; fix that, then run munsu config edit --file $IN"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			cfg := r.h.Config()
			write(t, cfg, []byte("max_tasks: 2\n"))
			dir, out := t.TempDir(), t.TempDir()
			in := filepath.Join(dir, "cand.yaml")
			write(t, in, []byte(c.edit+"\n"))
			opened := filepath.Join(dir, "opened")
			write(t, filepath.Join(dir, "ed"), []byte("echo '"+c.edit+"' > \"$1\"\necho \"$1\" > "+opened+"\n"))
			t.Setenv("VISUAL", "sh "+filepath.Join(dir, "ed"))
			r.a.in = strings.NewReader("")
			edits := r.h.Edits()
			write(t, r.h.Prompts("rules.md"), []byte("in the home\n"))
			write(t, filepath.Join(out, "keep.txt"), []byte("out of the home\n"))
			target := map[string]string{"in": "prompts", "out": out, "file": filepath.Join(out, "keep.txt"), "dangling": filepath.Join(out, "gone")}[c.link]
			if c.link == "fifo" {
				noErr(t, syscall.Mkfifo(edits, 0o600))
			} else if c.link != "" {
				noErr(t, os.Symlink(target, edits))
			}
			before := map[string]map[string]string{"prompts": readDir(t, r.h.Prompts()), "out": readDir(t, out)}
			args := []string{"config", "edit"}
			for _, a := range c.args {
				args = append(args, strings.ReplaceAll(a, "$IN", in))
			}
			done := make(chan int, 1)
			go func() { done <- r.run(args...) }()
			var code int
			select {
			case code = <-done:
			case <-time.After(10 * time.Second):
				t.Fatalf("config edit %v did not return", c.args)
			}
			errOut := strings.ReplaceAll(strings.ReplaceAll(r.err.String(), r.home, "$HOME"), in, "$IN")
			got, _ := os.ReadFile(cfg)
			if c.refusal != "" && (code != 1 || !strings.Contains(errOut, c.refusal) || string(got) != "max_tasks: 2\n") {
				t.Errorf("exit %d, want 1 and %q in %s\nconfig.yaml:\n%s", code, c.refusal, errOut, got)
			}
			if c.refusal == "" && (code != 0 || string(got) != c.edit+"\n") {
				t.Errorf("exit %d, config.yaml:\n%s%s", code, got, errOut)
			}
			if note := fmt.Sprintf("warning: removed the link $HOME/.munsu/edits to %q; munsu keeps edits in a real dir there\n", target); target != "" && !strings.Contains(errOut, note) {
				t.Errorf("no %q in %s", note, errOut)
			}
			if fi, err := os.Lstat(edits); err != nil {
				t.Error(err)
			} else if c.link == "fifo" && fi.Mode().Type() != fs.ModeNamedPipe {
				t.Errorf("edits is %v, want the FIFO left as it was", fi.Mode())
			} else if c.link != "fifo" && (!fi.IsDir() || fi.Mode().Perm() != 0o700) {
				t.Errorf("edits is %v, want a 0700 dir", fi.Mode())
			}
			if after := map[string]map[string]string{"prompts": readDir(t, r.h.Prompts()), "out": readDir(t, out)}; !reflect.DeepEqual(after, before) {
				t.Errorf("the link's target changed:\n%v\nwant\n%v", after, before)
			}
			if p, err := os.ReadFile(opened); slices.Contains(c.args, "--editor") && (err != nil || filepath.Dir(strings.TrimSpace(string(p))) != edits) {
				t.Errorf("editor opened %q %v, want a copy in %s", p, err, edits)
			}
			ents, _ := os.ReadDir(edits)
			if c.refusal == "" && len(ents) > 0 {
				t.Errorf("left %s in %s", ents[0].Name(), edits)
			}
			if c.refusal != "" && c.link != "fifo" && (len(ents) != 1 || !strings.Contains(errOut, ents[0].Name())) {
				t.Errorf("kept %v in %s, want the copy %s names", ents, edits, errOut)
			}
		})
	}
}

func TestConfigWritersWaitForLock(t *testing.T) {
	const other = "max_tasks: 2\nlabels: {lead: other}\n"
	for _, c := range []struct {
		name string
		args []string
		form bool
		code int
		want string
		// layout, when set, is what the other writer does to the user layout the --file names,
		// "removed" or "kept", in place of changing config.yaml.
		layout string
	}{
		{"form", []string{"config", "edit"}, true, 0, "host: tmux", ""},
		{"init", []string{"init"}, true, 0, "host: tmux", ""},
		{"editor", []string{"config", "edit", "--editor"}, false, 1, "", ""},
		{"file naming a layout removed meanwhile", []string{"config", "edit", "--file", "c.yaml"}, false, 1, "", "removed"},
		{"file naming a layout kept meanwhile", []string{"config", "edit", "--file", "c.yaml"}, false, 0, "", "kept"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			// --file c.yaml reads from the process cwd.
			r.a.cwd = t.TempDir()
			t.Chdir(r.a.cwd)
			cfg := r.h.Config()
			write(t, cfg, []byte("max_tasks: 2\n"))
			mine := r.h.Layouts("mine.yaml")
			write(t, mine, []byte(mineYAML))
			write(t, "c.yaml", []byte("max_tasks: 2\ndefaults: {layout: mine}\n"))
			if c.form {
				in := settingsIn(layoutNames(t, r.h), false, pane.Tmux, worktree.Direct, "solo")
				r.a.in, r.a.prompt, r.a.accessible = iotest.OneByteReader(strings.NewReader(in)), true, true
			} else {
				dir := t.TempDir()
				write(t, filepath.Join(dir, "ed"), []byte("echo 'max_tasks: 3' > \"$1\"\n"))
				t.Setenv("VISUAL", "sh "+filepath.Join(dir, "ed"))
				r.a.in = strings.NewReader("")
			}
			lk, err := config.Lock(r.h)
			noErr(t, err)
			done := make(chan int)
			go func() { done <- r.run(c.args...) }()
			select {
			case code := <-done:
				t.Fatalf("exit %d while another writer held the lock: %s", code, r.err.String())
			case <-time.After(300 * time.Millisecond):
			}
			kept := "lead: other"
			switch c.layout {
			case "removed":
				os.Remove(mine)
				kept = "max_tasks: 2\n"
			case "kept":
				kept = "layout: mine"
			default:
				write(t, cfg, []byte(other))
			}
			lk.Unlock()
			code := <-done
			got, _ := os.ReadFile(cfg)
			if code != c.code || !strings.Contains(string(got), kept) || !strings.Contains(string(got), c.want) || c.layout == "removed" && string(got) != kept {
				t.Fatalf("exit %d, want %d and %q in config.yaml:\n%s\n%s", code, c.code, c.want, got, r.err.String())
			}
		})
	}
}

func TestConfigShowGolden(t *testing.T) {
	const cfg = "defaults: {host: tmux, layout: solo, roles: {reviewer: {harness: [pi, claude], effort: high}}}\nlabels: {lead: general}\nmax_load: 2\n" +
		"machines: {runner: app-runner, builder: app-builder}\n" +
		"prompts: [{file: rules.md, roles: [soldier]}]\nprojects:\n  app: {path: $HOME/src/app}\n" +
		"  scratch: {path: /private/var/folders/ld/_87cbjv92b97mzw2z2g_z0dr0000gp/T/tmp.RgCs6zv0bd, base: dev, roles: {soldier: {model: opus}}, " +
		"layout: isolated, cache_env: [GOCACHE], copy_ignored: [.env]}\n"
	for _, c := range []struct {
		name  string
		tty   bool
		width int
	}{{"config-show-80.tty.golden", true, 80}, {"config-show-120.tty.golden", true, 120}, {"config-show.json.golden", false, 0}} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.tty)
			r.a.width = c.width
			r.fixture(t)
			write(t, r.h.Config(), []byte(strings.ReplaceAll(cfg, "$HOME", r.home)))
			if code := r.run("config", "show"); code != 0 {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			golden(t, c.name, strings.ReplaceAll(r.out.String(), r.home, "$HOME"))
		})
	}
}

// TestConfigShowLimits: a limit the file holds is set, also a run_rings of 0, which is not absent, or
// of 5, the default written out; and so is a chat_model.
func TestConfigShowLimits(t *testing.T) {
	for rings, model := range map[string]string{"0": "p/m", "5": "''"} {
		r := newRig(t, false)
		r.fixture(t)
		write(t, r.h.Config(), []byte("defaults: {run_rings: "+rings+", chat_model: "+model+"}\nmax_run_tasks: 3\n"))
		code := r.run("config", "show")
		out := strings.Join(strings.Fields(r.out.String()), "")
		if code != 0 || !strings.Contains(out, `"run_rings":{"value":`+rings+`,"source":"set"}`) || strings.Contains(out, `"chat_model":{"value":"p/m","source":"set"}`) != (model == "p/m") || !strings.Contains(out, `"max_run_tasks":{"value":3,"source":"set"}`) {
			t.Fatalf("run_rings %s: exit %d: %s%s", rings, code, r.out.String(), r.err.String())
		}
	}
}

func TestDoctorGolden(t *testing.T) {
	for _, c := range []struct {
		name         string
		width        int
		tty, failing bool
	}{
		{"config-doctor.json.golden", 0, false, false},
		{"config-doctor-80.tty.golden", 80, true, true},
		{"config-doctor-120.tty.golden", 120, true, true},
		{"config-doctor-120.color.golden", 120, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if strings.HasSuffix(c.name, ".color.golden") {
				t.Setenv("CLICOLOR_FORCE", "1")
				t.Setenv("COLORTERM", "truecolor")
				t.Setenv("TERM", "xterm-256color")
			}
			r := newRig(t, c.tty)
			r.fixture(t)
			r.a.width = c.width
			// A harness that passed for each project, so no note says a start would refuse.
			write(t, r.h.Harnesses("fake.yaml"), []byte("name: fake\nversion_cmd: [echo, \"1.0\"]\ncommand: [fakeagent]\nisolate: {argv: [--isolate]}\n"))
			a, err := harness.Load("fake", r.h.Harnesses())
			noErr(t, err)
			fp := a.ArgsKey("", "", nil)
			write(t, r.h.Verified(), []byte("rows:\n- {harness: fake, version: \"1.0\", provider: direct, args: "+fp+"}\n- {harness: fake, version: \"1.0\", provider: nope, args: "+fp+"}\n"))
			if c.failing {
				// Project x's name carries an OSC 52 that no render may pass on.
				write(t, r.h.Config(), []byte("labels: {lead: general}\ndefaults: {host: tmux}\n"+
					`projects: {app: {path: `+r.home+`}, web: {path: `+r.home+`, worktree: nope}, "x\e]52;c;cGF3bmVk\a": {path: `+r.home+`}}`+"\n"))
				os.Remove(r.h.WatchBeat())
			}
			if code := r.run("doctor"); code != map[bool]int{true: 1}[c.failing] {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			golden(t, c.name, strings.ReplaceAll(r.out.String(), r.home, "$HOME"))
		})
	}
}

func TestRepoProjectSymlink(t *testing.T) {
	for _, link := range []bool{true, false} {
		r := newRig(t, false)
		repo, err := filepath.EvalSymlinks(t.TempDir())
		noErr(t, err)
		if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
			t.Fatalf("%s %v", out, err)
		}
		path := repo
		if link {
			path = filepath.Join(t.TempDir(), "link")
			noErr(t, os.Symlink(repo, path))
		}
		write(t, r.h.Config(), []byte("defaults: {host: tmux, worktree: direct, layout: solo}\nlabels: {lead: general}\nprojects: {app: {path: "+path+"}}\n"))
		noErr(t, os.Mkdir(filepath.Join(repo, "sub"), 0o700))
		r.a.cwd = filepath.Join(path, "sub")
		if code := r.run("init"); code != 0 || !strings.Contains(r.out.String(), `"project": "app"`) || !strings.Contains(r.out.String(), `"changed": false`) {
			t.Errorf("link %v: exit %d\n%s%s", link, code, r.out.String(), r.err.String())
		}
	}
}

func TestConfigRoleKeyWarns(t *testing.T) {
	r := newRig(t, false)
	write(t, r.h.Harnesses("bare.yaml"), []byte("name: bare\nversion_cmd: [echo, \"1.0\"]\ncommand: [bare]\nisolate: {argv: [--isolate]}\nprompt_arg: [\"{prompt}\"]\n"))
	t.Setenv("VISUAL", "")
	const edit = "defaults: {roles: {scout: {harness: bare, effort: high}}}\n"
	fakeEditor(t, edit, "", r.h.Config())
	r.a.in = strings.NewReader("")
	if code := r.run("config", "edit", "--editor"); code != 0 {
		t.Fatalf("config edit --editor exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	if got, _ := os.ReadFile(r.h.Config()); !strings.Contains(string(got), "effort: high") {
		t.Errorf("config.yaml not written:\n%s", got)
	}
	if !strings.Contains(r.out.String(), "has no effort key") {
		t.Errorf("the edit hid check's warning: %s", r.out.String())
	}
	r.out.Reset()
	if code := r.run("check", "--json"); code != 0 {
		t.Fatalf("check exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	var c struct{ Errors, Warnings []string }
	noErr(t, json.Unmarshal(r.out.Bytes(), &c))
	if w := strings.Join(c.Warnings, "\n"); len(c.Errors) != 0 || !strings.Contains(w, "role scout") || !strings.Contains(w, "harness bare") || !strings.Contains(w, `effort "high"`) || !strings.Contains(w, "defaults.roles.scout") {
		t.Errorf("errors %q, warnings %q", c.Errors, c.Warnings)
	}
	r.out.Reset()
	neg := filepath.Join(t.TempDir(), "neg.yaml")
	write(t, neg, []byte("max_tasks: -1\n"))
	if code := r.run("config", "edit", "--file", neg, "--json"); code != 0 || !strings.Contains(r.out.String(), `"changed": true`) || !strings.Contains(r.out.String(), "max_tasks -1") {
		t.Fatalf("config edit --file exit %d: %s%s", code, r.out.String(), r.err.String())
	}
}

// TestFormRefusedLayout: config edit's form names each layout start refuses, with its own cause. One
// it leaves out is "not offered"; the preselected value, which it keeps selectable, is named as
// such, and can be kept. A project's inherited default stays reachable as "default (...)", so that
// option and its warning name the refusal and its cause.
func TestFormRefusedLayout(t *testing.T) {
	builtins := layout.Layouts.Builtins()
	for _, c := range []struct {
		name, current, pick, kept, how, other string
		project                               bool
	}{
		{"current layout refused", "fails", "fails", "fails", "preselected", "broken", false},
		{"current layout valid", "solo", "solo", "", "", "fails", false},
		{"inherited default refused", "fails", "", "fails", "inherited default", "broken", true},
		{"inherited default missing", "nosuch", "", "nosuch", "inherited default", "fails", true},
		{"inherited default valid", "solo", "", "", "", "fails", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			cfg, args := "defaults: {layout: "+c.current+"}\n", []string{"config", "edit"}
			if c.project {
				cfg, args = cfg+"projects: {app: {path: /src/app}}\n", append(args, "--project", "app")
			}
			write(t, r.h.Config(), []byte(cfg))
			write(t, r.h.Layouts("fails.yaml"), []byte(failsYAML))
			write(t, r.h.Layouts("broken.yaml"), []byte(brokenYAML))
			opts := builtins
			if c.current == "fails" && !c.project {
				opts = append(slices.Clone(builtins), "fails")
			}
			in := settingsIn(opts, c.project, pane.Tmux, worktree.GitWorktree, c.pick)
			r.a.in, r.a.prompt, r.a.accessible = iotest.OneByteReader(strings.NewReader(in)), true, true
			code := r.run(args...)
			got, _ := os.ReadFile(r.h.Config())
			errOut := r.err.String()
			if code != 0 || !strings.Contains(string(got), "layout: "+c.pick) {
				t.Fatalf("exit %d, want 0 and layout %s kept:\n%s\n%s", code, c.pick, got, errOut)
			}
			cause := map[string]string{"fails": `unknown harness "nosuch"`, "broken": "yaml:", "nosuch": `no layout "nosuch"`}
			for _, w := range []struct{ n, how string }{{c.kept, c.how}, {c.other, "not offered"}} {
				_, line, named := strings.Cut(errOut, "layout "+w.n+" is ")
				line, _, _ = strings.Cut(line, "\n")
				if w.n != "" && (!named || !strings.Contains(line, w.how) || !strings.Contains(line, cause[w.n])) {
					t.Errorf("want layout %s named %s with %q in %s", w.n, w.how, cause[w.n], errOut)
				}
			}
			if strings.Contains(errOut, "layout "+c.current+" is not offered") {
				t.Errorf("the current layout %s is named as not offered, though it is: %s", c.current, errOut)
			}
			if c.project {
				_, opt, _ := strings.Cut(r.out.String(), "default ("+c.current)
				opt, _, _ = strings.Cut(opt, "\n")
				if refused := strings.Contains(opt, "refused"); refused != (c.kept != "") || (refused && !strings.Contains(opt, cause[c.kept])) {
					t.Errorf("default option for %s, want refused %v with %q: %q", c.current, c.kept != "", cause[c.kept], opt)
				}
			}
		})
	}
}
