package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/chat"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/task"
)

const (
	// chatBody bounds a chat request: a message, which goes to the agent whole.
	chatBody = 256 << 10
	// chatWait bounds the agent's answer to a command, its start included.
	chatWait = 60 * time.Second
)

// chatted lets a chat's request on for p: the agent is the Human's own, with all his rights here, so
// whoever may not read conversations may not hold one either.
func (s *server) chatted(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if n := s.conversationRefusal(whoOf(r)); n != nil {
			writeJSON(w, http.StatusForbidden, n)
			return
		}
		if s.cfg.Chats == nil {
			writeJSON(w, http.StatusNotFound, notice{"this host of the workbench runs no chats", "open the workbench of munsu serve"})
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
		writeJSON(w, http.StatusConflict, notice{rf.Why, rf.Step})
	case errors.Is(err, context.DeadlineExceeded):
		writeJSON(w, http.StatusGatewayTimeout, notice{"the agent has not answered in time, and may still take this up", "watch the chat before you send it again"})
	default:
		s.cfg.Log.Printf("web: %s: %v", r.URL.Path, err)
		writeJSON(w, http.StatusBadGateway, notice{"the agent did not take it: " + task.Redacted(err.Error()), "see why in the munsu serve logs, then try again"})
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
		Yes    bool
		Cancel bool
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
		err = m.Answer(id, in.Dialog, chat.Answer{Value: in.Value, Yes: in.Yes, Cancel: in.Cancel})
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
