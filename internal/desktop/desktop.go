// Package desktop builds the argv that shows a desktop notification.
package desktop

import (
	"os/exec"
	"runtime"
)

var (
	goos     = runtime.GOOS
	lookPath = exec.LookPath
)

// Argv is the argv that shows a desktop notification of title and body, with a sound only
// when sound is set: osascript on darwin, notify-send elsewhere. Title and body are argv items,
// never part of a script. The rex pane host runs it for its lead's Notify.
func Argv(title, body string, sound bool) ([]string, error) {
	if goos == "darwin" {
		p, err := lookPath("/usr/bin/osascript")
		show := "display notification (item 2 of argv) with title (item 1 of argv)"
		if sound {
			show += ` sound name "Glass"`
		}
		return []string{p, "-e", "on run argv", "-e", show, "-e", "end run", title, body}, err
	}
	p, err := lookPath("notify-send")
	hint := "--hint=boolean:suppress-sound:true"
	if sound {
		hint = "--hint=string:sound-name:message-new-instant"
	}
	return []string{p, hint, "--", title, body}, err
}
