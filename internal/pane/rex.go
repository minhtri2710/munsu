package pane

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/minhtri2710/munsu/internal/desktop"
	"github.com/minhtri2710/munsu/internal/proc"
)

// rex runs seats in the session munsu created on the Rex server REX_SERVER names, one window per
// seat, and tags each block by its label. Only the record proves which session that is; its
// "munsu" label is for readers. A seat's block runs the seat without a shell, so its process is
// the seat's, and stays after that process exits, so its last screen can be read; Kill closes it.
// Every call names the server and never starts one. The lead's address's id is its block id: Rex
// never gives a new block a closed block's id. Rex has no server-side pipe of a block's output,
// so a rex seat keeps no transcript.
type rex struct {
	deps
	record record
	server string
}

const rexSession = "munsu"

type rblock struct {
	session, id, window string
	pid                 int
	dead                bool
}

type rinfo struct {
	BlockID  string `json:"block_id"`
	Label    string `json:"label"`
	WindowID string `json:"window_id"`
}

type rproc struct {
	Child *struct {
		PID int `json:"pid"`
	} `json:"child"`
	LastExit *struct{} `json:"last_exit"`
}

// rexError is a failed rex call, notFound when Rex no longer knows the block or session it
// named.
type rexError struct {
	error
	notFound bool
}

func (e *rexError) Unwrap() error { return e.error }

// argv is the rex command line for args: every call names the server and never starts one.
func (r *rex) argv(args ...string) []string {
	return slices.Concat([]string{"rex", "-S", r.server, "--autostart=false"}, args)
}

func (r *rex) rx(args ...string) ([]byte, error) {
	out, err := r.run(false, r.argv(args...)...)
	if err != nil {
		s := stderr(err)
		err = &rexError{err, strings.Contains(s, ` target "`) && strings.HasSuffix(s, `" not found`)}
	}
	return out, err
}

func rjson[T any](r *rex, args ...string) (T, error) {
	var v T
	out, err := r.rx(args...)
	if err == nil {
		if err = json.Unmarshal(out, &v); err != nil {
			err = fmt.Errorf("rex %s: %w", strings.Join(args[:min(2, len(args))], " "), err)
		}
	}
	return v, err
}

// method calls block b's method with args, nil for none.
func method[T any](r *rex, b rblock, name string, args any) (T, error) {
	a := []string{"block", "call", "-s", b.session, "-b", b.id, name}
	if args != nil {
		data, err := json.Marshal(args)
		if err != nil {
			var v T
			return v, err
		}
		a = append(a, string(data))
	}
	return rjson[T](r, a...)
}

// gone reports Rex's answer for a block or session that no longer exists.
func gone(err error) bool {
	e, ok := errors.AsType[*rexError](err)
	return ok && e.notFound
}

// resolve finds a's block: a lead's by its block id, a seat's as the block labelled with its tag
// in munsu's session whose process has id's pid, else a block there labelled with its tag whose
// process exited, with pid 0. A live block under the label running another process is not the
// seat's: any client can relabel a block.
func (r *rex) resolve(a Addr, id proc.Ident) (rblock, error) {
	tag := a.id
	if a.lead {
		if a.id == "" {
			return rblock{}, errBadTag
		}
		in, err := rjson[struct {
			SessionID string `json:"session_id"`
			Block     rinfo  `json:"block"`
		}](r, "block", "inspect", a.id, "--json")
		if gone(err) {
			return rblock{}, ErrGone
		}
		return rblock{session: in.SessionID, id: in.Block.BlockID, window: in.Block.WindowID}, err
	}
	if tag == "" {
		return rblock{}, errBadTag
	}
	s, err := r.record.lookup(r.server)
	if err != nil || s == "" {
		return rblock{}, cmp.Or(err, ErrGone)
	}
	ls, err := rjson[struct {
		Blocks []rinfo `json:"blocks"`
	}](r, "block", "ls", "-s", s, "--json")
	if gone(err) {
		return rblock{}, ErrGone
	}
	if err != nil {
		return rblock{}, err
	}
	var dead *rblock
	var failed error
	for _, bi := range ls.Blocks {
		if bi.Label != tag {
			continue
		}
		b := rblock{session: s, id: bi.BlockID, window: bi.WindowID}
		p, err := method[rproc](r, b, "process", nil)
		switch {
		case gone(err):
		case err != nil:
			failed = cmp.Or(failed, err)
		case p.Child != nil && p.Child.PID == id.PID:
			b.pid = id.PID
			return b, nil
		case p.Child == nil && p.LastExit != nil && dead == nil:
			b.dead = true
			dead = &b
		}
	}
	// A block whose process could not be read may be the live seat.
	if failed != nil {
		return rblock{}, failed
	}
	if dead != nil {
		return *dead, nil
	}
	return rblock{}, ErrGone
}

