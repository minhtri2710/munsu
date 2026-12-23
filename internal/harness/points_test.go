package harness

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// claude's entries as its session file holds them, cut to what munsu reads.
const (
	cMeta = `{"type":"mode","mode":"normal"}`
	cU1   = `{"type":"user","uuid":"aaaaaaa1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","message":{"role":"user","content":"one\nmore"}}`
	cA1   = `{"type":"assistant","uuid":"bbbbbbb1","parentUuid":"aaaaaaa1","timestamp":"2026-01-01T10:00:05Z","message":{"content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn"}}`
	cSys  = `{"type":"system","subtype":"turn_duration","uuid":"ccccccc1","parentUuid":"bbbbbbb1","isMeta":true}`
	cU2   = `{"type":"user","uuid":"aaaaaaa2","parentUuid":"ccccccc1","message":{"content":"two"}}`
	cTool = `{"type":"assistant","uuid":"bbbbbbb2","parentUuid":"aaaaaaa2","message":{"content":[{"type":"tool_use"}],"stop_reason":"tool_use"}}`
	cRes  = `{"type":"user","uuid":"ddddddd2","parentUuid":"bbbbbbb2","message":{"content":[{"type":"tool_result","content":"x"}]}}`
	cSide = `{"type":"assistant","uuid":"eeeeeee2","parentUuid":"ddddddd2","isSidechain":true,"message":{"content":[],"stop_reason":"end_turn"}}`
	cA2   = `{"type":"assistant","uuid":"fffffff2","parentUuid":"ddddddd2","message":{"content":[{"type":"text","text":"done"}],"stop_reason":"end_turn"}}`
	// claude writes an answer's thinking and its text as two entries, each saying the turn ended.
	cThink = `{"type":"assistant","uuid":"abababab","parentUuid":"ddddddd2","message":{"content":[{"type":"thinking"}],"stop_reason":"end_turn"}}`
	cText  = `{"type":"assistant","uuid":"cdcdcdcd","parentUuid":"abababab","message":{"content":[{"type":"text","text":"done"}],"stop_reason":"end_turn"}}`
	// What claude appends for a local command, which is no turn.
	cCaveat = `{"type":"user","uuid":"aaaaaaa3","parentUuid":"fffffff2","isMeta":true,"message":{"content":"<local-command-caveat>x</local-command-caveat>"}}`
	cCmd    = `{"type":"user","uuid":"bbbbbbb3","parentUuid":"aaaaaaa3","message":{"content":"<command-name>/usage</command-name>"}}`
	cOut    = `{"type":"system","subtype":"local_command","uuid":"ccccccc3","parentUuid":"bbbbbbb3"}`
	// A turn not yet answered.
	cU4     = `{"type":"user","uuid":"aaaaaaa4","parentUuid":"ccccccc3","message":{"content":"four"}}`
	cCompat = `{"type":"system","subtype":"compact_boundary","uuid":"99999999","parentUuid":null,"logicalParentUuid":"ccccccc3"}`
	cSum    = `{"type":"user","uuid":"88888888","parentUuid":"99999999","isCompactSummary":true,"message":{"content":"summary"}}`
	cU5     = `{"type":"user","uuid":"aaaaaaa5","parentUuid":"88888888","message":{"content":"five"}}`
	cA5     = `{"type":"assistant","uuid":"bbbbbbb5","parentUuid":"aaaaaaa5","message":{"content":[],"stop_reason":"end_turn"}}`
)

const (
	pHead = `{"type":"session","version":3,"id":"s","cwd":"/x"}`
	pM    = `{"type":"model_change","id":"00000001","parentId":null}`
	pU1   = `{"type":"message","id":"00000002","parentId":"00000001","timestamp":"2026-01-01T10:00:00Z","message":{"role":"user","content":[{"type":"text","text":"one"}]}}`
	pC1   = `{"type":"custom_message","id":"00000003","parentId":"00000002"}`
	pA1   = `{"type":"message","id":"00000004","parentId":"00000003","message":{"role":"assistant","content":[],"stopReason":"stop"}}`
	pU2   = `{"type":"message","id":"00000005","parentId":"00000004","message":{"role":"user","content":"two"}}`
	pT2   = `{"type":"message","id":"00000006","parentId":"00000005","message":{"role":"assistant","content":[],"stopReason":"toolUse"}}`
	pR2   = `{"type":"message","id":"00000007","parentId":"00000006","message":{"role":"toolResult","content":[]}}`
	pA2   = `{"type":"message","id":"00000008","parentId":"00000007","message":{"role":"assistant","content":[],"stopReason":"stop"}}`
	// A turn on another branch from the first answer, which the leaf does not reach.
	pU3 = `{"type":"message","id":"00000009","parentId":"00000004","message":{"role":"user","content":"other"}}`
	pA3 = `{"type":"message","id":"0000000a","parentId":"00000009","message":{"role":"assistant","content":[],"stopReason":"stop"}}`
	pX  = `{"type":"message","id":"0000000b","parentId":"0000000a","message":{"role":"assistant","content":[],"stopReason":"aborted"}}`
	pCo = `{"type":"compaction","id":"0000000c","parentId":"00000008"}`
)

