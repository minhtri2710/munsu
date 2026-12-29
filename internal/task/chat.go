package task

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// maxChat bounds a chat.yaml, which holds the messages that wait, however YAML writes them.
const maxChat = 32 << 20

// ChatWake is the whole message a chat's agent gets for munsu mail, whatever a seat wrote in it: the
// line a pane is rung with.
const ChatWake = pane.Doorbell

// Redacted is agent text as a page may show it: with no control characters and no credential.
func Redacted(s string) string { return shown(s) }

// Chat is chats/<id>/chat.yaml: a conversation the Human has in the workbench with his own agent,
// which leads the tasks and formula runs it starts. ID, a uuid, also names the harness's session.
// Only the munsu serve that holds chats.lock writes it once it is made.
type Chat struct {
	ID      string
	Project string
	Harness string
	// Dir is the project's path when the chat was made, where its agent always runs.
	Dir     string
	Title   string `yaml:",omitempty"`
	Created time.Time
	Used    time.Time
	// Closed is when the Human closed it: its session is his, to continue in a terminal.
	Closed time.Time `yaml:",omitempty"`
	// Turn is how the last turn stands, and Queue the messages no turn took up yet.
	Turn  ChatTurn `yaml:",omitempty"`
	Queue []string `yaml:",omitempty"`
	// Seen is the session file as munsu's own process of the chat left it.
	Seen ChatSeen `yaml:",omitempty"`
}

// The states of a ChatTurn; "" is a chat with no turn yet.
const (
	TurnRunning = "running"
	TurnDone    = "done"
	TurnStopped = "stopped"
	TurnFailed  = "failed"
	// TurnCut is a turn whose process ended before the turn did.
	TurnCut = "cut"
)

type ChatTurn struct {
	State string    `yaml:",omitempty"`
	At    time.Time `yaml:",omitempty"`
	Why   string    `yaml:",omitempty"`
	// Said is the last message the agent took up, at SaidAt. Its harness may write it to the session
	// file only with its reply, or never when it dies before.
	Said   string    `yaml:",omitempty"`
	SaidAt time.Time `yaml:",omitempty"`
}

type ChatSeen struct {
	Size  int64     `yaml:",omitempty"`
	MTime int64     `yaml:",omitempty"`
	At    time.Time `yaml:",omitempty"`
}

// ChatOf is the id of the chat that lead, an address as records keep it, names, "" for any other lead.
func ChatOf(lead string) string {
	var a pane.Addr
	if a.UnmarshalText([]byte(lead)) != nil {
		return ""
	}
	return a.Chat()
}

func NewChat(e Env, project, harness string) (Chat, error) {
	p, ok := e.Config.Projects[project]
	if !ok {
		return Chat{}, &refusal.Refusal{Why: "no project " + project + " in config.yaml", Step: "add it with munsu init in its repo"}
	}
	now := e.Sys.now().UTC()
	c := Chat{ID: NewUUID(), Project: project, Harness: harness, Dir: p.Path, Created: now, Used: now}
	if err := os.MkdirAll(e.Home.Chats(c.ID), 0o700); err != nil {
		return Chat{}, err
	}
	return c, SaveChat(e.Home, c)
}

func SaveChat(h store.Home, c Chat) error { return store.WriteYAML(h.Chats(c.ID, "chat.yaml"), c) }

func LoadChat(h store.Home, id string) (c Chat, err error) {
	if !taskdir.IsMail(id) {
		return c, &refusal.Refusal{Why: "that is no chat id", Step: "open a chat from the list"}
	}
	err = store.ReadYAML(h.Chats(id, "chat.yaml"), maxChat, &c)
	if errors.Is(err, fs.ErrNotExist) {
		return c, &refusal.Refusal{Why: "there is no chat " + id, Step: "open a chat from the list", Cause: err}
	}
	if err == nil && c.ID != id {
		err = fmt.Errorf("%s names chat %q", h.Chats(id, "chat.yaml"), c.ID)
	}
	return c, err
}

// Chats are the home's chats, the one used last first, and err what kept one from being read.
func Chats(h store.Home) (cs []Chat, err error) {
	ents, err := os.ReadDir(h.Chats())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	for _, d := range ents {
		if !taskdir.IsMail(d.Name()) {
			continue
		}
		c, cerr := LoadChat(h, d.Name())
		if errors.Is(cerr, fs.ErrNotExist) {
			continue // its record is still to be written
		}
		if err = cmp.Or(err, cerr); cerr == nil {
			cs = append(cs, c)
		}
	}
	slices.SortStableFunc(cs, func(a, b Chat) int { return b.Used.Compare(a.Used) })
	return cs, err
}

// ChatIdent is the file that holds the identity of the process chat id runs, while it does.
func ChatIdent(h store.Home, id string) string { return h.Chats(id, "ident.yaml") }

// ChatRun is the dir of the files that process speaks through, and ChatKept the file in it that holds
// what munsu serve made of them so far.
func ChatRun(h store.Home, id string) string { return h.Chats(id, "run") }

func ChatKept(h store.Home, id string) string { return h.Chats(id, "run", "kept.json") }

