package service

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

const (
	callWait = 10 * time.Second
	// startWait outlasts ThrottleInterval and RestartSec, 10s, for the calls that wait for the
	// watcher to start: such a call waits out a throttled spawn.
	startWait = 30 * time.Second
	// stopBound is how long the manager lets a stopped watcher run before it SIGKILLs it:
	// launchd's ExitTimeOut, which launchd caps at 60, and systemd's TimeoutStopSec.
	stopBound = 60 * time.Second
	// stopWait outlasts the stop bound, for the calls that wait for the watcher to exit.
	stopWait = stopBound + 10*time.Second
	// exitWait bounds the wait for a stopped watcher to exit: the stop bound and a beat.
	exitWait = stopBound + 5*time.Second
	// killWait bounds the wait for a watcher to exit after launchd's SIGKILL.
	killWait = 10 * time.Second
)

// errStuck is a stopped watcher that did not exit.
var errStuck = errors.New("the watcher did not exit after its stop")

// launchd runs the service as a LaunchAgent in the user's gui domain, its plist in the user's
// LaunchAgents dir.
type launchd struct {
	run  Run
	home string
	uid  int
}

func (l launchd) name() string { return "launchd" }

func (l launchd) path(label string) string {
	return filepath.Join(l.home, "Library", "LaunchAgents", label+".plist")
}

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

// stop and settle signal the job, "the specified service" in launchctl(1), not its process
// group; launchd bounds neither by ExitTimeOut, which only a bootout applies, so settle SIGKILLs
// a watcher that has not exited within exitWait itself.
func (l launchd) stop(label string) error {
	return l.call(callWait, "launchctl", "kill", "SIGTERM", l.target(label))
}

func (l launchd) settle(label string, exited func(time.Duration) bool) error {
	if exited(exitWait) {
		return nil
	}
	if err := l.call(callWait, "launchctl", "kill", "SIGKILL", l.target(label)); err != nil {
		return err
	}
	if exited(killWait) {
		return nil
	}
	return errStuck
}

func (l launchd) start(label string) error {
	return l.call(startWait, "launchctl", "kickstart", l.target(label))
}

func (l launchd) loaded(label string) bool {
	return l.run(callWait, "launchctl", "print", l.target(label)) == nil
}

// render is the plist. AbandonProcessGroup keeps launchd from killing what the watcher started
// when it stops, the seats' pane server included; ExitTimeOut is the stop bound.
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
	key("ExitTimeOut", fmt.Sprintf("<integer>%d</integer>", stopBound/time.Second))
	key("AbandonProcessGroup", "<true/>")
	key("ProcessType", str("Interactive"))
	key("StandardOutPath", str(u.Home.WatchLog()))
	key("StandardErrorPath", str(u.Home.WatchLog()))
	b.WriteString("</dict>\n</plist>\n")
	return []byte(b.String())
}

// errFormat is a file that is not munsu's own render.
var errFormat = errors.New("not munsu's registration format")

// parse reads the plist render writes: its label, program arguments, environment and, from
// StandardOutPath, its root. Anything else in the file is left to the caller's byte check.
func (launchd) parse(data []byte) (unit, error) {
	var u unit
	d := xml.NewDecoder(bytes.NewReader(data))
	var path []string
	var key, envKey, text string
	for {
		tok, err := d.Token()
		if err == io.EOF {
			return u, nil
		}
		if err != nil {
			return unit{}, errFormat
		}
		switch t := tok.(type) {
		case xml.StartElement:
			path, text = append(path, t.Name.Local), ""
		case xml.CharData:
			text += string(t)
		case xml.EndElement:
			path = path[:len(path)-1]
			switch n := len(path); {
			case t.Name.Local == "key" && n == 2:
				key = text
			case t.Name.Local == "key" && n == 3:
				envKey = text
			case t.Name.Local != "string":
			case n == 2 && key == "Label":
				u.Label = text
			case n == 2 && key == "StandardOutPath":
				u.Home = store.Home{Root: filepath.Dir(text)}
			case n == 3 && key == "ProgramArguments":
				u.Argv = append(u.Argv, text)
			case n == 3 && key == "EnvironmentVariables":
				u.Env = append(u.Env, [2]string{envKey, text})
			}
		}
	}
}

