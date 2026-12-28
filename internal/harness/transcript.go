package harness

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

// The kinds of a Block.
const (
	BlockUser        = "user"
	BlockAssistant   = "assistant"
	BlockThinking    = "thinking"
	BlockTool        = "tool"
	BlockCompaction  = "compaction"
	BlockInterrupted = "interrupted"
	BlockError       = "error"
)

// Block is one thing of a conversation as its session file holds it: untrusted text, neither
// stripped nor redacted. Input and Output are a BlockTool's; Done is a tool whose result the
// file holds. Final is a BlockAssistant of the answer that ended its turn.
type Block struct {
	ID           string
	At           time.Time
	Type, Text   string
	Name, Output string
	Input        json.RawMessage
	Done, Failed bool
	Final        bool
}

// TranscriptPage is a page of the current branch of a session file, oldest block first. First and Last
// are the ids of its end entries. Older is the cursor of the page before it, "" for none; Cut is a
// conversation whose start is past what munsu reads.
type TranscriptPage struct {
	Blocks      []Block
	First, Last string
	Older       string
	Cut         bool
	// Next is when the entry before which the page was read was written, zero for the newest.
	Next time.Time
	// Unread is how many lines of the file it could not read.
	Unread int
}

// ErrMoved is a cursor the current branch does not hold: the conversation moved on to another.
var ErrMoved = errors.New("the conversation no longer holds that entry")

// The most a Transcript reads of one file, of one line, and renders in one page.
var (
	transcriptTail = int64(sessionBytes)
	transcriptLine = 16 << 20
	windowBytes    = int64(8 << 20)
)

type span struct{ off, n int64 }

type node struct {
	parent string
	at     time.Time
	span
	// shows is an entry that renders a block.
	shows bool
	// prompt opens a turn; final ends one, as interrupted does by a person's cut.
	prompt, final, interrupted bool
	// bad is an entry that does not read whole, which may have done any of these.
	bad bool
}

// Transcript follows one session file by offset: it indexes each complete line once and reads a
// page's lines again only to render it.
type Transcript struct {
	mu     sync.Mutex
	claude bool
	path   string
	file   os.FileInfo
	// off is just past the last complete line indexed; cut is a read that began past the start.
	off     int64
	cut     bool
	header  bool
	nodes   map[string]node
	results map[string]span
	leaf    string
	// bad are the offsets of the lines it could not read whole, and lost that of the last one
	// it could not even place.
	bad  map[int64]bool
	lost int64
}

// Follow is the Transcript of the session file at path.
func (ss Sessions) Follow(path string) *Transcript {
	return &Transcript{claude: ss.claude, path: path}
}

func (t *Transcript) reset() {
	t.file, t.off, t.cut, t.header, t.leaf = nil, 0, false, false, ""
	t.nodes, t.results = map[string]node{}, map[string]span{}
	t.bad, t.lost = map[int64]bool{}, 0
}

// open opens the file and indexes what it gained since the last read; a file that shrank or is
// another one is read anew.
func (t *Transcript) open() (*os.File, error) {
	f, err := store.OpenNoFollow(t.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoSessionFile
	}
	if err != nil {
		return nil, err
	}
	if err := t.sync(f); err != nil {
		f.Close()
		t.file = nil
		return nil, fmt.Errorf("read %s: %w", t.path, err)
	}
	return f, nil
}

func (t *Transcript) sync(f *os.File) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if t.file == nil || !os.SameFile(t.file, fi) || fi.Size() < t.off {
		t.reset()
		if fi.Size() > transcriptTail {
			t.off, t.cut = fi.Size()-transcriptTail, true
		}
	}
	// A tail starts in the middle of a line, which is dropped.
	skip := t.cut && t.file == nil
	t.file = fi
	r := bufio.NewReaderSize(io.NewSectionReader(f, t.off, fi.Size()-t.off), 64<<10)
	var line []byte
	for {
		line = line[:0]
		var n int64
		var ended bool
		for !ended {
			part, err := r.ReadSlice('\n')
			n += int64(len(part))
			if len(line)+len(part) <= transcriptLine {
				line = append(line, part...)
			}
			switch {
			case err == nil:
				ended = true
			case errors.Is(err, bufio.ErrBufferFull):
			case errors.Is(err, io.EOF):
				// A last line with no newline is one the harness may still be writing: it is
				// indexed when it is whole JSON, and read again next time.
				if !skip && int64(len(line)) == n && json.Valid(line) {
					return t.index(line, span{t.off, n})
				}
				return nil
			default:
				return err
			}
		}
		if !skip && int64(len(line)) == n && json.Valid(line) {
			if err := t.index(line, span{t.off, n}); err != nil {
				return err
			}
		}
		skip = false
		t.off += n
	}
}

