package web

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime/debug"
	"sync"
	"time"
)

// A browser opens about six connections to one HTTP/1.1 origin, so a workspace window holds one
// event stream, GET /ui/events, which carries the tree and every live view its panes show. The
// window names those views, its channels, with POST /ui/events/{conn}.
const (
	// hubWindows is how many windows one principal may stream to, and hubConns how many all may.
	hubWindows = 8
	hubConns   = 64
	// hubChannels is how many live views one window may run, those still closing included; the
	// workspace has four panes.
	hubChannels = 12
	// hubWrite is how long one write may take before a reader that stalled is dropped.
	hubWrite     = 10 * time.Second
	hubKeepAlive = 15 * time.Second
	// hubClose is how long a channel waits for the window's last view of its seat to clean up.
	hubClose = 5 * time.Second
	hubBody  = 64 << 10
)

// channel is one live view of a window: Key is the window's name for it, Kind the opener that
// serves it, and the rest what it shows.
type channel struct {
	Key  string `json:"key"`
	Kind string `json:"kind"`
	Task string `json:"task"`
	Seat string `json:"seat"`
	UUID string `json:"uuid"`
	Gen  int    `json:"gen"`
	// Query is the filters and the cursor of a view that takes them.
	Query string `json:"query"`
}

// feed is an open channel. run sends the channel's events until it is finished or ctx ends, and
// cleans up before it returns; its first event is a full state, since a window that reconnects
// opens its channels again. send blocks until the window's writer takes the event and is false
// once the channel is over. allowed, when set, is asked again at each write and each tick; once
// it is false the channel ends and the window is told lost.
type feed struct {
	allowed func() bool
	lost    notice
	run     func(ctx context.Context, send func(event string, data any) bool)
}

// opener checks c for principal p and opens it, or says why not. It runs in the channel's own
// goroutine, after the channels of the same seat that the window closed have finished.
type opener func(ctx context.Context, p who, c channel) (feed, *notice)

type hub struct {
	mu    sync.Mutex
	conns map[string]*conn
}

// conn is one window's stream. over is set when it ends, after which no channel opens.
type conn struct {
	id  string
	p   who
	ctx context.Context
	out chan frame
	// wait is hubClose, but in a test.
	wait time.Duration

	mu      sync.Mutex
	rev     int
	over    bool
	open    map[string]*running
	closing map[*running]bool
	wg      sync.WaitGroup
}

type running struct {
	channel
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	// allowed and lost are the feed's, set under conn.mu once it is open.
	allowed func() bool
	lost    notice
	// spare is a channel over the cap, which only says so.
	spare bool
}

func (r *running) runs() bool {
	select {
	case <-r.done:
		return false
	default:
		return !r.spare
	}
}

// frame is an event on its way to the writer: ch is nil for the window's own events. took says
// whether it was written.
type frame struct {
	ch    *running
	event string
	data  []byte
	took  chan bool
}

// add registers a stream of principal p, or refuses one too many.
func (h *hub) add(ctx context.Context, p who) (*conn, *notice) {
	h.mu.Lock()
	defer h.mu.Unlock()
	mine := 0
	for _, c := range h.conns {
		if c.p == p {
			mine++
		}
	}
	if mine >= hubWindows || len(h.conns) >= hubConns {
		return nil, &notice{Why: fmt.Sprintf("%d workspace windows are already live", max(mine, 1)), Step: "close one, then reload this window"}
	}
	c := &conn{id: rand.Text(), p: p, ctx: ctx, out: make(chan frame), wait: hubClose, open: map[string]*running{}, closing: map[*running]bool{}}
	h.conns[c.id] = c
	return c, nil
}

func (h *hub) drop(c *conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.conns, c.id)
}

// of is conn id when principal p opened it.
func (h *hub) of(id string, p who) *conn {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c := h.conns[id]; c != nil && c.p == p {
		return c
	}
	return nil
}

// push hands an event to the writer and reports whether it was written.
func (c *conn) push(ctx context.Context, ch *running, event string, data any) bool {
	b, err := json.Marshal(data)
	if err != nil {
		return false
	}
	f := frame{ch, event, b, make(chan bool, 1)}
	select {
	case c.out <- f:
	case <-ctx.Done():
		return false
	}
	select {
	case ok := <-f.took:
		return ok
	case <-c.ctx.Done():
		return false
	}
}