// systemd runs the service as a systemd --user unit, its file in the user's systemd user dir.
type systemd struct {
	run  Run
	home string
}

func (d systemd) name() string { return "systemd" }

func (d systemd) unitName(label string) string {
	return "munsu-watch-" + strings.TrimPrefix(label, "munsu.watch.") + ".service"
}

func (d systemd) path(label string) string {
	return filepath.Join(d.home, ".config", "systemd", "user", d.unitName(label))
}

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
	return d.call(startWait, "enable", "--now", d.unitName(label))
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

// stop returns once the watcher exited, SIGKILLed by systemd after TimeoutStopSec, the stop
// bound. settle signals nothing: systemctl kill signals the whole cgroup by default, the seats'
// pane server included.
func (d systemd) stop(label string) error { return d.call(stopWait, "stop", d.unitName(label)) }

func (d systemd) settle(_ string, exited func(time.Duration) bool) error {
	if exited(exitWait) {
		return nil
	}
	return errStuck
}

func (d systemd) start(label string) error { return d.call(startWait, "start", d.unitName(label)) }

func (d systemd) loaded(label string) bool {
	return d.run(callWait, "systemctl", "--user", "is-active", "--quiet", d.unitName(label)) == nil
}

// render is the unit. KillMode=process stops only the watcher, so the seats' pane server,
// started from it and so in its cgroup, outlives a stop; TimeoutStopSec is the stop bound.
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
	fmt.Fprintf(&b, "Restart=always\nRestartSec=10\nKillMode=process\nTimeoutStopSec=%d\n\n[Install]\nWantedBy=default.target\n", stopBound/time.Second)
	return []byte(b.String())
}

// parse reads the unit render writes: its ExecStart argv and Environment lines. The file holds
// neither label nor root, so the unit has none.
func (systemd) parse(data []byte) (unit, error) {
	var u unit
	for l := range strings.Lines(string(data)) {
		k, v, _ := strings.Cut(strings.TrimSuffix(l, "\n"), "=")
		switch k {
		case "ExecStart":
			a, err := unquote(v, true)
			if err != nil {
				return unit{}, err
			}
			u.Argv = a
		case "Environment":
			w, err := unquote(v, false)
			if err != nil || len(w) != 1 {
				return unit{}, errFormat
			}
			ek, ev, ok := strings.Cut(w[0], "=")
			if !ok {
				return unit{}, errFormat
			}
			u.Env = append(u.Env, [2]string{ek, ev})
		}
	}
	return u, nil
}

// unquote splits v into the double-quoted words quote writes, undoing its escapes, its %% and, in an
// ExecStart, its $$.
func unquote(v string, exec bool) ([]string, error) {
	var out []string
	for v != "" {
		if v[0] == ' ' {
			v = v[1:]
			continue
		}
		if v[0] != '"' {
			return nil, errFormat
		}
		var b strings.Builder
		i := 1
		for ; ; i++ {
			if i >= len(v) {
				return nil, errFormat
			}
			c := v[i]
			if c == '"' {
				break
			}
			switch {
			case c == '\\':
				if i++; i >= len(v) {
					return nil, errFormat
				}
				switch e := v[i]; e {
				case 'n':
					b.WriteByte('\n')
				case 't':
					b.WriteByte('\t')
				case '\\', '"':
					b.WriteByte(e)
				case 'x':
					if i+2 >= len(v) {
						return nil, errFormat
					}
					n, err := strconv.ParseUint(v[i+1:i+3], 16, 8)
					if err != nil {
						return nil, errFormat
					}
					b.WriteByte(byte(n))
					i += 2
				default:
					return nil, errFormat
				}
			case c == '%' || exec && c == '$':
				if i++; i >= len(v) || v[i] != c {
					return nil, errFormat
				}
				b.WriteByte(c)
			default:
				b.WriteByte(c)
			}
		}
		out, v = append(out, b.String()), v[i+1:]
	}
	return out, nil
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
