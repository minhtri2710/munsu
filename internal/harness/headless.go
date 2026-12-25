package harness

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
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

// Result is a finished headless run: its last reply, its usage, and how many of its requests munsu
// denied, nil when the run does not tell: its harness decided alone, or it ended before its count.
type Result struct {
	Text   string
	Usage  Usage
	Denied *int
}

var errNoResult = errors.New("no result line")

// RunFailed is a failed turn as the harness reported it: Text in the harness's or provider's
// words, and Status the provider's HTTP status, 0 when the harness gives none.
type RunFailed struct {
	Text   string
	Status int64
}

func (f RunFailed) Error() string { return f.Text }

// The classes of a failed run: what the Human does next differs between them.
const (
	FailedLogin   = "login"
	FailedBilling = "billing"
	FailedLimit   = "limit"
	FailedModel   = "model"
	FailedUnknown = "unknown"
)

// failClasses are tried in order: a provider may report an empty balance with a limit's status.
var failClasses = []struct {
	class string
	re    func() *regexp.Regexp
}{
	{FailedBilling, failRE(`\b402\b|billing|credit balance|insufficient[_ ](quota|credits)|payment required`)},
	{FailedLimit, failRE(`\b(429|529)\b|rate[_ -]?limit|usage limit|hit your .{0,40}limit|too many requests|overloaded|quota exceeded|exceeded your .{0,40}quota`)},
	{FailedLogin, failRE(`\b401\b|authentication[_ ](error|failed)|unauthori[sz]ed|invalid .{0,20}api[_ -]?key|not logged in|/login\b|log in again`)},
	{FailedModel, failRE(`model_not_found|(unknown|invalid) model|\bmodel\b.{0,100}(not found|not exist|not supported|not available|not have access)`)},
}

func failRE(p string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile("(?i)" + p) })
}

// Class is the failure's class, from a status that alone tells it, else from its words. It picks
// advice and decides nothing.
func (f RunFailed) Class() string {
	switch f.Status {
	case 401:
		return FailedLogin
	case 402:
		return FailedBilling
	case 429, 529:
		return FailedLimit
	}
	for _, c := range failClasses {
		if c.re().MatchString(f.Text) {
			return c.class
		}
	}
	return FailedUnknown
}

// headlessFormat owns one headless output format: its result parser, its live activity summary and
// what munsu can do with a run in it, which Capabilities reports.
type headlessFormat struct {
	parse    func(out []byte) (Result, error)
	activity func(line []byte) []string

	reports, usage, cost, interrupt, permissions capFact
}

// A run whose stdout is only output takes nothing from munsu once it starts.
var (
	outputOnlyInterrupt   = capFact{CapUnsupported, "the run takes no interrupt; munsu can only end its process"}
	outputOnlyPermissions = capFact{CapUnsupported, "the adapter's and role's args decide what is allowed before the run; munsu sees no permission request"}
	fullActivity          = capFact{CapSupported, "tool names, turns, replies and usage as the run prints them, with no payload"}
	fullUsage             = capFact{CapSupported, "input and output tokens as the harness reports them; a part it leaves out counts as unknown"}
)

var headlessFormats = map[string]headlessFormat{
	FormatClaude: {parse: parseClaude, activity: activityClaude, reports: fullActivity, usage: fullUsage,
		cost:      capFact{CapSupported, "the run's total in USD as claude reports it"},
		interrupt: outputOnlyInterrupt, permissions: outputOnlyPermissions},
	FormatCodex: {parse: parseCodex, activity: activityCodex, reports: fullActivity, usage: fullUsage,
		cost:      capFact{CapUnsupported, "codex reports no cost, so it is unknown, not zero"},
		interrupt: outputOnlyInterrupt, permissions: outputOnlyPermissions},
	FormatPi: {parse: parsePi, activity: activityPi, reports: fullActivity, usage: fullUsage,
		cost:      capFact{CapSupported, "each message's total in USD as pi reports it, its catalog's estimate when the provider bills none"},
		interrupt: outputOnlyInterrupt, permissions: outputOnlyPermissions},
	FormatACP: {parse: parseACP, activity: activityACP,
		reports:     capFact{CapRestricted, "each tool call's kind and status, and how the turn ended; no tool names or replies"},
		usage:       capFact{CapRestricted, "only when the agent reports usage with its answer, which ACP leaves optional"},
		cost:        capFact{CapRestricted, "only when the agent sends a usage update in USD"},
		interrupt:   capFact{CapRestricted, "munsu sends session/cancel when the run's time is up or its watcher ends; no command sends it"},
		permissions: capFact{CapRestricted, "munsu rejects every permission request, counts what it denied and offers no file system or terminal; a tool the agent runs without asking is not stopped"}},
}

