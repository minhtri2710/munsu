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
// file holds.
type Block struct {
	ID           string
	At           time.Time
	Type, Text   string
	Name, Output string
	Input        json.RawMessage
	Done, Failed bool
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
}

// Follow is the Transcript of the session file at path.
func (ss Sessions) Follow(path string) *Transcript {
	return &Transcript{claude: ss.claude, path: path}
}

func (t *Transcript) reset() {
	t.file, t.off, t.cut, t.header, t.leaf = nil, 0, false, false, ""
	t.nodes, t.results = map[string]node{}, map[string]span{}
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

// line is what a Transcript reads of an entry of either harness.
type sessionEntry struct {
	Type, Subtype string
	ID            string `json:"id"`
	UUID          string
	ParentID      string `json:"parentId"`
	ParentUUID    string `json:"parentUuid"`
	// claude starts a compacted branch with no parent, and names the entry it follows here.
	LogicalParentUUID                     string `json:"logicalParentUuid"`
	Version                               int
	Timestamp                             time.Time
	IsSidechain, IsMeta, IsCompactSummary bool
	APIError                              bool `json:"isApiErrorMessage"`
	Summary                               string
	Message                               struct {
		Role       string
		Content    json.RawMessage
		StopReason string `json:"stopReason"`
		ClaudeStop string `json:"stop_reason"`
		Error      string `json:"errorMessage"`
		// pi's tool result names its call here, claude's in its block.
		ToolCallID string `json:"toolCallId"`
		IsError    bool   `json:"isError"`
		// pi's own shell run, typed with !.
		Command, Output string
	}
}

type contentBlock struct {
	Type, Text, Thinking, ID, Name string
	Input, Arguments, Content      json.RawMessage
	ToolUseID                      string `json:"tool_use_id"`
	IsError                        bool   `json:"is_error"`
}

// contentOf is a message's content, a string or a list of blocks, as blocks.
func contentOf(raw json.RawMessage) []contentBlock {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []contentBlock{{Type: "text", Text: s}}
	}
	var b []contentBlock
	_ = json.Unmarshal(raw, &b)
	return b
}

func (t *Transcript) index(line []byte, at span) error {
	var l sessionEntry
	// A line of another shape is one this reader does not show.
	if json.Unmarshal(line, &l) != nil {
		return nil
	}
	if !t.claude && !t.header && !t.cut {
		if l.Type != "session" || l.Version != piVersion {
			return fmt.Errorf("it does not start with a version %d session header", piVersion)
		}
		t.header = true
		return nil
	}
	n := node{span: at, at: l.Timestamp}
	id := l.ID
	if t.claude {
		if id = l.UUID; id == "" || l.IsSidechain {
			return nil
		}
		if n.parent = l.ParentUUID; n.parent == "" {
			n.parent = l.LogicalParentUUID
		}
		for _, b := range contentOf(l.Message.Content) {
			if b.Type == "tool_result" {
				t.results[b.ToolUseID] = at
			}
		}
	} else {
		// The header, read again while it has no newline yet, is no entry.
		if id == "" || l.Type == "session" {
			return nil
		}
		n.parent = l.ParentID
		if l.Type == "message" && l.Message.Role == "toolResult" {
			t.results[l.Message.ToolCallID] = at
		}
	}
	for _, b := range t.blocks(&l, nil) {
		n.shows = true
		n.prompt = n.prompt || b.Type == BlockUser
		n.interrupted = n.interrupted || b.Type == BlockInterrupted
	}
	if t.claude {
		// A local command's output ends what its entry opened.
		said, _ := textOf(l.Message.Content)
		n.final = l.Type == "system" && l.Subtype == "local_command" || l.Type == "user" && strings.HasPrefix(said, "<local-command-stdout>") ||
			l.Type == "assistant" && (l.APIError || slices.Contains([]string{"end_turn", "stop_sequence", "max_tokens"}, l.Message.ClaudeStop))
	} else {
		n.final = l.Message.Role == "assistant" && slices.Contains([]string{"stop", "length", "error"}, l.Message.StopReason)
	}
	t.nodes[id] = n
	// Another kind of claude entry may link two of these, but none is the branch's end.
	if !t.claude || l.Type == "user" || l.Type == "assistant" || l.Type == "system" || l.Type == "attachment" {
		t.leaf = id
	}
	return nil
}

// blocks are what entry l shows. result gives a tool call's result line, nil while indexing.
func (t *Transcript) blocks(l *sessionEntry, result func(call string) *sessionEntry) []Block {
	id := l.ID
	if t.claude {
		id = l.UUID
	}
	var out []Block
	add := func(b Block) {
		b.ID, b.At = id+"."+strconv.Itoa(len(out)), l.Timestamp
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
					for _, rb := range contentOf(r.Message.Content) {
						if rb.Type == "tool_result" && rb.ToolUseID == b.ID {
							c.Output, c.Failed = joinText(contentOf(rb.Content)), rb.IsError
						}
					}
				} else {
					c.Output, c.Failed = joinText(contentOf(r.Message.Content)), r.Message.IsError
				}
			}
		}
		add(c)
	}
	switch {
	case t.claude && l.IsCompactSummary:
		text(BlockCompaction, joinText(contentOf(l.Message.Content)))
	case t.claude && l.Type == "user" && !l.IsMeta:
		for _, b := range contentOf(l.Message.Content) {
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
		for _, b := range contentOf(l.Message.Content) {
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
		switch m := l.Message; m.Role {
		case "user":
			for _, b := range contentOf(m.Content) {
				if b.Type == "image" {
					b.Text = "[image]"
				}
				text(BlockUser, b.Text)
			}
		case "assistant":
			for _, b := range contentOf(m.Content) {
				switch b.Type {
				case "text":
					text(BlockAssistant, b.Text)
				case "thinking":
					text(BlockThinking, b.Thinking)
				case "toolCall":
					tool(b, b.Arguments)
				}
			}
			switch m.StopReason {
			case "aborted":
				add(Block{Type: BlockInterrupted})
			case "error":
				add(Block{Type: BlockError, Text: m.Error})
			}
		case "bashExecution":
			input, _ := json.Marshal(map[string]string{"command": m.Command})
			add(Block{Type: BlockTool, Name: "shell", Input: input, Output: m.Output, Done: true})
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

func readEntry(f *os.File, at span) (*sessionEntry, error) {
	buf := make([]byte, at.n)
	if _, err := f.ReadAt(buf, at.off); err != nil {
		return nil, err
	}
	var l sessionEntry
	if err := json.Unmarshal(bytes.TrimSpace(buf), &l); err != nil {
		return nil, err
	}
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
	w := TranscriptPage{Cut: !root, Next: t.nodes[before].at}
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
		l, err := readEntry(f, t.nodes[id].span)
		if err != nil {
			t.file = nil
			return TranscriptPage{}, fmt.Errorf("read %s: %w", t.path, err)
		}
		w.Blocks = append(w.Blocks, t.blocks(l, func(call string) *sessionEntry {
			at, ok := results[call]
			if !ok || at.n > windowBytes {
				return nil
			}
			r, err := readEntry(f, at)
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
			case n.prompt:
				state = TurnRunning
			}
		}
		if n.prompt {
			return state, at, nil
		}
		at = n.parent
	}
	return state, "", nil
}
