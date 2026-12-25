package harness

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// TestRunACP runs RunACP against a fake agent that answers each of the client's messages with
// the next of its scripted turns, the lines it sends before its answer and the answer, and then
// ends its output.
func TestRunACP(t *testing.T) {
	const (
		init  = `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{}}}`
		sess  = `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"s1"}}`
		chunk = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%q}}}}`
		ended = `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":4,"cachedReadTokens":90,"totalTokens":104}}}`
		perm  = `{"jsonrpc":"2.0","id":"p1","method":"session/request_permission","params":{"sessionId":"s1","toolCall":{"toolCallId":"c1"},"options":[{"optionId":"ok","kind":"allow_once"},{"optionId":"no","kind":"reject_once"}]}}`
		tool  = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"c1","title":"edit","kind":"edit"}}}`
		cost  = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":104,"size":200000,"cost":{"amount":0.25,"currency":"USD"}}}}`
		other = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s2","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"FAIL not mine"}}}}`
	)
	say := func(text string) string { return fmt.Sprintf(chunk, text) }
	for _, tc := range []struct {
		name  string
		turns [][]string
		text  string
		usage Usage
		err   string
		// sent are tokens the client's messages to the agent hold.
		sent []string
		// hang keeps the agent's output open after its turns, and the turn gets 50ms.
		hang bool
	}{
		{"a turn that ends with a verdict", [][]string{{init}, {sess}, {say("looking"), tool, perm, say("PASS the diff "), say("is sound"), other, cost, ended}},
			"PASS the diff is sound", Usage{100, 4, 0.25, true, true}, "", []string{`"id":"p1"`, `"optionId":"no"`}, false},
		// An agent whose totalTokens leaves its cache reads out counted them in its inputTokens.
		{"a turn whose input counts its cache reads", [][]string{{init}, {sess}, {say("PASS ok"), strings.Replace(ended, "104}", "14}", 1)}},
			"PASS ok", Usage{10, 4, 0, true, false}, "", nil, false},
		{"a turn with a negative count and a cost in EUR", [][]string{{init}, {sess}, {say("PASS ok"), strings.Replace(cost, "USD", "EUR", 1), strings.Replace(ended, `"outputTokens":4`, `"outputTokens":-4`, 1)}},
			"PASS ok", Usage{100, 0, 0, false, false}, "", nil, false},
		{"a permission request with no reject option", [][]string{{init}, {sess}, {strings.Replace(perm, `"reject_once"`, `"allow_always"`, 1), say("PASS ok"), ended}},
			"PASS ok", Usage{100, 4, 0, true, false}, "", []string{`"outcome":"cancelled"`}, false},
		{"a request the client offers no answer to", [][]string{{init}, {sess}, {`{"jsonrpc":"2.0","id":9,"method":"fs/write_text_file","params":{"sessionId":"s1","path":"/x","content":"y"}}`, say("PASS ok"), ended}},
			"PASS ok", Usage{100, 4, 0, true, false}, "", []string{`"id":9`, `"code":-32601`}, false},
		{"a turn the agent cancels", [][]string{{init}, {sess}, {say("looking"), cost, `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"cancelled"}}`}}, "", Usage{CostUSD: 0.25, Cost: true}, "ended with cancelled", nil, false},
		{"a prompt the agent fails", [][]string{{init}, {sess}, {`{"jsonrpc":"2.0","id":3,"error":{"code":-32603,"message":"overloaded"}}`}}, "", Usage{}, "session/prompt failed: overloaded", nil, false},
		{"a malformed message", [][]string{{init}, {sess}, {say("looking"), "{not json"}}, "", Usage{}, "malformed message", nil, false},
		{"an agent that exits mid-turn", [][]string{{init}, {sess}, {say("looking")}}, "", Usage{}, "ended before it answered session/prompt", nil, false},
		{"an agent of another protocol version", [][]string{{strings.Replace(init, `"protocolVersion":1`, `"protocolVersion":2`, 1)}}, "", Usage{}, "ACP version 2", nil, false},
		{"a turn past its deadline that the agent cancels", [][]string{{init}, {sess}, {say("looking"), cost}, {`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"cancelled"}}`}},
			"", Usage{CostUSD: 0.25, Cost: true}, "ended with cancelled", []string{`"method":"session/cancel"`, `"sessionId":"s1"`}, true},
		{"a turn past its deadline that the agent then fails", [][]string{{init}, {sess}, {say("looking"), cost}, {`{"jsonrpc":"2.0","id":3,"error":{"code":-32603,"message":"overloaded"}}`}},
			"", Usage{CostUSD: 0.25, Cost: true}, "did not answer session/prompt before its deadline", []string{`"method":"session/cancel"`}, true},
		{"an agent deaf to its cancel", [][]string{{init}, {sess}, {say("looking"), cost}}, "", Usage{CostUSD: 0.25, Cost: true}, "did not answer session/prompt before its deadline", []string{`"method":"session/cancel"`}, true},
		{"an agent that hangs before its session", [][]string{{init}}, "", Usage{}, "did not answer session/new before its deadline", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// OS pipes buffer, as a real agent's stdio does, so a client's answer never waits on
			// the agent's next line.
			toAgent, fromClient, err := os.Pipe()
			noErr(t, err)
			fromAgent, toClient, err := os.Pipe()
			noErr(t, err)
			defer toAgent.Close()
			defer fromAgent.Close()
			var sent []string
			done := make(chan struct{})
			go func() {
				defer close(done)
				sc := bufio.NewScanner(toAgent)
				for _, turn := range tc.turns {
					if !sc.Scan() {
						break
					}
					sent = append(sent, sc.Text())
					for _, l := range turn {
						io.WriteString(toClient, l+"\n")
					}
				}
				if !tc.hang {
					toClient.Close()
				}
				for sc.Scan() {
					sent = append(sent, sc.Text())
				}
				toClient.Close()
			}()
			ctx, cancel := context.WithCancel(t.Context())
			if tc.hang {
				ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
			}
			defer cancel()
			var act bytes.Buffer
			began := time.Now()
			r, err := RunACP(ctx, fromAgent, fromClient, &act, "/tree", "read the diff", 100*time.Millisecond)
			if took := time.Since(began); took > 5*time.Second {
				t.Fatalf("RunACP took %v", took)
			}
			fromClient.Close()
			<-done
			if r.Text != tc.text || r.Usage != tc.usage || (tc.err == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("RunACP = %+v, %v; want %q %+v %q", r, err, tc.text, tc.usage, tc.err)
			}
			// A tool call is activity of its kind alone, never its title.
			if called := strings.Contains(fmt.Sprint(tc.turns), "tool_call"); called != strings.Contains(act.String(), `"kind":"edit"`) || strings.Contains(act.String(), "title") {
				t.Fatalf("activity %q", act.String())
			}
			// Each request the client denied is counted, with nothing of what it asked, and the
			// result line carries the count alone; output with no result line, and another
			// format's, tells none.
			asked := strings.Count(fmt.Sprint(tc.turns), "session/request_permission") + strings.Count(fmt.Sprint(tc.turns), "fs/write_text_file")
			end := string(ACPLine(r, err))
			// Only an agent's own error is a failed turn, never its answer to munsu's cancel.
			if failed := strings.Contains(end, "agent_error"); failed != (tc.name == "a prompt the agent fails") {
				t.Fatalf("a turn the agent failed: %v, in %s", failed, end)
			}
			if got, _ := ParseHeadless(FormatACP, []byte(end)); r.Denied == nil || *r.Denied != asked || got.Denied == nil || *got.Denied != asked ||
				strings.Count(act.String(), acpDenied) != asked || strings.Contains(act.String(), "write_text_file") {
				t.Fatalf("denied %v, read back %v, want %d; activity %q", r.Denied, got.Denied, asked, act.String())
			}
			for format, out := range map[string]string{FormatACP: act.String(), FormatClaude: strings.Replace(end, acpResult, "result", 1)} {
				if got, _ := ParseHeadless(format, []byte(out)); got.Denied != nil {
					t.Fatalf("%s output %q tells %d denied", format, out, *got.Denied)
				}
			}
			all := strings.Join(sent, "\n")
			want := append([]string{`"method":"initialize"`, `"writeTextFile":false`, `"terminal":false`}, tc.sent...)
			if tc.err == "" {
				want = append(want, `"cwd":"/tree"`, `"text":"read the diff"`)
			}
			for _, w := range want {
				if !strings.Contains(all, w) {
					t.Fatalf("the client sent %s, want %s in it", all, w)
				}
			}
		})
	}
	// A cancel callback blocked writing session/cancel into a full agent stdin pipe must be
	// unblocked and finished before RunACP returns, never writing to w after RunACP returns.
	t.Run("cancel finishes before RunACP returns", func(t *testing.T) {
		toAgent, fromClient, err := os.Pipe()
		noErr(t, err)
		fromAgent, toClient, err := os.Pipe()
		noErr(t, err)
		defer toAgent.Close()
		defer fromAgent.Close()
		promptRead, sendEnded, drain := make(chan struct{}), make(chan struct{}), make(chan struct{})
		agentDone := make(chan string, 1)
		go func() {
			defer toClient.Close()
			sc := bufio.NewScanner(toAgent)
			for i, turn := range [][]string{{init}, {sess}} {
				if !sc.Scan() {
					t.Errorf("agent stopped before turn %d", i)
					agentDone <- ""
					return
				}
				for _, l := range turn {
					_, _ = io.WriteString(toClient, l+"\n")
				}
			}
			if !sc.Scan() {
				agentDone <- ""
				return
			}
			close(promptRead)
			<-sendEnded
			_, _ = io.WriteString(toClient, say("PASS ok")+"\n"+ended+"\n")
			<-drain
			rest, _ := io.ReadAll(toAgent)
			agentDone <- string(rest)
		}()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			<-promptRead
			// Fill fromClient's kernel pipe buffer so cancel's write of session/cancel blocks.
			for _, chunk := range [][]byte{bytes.Repeat([]byte(" "), 4096), []byte(" ")} {
				for {
					_ = fromClient.SetWriteDeadline(time.Now().Add(10 * time.Millisecond))
					if _, err := fromClient.Write(chunk); err != nil {
						break
					}
				}
			}
			_ = fromClient.SetWriteDeadline(time.Time{})
			cancel()
			time.Sleep(50 * time.Millisecond)
			close(sendEnded)
		}()
		var act bytes.Buffer
		began := time.Now()
		r, err := RunACP(ctx, fromAgent, fromClient, &act, "/tree", "read the diff", 2*time.Second)
		if err != nil || r.Text != "PASS ok" {
			t.Fatalf("RunACP = %+v, %v; want PASS ok", r, err)
		}
		if took := time.Since(began); took > time.Second {
			t.Fatalf("RunACP waited %v for blocked cancel instead of unblocking it", took)
		}
		// Drain toAgent before closing fromClient: if cancel were still blocked in w.Write,
		// draining would let it write session/cancel after RunACP already returned.
		close(drain)
		time.Sleep(50 * time.Millisecond)
		fromClient.Close()
		if after := <-agentDone; strings.Contains(after, "session/cancel") {
			t.Fatalf("cancel wrote session/cancel to w after RunACP returned")
		}
	})
}
