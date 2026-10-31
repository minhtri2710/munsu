package pane

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// tmux runs seats on a private server whose socket is in the munsu home, one window per seat
// tagged @munsu_seat. A seat's pane stays after its process exits, so its last screen can be read;
// Kill closes it. The lead pane lives on the Human's server, tagged @munsu_lead; its tag is
// "lead:<value>:<socket>".
type tmux struct {
	deps
	bin  string // the tmux munsu runs, resolved by New
	sock string // the seat server's socket, in the munsu home
}

// keep is the /bin/sh script a seat pane runs, with tmux as $0, the seat socket as $1, the
// transcript pipe as $2 and the seat's argv after them. Each call names the socket, since $TMUX
// cuts a path at its first comma. The pane sets its own options and pipes its output before it
// execs the seat, so its pid stays the seat's and no output is missed; a failed step starts
// nothing. An empty remain-on-exit-format leaves the harness's last line at the bottom of a
// dead pane.
const keep = `"$0" -S "$1" set-option -p -t "$TMUX_PANE" remain-on-exit on && "$0" -S "$1" set-option -p -t "$TMUX_PANE" remain-on-exit-format "" && "$0" -S "$1" pipe-pane -t "$TMUX_PANE" "$2" && shift 2 && exec "$@"`

type tpane struct {
	srv  []string
	id   string
	pid  int
	dead bool
}

func (t *tmux) seats() []string { return []string{"tmux", "-S", t.sock} }

func (t *tmux) tm(srv []string, args ...string) ([]byte, error) {
	return t.run(false, append(append([]string{}, srv...), args...)...)
}

func (t *tmux) resolve(tag string) (tpane, error) {
	srv, opt, val := t.seats(), "@munsu_seat", tag
	if rest, ok := strings.CutPrefix(tag, leadPrefix); ok {
		v, sock, _ := strings.Cut(rest, ":")
		if sock == "" {
			return tpane{}, errBadTag
		}
		srv, opt, val = []string{"tmux", "-S", sock}, "@munsu_lead", v
	}
	if val == "" {
		return tpane{}, errBadTag
	}
	out, err := t.tm(srv, "list-panes", "-a", "-F", "#{pane_id} #{pane_dead} #{pane_pid} #{"+opt+"}")
	if err != nil {
		if s := err.Error(); strings.Contains(s, "no server running") || strings.Contains(s, "No such file or directory") {
			return tpane{}, ErrGone
		}
		return tpane{}, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.SplitN(line, " ", 4)
		if len(f) == 4 && f[3] == val {
			if f[1] == "1" {
				return tpane{srv: srv, id: f[0], dead: true}, nil
			}
			pid, err := strconv.Atoi(f[2])
			if err != nil {
				return tpane{}, fmt.Errorf("tmux pane %s has pid %q", f[0], f[2])
			}
			return tpane{srv, f[0], pid, false}, nil
		}
	}
	return tpane{}, ErrGone
}

// transcriptCap bounds what one spawn appends to its transcript: head exits at the cap, which
// closes the pipe, and tmux stops piping.
const transcriptCap = 64 << 20

// pipeTo is the pipe-pane command that appends a pane's output to p. tmux expands formats
// in it, so # is doubled.
func pipeTo(p string) string {
	return strings.ReplaceAll(fmt.Sprintf("exec /usr/bin/head -c %d >> %s", transcriptCap, quote(p)), "#", "##")
}

func (t *tmux) Spawn(tag, cwd, transcript string, argv []string) (int, error) {
	// A dead pane left under this tag would shadow the new one.
	if p, err := t.resolve(tag); err == nil && p.dead {
		if _, err := t.tm(p.srv, "kill-pane", "-t", p.id); err != nil {
			return 0, err
		}
	}
	// The last new-window covers another process creating the session between our two tries.
	var out []byte
	var err error
	for _, create := range [][]string{{"new-window", "-t", "munsu:"}, {"new-session", "-s", "munsu"}, {"new-window", "-t", "munsu:"}} {
		args := append(create, "-d", "-P", "-F", "#{pane_id} #{pane_pid}", "-c", cwd, "--", "/bin/sh", "-c", keep, t.bin, t.sock, pipeTo(transcript))
		if out, err = t.tm(t.seats(), append(args, argv...)...); err == nil {
			break
		}
	}
	if err != nil {
		return 0, err
	}
	id, p, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	pid, err := strconv.Atoi(p)
	if err != nil {
		return 0, fmt.Errorf("tmux pane %s has pid %q", id, p)
	}
	_, err = t.tm(t.seats(), "set-option", "-p", "-t", id, "@munsu_seat", tag)
	return pid, err
}

