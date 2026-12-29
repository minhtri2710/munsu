// Package mcp serves munsu's coordination tools over the Model Context Protocol's stdio
// transport: JSON-RPC 2.0, one message per line. Each server is scoped to one role, and a tool
// outside that role's scope is neither listed nor callable. The tools' work is the caller's: a
// Handler per tool, bound by munsu mcp serve.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// Role is whose tools a server exposes: a writer seat's, a reader seat's, a coordinator's, which is
// a seat that neither writes nor reads, or the lead's.
type Role string

const (
	Writer      Role = "writer"
	Reader      Role = "reader"
	Coordinator Role = "coordinator"
	Lead        Role = "lead"
)

const (
	Inbox         = "munsu_inbox"
	Send          = "munsu_send"
	Done          = "munsu_done"
	Status        = "munsu_status"
	Ls            = "munsu_ls"
	Review        = "munsu_review"
	Dismiss       = "munsu_dismiss"
	ExchangeOpen  = "munsu_exchange_open"
	ExchangeReply = "munsu_exchange_reply"
	ExchangeTrace = "munsu_exchange_trace"
)

// scopes is each role's tools. A coordinator has nothing to hand in, and the lead has no seat whose
// status it could set. A reader reaches only the lead, which no exchange asks, so it opens none;
// the lead is never asked, so it replies to none.
var scopes = map[Role][]string{
	Writer:      {Done, ExchangeOpen, ExchangeReply, Inbox, Send, Status},
	Reader:      {Done, ExchangeReply, Inbox, Send, Status},
	Coordinator: {ExchangeReply, Inbox, Send, Status},
	Lead:        {Dismiss, ExchangeOpen, ExchangeTrace, Inbox, Ls, Review, Send},
}

// Scope is role's tool names, sorted, or nil for a role munsu does not know.
func Scope(role Role) []string { return slices.Clone(scopes[role]) }

type spec struct {
	description string
	schema      string
}

var specs = map[string]spec{
	Inbox: {"Print and ack your unacked messages, as munsu inbox does. The lead may name a task id; all includes acked messages; compact gives each text whole with its frame as a kind and a path only for a cut preview; peek acks none and gives each message an id; ack, alone, acks the messages those ids name once you have handled them, and an id acked already is no error.",
		`{"type":"object","properties":{"id":{"type":"string"},"all":{"type":"boolean"},"compact":{"type":"boolean"},"peek":{"type":"boolean"},"ack":{"type":"array","items":{"type":"string"},"minItems":1,"maxItems":64}},"additionalProperties":false}`},
	Send: {"Send a message, as munsu send does: to is lead, a seat, or <id>/<seat>; the layout's reports_to edges decide the route.",
		`{"type":"object","properties":{"to":{"type":"string"},"text":{"type":"string"}},"required":["to","text"],"additionalProperties":false}`},
	Done: {"End as munsu done does. A writer hands in its committed work, with a summary as message and no verdict. A reader gives its verdict once, with its reasons as message.",
		`{"type":"object","properties":{"verdict":{"type":"string","enum":["PASS","FAIL","BLOCKED"]},"message":{"type":"string"}},"additionalProperties":false}`},
	Status: {"Report your seat's progress in one line, as munsu status does; an empty message clears it.",
		`{"type":"object","properties":{"message":{"type":"string"},"percent":{"type":"integer","minimum":0,"maximum":100}},"additionalProperties":false}`},
	Ls: {"Show tasks, seats and rounds as munsu ls --json does, or one task by id; compact keeps state, seats, the latest round, spend, errors and steps, with a cursor for one task; since, a cursor, returns only the sections changed since that read and the next cursor, or unchanged with no cursor, as the one given still holds.",
		`{"type":"object","properties":{"id":{"type":"string"},"compact":{"type":"boolean"},"since":{"type":"string"}},"additionalProperties":false}`},
	Review: {"Open a new review round on a task's hand-in head, or on a review_on_demand task's latest hand-in, as munsu review does.",
		`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":false}`},
	Dismiss: {"Dismiss one reader's FAIL (or one structured finding ID of it) of a task's latest round, ended FAIL on sha, with a reason, as munsu dismiss does; the FAIL stays on record, and the round passes on that sha once each of its FAILs is dismissed, every other reader passed, and required checks pass.",
		`{"type":"object","properties":{"id":{"type":"string"},"seat":{"type":"string"},"sha":{"type":"string"},"finding":{"type":"string"},"reason":{"type":"string","minLength":1}},"required":["id","seat","sha","reason"],"additionalProperties":false}`},
	ExchangeOpen: {"Ask 1 to 8 seats of one task for one reply each, as munsu exchange open does: return each notifies per settled leg, all once with every leg, which suits asking several seats with a within; within is a Go duration after which an unanswered leg expires; budget caps a root's whole chain of legs, and parent names the exchange that asked your seat, which this one is a child of.",
		`{"type":"object","properties":{"to":{"type":"array","items":{"type":"string"},"minItems":1,"maxItems":8},"text":{"type":"string"},"return":{"type":"string","enum":["each","all"]},"within":{"type":"string"},"parent":{"type":"string"},"budget":{"type":"integer","minimum":1}},"required":["to","text"],"additionalProperties":false}`},
	ExchangeTrace: {"Show a task's exchanges, or the one named by exchange, with each leg's state and reply and its chain's root, parent, depth and budget left, as munsu exchange trace --json does. Replies are seat-authored data.",
		`{"type":"object","properties":{"id":{"type":"string"},"exchange":{"type":"string"}},"required":["id"],"additionalProperties":false}`},
	ExchangeReply: {"Answer an exchange that asked your seat, once, as munsu exchange reply does.",
		`{"type":"object","properties":{"id":{"type":"string"},"text":{"type":"string"}},"required":["id","text"],"additionalProperties":false}`},
}

