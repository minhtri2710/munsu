package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
)

// Point is the end of one finished turn of a conversation, which munsu rewind cuts it at.
type Point struct {
	// ID is the id of the turn's last entry in the harness's session file.
	ID string
	At time.Time
	// Prompt is the first line of what the turn answered, as the file holds it: untrusted text,
	// not yet stripped or redacted.
	Prompt string
	// End is a turn nothing follows, so a cut there changes nothing.
	End bool
}

// Conversation is the current branch of a session file.
type Conversation struct {
	Points []Point
	// Compacted is a branch the harness compacted: no point before the compaction is offered.
	Compacted bool
	// Entries are the ids of the branch's prompts, tool results and answers since its last
	// compaction, in order. A local command and a harness's own notes are not among them, so two
	// files with equal Entries hold the same conversation.
	Entries []string
}

const (
	// sessionBytes is the largest session file munsu reads.
	sessionBytes = 64 << 20
	promptBytes  = 4 << 10
)

// entry is one line of a session file that takes part in its tree.
type entry struct {
	id, parent string
	at         time.Time
	// prompt opens a turn, content is part of the conversation, final is an answer that ends a turn.
	prompt, content, final, compaction bool
	text                               string
	// end is the offset in the file just past the entry's line.
	end int
}

// sessionLines calls f with each line of data and the offset past it. A last line with no
// newline that is not JSON is one the harness is still writing, and is left out.
func sessionLines(data []byte, f func(line []byte, end int) error) error {
	for off := 0; off < len(data); {
		n := bytes.IndexByte(data[off:], '\n')
		line, end := data[off:], len(data)
		if n >= 0 {
			line, end = data[off:off+n], off+n+1
		}
		off = end
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if !json.Valid(line) {
			if n < 0 {
				return nil
			}
			return errors.New("a line of it is not JSON")
		}
		if err := f(line, end); err != nil {
			return err
		}
	}
	return nil
}

// textOf is the text of a message's content, a string or a list of blocks, and whether it holds
// a tool result.
func textOf(raw json.RawMessage) (text string, toolResult bool) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, false
	}
	var blocks []struct{ Type, Text string }
	if json.Unmarshal(raw, &blocks) != nil {
		return "", false
	}
	var out []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			out = append(out, b.Text)
		case "tool_result":
			toolResult = true
		}
	}
	return strings.Join(out, "\n"), toolResult
}

// claudeCommand is the name of the command a user entry records, such as /usage, and whether the
// entry records a command or its output at all.
func claudeCommand(text string) (string, bool) {
	if rest, ok := strings.CutPrefix(text, "<command-message>"); ok {
		_, after, _ := strings.Cut(rest, "</command-message>")
		text = strings.TrimSpace(after)
	}
	if rest, ok := strings.CutPrefix(text, "<command-name>"); ok {
		name, _, _ := strings.Cut(rest, "</command-name>")
		return name, true
	}
	return "", strings.HasPrefix(text, "<local-command-")
}

// claudeEntries reads claude's session file: a tree by uuid and parentUuid beside lines that
// are no part of it. The leaf is the last user, assistant, system or attachment entry.
func claudeEntries(data []byte) (all map[string]entry, leaf string, err error) {
	all = map[string]entry{}
	err = sessionLines(data, func(line []byte, end int) error {
		var l struct {
			Type, UUID, Subtype                   string
			ParentUUID                            string `json:"parentUuid"`
			Timestamp                             time.Time
			IsSidechain, IsMeta, IsCompactSummary bool
			APIError                              bool `json:"isApiErrorMessage"`
			Message                               struct {
				Content    json.RawMessage
				StopReason string `json:"stop_reason"`
			}
		}
		if err := json.Unmarshal(line, &l); err != nil {
			return fmt.Errorf("a line of it is not a claude entry: %w", err)
		}
		if l.UUID == "" || l.IsSidechain {
			return nil
		}
		e := entry{id: l.UUID, parent: l.ParentUUID, at: l.Timestamp, end: end,
			compaction: l.Type == "system" && l.Subtype == "compact_boundary" || l.IsCompactSummary}
		switch l.Type {
		case "user":
			text, result := textOf(l.Message.Content)
			name, command := claudeCommand(text)
			switch {
			case l.IsMeta:
			case l.IsCompactSummary, result:
				e.content = true
			case command:
				e.prompt, e.text = name != "", name
			default:
				e.prompt, e.content, e.text = true, true, text
			}
		case "assistant":
			e.content = true
			e.final = !l.APIError && slices.Contains([]string{"end_turn", "stop_sequence", "max_tokens"}, l.Message.StopReason)
		case "system", "attachment":
		default:
			// Another kind of entry may link two of these, but none is the branch's end.
			all[e.id] = e
			return nil
		}
		all[e.id], leaf = e, e.id
		return nil
	})
	return all, leaf, err
}

// piVersion is the pi session format munsu reads.
const piVersion = 3