func (t *tmux) PanePID(tag string, _ Ident) (int, error) {
	p, err := t.resolve(tag)
	return p.pid, err
}

func (t *tmux) Alive(tag string, id Ident) State {
	p, err := t.resolve(tag)
	return check(p.pid, err, id, t.probe)
}

// Read takes the pane's height and its capture in one tmux call, so no resize falls between
// them. capture-pane prints every visible row, blank ones too, after the scrollback.
func (t *tmux) Read(tag string, _ Ident, lines int) (Screen, error) {
	p, err := t.resolve(tag)
	if err != nil {
		return Screen{}, err
	}
	out, err := t.tm(p.srv, "display-message", "-p", "-t", p.id, "#{pane_height}", ";", "capture-pane", "-p", "-t", p.id, "-S", strconv.Itoa(-lines))
	if err != nil {
		return Screen{}, err
	}
	h, text, _ := strings.Cut(string(out), "\n")
	height, err := strconv.Atoi(h)
	if err != nil {
		return Screen{}, fmt.Errorf("tmux pane %s has height %q", p.id, h)
	}
	return split(text, height), nil
}

// ReadJoined reads with capture-pane -J, which joins wrapped lines and keeps trailing spaces;
// those are trimmed.
func (t *tmux) ReadJoined(tag string, _ Ident, lines int) ([]string, error) {
	p, err := t.resolve(tag)
	if err != nil {
		return nil, err
	}
	out, err := t.tm(p.srv, "capture-pane", "-p", "-t", p.id, "-S", strconv.Itoa(-lines), "-J")
	if err != nil {
		return nil, err
	}
	l := screenLines(string(out))
	for i := range l {
		l[i] = strings.TrimRight(l[i], " ")
	}
	return l, nil
}

func (t *tmux) Ring(tag string, _ Ident) error {
	p, err := t.resolve(tag)
	if err != nil {
		return err
	}
	if _, err := t.tm(p.srv, "send-keys", "-t", p.id, "-l", Doorbell); err != nil {
		return err
	}
	_, err = t.tm(p.srv, "send-keys", "-t", p.id, "Enter")
	return err
}

func (t *tmux) TTY(tag string) (string, error) {
	p, err := t.resolve(tag)
	if err != nil {
		return "", err
	}
	out, err := t.tm(p.srv, "display-message", "-p", "-t", p.id, "#{pane_tty}")
	return TTYName(string(out)), err
}

// leadMeta is what a lead read takes beside the screen; the guard re-checks the same fields. The
// synchronized-output flag exists from tmux 3.7, so it is read as a conditional, 0 on an older
// tmux, never "".
const leadMeta = "#{pane_in_mode} #{?synchronized_output_flag,1,0} #{cursor_x} #{cursor_y} #{history_size} #{session_activity}"

// leadScreen separates the clients' activity from the capture in a lead read's output.
const leadScreen = "munsu:screen"

