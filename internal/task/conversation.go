package task

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// The bounds of a conversation page: the entries it renders, the mail cards it carries, and the
// bytes it keeps of each text.
const (
	conversationEntries = 100
	conversationMail    = 100
	saidMax             = 32 << 10
	thoughtMax          = 8 << 10
	toolMax             = 4 << 10
	// redactSlack is read past a bound before redaction, so a credential the cut would split is
	// still whole when it is matched.
	redactSlack = 4 << 10
	// transcriptsMax is the most session files a Transcripts keeps indexed.
	transcriptsMax = 32
	// doneMax is the most text bytes of finished items kept for one session file.
	doneMax = 4 << 20
)

// itemMunsu is the type of an item that stands for a line munsu typed.
const itemMunsu = "munsu"

// ConversationItem is one thing of a conversation, stripped and redacted.
type ConversationItem struct {
	ID   string            `json:"id"`
	At   time.Time         `json:"at,omitzero"`
	Type string            `json:"type"`
	Text string            `json:"text"`
	Cut  bool              `json:"cut,omitempty"`
	Tool *ConversationTool `json:"tool,omitempty"`
	// Final is the answer that ended its turn.
	Final bool `json:"final,omitempty"`
}

// ConversationTool is a tool call and the start of its result.
type ConversationTool struct {
	Name   string `json:"name"`
	Input  string `json:"input"`
	Output string `json:"output"`
	Done   bool   `json:"done"`
	Failed bool   `json:"failed"`
}

// atEnd is the time of a card that has none: after everything, and the same at every read.
var atEnd = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// cardUnreadable is the card of a record that does not read.
const cardUnreadable = "unreadable"

// ConversationCard is something munsu records beside a conversation, stripped and redacted.
type ConversationCard struct {
	ID   string    `json:"id"`
	At   time.Time `json:"at"`
	Type string    `json:"type"`
	From string    `json:"from"`
	To   string    `json:"to"`
	Text string    `json:"text"`
	Cut  bool      `json:"cut,omitempty"`
	// Ack is the ID that acks a message in the lead's inbox, while it is not acked.
	Ack string `json:"ack,omitempty"`
	// The rest are a HandInCard's.
	Sha       string          `json:"sha,omitempty"`
	Round     int             `json:"round,omitempty"`
	Seat      string          `json:"seat,omitempty"`
	Verdict   taskdir.Verdict `json:"verdict,omitempty"`
	Dismissed bool            `json:"dismissed,omitempty"`
	Summary   string          `json:"summary,omitempty"`
}

// NoConversation is why a seat shows none, and whether its terminal is there to read instead.
type NoConversation struct {
	Why      string `json:"why"`
	Step     string `json:"step"`
	Terminal bool   `json:"terminal"`
}

// ConversationPage is a page of a seat's conversation, oldest first. Session names the
// conversation file; Older is the cursor of the page before this one.
type ConversationPage struct {
	Session     string             `json:"session"`
	Harness     string             `json:"harness"`
	Items       []ConversationItem `json:"items"`
	Older       string             `json:"older"`
	Cards       []ConversationCard `json:"cards"`
	Unavailable *NoConversation    `json:"unavailable,omitempty"`
	// Last is the newest entry of the page, which a follow looks for in its next one.
	Last string `json:"-"`
}

// Transcripts keeps the indexes of the session files read lately, so a follow reads only what a
// file gained, and the items made of their entries, so each is redacted once. The zero value is
// ready.
type Transcripts struct {
	mu    sync.Mutex
	files map[string]*indexed
}

// indexed is one session file's index and the items already made of its blocks.
type indexed struct {
	t    *harness.Transcript
	mu   sync.Mutex
	done map[string]doneItem
	size int
}

// doneItem is the item of a block whose content hashes to sum.
type doneItem struct {
	sum  [sha256.Size]byte
	item ConversationItem
}

func (c *Transcripts) follow(ss harness.Sessions, path string) *indexed {
	c.mu.Lock()
	defer c.mu.Unlock()
	if f := c.files[path]; f != nil {
		return f
	}
	if len(c.files) >= transcriptsMax || c.files == nil {
		c.files = map[string]*indexed{}
	}
	f := &indexed{t: ss.Follow(path), done: map[string]doneItem{}}
	c.files[path] = f
	return f
}