// proven is resolve with the block's pid, which resolve does not read for a lead's address.
func (r *rex) proven(a Addr, id proc.Ident) (rblock, error) {
	b, err := r.resolve(a, id)
	if err == nil && a.lead {
		var p rproc
		if p, err = method[rproc](r, b, "process", nil); gone(err) {
			err = ErrGone
		}
		if p.Child != nil {
			b.pid = p.Child.PID
		}
	}
	return b, err
}

func (r *rex) Spawn(a Addr, cwd, _ string, argv []string) (int, error) {
	tag := a.id
	// A block without a shell gets the Rex server's environment, whose PATH is not the caller's.
	if !strings.Contains(argv[0], "/") {
		p, err := exec.LookPath(argv[0])
		if err != nil {
			return 0, err
		}
		argv = append([]string{p}, argv[1:]...)
	}
	// A dead block left under this tag would shadow the new one.
	if b, err := r.resolve(a, proc.Ident{}); err == nil && b.dead {
		if _, err := r.rx("block", "close", "-s", b.session, b.id); err != nil {
			return 0, err
		}
	}
	s, err := r.record.lookup(r.server)
	if err != nil {
		return 0, err
	}
	var b rblock
	if s != "" {
		w, err := rjson[struct {
			Blocks []string `json:"block_ids"`
		}](r, slices.Concat([]string{"run", "-s", s, "-c", cwd, "--label", tag, "--shell=none", "--keep-open", "--focus=false", "--json", "--"}, argv)...)
		switch {
		case gone(err):
			s = ""
		case err != nil:
			return 0, err
		case len(w.Blocks) == 0:
			return 0, errors.New("rex run made no block")
		default:
			b = rblock{session: s, id: w.Blocks[0]}
		}
	}
	if s == "" {
		n, err := rjson[struct {
			SessionID string `json:"session_id"`
			Windows   []struct {
				Blocks []string `json:"block_ids"`
			} `json:"initial_windows"`
		}](r, slices.Concat([]string{"new", rexSession, "-c", cwd, "--shell=none", "--keep-open", "--json", "--"}, argv)...)
		if err != nil {
			return 0, err
		}
		if err := r.record.own(r.server, n.SessionID); err != nil {
			r.rx("kill", n.SessionID)
			return 0, err
		}
		if len(n.Windows) == 0 || len(n.Windows[0].Blocks) == 0 {
			return 0, errors.New("rex new made no block")
		}
		b = rblock{session: n.SessionID, id: n.Windows[0].Blocks[0]}
		// The seat already runs; unlabelled, nothing could find or end it.
		if _, err := r.rx("block", "rename", "-s", b.session, b.id, tag); err != nil {
			r.rx("kill", b.session)
			return 0, err
		}
	}
	// A seat that already exited has no child: pid 0.
	p, err := method[rproc](r, b, "process", nil)
	if err != nil || p.Child == nil {
		return 0, err
	}
	return p.Child.PID, nil
}

func (r *rex) PanePID(a Addr, id proc.Ident) (int, error) {
	b, err := r.proven(a, id)
	return b.pid, err
}

func (r *rex) Alive(a Addr, id proc.Ident) proc.State {
	b, err := r.proven(a, id)
	return check(b.pid, err, id, r.probe)
}

func (r *rex) Can() Caps { return Caps{ReadJoined: r.readJoined} }

