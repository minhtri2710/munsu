package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/config"
)

func TestMachine(t *testing.T) {
	r := newRig(t, false)
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	call := filepath.Join(dir, "ssh-call")
	t.Setenv("SSH_CALL", call)
	for name, script := range map[string]string{
		"ssh": `#!/bin/sh
printf '%s\n' "$@" > "$SSH_CALL"
while [ "$1" != -- ]; do
  [ "$#" -gt 0 ] || exit 255
  shift
done
shift
[ "$#" -eq 2 ] || exit 255
exec sh -c "$2"
`,
		"munsu": `#!/bin/sh
if [ "$1" = stop ]; then
  printf 'remote stop failed\n' >&2
  exit 3
fi
printf '<%s>\n' "$@"
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, r.h.Config(), config.Config{Machines: map[string]string{
		"builder": "app-builder", "runner": "app-runner", "unsafe": "-option",
	}})
	brief := "fix Alice's redirect; $(printf literal)\nthen verify"
	for _, tc := range []struct {
		name, machine, seat string
		args                []string
		code                int
		host, stderr        string
		stdout              []string
	}{
		{"seat cannot run", "builder", "soldier-1", []string{"--", "ls"}, 1, "", "only the lead", nil},
		{"unknown machine", "missing", "", []string{"--", "ls"}, 1, "", "no machine", nil},
		{"unsafe SSH alias", "unsafe", "", []string{"--", "ls"}, 1, "", "SSH host or alias", nil},
		{"missing separator", "builder", "", []string{"ls"}, 1, "", "usage:", nil},
		{"unsupported command", "builder", "", []string{"--", "config", "edit"}, 1, "", "machine commands", nil},
		{"list on builder", "builder", "", []string{"--", "ls", "--json"}, 0, "app-builder", "", []string{"<ls>", "<--json>"}},
		{"different machine", "runner", "", []string{"--", "queue", "cancel", "next"}, 0, "app-runner", "", []string{"<queue>", "<cancel>", "<next>"}},
		{"start with literal brief", "builder", "", []string{"--", "start", "next", "--project", "app", "-m", brief, "--after", "first"},
			0, "app-builder", "", []string{"<start>", "<--project>\n<app>", "<-m>\n<" + brief + ">", "<--after>\n<first>"}},
		{"retain remote error", "builder", "", []string{"--", "stop", "next"}, 3, "app-builder", "remote stop failed", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MUNSU_SEAT", tc.seat)
			if err := os.Remove(call); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if got := r.run(append([]string{"machine", tc.machine}, tc.args...)...); got != tc.code ||
				(tc.stderr == "" && r.err.Len() != 0) || !strings.Contains(r.err.String(), tc.stderr) {
				t.Fatalf("exit %d, want %d; stderr %q", got, tc.code, r.err.String())
			}
			for _, tok := range tc.stdout {
				if !strings.Contains(r.out.String(), tok) {
					t.Errorf("stdout %q is missing %q", r.out.String(), tok)
				}
			}
			called, err := os.ReadFile(call)
			if tc.host == "" {
				if !os.IsNotExist(err) {
					t.Fatalf("ssh called on refusal: %q: %v", called, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, tok := range []string{"-T", "BatchMode=yes", "StrictHostKeyChecking=yes", "ClearAllForwardings=yes", "ForwardAgent=no", "ForwardX11=no", "StdinNull=no", "ForkAfterAuthentication=no", "--\n" + tc.host + "\nexec 3<&0; munsu "} {
				if !strings.Contains(string(called), tok) {
					t.Errorf("SSH arguments %q are missing %q", called, tok)
				}
			}
		})
	}
}
