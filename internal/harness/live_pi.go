package harness

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"time"
)

// piLive speaks FormatPiRPC, as pi's docs/rpc.md, rpc-commands.md, rpc-extension-ui.md and
// json.md give it.
type piLive struct {
	// failed is why pi's last answer failed; a later one clears it.
	failed error
}

// prompt is the one command for a message, with what to do with it in a run: pi's own steer
// and follow_up only queue it, so one that comes just as the run ends would wait for the next.
func (*piLive) prompt(text string, steer bool) map[string]any {
	how := "followUp"
	if steer {
		how = "steer"
	}
	return map[string]any{"type": "prompt", "message": text, "streamingBehavior": how}
}

// clearQueue goes before abort, which runs on with what is still queued.
func (*piLive) clearQueue() map[string]any { return map[string]any{"type": "clear_queue"} }

func (*piLive) abort() map[string]any { return map[string]any{"type": "abort"} }

func (*piLive) cleared(data json.RawMessage) []string {
	var q struct{ Steering, FollowUp []string }
	_ = json.Unmarshal(data, &q)
	return append(q.Steering, q.FollowUp...)
}

func (*piLive) state() map[string]any { return map[string]any{"type": "get_state"} }

func (*piLive) model(data json.RawMessage) string {
	var s struct{ Model struct{ Provider, ID string } }
	_ = json.Unmarshal(data, &s)
	return s.Model.Provider + "/" + s.Model.ID
}

func (*piLive) answer(d Dialog, a DialogAnswer) map[string]any {
	m := map[string]any{"type": "extension_ui_response", "id": d.ID}
	switch {
	case a.Cancel:
		m["cancelled"] = true
	case d.Kind == DialogConfirm:
		m["confirmed"] = a.Yes
	default:
		m["value"] = a.Value
	}
	return m
}

// piTrust is the status pi-live.ts sets when pi does not trust the project.
const piTrust = "munsu-trust"

// read is what one line of pi's stdout says: the answer to command id, or events. A record of
// another type, or that is not JSON, says nothing.
func (p *piLive) read(line []byte) (id string, answer *liveAnswer, events []LiveEvent) {
	if !bytes.HasPrefix(line, []byte("{")) {
		return "", nil, nil
	}
	f := fieldsOf(line)
	one := func(e LiveEvent) (string, *liveAnswer, []LiveEvent) { return "", nil, []LiveEvent{e} }
	switch f.text("type") {
	case "response":
		a := &liveAnswer{data: f["data"]}
		if !f.flag("success") {
			a.err = RunFailed{Text: cmp.Or(f.text("error"), "pi refused the command")}
		}
		return f.text("id"), a, nil
	case "agent_start":
		return one(LiveEvent{Kind: LiveTurnStart})
	case "agent_settled":
		e := LiveEvent{Kind: LiveTurnEnd, Stopped: f.flag("aborted")}
		if !e.Stopped {
			e.Err = p.failed
		}
		p.failed = nil
		return one(e)
	case "message_update":
		switch u := fieldsOf(f["assistantMessageEvent"]); u.text("type") {
		case "text_delta":
			return one(LiveEvent{Kind: LiveText, Text: u.text("delta")})
		case "thinking_start":
			return one(LiveEvent{Kind: LiveThinking})
		}
	case "message_end":
		return "", nil, p.message(fieldsOf(f["message"]))
	case "tool_execution_start":
		return one(LiveEvent{Kind: LiveToolStart, ID: f.text("toolCallId"), Name: f.text("toolName"), Input: f["args"]})
	case "tool_execution_end":
		out, _ := contentOf(fieldsOf(f["result"])["content"])
		return one(LiveEvent{Kind: LiveToolEnd, ID: f.text("toolCallId"), Name: f.text("toolName"), Text: joinText(out), Failed: f.flag("isError")})
	case "queue_update":
		e := LiveEvent{Kind: LiveQueue}
		_ = json.Unmarshal(f["steering"], &e.Steer)
		_ = json.Unmarshal(f["followUp"], &e.Queued)
		return one(e)
	case "auto_retry_start":
		return one(LiveEvent{Kind: LiveRetry, Text: f.text("errorMessage")})
	case "auto_retry_end":
		if !f.flag("success") {
			p.failed = RunFailed{Text: f.text("finalError")}
		}
	case "compaction_start":
		return one(LiveEvent{Kind: LiveCompact})
	case "compaction_end":
		if msg := f.text("errorMessage"); msg != "" {
			return one(LiveEvent{Kind: LiveNotice, Failed: true, Text: "the conversation could not be compacted: " + msg})
		}
	case "extension_error":
		return one(LiveEvent{Kind: LiveNotice, Failed: true, Text: fmt.Sprintf("extension %s failed: %s", f.text("extensionPath"), f.text("error"))})
	case "extension_ui_request":
		if e, ok := piDialog(f); ok {
			return one(e)
		}
	}
	return "", nil, nil
}

func (p *piLive) message(m fields) (events []LiveEvent) {
	content, _ := contentOf(m["content"])
	text := joinText(content)
	switch m.text("role") {
	case "user":
		e := LiveEvent{Kind: LiveUser, Text: text}
		var ms int64
		if json.Unmarshal(m["timestamp"], &ms) == nil && ms > 0 {
			e.At = time.UnixMilli(ms)
		}
		return []LiveEvent{e}
	case "assistant":
		p.failed = nil
		if m.text("stopReason") == "error" {
			p.failed = RunFailed{Text: cmp.Or(m.text("errorMessage"), "pi gave no reason")}
		}
		if text != "" {
			return []LiveEvent{{Kind: LiveReply, Text: text}}
		}
	}
	return nil
}

// piDialog is an extension's call of pi's screen: a dialog, a notice or munsu's own word on
// trust. The rest draws in a terminal.
func piDialog(f fields) (LiveEvent, bool) {
	d := &Dialog{ID: f.text("id"), Kind: f.text("method"), Title: f.text("title")}
	var ms float64
	_ = json.Unmarshal(f["timeout"], &ms)
	d.Wait = time.Duration(min(max(ms, 0), float64(24*time.Hour/time.Millisecond))) * time.Millisecond
	switch d.Kind {
	case DialogSelect:
		_ = json.Unmarshal(f["options"], &d.Options)
	case DialogConfirm:
		d.Text = f.text("message")
	case DialogInput:
		d.Text = f.text("placeholder")
	case DialogEditor:
		d.Text = f.text("prefill")
	case "notify":
		return LiveEvent{Kind: LiveNotice, Text: f.text("message"), Failed: f.text("notifyType") == "error" || f.text("notifyType") == "warning"}, true
	case "setStatus":
		return LiveEvent{Kind: LiveUntrusted, Text: "pi left out this project's own .pi settings, extensions and skills, as the project is not trusted; " +
			"to load them, run pi in the project once and use /trust, then start the chat's agent again"}, f.text("statusKey") == piTrust
	default:
		return LiveEvent{}, false
	}
	return LiveEvent{Kind: LiveDialog, ID: d.ID, Dialog: d}, d.ID != ""
}
