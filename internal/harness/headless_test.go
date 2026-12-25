package harness

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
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
		{"codex turn that repeats a try", FormatCodex, `{"type":"error","message":"stream disconnected, retrying 1/5"}` + "\n" + codexRun, "FAIL a test is missing", "", Usage{1500, 77, 0, true, false}},
		{"codex failed turn after its error line", FormatCodex, `{"type":"error","message":"429"}` + "\n" + `{"type":"turn.failed","error":{"message":"quota"}}`, "", "the run failed: quota", Usage{}},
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
		{"acp turn", FormatACP, string(ACPLine(Result{Text: "PASS the diff is sound", Usage: Usage{100, 4, 0.25, true, true}}, nil)), "PASS the diff is sound", "", Usage{100, 4, 0.25, true, true}},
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

// TestRunFailed: a turn the harness reports failed has the class its status or words are sure of,
// else unknown; a run munsu's client or a signal ended, or cut short, is no failed turn.
func TestRunFailed(t *testing.T) {
	claude := func(status, text string) string {
		return `{"type":"result","subtype":"success","is_error":true,"api_error_status":` + status + `,"result":"` + text + `"}`
	}
	pi := func(reason, text string) string {
		return `{"type":"message_end","message":{"role":"assistant","stopReason":"` + reason + `","errorMessage":"` + text + `"}}` + "\n" + `{"type":"agent_settled","aborted":false}`
	}
	codex := func(text string) string { return `{"type":"error","message":"` + text + `"}` }
	for _, tc := range []struct{ name, format, out, class string }{
		{"a status over the words", FormatClaude, claude("401", "try another model, not found"), FailedLogin},
		{"a limit's status", FormatClaude, claude("429", "slow down"), FailedLimit},
		{"a status that tells nothing sure", FormatClaude, claude("400", "Credit balance is too low"), FailedBilling},
		{"a status that is no number", FormatClaude, claude(`"x"`, "Not logged in"), FailedLogin},
		{"a model that is not there", FormatClaude, claude("404", "model: claude-x does not exist"), FailedModel},
		{"an empty balance under a limit's status", FormatCodex, codex("429 insufficient_quota"), FailedBilling},
		{"an error line's own message", FormatCodex, codex("You've hit your usage limit"), FailedLimit},
		{"an overload", FormatPi, pi("error", "529 overloaded"), FailedLimit},
		{"words of no class", FormatPi, pi("error", "the model said 4290 quotas of nothing"), FailedUnknown},
		{"an ACP agent's answer", FormatACP, string(ACPLine(Result{}, RunFailed{Text: "session/new failed: authentication_error (-32000)"})), FailedLogin},
		{"munsu's own ACP client", FormatACP, string(ACPLine(Result{}, errors.New("rate limit"))), ""},
		{"a turn that was aborted", FormatPi, pi("aborted", "rate limit"), ""},
		{"no result", FormatClaude, "rate limit", ""},
	} {
		_, err := ParseHeadless(tc.format, []byte(tc.out))
		f, ok := errors.AsType[RunFailed](err)
		if err == nil || ok != (tc.class != "") || ok && f.Class() != tc.class {
			t.Errorf("%s: %v is a failed turn %v of class %q, want %q", tc.name, err, ok, f.Class(), tc.class)
		}
	}
}