// Read reads the vt format, which keeps every row of the screen after the scrollback; the text
// format drops the trailing blank rows, so it cannot say where the screen starts. The size is
// read before and after, so no resize falls between.
func (r *rex) Read(a Addr, id proc.Ident, lines int) (Screen, error) {
	b, err := r.resolve(a, id)
	if err != nil {
		return Screen{}, err
	}
	rows, err := r.rows(b)
	if err != nil {
		return Screen{}, err
	}
	vt, err := r.format(b, map[string]any{"format": "vt"})
	if err == nil {
		var again int
		if again, err = r.rows(b); err == nil && again != rows {
			err = fmt.Errorf("rex block %s resized while it was read", b.id)
		}
	}
	if err != nil {
		return Screen{}, err
	}
	segs := strings.Split(vt, "\r\n")
	for i := range segs {
		if segs[i], err = plain(segs[i]); err != nil {
			return Screen{}, fmt.Errorf("rex block %s: %w", b.id, err)
		}
	}
	s := split(strings.Join(segs, "\n")+"\n", rows)
	if drop := len(s.Lines) - s.Visible - lines; drop > 0 {
		s.Lines = s.Lines[drop:]
	}
	return s, nil
}

// readJoined reads the text format with wrapped rows joined and trailing spaces trimmed.
func (r *rex) readJoined(a Addr, id proc.Ident, lines int) ([]string, error) {
	b, err := r.resolve(a, id)
	if err != nil {
		return nil, err
	}
	rows, err := r.rows(b)
	if err != nil {
		return nil, err
	}
	text, err := r.format(b, map[string]any{"format": "text", "unwrap": true, "trim": true})
	if err != nil {
		return nil, err
	}
	l := screenLines(text)
	return l[max(0, len(l)-lines-rows):], nil
}

func (r *rex) rows(b rblock) (int, error) {
	s, err := method[struct {
		Rows int `json:"rows"`
	}](r, b, "size", nil)
	return s.Rows, err
}

// rexReply is the most a rex reply holds, and so the most of a block's output one read takes.
const rexReply = 983040

// rexSteps is how far a read's cut may move to reach a character boundary.
const rexSteps = 8

// format returns the last rexReply bytes of the block's output in req's format, without the
// first line when the cut fell before it. The first call asks only for the output's size.
func (r *rex) format(b rblock, req map[string]any) (string, error) {
	req["max_bytes"] = 1
	f, err := method[struct {
		Content string `json:"content"`
		ID      *int   `json:"id"`
		Total   int    `json:"total"`
	}](r, b, "format", req)
	if err != nil || f.ID == nil {
		return f.Content, err
	}
	type part struct {
		Data string `json:"data"`
		EOF  bool   `json:"eof"`
	}
	read := func(off, max int) (part, error) {
		return method[part](r, b, "blob_read", map[string]int{"id": *f.ID, "offset": off, "max_bytes": max})
	}
	// Rex reads each stray byte of a character the cut splits as U+FFFD, so the cut moves on a
	// byte at a time until the read starts with another rune: a character boundary. A real U+FFFD
	// there is passed too, 3 bytes in all; rexSteps clears 3 stray bytes and a real U+FFFD.
	start := max(0, f.Total-rexReply)
	for step := 0; start > 0; step++ {
		p, err := read(start, 16)
		if err != nil {
			return "", err
		}
		if !strings.HasPrefix(p.Data, "\uFFFD") {
			break
		}
		if step == rexSteps {
			return "", fmt.Errorf("rex block %s: no character starts within %d bytes of %d", b.id, rexSteps, start-rexSteps)
		}
		start++
	}
	var out strings.Builder
	off := start
	for off < f.Total {
		p, err := read(off, rexReply)
		if err != nil {
			return "", err
		}
		if p.Data == "" && !p.EOF {
			return "", fmt.Errorf("rex block %s: blob_read at %d of %d returned nothing", b.id, off, f.Total)
		}
		out.WriteString(p.Data)
		off += len(p.Data)
		if p.EOF {
			break
		}
	}
	// A read that ends before or after the output's total dropped or repeated bytes.
	if off != f.Total {
		return "", fmt.Errorf("rex block %s: read %d bytes of its output to %d, not its %d", b.id, off-start, off, f.Total)
	}
	s := out.String()
	if start > 0 {
		_, s, _ = strings.Cut(s, "\n")
	}
	return s, nil
}