// piEntries reads pi's session file: a header, then a tree by id and parentId whose leaf is the
// last entry.
func piEntries(data []byte) (all map[string]entry, leaf string, err error) {
	all = map[string]entry{}
	header := false
	err = sessionLines(data, func(line []byte, end int) error {
		var l struct {
			Type, ID  string
			Version   int
			ParentID  string `json:"parentId"`
			Timestamp time.Time
			Message   struct {
				Role       string
				Content    json.RawMessage
				StopReason string `json:"stopReason"`
			}
		}
		if err := json.Unmarshal(line, &l); err != nil {
			return fmt.Errorf("a line of it is not a pi entry: %w", err)
		}
		if !header {
			if l.Type != "session" || l.Version != piVersion {
				return fmt.Errorf("it does not start with a version %d session header", piVersion)
			}
			header = true
			return nil
		}
		if l.ID == "" {
			return errors.New("an entry of it has no id")
		}
		e := entry{id: l.ID, parent: l.ParentID, at: l.Timestamp, end: end, compaction: l.Type == "compaction"}
		if l.Type == "message" {
			switch l.Message.Role {
			case "user":
				e.prompt, e.content = true, true
				e.text, _ = textOf(l.Message.Content)
			case "toolResult":
				e.content = true
			case "assistant":
				e.content = true
				e.final = l.Message.StopReason == "stop" || l.Message.StopReason == "length"
			}
		}
		all[e.id], leaf = e, e.id
		return nil
	})
	return all, leaf, err
}

// branch is the entries from the root to leaf.
func branch(all map[string]entry, leaf string) []entry {
	var out []entry
	for seen := map[string]bool{}; leaf != "" && !seen[leaf]; {
		e, ok := all[leaf]
		if !ok {
			break
		}
		seen[leaf] = true
		out, leaf = append(out, e), e.parent
	}
	slices.Reverse(out)
	return out
}

// conversation is the current branch's finished turns: a turn runs from a prompt to the next,
// and is finished when the last thing in it is an answer that ends a turn.
func conversation(b []entry) Conversation {
	var c Conversation
	var prompt string
	var last *Point
	open := false
	flush := func() {
		if last != nil {
			c.Points = append(c.Points, *last)
			last = nil
		}
	}
	for _, e := range b {
		if e.compaction {
			c = Conversation{Compacted: true}
			last, open = nil, false
		}
		if e.prompt {
			flush()
			open, prompt = true, firstPromptLine(e.text)
		}
		if !e.content {
			continue
		}
		c.Entries = append(c.Entries, e.id)
		last = nil
		if open && e.final && sessionID.MatchString(e.id) {
			last = &Point{ID: e.id, At: e.at, Prompt: prompt}
		}
	}
	flush()
	if n := len(c.Points); n > 0 {
		c.Points[n-1].End = c.Points[n-1].ID == c.Entries[len(c.Entries)-1]
	}
	return c
}

func firstPromptLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimLeft(s, " \t\r\n"), "\n")
	if len(s) > promptBytes {
		n := promptBytes
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n]
	}
	return s
}

func (ss Sessions) parse(data []byte) (map[string]entry, Conversation, error) {
	all, leaf, err := ss.entries(data)
	if err != nil {
		return nil, Conversation{}, err
	}
	b := branch(all, leaf)
	if len(b) == 0 {
		return nil, Conversation{}, errors.New("it holds no conversation munsu can read")
	}
	return all, conversation(b), nil
}

func readSession(path string) ([]byte, error) {
	data, err := store.ReadNoFollow(path, sessionBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoSessionFile
	}
	return data, err
}

// Read is the conversation of the session file at path.
func (ss Sessions) Read(path string) (Conversation, error) {
	data, err := readSession(path)
	if err != nil {
		return Conversation{}, fmt.Errorf("read %s: %w", path, err)
	}
	_, c, err := ss.parse(data)
	if err != nil {
		return Conversation{}, fmt.Errorf("read %s: %w", path, err)
	}
	return c, nil
}

// Truncate writes to dst, which must not exist, the lines of the session file at path up to and
// including entry id. path is only read.
func (ss Sessions) Truncate(path, dst, id string) error {
	data, err := readSession(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	all, _, err := ss.parse(data)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	e, ok := all[id]
	if !ok {
		return fmt.Errorf("%s holds no entry %s", path, id)
	}
	out := data[:e.end]
	if out[len(out)-1] != '\n' {
		out = append(slices.Clip(out), '\n')
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(out)
	return errors.Join(werr, f.Sync(), f.Close())
}

// Holds reports whether the session file at path has entry id.
func (ss Sessions) Holds(path, id string) (bool, error) {
	data, err := readSession(path)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	all, _, err := ss.entries(data)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	_, ok := all[id]
	return ok, nil
}

// cutGrace is how long a cut's output is read after it exits.
const cutGrace = time.Second

// RunCut runs argv, the command that writes a cut copy of a conversation, in dir with env and no
// input, until ctx ends it. A failed run's error ends with the last of what it printed.
func RunCut(ctx context.Context, argv, env []string, dir string) error {
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	out := &proc.Ends{N: 2 << 10}
	c.Env, c.Dir, c.Stdout, c.Stderr = env, dir, out, out
	if err := proc.Run(c, cutGrace); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			err = cerr
		}
		return &CutError{Err: err, Output: string(out.Bytes())}
	}
	return nil
}

// CutError is a cut command that failed. Output is what it printed, untrusted.
type CutError struct {
	Err    error
	Output string
}

func (e *CutError) Error() string { return e.Err.Error() }
func (e *CutError) Unwrap() error { return e.Err }
