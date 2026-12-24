package web

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

// conversationSetting is conversations.yaml, the home's one setting of who reads conversations.
type conversationSetting struct {
	PairedDevices bool `yaml:"paired_devices"`
}

// accessCache is the setting as last read, and the file it was read from. Every write of a
// device's stream asks it, so the file is read again only once it changed.
type accessCache struct {
	mu   sync.Mutex
	file os.FileInfo
	on   bool
}

// pairedMayRead is the setting; a file that is not there is off, and so is one that does not read.
func (s *server) pairedMayRead() bool {
	c := &s.access
	c.mu.Lock()
	defer c.mu.Unlock()
	path := s.cfg.Home.ConversationAccess()
	fi, err := os.Lstat(path)
	if err != nil {
		c.file = nil
		if !errors.Is(err, fs.ErrNotExist) {
			s.cfg.Log.Printf("web: %v", err)
		}
		return false
	}
	// A save replaces the file, so another one, size or time is another setting.
	if c.file != nil && os.SameFile(c.file, fi) && c.file.Size() == fi.Size() && c.file.ModTime().Equal(fi.ModTime()) {
		return c.on
	}
	var v conversationSetting
	if err := store.ReadYAML(path, 1<<10, &v); err != nil {
		c.file = nil
		s.cfg.Log.Printf("web: %v", err)
		return false
	}
	c.file, c.on = fi, v.PairedDevices
	return c.on
}

// conversationRefusal is the one policy of every surface that shows what an agent said or was
// told in its conversation, nil when p may read it. A paired device is a device wherever it
// connects from, and reads only while the setting allows devices; anyone else reads only from a
// loopback address.
func (s *server) conversationRefusal(p who) *notice {
	switch {
	case p.device == "" && p.loopback:
		return nil
	case p.device != "" && s.pairedMayRead():
		return nil
	case p.device != "":
		return &notice{"conversations are shown only on the machine that runs munsu", "there, turn on paired devices in the workbench's settings"}
	}
	return &notice{"conversations are shown only on the machine that runs munsu", "open the workbench there"}
}

func conversationEnv(home store.Home) task.Env { return task.Env{Home: home, Environ: os.Environ()} }