// TestActivity: a run's activity names its tools, turns, replies, usage and end, and never a
// reply's or a thought's text, a command, a tool's input or result, or an escape sequence.
func TestActivity(t *testing.T) {
	const secret = "sk-live-SECRET123456"
	for _, tc := range []struct {
		name, format, out string
		want              []string
	}{
		{"claude", FormatClaude, `{"type":"system","subtype":"init","model":"opus\u001b[2J"}
{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"` + secret + `"},{"type":"text","text":"` + secret + `"},{"type":"tool_use","name":"Bash","input":{"command":"echo ` + secret + `"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","is_error":true,"content":"` + secret + `"}]}}
not json ` + secret + `
` + claudeRun,
			[]string{"session started, model opus", "reply", "tool Bash", "a tool failed", "session started, model ", "reply", "ended, 10 in · 42 out tokens, $0.0123"}},
		{"codex", FormatCodex, `{"type":"item.started","item":{"type":"command_execution","command":"cat ` + secret + `"}}
{"type":"item.completed","item":{"type":"command_execution","command":"cat ` + secret + `","aggregated_output":"` + secret + `","exit_code":1}}
` + codexRun, []string{"command", "command exited 1", "session started", "turn started", "reply", "turn ended, 1500 in · 77 out tokens"}},
		{"pi", FormatPi, `{"type":"tool_execution_start","toolName":"bash","args":{"command":"` + secret + `"}}
{"type":"tool_execution_end","toolName":"bash","result":"` + secret + `","isError":true}
` + piRun, []string{"tool bash", "tool bash failed", "session started", "reply", "message ended, 100 in · 20 out tokens", "reply", "message ended, 50 in · 30 out tokens", "settled"}},
		{"acp", FormatACP, `{"type":"acp_tool","kind":"execute","status":"in_progress"}
{"type":"acp_denied"}
` + string(ACPLine(Result{Text: secret, Usage: Usage{100, 4, 0.25, true, false}}, nil)), []string{"tool execute in_progress", "munsu denied a request", "ended, 100 in · 4 out tokens"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, l := range strings.Split(tc.out, "\n") {
				got = append(got, Activity(tc.format, []byte(l))...)
			}
			if all := strings.Join(got, "\n"); !slices.Equal(got, tc.want) || strings.Contains(all, "SECRET") || strings.Contains(all, "\x1b") {
				t.Fatalf("Activity = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStartHeadlessProcess(t *testing.T) {
	t.Run("plain headless writes output and calls onIdent", func(t *testing.T) {
		dir := t.TempDir()
		out, err := os.Create(filepath.Join(dir, "out"))
		noErr(t, err)
		diag, err := os.Create(filepath.Join(dir, "err"))
		noErr(t, err)
		defer diag.Close()

		a := &Adapter{Name: "fake", Command: []string{"/bin/sh"}, Headless: &Headless{Format: FormatClaude}}
		var gotID proc.Ident
		line := `{"type":"result","subtype":"success","is_error":false,"result":"PASS ok","total_cost_usd":0,"usage":{"input_tokens":1,"output_tokens":2}}`
		wait, err := a.StartHeadlessProcess(t.Context(), HeadlessRun{
			Argv:       []string{"/bin/sh", "-c", "printf '%s\n' '" + line + "'"},
			Env:        os.Environ(),
			Cwd:        dir,
			Out:        out,
			Diag:       diag,
			Probe:      proc.Probe,
			Kill:       syscall.Kill,
			HangupWait: time.Second,
			OnIdent: func(id proc.Ident) error {
				gotID = id
				return nil
			},
		})
		noErr(t, err)
		noErr(t, wait())
		if gotID.PID <= 0 || gotID.Program != "/bin/sh" {
			t.Fatalf("ident = %+v", gotID)
		}
		data, err := os.ReadFile(filepath.Join(dir, "out"))
		noErr(t, err)
		res, err := ParseHeadless(FormatClaude, data)
		noErr(t, err)
		if res.Text != "PASS ok" || res.Usage.InputTokens != 1 || res.Usage.OutputTokens != 2 {
			t.Fatalf("res = %+v", res)
		}
	})

	t.Run("onIdent error kills process and closes out", func(t *testing.T) {
		dir := t.TempDir()
		out, err := os.Create(filepath.Join(dir, "out"))
		noErr(t, err)
		diag, err := os.Create(filepath.Join(dir, "err"))
		noErr(t, err)
		defer diag.Close()

		a := &Adapter{Name: "fake", Command: []string{"/bin/sh"}, Headless: &Headless{Format: FormatClaude}}
		wantErr := errors.New("write ident failed")
		var startedPID int
		var killed bool
		_, err = a.StartHeadlessProcess(t.Context(), HeadlessRun{
			Argv:  []string{"/bin/sh", "-c", "sleep 30"},
			Env:   os.Environ(),
			Cwd:   dir,
			Out:   out,
			Diag:  diag,
			Probe: proc.Probe,
			Kill: func(pid int, sig syscall.Signal) error {
				killed = killed || (pid == -startedPID && sig == syscall.SIGKILL)
				return syscall.Kill(pid, sig)
			},
			HangupWait: time.Second,
			OnStarted:  func(pid int) { startedPID = pid },
			OnIdent: func(proc.Ident) error {
				if startedPID <= 0 {
					t.Error("OnStarted not called before OnIdent")
				}
				return wantErr
			},
		})
		if !errors.Is(err, wantErr) || startedPID <= 0 || !killed {
			t.Fatalf("err = %v, startedPID = %d, killed = %v", err, startedPID, killed)
		}
	})

	t.Run("start error does not call onStarted", func(t *testing.T) {
		dir := t.TempDir()
		out, err := os.Create(filepath.Join(dir, "out"))
		noErr(t, err)
		diag, err := os.Create(filepath.Join(dir, "err"))
		noErr(t, err)
		defer diag.Close()

		a := &Adapter{Name: "fake", Command: []string{"/nonexistent"}, Headless: &Headless{Format: FormatClaude}}
		var started bool
		_, err = a.StartHeadlessProcess(t.Context(), HeadlessRun{
			Argv:       []string{filepath.Join(dir, "does-not-exist")},
			Env:        os.Environ(),
			Cwd:        dir,
			Out:        out,
			Diag:       diag,
			Probe:      proc.Probe,
			Kill:       syscall.Kill,
			HangupWait: time.Second,
			OnStarted:  func(int) { started = true },
		})
		if err == nil || started {
			t.Fatalf("err = %v, started = %v", err, started)
		}
	})

	t.Run("acp headless runs turn writes ACPLine and tears down", func(t *testing.T) {
		dir := t.TempDir()
		out, err := os.Create(filepath.Join(dir, "out"))
		noErr(t, err)
		diag, err := os.Create(filepath.Join(dir, "err"))
		noErr(t, err)
		defer diag.Close()

		script := filepath.Join(dir, "acp-agent.sh")
		scriptBody := strings.Join([]string{
			"#!/bin/sh",
			"read -r _",
			`printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{}}}'`,
			"read -r _",
			`printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"s1"}}'`,
			"read -r _",
			`printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"PASS from acp"}}}}'`,
			`printf '%s\n' '{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn","usage":{"inputTokens":7,"outputTokens":3,"totalTokens":10}}}'`,
			"sleep 30",
		}, "\n") + "\n"
		noErr(t, os.WriteFile(script, []byte(scriptBody), 0o755))

		a := &Adapter{Name: "fake-acp", Command: []string{script}, Headless: &Headless{Format: FormatACP}}
		wait, err := a.StartHeadlessProcess(context.Background(), HeadlessRun{
			Argv:       []string{script},
			Env:        os.Environ(),
			Cwd:        dir,
			Prompt:     "review",
			Out:        out,
			Diag:       diag,
			RunDue:     func(id proc.Ident) time.Time { return time.Now().Add(5 * time.Second) },
			Probe:      proc.Probe,
			Kill:       syscall.Kill,
			HangupWait: 200 * time.Millisecond,
		})
		noErr(t, err)
		noErr(t, wait())

		data, err := os.ReadFile(filepath.Join(dir, "out"))
		noErr(t, err)
		res, err := ParseHeadless(FormatACP, data)
		noErr(t, err)
		if res.Text != "PASS from acp" || res.Usage.InputTokens != 7 || res.Usage.OutputTokens != 3 {
			t.Fatalf("acp res = %+v", res)
		}
	})
}