// sessionEntry is what a Transcript reads of an entry of either harness, filled by entryOf from
// its own format's keys.
type sessionEntry struct {
	Type, Subtype, ID, ParentID           string
	Timestamp                             time.Time
	IsSidechain, IsMeta, IsCompactSummary bool
	APIError                              bool
	// Summary is pi's compaction; Version its header's, as written.
	Summary, Version string
	// Role, ToolCallID, Command, Output and IsError are pi's message: its tool result names its
	// call there, and Command and Output are its own shell run, typed with !.
	Role, StopReason, Error, ToolCallID, Command, Output string
	IsError                                              bool
	Content                                              []contentBlock
	// bad is an entry of a type this reader shows that it cannot read whole.
	bad bool
	// oddLink is an id or a parent link of another type, on any entry; broken is one that leaves
	// the entry's parent unknown.
	oddLink, broken bool
}

// unknownParent is the parent of an entry whose link does not read: no entry has this id, so a
// branch that reaches it is cut there and is not taken to start there.
const unknownParent = "\x00"

type contentBlock struct {
	Type, Text, Thinking, ID, Name string
	Input, Arguments, Content      json.RawMessage
	ToolUseID                      string
	IsError                        bool
}

// fields is a JSON object read by its exact keys, each on its own: a key a format does not use,
// or a value of another type, costs nothing else.
type fields map[string]json.RawMessage

func fieldsOf(raw []byte) fields {
	var f fields
	_ = json.Unmarshal(raw, &f)
	return f
}

// str is the string at key, and whether one is there.
func (f fields) str(key string) (string, bool) {
	var s *string
	if json.Unmarshal(f[key], &s) != nil || s == nil {
		return "", false
	}
	return *s, true
}

func (f fields) text(key string) string {
	s, _ := f.str(key)
	return s
}

func (f fields) flag(key string) bool {
	var b bool
	_ = json.Unmarshal(f[key], &b)
	return b
}

// odd reports whether key holds a value that is neither a string nor null.
func (f fields) odd(key string) bool {
	var s *string
	return f[key] != nil && json.Unmarshal(f[key], &s) != nil
}

