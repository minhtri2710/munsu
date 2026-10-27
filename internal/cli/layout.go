package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"charm.land/huh/v2"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

var layoutNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

func layoutName(name string) error {
	if !layoutNameRE.MatchString(name) {
		return fmt.Errorf("layout name %q must match %s; pick one of lowercase letters, digits and dashes", name, layoutNameRE)
	}
	return nil
}

// layoutWriteCmds are layout new, edit and rm, which write and remove user layouts.
func (a *app) layoutWriteCmds() []*cobra.Command {
	dir := func() string { return a.e.Home.Path("layouts") }
	var from string
	add := &cobra.Command{Use: "new <name>", Short: "Copy a layout to a new user layout", Args: args(1, 1), RunE: func(_ *cobra.Command, as []string) error {
		name := as[0]
		if err := layoutName(name); err != nil {
			return err
		}
		if slices.Contains(layout.List(dir()), name) {
			return fmt.Errorf("layout %s exists; pick another name, or change it with munsu layout edit %[1]s --file PATH, PATH holding the whole new layout, or with --editor", name)
		}
		data, _, err := layout.Source(from, dir())
		if errors.Is(err, layout.ErrNoLayout) {
			return err
		}
		doc, err := layoutDoc(data, err)
		if err != nil {
			return fmt.Errorf("layout %s: %w; fix it, then run munsu check", from, err)
		}
		root := doc.Content[0]
		if v := mapValue(root, "name"); v != nil {
			setNode(v, str(name))
		} else {
			root.Content = append([]*yaml.Node{str("name"), str(name)}, root.Content...)
		}
		return a.writeLayout(name, nil, doc, "munsu layout new "+name+" --from "+from)
	}}
	add.Flags().StringVar(&from, "from", "solo", "layout to copy")
	var editor bool
	var file string
	edit := &cobra.Command{Use: "edit <name>", Short: "Edit a layout's roles in a form, or the whole file in $EDITOR or from --file", Args: args(1, 1),
		RunE: func(_ *cobra.Command, as []string) error {
			name := as[0]
			if err := layoutName(name); err != nil {
				return err
			}
			cmd := "munsu layout edit " + name
			if err := editFlags(cmd, editor, file); err != nil {
				return err
			}
			whole := editor || file != ""
			if !whole && !a.prompt {
				return fmt.Errorf("munsu layout edit asks in a form on a terminal; run it in one, or run %s --file PATH with the whole new file, or --editor", cmd)
			}
			var argv []string
			if editor {
				var err error
				if argv, err = editorArgv(cmd); err != nil {
					return err
				}
			}
			data, builtin, err := layout.Source(name, dir())
			if errors.Is(err, layout.ErrNoLayout) {
				return err
			}
			if err != nil {
				return fmt.Errorf("%w; make it a readable file, then run %s", err, editAgain(cmd, file))
			}
			disk := data
			if builtin {
				disk = nil
			}
			if !whole {
				return a.layoutForm(name, disk, data)
			}
			changed, err := a.editFile(file, argv, a.layoutPath(name), disk, data, a.checkLayout(name), cmd)
			if err != nil {
				return err
			}
			a.layoutWrote(name, changed)
			return nil
		}}
	edit.Flags().BoolVar(&editor, "editor", false, "edit the whole file in $VISUAL or $EDITOR")
	edit.Flags().StringVar(&file, "file", "", "replace the whole file with PATH's contents, - for stdin")
	rm := &cobra.Command{Use: "rm <name>", Short: "Remove a user layout", Args: args(1, 1), RunE: func(_ *cobra.Command, as []string) error {
		name := as[0]
		if err := layoutName(name); err != nil {
			return err
		}
		path := a.layoutPath(name)
		// Under the config lock, so no config.yaml writer names the layout between the check and the remove.
		l, err := store.LockConfig(a.e.Home)
		if err != nil {
			return err
		}
		defer l.Unlock()
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("no user layout %s in %s/; rm removes user layouts only; list them with munsu layout list", name, dir())
		} else if err != nil {
			return err
		}
		c, err := store.LoadConfig(a.e.Home)
		if err != nil {
			return fmt.Errorf("%w; fix it, then run munsu layout rm %s", err, name)
		}
		var users []string
		if c.Defaults.Layout == name {
			users = append(users, "defaults.layout")
		}
		for _, p := range slices.Sorted(maps.Keys(c.Projects)) {
			if c.Projects[p].Layout == name {
				users = append(users, "projects."+p+".layout")
			}
		}
		if len(users) > 0 && !slices.Contains(layout.List(""), name) {
			return fmt.Errorf("config.yaml names layout %s in %s, and no built-in has that name; set another layout there with %s, then run munsu layout rm %s",
				name, plugin.Strip(strings.Join(users, ", ")), task.EditConfig, name)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		a.emit(map[string]any{"layout": path, "removed": true}, func(w io.Writer) { fmt.Fprintf(w, "%s %s\n", ui.Good("removed"), path) })
		return nil
	}}
	return []*cobra.Command{add, edit, rm}
}