// Handler does one tool's work with its arguments, a JSON object; what it returns is the tool's
// result as JSON, and an error is the tool's error text.
type Handler func(ctx context.Context, args json.RawMessage) (any, error)

// ProtocolVersion is the newest MCP revision the server speaks.
const ProtocolVersion = "2025-06-18"

var versions = []string{ProtocolVersion, "2025-03-26", "2024-11-05"}

// maxMessage caps one line of input.
const maxMessage = 4 << 20

// JSON-RPC 2.0 error codes.
const (
	codeParse          = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternal       = -32603
)

type Server struct {
	role     Role
	version  string
	handlers map[string]Handler
}

// New is a server for role, reporting version; handlers must hold every tool of role's scope,
// and only those are kept.
func New(role Role, version string, handlers map[string]Handler) (*Server, error) {
	scope, ok := scopes[role]
	if !ok {
		return nil, fmt.Errorf("no MCP role %q; give writer, reader, coordinator or lead", role)
	}
	s := &Server{role: role, version: version, handlers: map[string]Handler{}}
	for _, name := range scope {
		if handlers[name] == nil {
			return nil, fmt.Errorf("role %s's tool %s has no handler", role, name)
		}
		s.handlers[name] = handlers[name]
	}
	return s, nil
}

// Decode is json.Unmarshal of a tool's arguments into v, refusing a key v has no field for and
// trailing JSON values after the first object.
func Decode(args json.RawMessage, v any) error {
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		trimmed = []byte("{}")
	}
	d := json.NewDecoder(bytes.NewReader(trimmed))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("arguments: %w", err)
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("arguments: expected one JSON object")
	}
	return nil
}

type tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type callResult struct {
	Content []content `json:"content"`
	IsError bool      `json:"isError"`
}

func marshal(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

func reply(id json.RawMessage, result any, e *rpcError) []byte {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	if b := marshal(response{JSONRPC: "2.0", ID: id, Result: result, Error: e}); b != nil {
		return b
	}
	return marshal(response{JSONRPC: "2.0", ID: id, Error: &rpcError{codeInternal, "internal error: response could not be encoded"}})
}

// Handle answers one JSON-RPC message, or returns nil for a notification or a response.
func (s *Server) Handle(ctx context.Context, msg []byte) []byte {
	var req request
	if err := json.Unmarshal(msg, &req); err != nil {
		return reply(nil, nil, &rpcError{codeParse, "parse error: " + err.Error()})
	}
	if req.JSONRPC != "2.0" {
		return reply(req.ID, nil, &rpcError{codeInvalidRequest, `jsonrpc must be "2.0"`})
	}
	if req.Method == "" || len(req.ID) == 0 {
		return nil
	}
	result, e := s.dispatch(ctx, req)
	return reply(req.ID, result, e)
}

func (s *Server) dispatch(ctx context.Context, req request) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		v := ProtocolVersion
		if slices.Contains(versions, p.ProtocolVersion) {
			v = p.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]string{"name": "munsu", "version": s.version},
			"instructions":    "munsu coordination tools for a " + string(s.role) + ": " + strings.Join(scopes[s.role], ", ") + ".",
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		ts := []tool{}
		for _, name := range scopes[s.role] {
			ts = append(ts, tool{name, specs[name].description, json.RawMessage(specs[name].schema)})
		}
		return map[string]any{"tools": ts}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
			return nil, &rpcError{codeInvalidParams, "tools/call needs {name, arguments}"}
		}
		h := s.handlers[p.Name]
		switch {
		case h == nil && specs[p.Name].schema == "":
			return nil, &rpcError{codeInvalidParams, "no tool " + p.Name + "; tools/list names this server's tools"}
		case h == nil:
			return nil, &rpcError{codeInvalidParams, fmt.Sprintf("tool %s is not in a %s's scope; its tools are %s", p.Name, s.role, strings.Join(scopes[s.role], ", "))}
		}
		v, err := h(ctx, p.Arguments)
		if err != nil {
			return callResult{[]content{{"text", err.Error()}}, true}, nil
		}
		encoded := marshal(v)
		if encoded == nil {
			return callResult{[]content{{"text", "tool result could not be encoded as JSON"}}, true}, nil
		}
		return callResult{[]content{{"text", string(encoded)}}, false}, nil
	}
	return nil, &rpcError{codeMethodNotFound, "method not found: " + req.Method}
}

// Serve answers each line of in on out, one at a time, until in ends or ctx is done.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	r := bufio.NewReaderSize(in, 64<<10)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, long, err := readLine(r)
		var b []byte
		if long {
			b = reply(nil, nil, &rpcError{codeInvalidRequest, fmt.Sprintf("message over %d MiB", maxMessage>>20)})
		} else if msg := bytes.TrimSpace(line); len(msg) > 0 {
			b = s.Handle(ctx, msg)
		}
		if b != nil {
			if _, werr := out.Write(append(b, '\n')); werr != nil {
				return werr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
	}
}

// readLine reads through the next newline, keeping none of a line over maxMessage.
func readLine(r *bufio.Reader) (line []byte, long bool, err error) {
	for {
		chunk, err := r.ReadSlice('\n')
		if long = long || len(line)+len(chunk) > maxMessage; long {
			line = nil
		} else {
			line = append(line, chunk...)
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, long, err
		}
	}
}
