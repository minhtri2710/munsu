package service

import (
	"encoding/xml"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	callWait = 10 * time.Second
	// stopWait outlasts the 90s stop bound, for the calls that wait for the watcher to exit.
	stopWait = 100 * time.Second
)

// launchd runs the service as a LaunchAgent in the user's gui domain.
type launchd struct {
	run Run
	dir string
	uid int
}

func (l launchd) name() string { return "launchd" }

func (l launchd) path(label string) string { return filepath.Join(l.dir, label+".plist") }

func (l launchd) target(label string) string { return fmt.Sprintf("gui/%d/%s", l.uid, label) }

func (l launchd) call(timeout time.Duration, argv ...string) error {
	if err := l.run(timeout, argv...); err != nil {
		return failed(argv, err)
	}
	return nil
}

func (l launchd) load(label, path string) error {
	if err := l.call(callWait, "launchctl", "enable", l.target(label)); err != nil {
		return err
	}
	return l.call(callWait, "launchctl", "bootstrap", fmt.Sprintf("gui/%d", l.uid), path)
}

func (l launchd) unload(label string) error {
	return l.call(stopWait, "launchctl", "bootout", l.target(label))
}

// reload has nothing to do: launchd reads a plist only at bootstrap.
func (l launchd) reload() error { return nil }

func (l launchd) bound(label string) bool { return l.loaded(label) }

// stop and kill signal the job, "the specified service" in launchctl(1), not its process group;
// launchd bounds neither by ExitTimeOut, which only a bootout applies, so restart escalates to
// kill itself.
func (l launchd) stop(label string) error {
	return l.call(callWait, "launchctl", "kill", "SIGTERM", l.target(label))
}

func (l launchd) kill(label string) error {
	return l.call(callWait, "launchctl", "kill", "SIGKILL", l.target(label))
}

func (l launchd) start(label string) error {
	return l.call(callWait, "launchctl", "kickstart", l.target(label))
}

func (l launchd) loaded(label string) bool {
	return l.run(callWait, "launchctl", "print", l.target(label)) == nil
}

// render is the plist. AbandonProcessGroup keeps launchd from killing what the watcher started
// when it stops, the seats' pane server included; ExitTimeOut is the 90s stop bound.
func (l launchd) render(u unit) []byte {
	var b strings.Builder
	esc := func(s string) string {
		var e strings.Builder
		xml.EscapeText(&e, []byte(s))
		return e.String()
	}
	str := func(s string) string { return "<string>" + esc(s) + "</string>" }
	key := func(k, v string) { fmt.Fprintf(&b, "\t<key>%s</key>\n\t%s\n", k, v) }
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
`)
	key("Label", str(u.Label))
	args := "<array>\n"
	for _, a := range u.Argv {
		args += "\t\t" + str(a) + "\n"
	}
	key("ProgramArguments", args+"\t</array>")
	env := "<dict>\n"
	for _, kv := range u.Env {
		env += "\t\t<key>" + esc(kv[0]) + "</key>\n\t\t" + str(kv[1]) + "\n"
	}
	key("EnvironmentVariables", env+"\t</dict>")
	key("RunAtLoad", "<true/>")
	key("KeepAlive", "<true/>")
	key("ThrottleInterval", "<integer>10</integer>")
	key("ExitTimeOut", "<integer>90</integer>")
	key("AbandonProcessGroup", "<true/>")
	key("ProcessType", str("Interactive"))
	key("StandardOutPath", str(filepath.Join(u.Root, "watch.log")))
	key("StandardErrorPath", str(filepath.Join(u.Root, "watch.log")))
	b.WriteString("</dict>\n</plist>\n")
	return []byte(b.String())
}

// systemd runs the service as a systemd --user unit.
type systemd struct {
	run Run
	dir string
}

func (d systemd) name() string { return "systemd" }

func (d systemd) unitName(label string) string {
	return "munsu-watch-" + strings.TrimPrefix(label, "munsu.watch.") + ".service"
}

func (d systemd) path(label string) string { return filepath.Join(d.dir, d.unitName(label)) }

func (d systemd) call(timeout time.Duration, args ...string) error {
	argv := append([]string{"systemctl", "--user"}, args...)
	if err := d.run(timeout, argv...); err != nil {
		return failed(argv, err)
	}
	return nil
}

func (d systemd) load(label, _ string) error {
	if err := d.reload(); err != nil {
		return err
	}
	return d.call(callWait, "enable", "--now", d.unitName(label))
}

func (d systemd) unload(label string) error {
	return d.call(stopWait, "disable", "--now", d.unitName(label))
}

func (d systemd) reload() error { return d.call(callWait, "daemon-reload") }

// bound is enabled or active: an enabled unit that is not running still has its wants link, and a
// file that never loaded has neither.
func (d systemd) bound(label string) bool {
	return d.run(callWait, "systemctl", "--user", "is-enabled", "--quiet", d.unitName(label)) == nil || d.loaded(label)
}

// stop returns once the watcher exited, SIGKILLed by systemd after TimeoutStopSec. systemd is no
// killer: systemctl kill signals the whole cgroup by default, the seats' pane server included.
func (d systemd) stop(label string) error { return d.call(stopWait, "stop", d.unitName(label)) }

func (d systemd) start(label string) error { return d.call(callWait, "start", d.unitName(label)) }

func (d systemd) loaded(label string) bool {
	return d.run(callWait, "systemctl", "--user", "is-active", "--quiet", d.unitName(label)) == nil
}

// render is the unit. KillMode=process stops only the watcher, so the seats' pane server,
// started from it and so in its cgroup, outlives a stop; TimeoutStopSec is the 90s stop bound.
// Each value is double-quoted with C escapes, % doubled against specifiers and, in ExecStart,
// $ doubled against expansion.
func (d systemd) render(u unit) []byte {
	var b strings.Builder
	b.WriteString("[Service]\nType=simple\nExecStart=")
	for i, a := range u.Argv {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(quote(strings.ReplaceAll(a, "$", "$$")))
	}
	b.WriteByte('\n')
	for _, kv := range u.Env {
		b.WriteString("Environment=" + quote(kv[0]+"="+kv[1]) + "\n")
	}
	b.WriteString("Restart=always\nRestartSec=10\nKillMode=process\nTimeoutStopSec=90\n\n[Install]\nWantedBy=default.target\n")
	return []byte(b.String())
}

func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\' || c == '"':
			b.WriteString(`\` + string(c))
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\t':
			b.WriteString(`\t`)
		case c < 0x20 || c == 0x7f:
			b.WriteString(`\x` + strconv.FormatUint(uint64(c)|0x100, 16)[1:])
		case c == '%':
			b.WriteString("%%")
		default:
			b.WriteByte(c)
		}
	}
	return b.String() + `"`
}