// scanHeadless scans out line by line, skipping lines that do not decode into T, and calls fn
// for each decoded line.
func scanHeadless[T any](out []byte, fn func(T) error) error {
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(nil, len(out)+1)
	for sc.Scan() {
		var l T
		if json.Unmarshal(sc.Bytes(), &l) != nil {
			continue
		}
		if err := fn(l); err != nil {
			return err
		}
	}
	return sc.Err()
}

// ParseHeadless reads out, a headless run's stdout in format. A run that printed no result,
// as one killed mid-turn, or that reports its turn failed, is an error, whose Result still holds
// the usage the run reported before it; lines that are not JSON objects are skipped, as a
// harness may print a banner.
func ParseHeadless(format string, out []byte) (Result, error) {
	f, ok := headlessFormats[format]
	if !ok {
		return Result{}, errNoResult
	}
	r, err := f.parse(out)
	if err != nil {
		r.Text = ""
	}
	return r, err
}

// resultLine is the shape shared by claude's "result" line and ACP's acpResult line.
type resultLine struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	IsError bool   `json:"is_error"`
	// AgentError is whether an ACP agent answered with the error, not munsu's client.
	AgentError bool     `json:"agent_error"`
	Status     count    `json:"api_error_status"`
	Result     string   `json:"result"`
	Cost       usd      `json:"total_cost_usd"`
	Incomplete []string `json:"incomplete"`
	Denied     *int     `json:"denied"`
	Usage      *struct {
		Input       count `json:"input_tokens"`
		CacheCreate count `json:"cache_creation_input_tokens"`
		CacheRead   count `json:"cache_read_input_tokens"`
		Output      count `json:"output_tokens"`
	} `json:"usage"`
}

func parseResultLine(out []byte, wantType string, checkErr func(resultLine) error) (r Result, err error) {
	var t tally
	defer func() { r.Usage = t.done() }()
	found := false
	err = scanHeadless(out, func(l resultLine) error {
		if l.Type != wantType {
			return nil
		}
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
		if err := checkErr(l); err != nil {
			return err
		}
		r.Text, found = l.Result, true
		return nil
	})
	if err != nil {
		return r, err
	}
	if !found {
		return r, errNoResult
	}
	return r, nil
}

func parseClaude(out []byte) (Result, error) {
	return parseResultLine(out, "result", func(l resultLine) error {
		if l.IsError || l.Subtype != "success" {
			return RunFailed{fmt.Sprintf("the run ended with %s: %s", l.Subtype, l.Result), l.Status.n}
		}
		return nil
	})
}

func parseACP(out []byte) (Result, error) {
	var denied *int
	r, err := parseResultLine(out, acpResult, func(l resultLine) error {
		denied = l.Denied
		if l.IsError {
			text := "the run failed: " + l.Result
			if l.AgentError {
				return RunFailed{Text: text}
			}
			return errors.New(text)
		}
		return nil
	})
	r.Denied = denied
	return r, err
}