// vtSeq is all the vt format writes inside a row: SGR, a move right over blank cells, and OSC 8
// hyperlinks.
var vtSeq = regexp.MustCompile(`^(?:\x1b\[[0-9;:]*m|\x1b\[([0-9]*)C|\x1b\]8;[^\x07\x1b]*(?:\x07|\x1b\\))`)

// plain is a vt row's text, without its trailing spaces. Any other escape or control byte fails
// it, rather than misplace what follows.
func plain(row string) (string, error) {
	var out strings.Builder
	for {
		i := strings.IndexFunc(row, func(c rune) bool { return c < 0x20 || c == 0x7f })
		if i < 0 {
			out.WriteString(row)
			return strings.TrimRight(out.String(), " "), nil
		}
		out.WriteString(row[:i])
		m := vtSeq.FindStringSubmatchIndex(row[i:])
		if m == nil {
			return "", fmt.Errorf("unexpected %q in its vt screen", row[i:min(len(row), i+8)])
		}
		if m[2] >= 0 {
			n, _ := strconv.Atoi(row[i+m[2] : i+m[3]])
			out.WriteString(strings.Repeat(" ", max(1, n)))
		}
		row = row[i+m[1]:]
	}
}

// Ring writes the doorbell, then Enter as a key: two writes, as tmux makes them.
func (r *rex) Ring(a Addr, id proc.Ident) error {
	b, err := r.resolve(a, id)
	if err != nil {
		return err
	}
	if _, err := method[json.RawMessage](r, b, "write", map[string]string{"data": Doorbell}); err != nil {
		return err
	}
	_, err = r.rx("send-key", "-s", b.session, "-b", b.id, "enter")
	return err
}

// Notify posts a desktop notification once the lead's block resolves; it never writes to the
// block. Rex has no notification a client outside the block can raise.
func (r *rex) Notify(a Addr, text string) error {
	if _, err := r.resolve(a, proc.Ident{}); err != nil {
		return err
	}
	argv, err := desktop.Argv("munsu", text, false)
	if err == nil {
		_, err = r.run(false, argv...)
	}
	return err
}

func (r *rex) Kill(a Addr, id proc.Ident) error {
	b, err := r.proven(a, id)
	if errors.Is(err, ErrGone) {
		return nil
	}
	if err != nil {
		return err
	}
	// A dead block holds no process to signal.
	if !b.dead {
		if err := killable(b.pid, id, r.probe); err != nil {
			return err
		}
	}
	_, err = r.rx("block", "close", "-s", b.session, b.id)
	return err
}

func (r *rex) Attach(a Addr, id proc.Ident) error {
	cmds, err := r.attach(a, id)
	for _, c := range cmds {
		if err == nil {
			_, err = r.run(false, c...)
		}
	}
	return err
}

func (r *rex) AttachCmd(a Addr, id proc.Ident) (string, error) {
	return shellLine(r.attach(a, id))
}

// attach focuses the block in its window, then has Rex's app show that window: a client action,
// so it needs exactly one app client connected, or REX_CLIENT.
func (r *rex) attach(a Addr, id proc.Ident) ([][]string, error) {
	b, err := r.resolve(a, id)
	if err != nil {
		return nil, err
	}
	return [][]string{r.argv("focus", "-s", b.session, b.id),
		r.argv("do", "session.select", "session_id="+b.session, "window_id="+b.window)}, nil
}

// Adopt takes the block REX_BLOCK names, once this server says it is that block; one it does not
// know, as from another server's terminal, leaves the lead inbox-only.
func (r *rex) Adopt() (Addr, error) {
	blk := r.env("REX_BLOCK")
	if blk == "" {
		return Addr{}, ErrNoPane
	}
	in, err := rjson[struct {
		Block rinfo `json:"block"`
	}](r, "block", "inspect", blk, "--json")
	switch {
	case gone(err):
		return Addr{}, ErrNoPane
	case err != nil:
		return Addr{}, err
	case in.Block.BlockID != blk:
		return Addr{}, ErrNoPane
	}
	return LeadAddr(blk), nil
}
