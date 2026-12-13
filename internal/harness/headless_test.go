package harness

import (
	"errors"
	"math"
	"strings"
	"testing"
)

// The fixtures are trimmed from real runs: claude -p --output-format stream-json --verbose and
// codex exec --json; piRun follows pi 1.10's docs/json.md for pi -p --mode json.
const (
	claudeRun = `{"type":"system","subtype":"init","session_id":"s1","tools":[]}
{"type":"assistant","message":{"content":[{"type":"text","text":"looking"}]}}
{"type":"result","subtype":"success","is_error":false,"result":"PASS the diff is sound","total_cost_usd":0.0123,"usage":{"input_tokens":10,"cache_creation_input_tokens":200,"cache_read_input_tokens":3000,"output_tokens":42}}
`
	codexRun = `{"type":"thread.started","thread_id":"t1"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"i0","type":"reasoning","text":"thinking"}}
{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"FAIL a test is missing"}}
{"type":"turn.completed","usage":{"input_tokens":1500,"cached_input_tokens":1000,"output_tokens":77}}
`
	piRun = `{"type":"session","version":3,"id":"s1","timestamp":"2026-12-13T10:00:00.000Z","cwd":"/tree"}
{"type":"agent_start"}
{"type":"message_end","message":{"role":"user","content":"read","timestamp":1}}
{"type":"message_update","usage":{"input":100,"output":1,"cacheRead":0,"cacheWrite":0,"totalTokens":101,"cost":{"total":0}},"assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"look"}}
{"type":"message_end","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hm"},{"type":"text","text":"looking"},{"type":"toolCall","id":"c1","name":"read"}],"usage":{"input":100,"output":20,"cacheRead":0,"cacheWrite":900,"totalTokens":1020,"cost":{"total":0.01}},"stopReason":"toolUse"}}
{"type":"turn_end","message":{"role":"assistant","content":[{"type":"text","text":"looking"}],"usage":{"input":100,"output":20,"cacheRead":0,"cacheWrite":900,"totalTokens":1020,"cost":{"total":0.01}},"stopReason":"toolUse"},"toolResults":[]}
{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"PASS the diff "},{"type":"text","text":"is sound"}],"usage":{"input":50,"output":30,"cacheRead":1000,"cacheWrite":0,"totalTokens":1080,"cost":{"total":0.0025}},"stopReason":"stop"}}
{"type":"agent_end","messages":[],"willRetry":false}
{"type":"agent_settled","aborted":false}
`
	piFailed = `{"type":"message_end","message":{"role":"assistant","content":[],"usage":{"input":10,"output":0,"cacheRead":0,"cacheWrite":0,"cost":{"total":0}},"stopReason":"error","errorMessage":"529 overloaded"}}
`
)

func TestParseHeadless(t *testing.T) {
	for _, tc := range []struct {
		name, format, out, text, err string
		usage                        Usage
	}{
		{"claude result", FormatClaude, "banner\n" + claudeRun, "PASS the diff is sound", "", Usage{3210, 42, 0.0123, true, true}},
		{"claude result with no cost", FormatClaude, strings.Replace(claudeRun, `"total_cost_usd":0.0123,`, "", 1), "PASS the diff is sound", "", Usage{3210, 42, 0, true, false}},
		{"claude result with an explicit zero cost", FormatClaude, strings.Replace(claudeRun, "0.0123", "0", 1), "PASS the diff is sound", "", Usage{3210, 42, 0, true, true}},
		{"claude result with a negative count and an infinite cost", FormatClaude, strings.Replace(strings.Replace(claudeRun, "0.0123", "1e999", 1), ":42", ":-42", 1), "PASS the diff is sound", "", Usage{3210, 0, 0, false, false}},
		{"claude result whose count passes int64", FormatClaude, strings.Replace(claudeRun, ":3000", ":9223372036854775807", 1), "PASS the diff is sound", "", Usage{math.MaxInt64, 42, 0.0123, false, true}},
		{"claude error result", FormatClaude, `{"type":"result","subtype":"error_max_turns","is_error":true,"result":""}`, "", "error_max_turns", Usage{}},
		{"claude error result that reports its spend", FormatClaude, `{"type":"result","subtype":"error_max_turns","is_error":true,"result":"PASS","total_cost_usd":0.2,"usage":{"input_tokens":5,"output_tokens":1}}`, "", "error_max_turns", Usage{5, 1, 0.2, true, true}},
		{"claude cut before its result", FormatClaude, strings.Split(claudeRun, "\n{\"type\":\"result\"")[0], "", "no result line", Usage{}},
		{"codex turn", FormatCodex, codexRun, "FAIL a test is missing", "", Usage{1500, 77, 0, true, false}},
		{"codex turn with no usage", FormatCodex, strings.Replace(codexRun, `"type":"turn.completed","usage":`, `"type":"turn.completed","u":`, 1), "FAIL a test is missing", "", Usage{0, 0, 0, false, false}},
		{"codex failed turn", FormatCodex, `{"type":"turn.failed","error":{"message":"quota"}}`, "", "the run failed: quota", Usage{}},
		{"codex cut before its turn ends", FormatCodex, strings.Split(codexRun, "\n{\"type\":\"turn.completed\"")[0], "", "no result line", Usage{}},
		{"claude output read as codex", FormatCodex, claudeRun, "", "no result line", Usage{}},
		{"pi run", FormatPi, piRun, "PASS the diff is sound", "", Usage{2050, 50, 0.0125, true, true}},
		{"pi error with no retry", FormatPi, piFailed + `{"type":"agent_settled","aborted":false}`, "", "error: 529 overloaded", Usage{10, 0, 0, true, true}},
		{"pi error then a retry that fails", FormatPi, piFailed + `{"type":"auto_retry_end","success":false,"attempt":3,"finalError":"overloaded"}
{"type":"agent_settled","aborted":false}`, "", "the run failed: overloaded", Usage{10, 0, 0, true, true}},
		{"pi error then a retry that answers", FormatPi, piFailed + strings.SplitN(piRun, "\n", 7)[6], "PASS the diff is sound", "", Usage{1060, 30, 0.0025, true, true}},
		{"pi message with no usage, then one with", FormatPi, `{"type":"message_end","message":{"role":"assistant","content":[]}}` + "\n" + strings.SplitN(piRun, "\n", 7)[6], "PASS the diff is sound", "", Usage{1050, 30, 0.0025, false, false}},
		{"pi aborted", FormatPi, `{"type":"agent_settled","aborted":true}`, "", "aborted", Usage{}},
		{"acp turn", FormatACP, "agent stderr" + string(ACPLine(Result{"PASS the diff is sound", Usage{100, 4, 0.25, true, true}}, nil)), "PASS the diff is sound", "", Usage{100, 4, 0.25, true, true}},
		{"acp turn that failed", FormatACP, string(ACPLine(Result{Usage: Usage{CostUSD: 0.1, Cost: true}}, errors.New("session/prompt failed: overloaded"))), "", "the run failed: session/prompt failed: overloaded", Usage{0, 0, 0.1, false, true}},
		{"acp run that never ended its turn", FormatACP, "agent stderr\n", "", "no result line", Usage{}},
		{"pi cut before it settles", FormatPi, strings.Split(piRun, "\n{\"type\":\"agent_settled\"")[0], "", "no result line", Usage{2050, 50, 0.0125, true, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := ParseHeadless(tc.format, []byte(tc.out))
			if r.Text != tc.text || r.Usage != tc.usage || (tc.err == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("ParseHeadless = %+v, %v; want %q %+v %q", r, err, tc.text, tc.usage, tc.err)
			}
		})
	}
}