// item is itemOf(b), kept while b's content is the same. Who may read it is never kept.
func (f *indexed) item(b harness.Block) ConversationItem {
	h := sha256.New()
	for _, s := range []string{b.Type, b.At.String(), b.Text, b.Name, string(b.Input), b.Output, fmt.Sprint(b.Done, b.Failed)} {
		fmt.Fprintf(h, "%d:", len(s))
		io.WriteString(h, s)
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	f.mu.Lock()
	defer f.mu.Unlock()
	if d, ok := f.done[b.ID]; ok && d.sum == sum {
		return d.item
	}
	it := itemOf(b)
	// The overhead counts too, so entries with no text do not grow the map for ever.
	n := 128 + len(it.Text)
	if it.Tool != nil {
		n += len(it.Tool.Name) + len(it.Tool.Input) + len(it.Tool.Output)
	}
	if f.size+n > doneMax {
		clear(f.done)
		f.size = 0
	}
	f.done[b.ID], f.size = doneItem{sum, it}, f.size+n
	return it
}

// conversationSource is where the conversation of one seat of one run is, or why there is none.
type conversationSource struct {
	t             *Task
	seat, harness string
	session, path string
	store         harness.Sessions
	none          *NoConversation
}

// conversationOf finds seat name of the run uuid of task id, live or stopped; "" is the live run.
func conversationOf(e Env, id, name, uuid string) (*conversationSource, error) {
	if err := ValidateID(id); err != nil {
		return nil, err
	}
	t, err := Load(e, id)
	if uuid != "" && (err != nil || t.UUID != uuid) {
		r, rerr := StoppedAs(e, id, uuid)
		switch {
		case rerr != nil:
			return nil, rerr
		case r == nil:
			return nil, &refusal.Refusal{Why: "task " + id + " has no run " + uuid, Step: "read its runs with munsu ls " + id, Cause: store.Missing(id)}
		}
		t, err = r.Task, nil
	}
	if err != nil {
		return nil, err
	}
	s, err := t.spawned(name)
	if err != nil {
		return nil, err
	}
	c := &conversationSource{t: t, seat: name, harness: s.Harness, session: s.Session}
	terminal := !t.Headless(name)
	none := func(why, step string) (*conversationSource, error) {
		c.none = &NoConversation{Why: why, Step: step, Terminal: terminal}
		return c, nil
	}
	a, err := harness.Load(s.Harness, e.Home.Harnesses())
	if err != nil {
		return none("the adapter of harness "+s.Harness+" does not load", "see why with munsu check")
	}
	ss, ok := harness.SessionsOf(a)
	if !ok {
		return none("munsu cannot read the conversations of "+a.Name, "read the seat's terminal instead")
	}
	const wait = "it shows here once the agent takes its first turn"
	if s.Session == "" {
		return none("this seat has no conversation yet", wait)
	}
	path, err := sessionFile(e, a, t.harnessSpawn(name, s).Cwd, s.Session)
	if errors.Is(err, harness.ErrNoSessionFile) {
		return none(a.Name+" holds no file of this seat's conversation", wait)
	}
	if err != nil {
		return nil, err
	}
	c.path, c.store = path, ss
	return c, nil
}

// epoch names the conversation a page is of: it changes with the run and the session.
func (c *conversationSource) epoch() string { return epochOf(c.t.UUID + " " + c.session) }

func epochOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

var errConversationMoved = &refusal.Refusal{Why: "the conversation moved on since that page was read", Step: "open the conversation again"}

// Page is the page of seat name before cursor before, "" for the newest.
func (c *Transcripts) Page(ctx context.Context, e Env, id, name, uuid, before string) (ConversationPage, error) {
	src, err := conversationOf(e, id, name, uuid)
	if err != nil {
		return ConversationPage{}, err
	}
	p := ConversationPage{Session: src.epoch(), Harness: src.harness, Items: []ConversationItem{}, Cards: []ConversationCard{}, Unavailable: src.none}
	var w harness.TranscriptPage
	if src.none == nil {
		w, err = c.entries(ctx, &p, src.store, src.path, before)
		if errors.Is(err, harness.ErrNoSessionFile) {
			p.Unavailable, err = &NoConversation{Why: "the conversation file is gone", Step: "open the conversation again", Terminal: !src.t.Headless(name)}, nil
		}
		if err != nil {
			return ConversationPage{}, err
		}
	}
	var since time.Time
	if p.Older != "" && len(p.Items) > 0 {
		since = p.Items[0].At
	}
	if p.Cards, err = src.cards(e, since, w.Next); err != nil {
		return ConversationPage{}, err
	}
	p.tellUnread(w, before)
	return p, nil
}

// entries reads into p the entries before cursor before of the session file at path.
func (c *Transcripts) entries(ctx context.Context, p *ConversationPage, ss harness.Sessions, path, before string) (harness.TranscriptPage, error) {
	at, ok := strings.CutPrefix(before, p.Session+":")
	if before != "" && !ok {
		return harness.TranscriptPage{}, errConversationMoved
	}
	f := c.follow(ss, path)
	w, err := f.t.Page(at, conversationEntries)
	if errors.Is(err, harness.ErrMoved) {
		err = errConversationMoved
	}
	if err != nil {
		return harness.TranscriptPage{}, err
	}
	// An entry takes a while to redact, and nobody reads a page that was given up.
	for _, b := range w.Blocks {
		if err := ctx.Err(); err != nil {
			return harness.TranscriptPage{}, err
		}
		p.Items = append(p.Items, f.item(b))
	}
	p.Last = w.Last
	if w.Older != "" {
		p.Older = p.Session + ":" + w.Older
	} else if w.Cut {
		p.Items = append([]ConversationItem{{ID: "cut", Type: harness.BlockCompaction, Text: "Earlier entries are past what munsu reads."}}, p.Items...)
	}
	return w, nil
}

// tellUnread adds to the newest page the entries that did not read: they are told, never left out
// in silence.
func (p *ConversationPage) tellUnread(w harness.TranscriptPage, before string) {
	if before != "" || w.Unread == 0 {
		return
	}
	p.Cards = append(p.Cards, ConversationCard{ID: "unread", At: atEnd, Type: cardUnreadable,
		Text: fmt.Sprintf("munsu could not read %s of this conversation, so not all of it shows here. The harness may have changed its file format.", strconv.Itoa(w.Unread)+" "+Plural(w.Unread, "entry", "entries"))})
}

// Stamp changes whenever a page of seat name may: the conversation it is of, its file's size
// and time, and the times of the mail boxes and the lead's acks.
func (c *Transcripts) Stamp(e Env, id, name, uuid string) (string, error) {
	src, err := conversationOf(e, id, name, uuid)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprint(&b, src.epoch())
	if src.none != nil {
		fmt.Fprint(&b, " ", src.none.Why)
	}
	boxes, err := src.boxes()
	if err != nil {
		return "", err
	}
	seats, err := src.t.dir.SeatNames()
	if err != nil {
		return "", err
	}
	// The journal, the rounds and the verdicts are what hand-in cards are read from.
	paths := append(boxes, src.t.SeatDir(taskdir.Lead).Ack(), src.t.dir.Events(), src.t.dir.Round())
	for _, s := range seats {
		paths = append(paths, src.t.SeatDir(s).Verdict())
	}
	stamp := func(fi fs.FileInfo, err error) {
		if err == nil {
			fmt.Fprint(&b, " ", fi.Size(), " ", fi.ModTime().UnixNano())
		}
	}
	if src.path != "" {
		stamp(os.Lstat(src.path))
	}
	// In a root of the task dir, so no link a seat made leads the look elsewhere.
	rt, err := src.t.dir.Root()
	if err != nil {
		return "", err
	}
	defer rt.Close()
	for _, p := range paths {
		rel, err := filepath.Rel(string(src.t.dir), p)
		if err != nil {
			return "", err
		}
		stamp(rt.Lstat(rel))
	}
	return b.String(), nil
}

// boxes are the dirs that hold the mail of the run: each seat's inbox, the lead's too, and the
// outbox of the conversation's seat, where mail waits to be routed.
func (c *conversationSource) boxes() ([]string, error) {
	seats, err := c.t.dir.SeatNames()
	if err != nil {
		return nil, err
	}
	if !slices.Contains(seats, taskdir.Lead) {
		seats = append(seats, taskdir.Lead)
	}
	out := []string{c.t.SeatDir(c.seat).Outbox()}
	for _, s := range seats {
		out = append(out, c.t.SeatDir(s).Inbox())
	}
	return out, nil
}

// cards are the mail, hand-ins and verdicts of the seat from since on and, with until set,
// before it, oldest first.
func (c *conversationSource) cards(e Env, since, until time.Time) ([]ConversationCard, error) {
	out, err := c.mail(since, until)
	if err != nil {
		return nil, err
	}
	handins, err := HandInCards(e, c.t.ID, c.t.UUID, c.seat)
	// The conversation and its mail still show when a record of the task does not read.
	if err != nil && until.IsZero() {
		e.warn("conversation of " + c.t.tag(c.seat) + ": " + err.Error())
		out = append(out, ConversationCard{ID: "handins", At: atEnd, Type: cardUnreadable, Text: "hand-ins and verdicts cannot be read"})
	}
	for _, h := range handins {
		if !h.At.Before(since) && (until.IsZero() || h.At.Before(until)) {
			out = append(out, ConversationCard{ID: h.ID, At: h.At, Type: h.Type, Sha: h.Sha, Round: h.Round, Seat: h.Seat,
				Verdict: h.Verdict, Dismissed: h.Dismissed, Summary: h.Summary})
		}
	}
	slices.SortStableFunc(out, func(a, b ConversationCard) int { return a.At.Compare(b.At) })
	return out, nil
}

// mail is the newest mail to or from the seat from since on and, with until set, before it,
// oldest first. It acks none.
func (c *conversationSource) mail(since, until time.Time) ([]ConversationCard, error) {
	boxes, err := c.boxes()
	if err != nil {
		return nil, err
	}
	tag := c.t.tag(c.seat)
	type found struct {
		box  *os.Root
		name string
		at   time.Time
		// head is the seat's own box, whose every message is its; queued is its outbox, which
		// the seat writes, so the sender named there is not taken; lead is the lead's inbox.
		head, queued, lead bool
	}
	var all []found
	outbox, inbox, lead := boxes[0], c.t.SeatDir(c.seat).Inbox(), c.t.SeatDir(taskdir.Lead).Inbox()
	for _, box := range boxes {
		// A seat writes in its task dir, so no element of a box may be a link to another place.
		rt, err := c.t.dir.OpenReal(box, false)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, store.ErrLink) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return nil, err
		}
		defer rt.Close()
		ents, err := taskdir.SendOrderIn(rt)
		if err != nil {
			return nil, err
		}
		for _, d := range ents {
			fi, err := d.Info()
			if err == nil && fi.Mode().IsRegular() && !fi.ModTime().Before(since) && (until.IsZero() || fi.ModTime().Before(until)) {
				all = append(all, found{rt, d.Name(), fi.ModTime(), box == outbox || box == inbox, box == outbox, box == lead})
			}
		}
	}
	slices.SortStableFunc(all, func(a, b found) int { return b.at.Compare(a.at) })
	cards := map[string]ConversationCard{}
	for _, m := range all {
		if len(cards) == conversationMail {
			break
		}
		id := "mail:" + m.name
		// A delivered copy is the one to show.
		if _, ok := cards[id]; ok && m.queued {
			continue
		}
		data, err := prefix(m.box, m.name, toolMax+2*redactSlack)
		// Delivered or removed since the listing.
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		head, body, found := taskdir.ParseHead(string(data))
		from, to := head.From(), head.To()
		if m.queued {
			from = tag
		}
		if !m.head && from != tag && from != c.seat {
			continue
		}
		// A record that is no message says so, rather than showing part of one.
		if err != nil || !found || from == "" || to == "" {
			if m.head {
				cards[id] = ConversationCard{ID: id, At: m.at.UTC(), Type: cardUnreadable, Text: "unreadable message"}
			}
			continue
		}
		card := ConversationCard{ID: id, At: m.at.UTC(), Type: "mail", From: shown(from), To: shown(to)}
		card.Text, card.Cut = bounded(body, toolMax)
		if m.lead && !c.t.acked(taskdir.Lead, m.name) {
			card.Ack = c.t.UUID + ":" + taskdir.Lead + ":" + m.name
		}
		cards[id] = card
	}
	out := slices.SortedFunc(maps.Values(cards), func(a, b ConversationCard) int { return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.ID, b.ID)) })
	if out == nil {
		out = []ConversationCard{}
	}
	return out, nil
}

