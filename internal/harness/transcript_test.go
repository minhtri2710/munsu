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

// claudeKeys adds to line the keys claude writes on each entry, its version a string.
func claudeKeys(line string) string {
	return `{"version":"2.1.354","sessionId":"s","cwd":"/x","gitBranch":"main","userType":"external","entrypoint":"cli","isSidechain":false,` + line[1:]
}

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
		lines := tc.lines
		if tc.store == "claude" {
			lines = nil
			for _, l := range tc.lines {
				lines = append(lines, claudeKeys(l))
			}
		}
		tr := stores[tc.store].Follow(session(t, lines...))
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

// The lines of a session as claude 2.1.354 and pi 1.11.0 write them, every key and value type of
// an entry, every value made up.
const (
	rcBase = `"version":"2.1.354","sessionId":"s","session_id":"s","cwd":"/x","gitBranch":"main","userType":"external","entrypoint":"cli","isSidechain":false,"timestamp":"2026-01-01T10:00:00.000Z"`
	rcUser = `{` + rcBase + `,"type":"user","uuid":"u1","parentUuid":null,"message":{"role":"user","content":"do it"},"origin":{"kind":"human"},"promptId":"p","promptSource":"typed","permissionMode":"default","turnOrigin":"human","turnPosition":{"promptIndex":1,"turnIndex":1},"turnPromptId":"p","sandboxed":false}`
	rcAtt  = `{` + rcBase + `,"type":"attachment","uuid":"t1","parentUuid":"u1","attachment":{"type":"context","content":"c","addedNames":["a"],"isInitial":true,"skillCount":2,"files":[]},"rendered":[{"content":"r"}],"renderedRole":"user"}`
	rcCall = `{` + rcBase + `,"type":"assistant","uuid":"a1","parentUuid":"t1","apiBlockIndex":0,"madeBy":"m","requestRef":"r","requestedModel":"m","thinkingDurationMs":5,"toolInputStreamMs":5,"perTurnEffort":null,"wireToolInputs":{"c1":{"command":"ls"}},"message":{"id":"m","type":"message","role":"assistant","model":"m","container":null,"context_management":null,"diagnostics":null,"stop_details":null,"stop_sequence":null,"stop_reason":"tool_use","usage":{"input_tokens":1},"content":[{"type":"thinking","thinking":"hm","signature":"s"},{"type":"text","text":"looking"},{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"ls"},"caller":{"type":"direct"}}]}}`
	rcRes  = `{` + rcBase + `,"type":"user","uuid":"r1","parentUuid":"a1","sourceToolAssistantUUID":"a1","toolUseResult":{"stdout":"a.go","stderr":""},"toolResultScreened":false,"permissionDecision":{"decision":"allow","reasonType":"mode","source":"mode"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"a.go","is_error":false}]}}`
	rcSys  = `{` + rcBase + `,"type":"system","subtype":"turn_duration","uuid":"y1","parentUuid":"r1","isMeta":false,"level":"info","stopReason":"","durationMs":5,"messageCount":3,"hasOutput":true,"hookCount":1,"hookInfos":[{"command":"h","durationMs":1}],"hookErrors":[],"preventedContinuation":false,"toolUseID":"c1"}`
	rcDone = `{` + rcBase + `,"type":"assistant","uuid":"a2","parentUuid":"y1","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"done"}]}}`

	rpHead  = `{"type":"session","version":3,"id":"s","timestamp":"2026-01-01T10:00:00.000Z","cwd":"/x"}`
	rpSys   = `{"type":"message","id":"00000001","parentId":null,"timestamp":"2026-01-01T10:00:00.000Z","message":{"role":"system","content":"","sections":{"cwd":"/x"},"toolsAdded":[{"name":"read","description":"d","parameters":{}}],"timestamp":1767261600000}}`
	rpModel = `{"type":"model_change","id":"00000002","parentId":"00000001","timestamp":"2026-01-01T10:00:00.000Z","provider":"p","modelId":"m"}`
	rpUser  = `{"type":"message","id":"00000003","parentId":"00000002","timestamp":"2026-01-01T10:00:01.000Z","message":{"role":"user","content":[{"type":"text","text":"do it"}],"timestamp":1767261601000}}`
	rpCall  = `{"type":"message","id":"00000004","parentId":"00000003","timestamp":"2026-01-01T10:00:02.000Z","message":{"role":"assistant","api":"a","provider":"p","model":"m","thinkingLevel":"high","usage":{"input":1,"cost":{"total":0}},"stopReason":"toolUse","timestamp":1767261602000,"content":[{"type":"thinking","thinking":"hm","thinkingSignature":"s"},{"type":"toolCall","id":"c1","name":"bash","arguments":{"command":"ls"}}]}}`
	rpRes   = `{"type":"message","id":"00000005","parentId":"00000004","timestamp":"2026-01-01T10:00:03.000Z","message":{"role":"toolResult","toolCallId":"c1","toolName":"bash","isError":false,"content":[{"type":"text","text":"a.go"}],"details":{"truncated":false},"timestamp":1767261603000}}`
	rpUsage = `{"type":"usage","id":"00000006","parentId":"00000005","timestamp":"2026-01-01T10:00:04.000Z","kind":"cache_warm","provider":"p","model":"m","usage":{"input":0}}`
	rpDone  = `{"type":"message","id":"00000007","parentId":"00000006","timestamp":"2026-01-01T10:00:05.000Z","message":{"role":"assistant","content":[{"type":"text","text":"done"}],"stopReason":"stop","timestamp":1767261605000}}`
)

