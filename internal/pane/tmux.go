package pane

import (
	"bytes"
	"cmp"
	"encoding/hex"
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
// is "<value>:<socket>". A foreign pane, one the Human runs there that munsu did not launch, is
// addressed by its pane id, "<%id>:<socket>"; munsu reads and focuses it, and never types into or
// closes it.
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
	if a.lead || a.foreign {
		v, sock, _ := strings.Cut(a.id, ":")
		if sock == "" {
			return nil, "", "", errBadTag
		}
		srv, opt, val = []string{t.bin, "-S", sock}, "@munsu_lead", v
		if a.foreign {
			opt = "pane_id"
		}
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
	out, err := t.listing(srv, opt)
	return find(srv, val, out, err)
}

// listing is every pane of server srv, each with its value of opt.
func (t *tmux) listing(srv []string, opt string) ([]byte, error) {
	return t.tm(srv, "list-panes", "-a", "-F", "#{pane_id} #{pane_dead} #{pane_pid} #{"+opt+"}")
}

// find is the pane tagged val in out, a listing of the panes of server srv that ended with err.
func find(srv []string, val string, out []byte, err error) (tpane, error) {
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

// once is a tmux host whose Alive and PanePID read one listing of the seat panes, taken when one is
// first asked. Alive answers from it only for a pane found there live with the seat's pid: any other
// answer, as for a seat spawned since, is read again, so states are the same as t's.
type once struct {
	*tmux
	list func() ([]byte, error)
}

// Once is h for one read-only snapshot, which drops it when it is built. What acts on a pane asks
// h itself, and Kill and the other calls do here too.
func Once(h Host) Host {
	t, ok := h.(*tmux)
	if !ok {
		return h
	}
	return once{t, sync.OnceValues(func() ([]byte, error) { return t.listing(t.seats(), "@munsu_seat") })}
}

func (o once) Alive(a Addr, id proc.Ident) proc.State {
	if pid, err := o.PanePID(a, id); err == nil && pid != 0 && pid == id.PID {
		return proc.Running(id, o.probe)
	}
	return o.tmux.Alive(a, id)
}

func (o once) PanePID(a Addr, id proc.Ident) (int, error) {
	if a.lead || a.foreign || a.id == "" {
		return o.tmux.PanePID(a, id)
	}
	out, err := o.list()
	p, err := find(nil, a.id, out, err)
	return p.pid, err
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
	if a.foreign {
		return 0, ErrForeign
	}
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

func (t *tmux) Can() Caps {
	return Caps{ReadJoined: t.readJoined, Terminal: true, Type: t.typeIn, View: t.view, Panes: t.panes, Foreground: t.foreground, Close: t.close}
}

// closeMismatch is what tmux prints when close's pane no longer is the one it read.
const closeMismatch = "munsu-close-mismatch"

// close kills foreign pane a after reading that fg is its foreground process still. tmux kills
// it only while the pane is live, still has the pid read, and holds no lead or seat tag, in the
// one call, so a pane tagged or respawned since is left open.
func (t *tmux) close(a Addr, fg proc.Ident) error {
	if !a.foreign {
		return errors.New("close takes a pane munsu did not launch; a seat's pane closes with Kill")
	}
	p, err := t.resolve(a)
	if err != nil {
		return err
	}
	if p.dead {
		return ErrMismatch
	}
	got, err := t.fg(p.pid)
	if err != nil || got.PID != fg.PID || !got.SameStart(fg) {
		return ErrMismatch
	}
	same := fmt.Sprintf("#{&&:#{==:#{pane_dead},0},#{&&:#{==:#{pane_pid},%d},#{&&:#{==:#{@munsu_lead},},#{==:#{@munsu_seat},}}}}", p.pid)
	out, err := t.tm(p.srv, "if-shell", "-F", "-t", p.id, same, "kill-pane -t "+p.id, "display-message -p "+closeMismatch)
	if err == nil && strings.Contains(string(out), closeMismatch) {
		return ErrMismatch
	}
	return err
}

func (t *tmux) foreground(a Addr) (proc.Ident, error) {
	p, err := t.resolve(a)
	if err != nil {
		return proc.Ident{}, err
	}
	if p.dead {
		return proc.Ident{}, proc.ErrNoProcess
	}
	return t.fg(p.pid)
}

// human is the Human's own server: the one the caller's pane is on, else tmux's default.
func (t *tmux) human() []string {
	if sock := t.callerSock(); sock != "" {
		return []string{t.bin, "-S", sock}
	}
	return []string{t.bin}
}

// callerSock is the socket of the server the caller's pane is on: $TMUX is
// "<socket>,<pid>,<session>", and the socket path may hold a comma.
func (t *tmux) callerSock() string {
	v := t.env("TMUX")
	for range 2 {
		i := strings.LastIndexByte(v, ',')
		if i < 0 {
			return ""
		}
		v = v[:i]
	}
	return v
}

// listed is a free-form pane format with its tabs and newlines read as "?", so no value splits
// or forges a record of the listing.
func listed(format string) string { return "#{s/[\t\n]/?/:" + format + "}" }

// panes lists the live panes of the Human's server, none when no server runs there. A listing of
// munsu's own seat server is never the Human's.
func (t *tmux) panes() ([]Pane, error) {
	out, err := t.tm(t.human(), "list-panes", "-a", "-F",
		"#{pane_id}\t#{pane_dead}\t#{pane_pid}\t"+listed("socket_path")+"\t"+listed("session_name")+":#{window_index}.#{pane_index}\t"+listed("@munsu_lead")+"\t"+listed("@munsu_seat")+"\t"+listed("pane_current_path"))
	if e, ok := errors.AsType[*tmuxError](err); ok && e.noServer {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ps []Pane
	for line := range strings.Lines(string(out)) {
		f := strings.SplitN(strings.TrimSuffix(line, "\n"), "\t", 8)
		if len(f) != 8 {
			return nil, fmt.Errorf("tmux list-panes printed %q", line)
		}
		if f[1] == "1" || f[3] == t.sock {
			continue
		}
		pid, err := strconv.Atoi(f[2])
		if err != nil {
			return nil, fmt.Errorf("tmux pane %s has pid %q", f[0], f[2])
		}
		p := Pane{Addr: ForeignAddr(f[0] + ":" + f[3]), ID: f[0], Where: f[4], Cwd: f[7], Seat: f[6] != ""}
		if f[5] != "" {
			p.Lead = LeadAddr(f[5] + ":" + f[3])
		}
		if p.Fg, err = t.fg(pid); errors.Is(err, proc.ErrNoProcess) {
			continue
		} else if err != nil {
			return nil, err
		}
		ps = append(ps, p)
	}
	return ps, nil
}

// Read takes the pane's height, its tag and its capture in one tmux call, so no resize falls
// between them and the capture is of a's pane. capture-pane prints every visible row, blank ones
// too, after the scrollback.
func (t *tmux) Read(a Addr, _ proc.Ident, lines int) (Screen, error) {
	var s Screen
	err := t.known(a, func(srv []string, id, opt, val string) error {
		head, text, err := t.capture(srv, id, opt, val, "#{pane_height}", "-S", strconv.Itoa(-lines))
		if err != nil {
			return err
		}
		height, err := strconv.Atoi(head[0])
		if err != nil {
			return fmt.Errorf("tmux pane %s has height %q", id, head[0])
		}
		s = split(text, height)
		return nil
	})
	return s, err
}

// view is Read with each row's SGR escapes (-e), its rows untrimmed, the pane's width, the
// cursor and whether its process exited, all from the one call.
func (t *tmux) view(a Addr, _ proc.Ident, lines int) (View, error) {
	var v View
	err := t.known(a, func(srv []string, id, opt, val string) error {
		head, text, err := t.capture(srv, id, opt, val, "#{pane_height} #{pane_width} #{cursor_x} #{cursor_y} #{cursor_flag} #{pane_dead}", "-e", "-S", strconv.Itoa(-lines))
		if err != nil {
			return err
		}
		var n [6]int
		for i := range n {
			if i < len(head) {
				n[i], err = strconv.Atoi(head[i])
			}
			if i >= len(head) || err != nil {
				return fmt.Errorf("tmux pane %s has geometry %q", id, strings.Join(head, " "))
			}
		}
		v = View{Lines: sgrLines(strings.Split(strings.TrimSuffix(text, "\n"), "\n")), Rows: n[0], Cols: n[1], CursorX: n[2], CursorY: n[3], Dead: n[5] == 1}
		if n[4] == 0 || v.Dead {
			v.CursorY = -1
		}
		return nil
	})
	return v, err
}

// known runs f on the pane a last resolved to, and lists the panes only when none is known or
// that one holds a no longer (errMoved), so a read takes no listing of every pane.
func (t *tmux) known(a Addr, f func(srv []string, id, opt, val string) error) error {
	srv, opt, val, err := t.target(a)
	if err != nil {
		return err
	}
	t.mu.Lock()
	id, ok := t.ids[a]
	t.mu.Unlock()
	if ok {
		if err := f(srv, id, opt, val); !errors.Is(err, errMoved) {
			return err
		}
	}
	p, err := t.resolve(a)
	if err != nil {
		return err
	}
	if err := f(p.srv, p.id, opt, val); !errors.Is(err, errMoved) {
		return err
	}
	return ErrGone
}

// capture prints format and the pane's tag, then capture-pane with args, in one call; it
// returns format's fields and the capture, errMoved when the pane no longer holds val.
func (t *tmux) capture(srv []string, id, opt, val, format string, args ...string) ([]string, string, error) {
	out, err := t.tm(srv, append([]string{"display-message", "-p", "-t", id, format + " #{" + opt + "}", ";", "capture-pane", "-p", "-t", id}, args...)...)
	if e, ok := errors.AsType[*tmuxError](err); ok && e.noServer {
		return nil, "", ErrGone
	}
	if err != nil && strings.Contains(stderr(err), "can't find pane") {
		return nil, "", errMoved
	}
	if err != nil {
		return nil, "", err
	}
	head, text, _ := strings.Cut(string(out), "\n")
	// The tag is the last field, and may hold spaces.
	n := strings.Count(format, " ") + 1
	f := strings.SplitN(head, " ", n+1)
	if len(f) != n+1 || f[n] != val {
		return nil, "", errMoved
	}
	return f[:n], text, nil
}

const typeDead = "munsu-type-dead"

// typeChunk is the most bytes one tmux call types. tmux refuses a command over its message
// size, 16 KiB, as "command too long"; at three characters a byte, send-keys -H of 2 KiB stays
// well under it.
const typeChunk = 2 << 10

// typeIn types input as the hex bytes of send-keys -H, so tmux looks up no key name and parses
// none of it, typeChunk bytes a call, in order. if-shell -F checks the pane in each call, so
// nothing is typed into a dead one, and a pane that dies midway types none of the rest.
// tmux >= 3.7 refuses send-keys while its most recently active client is read-only; then it
// pastes the bytes instead, unsanitized (-S) and with no newline replaced (-r), which only
// those versions have. A NUL cannot be pasted, as no argument holds one.
func (t *tmux) typeIn(a Addr, _ proc.Ident, input []byte) error {
	if a.foreign {
		return ErrForeign
	}
	p, err := t.resolve(a)
	if err != nil {
		return err
	}
	if p.dead {
		return proc.ErrNoProcess
	}
	for chunk := range slices.Chunk(input, typeChunk) {
		if err := t.typeChunk(p, chunk); err != nil {
			return err
		}
	}
	return nil
}

func (t *tmux) typeChunk(p tpane, input []byte) error {
	keys := make([]string, 0, len(input)+4)
	keys = append(keys, "send-keys", "-H", "-t", p.id)
	for _, b := range input {
		keys = append(keys, hex.EncodeToString([]byte{b}))
	}
	out, err := t.tm(p.srv, "if-shell", "-F", "-t", p.id, "#{pane_dead}", "display-message -p "+typeDead, strings.Join(keys, " "))
	if err != nil && strings.Contains(stderr(err), "read-only") {
		out, err = t.paste(p, input)
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(out)) == typeDead {
		return proc.ErrNoProcess
	}
	return nil
}

func (t *tmux) paste(p tpane, input []byte) ([]byte, error) {
	if bytes.IndexByte(input, 0) >= 0 {
		return nil, fmt.Errorf("tmux pane %s: a read-only client is attached, and tmux types a NUL only with send-keys, which it refuses then", p.id)
	}
	// An argument ending in ";" ends a tmux command; "\;" there is a literal one.
	data := string(input)
	if strings.HasSuffix(data, ";") {
		data = data[:len(data)-1] + "\\;"
	}
	b := "munsu-type-" + p.id
	return t.tm(p.srv, "set-buffer", "-b", b, "--", data, ";", "if-shell", "-F", "-t", p.id, "#{pane_dead}",
		"delete-buffer -b "+b+" ; display-message -p "+typeDead, "paste-buffer -S -r -d -b "+b+" -t "+p.id)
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
	if a.foreign {
		return ErrForeign
	}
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
	if a.foreign {
		return ErrForeign
	}
	p, err := t.resolve(a)
	if err != nil {
		return err
	}
	_, err = t.tm(p.srv, "display-message", "-t", p.id, "--", strings.ReplaceAll(text, "#", "##"))
	return err
}

func (t *tmux) Kill(a Addr, id proc.Ident) error {
	if a.foreign {
		return ErrForeign
	}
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
	pane, sock := t.env("TMUX_PANE"), t.callerSock()
	if pane == "" || sock == "" {
		return Addr{}, ErrNoPane
	}
	srv := []string{t.bin, "-S", sock}
	out, err := t.tm(srv, "display-message", "-p", "-t", pane, "#{pane_pid} #{@munsu_lead}")
	p, v, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	pid, perr := strconv.Atoi(p)
	if err := t.inside(pid, cmp.Or(err, perr)); err != nil {
		return Addr{}, err
	}
	if v == "" {
		v = randHex()
		if _, err := t.tm(srv, "set-option", "-p", "-t", pane, "@munsu_lead", v); err != nil {
			return Addr{}, err
		}
	}
	return LeadAddr(v + ":" + sock), nil
}