// prefix is the first n bytes of the regular file name in rt, never through a link.
func prefix(rt *os.Root, name string, n int64) ([]byte, error) {
	f, err := store.OpenNoFollowAt(rt, name, "")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, n))
}

// shown is s as it may leave the host: stripped of control sequences and redacted.
func shown(s string) string { return redact(esc.Strip(s)) }

// bounded is the start of s, stripped and redacted, within max bytes, and whether it was cut.
func bounded(s string, limit int) (string, bool) {
	// By key first, while the JSON is still whole.
	s = structured(s)
	long := len(s) > limit+redactSlack
	if long {
		s = s[:limit+redactSlack]
	}
	s = shown(s)
	n := limit
	if long && !strings.HasSuffix(s, "[redacted]") {
		// The end of what was read may be half a credential, which redaction does not match.
		n = min(n, len(s)-redactSlack/2)
	}
	if len(s) <= n {
		return s, long
	}
	n = max(n, 0)
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], true
}

// briefShown is how much of a brief a page shows, in bytes.
const briefShown = 16 << 10

// BriefText is what t was asked to do, without munsu's protocol before it, stripped, redacted and
// within briefShown, and whether it was cut.
func (t *Task) BriefText() (text string, cut bool, err error) {
	b, err := store.ReadNoFollow(t.dir.Brief(), 1<<20)
	if err != nil {
		return "", false, err
	}
	// A CR is a space, as in match, so stripping it glues nothing to the start of a key.
	text, cut = bounded(strings.ReplaceAll(string(b[protocolLen(b):]), "\r", " "), briefShown)
	return strings.TrimSpace(text), cut, nil
}