// LeadRead takes, in one tmux call, the pane's mode, synchronized-output flag, cursor, history
// size and session activity, the activity of each client on its session, and its screen with SGR.
func (t *tmux) LeadRead(tag string) (LeadScreen, error) {
	p, err := t.resolve(tag)
	if err != nil {
		return LeadScreen{}, err
	}
	if p.dead {
		return LeadScreen{}, ErrGone
	}
	out, err := t.tm(p.srv, "display-message", "-p", "-t", p.id, leadMeta, ";", "list-clients", "-t", p.id, "-F", "#{client_activity}",
		";", "display-message", "-p", "-t", p.id, leadScreen, ";", "capture-pane", "-p", "-e", "-t", p.id)
	if err != nil {
		return LeadScreen{}, err
	}
	meta, rest, _ := strings.Cut(string(out), "\n")
	clients, text, ok := strings.Cut(rest, leadScreen+"\n")
	f := strings.Fields(meta)
	y, yerr := 0, error(nil)
	if len(f) == 6 {
		y, yerr = strconv.Atoi(f[3])
	}
	if !ok || len(f) != 6 || yerr != nil {
		return LeadScreen{}, fmt.Errorf("tmux pane %s gave a lead read of %q", p.id, meta)
	}
	s := LeadScreen{Lines: screenLines(text), Cursor: y, paneID: p.id}
	switch {
	case f[0] != "0":
		s.Held = "the pane is in a tmux mode"
	case f[1] != "0":
		s.Held = "the pane is mid-frame"
	}
	for _, c := range strings.Fields(clients) {
		if n, err := strconv.ParseInt(c, 10, 64); err == nil && time.Unix(n, 0).After(s.Input) {
			s.Input = time.Unix(n, 0)
		}
	}
	s.guard = fmt.Sprintf("#{&&:#{==:#{pane_in_mode},0},#{&&:#{==:#{?synchronized_output_flag,1,0},0},#{&&:#{==:#{cursor_x},%s},#{&&:#{==:#{cursor_y},%s},#{&&:#{==:#{history_size},%s},#{==:#{session_activity},%s}}}}}}", f[2], f[3], f[4], f[5])
	return s, nil
}

// LeadRing types the doorbell and Enter behind if-shell -F, so the tmux server sends them only
// while the pane's mode, flag, cursor, history size and session activity are still as s read
// them.
func (t *tmux) LeadRing(tag string, s LeadScreen) error {
	p, err := t.resolve(tag)
	if err != nil {
		return err
	}
	if p.id != s.paneID || s.guard == "" {
		return ErrHeld
	}
	keys := fmt.Sprintf("send-keys -t %s -l '%s' ; send-keys -t %[1]s Enter ; display-message -p rang", p.id, Doorbell)
	out, err := t.tm(p.srv, "if-shell", "-F", "-t", p.id, s.guard, keys, "display-message -p held")
	if err == nil && strings.TrimSpace(string(out)) != "rang" {
		err = ErrHeld
	}
	return err
}

func (*tmux) Report(string, Ident, string, string) error { return nil }
func (*tmux) ReportNeeds(string) error                   { return nil }

func (t *tmux) Notify(tag, text string) error {
	p, err := t.resolve(tag)
	if err != nil {
		return err
	}
	_, err = t.tm(p.srv, "display-message", "-t", p.id, strings.ReplaceAll(text, "#", "##"))
	return err
}

func (t *tmux) Kill(tag string, id Ident) error {
	p, err := t.resolve(tag)
	if errors.Is(err, ErrGone) {
		return nil
	}
	if err != nil {
		return err
	}
	// A dead pane holds no process to signal.
	if !p.dead {
		if err := killable(p.pid, id, t.probe); err != nil {
			return err
		}
	}
	_, err = t.tm(p.srv, "kill-pane", "-t", p.id)
	return err
}

func (t *tmux) Attach(tag string, _ Ident) error {
	cmds, err := t.attach(tag)
	if err != nil {
		return err
	}
	if _, err := t.run(false, cmds[0]...); err != nil {
		return err
	}
	_, err = t.run(true, cmds[1]...)
	return err
}

func (t *tmux) AttachHandsOverTerminal() {}

func (t *tmux) AttachCmd(tag string, _ Ident) (string, error) { return shellLine(t.attach(tag)) }

func (t *tmux) attach(tag string) ([][]string, error) {
	p, err := t.resolve(tag)
	if err != nil {
		return nil, err
	}
	return [][]string{append(slices.Clone(p.srv), "select-window", "-t", p.id), append(slices.Clone(p.srv), "attach-session", "-t", p.id)}, nil
}

func (t *tmux) Adopt() (string, error) {
	pane, sock := t.env("TMUX_PANE"), strings.Split(t.env("TMUX"), ",")[0]
	if pane == "" || sock == "" {
		return "", ErrNoPane
	}
	srv := []string{"tmux", "-S", sock}
	out, err := t.tm(srv, "show-options", "-p", "-q", "-v", "-t", pane, "@munsu_lead")
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(out))
	if v == "" {
		v = randHex()
		if _, err := t.tm(srv, "set-option", "-p", "-t", pane, "@munsu_lead", v); err != nil {
			return "", err
		}
	}
	return leadPrefix + v + ":" + sock, nil
}
