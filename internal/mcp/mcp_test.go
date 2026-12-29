package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func handlers(called *[]string) map[string]Handler {
	hs := map[string]Handler{}
	for _, name := range []string{Inbox, Send, Done, Status, Ls, Review, Dismiss, ExchangeOpen, ExchangeReply, ExchangeTrace} {
		hs[name] = func(_ context.Context, args json.RawMessage) (any, error) {
			*called = append(*called, name)
			var p struct {
				Fail bool `json:"fail"`
			}
			if err := Decode(args, &p); err != nil {
				return nil, err
			}
			if p.Fail {
				return nil, errors.New("refused by the tool")
			}
			return map[string]string{"tool": name}, nil
		}
	}
	return hs
}

type answer struct {
	ID     json.RawMessage
	Result struct {
		Tools   []struct{ Name string }
		Content []struct{ Text string }
		IsError bool
	}
	Error *struct {
		Code    int
		Message string
	}
}

func call(t *testing.T, s *Server, msg string) answer {
	t.Helper()
	var r answer
	if b := s.Handle(context.Background(), []byte(msg)); json.Unmarshal(b, &r) != nil {
		t.Fatalf("%s: reply %q", msg, b)
	}
	return r
}

// TestScope: each role lists exactly its tools, and a call outside them is refused before any
// handler runs; each refusal row is followed by the nearest call the role may make.
func TestScope(t *testing.T) {
	for role, want := range map[Role][]string{
		Writer:      {Done, ExchangeOpen, ExchangeReply, Inbox, Send, Status},
		Reader:      {Done, ExchangeReply, Inbox, Send, Status},
		Coordinator: {ExchangeReply, Inbox, Send, Status},
		Lead:        {Dismiss, ExchangeOpen, ExchangeTrace, Inbox, Ls, Review, Send},
	} {
		s, err := New(role, "v0", handlers(new([]string)))
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, tl := range call(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`).Result.Tools {
			got = append(got, tl.Name)
		}
		if !slices.Equal(got, want) || !slices.Equal(Scope(role), want) {
			t.Errorf("%s lists %v, scope %v, want %v", role, got, Scope(role), want)
		}
	}
	for _, c := range []struct {
		name string
		role Role
		tool string
		want string // refusal text, "" for a call that reaches its handler
	}{
		{"a coordinator ends", Coordinator, Done, "tool munsu_done is not in a coordinator's scope"},
		{"a reader gives its verdict", Reader, Done, ""},
		{"a writer lists tasks", Writer, Ls, "tool munsu_ls is not in a writer's scope"},
		{"a writer hands in", Writer, Done, ""},
		{"the lead hands in", Lead, Done, "tool munsu_done is not in a lead's scope"},
		{"the lead sets a seat's status", Lead, Status, "tool munsu_status is not in a lead's scope"},
		{"the lead opens a round", Lead, Review, ""},
		{"a writer dismisses a FAIL", Writer, Dismiss, "tool munsu_dismiss is not in a writer's scope"},
		{"a reader dismisses a FAIL", Reader, Dismiss, "tool munsu_dismiss is not in a reader's scope"},
		{"the lead dismisses a FAIL", Lead, Dismiss, ""},
		{"a reader opens an exchange", Reader, ExchangeOpen, "tool munsu_exchange_open is not in a reader's scope"},
		{"a reader replies to an exchange", Reader, ExchangeReply, ""},
		{"the lead replies to an exchange", Lead, ExchangeReply, "tool munsu_exchange_reply is not in a lead's scope"},
		{"the lead opens an exchange", Lead, ExchangeOpen, ""},
		{"a writer traces an exchange", Writer, ExchangeTrace, "tool munsu_exchange_trace is not in a writer's scope"},
		{"the lead traces an exchange", Lead, ExchangeTrace, ""},
		{"an unknown tool", Lead, "munsu_stop", "no tool munsu_stop"},
		{"a known tool", Lead, Ls, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			var called []string
			s, err := New(c.role, "v0", handlers(&called))
			if err != nil {
				t.Fatal(err)
			}
			r := call(t, s, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"`+c.tool+`","arguments":{}}}`)
			if c.want != "" {
				if r.Error == nil || r.Error.Code != codeInvalidParams || !strings.Contains(r.Error.Message, c.want) || len(called) != 0 {
					t.Fatalf("error %+v, handlers run %v; want %q and none run", r.Error, called, c.want)
				}
				return
			}
			if r.Error != nil || r.Result.IsError || len(r.Result.Content) != 1 || !strings.Contains(r.Result.Content[0].Text, c.tool) || !slices.Equal(called, []string{c.tool}) {
				t.Fatalf("reply %+v, handlers run %v", r, called)
			}
		})
	}
}