// contentOf is a message's content, a string or a list of blocks, as blocks; ok is false when
// any of it does not read. A block of a type this reader does not know is left to blocks.
func contentOf(raw json.RawMessage) (out []contentBlock, ok bool) {
	var s *string
	if json.Unmarshal(raw, &s) == nil && s != nil {
		return []contentBlock{{Type: "text", Text: *s}}, true
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil || list == nil {
		return nil, false
	}
	ok = true
	for _, item := range list {
		f := fieldsOf(item)
		b := contentBlock{Text: f.text("text"), Thinking: f.text("thinking"), ID: f.text("id"), Name: f.text("name"), ToolUseID: f.text("tool_use_id"),
			Input: f["input"], Arguments: f["arguments"], Content: f["content"], IsError: f.flag("is_error")}
		var typed bool
		b.Type, typed = f.str("type")
		var need []string
		switch b.Type {
		case "text", "thinking":
			need = []string{b.Type}
		case "tool_use", "toolCall":
			need = []string{"id", "name"}
		case "tool_result":
			need = []string{"tool_use_id"}
			if b.Content != nil {
				_, read := contentOf(b.Content)
				ok = ok && read
			}
		}
		whole := typed
		for _, key := range need {
			_, there := f.str(key)
			whole = whole && there
		}
		if ok = ok && whole; whole {
			out = append(out, b)
		}
	}
	return out, ok
}

// entryOf reads a line of claude's format, or else pi's.
func entryOf(claude bool, line []byte) sessionEntry {
	f := fieldsOf(line)
	m := fieldsOf(f["message"])
	l := sessionEntry{Type: f.text("type")}
	l.Timestamp, _ = time.Parse(time.RFC3339Nano, f.text("timestamp"))
	content := func() {
		var ok bool
		l.Content, ok = contentOf(m["content"])
		l.bad = l.bad || !ok
	}
	if claude {
		l.ID, l.Subtype = f.text("uuid"), f.text("subtype")
		// claude starts a compacted branch with no parent, and names the entry it follows.
		if l.ParentID = f.text("parentUuid"); l.ParentID == "" && !f.odd("parentUuid") {
			l.ParentID = f.text("logicalParentUuid")
		}
		l.broken = f.odd("parentUuid") || l.ParentID == "" && f.odd("logicalParentUuid")
		l.oddLink = l.broken || f.odd("uuid") || f.odd("logicalParentUuid")
		l.IsSidechain, l.IsMeta, l.IsCompactSummary = f.flag("isSidechain"), f.flag("isMeta"), f.flag("isCompactSummary")
		l.APIError, l.StopReason = f.flag("isApiErrorMessage"), m.text("stop_reason")
		if l.Type == "user" || l.Type == "assistant" {
			content()
			// Without its stop reason an answer cannot say whether it ended the turn.
			l.bad = l.bad || l.Type == "assistant" && m.odd("stop_reason")
			// A meta entry shows nothing, so nothing of it is missed.
			l.bad = l.bad && !l.IsMeta
		}
		return l
	}
	l.ID, l.ParentID, l.Version = f.text("id"), f.text("parentId"), string(f["version"])
	l.broken = f.odd("parentId")
	l.oddLink = l.broken || f.odd("id")
	switch l.Type {
	case "compaction":
		var ok bool
		l.Summary, ok = f.str("summary")
		l.bad = !ok
	case "message":
		var ok bool
		l.Role, ok = m.str("role")
		l.bad = !ok
		l.StopReason, l.Error = m.text("stopReason"), m.text("errorMessage")
		switch l.Role {
		case "toolResult":
			l.ToolCallID, ok = m.str("toolCallId")
			l.bad, l.IsError = !ok, m.flag("isError")
			content()
		case "user", "assistant":
			content()
			l.bad = l.bad || l.Role == "assistant" && m.odd("stopReason")
		case "bashExecution":
			l.Command, ok = m.str("command")
			l.bad, l.Output = !ok, m.text("output")
		}
	}
	return l
}

// shownType is an entry of a type this reader shows, which it has to place to show.
func (t *Transcript) shownType(l *sessionEntry) bool {
	if t.claude {
		return (l.Type == "user" || l.Type == "assistant") && !l.IsMeta
	}
	return l.Type == "message" || l.Type == "compaction"
}

func (t *Transcript) index(line []byte, at span) error {
	l := entryOf(t.claude, line)
	if !t.claude && !t.header && !t.cut {
		if l.Type != "session" || l.Version != strconv.Itoa(piVersion) {
			return fmt.Errorf("it does not start with a version %d session header", piVersion)
		}
		t.header = true
		return nil
	}
	// The header, read again while it has no newline yet, is no entry.
	if t.claude && l.IsSidechain || !t.claude && l.Type == "session" {
		return nil
	}
	// Any entry may hold the branch together, so one whose link does not read is counted.
	if l.oddLink {
		t.bad[at.off] = true
	}
	if l.ID == "" {
		if t.shownType(&l) {
			t.bad[at.off], t.lost = true, at.off
		}
		return nil
	}
	if l.bad {
		t.bad[at.off] = true
	}
	n := node{span: at, at: l.Timestamp, parent: l.ParentID, bad: l.bad}
	if l.broken {
		n.parent = unknownParent
	}
	if t.claude {
		for _, b := range l.Content {
			if b.Type == "tool_result" {
				t.results[b.ToolUseID] = at
			}
		}
	} else if l.Type == "message" && l.Role == "toolResult" {
		t.results[l.ToolCallID] = at
	}
	for _, b := range t.blocks(&l, nil) {
		n.shows = true
		n.prompt = n.prompt || b.Type == BlockUser
		n.interrupted = n.interrupted || b.Type == BlockInterrupted
	}
	if t.claude {
		// A local command's output ends what its entry opened.
		said := joinText(l.Content)
		n.final = l.Type == "system" && l.Subtype == "local_command" || l.Type == "user" && strings.HasPrefix(said, "<local-command-stdout>") ||
			l.Type == "assistant" && (l.APIError || t.answers(&l))
	} else {
		n.final = l.Role == "assistant" && (l.StopReason == "error" || t.answers(&l))
	}
	t.nodes[l.ID] = n
	// Another kind of claude entry may link two of these, but none is the branch's end.
	if !t.claude || l.Type == "user" || l.Type == "assistant" || l.Type == "system" || l.Type == "attachment" {
		t.leaf = l.ID
	}
	return nil
}

// answers is whether the assistant's entry l ends its turn with an answer, as its stop reason says.
func (t *Transcript) answers(l *sessionEntry) bool {
	if t.claude {
		return slices.Contains([]string{"end_turn", "stop_sequence", "max_tokens"}, l.StopReason)
	}
	return l.StopReason == "stop" || l.StopReason == "length"
}

// blocks are what entry l shows. result gives a tool call's result line, nil while indexing.
func (t *Transcript) blocks(l *sessionEntry, result func(call string) *sessionEntry) []Block {
	id := l.ID
	var out []Block
	add := func(b Block) {
		b.ID, b.At = id+"."+strconv.Itoa(len(out)), l.Timestamp
		b.Final = b.Type == BlockAssistant && t.answers(l)
		out = append(out, b)
	}
	text := func(kind, s string) {
		if strings.TrimSpace(s) != "" {
			add(Block{Type: kind, Text: s})
		}
	}
	tool := func(b contentBlock, input json.RawMessage) {
		c := Block{Type: BlockTool, Name: b.Name, Input: input}
		if result != nil {
			if r := result(b.ID); r != nil {
				c.Done = true
				if t.claude {
					for _, rb := range r.Content {
						if rb.Type == "tool_result" && rb.ToolUseID == b.ID {
							out, _ := contentOf(rb.Content)
							c.Output, c.Failed = joinText(out), rb.IsError
						}
					}
				} else {
					c.Output, c.Failed = joinText(r.Content), r.IsError
				}
			}
		}
		add(c)
	}
	switch {
	case t.claude && l.IsCompactSummary:
		text(BlockCompaction, joinText(l.Content))
	case t.claude && l.Type == "user" && !l.IsMeta:
		for _, b := range l.Content {
			switch {
			case b.Type == "image":
				text(BlockUser, "[image]")
			case b.Type != "text":
			case interruptText(b.Text):
				add(Block{Type: BlockInterrupted})
			default:
				if name, command := claudeCommand(b.Text); command {
					text(BlockUser, name)
				} else {
					text(BlockUser, b.Text)
				}
			}
		}
	case t.claude && l.Type == "assistant":
		for _, b := range l.Content {
			switch b.Type {
			case "text":
				if l.APIError {
					text(BlockError, b.Text)
				} else {
					text(BlockAssistant, b.Text)
				}
			case "thinking":
				text(BlockThinking, b.Thinking)
			case "tool_use":
				tool(b, b.Input)
			}
		}
	case !t.claude && l.Type == "compaction":
		add(Block{Type: BlockCompaction, Text: l.Summary})
	case !t.claude && l.Type == "message":
		switch l.Role {
		case "user":
			for _, b := range l.Content {
				if b.Type == "image" {
					b.Text = "[image]"
				}
				text(BlockUser, b.Text)
			}
		case "assistant":
			for _, b := range l.Content {
				switch b.Type {
				case "text":
					text(BlockAssistant, b.Text)
				case "thinking":
					text(BlockThinking, b.Thinking)
				case "toolCall":
					tool(b, b.Arguments)
				}
			}
			switch l.StopReason {
			case "aborted":
				add(Block{Type: BlockInterrupted})
			case "error":
				add(Block{Type: BlockError, Text: l.Error})
			}
		case "bashExecution":
			input, _ := json.Marshal(map[string]string{"command": l.Command})
			add(Block{Type: BlockTool, Name: "shell", Input: input, Output: l.Output, Done: true})
		}
	}
	return out
}

func joinText(blocks []contentBlock) string {
	var out []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			out = append(out, b.Text)
		case "image":
			out = append(out, "[image]")
		}
	}
	return strings.Join(out, "\n")
}