func (a *app) layoutPath(name string) string { return a.e.Home.Path("layouts", name+".yaml") }

func (a *app) checkLayout(name string) func([]byte) (errs, warns []string) {
	return func(data []byte) ([]string, []string) { return task.CheckLayout(a.e.Home, name, data) }
}

// layoutDoc decodes data, read with err, as a YAML document whose root is a mapping.
func layoutDoc(data []byte, err error) (*yaml.Node, error) {
	doc := &yaml.Node{}
	if err == nil {
		err = yaml.Unmarshal(data, doc)
	}
	if err == nil && (len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode) {
		err = errors.New("not a YAML mapping")
	}
	return doc, err
}

// layoutForm asks each role's keys and writes the keys the Human changed into the layout's
// YAML, so its comments stay. disk is the user file's bytes, nil when data is the built-in's.
func (a *app) layoutForm(name string, disk, data []byte) error {
	again := "munsu layout edit " + name
	l, err := layout.Parse(data)
	var doc *yaml.Node
	if err == nil {
		doc, err = layoutDoc(data, nil)
	}
	if err != nil {
		return fmt.Errorf("layout %s: %w; fix it with %s --file PATH, PATH holding the whole fixed layout, or with --editor, then run munsu check", name, err, again)
	}
	dir := a.e.Home.Path("layouts")
	var copies []string
	written := false
	defer func() {
		if !written {
			for _, p := range copies {
				os.Remove(p)
			}
		}
	}()
	changed := false
	roles := mapValue(doc.Content[0], "roles")
	for i := 0; roles != nil && i+1 < len(roles.Content); i += 2 {
		rn, node := roles.Content[i].Value, roles.Content[i+1]
		if node.Kind != yaml.MappingNode {
			continue
		}
		r, title := l.Roles[rn], "Role "+plugin.Strip(rn)
		hs := []string(slices.Clone(r.Harness))
		if err := a.form(a.harnessField(title+": harnesses (none: config.yaml's or the lead's)", &hs)); err != nil {
			return err
		}
		n := r
		n.Harness = keepOrder(r.Harness, hs)
		count, custom, target := strconv.Itoa(r.Count), false, name+"-"+rn+".md"
		access := []string{"write", "read", "none"}
		if !slices.Contains(access, r.Access) {
			access = append(access, r.Access)
		}
		fields := []huh.Field{huh.NewNote().Title(title),
			huh.NewInput().Title("Count").Value(&count),
			huh.NewSelect[string]().Title("Access").Options(huh.NewOptions(access...)...).Value(&n.Access),
			huh.NewConfirm().Title("Hand-in").Value(&n.HandIn)}
		fields = append(fields, a.modelEffort(n.Harness, &n.Model, &n.Effort)...)
		fields = append(fields, huh.NewInput().Title("Prompt file").Value(&n.Prompt))
		if r.Prompt != target {
			fields = append(fields, huh.NewConfirm().Title("Copy the prompt to "+target+" to customize it").Value(&custom))
		}
		if err := a.form(fields...); err != nil {
			return err
		}
		if custom {
			// An existing file there already holds this role's customized prompt, so it is kept.
			p := filepath.Join(dir, target)
			if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
				body, err := layout.Prompt(n.Prompt, dir)
				if err == nil {
					err = os.MkdirAll(dir, 0o700)
				}
				if err == nil {
					err = store.WriteFile(p, body, 0o600)
				}
				if err != nil {
					return err
				}
				copies = append(copies, p)
			}
			n.Prompt = target
		}
		set := func(key string, was, now string, v *yaml.Node) {
			if was != now {
				setKey(node, key, v)
				changed = true
			}
		}
		var hv *yaml.Node
		switch len(n.Harness) {
		case 0:
		case 1:
			hv = str(n.Harness[0])
		default:
			hv = &yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle}
			for _, h := range n.Harness {
				hv.Content = append(hv.Content, str(h))
			}
		}
		set("harness", fmt.Sprint(r.Harness), fmt.Sprint(n.Harness), hv)
		set("count", strconv.Itoa(r.Count), count, &yaml.Node{Kind: yaml.ScalarNode, Value: count})
		set("access", r.Access, n.Access, orNil(n.Access))
		var hand *yaml.Node
		if n.HandIn {
			hand = &yaml.Node{Kind: yaml.ScalarNode, Value: "true"}
		}
		set("hand_in", strconv.FormatBool(r.HandIn), strconv.FormatBool(n.HandIn), hand)
		set("model", r.Model, n.Model, orNil(n.Model))
		set("effort", r.Effort, n.Effort, orNil(n.Effort))
		set("prompt", r.Prompt, n.Prompt, orNil(n.Prompt))
	}
	if !changed {
		a.layoutWrote(name, false)
		return nil
	}
	if err := a.writeLayout(name, disk, doc, again); err != nil {
		return err
	}
	written = true
	return nil
}