// ChatFile is the session file of c: harness.ErrNoSessionFile before its first turn.
func ChatFile(e Env, c Chat, a *harness.Adapter) (string, error) {
	return sessionFile(e, a, c.Dir, c.ID)
}

// ChatPage is the page of c's conversation before cursor before, "" for the newest. A chat whose
// session has no file yet has an empty one.
func (t *Transcripts) ChatPage(ctx context.Context, e Env, c Chat, before string) (ConversationPage, error) {
	p := ConversationPage{Session: epochOf(c.ID), Harness: c.Harness, Items: []ConversationItem{}, Cards: []ConversationCard{}}
	a, err := harness.Load(c.Harness, e.Home.Harnesses())
	if err != nil {
		return p, err
	}
	ss, ok := harness.SessionsOf(a)
	if !ok {
		p.Unavailable = &NoConversation{Why: "munsu cannot read the conversations of " + a.Name, Step: "close the chat and go on in a terminal"}
		return p, nil
	}
	path, err := ChatFile(e, c, a)
	if err == nil {
		var w harness.TranscriptPage
		if w, err = t.entries(ctx, &p, ss, path, before); err == nil {
			p.tellUnread(w, before)
		}
	}
	if errors.Is(err, harness.ErrNoSessionFile) {
		err = nil
	}
	return p, err
}

// ChatStamp changes whenever the session file of c does.
func ChatStamp(e Env, c Chat) (string, error) {
	a, err := harness.Load(c.Harness, e.Home.Harnesses())
	if err != nil {
		return "", err
	}
	path, err := ChatFile(e, c, a)
	if errors.Is(err, harness.ErrNoSessionFile) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprint(path, " ", fi.Size(), " ", fi.ModTime().UnixNano()), nil
}

// Taken is the item of the message t's turn took up, nil when p shows it already or none was.
func (t ChatTurn) Taken(p ConversationPage) *ConversationItem {
	if t.Said == "" {
		return nil
	}
	it := itemOf(harness.Block{ID: "taken", Type: harness.BlockUser, At: t.SaidAt, Text: t.Said})
	// The harness stamps the message a moment before it says that it took it up.
	since := t.SaidAt.Add(-10 * time.Second)
	if slices.ContainsFunc(p.Items, func(i ConversationItem) bool { return i.Type == it.Type && i.Text == it.Text && !i.At.Before(since) }) {
		return nil
	}
	return &it
}

// Writing is a reply that is still being written as a page may show it. Its last word waits: it may
// be the start of a credential, which redaction matches only once it is whole.
func Writing(s string) string {
	s = s[:strings.LastIndexAny(s, " \n\t")+1]
	s, _ = bounded(s, saidMax)
	return s
}

// ToolLine names a running tool call in one line.
func ToolLine(name string, input json.RawMessage) string {
	it := itemOf(harness.Block{Type: harness.BlockTool, Name: name, Input: input})
	first, _, _ := strings.Cut(it.Tool.Input, "\n")
	if _, v, ok := strings.Cut(first, ": "); ok {
		first = v
	}
	if r := []rune(first); len(r) > 120 {
		first = string(r[:120]) + "…"
	}
	return strings.TrimSpace(it.Tool.Name + " " + first)
}

// CallerChat is the chat whose agent this process runs under, "" for none: the one its env names,
// once that chat's own process is proven to be above this one. A shell that outlived the agent, or
// a pane it opened, carries the variable too and is no chat.
func CallerChat(h store.Home, environ []string) string {
	id, _ := store.LookupEnv(environ, harness.ChatEnv)
	if !taskdir.IsMail(id) {
		return ""
	}
	var was proc.Ident
	if store.ReadYAML(ChatIdent(h, id), 64<<10, &was) != nil {
		return ""
	}
	if now, err := proc.Probe(was.PID); err != nil || !now.SameStart(was) {
		return ""
	}
	if ok, err := proc.Within(was.PID); err != nil || !ok {
		return ""
	}
	return id
}

func chatInbox(h store.Home, id string) (in, ack string) {
	return h.Chats(id, "inbox"), h.Chats(id, "ack")
}

// TellLead tells lead what no task's inbox can hold: a chat gets it as a message of its own, and a
// pane as its host's notice.
func TellLead(e Env, host string, lead pane.Addr, text string) error {
	id := lead.Chat()
	if id == "" {
		h, err := e.Host(host)
		if err != nil {
			return err
		}
		return h.Notify(lead, "munsu: "+text)
	}
	in, _ := chatInbox(e.Home, id)
	d := taskdir.Dir(e.Home.Chats(id))
	if err := d.Mkdir(in); err != nil {
		return err
	}
	return d.Put(in, taskdir.NoticeName("chat", NewUUID()), taskdir.Message("munsu", taskdir.Lead, false, []byte(text)), time.Now())
}

// runChat is the file that names the chat which leads formula run id, when one does.
func runChat(h store.Home, id string) string { return h.FormulaRuns(id, "chat") }

