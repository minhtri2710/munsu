package pane

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
)

// tmux runs seats on a private server whose socket is in the munsu home, one window per seat
// tagged @munsu_seat. A seat's pane stays after its process exits, so its last screen can be read;
// Kill closes it, and Spawn refuses while a live one holds its tag. The lead pane lives on the Human's server, tagged @munsu_lead; its address's id
// is "<value>:<socket>".
type tmux struct {
	deps
	bin  string
	sock string
	mu   sync.Mutex
	// ids is the pane each address last resolved to, so Read takes no listing of every pane.
	ids map[Addr]string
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

func (t *tmux) seats() []string { return []string{t.bin, "-S", t.sock} }

type tmuxError struct {
	error
	noServer bool
}

func (e *tmuxError) Unwrap() error { return e.error }

func (t *tmux) tm(srv []string, args ...string) ([]byte, error) {
	out, err := t.run(false, append(append([]string{}, srv...), args...)...)
	if err != nil {
		s := stderr(err)
		err = &tmuxError{err, strings.Contains(s, "no server running") || strings.Contains(s, "No such file or directory")}
	}
	return out, err
}

// target is the server a's pane is on, the pane option that tags it, and its value.
func (t *tmux) target(a Addr) (srv []string, opt, val string, err error) {
	srv, opt, val = t.seats(), "@munsu_seat", a.id
	if a.lead {
		v, sock, _ := strings.Cut(a.id, ":")
		if sock == "" {
			return nil, "", "", errBadTag
		}
		srv, opt, val = []string{t.bin, "-S", sock}, "@munsu_lead", v
	}
	if val == "" {
		return nil, "", "", errBadTag
	}
	return srv, opt, val, nil
}

// resolve finds a's pane in a listing of every pane of its server, and remembers its id.
func (t *tmux) resolve(a Addr) (tpane, error) {
	p, err := t.list(a)
	t.mu.Lock()
	defer t.mu.Unlock()
	if err == nil {
		if t.ids == nil {
			t.ids = map[Addr]string{}
		}
		t.ids[a] = p.id
	} else if errors.Is(err, ErrGone) {
		delete(t.ids, a)
	}
	return p, err
}

func (t *tmux) list(a Addr) (tpane, error) {
	srv, opt, val, err := t.target(a)
	if err != nil {
		return tpane{}, err
	}
	out, err := t.tm(srv, "list-panes", "-a", "-F", "#{pane_id} #{pane_dead} #{pane_pid} #{"+opt+"}")
	if e, ok := errors.AsType[*tmuxError](err); ok && e.noServer {
		return tpane{}, ErrGone
	}
	if err != nil {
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

// errMoved is a pane id that no longer holds the address it was resolved for.
var errMoved = errors.New("tmux pane moved")

// transcriptCap bounds what one spawn appends to its transcript: head exits at the cap, which
// closes the pipe, and tmux stops piping.
const transcriptCap = 64 << 20

// pipeTo is the pipe-pane command that appends a pane's output to p. tmux expands formats
// in it, so # is doubled.
func pipeTo(p string) string {
	return strings.ReplaceAll(fmt.Sprintf("exec /usr/bin/head -c %d >> %s", transcriptCap, quote(p)), "#", "##")
}

func (t *tmux) Spawn(a Addr, cwd, transcript string, argv []string) (int, error) {
	// A pane left under this tag would shadow the new one: a dead one is closed, a live one that
	// no kill proved the seat's is left to the Human.
	if p, err := t.resolve(a); err == nil && p.dead {
		if _, err := t.tm(p.srv, "kill-pane", "-t", p.id); err != nil {
			return 0, err
		}
	} else if err == nil {
		return 0, &refusal.Refusal{Why: fmt.Sprintf("tmux pane %s, pid %d, still runs under seat %s", p.id, p.pid, a.id),
			Step: fmt.Sprintf("close it with %s -S %s kill-pane -t %s, then run the command again", quote(t.bin), quote(t.sock), p.id)}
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
	// The seat already runs; untagged, nothing could find or end it.
	if _, err := t.tm(t.seats(), "set-option", "-p", "-t", id, "@munsu_seat", a.id); err != nil {
		t.tm(t.seats(), "kill-pane", "-t", id)
		return 0, err
	}
	return pid, nil
}

func (t *tmux) PanePID(a Addr, _ proc.Ident) (int, error) {
	p, err := t.resolve(a)
	return p.pid, err
}

func (t *tmux) Alive(a Addr, id proc.Ident) proc.State {
	p, err := t.resolve(a)
	return check(p.pid, err, id, t.probe)
}

func (t *tmux) Can() Caps { return Caps{ReadJoined: t.readJoined, Terminal: true} }

// Read takes the pane's height, its tag and its capture in one tmux call, so no resize falls
// between them and the capture is of a's pane. capture-pane prints every visible row, blank ones
// too, after the scrollback. It reads the pane a last resolved to, and lists the panes only when
// none is known or that one holds a no longer.
func (t *tmux) Read(a Addr, _ proc.Ident, lines int) (Screen, error) {
	srv, opt, val, err := t.target(a)
	if err != nil {
		return Screen{}, err
	}
	t.mu.Lock()
	id, ok := t.ids[a]
	t.mu.Unlock()
	if ok {
		if s, err := t.capture(srv, id, opt, val, lines); !errors.Is(err, errMoved) {
			return s, err
		}
	}
	p, err := t.resolve(a)
	if err != nil {
		return Screen{}, err
	}
	s, err := t.capture(p.srv, p.id, opt, val, lines)
	if errors.Is(err, errMoved) {
		return Screen{}, ErrGone
	}
	return s, err
}

func (t *tmux) capture(srv []string, id, opt, val string, lines int) (Screen, error) {
	out, err := t.tm(srv, "display-message", "-p", "-t", id, "#{pane_height} #{"+opt+"}", ";", "capture-pane", "-p", "-t", id, "-S", strconv.Itoa(-lines))
	if e, ok := errors.AsType[*tmuxError](err); ok && e.noServer {
		return Screen{}, ErrGone
	}
	if err != nil && strings.Contains(stderr(err), "can't find pane") {
		return Screen{}, errMoved
	}
	if err != nil {
		return Screen{}, err
	}
	head, text, _ := strings.Cut(string(out), "\n")
	h, tag, _ := strings.Cut(head, " ")
	if tag != val {
		return Screen{}, errMoved
	}
	height, err := strconv.Atoi(h)
	if err != nil {
		return Screen{}, fmt.Errorf("tmux pane %s has height %q", id, h)
	}
	return split(text, height), nil
}

// readJoined reads with capture-pane -J, which joins wrapped lines and keeps trailing spaces;
// those are trimmed.
func (t *tmux) readJoined(a Addr, _ proc.Ident, lines int) ([]string, error) {
	p, err := t.resolve(a)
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

const ringDead = "munsu-ring-dead"

func (t *tmux) Ring(a Addr, _ proc.Ident) error {
	p, err := t.resolve(a)
	if err != nil {
		return err
	}
	if p.dead {
		return proc.ErrNoProcess
	}
	// The doorbell would land in a draft: hold while a writable client whose active pane is this
	// one has a key stamp under 3 s old. tmux stamps whole seconds, so a ring may follow a key by
	// just over 2 s. A read-only client cannot type.
	out, err := t.tm(p.srv, "list-clients", "-F", "#{client_readonly} #{client_activity} #{pane_id}")
	if err != nil {
		return err
	}
	now := t.now().Unix()
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[0] != "0" || f[2] != p.id {
			continue
		}
		if at, err := strconv.ParseInt(f[1], 10, 64); err == nil && now-at >= 0 && now-at < 3 {
			return ErrHeld
		}
	}
	// tmux >= 3.7 refuses send-keys when its target client, with no -c the most recently active
	// one, is read-only; paste-buffer has no target client. 3.3a's paste-buffer writes into a
	// dead pane and crashes the server, so if-shell -F checks the pane in the same call. Two
	// calls keep the text and Enter two writes.
	b := "munsu-ring-" + p.id
	for _, text := range []string{Doorbell, "\n"} {
		out, err := t.tm(p.srv, "set-buffer", "-b", b, text, ";", "if-shell", "-F", "-t", p.id, "#{pane_dead}",
			"delete-buffer -b "+b+" ; display-message -p "+ringDead, "paste-buffer -d -b "+b+" -t "+p.id)
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(out)) == ringDead {
			return proc.ErrNoProcess
		}
	}
	return nil
}

func (t *tmux) Notify(a Addr, text string) error {
	p, err := t.resolve(a)
	if err != nil {
		return err
	}
	_, err = t.tm(p.srv, "display-message", "-t", p.id, strings.ReplaceAll(text, "#", "##"))
	return err
}

func (t *tmux) Kill(a Addr, id proc.Ident) error {
	p, err := t.resolve(a)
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

func (t *tmux) Attach(a Addr, _ proc.Ident) error {
	cmds, err := t.attach(a)
	if err != nil {
		return err
	}
	if _, err := t.run(false, cmds[0]...); err != nil {
		return err
	}
	_, err = t.run(true, cmds[1]...)
	return err
}

func (t *tmux) AttachCmd(a Addr, _ proc.Ident) (string, error) { return shellLine(t.attach(a)) }

func (t *tmux) attach(a Addr) ([][]string, error) {
	p, err := t.resolve(a)
	if err != nil {
		return nil, err
	}
	return [][]string{append(slices.Clone(p.srv), "select-window", "-t", p.id), append(slices.Clone(p.srv), "attach-session", "-t", p.id)}, nil
}

func (t *tmux) Adopt() (Addr, error) {
	pane, sock := t.env("TMUX_PANE"), strings.Split(t.env("TMUX"), ",")[0]
	if pane == "" || sock == "" {
		return Addr{}, ErrNoPane
	}
	srv := []string{t.bin, "-S", sock}
	out, err := t.tm(srv, "show-options", "-p", "-q", "-v", "-t", pane, "@munsu_lead")
	if err != nil {
		return Addr{}, err
	}
	v := strings.TrimSpace(string(out))
	if v == "" {
		v = randHex()
		if _, err := t.tm(srv, "set-option", "-p", "-t", pane, "@munsu_lead", v); err != nil {
			return Addr{}, err
		}
	}
	return LeadAddr(v + ":" + sock), nil
}