// set makes want the window's channels: one it already has with the same identity is left alone,
// so its view and its typing hold stay, and the others end or open. A rev no higher than the
// last is a late post and changes nothing.
func (c *conn) set(rev int, want []channel, open func(channel) opener) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.over || rev <= c.rev {
		return false
	}
	c.rev = rev
	keep := map[string]channel{}
	for _, ch := range want {
		keep[ch.Key] = ch
	}
	for key, r := range c.open {
		if keep[key] != r.channel {
			r.cancel()
			if r.runs() {
				c.closing[r] = true
			}
			delete(c.open, key)
		}
	}
	n := 0
	for _, r := range c.open {
		if r.runs() {
			n++
		}
	}
	for _, ch := range want {
		if c.open[ch.Key] != nil {
			continue
		}
		r := &running{channel: ch, done: make(chan struct{})}
		r.ctx, r.cancel = context.WithCancel(c.ctx)
		c.open[ch.Key] = r
		full := n+len(c.closing) >= hubChannels
		var after []*running
		for old := range c.closing {
			if full || old.Task == ch.Task && old.Seat == ch.Seat {
				after = append(after, old)
			}
		}
		op := open(ch)
		if n++; n > hubChannels {
			n--
			r.spare, after = true, nil
			op = refuse(notice{Why: fmt.Sprintf("this window already shows %d live views", hubChannels), Step: "close one of its panes"})
		}
		c.wg.Go(func() { c.serve(r, after, op) })
	}
	return true
}

func refuse(n notice) opener {
	return func(context.Context, who, channel) (feed, *notice) { return feed{}, &n }
}

// serve runs channel r. One that finishes by itself keeps its key, so the window's next post
// does not open it again.
func (c *conn) serve(r *running, after []*running, open opener) {
	defer func() {
		r.cancel()
		c.mu.Lock()
		delete(c.closing, r)
		close(r.done)
		c.mu.Unlock()
	}()
	late := time.NewTimer(c.wait)
	defer late.Stop()
	for _, old := range after {
		select {
		case <-old.done:
		case <-late.C:
			c.push(r.ctx, r, "refused", notice{Why: "a view this one replaces has not closed yet", Step: "open it again in a moment"})
			return
		case <-r.ctx.Done():
			return
		}
	}
	f, no := open(r.ctx, c.p, r.channel)
	if no != nil {
		c.push(r.ctx, r, "refused", *no)
		return
	}
	c.mu.Lock()
	r.allowed, r.lost = f.allowed, f.lost
	c.mu.Unlock()
	f.run(r.ctx, func(event string, data any) bool { return c.push(r.ctx, r, event, data) })
}

// current reports whether r may still be written: it is the window's channel of its key, and
// what it shows is allowed. revoked is the notice of one that is not allowed any more.
func (c *conn) current(r *running) (ok bool, revoked *notice) {
	c.mu.Lock()
	ok = c.open[r.Key] == r && r.ctx.Err() == nil
	allowed, lost := r.allowed, r.lost
	c.mu.Unlock()
	if ok && allowed != nil && !allowed() {
		r.cancel()
		return false, &lost
	}
	return ok, nil
}

// end stops every channel and waits until each cleaned up.
func (c *conn) end() {
	c.mu.Lock()
	c.over = true
	for _, r := range c.open {
		r.cancel()
	}
	c.mu.Unlock()
	c.wg.Wait()
}