// ownBoxes are those of boxes that munsu inbox reads with no task named: a chat's agent reads what
// its chat leads, and anyone else all but that, so neither takes mail the other is woken for. The
// mail of a closed chat is anyone's, as its session goes on in a terminal.
func ownBoxes(e Env, boxes []inboxDir) []inboxDir {
	if e.Seat != "" {
		return boxes
	}
	open := map[string]bool{"": false}
	return slices.DeleteFunc(boxes, func(b inboxDir) bool {
		if e.Chat != "" {
			return b.chat != e.Chat
		}
		is, ok := open[b.chat]
		if !ok {
			c, err := LoadChat(e.Home, b.chat)
			// A record that cannot be read may be an open chat's.
			is = err == nil && c.Closed.IsZero() || err != nil && !errors.Is(err, fs.ErrNotExist)
			open[b.chat] = is
		}
		return is
	})
}

// ChatMail is mail the agent of one chat was not woken for yet: in the lead boxes of its tasks and
// formula runs, and in its own.
type ChatMail struct {
	e     Env
	tasks []*Task
	mail  [][]string
	runs  []RunRing
	id    string
	own   []string
}

// ChatMails is the mail each chat is to be woken for, by chat. err is what kept some from being read.
func ChatMails(e Env) (map[string]*ChatMail, error) {
	out := map[string]*ChatMail{}
	of := func(id string) *ChatMail {
		if out[id] == nil {
			out[id] = &ChatMail{e: e, id: id}
		}
		return out[id]
	}
	ts, _, err := Scan(e)
	for _, t := range ts {
		if t.Parent != "" || t.Lead.Chat() == "" {
			continue
		}
		mail, merr := t.UnclaimedLead()
		if err = cmp.Or(err, merr); len(mail) > 0 {
			m := of(t.Lead.Chat())
			m.tasks, m.mail = append(m.tasks, t), append(m.mail, mail)
		}
	}
	runs, rerr := RunRings(e)
	for _, r := range runs {
		if id := r.Lead.Chat(); id != "" {
			m := of(id)
			m.runs = append(m.runs, r)
		}
	}
	cs, cerr := Chats(e.Home)
	for _, c := range cs {
		in, ack := chatInbox(e.Home, c.ID)
		told, terr := taskdir.SendOrder(in)
		if !errors.Is(terr, fs.ErrNotExist) {
			err = cmp.Or(err, terr)
		}
		for _, d := range told {
			if !isFile(filepath.Join(ack, d.Name())) && !isFile(e.Home.Chats(c.ID, "rung", d.Name())) {
				m := of(c.ID)
				m.own = append(m.own, d.Name())
			}
		}
	}
	return out, cmp.Or(err, rerr, cerr)
}

func isFile(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// Names are the messages of m, each with whose it is.
func (m *ChatMail) Names() (names []string) {
	m.keep(func(n string) bool { names = append(names, n); return true })
	return names
}

// Only is what of m names holds, nil for nothing: the mail an earlier munsu serve woke the agent
// for, of which some may be read by now.
func (m *ChatMail) Only(names []string) *ChatMail {
	if m == nil || !m.keep(func(n string) bool { return slices.Contains(names, n) }) {
		return nil
	}
	return m
}

// keep drops from m what ok is false for, and reports whether any is left.
func (m *ChatMail) keep(ok func(string) bool) (left bool) {
	of := func(whose string, names []string) []string {
		names = slices.DeleteFunc(slices.Clone(names), func(n string) bool { return !ok(whose + " " + n) })
		left = left || len(names) > 0
		return names
	}
	for i, t := range m.tasks {
		m.mail[i] = of(t.UUID, m.mail[i])
	}
	for i, r := range m.runs {
		m.runs[i].msgs = of(r.ID, r.msgs)
	}
	m.own = of(m.id, m.own)
	return left
}

// Key names the mail of m: other mail, or more of it, has another.
func (m *ChatMail) Key() string { return strings.Join(m.Names(), "\n") }

// Claim marks the mail of m as woken for, once the agent ended a turn that took the wake up: it is
// no ack. A task stopped since has no box left to mark.
func (m *ChatMail) Claim() (err error) {
	for i, t := range m.tasks {
		if _, cerr := t.ClaimLead(m.mail[i]); !errors.Is(cerr, fs.ErrNotExist) {
			err = cmp.Or(err, cerr)
		}
	}
	for _, r := range m.runs {
		// What the lead read since is not owed any more, and does not count as unread.
		if r.msgs = slices.DeleteFunc(slices.Clone(r.msgs), func(n string) bool { return !isFile(owedRing(m.e.Home, n)) }); len(r.msgs) > 0 {
			err = cmp.Or(err, r.Claim(m.e))
		}
	}
	d, rung := taskdir.Dir(m.e.Home.Chats(m.id)), m.e.Home.Chats(m.id, "rung")
	for _, n := range m.own {
		werr := d.Mkdir(rung)
		if werr == nil {
			werr = d.WriteFileExcl(filepath.Join(rung, n), nil, 0o600)
		}
		if !errors.Is(werr, fs.ErrExist) {
			err = cmp.Or(err, werr)
		}
	}
	return err
}
