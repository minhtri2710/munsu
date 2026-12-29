package web

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/chat"
	"github.com/minhtri2710/munsu/internal/redact"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/task"
)

const (
	// chatBody bounds a chat request: a message, which goes to the agent whole.
	chatBody = 256 << 10
	// chatWait bounds the agent's answer to a command, its start included.
	chatWait = 60 * time.Second
)

// chatsShown is how many chats the list has, the ones used last.
const chatsShown = 100

// chatView is a chat as its page shows it. All of its text is stripped and redacted.
type chatView struct {
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	Project string    `json:"project"`
	Harness string    `json:"harness"`
	Dir     string    `json:"dir"`
	Used    time.Time `json:"used"`
	Closed  bool      `json:"closed"`
	// Turn is how the last turn stands, Why what cut it or made it fail.
	Turn string `json:"turn"`
	Why  string `json:"why"`
	// Failed is an agent that could not start, ended by itself or took no message.
	Failed bool `json:"failed"`
	// Asks counts the questions of the agent that wait for an answer.
	Asks int `json:"asks"`
	// Needs counts the plans, results and tasks of it that wait on the Human.
	Needs int `json:"needs"`
}

// chatLive is what the page shows beside the conversation: what its process does now.
type chatLive struct {
	chatView
	// Model is what its process runs, or starts with, by defaults.chat_model; "" for its harness's choice.
	Model    string                 `json:"model"`
	On       bool                   `json:"on"`
	Busy     bool                   `json:"busy"`
	Text     string                 `json:"text"`
	Thinking bool                   `json:"thinking"`
	Tools    []string               `json:"tools"`
	Taken    *task.ConversationItem `json:"taken,omitempty"`
	Dialogs  []chatDialog           `json:"dialogs"`
	Steer    []string               `json:"steer"`
	Queued   []string               `json:"queued"`
	// Left is the messages an earlier process left untaken.
	Left      []string `json:"left"`
	Doing     string   `json:"doing"`
	Notes     []line   `json:"notes"`
	Untrusted string   `json:"untrusted"`
	Err       *notice  `json:"err,omitempty"`
	// Resume is the line that takes a closed chat on in a terminal.
	Resume string `json:"resume,omitempty"`
}

type chatDialog struct {
	ID      string   `json:"id"`
	Kind    string   `json:"kind"`
	Title   string   `json:"title"`
	Text    string   `json:"text"`
	Options []string `json:"options"`
}

type chatList struct {
	Harnesses []string   `json:"harnesses"`
	Chats     []chatView `json:"chats"`
}

func viewOf(c task.Chat, st chat.State) chatView {
	return chatView{ID: c.ID, Title: redact.Shown(c.Title), Project: c.Project, Harness: c.Harness, Dir: c.Dir, Used: c.Used, Closed: !c.Closed.IsZero(),
		Turn: c.Turn.State, Why: redact.Shown(c.Turn.Why), Failed: st.Err != nil, Asks: len(st.Dialogs)}
}

func redacted(ss []string) []string {
	out := []string{}
	for _, s := range ss {
		out = append(out, redact.Shown(s))
	}
	return out
}

// noticeOf tells err of a chat.
func noticeOf(err error) *notice {
	if err == nil {
		return nil
	}
	if rf := (*refusal.Refusal)(nil); errors.As(err, &rf) {
		return &notice{redact.Shown(rf.Why), redact.Shown(rf.Step)}
	}
	return &notice{redact.Shown(err.Error()), "send your message again to start the agent anew"}
}

func (s *server) liveOf(c task.Chat, st chat.State, err error, page task.ConversationPage) chatLive {
	v := chatLive{chatView: viewOf(c, st), Model: st.Model, On: st.On, Busy: st.Busy, Text: task.Writing(st.Text), Thinking: st.Thinking, Tools: []string{}, Taken: c.Turn.Taken(page),
		Dialogs: []chatDialog{}, Steer: redacted(st.Steer), Queued: redacted(st.Queued), Left: []string{}, Doing: redact.Shown(st.Doing), Notes: []line{},
		Untrusted: redact.Shown(st.Untrusted), Err: noticeOf(cmp.Or(err, st.Err))}
	if !st.On {
		if e, err := s.cfg.Load(); err == nil {
			v.Model = e.Config.Defaults.ChatModel
		}
	}
	for _, t := range st.Tools {
		v.Tools = append(v.Tools, task.ToolLine(t.Name, t.Input))
	}
	for _, d := range st.Dialogs {
		v.Dialogs = append(v.Dialogs, chatDialog{d.ID, d.Kind, redact.Shown(d.Title), redact.Shown(d.Text), redacted(d.Options)})
	}
	for _, n := range st.Notes {
		v.Notes = append(v.Notes, line{Text: redact.Shown(n.Text), Warn: n.Failed})
	}
	if len(st.Steer)+len(st.Queued) == 0 {
		v.Left = redacted(c.Queue)
	}
	if v.Closed {
		line, err := s.cfg.Chats.ResumeLine(c)
		if v.Resume = line; err != nil {
			v.Err = noticeOf(err)
		}
	}
	return v
}