// TestTranscriptFormats: the harnesses' own shapes are read whole; a key of another format or of
// another type costs nothing; and an entry that does not read is counted, keeps the rest and
// leaves a turn it could decide unknown.
func TestTranscriptFormats(t *testing.T) {
	claude := []string{rcUser, rcAtt, rcCall, rcRes, rcSys, rcDone}
	pi := []string{rpHead, rpSys, rpModel, rpUser, rpCall, rpRes, rpUsage, rpDone}
	said := []string{"user do it", "thinking hm", "assistant looking", `tool Bash {"command":"ls"} a.go done`, "assistant done"}
	swap := func(lines []string, i int, old, new string) []string {
		out := slices.Clone(lines)
		out[i] = strings.Replace(out[i], old, new, 1)
		return out
	}
	for _, tc := range []struct {
		name, store string
		lines       []string
		want        []string
		unread      int
		state       string
	}{
		{"claude 2.1.354", "claude", claude, said, 0, TurnEnded},
		{"pi 1.11.0", "pi", pi, []string{"user do it", "thinking hm", `tool bash {"command":"ls"} a.go done`, "assistant done"}, 0, TurnEnded},
		{"keys the format does not use", "claude", swap(claude, 5, `"type":"assistant",`, `"type":"assistant","summary":{},"error":1,"Command":[],"id":7,"parentId":{},`), said, 0, TurnEnded},
		{"a block of a new type", "claude", swap(claude, 5, `"content":[`, `"content":[{"type":"new_kind","x":1},`), said, 0, TurnEnded},
		{"text of a wrong type", "claude", swap(claude, 2, `"text":"looking"`, `"text":{"a":1}`), []string{"user do it", "thinking hm", `tool Bash {"command":"ls"} a.go done`, "assistant done"}, 1, TurnEnded},
		{"a meta entry, which shows nothing, unreadable", "claude", append(slices.Clone(claude), strings.Replace(strings.Replace(rcDone, `"uuid":"a2","parentUuid":"y1"`, `"uuid":"m1","parentUuid":"a2","isMeta":true`, 1), `"content":[{"type":"text","text":"done"}]`, `"content":7`, 1)), said, 0, TurnEnded},
		{"the last answer unreadable", "claude", swap(claude, 5, `"content":[{"type":"text","text":"done"}]`, `"content":7`), said[:4], 1, TurnEnded},
		{"the leaf unreadable in a turn", "claude", append(slices.Clone(claude[:4]), strings.Replace(strings.Replace(rcDone, `"end_turn"`, `7`, 1), `"y1"`, `"r1"`, 1)), said, 1, TurnUnknown},
		{"no stop reason yet", "claude", append(slices.Clone(claude[:4]), strings.Replace(strings.Replace(rcDone, `"end_turn"`, `null`, 1), `"y1"`, `"r1"`, 1)), said, 0, TurnRunning},
		{"pi stop reason of a wrong type", "pi", swap(pi, 7, `"stopReason":"stop"`, `"stopReason":7`), []string{"user do it", "thinking hm", `tool bash {"command":"ls"} a.go done`, "assistant done"}, 1, TurnUnknown},
		{"a prompt unreadable", "claude", swap(claude[:1], 0, `"content":"do it"`, `"content":{}`), nil, 1, TurnUnknown},
		{"an entry with no uuid at the end", "claude", append(slices.Clone(claude[:4]), strings.Replace(rcDone, `"uuid":"a2"`, `"uuid":2`, 1)), said[:4], 1, TurnUnknown},
		{"a half-written line", "claude", append(slices.Clone(claude), rcDone[:80]), said, 0, TurnEnded},
		{"pi message with no role", "pi", swap(pi, 7, `"role":"assistant",`, ""), []string{"user do it", "thinking hm", `tool bash {"command":"ls"} a.go done`}, 1, TurnUnknown},
	} {
		tr := stores[tc.store].Follow(session(t, tc.lines...))
		p, err := tr.Page("", 100)
		noErr(t, err)
		state, _, err := tr.LastTurn()
		noErr(t, err)
		if got := shows(p.Blocks); !slices.Equal(got, tc.want) || p.Unread != tc.unread || state != tc.state {
			t.Errorf("%s: %q unread %d %s, want %q %d %s", tc.name, got, p.Unread, state, tc.want, tc.unread, tc.state)
		}
		// Only the answer that ended the turn is final, never what was said on the way.
		final := -1
		if last := len(tc.want) - 1; tc.state == TurnEnded && tc.want[last] == "assistant done" {
			final = last
		}
		if got := slices.IndexFunc(p.Blocks, func(b Block) bool { return b.Final }); got != final {
			t.Errorf("%s: block %d is final, want %d", tc.name, got, final)
		}
	}
}