// interruptText is the user entry claude writes when a person cuts a turn off.
func interruptText(s string) bool {
	return s == "[Request interrupted by user]" || s == "[Request interrupted by user for tool use]"
}

func readEntry(f *os.File, claude bool, at span) (*sessionEntry, error) {
	buf := make([]byte, at.n)
	if _, err := f.ReadAt(buf, at.off); err != nil {
		return nil, err
	}
	buf = bytes.TrimSpace(buf)
	// The file was rewritten under its index.
	if !json.Valid(buf) {
		return nil, errors.New("an entry is not where it was")
	}
	l := entryOf(claude, buf)
	return &l, nil
}

// Page reads what the file gained, then renders at most limit entries of the current branch that
// show something, those before entry before, or the newest with "".
func (t *Transcript) Page(before string, limit int) (TranscriptPage, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	f, err := t.open()
	if err != nil {
		return TranscriptPage{}, err
	}
	defer f.Close()
	var shown []string
	held, root := before == "", false
	for seen, id := map[string]bool{}, t.leaf; !seen[id]; {
		n, ok := t.nodes[id]
		if !ok {
			root = id == ""
			break
		}
		seen[id] = true
		switch {
		case id == before:
			held = true
		case held && n.shows:
			shown = append(shown, id)
		}
		id = n.parent
	}
	if !held {
		return TranscriptPage{}, ErrMoved
	}
	w := TranscriptPage{Cut: !root, Next: t.nodes[before].at, Unread: len(t.bad)}
	var size int64
	n := 0
	for n < len(shown) && n < limit && (n == 0 || size+t.nodes[shown[n]].n <= windowBytes) {
		size += t.nodes[shown[n]].n
		n++
	}
	ids := slices.Clone(shown[:n])
	slices.Reverse(ids)
	if n == 0 {
		return w, nil
	}
	w.First, w.Last = ids[0], ids[n-1]
	if n < len(shown) {
		w.Older = w.First
	}
	results := maps.Clone(t.results)
	for _, id := range ids {
		l, err := readEntry(f, t.claude, t.nodes[id].span)
		if err != nil {
			t.file = nil
			return TranscriptPage{}, fmt.Errorf("read %s: %w", t.path, err)
		}
		w.Blocks = append(w.Blocks, t.blocks(l, func(call string) *sessionEntry {
			at, ok := results[call]
			if !ok || at.n > windowBytes {
				return nil
			}
			r, err := readEntry(f, t.claude, at)
			if err != nil {
				return nil
			}
			return r
		})...)
	}
	return w, nil
}

