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
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/desktop"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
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

type rexError struct {
	error
	notFound bool
}

func (e *rexError) Unwrap() error { return e.error }

func (r *rex) argv(args ...string) []string {
	return slices.Concat([]string{"rex", "-S", r.server, "--autostart=false"}, args)
}

func (r *rex) rx(args ...string) ([]byte, error) {
	out, err := r.run(false, r.argv(args...)...)
	return out, rexFail(err)
}

func rexFail(err error) error {
	if err == nil {
		return nil
	}
	s := stderr(err)
	return &rexError{err, strings.Contains(s, ` target "`) && strings.HasSuffix(s, `" not found`)}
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

func gone(err error) bool {
	e, ok := errors.AsType[*rexError](err)
	return ok && e.notFound
}

// resolve finds a's block: a lead's by its block id, a seat's as the block labelled with its tag
// in munsu's session whose process has id's pid, else a block there labelled with its tag whose
// process exited, with pid 0. A live block under the label running another process is not the
// seat's: any client can relabel a block.
func (r *rex) resolve(a Addr, id proc.Ident) (rblock, error) {
	if a.foreign {
		return rblock{}, ErrForeign
	}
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

func (r *rex) reach() error {
	_, err := r.rx("ls", "--json")
	return unreached("the Rex server REX_SERVER names does not answer", "start Rex, then run munsu from one of its terminals", err)
}

func (r *rex) Can() Caps {
	return Caps{Reach: r.reach, ReadJoined: r.readJoined, Type: r.typeIn, View: r.view}
}

// typeIn sends input through rex send's stdin. Rex replaces bytes that are not UTF-8, so those
// type nothing; and it discards, without an error, what is sent to a dead block.
func (r *rex) typeIn(a Addr, id proc.Ident, input []byte) error {
	if !utf8.Valid(input) {
		return &refusal.Refusal{Why: "rex types only UTF-8 text, and these bytes are not, so nothing was typed", Step: "type them with munsu attach"}
	}
	b, err := r.resolve(a, id)
	if err != nil {
		return err
	}
	if b.dead {
		return proc.ErrNoProcess
	}
	err = rexFail(r.feed(input, r.argv("send", "-s", b.session, "-b", b.id)...))
	if gone(err) {
		return proc.ErrNoProcess
	}
	return err
}

// vtCursor is what extra_cursor writes after the last row: the cursor's place on the screen, then
// with a wrap pending the last cell again, which puts the terminal back in that state.
var vtCursor = regexp.MustCompile(`\x1b\[([0-9]+);([0-9]+)H(?:\x1b\[[0-9;:]*m|\x1b\]8;[^\x07\x1b]*(?:\x07|\x1b\\)|[^\x00-\x1f\x7f])*$`)

// rexView is the most of a block's output a view takes: well over a screen and its scrollback.
const rexView = rexReply / 2

// view reads the screen and the cursor's place in one format call, with the size read before and
// after as Read does. Whether the program hides the cursor only the modes call says; a cursor
// neither says the place nor the visibility of is reported as none.
func (r *rex) view(a Addr, id proc.Ident, lines int) (View, error) {
	b, err := r.resolve(a, id)
	if err != nil {
		return View{}, err
	}
	size, err := r.size(b)
	if err != nil {
		return View{}, err
	}
	vt, err := r.format(b, map[string]any{"format": "vt", "extra_cursor": true}, rexView)
	if err != nil {
		return View{}, err
	}
	if again, err := r.size(b); err != nil || again != size {
		return View{}, cmp.Or(err, fmt.Errorf("rex block %s resized while it was read", b.id))
	}
	v := View{Rows: size.Rows, Cols: size.Columns, CursorY: -1, Dead: b.dead}
	x, y := 0, -1
	if m := vtCursor.FindStringSubmatchIndex(vt); m != nil {
		row, _ := strconv.Atoi(vt[m[2]:m[3]])
		col, _ := strconv.Atoi(vt[m[4]:m[5]])
		if row >= 1 && row <= size.Rows && col >= 1 && col <= size.Columns {
			x, y = col-1, row-1
		}
		vt = vt[:m[0]]
	}
	segs := strings.Split(vt, "\r\n")
	if len(segs) < size.Rows {
		return View{}, fmt.Errorf("rex block %s: read %d rows of its %d-row screen", b.id, len(segs), size.Rows)
	}
	segs = segs[max(0, len(segs)-size.Rows-lines):]
	for i := range segs {
		if segs[i], err = vtRow(segs[i], true); err != nil {
			return View{}, fmt.Errorf("rex block %s: %w", b.id, err)
		}
	}
	v.Lines = segs
	if y < 0 || b.dead {
		return v, nil
	}
	modes, err := method[struct {
		Modes []struct {
			Number int  `json:"number"`
			ANSI   bool `json:"ansi"`
			Set    bool `json:"set"`
		} `json:"modes"`
	}](r, b, "modes", nil)
	if err != nil {
		return View{}, err
	}
	for _, m := range modes.Modes {
		// DECTCEM, the DEC private mode that shows the cursor.
		if m.Number == 25 && !m.ANSI && m.Set {
			v.CursorX, v.CursorY = x, y
		}
	}
	return v, nil
}

// Read reads the vt format, which keeps every row of the screen after the scrollback; the text
// format drops the trailing blank rows, so it cannot say where the screen starts. The size is
// read before and after, so no resize falls between.
func (r *rex) Read(a Addr, id proc.Ident, lines int) (Screen, error) {
	b, err := r.resolve(a, id)
	if err != nil {
		return Screen{}, err
	}
	size, err := r.size(b)
	if err != nil {
		return Screen{}, err
	}
	rows := size.Rows
	vt, err := r.format(b, map[string]any{"format": "vt"}, rexReply)
	if err == nil {
		var again rsize
		if again, err = r.size(b); err == nil && again.Rows != rows {
			err = fmt.Errorf("rex block %s resized while it was read", b.id)
		}
	}
	if err != nil {
		return Screen{}, err
	}
	segs := strings.Split(vt, "\r\n")
	for i := range segs {
		if segs[i], err = vtRow(segs[i], false); err != nil {
			return Screen{}, fmt.Errorf("rex block %s: %w", b.id, err)
		}
	}
	s := split(strings.Join(segs, "\n")+"\n", rows)
	if drop := len(s.Lines) - s.Visible - lines; drop > 0 {
		s.Lines = s.Lines[drop:]
	}
	return s, nil
}

func (r *rex) readJoined(a Addr, id proc.Ident, lines int) ([]string, error) {
	b, err := r.resolve(a, id)
	if err != nil {
		return nil, err
	}
	size, err := r.size(b)
	if err != nil {
		return nil, err
	}
	rows := size.Rows
	text, err := r.format(b, map[string]any{"format": "text", "unwrap": true, "trim": true}, rexReply)
	if err != nil {
		return nil, err
	}
	l := screenLines(text)
	return l[max(0, len(l)-lines-rows):], nil
}

type rsize struct {
	Rows    int `json:"rows"`
	Columns int `json:"columns"`
}

func (r *rex) size(b rblock) (rsize, error) { return method[rsize](r, b, "size", nil) }

// rexReply is the most a rex reply holds, and so the most of a block's output one read takes.
const rexReply = 983040

const rexSteps = 8

// format returns at most the last tail bytes of the output, from a whole line.
func (r *rex) format(b rblock, req map[string]any, tail int) (string, error) {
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
	start := max(0, f.Total-tail)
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

// vtSeq is all the vt format writes inside a row: SGR, the erase and the move right over blank
// cells, and OSC 8 hyperlinks.
var vtSeq = regexp.MustCompile(`^(?:\x1b\[[0-9;:]*m|\x1b\[([0-9]{0,5})C|\x1b\[[0-9]{0,5}X|\x1b\]8;[^\x07\x1b]*(?:\x07|\x1b\\))`)

// vtRow is a vt row's text without its trailing spaces, or, to draw it, the row with all but its
// hyperlinks. Any other escape or control byte fails it, rather than misplace what follows or
// reach a viewer's terminal.
func vtRow(row string, draw bool) (string, error) {
	if draw {
		// A terminal reads these C1 characters as the start of a sequence.
		row = strings.Map(func(c rune) rune {
			if c >= 0x80 && c <= 0x9f {
				return -1
			}
			return c
		}, row)
	}
	var out strings.Builder
	for {
		i := strings.IndexFunc(row, func(c rune) bool { return c < 0x20 || c == 0x7f })
		if i < 0 {
			out.WriteString(row)
			if draw {
				return out.String(), nil
			}
			return strings.TrimRight(out.String(), " "), nil
		}
		out.WriteString(row[:i])
		m := vtSeq.FindStringSubmatchIndex(row[i:])
		if m == nil {
			return "", fmt.Errorf("unexpected %q in its vt screen", row[i:min(len(row), i+8)])
		}
		switch {
		case draw:
			// A hyperlink, the one sequence that is not CSI, is dropped.
			if seq := row[i : i+m[1]]; seq[1] == '[' {
				out.WriteString(seq)
			}
		case m[2] >= 0:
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
