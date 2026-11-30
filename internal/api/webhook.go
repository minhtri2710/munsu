package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

type event struct {
	Version int       `json:"version"`
	ID      string    `json:"id"`
	Type    string    `json:"type"`
	Time    time.Time `json:"time"`
	Subject string    `json:"subject"`
	Data    any       `json:"data"`
}

func taskEvent(kind string, t taskView, now time.Time) event {
	return event{Version: 1, ID: t.UUID + ":" + kind, Type: kind, Time: now.UTC(), Subject: "task/" + t.UUID, Data: t}
}

// racy is how old a file's ctime must be before its stat is remembered: two writes inside the
// same filesystem timestamp tick can share a Stamp, matching watch/memo.go.
const racy = 2 * time.Second

type observer struct {
	env      task.Env
	clock    func() time.Time
	live     map[string]bool // by UUID, since an id can be reused
	archived map[string]bool // by record name
	queued   map[string]bool // by UUID; value is whether dispatch failed
	// read is the task.yaml, by tasks/ name, and queue the queue.yaml, a poll last acted on;
	// a poll parses again only a file whose stat differs or was not yet settled.
	read  map[string]store.Stamp
	queue store.Stamp
}

// loaded is a task a poll parsed and the stat of the task.yaml it parsed.
type loaded struct {
	t       *task.Task
	stamp   store.Stamp
	settled bool
}

func settled(at store.Stamp, now time.Time) bool {
	return at != (store.Stamp{}) && now.Sub(at.Ctime()) >= racy
}

func unchanged(was, is store.Stamp) bool {
	return was != (store.Stamp{}) && was == is
}

func baseline(home store.Home, clock func() time.Time) (*observer, error) {
	o := &observer{env: task.Env{Home: home}, clock: clock, live: map[string]bool{}, archived: map[string]bool{}, queued: map[string]bool{}, read: map[string]store.Stamp{}}
	ls, err := o.scan()
	if err != nil {
		return nil, err
	}
	for _, l := range ls {
		if l.t.UUID != "" {
			o.live[l.t.UUID] = true
		}
		if l.settled {
			o.read[l.t.ID] = l.stamp
		}
	}
	records, err := archived(home)
	for _, rec := range records {
		o.archived[rec] = true
	}
	if err != nil {
		return nil, err
	}
	return o, o.pollQueue(time.Time{}, nil)
}

func archived(home store.Home) ([]string, error) {
	ents, err := os.ReadDir(home.Done())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var names []string
	for _, ent := range ents {
		if _, _, ok := taskdir.ParseRecord(ent.Name()); ok && ent.IsDir() {
			names = append(names, ent.Name())
		}
	}
	return names, err
}

// scan is task.Scan of the tasks whose task.yaml changed since the poll that last acted on it,
// and drops from o.read the names that are gone.
func (o *observer) scan() ([]loaded, error) {
	ents, err := os.ReadDir(o.env.Home.Tasks())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var ls []loaded
	read := map[string]store.Stamp{}
	for _, d := range ents {
		name := d.Name()
		if !task.IsTask(o.env.Home, name) {
			continue
		}
		now := o.clock()
		fi, serr := os.Stat(taskdir.Dir(o.env.Home.Tasks(name)).TaskYAML())
		if serr == nil {
			at := store.StampOf(fi)
			if unchanged(o.read[name], at) {
				read[name] = at
				continue
			}
			if t, lerr := task.Load(o.env, name); lerr == nil {
				ls = append(ls, loaded{t, at, settled(at, now)})
			}
		}
	}
	if err == nil {
		o.read = read
	}
	return ls, err
}

func (o *observer) poll(now time.Time, emit func(event)) error {
	return errors.Join(o.pollQueue(now, emit), o.pollTasks(now, emit))
}

func (o *observer) pollQueue(now time.Time, emit func(event)) error {
	t0 := o.clock()
	var at store.Stamp
	if fi, err := os.Stat(o.env.Home.Queue()); err == nil {
		at = store.StampOf(fi)
	}
	if unchanged(o.queue, at) {
		return nil
	}
	records, err := task.QueueRecords(o.env.Home)
	if err != nil {
		return err
	}
	if settled(at, t0) {
		o.queue = at
	} else {
		o.queue = store.Stamp{}
	}
	present := make(map[string]bool, len(records))
	for _, k := range records {
		if k.UUID == "" {
			continue
		}
		present[k.UUID] = k.Failed
		if emit == nil {
			continue
		}
		failed, seen := o.queued[k.UUID]
		v := taskView{ID: k.ID, UUID: k.UUID, Project: k.Project, Layout: k.Layout, Host: k.Host, State: "queued"}
		if !seen {
			emit(taskEvent("task.queued", v, now))
		}
		if k.Failed && !failed {
			v.State = "failed"
			emit(taskEvent("task.queue_failed", v, now))
		}
	}
	o.queued = present
	return nil
}