// events is a window's stream. Its first event, conn, names it for POST /ui/events/{conn}; tree
// is the whole tree, at once and on change; ch is a channel's event under its key; end says why
// the stream is over, signedOut when the principal is no longer admitted.
func (s *server) events(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	rc := http.NewResponseController(w)
	defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
	quiet := time.Now()
	raw := func(b string) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(hubWrite))
		quiet = time.Now()
		_, err := fmt.Fprint(w, b)
		return err == nil && rc.Flush() == nil
	}
	write := func(event string, data any) bool {
		b, err := json.Marshal(data)
		return err == nil && raw("event: "+event+"\ndata: "+string(b)+"\n\n")
	}
	type ended struct {
		notice
		SignedOut bool `json:"signedOut,omitempty"`
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	p := whoOf(r)
	c, no := s.hub.add(ctx, p)
	if no != nil {
		write("end", ended{notice: *no})
		return
	}
	// A view that is slow to clean up holds its own goroutine here, not the window's place.
	defer c.end()
	defer s.hub.drop(c)
	defer cancel()
	if !write("conn", map[string]string{"conn": c.id, "principal": s.marker(p)}) {
		return
	}
	c.wg.Go(func() { s.guard("tree", func() { s.follow(ctx, c) }) })

	type said struct {
		Key   string          `json:"key"`
		Event string          `json:"event"`
		Data  json.RawMessage `json:"data"`
	}
	tell := func(ch *running, n notice) bool {
		return write("ch", map[string]any{"key": ch.Key, "event": "refused", "data": n})
	}
	tick := time.NewTicker(s.poll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case f := <-c.out:
			if !s.live(p) {
				write("end", ended{notice{Why: "the sign-in ended", Step: "pair this device again"}, true})
				return
			}
			if f.ch == nil {
				ok := raw("event: " + f.event + "\ndata: " + string(f.data) + "\n\n")
				f.took <- ok
				if !ok {
					return
				}
				continue
			}
			ok, revoked := c.current(f.ch)
			wrote := true
			if ok {
				wrote = write("ch", said{f.ch.Key, f.event, f.data})
			} else if revoked != nil {
				wrote = tell(f.ch, *revoked)
			}
			f.took <- ok && wrote
			if !wrote {
				return
			}
		case <-tick.C:
			if !s.live(p) {
				write("end", ended{notice{Why: "the sign-in ended", Step: "pair this device again"}, true})
				return
			}
			c.mu.Lock()
			open := make([]*running, 0, len(c.open))
			for _, ch := range c.open {
				open = append(open, ch)
			}
			c.mu.Unlock()
			for _, ch := range open {
				if _, revoked := c.current(ch); revoked != nil && !tell(ch, *revoked) {
					return
				}
			}
			if time.Since(quiet) >= hubKeepAlive && !raw(": keep-alive\n\n") {
				return
			}
		}
	}
}

// guard runs f, a stream's own goroutine, so a fault in one view does not end serve.
func (s *server) guard(what string, f func()) {
	defer func() {
		if v := recover(); v != nil {
			s.cfg.Log.Printf("web: %s stream: panic: %v\n%s", what, v, debug.Stack())
		}
	}()
	f()
}

// setChannels takes the channels a window shows now. The stream is its opener's alone: any other
// principal's post, or one for a stream that ended, is refused and opens nothing.
func (s *server) setChannels(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Rev      int       `json:"rev"`
		Channels []channel `json:"channels"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, hubBody)
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, bad("the channel list did not parse", "reload the page"))
		return
	}
	c := s.hub.of(r.PathValue("conn"), whoOf(r))
	if c == nil {
		writeJSON(w, http.StatusNotFound, outcome{Kind: kindRefused, Title: "Refused", Why: "this window's stream has ended", Step: "it opens a new one by itself; else reload the page"})
		return
	}
	if !c.set(in.Rev, in.Channels, s.opener) {
		writeJSON(w, http.StatusConflict, outcome{Kind: kindRefused, Title: "Refused", Why: "a newer channel list is already in force", Step: "nothing to do"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// opener is the opener of ch's kind, kept from ending serve when it panics.
func (s *server) opener(ch channel) opener {
	open, ok := s.channels[ch.Kind]
	if !ok {
		return refuse(notice{Why: "munsu serve has no live view of kind " + ch.Kind, Step: "reload the page"})
	}
	fault := notice{Why: "this view hit an error; see the munsu serve logs", Step: "open it again"}
	return func(ctx context.Context, p who, c channel) (f feed, no *notice) {
		no = &fault
		s.guard(c.Kind, func() { f, no = open(ctx, p, c) })
		if no != nil {
			return feed{}, no
		}
		run := f.run
		f.run = func(ctx context.Context, send func(string, any) bool) {
			fine := false
			s.guard(c.Kind, func() { run(ctx, send); fine = true })
			if !fine {
				send("refused", fault)
			}
		}
		return f, nil
	}
}
