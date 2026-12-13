package harness

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// The formats a headless run prints on stdout, one JSON object per line.
const (
	// FormatClaude is claude -p --output-format stream-json: its last "result" line holds the
	// answer, the usage and the cost.
	FormatClaude = "claude-stream-json"
	// FormatCodex is codex exec --json: each agent_message item is a reply, and each
	// turn.completed line the usage of its turn.
	FormatCodex = "codex-jsonl"
	// FormatPi is pi -p --mode json: each assistant message_end is a reply with its usage and
	// cost, and agent_settled ends the run.
	FormatPi = "pi-jsonl"
	// FormatACP is an Agent Client Protocol agent on stdio: munsu is its client (RunACP), so its
	// stdout is the protocol, and the client adds one line to the run's output when the turn
	// ends (ACPLine).
	FormatACP = "acp"
)

var Formats = []string{FormatClaude, FormatCodex, FormatPi, FormatACP}

// Usage is what one headless run reported it spent. Tokens and Cost are whether it reported its
// tokens and its cost at all, so an explicit 0 is told from none.
type Usage struct {
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CostUSD      float64 `json:"cost_usd"`
	Tokens       bool    `json:"tokens_reported"`
	Cost         bool    `json:"cost_reported"`
}

// Result is a finished headless run: its last reply and its usage.
type Result struct {
	Text  string
	Usage Usage
}

var errNoResult = errors.New("no result line")

// piMessage is the part of a pi message a headless run reads.
type piMessage struct {
	Role    string `json:"role"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Usage struct {
		Input      int64 `json:"input"`
		Output     int64 `json:"output"`
		CacheRead  int64 `json:"cacheRead"`
		CacheWrite int64 `json:"cacheWrite"`
		Cost       *struct {
			Total float64 `json:"total"`
		} `json:"cost"`
	} `json:"usage"`
	StopReason   string `json:"stopReason"`
	ErrorMessage string `json:"errorMessage"`
}

// text is the message's text blocks, joined.
func (m piMessage) text() string {
	var b strings.Builder
	for _, c := range m.Content {
		if c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// ParseHeadless reads out, a headless run's stdout in format. A run that printed no result,
// as one killed mid-turn, or that reports its turn failed, is an error, whose Result still holds
// the usage the run reported before it; lines that are not JSON objects are skipped, as a
// harness may print a banner.
func ParseHeadless(format string, out []byte) (Result, error) {
	r, err := parseHeadless(format, out)
	if err != nil {
		r.Text = ""
	}
	return r, err
}

func parseHeadless(format string, out []byte) (Result, error) {
	var r Result
	found := false
	// piErr is why pi's last assistant message failed; a later reply clears it.
	var piErr error
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(nil, len(out)+1)
	for sc.Scan() {
		var l struct {
			Type    string   `json:"type"`
			Subtype string   `json:"subtype"`
			IsError bool     `json:"is_error"`
			Result  string   `json:"result"`
			Cost    *float64 `json:"total_cost_usd"`
			Usage   *struct {
				Input       int64 `json:"input_tokens"`
				CacheCreate int64 `json:"cache_creation_input_tokens"`
				CacheRead   int64 `json:"cache_read_input_tokens"`
				Output      int64 `json:"output_tokens"`
			} `json:"usage"`
			Item struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
			Message  piMessage `json:"message"`
			Aborted  bool      `json:"aborted"`
			Success  *bool     `json:"success"`
			FinalErr string    `json:"finalError"`
		}
		if json.Unmarshal(sc.Bytes(), &l) != nil {
			continue
		}
		switch {
		case format == FormatClaude && l.Type == "result", format == FormatACP && l.Type == acpResult:
			if c := l.Cost; c != nil {
				r.Usage.CostUSD, r.Usage.Cost = *c, true
			}
			if u := l.Usage; u != nil {
				r.Usage.InputTokens, r.Usage.OutputTokens, r.Usage.Tokens = u.Input+u.CacheCreate+u.CacheRead, u.Output, true
			}
			switch {
			case format == FormatACP && l.IsError:
				return r, fmt.Errorf("the run failed: %s", l.Result)
			case format == FormatClaude && (l.IsError || l.Subtype != "success"):
				return r, fmt.Errorf("the run ended with %s: %s", l.Subtype, l.Result)
			}
			r.Text, found = l.Result, true
		case format == FormatCodex && l.Type == "item.completed" && l.Item.Type == "agent_message":
			r.Text = l.Item.Text
		case format == FormatCodex && l.Type == "turn.completed" && l.Usage != nil:
			r.Usage.InputTokens += l.Usage.Input
			r.Usage.OutputTokens += l.Usage.Output
			r.Usage.Tokens, found = true, true
		case format == FormatCodex && (l.Type == "turn.failed" || l.Type == "error"):
			return r, fmt.Errorf("the run failed: %s", l.Error.Message)
		case format == FormatPi && l.Type == "message_end" && l.Message.Role == "assistant":
			m := l.Message
			r.Usage.InputTokens += m.Usage.Input + m.Usage.CacheRead + m.Usage.CacheWrite
			r.Usage.OutputTokens += m.Usage.Output
			r.Usage.Tokens = true
			if c := m.Usage.Cost; c != nil {
				r.Usage.CostUSD, r.Usage.Cost = r.Usage.CostUSD+c.Total, true
			}
			if m.StopReason == "error" || m.StopReason == "aborted" {
				piErr = fmt.Errorf("the run ended with %s: %s", m.StopReason, m.ErrorMessage)
				continue
			}
			piErr = nil
			if text := m.text(); text != "" {
				r.Text = text
			}
		case format == FormatPi && l.Type == "auto_retry_end" && l.Success != nil && !*l.Success:
			piErr = fmt.Errorf("the run failed: %s", l.FinalErr)
		case format == FormatPi && l.Type == "agent_settled":
			if l.Aborted {
				return r, errors.New("the run was aborted")
			}
			if piErr != nil {
				return r, piErr
			}
			found = true
		}
	}
	if err := sc.Err(); err != nil {
		return r, err
	}
	if !found {
		return r, errNoResult
	}
	return r, nil
}