func (o *observer) pollTasks(now time.Time, emit func(event)) error {
	ls, err := o.scan()
	if err != nil {
		return err
	}
	// Scan archives after live tasks so a start and stop between polls also yields both events.
	records, err := archived(o.env.Home)
	if err != nil {
		return err
	}
	present := make(map[string]bool, len(records))
	stopped := make(map[string]bool)
	for _, name := range records {
		if o.archived[name] {
			present[name] = true
			continue
		}
		t, err := task.LoadRecord(o.env, name)
		if err != nil || t.UUID == "" {
			continue
		}
		present[name], stopped[t.UUID] = true, true
		if !o.live[t.UUID] {
			emit(taskEvent("task.started", view(t, "live"), now))
		}
		emit(taskEvent("task.stopped", view(t, "stopped"), now))
		delete(o.live, t.UUID)
	}
	o.archived = present
	for _, l := range ls {
		t := l.t
		if t.UUID == "" || o.live[t.UUID] || stopped[t.UUID] {
			if l.settled {
				o.read[t.ID] = l.stamp
			}
			continue
		}
		// A start can write task.yaml and roll it back while holding the task lock, so a task
		// not yet read under the lock is read again the next poll.
		lk, err := store.TryLockTasks(o.env.Home, []string{t.ID})
		if err != nil {
			continue
		}
		current, err := task.Load(o.env, t.ID)
		lk.Unlock()
		if err == nil && t.UUID == current.UUID {
			o.live[t.UUID] = true
			if l.settled {
				o.read[t.ID] = l.stamp
			}
			emit(taskEvent("task.started", view(current, "live"), now))
		}
	}
	return nil
}

type Webhooks struct {
	ob     *observer
	urls   []string
	creds  *Creds
	client *http.Client
	log    *log.Logger
}

func ValidateWebhook(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return errors.New("use an absolute webhook URL without userinfo or a fragment")
	}
	ip, _ := netip.ParseAddr(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && ip.IsLoopback()) {
		return errors.New("use HTTPS, or HTTP on a literal loopback address")
	}
	return nil
}

func NewWebhooks(home store.Home, urls []string, creds *Creds, log *log.Logger) (*Webhooks, error) {
	ob, err := baseline(home, time.Now)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &Webhooks{ob: ob, urls: urls, creds: creds, log: log, client: &http.Client{
		Transport: transport, Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (h *Webhooks) Run(ctx context.Context) {
	var workers sync.WaitGroup
	defer h.client.CloseIdleConnections()
	defer workers.Wait()

	queues := make([]chan delivery, len(h.urls))
	for i, endpoint := range h.urls {
		q := make(chan delivery, 64)
		queues[i] = q
		workers.Go(func() {
			for ctx.Err() == nil {
				select {
				case <-ctx.Done():
					return
				case d := <-q:
					if err := h.deliver(ctx, endpoint, d.body); err != nil && ctx.Err() == nil {
						h.log.Printf("webhook %d: event %s: %v", i+1, d.id, err)
					}
				}
			}
		})
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if err := h.ob.poll(now, func(e event) {
				body, err := json.Marshal(e)
				if err != nil {
					h.log.Printf("encode event %s: %v", e.ID, err)
					return
				}
				for i, q := range queues {
					select {
					case q <- delivery{e.ID, body}:
					default:
						h.log.Printf("webhook %d: dropped event %s: delivery queue is full", i+1, e.ID)
					}
				}
			}); err != nil {
				h.log.Printf("observe task lifecycle: %v", err)
			}
		}
	}
}

type delivery struct {
	id   string
	body []byte
}

func (h *Webhooks) deliver(ctx context.Context, url string, body []byte) error {
	var err error
	for _, delay := range []time.Duration{0, time.Second, 2 * time.Second} {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		var retry bool
		retry, err = h.post(ctx, url, body)
		if !retry {
			break
		}
	}
	return err
}

func (h *Webhooks) post(ctx context.Context, url string, body []byte) (retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return false, errors.New("cannot build HTTP request")
	}
	stamp := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(h.creds.Load().Secret))
	mac.Write([]byte(stamp + "."))
	mac.Write(body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Munsu-Timestamp", stamp)
	req.Header.Set("X-Munsu-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	res, err := h.client.Do(req)
	if err != nil {
		// A url.Error can include receiver credentials in its URL.
		return true, errors.New("HTTP request failed")
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4<<10))
	res.Body.Close()
	if code := res.StatusCode; code < 200 || code >= 300 {
		return code == 429 || code >= 500, fmt.Errorf("HTTP %d", code)
	}
	return false, nil
}
