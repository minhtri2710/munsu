package harness

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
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

// Usage is what one headless run reported it spent. Its counts and cost are what it reported
// validly; Tokens and Cost are whether that is the whole of it: every call of the run reported
// them, each a valid number, and their sum fits. A run that reported none, or some calls only, or
// a negative, non-finite or overflowing number, is incomplete, and its sums are what it did report,
// so an explicit 0 is told from none and a partial report keeps what it knows.
type Usage struct {
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CostUSD      float64 `json:"cost_usd"`
	Tokens       bool    `json:"tokens_complete"`
	Cost         bool    `json:"cost_complete"`
}

// count is a token count as a harness reports it: ok when it is a whole number from 0 to
// math.MaxInt64, set when it is there at all. A count that is not ok never fails the line it is
// on, so the line's reply still counts.
type count struct {
	n       int64
	set, ok bool
}

func (c *count) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		return nil
	}
	n, err := strconv.ParseInt(string(b), 10, 64)
	*c = count{set: true}
	if err == nil && n >= 0 {
		c.n, c.ok = n, true
	}
	return nil
}

// usd is a cost in dollars as a harness reports it: ok when it is a finite number of 0 or more.
type usd struct {
	v       float64
	set, ok bool
}

func (c *usd) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		return nil
	}
	v, err := strconv.ParseFloat(string(b), 64)
	*c = usd{set: true}
	if err == nil && v >= 0 && !math.IsInf(v, 0) && !math.IsNaN(v) {
		c.v, c.ok = v, true
	}
	return nil
}

// tally adds up a run's reports, call by call, into its Usage.
type tally struct {
	u                     Usage
	tokenCalls, costCalls int
	tokensBad, costBad    bool
}

// tokens adds one call's input and output counts, which it must report, and its cache counts,
// which it may leave out.
func (t *tally) tokens(input, output count, cache ...count) {
	t.tokenCalls++
	if !input.ok || !output.ok {
		t.tokensBad = true
	}
	t.u.InputTokens = t.add(t.u.InputTokens, input)
	for _, c := range cache {
		if c.set && !c.ok {
			t.tokensBad = true
		}
		t.u.InputTokens = t.add(t.u.InputTokens, c)
	}
	t.u.OutputTokens = t.add(t.u.OutputTokens, output)
}

// add is sum plus c, when c is ok; a sum past math.MaxInt64 stays there and marks the tokens bad.
func (t *tally) add(sum int64, c count) int64 {
	if !c.ok {
		return sum
	}
	if c.n > math.MaxInt64-sum {
		t.tokensBad = true
		return math.MaxInt64
	}
	return sum + c.n
}

// noTokens is a call that reported no tokens.
func (t *tally) noTokens() { t.tokenCalls, t.tokensBad = t.tokenCalls+1, true }

// cost adds one call's cost; with total, it is the run's cost so far, which replaces the sum.
func (t *tally) cost(c usd, total bool) {
	t.costCalls++
	switch {
	case !c.ok:
		t.costBad = true
	case total:
		t.u.CostUSD = c.v
	case c.v > math.MaxFloat64-t.u.CostUSD:
		t.u.CostUSD, t.costBad = math.MaxFloat64, true
	default:
		t.u.CostUSD += c.v
	}
}

// done is the tally's Usage.
func (t *tally) done() Usage {
	t.u.Tokens, t.u.Cost = t.tokenCalls > 0 && !t.tokensBad, t.costCalls > 0 && !t.costBad
	return t.u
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
	// Usage's input excludes its cache reads and writes, which pi reports apart and prices
	// apart; Cost.Total is pi's best total, billed when the provider reports one, else its
	// catalog's estimate.
	Usage *struct {
		Input      count `json:"input"`
		Output     count `json:"output"`
		CacheRead  count `json:"cacheRead"`
		CacheWrite count `json:"cacheWrite"`
		Cost       *struct {
			Total usd `json:"total"`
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

func parseHeadless(format string, out []byte) (r Result, err error) {
	var t tally
	defer func() { r.Usage = t.done() }()
	found := false
	// piErr is why pi's last assistant message failed; a later reply clears it.
	var piErr error
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(nil, len(out)+1)
	for sc.Scan() {
		var l struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
			IsError bool   `json:"is_error"`
			Result  string `json:"result"`
			Cost    usd    `json:"total_cost_usd"`
			// Usage is claude's, whose input_tokens leave out its cache reads and writes, or
			// codex's, whose input_tokens count its cached_input_tokens already.
			Usage *struct {
				Input       count `json:"input_tokens"`
				CacheCreate count `json:"cache_creation_input_tokens"`
				CacheRead   count `json:"cache_read_input_tokens"`
				Output      count `json:"output_tokens"`
			} `json:"usage"`
			// Incomplete is what an ACP line's client could not count whole.
			Incomplete []string `json:"incomplete"`
			Item       struct {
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
			// A result line is the run's whole: what it leaves out is not reported. Its cost is
			// the session's total.
			t = tally{}
			if u := l.Usage; u != nil {
				t.tokens(u.Input, u.Output, u.CacheCreate, u.CacheRead)
			} else {
				t.noTokens()
			}
			t.cost(l.Cost, true)
			t.tokensBad = t.tokensBad || slices.Contains(l.Incomplete, "tokens")
			t.costBad = t.costBad || slices.Contains(l.Incomplete, "cost")
			switch {
			case format == FormatACP && l.IsError:
				return r, fmt.Errorf("the run failed: %s", l.Result)
			case format == FormatClaude && (l.IsError || l.Subtype != "success"):
				return r, fmt.Errorf("the run ended with %s: %s", l.Subtype, l.Result)
			}
			r.Text, found = l.Result, true
		case format == FormatCodex && l.Type == "item.completed" && l.Item.Type == "agent_message":
			r.Text = l.Item.Text
		case format == FormatCodex && l.Type == "turn.completed":
			// codex reports no cost; a turn with no usage leaves its tokens unknown.
			if u := l.Usage; u != nil {
				t.tokens(u.Input, u.Output)
			} else {
				t.noTokens()
			}
			found = true
		case format == FormatCodex && (l.Type == "turn.failed" || l.Type == "error"):
			return r, fmt.Errorf("the run failed: %s", l.Error.Message)
		case format == FormatPi && l.Type == "message_end" && l.Message.Role == "assistant":
			m := l.Message
			switch {
			case m.Usage == nil:
				t.noTokens()
				t.cost(usd{}, false)
			case m.Usage.Cost == nil:
				t.tokens(m.Usage.Input, m.Usage.Output, m.Usage.CacheRead, m.Usage.CacheWrite)
				t.cost(usd{}, false)
			default:
				t.tokens(m.Usage.Input, m.Usage.Output, m.Usage.CacheRead, m.Usage.CacheWrite)
				t.cost(m.Usage.Cost.Total, false)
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
