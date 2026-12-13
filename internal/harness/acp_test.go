package harness

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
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
	}{
		{"a turn that ends with a verdict", [][]string{{init}, {sess}, {say("looking"), tool, perm, say("PASS the diff "), say("is sound"), other, cost, ended}},
			"PASS the diff is sound", Usage{100, 4, 0.25}, "", []string{`"id":"p1"`, `"optionId":"no"`}},
		{"a permission request with no reject option", [][]string{{init}, {sess}, {strings.Replace(perm, `"reject_once"`, `"allow_always"`, 1), say("PASS ok"), ended}},
			"PASS ok", Usage{100, 4, 0}, "", []string{`"outcome":"cancelled"`}},
		{"a request the client offers no answer to", [][]string{{init}, {sess}, {`{"jsonrpc":"2.0","id":9,"method":"fs/write_text_file","params":{"sessionId":"s1","path":"/x","content":"y"}}`, say("PASS ok"), ended}},
			"PASS ok", Usage{100, 4, 0}, "", []string{`"id":9`, `"code":-32601`}},
		{"a turn the agent cancels", [][]string{{init}, {sess}, {say("looking"), `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"cancelled"}}`}}, "", Usage{}, "ended with cancelled", nil},
		{"a prompt the agent fails", [][]string{{init}, {sess}, {`{"jsonrpc":"2.0","id":3,"error":{"code":-32603,"message":"overloaded"}}`}}, "", Usage{}, "session/prompt failed: overloaded", nil},
		{"a malformed message", [][]string{{init}, {sess}, {say("looking"), "{not json"}}, "", Usage{}, "malformed message", nil},
		{"an agent that exits mid-turn", [][]string{{init}, {sess}, {say("looking")}}, "", Usage{}, "ended before it answered session/prompt", nil},
		{"an agent of another protocol version", [][]string{{strings.Replace(init, `"protocolVersion":1`, `"protocolVersion":2`, 1)}}, "", Usage{}, "ACP version 2", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// OS pipes buffer, as a real agent's stdio does, so a client's answer never waits on
			// the agent's next line.
			toAgent, fromClient, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			fromAgent, toClient, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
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
				toClient.Close()
				for sc.Scan() {
					sent = append(sent, sc.Text())
				}
			}()
			r, err := RunACP(fromAgent, fromClient, "/tree", "read the diff")
			fromClient.Close()
			<-done
			if r.Text != tc.text || r.Usage != tc.usage || (tc.err == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("RunACP = %+v, %v; want %q %+v %q", r, err, tc.text, tc.usage, tc.err)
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
}