// The states of a conversation's latest turn, as its session file records them.
const (
	TurnRunning     = "running"
	TurnEnded       = "ended"
	TurnInterrupted = "interrupted"
	TurnUnknown     = "unknown"
)

// LastTurn is the state of the latest turn of the current branch and the id of the entry that
// opened it, "" when the file holds neither.
func (t *Transcript) LastTurn() (state, id string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	f, err := t.open()
	if err != nil {
		return TurnUnknown, "", err
	}
	defer f.Close()
	state = TurnUnknown
	// A line past the end of the branch that could not be placed may be its end.
	if t.lost > t.nodes[t.leaf].off {
		return state, "", nil
	}
	for seen, at := map[string]bool{}, t.leaf; !seen[at]; {
		n, ok := t.nodes[at]
		if !ok {
			break
		}
		seen[at] = true
		if state == TurnUnknown {
			switch {
			case n.interrupted:
				state = TurnInterrupted
			case n.final:
				state = TurnEnded
			case n.bad:
				return TurnUnknown, "", nil
			case n.prompt:
				state = TurnRunning
			}
		}
		// It may have been the prompt that opened the turn.
		if n.bad {
			return state, "", nil
		}
		if n.prompt {
			return state, at, nil
		}
		at = n.parent
	}
	return state, "", nil
}