func TestNew(t *testing.T) {
	for _, c := range []struct {
		name string
		role Role
		drop string
		want string
	}{
		{"an unknown role", "operator", "", `no MCP role "operator"`},
		{"a known role", Lead, "", ""},
		{"a scoped tool without a handler", Reader, Status, "role reader's tool munsu_status has no handler"},
		{"an unscoped tool without a handler", Reader, Review, ""},
	} {
		hs := handlers(new([]string))
		delete(hs, c.drop)
		_, err := New(c.role, "v0", hs)
		if (c.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// TestServe: the stdio transport answers requests line by line, skips notifications, and
// reports a tool's own failure as a tool result, not a protocol error.
func TestServe(t *testing.T) {
	s, err := New(Writer, "v9", handlers(new([]string)))
	if err != nil {
		t.Fatal(err)
	}
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"munsu_send","arguments":{"fail":true}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"munsu_send","arguments":{"bogus":1}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"resources/list"}`,
		`not json`,
		`{"jsonrpc":"1.0","id":5,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":6,"method":"ping"}`,
		strings.Repeat("x", maxMessage+1),
		`{"jsonrpc":"2.0","id":8,"method":"ping"}`,
	}, "\n")
	var out strings.Builder
	if err := s.Serve(context.Background(), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	for i, want := range []string{
		`"id":1,"result":{"capabilities":{"tools":{"listChanged":false}},"instructions":"munsu coordination tools for a writer: munsu_done, munsu_exchange_open, munsu_exchange_reply, munsu_inbox, munsu_send, munsu_status.","protocolVersion":"2025-03-26","serverInfo":{"name":"munsu","version":"v9"}}`,
		`"id":2,"result":{"content":[{"type":"text","text":"refused by the tool"}],"isError":true}`,
		`"id":3,"result":{"content":[{"type":"text","text":"arguments: json: unknown field`,
		`"id":4,"error":{"code":-32601`,
		`"id":null,"error":{"code":-32700`,
		`"id":5,"error":{"code":-32600`,
		`"id":6,"result":{}`,
		`"id":null,"error":{"code":-32600,"message":"message over 4 MiB"}`,
		`"id":8,"result":{}`,
	} {
		if i >= len(lines) || !strings.Contains(lines[i], want) {
			t.Fatalf("line %d: want %s in\n%s", i, want, out.String())
		}
	}
	if len(lines) != 9 {
		t.Fatalf("%d replies, want 9:\n%s", len(lines), out.String())
	}
}

func TestDismissSchemaIncludesFinding(t *testing.T) {
	s, err := New(Lead, "v0", handlers(new([]string)))
	if err != nil {
		t.Fatal(err)
	}
	b := s.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if !strings.Contains(string(b), `"finding":{"type":"string"}`) {
		t.Fatalf("tools/list missing finding property in munsu_dismiss: %s", b)
	}
	var dst struct{ X int }
	if err := Decode(json.RawMessage(`{"X":1}{"X":2}`), &dst); err == nil {
		t.Error("Decode accepted trailing JSON object")
	}
	if err := Decode(json.RawMessage(`{"X":1}`), &dst); err != nil || dst.X != 1 {
		t.Errorf("Decode valid object: %v %+v", err, dst)
	}
}