// saidByMunsu is what the page says of a user entry that munsu typed, "" for one it did not: the
// whole text must be a line munsu types, so a person's words around one keep the entry theirs.
func saidByMunsu(text string) string {
	if text == pane.Doorbell {
		return "munsu rang: mail waiting"
	}
	said := map[string]string{firstLine: "munsu started the agent on its role and brief", restartLine: "munsu restarted the agent",
		forkLine: "munsu forked the agent from another task", rewindLine: "munsu took the conversation back to an earlier point"}
	for _, end := range []string{headlessWriteLine, headlessLine} {
		text = strings.TrimSuffix(text, end)
	}
	return said[strings.TrimSuffix(text, startLine)]
}

func itemOf(b harness.Block) ConversationItem {
	it := ConversationItem{ID: b.ID, At: b.At.UTC(), Type: b.Type, Final: b.Final}
	if b.At.IsZero() {
		it.At = time.Time{}
	}
	if b.Type == harness.BlockUser {
		if said := saidByMunsu(b.Text); said != "" {
			it.Type, it.Text = itemMunsu, said
			return it
		}
	}
	switch b.Type {
	case harness.BlockTool:
		t := &ConversationTool{Done: b.Done, Failed: b.Failed}
		var cutIn, cutOut bool
		t.Name, _ = bounded(b.Name, 200)
		t.Input, cutIn = bounded(toolInput(b.Input), toolMax)
		t.Output, cutOut = bounded(b.Output, toolMax)
		it.Tool, it.Cut = t, cutIn || cutOut
	case harness.BlockThinking:
		it.Text, it.Cut = bounded(b.Text, thoughtMax)
	default:
		it.Text, it.Cut = bounded(b.Text, saidMax)
	}
	return it
}