// conversation is GET /tasks/{id}/seats/{seat}/conversation: a page of the seat's conversation,
// the newest, or with before the one before that cursor.
func (s *server) conversation(w http.ResponseWriter, r *http.Request) {
	id, seat, ok := s.termPaths(w, r)
	if !ok {
		return
	}
	refused := func() bool {
		n := s.conversationRefusal(whoOf(r))
		if n != nil {
			writeJSON(w, http.StatusForbidden, n)
		}
		return n != nil
	}
	if refused() {
		return
	}
	q := r.URL.Query()
	page, err := s.talks.Page(r.Context(), conversationEnv(s.cfg.Home), id, seat, q.Get("uuid"), q.Get("before"))
	// The read may be slow, and the setting or the principal may have changed meanwhile.
	if refused() || !s.live(whoOf(r)) {
		return
	}
	if err != nil {
		status, o := s.classify(r, "Conversation", err)
		writeJSON(w, status, notice{o.Why, o.Step})
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// openConversation is the "conversation" channel of a workspace window: the seat's conversation
// for as long as the principal may read it, which is asked again at every write.
func (s *server) openConversation(_ context.Context, p who, c channel) (feed, *notice) {
	if n := s.conversationRefusal(p); n != nil {
		return feed{}, n
	}
	if task.ValidateID(c.Task) != nil || c.Seat == "" || strings.ContainsAny(c.Seat, "/ ") {
		return feed{}, &notice{"that is no seat", "choose an agent in the tree"}
	}
	return feed{
		allowed: func() bool { return s.conversationRefusal(p) == nil },
		lost:    notice{"paired devices no longer read conversations", "open the workbench on the machine that runs munsu"},
		run: func(ctx context.Context, send func(string, any) bool) {
			s.followConversation(ctx, c.Task, c.Seat, c.UUID, send)
		},
	}, nil
}

// followConversation sends the seat's conversation until ctx ends or send fails: "page", which
// replaces what was shown, on the first read and when the conversation moved, "items" with what
// was added or changed since, and "end" when it can no longer be read. It takes no authority of
// its own: the caller checks conversationRefusal before each write.
func (s *server) followConversation(ctx context.Context, id, seat, uuid string, send func(event string, data any) bool) {
	e := conversationEnv(s.cfg.Home)
	tick := time.NewTicker(2 * s.poll)
	defer tick.Stop()
	var shown task.ConversationPage
	stamp, first := "", true
	for {
		now, err := s.talks.Stamp(e, id, seat, uuid)
		var page task.ConversationPage
		changed := err == nil && (first || now != stamp)
		if changed {
			page, err = s.talks.Page(ctx, e, id, seat, uuid, "")
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			n := notice{"the conversation cannot be read", "see the munsu serve logs"}
			var rf *refusal.Refusal
			if errors.As(err, &rf) {
				n = notice{rf.Why, rf.Step}
			} else {
				s.cfg.Log.Printf("web: conversation %s/%s: %v", id, seat, err)
			}
			send("end", n)
			return
		}
		if changed {
			event, data := conversationChange(shown, page, first)
			if event != "" && !send(event, data) {
				return
			}
			shown, stamp, first = page, now, false
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

type conversationItems struct {
	Items []task.ConversationItem `json:"items"`
	Cards []task.ConversationCard `json:"cards"`
}

// conversationChange is the event that takes a reader of was to now, "" for none.
func conversationChange(was, now task.ConversationPage, first bool) (string, any) {
	// A page that no longer holds the last entry shown is of another branch, or far past it.
	held := was.Last == "" || slices.ContainsFunc(now.Items, func(i task.ConversationItem) bool { return strings.HasPrefix(i.ID, was.Last+".") })
	if first || was.Session != now.Session || !reflect.DeepEqual(was.Unavailable, now.Unavailable) || !held {
		return "page", now
	}
	d := conversationItems{Items: []task.ConversationItem{}, Cards: []task.ConversationCard{}}
	items := map[string]task.ConversationItem{}
	for _, i := range was.Items {
		items[i.ID] = i
	}
	for _, i := range now.Items {
		if old, ok := items[i.ID]; !ok || !reflect.DeepEqual(old, i) {
			d.Items = append(d.Items, i)
		}
	}
	for _, c := range now.Cards {
		if !slices.Contains(was.Cards, c) {
			d.Cards = append(d.Cards, c)
		}
	}
	if len(d.Items) == 0 && len(d.Cards) == 0 {
		return "", nil
	}
	return "items", d
}

type conversationAccess struct {
	PairedDevices bool `json:"paired_devices"`
	MayChange     bool `json:"may_change"`
}

// mayChangeAccess is a principal that is not a paired device, on a loopback address.
func mayChangeAccess(p who) bool { return p.device == "" && p.loopback }

func (s *server) getConversationAccess(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, conversationAccess{s.pairedMayRead(), mayChangeAccess(whoOf(r))})
}

// setConversationAccess is POST /ui/conversation/access with paired_devices 1 or 0.
func (s *server) setConversationAccess(w http.ResponseWriter, r *http.Request) {
	if !mayChangeAccess(whoOf(r)) {
		writeJSON(w, http.StatusForbidden, notice{"only the workbench on this machine's loopback address changes who reads conversations", "open the workbench on this machine"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<10)
	v := r.PostFormValue("paired_devices")
	if v != "0" && v != "1" {
		writeJSON(w, http.StatusBadRequest, notice{"the form does not say whether paired devices read conversations", "post paired_devices as 1 or 0"})
		return
	}
	if err := store.WriteYAML(s.cfg.Home.ConversationAccess(), conversationSetting{v == "1"}); err != nil {
		s.cfg.Log.Printf("web: %v", err)
		writeJSON(w, http.StatusInternalServerError, notice{"the setting was not saved", "see the munsu serve logs"})
		return
	}
	writeJSON(w, http.StatusOK, conversationAccess{v == "1", true})
}
