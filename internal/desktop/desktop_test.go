package desktop

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
)

// Title and body stay argv items, osascript run-handler items or notify-send arguments after
// --, never inside the script; a sound changes only the script or the hint; a missing tool
// refuses with its lookup error.
func TestArgv(t *testing.T) {
	script := func(show string) []string {
		return []string{"/usr/bin/osascript", "-e", "on run argv", "-e", "display notification (item 2 of argv) with title (item 1 of argv)" + show, "-e", "end run", "p · t1/soldier-1", "notice exit_t1_soldier-1_1; run munsu inbox"}
	}
	send := func(hint string) []string {
		return []string{"/usr/bin/notify-send", hint, "--", "p · t1/soldier-1", "notice exit_t1_soldier-1_1; run munsu inbox"}
	}
	for _, tc := range []struct {
		name, platform string
		sound, noTool  bool
		want           []string
		refuse         string
	}{
		{name: "darwin silent", platform: "darwin", want: script("")},
		{name: "darwin sound", platform: "darwin", sound: true, want: script(` sound name "Glass"`)},
		{name: "linux silent", platform: "linux", want: send("--hint=boolean:suppress-sound:true")},
		{name: "linux sound", platform: "linux", sound: true, want: send("--hint=string:sound-name:message-new-instant")},
		{name: "missing osascript refused", platform: "darwin", noTool: true, refuse: "exec: /usr/bin/osascript: executable file not found in $PATH"},
		{name: "missing notify-send refused", platform: "linux", noTool: true, refuse: "exec: notify-send: executable file not found in $PATH"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, l := goos, lookPath
			t.Cleanup(func() { goos, lookPath = g, l })
			goos = tc.platform
			lookPath = func(name string) (string, error) {
				if tc.noTool {
					return "", errors.New("exec: " + name + ": executable file not found in $PATH")
				}
				if filepath.IsAbs(name) {
					return name, nil
				}
				return "/usr/bin/" + name, nil
			}
			argv, err := Argv("p · t1/soldier-1", "notice exit_t1_soldier-1_1; run munsu inbox", tc.sound)
			if tc.refuse != "" {
				if err == nil || err.Error() != tc.refuse {
					t.Fatalf("err %v, want %q", err, tc.refuse)
				}
				return
			}
			if err != nil || !slices.Equal(argv, tc.want) {
				t.Fatalf("argv %q err %v, want %q", argv, err, tc.want)
			}
		})
	}
}
