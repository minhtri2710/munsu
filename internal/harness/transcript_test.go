package harness

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

const (
	tCall   = `{"type":"assistant","uuid":"bbbbbbb2","parentUuid":"aaaaaaa2","message":{"content":[{"type":"thinking","thinking":"hm"},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}}],"stop_reason":"tool_use"}}`
	tResult = `{"type":"user","uuid":"ddddddd2","parentUuid":"bbbbbbb2","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"a.go"}],"is_error":true}]}}`
	tCut    = `{"type":"user","uuid":"eeeeeee1","parentUuid":"ddddddd2","message":{"content":[{"type":"text","text":"[Request interrupted by user for tool use]"}]}}`
	// A rewound branch from the first answer.
	tOther  = `{"type":"user","uuid":"12121212","parentUuid":"ccccccc1","message":{"content":"instead"}}`
	pCalls  = `{"type":"message","id":"00000006","parentId":"00000005","message":{"role":"assistant","content":[{"type":"toolCall","id":"c1","name":"read","arguments":{"path":"a.go"}}],"stopReason":"toolUse"}}`
	pOutput = `{"type":"message","id":"00000007","parentId":"00000006","message":{"role":"toolResult","toolCallId":"c1","content":[{"type":"text","text":"package a"}]}}`
	pAbort  = `{"type":"message","id":"00000008","parentId":"00000007","message":{"role":"assistant","content":[],"stopReason":"aborted"}}`
)

// shows is a block as one word per field a reader sees.
func shows(bs []Block) []string {
	var out []string
	for _, b := range bs {
		s := b.Type + " " + b.Text
		if b.Type == BlockTool {
			s = b.Type + " " + b.Name + " " + string(b.Input) + " " + b.Output + map[bool]string{true: " done"}[b.Done] + map[bool]string{true: " failed"}[b.Failed]
		}
		out = append(out, strings.TrimSpace(s))
	}
	return out
}

// TestTranscript: a page's blocks and the latest turn's state, by session store.
func TestTranscript(t *testing.T) {
	for _, tc := range []struct {
		name, store string
		lines       []string
		want        []string
		state, turn string
	}{
		{"claude answered", "claude", []string{cMeta, cU1, cA1}, []string{"user one\nmore", "assistant OK"}, TurnEnded, "aaaaaaa1"},
		{"claude in a tool call", "claude", []string{cU1, cA1, cSys, cU2, tCall}, []string{"user one\nmore", "assistant OK", "user two", "thinking hm", `tool Bash {"command":"ls"}`}, TurnRunning, "aaaaaaa2"},
		{"claude cut off", "claude", []string{cU2, tCall, tResult, tCut}, []string{"user two", "thinking hm", `tool Bash {"command":"ls"} a.go done failed`, "interrupted"}, TurnInterrupted, "aaaaaaa2"},
		{"claude half-written line", "claude", []string{cU1, cA1, `{"type":"user","uu`}, []string{"user one\nmore", "assistant OK"}, TurnEnded, "aaaaaaa1"},
		{"claude compacted keeps the history", "claude", []string{cU1, cA1, strings.Replace(cCompat, "ccccccc3", "bbbbbbb1", 1), cSum}, []string{"user one\nmore", "assistant OK", "compaction summary"}, TurnEnded, "aaaaaaa1"},
		{"pi running", "pi", []string{pHead, pM, pU1, pC1, pA1, pU2, pCalls}, []string{"user one", "user two", `tool read {"path":"a.go"}`}, TurnRunning, "00000005"},
		{"pi aborted", "pi", []string{pHead, pM, pU1, pC1, pA1, pU2, pCalls, pOutput, pAbort}, []string{"user one", "user two", `tool read {"path":"a.go"} package a done`, "interrupted"}, TurnInterrupted, "00000005"},
	} {
		tr := stores[tc.store].Follow(session(t, tc.lines...))
		p, err := tr.Page("", 100)
		noErr(t, err)
		state, turn, err := tr.LastTurn()
		noErr(t, err)
		if got := shows(p.Blocks); !slices.Equal(got, tc.want) || state != tc.state || turn != tc.turn {
			t.Errorf("%s: %q %s %s, want %q %s %s", tc.name, got, state, turn, tc.want, tc.state, tc.turn)
		}
	}
}

// TestTranscriptFollow: a follow reads what the file gained, pages backwards, refuses a cursor
// its branch left and reads a replaced file anew.
func TestTranscriptFollow(t *testing.T) {
	path := session(t, cU1, cA1, cSys, "")
	tr := stores["claude"].Follow(path)
	write := func(lines ...string) {
		t.Helper()
		noErr(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600))
	}
	page := func(before string, limit int) TranscriptPage {
		t.Helper()
		p, err := tr.Page(before, limit)
		noErr(t, err)
		return p
	}
	page("", 100)
	write(cU1, cA1, cSys, cU2, cA2[:20])
	if got := shows(page("", 100).Blocks); got[len(got)-1] != "user two" {
		t.Errorf("half line: %q", got)
	}
	write(cU1, cA1, cSys, cU2, strings.Replace(cA2, "ddddddd2", "aaaaaaa2", 1), "")
	newest := page("", 2)
	older := page(newest.Older, 2)
	if got := shows(newest.Blocks); !slices.Equal(got, []string{"user two", "assistant done"}) {
		t.Errorf("newest: %q", got)
	}
	if got := shows(older.Blocks); !slices.Equal(got, []string{"user one\nmore", "assistant OK"}) || older.Older != "" || older.Cut {
		t.Errorf("older: %q %q %v", got, older.Older, older.Cut)
	}
	write(cU1, cA1, cSys, cU2, strings.Replace(cA2, "ddddddd2", "aaaaaaa2", 1), tOther, "")
	if _, err := tr.Page(newest.Last, 2); !errors.Is(err, ErrMoved) {
		t.Errorf("cursor off the branch: %v", err)
	}
	write(cU1, "")
	if got := shows(page("", 100).Blocks); !slices.Equal(got, []string{"user one\nmore"}) {
		t.Errorf("replaced file: %q", got)
	}
	noErr(t, os.Remove(path))
	if _, err := tr.Page("", 1); !errors.Is(err, ErrNoSessionFile) {
		t.Errorf("gone: %v", err)
	}
}
