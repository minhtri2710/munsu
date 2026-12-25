package harness

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// acpVersion is the Agent Client Protocol version RunACP speaks.
const acpVersion = 1

// acpResult is the type of the line ACPLine writes, acpTool of the line a run's client writes
// for each tool call update, its kind and status alone.
const (
	acpResult = "acp_result"
	acpTool   = "acp_tool"
	// acpDenied is the type of the line a run's client writes for each request of the agent it
	// denied, for Activity alone: the count is ACPLine's. It holds nothing of what was asked.
	acpDenied = "acp_denied"
)

// acpMsg is one JSON-RPC 2.0 message: a request has a method and an id, a notification a
// method alone, and a response an id with a result or an error.
type acpMsg struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type acpClient struct {
	ctx context.Context
	sc  *bufio.Scanner
	w   *os.File
	// act gets an acpTool line for each tool call update, for Activity.
	act io.Writer
	id  int
	// denials counts the agent's requests munsu denied.
	denials int
	// mu serializes writes to w and protects session for cancel (RunACP is the sole writer of
	// session; cancel reads it under mu). dmu guards closed and coordinates deadline updates
	// between cancel and RunACP's return without ever being held across I/O. cost, msgID, text,
	// fresh and id are owned solely by the RunACP goroutine.
	mu      sync.Mutex
	session string
	dmu     sync.Mutex
	closed  bool

	msgID string
	text  strings.Builder
	// fresh is a tool call since the last reply chunk: the next chunk starts a new reply.
	fresh bool
	// cost is the session's cost the last usage_update gave, unset for none; one in another
	// currency than USD is not ok.
	cost usd
}

// RunACP runs one prompt turn of an Agent Client Protocol agent whose stdout is r and stdin w,
// as a read-only client: initialize with no file system or terminal capability, session/new in
// cwd, then session/prompt with prompt. Its result is the turn's last reply, from the
// agent_message_chunk updates after its last tool call, with the usage the prompt's answer
// reports and the USD cost the last usage_update reports. Every permission request is
// rejected and every other request the agent makes is refused, so the agent writes nothing
// through munsu. A turn that ends other than end_turn, an error answer, a malformed message or
// output that ends early is an error. Once ctx ends, a prompt in flight is sent session/cancel and
// gets grace to end its turn; then, or at once with none in flight, every read and write of the
// agent stops, so a hung agent holds RunACP no longer. Each tool call update writes a line of its
// kind and status alone to act, the run's live activity, and each denied request an acpDenied one.
// The result counts those requests, whether or not act took their lines.
func RunACP(ctx context.Context, r, w *os.File, act io.Writer, cwd, prompt string, grace time.Duration) (res Result, err error) {
	c := &acpClient{ctx: ctx, sc: bufio.NewScanner(r), w: w, act: act}
	defer func() { res.Denied = &c.denials }()
	c.sc.Buffer(nil, 8<<20)
	returned := make(chan struct{})
	cancelDone := make(chan struct{})
	stopCancel := context.AfterFunc(ctx, func() {
		defer close(cancelDone)
		c.cancel(r, grace, returned)
	})
	defer func() {
		close(returned)
		if !stopCancel() {
			c.dmu.Lock()
			c.closed = true
			_ = w.SetWriteDeadline(time.Unix(1, 0))
			c.dmu.Unlock()
			<-cancelDone
		}
	}()
	var init struct {
		ProtocolVersion int `json:"protocolVersion"`
	}
	caps := map[string]any{"fs": map[string]bool{"readTextFile": false, "writeTextFile": false}, "terminal": false}
	if err := c.call("initialize", map[string]any{"protocolVersion": acpVersion, "clientCapabilities": caps}, &init); err != nil {
		return Result{}, err
	}
	if init.ProtocolVersion != acpVersion {
		return Result{}, fmt.Errorf("the agent speaks ACP version %d, not %d", init.ProtocolVersion, acpVersion)
	}
	var sess struct {
		SessionID string `json:"sessionId"`
	}
	if err := c.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}}, &sess); err != nil {
		return Result{}, err
	}
	if sess.SessionID == "" {
		return Result{}, errors.New("session/new gave no sessionId")
	}
	c.mu.Lock()
	c.session = sess.SessionID
	c.mu.Unlock()
	var done struct {
		StopReason string `json:"stopReason"`
		// Usage is the turn's. The protocol leaves open whether inputTokens counts the cache
		// reads and writes: an agent whose totalTokens is its input and output tokens, with or
		// without its thought tokens, counted them in its input, and any other is read as
		// having them apart, which counts them once more rather than leave them out.
		Usage *struct {
			Total       count `json:"totalTokens"`
			Input       count `json:"inputTokens"`
			Output      count `json:"outputTokens"`
			Thought     count `json:"thoughtTokens"`
			CachedRead  count `json:"cachedReadTokens"`
			CachedWrite count `json:"cachedWriteTokens"`
		} `json:"usage"`
	}
	text := []map[string]string{{"type": "text", "text": prompt}}
	err = c.call("session/prompt", map[string]any{"sessionId": sess.SessionID, "prompt": text}, &done)
	// A turn that fails still reports the cost its updates gave before.
	var t tally
	t.cost(c.cost, true)
	switch u := done.Usage; {
	case err != nil || u == nil:
		t.noTokens()
	case u.Total.ok && (u.Total.n == u.Input.n+u.Output.n || u.Total.n == u.Input.n+u.Output.n+u.Thought.n):
		t.tokens(u.Input, u.Output)
	default:
		t.tokens(u.Input, u.Output, u.CachedRead, u.CachedWrite)
	}
	res = Result{Usage: t.done()}
	if err == nil && done.StopReason != "end_turn" {
		err = fmt.Errorf("the turn ended with %s", done.StopReason)
	}
	if err != nil {
		return res, err
	}
	res.Text = c.text.String()
	return res, nil
}