func session(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "s.jsonl")
	noErr(t, os.WriteFile(p, []byte(strings.Join(lines, "\n")), 0o600))
	return p
}

// TestConversation: the turns munsu rewind offers, by session store. A point is "id prompt", a
// "!" marking one the conversation ends at.
func TestConversation(t *testing.T) {
	claude := []string{cMeta, cU1, cA1, cSys, cU2, cTool, cRes, cSide, cA2}
	pi := []string{pHead, pM, pU1, pC1, pA1, pU2, pT2, pR2, pA2}
	with := func(base []string, more ...string) []string { return append(slices.Clone(base), more...) }
	for _, tc := range []struct {
		name, store string
		lines       []string
		points      []string
		compacted   bool
		bad         string
	}{
		{"claude turns, a tool call and a sidechain", "claude", claude, []string{"bbbbbbb1 one", "fffffff2 two!"}, false, ""},
		{"claude answer in two entries", "claude", []string{cU1, cA1, cSys, cU2, cTool, cRes, cThink, cText}, []string{"bbbbbbb1 one", "cdcdcdcd two!"}, false, ""},
		{"claude local command after the last answer", "claude", with(claude, cCaveat, cCmd, cOut), []string{"bbbbbbb1 one", "fffffff2 two!"}, false, ""},
		{"claude turn not answered", "claude", with(claude, cCaveat, cCmd, cOut, cU4), []string{"bbbbbbb1 one", "fffffff2 two"}, false, ""},
		{"claude turn in a tool call", "claude", []string{cU1, cA1, cSys, cU2, cTool, cRes}, []string{"bbbbbbb1 one"}, false, ""},
		{"claude torn last line", "claude", with(claude, `{"type":"user","uu`), []string{"bbbbbbb1 one", "fffffff2 two!"}, false, ""},
		{"claude bad line", "claude", []string{cU1, "{", cA1}, nil, false, "not JSON"},
		{"claude compacted", "claude", with(claude, cCaveat, cCmd, cOut, cCompat, cSum, cU5, cA5), []string{"bbbbbbb5 five!"}, true, ""},
		{"claude nothing", "claude", []string{cMeta}, nil, false, "no conversation"},
		{"pi turns", "pi", pi, []string{"00000004 one", "00000008 two!"}, false, ""},
		{"pi other branch", "pi", with(pi, pU3, pA3), []string{"00000004 one", "0000000a other!"}, false, ""},
		{"pi aborted turn", "pi", with(pi, pU3, pA3, pX), []string{"00000004 one"}, false, ""},
		{"pi compacted", "pi", with(pi, pCo), nil, true, ""},
		{"pi another version", "pi", []string{`{"type":"session","version":2,"id":"s"}`, pM}, nil, false, "version 3"},
		{"pi no header", "pi", []string{pM, pU1}, nil, false, "version 3"},
	} {
		c, err := stores[tc.store].Read(session(t, tc.lines...))
		if tc.bad != "" {
			if err == nil || !strings.Contains(err.Error(), tc.bad) {
				t.Errorf("%s: err %v, want %q", tc.name, err, tc.bad)
			}
			continue
		}
		noErr(t, err)
		var got []string
		for _, p := range c.Points {
			got = append(got, p.ID+" "+p.Prompt+map[bool]string{true: "!"}[p.End])
		}
		if !slices.Equal(got, tc.points) || c.Compacted != tc.compacted {
			t.Errorf("%s: points %q compacted %v, want %q %v", tc.name, got, c.Compacted, tc.points, tc.compacted)
		}
	}
}

// TestTruncate: a cut holds the lines up to the point, so its conversation ends there, and the
// source is only read.
func TestTruncate(t *testing.T) {
	ss := stores["pi"]
	src := session(t, pHead, pM, pU1, pC1, pA1, pU2, pT2, pR2, pA2)
	was, err := os.ReadFile(src)
	noErr(t, err)
	dst := filepath.Join(t.TempDir(), "cut")
	noErr(t, ss.Truncate(src, dst, "00000004"))
	got, err := os.ReadFile(dst)
	noErr(t, err)
	full, err := ss.Read(src)
	noErr(t, err)
	cut, err := ss.Read(dst)
	noErr(t, err)
	now, err := os.ReadFile(src)
	noErr(t, err)
	if string(got) != strings.Join([]string{pHead, pM, pU1, pC1, pA1}, "\n")+"\n" || !slices.Equal(cut.Entries, full.Entries[:2]) || string(now) != string(was) {
		t.Fatalf("cut %q, entries %v of %v", got, cut.Entries, full.Entries)
	}
	if ss.Truncate(src, dst, "00000004") == nil || ss.Truncate(src, filepath.Join(t.TempDir(), "c"), "nothere") == nil {
		t.Fatal("cut over a file, or at no entry")
	}
}
