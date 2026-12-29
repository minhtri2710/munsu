package search

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// BenchmarkSearchWalk times a whole paged walk for a word that hits nowhere over 100 live tasks
// and 10,000 stopped records, each with a brief, a message, a hand-in, a verdict and a journal,
// without and with conversations, each live task holding a 2 MiB transcript of screen redraws.
// It reports the pages, their p95 and the walk's total.
func BenchmarkSearchWalk(b *testing.B) {
	h := newSearchHome(b)
	prose := func(what string, lines int) string {
		return strings.Repeat("The "+what+" says what was changed, why, and which checks ran on it.\n", lines)
	}
	journal := ""
	for i := range 50 {
		journal += fmt.Sprintf("{\"seq\":%d,\"time\":\"2026-01-02T03:04:05Z\",\"kind\":\"round.opened\",\"detail\":\"synthetic\"}\n", i+1)
	}
	files := map[string]string{
		"brief.md":                   prose("brief", 30),
		"seats/lead/inbox/" + mailID: "from: soldier-1\nto: lead\n\n" + prose("message", 10),
		"seats/soldier-1/files/" + handinID + ".md":     prose("hand-in", 30),
		"seats/reviewer-1.r1/files/" + handinID + ".md": "PASS\n" + prose("review", 20),
		"seats/reviewer-1.r1/verdict":                   "PASS " + handinID + "\n",
		"events.jsonl":                                  journal,
	}
	redraw := "\x1b[2K\x1b[1;32m> \x1b[0mrunning go test ./... \x1b[38;5;244m(esc to interrupt)\x1b[0m\r"
	line := strings.Repeat(redraw, 4) + "\nok  \tgithub.com/example/app/internal/thing\t1.234s\n"
	transcript := strings.Repeat(line, 2<<20/len(line))
	for i := range 10_000 {
		id := fmt.Sprintf("old.%d", i)
		name := taskdir.RecordName(id, int64(1_700_000_000-i))
		if i == 0 {
			noErr(b, task.IndexDone(h.e, name))
		} else {
			h.put(h.e.Home.Done(".by-id", id), map[string]string{name: ""})
		}
		d := taskdir.Dir(h.e.Home.Done(name))
		noErr(b, errors.Join(os.MkdirAll(string(d), 0o700), store.WriteYAML(d.TaskYAML(), task.Task{ID: id, UUID: searchUUID(i), Project: "app", Host: "tmux"})))
		h.put(string(d), files)
	}
	for i := range 100 {
		d := h.run(fmt.Sprintf("live.%d", i), 20_000+i, files)
		h.put(d, map[string]string{"seats/soldier-1/transcript": transcript})
	}
	for _, c := range []struct {
		name string
		q    Query
	}{
		{"nowhere", Query{Text: "nowhere-word"}},
		{"nowhere-conversations", Query{Text: "nowhere-word", Conversations: true}},
	} {
		b.Run(c.name, func(b *testing.B) {
			var pages []time.Duration
			var total time.Duration
			for b.Loop() {
				pages, total = nil, 0
				for q := c.q; ; {
					t0 := time.Now()
					p, err := Find(context.Background(), h.e, q)
					d := time.Since(t0)
					noErr(b, err)
					pages, total = append(pages, d), total+d
					if q.After = p.Next; q.After == "" {
						break
					}
				}
			}
			slices.Sort(pages)
			b.ReportMetric(float64(len(pages)), "pages")
			b.ReportMetric(float64(pages[min(len(pages)-1, len(pages)*95/100)].Microseconds())/1000, "p95-ms/page")
			b.ReportMetric(float64(pages[len(pages)-1].Microseconds())/1000, "max-ms/page")
			b.ReportMetric(total.Seconds(), "total-s")
		})
	}
}