// TestTranscriptLinks: a link of another type, at any entry that can hold the branch together,
// is counted and cuts the page there, never read as the branch's first entry.
func TestTranscriptLinks(t *testing.T) {
	claude := []string{rcUser, rcAtt, rcCall, rcRes, rcSys, rcDone}
	pi := []string{rpHead, rpSys, rpModel, rpUser, rpCall, rpRes, rpUsage, rpDone}
	for _, tc := range []struct {
		name, store string
		lines       []string
		line        int
		old, new    string
		blocks      int
		unread      int
		cut         bool
		state       string
	}{
		{"claude null parent is the first entry", "claude", claude, 0, "", "", 5, 0, false, TurnEnded},
		{"claude no parent is the first entry", "claude", claude, 0, `"parentUuid":null,`, "", 5, 0, false, TurnEnded},
		{"claude parent of a shown entry", "claude", claude, 5, `"parentUuid":"y1"`, `"parentUuid":7`, 1, 1, true, TurnEnded},
		{"claude logical parent", "claude", claude, 0, `"parentUuid":null`, `"parentUuid":null,"logicalParentUuid":{}`, 5, 1, true, TurnEnded},
		{"claude parent of an attachment", "claude", claude, 1, `"parentUuid":"u1"`, `"parentUuid":{}`, 4, 1, true, TurnEnded},
		{"claude parent of a system entry", "claude", claude, 4, `"parentUuid":"r1"`, `"parentUuid":[]`, 1, 1, true, TurnEnded},
		{"claude uuid of an attachment", "claude", claude, 1, `"uuid":"t1"`, `"uuid":7`, 4, 1, true, TurnEnded},
		{"claude uuid of a system entry", "claude", claude, 4, `"uuid":"y1"`, `"uuid":{}`, 1, 1, true, TurnEnded},
		{"claude a turn behind the break", "claude", claude[:4], 2, `"parentUuid":"t1"`, `"parentUuid":7`, 3, 1, true, TurnUnknown},
		{"claude no uuid at all is no entry", "claude", append([]string{`{"type":"mode","mode":"normal"}`}, claude...), 0, "", "", 5, 0, false, TurnEnded},
		{"pi null parent is the first entry", "pi", pi, 1, "", "", 4, 0, false, TurnEnded},
		{"pi parent of a message", "pi", pi, 7, `"parentId":"00000006"`, `"parentId":7`, 1, 1, true, TurnEnded},
		{"pi parent of a usage entry", "pi", pi, 6, `"parentId":"00000005"`, `"parentId":{}`, 1, 1, true, TurnEnded},
		{"pi id of a usage entry", "pi", pi, 6, `"id":"00000006"`, `"id":6`, 1, 1, true, TurnEnded},
		{"pi parent of a model change", "pi", pi, 2, `"parentId":"00000001"`, `"parentId":true`, 4, 1, true, TurnEnded},
		{"pi id of a model change", "pi", pi, 2, `"id":"00000002"`, `"id":[]`, 4, 1, true, TurnEnded},
	} {
		lines := slices.Clone(tc.lines)
		if tc.old != "" {
			lines[tc.line] = strings.Replace(lines[tc.line], tc.old, tc.new, 1)
		}
		tr := stores[tc.store].Follow(session(t, lines...))
		p, err := tr.Page("", 100)
		noErr(t, err)
		state, _, err := tr.LastTurn()
		noErr(t, err)
		if len(p.Blocks) != tc.blocks || p.Unread != tc.unread || p.Cut != tc.cut || state != tc.state {
			t.Errorf("%s: %d blocks, unread %d, cut %v, %s; want %d %d %v %s", tc.name, len(p.Blocks), p.Unread, p.Cut, state, tc.blocks, tc.unread, tc.cut, tc.state)
		}
	}
}