// writeLayout writes doc as layout name only if munsu check passes on it and the user file
// still holds disk, then prints the next steps. again is the command that redoes the write.
func (a *app) writeLayout(name string, disk []byte, doc *yaml.Node, again string) error {
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return err
	}
	path := a.layoutPath(name)
	same, refused, err := writeIfSame(a.e.Home, path, disk, b.Bytes(), func() error {
		return a.passesCheck(path, a.checkLayout(name), b.Bytes(), "fix them, then run "+again+" again")
	})
	if refused != nil {
		return refused
	} else if err != nil {
		return fmt.Errorf("%w; %s is unchanged; fix that, then run %s again", err, filepath.Base(path), again)
	}
	if !same {
		return fmt.Errorf("%s not written; it changed meanwhile; run %s again", filepath.Base(path), again)
	}
	a.layoutWrote(name, true)
	return nil
}

// layoutWrote prints the written layout and, once written, the harness verify command for each
// project and each harness its roles then run, every adapter with a live pass standing in for
// a role with none.
func (a *app) layoutWrote(name string, changed bool) {
	path, steps := a.layoutPath(name), []string{}
	var passed []string
	if v, err := harness.LoadVerified(a.e.Home); err == nil {
		for _, r := range v.Rows {
			passed = append(passed, r.Harness)
		}
	}
	for _, p := range slices.Sorted(maps.Keys(a.e.Config.Projects)) {
		l, err := layout.Load(name, a.e.Home.Path("layouts"))
		if !changed || err != nil {
			break
		}
		l.Apply(a.e.Config, p)
		var hs []string
		for _, r := range l.Roles {
			hs = append(hs, r.Harness...)
			if len(r.Harness) == 0 {
				hs = append(hs, passed...)
			}
		}
		slices.Sort(hs)
		for _, h := range slices.Compact(hs) {
			steps = append(steps, "munsu harness verify "+h+" --layout "+name+" --project "+p)
		}
	}
	a.emit(map[string]any{"layout": path, "changed": changed, "next": steps}, func(w io.Writer) {
		if !changed {
			fmt.Fprintln(w, ui.Dim("nothing changed"))
			return
		}
		fmt.Fprintf(w, "%s %s\n", ui.Good("wrote"), path)
		if len(steps) > 0 {
			for i := range steps {
				steps[i] = plugin.Strip(steps[i])
			}
			fmt.Fprintln(w, a.r().Footer(nil, steps))
		}
	})
}

func str(v string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v} }

// orNil is a string node for v, or nil, which drops the key, when v is empty.
func orNil(v string) *yaml.Node {
	if v == "" {
		return nil
	}
	return str(v)
}

// mapValue is the value of key in mapping m, or nil.
func mapValue(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// setKey sets key in mapping m to v in its place, keeping its comments, or drops it when v is
// nil; a new key goes last.
func setKey(m *yaml.Node, key string, v *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			if v == nil {
				m.Content = slices.Delete(m.Content, i, i+2)
			} else {
				setNode(m.Content[i+1], v)
			}
			return
		}
	}
	if v != nil {
		m.Content = append(m.Content, str(key), v)
	}
}

// setNode gives n v's value, keeping n's comments and position.
func setNode(n, v *yaml.Node) {
	n.Kind, n.Style, n.Tag, n.Value, n.Content, n.Alias = v.Kind, v.Style, v.Tag, v.Value, v.Content, nil
}
