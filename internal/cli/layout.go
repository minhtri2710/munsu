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
	"sync"

	"charm.land/huh/v2"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

var layoutNameRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`) })

func layoutName(name string) error {
	if !layoutNameRE().MatchString(name) {
		return fmt.Errorf("layout name %q must match %s; pick one of lowercase letters, digits and dashes", name, layoutNameRE())
	}
	return nil
}

func (a *app) layoutWriteCmds() []*cobra.Command {
	dir := func() string { return a.e.Home.Layouts() }
	var from string
	add := &cobra.Command{Use: "new <name>", Short: "Copy a layout to a new user layout", Long: "Copy a layout, solo unless --from names another, to the new user layout <name>.", Args: args(1, 1), Example: `munsu layout new mine
munsu layout new big-review --from council-review`, RunE: func(_ *cobra.Command, as []string) error {
		if err := a.leadOnly("create a layout"); err != nil {
			return err
		}
		name := as[0]
		if err := layoutName(name); err != nil {
			return err
		}
		names, err := layout.Layouts.List(dir())
		if err != nil {
			return err
		}
		if slices.Contains(names, name) {
			return fmt.Errorf("layout %s exists; pick another name, or change it with munsu layout edit %[1]s --file PATH, PATH holding the whole new layout, or with --editor", name)
		}
		data, _, err := layout.Source(from, dir())
		if errors.Is(err, layout.ErrNoLayout) {
			return err
		}
		var root *yaml.Node
		if err == nil {
			root, err = layoutMapping(data)
		}
		if err != nil {
			return fmt.Errorf("layout %s: %w; fix it, then run munsu check", from, err)
		}
		named := *root
		named.Content = slices.Clone(root.Content)
		i := 0
		for i < len(named.Content) && named.Content[i].Value != "name" {
			i += 2
		}
		v := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}
		if i < len(named.Content) {
			// The anchor stays, so an alias of the old name still has its anchor to resolve.
			v.Anchor = named.Content[i+1].Anchor
			named.Content[i+1] = v
		} else {
			named.Content = append(named.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "name"}, v)
		}
		if data, err = store.EditYAML(data, root, &named); err != nil {
			return err
		}
		return a.writeLayout(name, nil, data, "munsu layout new "+name+" --from "+from)
	}}
	add.Flags().StringVar(&from, "from", layout.Solo, "layout to copy")
	var editor bool
	var file string
	edit := &cobra.Command{Use: "edit <name>", Short: "Edit a layout's roles in a form, or the whole file in $EDITOR or from --file",
		Long: "Edit the roles of layout <name> in a form, or the whole file in $EDITOR or from --file.", Args: args(1, 1),
		Example: `# edit only a layout that exists: make yours with layout new first