// cancel asks the agent to end the turn in flight, then stops every read and write of it once
// grace passes or at once when it cannot ask, unless RunACP returns first.
func (c *acpClient) cancel(r *os.File, grace time.Duration, done <-chan struct{}) {
	if c.mu.TryLock() {
		session := c.session
		if session != "" {
			c.dmu.Lock()
			closed := c.closed
			if !closed {
				_ = c.w.SetWriteDeadline(time.Now().Add(grace))
			}
			c.dmu.Unlock()
			if closed {
				c.mu.Unlock()
				return
			}
			_ = c.write(map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": session}})
		}
		c.mu.Unlock()
		if session != "" {
			timer := time.NewTimer(grace)
			defer timer.Stop()
			select {
			case <-done:
				return
			case <-timer.C:
			}
		}
	}
	// Set deadlines without taking c.mu: if RunACP is blocked in c.write holding c.mu (e.g. a
	// full pipe to a hung agent), SetWriteDeadline is what unblocks it, and defer waits for
	// cancelDone before RunACP returns so r and w stay open until cancel exits.
	c.dmu.Lock()
	if !c.closed {
		_ = r.SetReadDeadline(time.Unix(1, 0))
		_ = c.w.SetWriteDeadline(time.Unix(1, 0))
	}
	c.dmu.Unlock()
}

// call sends request method and reads the agent's messages until its answer, which it decodes
// into result, taking the agent's updates and answering its requests on the way.
func (c *acpClient) call(method string, params, result any) (err error) {
	defer func() {
		if err != nil && c.ctx.Err() != nil {
			err = fmt.Errorf("the agent did not answer %s before its deadline: %w", method, context.Cause(c.ctx))
		}
	}()
	c.id++
	if err := c.send(map[string]any{"jsonrpc": "2.0", "id": c.id, "method": method, "params": params}); err != nil {
		return fmt.Errorf("send %s: %w", method, err)
	}
	id := strconv.Itoa(c.id)
	for {
		if !c.sc.Scan() {
			return fmt.Errorf("the agent's output ended before it answered %s: %v", method, c.sc.Err())
		}
		line := c.sc.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var m acpMsg
		if err := json.Unmarshal(line, &m); err != nil {
			return fmt.Errorf("the agent sent a malformed message while munsu waited on %s: %w", method, err)
		}
		switch {
		case m.Method != "" && m.ID != nil:
			if err := c.answer(m); err != nil {
				return fmt.Errorf("answer %s: %w", m.Method, err)
			}
		case m.Method != "":
			c.update(m)
		case string(m.ID) == id && m.Error != nil:
			return RunFailed{Text: fmt.Sprintf("%s failed: %s (%d)", method, m.Error.Message, m.Error.Code)}
		case string(m.ID) == id:
			if err := json.Unmarshal(m.Result, result); err != nil {
				return fmt.Errorf("the agent's answer to %s is malformed: %w", method, err)
			}
			return nil
		}
	}
}

func (c *acpClient) send(m map[string]any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.write(m)
}

// write sends m; the caller holds mu.
func (c *acpClient) write(m map[string]any) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = c.w.Write(append(b, '\n'))
	return err
}

