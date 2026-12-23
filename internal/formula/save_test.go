package formula

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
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