// toolInput is a call's arguments as lines a person reads: what a credential's key holds is
// redacted on the decoded tree, then every value is named by its path, so redaction matches the
// rest as it would on a screen, however deeply it was nested.
func toolInput(raw json.RawMessage) string {
	v, ok := decoded(string(raw))
	if !ok {
		return string(raw)
	}
	v, _ = scrub(v)
	var b strings.Builder
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for _, k := range slices.Sorted(maps.Keys(v)) {
				walk(strings.TrimPrefix(path+"."+esc.Strip(k), "."), v[k])
			}
		case []any:
			for i, x := range v {
				walk(fmt.Sprintf("%s[%d]", path, i), x)
			}
		default:
			if path != "" {
				b.WriteString(path + ": ")
			}
			fmt.Fprintln(&b, v)
		}
	}
	walk("", v)
	return strings.TrimSuffix(b.String(), "\n")
}

// decoded is s as one JSON value, numbers as they are written.
func decoded(s string) (any, bool) {
	var v any
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	if d.Decode(&v) != nil {
		return nil, false
	}
	_, err := d.Token()
	return v, errors.Is(err, io.EOF)
}

var (
	credentialKeyRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile("(?i)" + credentialKey) })
	// A key that counts something, as max_tokens does, whose number is no credential.
	countKeyRE = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile("(?i)tokens$|(^|[_-])(max|min|num|count|limit|total|budget)([_-]|$)")
	})
)

