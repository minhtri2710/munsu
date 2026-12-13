package harness

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// acpVersion is the Agent Client Protocol version RunACP speaks.
const acpVersion = 1

// acpResult is the type of the line ACPLine writes.
const acpResult = "acp_result"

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
	sc *bufio.Scanner
	w  io.Writer
	id int

	session, msgID string
	text           strings.Builder
	// fresh is a tool call since the last reply chunk: the next chunk starts a new reply.
	fresh bool
	cost  float64
}

// RunACP runs one prompt turn of an Agent Client Protocol agent whose stdout is r and stdin w,
// as a read-only client: initialize with no file system or terminal capability, session/new in
// cwd, then session/prompt with prompt. Its result is the turn's last reply, from the
// agent_message_chunk updates after its last tool call, with the usage the prompt's answer
// reports and the USD cost the last usage_update reports. Every permission request is
// rejected and every other request the agent makes is refused, so the agent writes nothing
// through munsu. A turn that ends other than end_turn, an error answer, a malformed message or
// output that ends early is an error.
func RunACP(r io.Reader, w io.Writer, cwd, prompt string) (Result, error) {
	c := &acpClient{sc: bufio.NewScanner(r), w: w}
	c.sc.Buffer(nil, 8<<20)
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
	c.session = sess.SessionID
	var done struct {
		StopReason string `json:"stopReason"`
		Usage      *struct {
			Input       int64 `json:"inputTokens"`
			Output      int64 `json:"outputTokens"`
			CachedRead  int64 `json:"cachedReadTokens"`
			CachedWrite int64 `json:"cachedWriteTokens"`
		} `json:"usage"`
	}
	text := []map[string]string{{"type": "text", "text": prompt}}
	if err := c.call("session/prompt", map[string]any{"sessionId": c.session, "prompt": text}, &done); err != nil {
		return Result{}, err
	}
	if done.StopReason != "end_turn" {
		return Result{}, fmt.Errorf("the turn ended with %s", done.StopReason)
	}
	res := Result{Text: c.text.String(), Usage: Usage{CostUSD: c.cost}}
	if u := done.Usage; u != nil {
		res.Usage.InputTokens, res.Usage.OutputTokens = u.Input+u.CachedRead+u.CachedWrite, u.Output
	}
	return res, nil
}

// call sends request method and reads the agent's messages until its answer, which it decodes
// into result, taking the agent's updates and answering its requests on the way.
func (c *acpClient) call(method string, params, result any) error {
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
			return fmt.Errorf("%s failed: %s (%d)", method, m.Error.Message, m.Error.Code)
		case string(m.ID) == id:
			if err := json.Unmarshal(m.Result, result); err != nil {
				return fmt.Errorf("the agent's answer to %s is malformed: %w", method, err)
			}
			return nil
		}
	}
}

func (c *acpClient) send(m map[string]any) error {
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
		return c.send(map[string]any{"jsonrpc": "2.0", "id": m.ID,
			"error": map[string]any{"code": -32601, "message": "munsu runs this agent read-only and offers no " + m.Method}})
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
	return c.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"outcome": outcome}})
}

// update takes a session/update of the session: a reply chunk, a tool call, which ends the reply
// before it, or the session's cost.
func (c *acpClient) update(m acpMsg) {
	var p struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			Kind      string `json:"sessionUpdate"`
			MessageID string `json:"messageId"`
			Content   struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Cost *struct {
				Amount   float64 `json:"amount"`
				Currency string  `json:"currency"`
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
	case "usage_update":
		if u.Cost != nil && u.Cost.Currency == "USD" {
			c.cost = u.Cost.Amount
		}
	}
}

// ACPLine is the line an ACP run's client adds to the run's output once its turn ends, res or
// err, as ParseHeadless reads it for FormatACP. It starts on a line of its own, past any
// partial line of the agent's stderr.
func ACPLine(res Result, err error) []byte {
	type usage struct {
		Input  int64 `json:"input_tokens"`
		Output int64 `json:"output_tokens"`
	}
	l := struct {
		Type    string  `json:"type"`
		IsError bool    `json:"is_error,omitempty"`
		Result  string  `json:"result"`
		Cost    float64 `json:"total_cost_usd"`
		Usage   usage   `json:"usage"`
	}{Type: acpResult, Result: res.Text, Cost: res.Usage.CostUSD, Usage: usage{res.Usage.InputTokens, res.Usage.OutputTokens}}
	if err != nil {
		l.IsError, l.Result = true, err.Error()
	}
	b, _ := json.Marshal(l)
	return append(append([]byte{'\n'}, b...), '\n')
}
