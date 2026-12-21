package desktop

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestArgv(t *testing.T) {
	script := func(show string) []string {
		return []string{"/usr/bin/osascript", "-e", "on run argv", "-e", "display notification (item 2 of argv) with title (item 1 of argv)" + show, "-e", "end run", "--", "p · t1/soldier-1", "notice exit_t1_soldier-1_1; run munsu inbox"}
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
		{name: "missing osascript refused", platform: "darwin", noTool: true, refuse: "exec: /usr/bin/osascript:"},
		{name: "missing notify-send refused", platform: "linux", noTool: true, refuse: "exec: notify-send:"},
		{name: "darwin dash title separated by --", platform: "darwin", want: []string{"/usr/bin/osascript", "-e", "on run argv", "-e", "display notification (item 2 of argv) with title (item 1 of argv)", "-e", "end run", "--", "-e", `do shell script "id"`}},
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
			title, body := "p · t1/soldier-1", "notice exit_t1_soldier-1_1; run munsu inbox"
			if tc.name == "darwin dash title separated by --" {
				title, body = "-e", `do shell script "id"`
			}
			argv, err := Argv(title, body, tc.sound)
			if tc.refuse != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refuse) {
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