// hidden is what key k keeps of v: all of it is redacted but a yes or no, and a count.
func hidden(k string, v any) (any, bool) {
	var n string
	switch v := v.(type) {
	case bool, nil:
		return v, false
	case json.Number:
		n = v.String()
	case string:
		n = v
	}
	if _, err := strconv.ParseFloat(n, 64); err == nil && countKeyRE().MatchString(k) {
		return v, false
	}
	return "[redacted]", true
}

// scrub redacts in a decoded JSON tree everything under a credential's key, the value of a pair
// that names one, and the same in JSON a string holds; it reports whether it changed anything.
func scrub(v any) (any, bool) {
	changed := false
	switch v := v.(type) {
	case map[string]any:
		named := ""
		for k, x := range v {
			if s, ok := x.(string); ok && (strings.EqualFold(k, "name") || strings.EqualFold(k, "key")) && credentialKeyRE().MatchString(esc.Strip(s)) {
				named = esc.Strip(s)
			}
		}
		for k, x := range v {
			plain, did := esc.Strip(k), false
			switch {
			case credentialKeyRE().MatchString(plain):
				v[k], did = hidden(plain, x)
			case named != "" && strings.EqualFold(plain, "value"):
				v[k], did = hidden(named, x)
			}
			if !did {
				v[k], did = scrub(x)
			}
			changed = changed || did
		}
		return v, changed
	case []any:
		for i, x := range v {
			did := false
			v[i], did = scrub(x)
			changed = changed || did
		}
		return v, changed
	case string:
		s := structured(v)
		return s, s != v
	}
	return v, false
}

// structured is s with its credentials redacted by their keys, when s is a JSON object or list
// that holds one; anything else is s as it is, for redact to read.
func structured(s string) string {
	t := strings.TrimSpace(esc.Strip(s))
	if t == "" || t[0] != '{' && t[0] != '[' {
		return s
	}
	v, ok := decoded(t)
	if !ok {
		return s
	}
	v, changed := scrub(v)
	if !changed {
		return s
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return "[redacted]"
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// Turn is the latest turn of a seat's conversation: its state as the session file records it,
// and the id of the entry that opened it.
type Turn struct {
	ID    string
	State string
}

// turnIndex is the index TurnOf keeps, so a poll of it reads only what a file gained.
var turnIndex Transcripts

// TurnOf reads the latest turn of seat name of live task id from its session file, taking no
// flock. A seat with
// no file munsu reads is harness.TurnUnknown, with no error.
func TurnOf(e Env, id, name string) (Turn, error) {
	src, err := conversationOf(e, id, name, "")
	if err != nil || src.none != nil {
		return Turn{State: harness.TurnUnknown}, err
	}
	state, at, err := turnIndex.follow(src.store, src.path).t.LastTurn()
	if errors.Is(err, harness.ErrNoSessionFile) {
		err = nil
	}
	return Turn{State: state, ID: at}, err
}
