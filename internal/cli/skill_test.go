package cli

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

// TestSkill: the guide prints plain on and off a TTY, past a config.yaml that does not load,
// as YAML frontmatter and a body under 500 lines that names only live commands.
func TestSkill(t *testing.T) {
	for _, tty := range []bool{false, true} {
		r := newRig(t, tty)
		write(t, filepath.Join(r.home, ".munsu", "config.yaml"), []byte("bogus: [\n"))
		if code := r.run("skill"); code != 0 {
			t.Fatalf("tty=%v: exit %d: %s", tty, code, r.err.String())
		}
		out := r.out.String()
		if strings.Contains(out, "\x1b") || r.err.Len() > 0 {
			t.Errorf("tty=%v: ANSI or stderr: %q", tty, r.err.String())
		}
		rest, ok := strings.CutPrefix(out, "---\n")
		front, body, ok2 := strings.Cut(rest, "\n---\n")
		if !ok || !ok2 {
			t.Fatalf("tty=%v: no frontmatter", tty)
		}
		var fm struct{ Name, Description string }
		dec := yaml.NewDecoder(strings.NewReader(front))
		dec.KnownFields(true)
		if err := dec.Decode(&fm); err != nil || fm.Name != "munsu" || fm.Description == "" || len(fm.Description) > 1024 {
			t.Errorf("tty=%v: frontmatter %+v: %v", tty, fm, err)
		}
		if n := strings.Count(out, "\n"); strings.TrimSpace(body) == "" || n >= 500 {
			t.Errorf("tty=%v: body empty or %d lines", tty, n)
		}
		if bad := unknownCommands(r.a.root(), out); len(bad) > 0 {
			t.Errorf("tty=%v: names no live command: %q", tty, bad)
		}
	}
}

func TestUnknownCommands(t *testing.T) {
	root := (&app{}).root()
	for _, c := range []struct {
		text string
		want []string
	}{
		{"run `munsu frobnicate` now\n```sh\ngit diff | munsu plugin-run x\n```\n", []string{"munsu frobnicate", "munsu plugin-run x"}},
		{"run `munsu layout show` now\n```sh\ngit diff | munsu send lead -\n```\nmunsu never pushes\n", nil},
	} {
		if got := unknownCommands(root, c.text); !slices.Equal(got, c.want) {
			t.Errorf("%q: got %q, want %q", c.text, got, c.want)
		}
	}
}

var commandRef = regexp.MustCompile("munsu((?: [a-z][a-z-]*)+)")

// unknownCommands lists each `munsu <command>` in prose backticks or code lines that resolves
// to no visible command.
func unknownCommands(root *cobra.Command, text string) []string {
	var bad []string
	code := false
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "```") {
			code = !code
			continue
		}
		for _, m := range commandRef.FindAllStringSubmatchIndex(l, -1) {
			if !code && (m[0] == 0 || l[m[0]-1] != '`') {
				continue
			}
			ref := l[m[0]:m[1]]
			if c, _, err := root.Find(strings.Fields(ref)[1:]); err != nil || c.Hidden {
				bad = append(bad, ref)
			}
		}
	}
	return bad
}
