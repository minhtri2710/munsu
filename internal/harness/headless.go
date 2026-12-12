package harness

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// The formats a headless run prints on stdout, one JSON object per line.
const (
	// FormatClaude is claude -p --output-format stream-json: its last "result" line holds the
	// answer, the usage and the cost.
	FormatClaude = "claude-stream-json"
	// FormatCodex is codex exec --json: each agent_message item is a reply, and each
	// turn.completed line the usage of its turn.
	FormatCodex = "codex-jsonl"
)

var Formats = []string{FormatClaude, FormatCodex}

// Usage is what one headless run spent; CostUSD is 0 from a harness that prints no cost.
type Usage struct {
	InputTokens, OutputTokens int64
	CostUSD                   float64
}

// Result is a finished headless run: its last reply and its usage.
type Result struct {
	Text  string
	Usage Usage
}

var errNoResult = errors.New("no result line")

// ParseHeadless reads out, a headless run's stdout in format. A run that printed no result,
// as one killed mid-turn, or that reports its turn failed, is an error; lines that are not
// JSON objects are skipped, as a harness may print a banner.
func ParseHeadless(format string, out []byte) (Result, error) {
	var r Result
	found := false
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(nil, len(out)+1)
	for sc.Scan() {
		var l struct {
			Type    string  `json:"type"`
			Subtype string  `json:"subtype"`
			IsError bool    `json:"is_error"`
			Result  string  `json:"result"`
			Cost    float64 `json:"total_cost_usd"`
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
		}
		if json.Unmarshal(sc.Bytes(), &l) != nil {
			continue
		}
		switch {
		case format == FormatClaude && l.Type == "result":
			if l.IsError || l.Subtype != "success" {
				return Result{}, fmt.Errorf("the run ended with %s: %s", l.Subtype, l.Result)
			}
			r.Text, r.Usage.CostUSD, found = l.Result, l.Cost, true
			if u := l.Usage; u != nil {
				r.Usage.InputTokens, r.Usage.OutputTokens = u.Input+u.CacheCreate+u.CacheRead, u.Output
			}
		case format == FormatCodex && l.Type == "item.completed" && l.Item.Type == "agent_message":
			r.Text = l.Item.Text
		case format == FormatCodex && l.Type == "turn.completed" && l.Usage != nil:
			r.Usage.InputTokens += l.Usage.Input
			r.Usage.OutputTokens += l.Usage.Output
			found = true
		case format == FormatCodex && (l.Type == "turn.failed" || l.Type == "error"):
			return Result{}, fmt.Errorf("the run failed: %s", l.Error.Message)
		}
	}
	if err := sc.Err(); err != nil {
		return Result{}, err
	}
	if !found {
		return Result{}, errNoResult
	}
	return r, nil
}