// answer rejects a permission request, picking a reject option when the agent offers one, and
// refuses any other request: munsu offers the agent no file system or terminal.
func (c *acpClient) answer(m acpMsg) error {
	if m.Method != "session/request_permission" {
		err := c.send(map[string]any{"jsonrpc": "2.0", "id": m.ID,
			"error": map[string]any{"code": -32601, "message": "munsu runs this agent read-only and offers no " + m.Method}})
		return c.denied(err)
	}
	var p struct {
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	json.Unmarshal(m.Params, &p)
	outcome := map[string]string{"outcome": "cancelled"}
	for _, kind := range []string{"reject_once", "reject_always"} {
		for _, o := range p.Options {
			if o.Kind == kind && outcome["optionId"] == "" {
				outcome = map[string]string{"outcome": "selected", "optionId": o.OptionID}
			}
		}
	}
	err := c.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"outcome": outcome}})
	return c.denied(err)
}

// denied counts a request whose denial was sent, err nil, and writes its acpDenied line.
func (c *acpClient) denied(err error) error {
	if err == nil {
		c.denials++
		io.WriteString(c.act, `{"type":"`+acpDenied+"\"}\n")
	}
	return err
}

// update takes a session/update of the session: a reply chunk, a tool call, which ends the reply
// before it, or the session's cost.
func (c *acpClient) update(m acpMsg) {
	var p struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			Kind      string `json:"sessionUpdate"`
			MessageID string `json:"messageId"`
			ToolKind  string `json:"kind"`
			Status    string `json:"status"`
			Content   struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Cost *struct {
				Amount   usd    `json:"amount"`
				Currency string `json:"currency"`
			} `json:"cost"`
		} `json:"update"`
	}
	if m.Method != "session/update" || json.Unmarshal(m.Params, &p) != nil || p.SessionID != c.session {
		return
	}
	u := p.Update
	switch u.Kind {
	case "agent_message_chunk":
		if c.fresh || u.MessageID != c.msgID {
			c.text.Reset()
		}
		c.fresh, c.msgID = false, u.MessageID
		if u.Content.Type == "text" {
			c.text.WriteString(u.Content.Text)
		}
	case "tool_call", "tool_call_update":
		c.fresh = true
		b, _ := json.Marshal(map[string]string{"type": acpTool, "kind": u.ToolKind, "status": u.Status})
		c.act.Write(append(b, '\n'))
	case "usage_update":
		if u.Cost != nil {
			c.cost = u.Cost.Amount
			c.cost.ok = c.cost.ok && u.Cost.Currency == "USD"
		}
	}
}

// ACPLine is the line an ACP run's client writes as the run's output once its turn ends, res or
// err, as ParseHeadless reads it for FormatACP: what it counted, and in incomplete what of that
// is not the whole.
func ACPLine(res Result, err error) []byte {
	type usage struct {
		Input  int64 `json:"input_tokens"`
		Output int64 `json:"output_tokens"`
	}
	u := res.Usage
	l := struct {
		Type       string   `json:"type"`
		IsError    bool     `json:"is_error,omitempty"`
		AgentError bool     `json:"agent_error,omitempty"`
		Result     string   `json:"result"`
		Cost       float64  `json:"total_cost_usd"`
		Usage      usage    `json:"usage"`
		Incomplete []string `json:"incomplete,omitempty"`
		Denied     *int     `json:"denied,omitempty"`
	}{Type: acpResult, Result: res.Text, Cost: u.CostUSD, Usage: usage{u.InputTokens, u.OutputTokens}, Denied: res.Denied}
	if !u.Tokens {
		l.Incomplete = append(l.Incomplete, "tokens")
	}
	if !u.Cost {
		l.Incomplete = append(l.Incomplete, "cost")
	}
	if err != nil {
		l.IsError, l.Result = true, err.Error()
		_, l.AgentError = errors.AsType[RunFailed](err)
	}
	b, _ := json.Marshal(l)
	return append(b, '\n')
}
