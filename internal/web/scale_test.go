package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/api"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"go.yaml.in/yaml/v3"
)

// scaleHome is a synthetic home of live tasks, each with a headless writer that spent and a pane
// reader, and stopped records, each with a brief, a message, a hand-in, a verdict and a journal
// of events: no process, pane or agent runs. It writes each file whole, as the records' own writers would leave them, without a sync apiece.
func scaleHome(b *testing.B, live, stopped, events int) store.Home {
	b.Helper()
	h := store.Home{Root: b.TempDir()}
	ly := []byte("name: scale\nroles:\n  soldier: {count: 1, access: write, hand_in: true, prompt: soldier.md, headless: true}\n  reviewer: {count: 1, access: read, prompt: reviewer.md}\nlimits: {max_cost_usd: 5}\n")
	at := time.Now().Add(-time.Hour)
	u := taskdir.Usage{InputTokens: 1000, OutputTokens: 200, CostUSD: 0.05, Runs: 1}
	seats := map[string][]byte{}
	for name, st := range map[string]taskdir.Seat{"soldier-1": {Role: "soldier", Harness: "claude", Gen: 1, Collected: 1, Usage: &u}, "reviewer-1.r1": {Role: "reviewer", Harness: "codex", Gen: 1}} {
		data, err := yaml.Marshal(st)
		noErr(b, err)
		seats[name] = data
	}
	var journal bytes.Buffer
	for i := range events {
		ev := taskdir.Event{Seq: int64(i + 1), Kind: taskdir.EventKinds[i%len(taskdir.EventKinds)], Time: at.Add(time.Duration(i) * time.Second).UTC(), Seat: "soldier-1", Detail: "synthetic"}
		if i == events-1 {
			ev = taskdir.Event{Seq: ev.Seq, Kind: taskdir.EventHeadlessCompleted, Time: ev.Time, Seat: "soldier-1", Gen: 1, Harness: "claude", Usage: &u}
		}
		line, err := json.Marshal(ev)
		noErr(b, err)
		journal.Write(append(line, '\n'))
	}
	prose := func(what string, lines int) []byte {
		return []byte(strings.Repeat("The "+what+" says what was changed, why, and which checks ran on it.\n", lines))
	}
	const req = "22222222-2222-4222-8222-222222222222"
	texts := map[string][]byte{
		"brief.md": prose("brief", 30),
		"seats/lead/inbox/11111111-1111-4111-8111-111111111111": append([]byte("from: soldier-1\nto: lead\n\n"), prose("message", 10)...),
		"seats/soldier-1/files/" + req + ".md":                  prose("hand-in", 30),
		"seats/reviewer-1.r1/files/" + req + ".md":              append([]byte("PASS\n"), prose("review", 20)...),
		"seats/reviewer-1.r1/verdict":                           []byte("PASS " + req + "\n"),
	}
	mk := func(dir, id, uuid string) {
		d := taskdir.Dir(dir)
		ty, err := yaml.Marshal(task.Task{ID: id, UUID: uuid, Project: "p" + strconv.Itoa(len(uuid)%5), Host: "tmux"})
		noErr(b, err)
		noErr(b, os.MkdirAll(dir, 0o700))
		noErr(b, errors.Join(os.WriteFile(d.TaskYAML(), ty, 0o600), os.WriteFile(d.LayoutYAML(), ly, 0o600), os.WriteFile(d.Events(), journal.Bytes(), 0o600)))
		for name, data := range seats {
			noErr(b, os.MkdirAll(string(d.Seat(name)), 0o700))
			noErr(b, os.WriteFile(d.Seat(name).SeatYAML(), data, 0o600))
		}
		for name, data := range texts {
			p := filepath.Join(dir, name)
			noErr(b, errors.Join(os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, data, 0o600)))
		}
	}
	// The first record is listed as a stop lists it; the rest are listed as a settled stop leaves
	// them, in .by-id alone, without the fsyncs of each stop.
	e := task.Env{Home: h}
	for i := range stopped {
		id := fmt.Sprintf("old.%d", i)
		name := fmt.Sprintf("%s.%d", id, at.Unix()-int64(i))
		if i == 0 {
			noErr(b, task.IndexDone(e, name))
		} else {
			byID := filepath.Join(h.Done(), ".by-id", id)
			noErr(b, errors.Join(os.MkdirAll(byID, 0o700), os.WriteFile(filepath.Join(byID, name), nil, 0o600)))
		}
		mk(h.Done(name), id, fmt.Sprintf("u-old-%d", i))
	}
	for i := range live {
		mk(h.Tasks(fmt.Sprintf("live.%d", i)), fmt.Sprintf("live.%d", i), fmt.Sprintf("u-live-%d", i))
	}
	noErr(b, os.WriteFile(h.Config(), []byte("projects:\n  p0: {path: /tmp}\n"), 0o600))
	return h
}