func parseCodex(out []byte) (r Result, err error) {
	type line struct {
		Type string `json:"type"`
		// codex's input_tokens count its cached_input_tokens already.
		Usage *struct {
			Input  count `json:"input_tokens"`
			Output count `json:"output_tokens"`
		} `json:"usage"`
		Item struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"item"`
		// A failed turn holds its message in error, an error line at its top.
		Message string `json:"message"`
		Error   struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	var t tally
	defer func() { r.Usage = t.done() }()
	found := false
	var failed error
	err = scanHeadless(out, func(l line) error {
		switch {
		case l.Type == "item.completed" && l.Item.Type == "agent_message":
			r.Text = l.Item.Text
		case l.Type == "turn.completed":
			// codex reports no cost; a turn with no usage leaves its tokens unknown.
			if u := l.Usage; u != nil {
				t.tokens(u.Input, u.Output)
			} else {
				t.noTokens()
			}
			found, failed = true, nil
		case l.Type == "turn.failed" || l.Type == "error":
			// codex prints an error line also for a try it repeats, so only the turn's end decides.
			failed = RunFailed{Text: "the run failed: " + cmp.Or(l.Error.Message, l.Message)}
		}
		return nil
	})
	if err = cmp.Or(err, failed); err != nil {
		return r, err
	}
	if !found {
		return r, errNoResult
	}
	return r, nil
}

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

func parsePi(out []byte) (r Result, err error) {
	type line struct {
		Type     string    `json:"type"`
		Message  piMessage `json:"message"`
		Aborted  bool      `json:"aborted"`
		Success  *bool     `json:"success"`
		FinalErr string    `json:"finalError"`
	}
	var t tally
	defer func() { r.Usage = t.done() }()
	found := false
	// piErr is why pi's last assistant message failed; a later reply clears it.
	var piErr error
	err = scanHeadless(out, func(l line) error {
		switch {
		case l.Type == "message_end" && l.Message.Role == "assistant":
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
			switch m.StopReason {
			case "error":
				piErr = RunFailed{Text: "the run ended with error: " + m.ErrorMessage}
				return nil
			case "aborted":
				piErr = fmt.Errorf("the run ended with aborted: %s", m.ErrorMessage)
				return nil
			}
			piErr = nil
			if text := m.text(); text != "" {
				r.Text = text
			}
		case l.Type == "auto_retry_end" && l.Success != nil && !*l.Success:
			piErr = RunFailed{Text: "the run failed: " + l.FinalErr}
		case l.Type == "agent_settled":
			if l.Aborted {
				return errors.New("the run was aborted")
			}
			if piErr != nil {
				return piErr
			}
			found = true
		}
		return nil
	})
	if err != nil {
		return r, err
	}
	if !found {
		return r, errNoResult
	}
	return r, nil
}

// block is one content block of a claude or pi message, as Activity reads it.
type block struct {
	Type    string `json:"type"`
	Name    string `json:"name"`
	IsError bool   `json:"is_error"`
}

// activityName is a name a harness reported, a tool's or a model's: its leading letters, digits
// and ._-:/@, at most 40 runes, so no payload, space or escape sequence rides along.
func activityName(s string) string {
	if i := strings.IndexFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("._-:/@", r)
	}); i >= 0 {
		s = s[:i]
	}
	if r := []rune(s); len(r) > 40 {
		s = string(r[:40]) + "..."
	}
	return s
}

func activityTokens(in, out count) string {
	if !in.ok || !out.ok {
		return "tokens unknown"
	}
	return fmt.Sprintf("%d in · %d out tokens", in.n, out.n)
}

// Activity is what one line of a headless run's output in format shows a human who follows the
// run: the tools it calls by name, its turns and replies, the usage it reports and how it ends.
// It never holds a reply's or a thought's text, a command line, a tool's input or its result, so
// a view shows no payload, secret or escape sequence a line carries. A line that shows none of
// these, or is not JSON, gives nothing.
func Activity(format string, line []byte) []string {
	f, ok := headlessFormats[format]
	if !ok {
		return nil
	}
	return f.activity(line)
}

func activityResult(l resultLine, checkSubtype bool) string {
	end := "ended"
	if l.IsError || checkSubtype && l.Subtype != "success" {
		end = "failed"
		if l.Subtype != "" && l.Subtype != "success" {
			end += ": " + activityName(l.Subtype)
		}
	}
	if u := l.Usage; u != nil && !slices.Contains(l.Incomplete, "tokens") {
		end += ", " + activityTokens(u.Input, u.Output)
	} else {
		end += ", tokens unknown"
	}
	if l.Cost.ok && !slices.Contains(l.Incomplete, "cost") {
		end += fmt.Sprintf(", $%.4f", l.Cost.v)
	}
	return end
}

func activityClaude(line []byte) []string {
	var l struct {
		resultLine
		Model   string `json:"model"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &l) != nil {
		return nil
	}
	var out []string
	switch {
	case l.Type == "system" && l.Subtype == "init":
		out = append(out, "session started, model "+activityName(l.Model))
	case l.Type == "assistant" || l.Type == "user":
		var blocks []block
		json.Unmarshal(l.Message.Content, &blocks)
		for _, b := range blocks {
			switch {
			case b.Type == "tool_use":
				out = append(out, "tool "+activityName(b.Name))
			case b.Type == "tool_result" && b.IsError:
				out = append(out, "a tool failed")
			case b.Type == "text" && l.Type == "assistant":
				out = append(out, "reply")
			}
		}
	case l.Type == "result":
		out = append(out, activityResult(l.resultLine, true))
	}
	return out
}