munsu layout new mine
munsu layout edit mine
# a built-in: the write makes a user file that overrides it
munsu layout edit solo
# edit the YAML in $EDITOR; an invalid file is refused
munsu layout edit mine --editor
# off a terminal: write the whole new file, then apply it (- reads stdin)
munsu layout edit mine --file new-mine.yaml`,
		RunE: func(_ *cobra.Command, as []string) error {
			if err := a.leadOnly("edit a layout"); err != nil {
				return err
			}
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
				if argv, err = a.editorArgv(cmd); err != nil {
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
			path := a.layoutPath(name)
			changed, _, err := a.editFile(file, argv, path, func() ([]byte, error) { return os.ReadFile(path) }, disk, data, a.checkLayout(name), cmd)
			if err != nil {
				return err
			}
			a.layoutWrote(name, changed)
			if changed {
				a.warnLayoutTasks(name, "edit")
			}
			return nil
		}}
	edit.Flags().BoolVar(&editor, "editor", false, "edit the whole file in $VISUAL or $EDITOR")
	edit.Flags().StringVar(&file, "file", "", "replace the whole file with PATH's contents, - for stdin")
	rm := &cobra.Command{Use: "rm <name>", Short: "Remove a user layout", Long: "Remove the user layout <name>.", Args: args(1, 1), Example: `munsu layout rm mine`, RunE: func(_ *cobra.Command, as []string) error {
		if err := a.leadOnly("remove a layout"); err != nil {
			return err
		}
		name := as[0]
		if err := layoutName(name); err != nil {
			return err
		}
		path := a.layoutPath(name)
		// Under the config lock, so no config.yaml writer names the layout between the check and
		// the remove.
		l, err := config.Lock(a.e.Home)
		if err != nil {
			return err
		}
		defer l.Unlock()
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("no user layout %s in %s/; rm removes user layouts only; list them with munsu layout list", name, dir())
		} else if err != nil {
			return err
		}
		c, err := config.Load(a.e.Home)
		if err != nil {
			return fmt.Errorf("%w; fix it, then run munsu layout rm %s", err, name)
		}
		var users []string
		if c.Defaults.Layout == name {
			users = append(users, task.DefaultLayoutKey)
		}
		for _, p := range slices.Sorted(maps.Keys(c.Projects)) {
			if c.Projects[p].Layout == name {
				users = append(users, task.LayoutKey(p))
			}
		}
		if len(users) > 0 && !slices.Contains(layout.Layouts.Builtins(), name) {
			return fmt.Errorf("config.yaml names layout %s in %s, and no built-in has that name; set another layout there with %s, then run munsu layout rm %s",
				name, esc.Strip(strings.Join(users, ", ")), task.EditConfig, name)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		a.emit(map[string]any{"layout": path, "removed": true}, func(w io.Writer) { fmt.Fprintf(w, "%s %s\n", ui.Good("removed"), path) })
		a.warnLayoutTasks(name, "removal")
		return nil
	}}
	return []*cobra.Command{add, edit, rm}
}

func (a *app) layoutPath(name string) string { return a.e.Home.Layouts(name + ".yaml") }

func (a *app) checkLayout(name string) func([]byte) (errs, warns []string) {
	return func(data []byte) ([]string, []string) { return task.CheckLayout(a.e, name, data) }
}

// layoutMapping is data's YAML root mapping. It refuses data that is empty or whose root is not
// a mapping, which store.EditYAML would replace whole.
func layoutMapping(data []byte) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("not a YAML mapping")
	}
	return doc.Content[0], nil
}

// disk is the user file's bytes, nil when data is the built-in's.
func (a *app) layoutForm(name string, disk, data []byte) error {
	again := "munsu layout edit " + name
	l, err := layout.ParseNamed(name, data)
	if err == nil {
		_, err = layoutMapping(data)
	}
	if err != nil {
		return fmt.Errorf("layout %s: %w; fix it with %s --file PATH, PATH holding the whole fixed layout, or with --editor, then run munsu check", name, err, again)
	}
	dir := a.e.Home.Layouts()
	var copies []string
	written := false
	defer func() {
		if !written {
			for _, p := range copies {
				os.Remove(p)
			}
		}
	}()
	edited := *l
	edited.Roles = maps.Clone(l.Roles)
	for _, rn := range slices.Sorted(maps.Keys(l.Roles)) {
		r, title := l.Roles[rn], "Role "+esc.Strip(rn)
		hs := []string(slices.Clone(r.Harness))
		if err := a.form(a.harnessField(title+": harnesses (none: config.yaml's or the lead's)", &hs)); err != nil {
			return err
		}
		n := r
		n.Harness = keepOrder(r.Harness, hs)
		count, custom, target := strconv.Itoa(r.Count), false, name+"-"+rn+".md"
		access := slices.Clone(layout.Accesses)
		if !slices.Contains(access, r.Access) {
			access = append(access, r.Access)
		}
		fields := []huh.Field{huh.NewNote().Title(title),
			// An empty count keeps the role's: the accessible form reads an empty line as the
			// default.
			huh.NewInput().Title("Count").Value(&count).Validate(func(s string) error {
				s = strings.TrimSpace(s)
				if _, err := strconv.Atoi(s); s != "" && err != nil {
					return fmt.Errorf("count %q is not a whole number", s)
				}
				return nil
			}),
			huh.NewSelect[layout.Access]().Title("Access").Options(huh.NewOptions(access...)...).Value(&n.Access),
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
		if c, err := strconv.Atoi(strings.TrimSpace(count)); err == nil {
			n.Count = c
		}
		edited.Roles[rn] = n
	}
	out, err := store.EditYAML(data, l, &edited)
	if err != nil {
		return err
	}
	if bytes.Equal(out, data) {
		a.layoutWrote(name, false)
		return nil
	}
	if err := a.writeLayout(name, disk, out, again); err != nil {
		return err
	}
	written = true
	a.warnLayoutTasks(name, "edit")
	return nil
}

// warnLayoutTasks warns of the running tasks that use layout name, which a change leaves as they
// are: a task keeps the copy it started with. It never fails the command.
func (a *app) warnLayoutTasks(name, change string) {
	ts, _ := task.List(a.e)
	var ids []string
	for _, t := range ts {
		if t.Layout != nil && t.Layout.Name == name {
			ids = append(ids, t.ID)
		}
	}
	if len(ids) > 0 {
		a.warn(fmt.Sprintf("layout %s is in use by running %s %s; each keeps the copy it started with, so this %s does not reach it",
			name, task.Plural(len(ids), "task", "tasks"), strings.Join(ids, ", "), change))
	}
}

func (a *app) writeLayout(name string, disk, data []byte, again string) error {
	path := a.layoutPath(name)
	same, refused, err := writeIfSame(a.e.Home, path, func() ([]byte, error) { return os.ReadFile(path) }, disk, data, func() error {
		_, err := a.passesCheck(path, a.checkLayout(name), data, "fix them, then run "+again+" again")
		return err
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

func (a *app) layoutWrote(name string, changed bool) {
	path, steps := a.layoutPath(name), []string{}
	if changed {
		steps = append(steps, task.LayoutVerifies(a.e, name)...)
	}
	a.emit(map[string]any{"layout": path, "changed": changed, "next": steps}, func(w io.Writer) {
		if !changed {
			fmt.Fprintln(w, ui.Dim("nothing changed"))
			return
		}
		fmt.Fprintf(w, "%s %s\n", ui.Good("wrote"), path)
		if len(steps) > 0 {
			for i := range steps {
				steps[i] = esc.Strip(steps[i])
			}
			fmt.Fprintln(w, a.r().Footer(nil, steps))
		}
	})
}