// apiToken is what scaleServer's API asks for.
const apiToken = "operator-token-0123456789abcdef0123"

// scaleServer serves the workbench and the API over h, its hosts reporting every pane gone: the reads a board refresh makes, with no pane to ask.
func scaleServer(b *testing.B, h store.Home) *httptest.Server {
	lg := log.New(io.Discard, "", 0)
	load := func() (task.Env, error) {
		c, err := config.Load(h)
		return task.Env{Home: h, Config: c, Sys: task.OS(), Host: func(string) (pane.Host, error) { return goneHost{}, nil }}, err
	}
	wb, err := New(Config{Home: h, Load: load, Log: lg, Events: api.EventsHandler(h, lg), Activity: api.ActivityHandler(h, lg)})
	noErr(b, err)
	// As munsu serve mounts them: the API under /v1/, the workbench beside it.
	mux := http.NewServeMux()
	mux.Handle("/v1/", api.Handler(h, api.NewCreds(api.Keys{Token: apiToken}), load, lg))
	mux.Handle("/", wb)
	srv := httptest.NewServer(mux)
	b.Cleanup(srv.Close)
	return srv
}

type goneHost struct{ pane.Host }

func (goneHost) Alive(pane.Addr, proc.Ident) proc.State { return proc.Dead }
func (goneHost) Can() pane.Caps                         { return pane.Caps{} }

// BenchmarkScale times the pages a workbench serves over 100 live tasks and 10,000 stopped
// records, each with a 50-event journal, as a browser asks for them, and reports their p95 and
// size: the workspace's tree and its overview, both with the newest stopped runs, the activity and cost pages,
// an older activity page, a search page that fills at once and one with no hit, and 50 followers that each reconnect from a cursor and read one tick.
func BenchmarkScale(b *testing.B) {
	h := scaleHome(b, 100, 10_000, 50)
	srv := scaleServer(b, h)
	get := func(b *testing.B, path string, hdr map[string]string) (int, []byte) {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+apiToken)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		noErr(b, err)
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		noErr(b, err)
		if res.StatusCode != http.StatusOK {
			b.Fatalf("%s: %d %s", path, res.StatusCode, body)
		}
		return res.StatusCode, body
	}
	_, body := get(b, "/v1/activity?limit=50", nil)
	var page task.ActivityPage
	noErr(b, json.Unmarshal(body, &page))
	if page.Before == "" {
		b.Fatal("no older page")
	}
	for _, c := range []struct {
		name, path string
		hdr        map[string]string
	}{
		{"tree", "/ui/tree", nil},
		{"overview", "/", nil},
		{"activity", "/activity", nil},
		{"activity-older", "/activity?before=" + url.QueryEscape(page.Before), nil},
		{"activity-api", "/v1/activity?limit=200", nil},
		{"cost", "/cost", nil},
		{"cost-7d-by-harness", "/v1/cost?window=7d&by=harness", nil},
		{"search-early", "/search?q=synthetic", nil},
		{"search-nowhere", "/search?q=nowhere-word", nil},
	} {
		b.Run(c.name, func(b *testing.B) {
			var took []time.Duration
			var n int
			for b.Loop() {
				t0 := time.Now()
				_, body := get(b, c.path, c.hdr)
				took = append(took, time.Since(t0))
				n = len(body)
			}
			b.ReportMetric(float64(p95(took).Microseconds())/1000, "p95-ms")
			b.ReportMetric(float64(n), "resp-bytes")
		})
	}
	b.Run("follow-50-reconnects", func(b *testing.B) {
		e := task.Env{Home: h}
		var took []time.Duration
		for b.Loop() {
			var wg sync.WaitGroup
			var mu sync.Mutex
			for range 50 {
				wg.Go(func() {
					t0 := time.Now()
					fw, _, err := task.Follow(e, task.ActivityFilter{}, page.After, time.Now())
					if err == nil {
						_, _, _, err = fw.Next(time.Now(), 1000)
					}
					d := time.Since(t0)
					mu.Lock()
					defer mu.Unlock()
					noErr(b, err)
					took = append(took, d)
				})
			}
			wg.Wait()
		}
		b.ReportMetric(float64(p95(took).Microseconds())/1000, "p95-ms/reconnect")
	})
}

func p95(d []time.Duration) time.Duration {
	if len(d) == 0 {
		return 0
	}
	s := slices.Clone(d)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[min(len(s)-1, len(s)*95/100)]
}