func activityCodex(line []byte) []string {
	var l struct {
		Type  string `json:"type"`
		Usage *struct {
			Input  count `json:"input_tokens"`
			Output count `json:"output_tokens"`
		} `json:"usage"`
		Item struct {
			Type     string `json:"type"`
			Server   string `json:"server"`
			Tool     string `json:"tool"`
			ExitCode *int   `json:"exit_code"`
		} `json:"item"`
	}
	if json.Unmarshal(line, &l) != nil {
		return nil
	}
	var out []string
	switch l.Type {
	case "thread.started":
		out = append(out, "session started")
	case "turn.started":
		out = append(out, "turn started")
	case "item.started", "item.completed":
		done := l.Type == "item.completed"
		switch it := l.Item; {
		case it.Type == "command_execution" && !done:
			out = append(out, "command")
		case it.Type == "command_execution" && it.ExitCode != nil:
			out = append(out, fmt.Sprintf("command exited %d", *it.ExitCode))
		case it.Type == "mcp_tool_call" && !done:
			out = append(out, "tool "+activityName(it.Server+"."+it.Tool))
		case it.Type == "web_search" && !done:
			out = append(out, "web search")
		case it.Type == "file_change" && done:
			out = append(out, "file change")
		case it.Type == "agent_message" && done:
			out = append(out, "reply")
		}
	case "turn.completed":
		tokens := "tokens unknown"
		if u := l.Usage; u != nil {
			tokens = activityTokens(u.Input, u.Output)
		}
		out = append(out, "turn ended, "+tokens)
	case "turn.failed", "error":
		out = append(out, "failed")
	}
	return out
}

func activityPi(line []byte) []string {
	var l struct {
		Type     string `json:"type"`
		ToolErr  bool   `json:"isError"`
		ToolName string `json:"toolName"`
		Aborted  bool   `json:"aborted"`
		Message  struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
			Usage   *struct {
				Input  count `json:"input"`
				Output count `json:"output"`
			} `json:"usage"`
			StopReason string `json:"stopReason"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &l) != nil {
		return nil
	}
	var out []string
	switch {
	case l.Type == "agent_start":
		out = append(out, "session started")
	case l.Type == "turn_start":
		out = append(out, "turn started")
	case l.Type == "tool_execution_start":
		out = append(out, "tool "+activityName(l.ToolName))
	case l.Type == "tool_execution_end" && l.ToolErr:
		out = append(out, "tool "+activityName(l.ToolName)+" failed")
	case l.Type == "message_end" && l.Message.Role == "assistant":
		var blocks []block
		json.Unmarshal(l.Message.Content, &blocks)
		m := l.Message
		if slices.ContainsFunc(blocks, func(b block) bool { return b.Type == "text" }) {
			out = append(out, "reply")
		}
		if m.StopReason == "error" || m.StopReason == "aborted" {
			out = append(out, "failed: "+m.StopReason)
		}
		if u := m.Usage; u != nil {
			out = append(out, "message ended, "+activityTokens(u.Input, u.Output))
		}
	case l.Type == "auto_retry_start":
		out = append(out, "retrying")
	case l.Type == "agent_settled":
		out = append(out, map[bool]string{false: "settled", true: "aborted"}[l.Aborted])
	}
	return out
}

func activityACP(line []byte) []string {
	var l struct {
		resultLine
		Kind   string `json:"kind"`
		Status string `json:"status"`
	}
	if json.Unmarshal(line, &l) != nil {
		return nil
	}
	switch l.Type {
	case acpResult:
		return []string{activityResult(l.resultLine, false)}
	case acpTool:
		return []string{strings.TrimSpace("tool " + activityName(cmp.Or(l.Kind, "other")) + " " + activityName(l.Status))}
	case acpDenied:
		return []string{"munsu denied a request"}
	}
	return nil
}