// chatRefusal is why principal p gets no chat here, nil when he does.
func (s *server) chatRefusal(p who) *notice {
	if s.cfg.Chats == nil {
		return &notice{"this host of the workbench runs no chats", "open the workbench of munsu serve"}
	}
	if n := s.conversationRefusal(p); n != nil {
		return &notice{"chats are shown only on the machine that runs munsu", n.Step}
	}
	return nil
}

func (s *server) chatFeed(p who, run func(ctx context.Context, send func(string, any) bool)) (feed, *notice) {
	if n := s.chatRefusal(p); n != nil {
		return feed{}, n
	}
	return feed{allowed: func() bool { return s.chatRefusal(p) == nil }, run: run,
		lost: notice{"paired devices no longer use chats", "open the workbench on the machine that runs munsu"}}, nil
}

// openChats is the "chats" channel: the list of chats, at once and on change.
func (s *server) openChats(_ context.Context, p who, _ channel) (feed, *notice) {
	return s.chatFeed(p, func(ctx context.Context, send func(string, any) bool) {
		l := chatList{Harnesses: s.cfg.Chats.Harnesses()}
		tick := time.NewTicker(4 * s.poll)
		defer tick.Stop()
		for shown := []chatView(nil); ; {
			cs, err := task.Chats(s.cfg.Home)
			if err != nil {
				s.cfg.Log.Printf("web: chats: %v", err)
			}
			l.Chats = []chatView{}
			for _, c := range cs[:min(len(cs), chatsShown)] {
				st, _, _ := s.cfg.Chats.State(c.ID)
				v := viewOf(c, st)
				if c.Closed.IsZero() {
					v.Needs = s.workOf(c).Needs
				}
				l.Chats = append(l.Chats, v)
			}
			if !slices.Equal(shown, l.Chats) || shown == nil {
				if !send("chats", l) {
					return
				}
				shown = l.Chats
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	})
}

// openChat is the "chat" channel of chat c.Task: "page" and "items" as a seat's conversation sends
// them, and "live", what its agent does now.
func (s *server) openChat(_ context.Context, p who, c channel) (feed, *notice) {
	return s.chatFeed(p, func(ctx context.Context, send func(string, any) bool) { s.followChat(ctx, c.Task, send) })
}

const (
	// chatPace is the least time between two looks at a chat whose agent writes.
	chatPace = 100 * time.Millisecond
	// chatSettle is how long a reply that ended may take to be in the session file, so it does not
	// go from the page in between.
	chatSettle = time.Second
)

func (s *server) followChat(ctx context.Context, id string, send func(string, any) bool) {
	e := conversationEnv(s.cfg.Home)
	tick := time.NewTicker(2 * s.poll)
	defer tick.Stop()
	var page task.ConversationPage
	var live chatLive
	stamp, first, writing := "", true, false
	for {
		st, changed, serr := s.cfg.Chats.State(id)
		c, err := task.LoadChat(s.cfg.Home, id)
		now := ""
		for until := time.Now().Add(chatSettle); err == nil; {
			now, err = task.ChatStamp(e, c)
			if err != nil || first || now != stamp || !writing || st.Text != "" || !time.Now().Before(until) || ctx.Err() != nil {
				break
			}
			time.Sleep(chatPace / 4)
		}
		writing = st.Text != ""
		if err == nil && (first || now != stamp) {
			var next task.ConversationPage
			if next, err = s.talks.ChatPage(ctx, e, c, ""); err == nil {
				if event, data := conversationChange(page, next, first); event != "" && !send(event, data) {
					return
				}
				page, stamp = next, now
			}
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.cfg.Log.Printf("web: chat %s: %v", id, err)
			send("end", *noticeOf(err))
			return
		}
		if v := s.liveOf(c, st, serr, page); first || !reflect.DeepEqual(v, live) {
			if !send("live", v) {
				return
			}
			live = v
		}
		first = false
		select {
		case <-ctx.Done():
			return
		case <-time.After(chatPace):
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-tick.C:
		}
	}
}

// chatConversation is GET /ui/chats/{id}/conversation: the page before the cursor before.
func (s *server) chatConversation(w http.ResponseWriter, r *http.Request) {
	c, err := task.LoadChat(s.cfg.Home, r.PathValue("id"))
	var page task.ConversationPage
	if err == nil {
		page, err = s.talks.ChatPage(r.Context(), conversationEnv(s.cfg.Home), c, r.URL.Query().Get("before"))
	}
	// The read may be slow, and the setting or the principal may have changed meanwhile.
	if s.chatRefusal(whoOf(r)) != nil || !s.live(whoOf(r)) {
		return
	}
	if err != nil {
		s.chatFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// chatted lets a chat's request on for p: the agent is the Human's own, with all his rights here, so
// whoever may not read conversations may not hold one either.
func (s *server) chatted(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if n := s.chatRefusal(whoOf(r)); n != nil {
			status := http.StatusForbidden
			if s.cfg.Chats == nil {
				status = http.StatusNotFound
			}
			writeJSON(w, status, n)
			return
		}
		next(w, r)
	}
}

func chatIn(w http.ResponseWriter, r *http.Request, v any) bool {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") || json.NewDecoder(http.MaxBytesReader(w, r.Body, chatBody)).Decode(v) != nil {
		writeJSON(w, http.StatusBadRequest, notice{"the request does not parse, or is over 256 KiB", "shorten it, or reload the page"})
		return false
	}
	return true
}

// chatFail answers with err: a refusal's why and step, and anything else in the log alone.
func (s *server) chatFail(w http.ResponseWriter, r *http.Request, err error) {
	var rf *refusal.Refusal
	switch {
	case errors.As(err, &rf):
		writeJSON(w, http.StatusConflict, noticeOf(err)) // it may hold what the agent said
	case errors.Is(err, context.DeadlineExceeded):
		writeJSON(w, http.StatusGatewayTimeout, notice{"the agent has not answered in time, and may still take this up", "watch the chat before you send it again"})
	default:
		s.cfg.Log.Printf("web: %s: %v", r.URL.Path, err)
		writeJSON(w, http.StatusBadGateway, notice{"the agent did not take it: " + redact.Shown(err.Error()), "see why in the munsu serve logs, then try again"})
	}
}

func (s *server) newChat(w http.ResponseWriter, r *http.Request) {
	var in struct{ Project, Harness string }
	if !chatIn(w, r, &in) {
		return
	}
	c, err := s.cfg.Chats.New(in.Project, in.Harness)
	if err != nil {
		s.chatFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": c.ID})
}

// chatAct is POST /ui/chats/{id}/{action}.
func (s *server) chatAct(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Text   string
		Steer  bool
		Dialog string
		Value  string
		// Option is the place of a select's choice, whose text the page may have got redacted.
		Option *int
		Yes    bool
		Cancel bool
		// Digest names the plan that Yes is for, and Why is the reason of a no.
		Digest, Why string
	}
	if !chatIn(w, r, &in) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), chatWait)
	defer cancel()
	id, m := r.PathValue("id"), s.cfg.Chats
	out := map[string]any{}
	var err error
	switch r.PathValue("action") {
	case "send":
		err = m.Send(ctx, id, in.Text, in.Steer)
	case "stop":
		out["queued"], err = m.Stop(ctx, id)
	case "answer":
		if in.Option != nil {
			st, _, _ := m.State(id)
			for _, d := range st.Dialogs {
				if d.ID == in.Dialog && *in.Option >= 0 && *in.Option < len(d.Options) {
					in.Value = d.Options[*in.Option]
				}
			}
		}
		err = m.Answer(id, in.Dialog, chat.Answer{Value: in.Value, Yes: in.Yes, Cancel: in.Cancel})
	case "plan":
		err = s.decidePlan(ctx, id, in.Digest, in.Yes, strings.TrimSpace(in.Why))
	case "close":
		out["resume"], err = m.Close(id)
	case "reopen":
		err = m.Reopen(id)
	default:
		writeJSON(w, http.StatusNotFound, notice{"munsu has no such action on a chat", "reload the page"})
		return
	}
	if err != nil {
		s.chatFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
