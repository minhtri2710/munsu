package cli

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

func (a *app) searchCmd() *cobra.Command {
	var q task.SearchQuery
	c := &cobra.Command{Use: "search <text>", Short: "Find text in live and stopped tasks", Args: args(1, 1), GroupID: "task",
		Long: "Find <text> in the briefs, mail, hand-ins, reviews, check results and journal of live tasks, by id, then of stopped ones, newest first. " +
			"A hit is a line that holds the text, case aside; accents count, and hits are not ranked. " +
			"With --conversations it also searches what agents said or showed: transcripts, which only tmux seats keep, a headless run's output, saved screens and last replies, exit notices of headless seats, and screen text quoted in a notice, with what follows it. " +
			"A reply handed in as a review or hand-in counts as task content. A transcript holds screen redraws, so a hit in one can repeat or be missed. " +
			"Secrets are redacted by pattern, which cannot find every one, and a redacted value is not matched. " +
			"A page reads a bounded amount and prints the command that goes on; a task that stops during such a search can show twice. " +
			"It reads only, and is the lead's alone.",
		Example: `munsu search "rate limit"
munsu search migrate --project app --kind review,handin
munsu search timeout --task fix.login --conversations`,
		RunE: func(c *cobra.Command, as []string) error {
			if err := a.leadOnly("search the tasks"); err != nil {
				return err
			}
			q := q
			q.Text = as[0]
			switch {
			case c.Flags().Changed("limit") && (q.Limit < 1 || q.Limit > task.SearchMax):
				return fmt.Errorf("--limit takes 1 to %d", task.SearchMax)
			case c.Flags().Changed("after") && q.After == "":
				return task.ErrSearchCursor
			}
			p, err := task.Search(c.Context(), a.e, q)
			if err != nil {
				return err
			}
			a.emit(p, func(w io.Writer) { a.renderSearch(w, q, p) })
			return nil
		}}
	f := c.Flags()
	f.StringVar(&q.Project, "project", "", "search only the tasks of this project")
	f.StringVar(&q.Task, "task", "", "search only the runs of this task id")
	f.StringSliceVar(&q.Kinds, "kind", nil, "search only these kinds: "+strings.Join(task.SearchKinds, ", "))
	f.BoolVar(&q.Conversations, "conversations", false, "also search what agents said or showed")
	f.IntVar(&q.Limit, "limit", 0, "the most hits of one page, up to "+strconv.Itoa(task.SearchMax)+" (default "+strconv.Itoa(task.SearchLimit)+")")
	f.StringVar(&q.After, "after", "", "go on from where a page of the same search ended")
	return c
}

// searchAgain is the command that reads the page after one of q that ended at next.
func searchAgain(q task.SearchQuery, next string) string {
	out := []string{"munsu", "search"}
	for _, f := range [][2]string{{"--project", q.Project}, {"--task", q.Task}, {"--kind", strings.Join(q.Kinds, ",")}} {
		if f[1] != "" {
			out = append(out, f[0], task.ShellArg(f[1]))
		}
	}
	if q.Conversations {
		out = append(out, "--conversations")
	}
	if q.Limit > 0 {
		out = append(out, "--limit", strconv.Itoa(q.Limit))
	}
	out = append(out, "--after", task.ShellArg(next))
	// After --, a text that starts with - is no flag.
	if strings.HasPrefix(q.Text, "-") {
		out = append(out, "--")
	}
	return strings.Join(append(out, task.ShellArg(q.Text)), " ")
}

func (a *app) renderSearch(w io.Writer, q task.SearchQuery, p task.SearchPage) {
	for _, h := range p.Hits {
		state := "stopped"
		if h.Live {
			state = "live"
		}
		parts := []string{state, h.Project, h.Kind, h.Seat}
		if !h.At.IsZero() {
			parts = append(parts, h.At.UTC().Format(time.RFC3339))
		}
		var head []string
		for _, s := range parts {
			if s != "" {
				head = append(head, esc.Line(s))
			}
		}
		fmt.Fprintf(w, "%s  %s\n", ui.Bold(esc.Line(h.Task)), ui.Dim(strings.Join(head, " · ")+"  run "+esc.Line(h.UUID)))
		fmt.Fprintln(w, "  "+esc.OneLine(h.Excerpt))
	}
	for _, n := range p.Notes {
		fmt.Fprintln(w, ui.Mark(ui.Warning, esc.Strip(n)))
	}
	switch {
	case p.Next == "" && len(p.Hits) == 0:
		fmt.Fprintln(w, "No hit.")
	case p.Next == "":
		fmt.Fprintln(w, ui.Dim("No more hits."))
	default:
		found := "More is left to search"
		if len(p.Hits) == 0 {
			found = "No hit so far, and more is left to search"
		}
		fmt.Fprintf(w, "%s; go on with:\n  %s\n", found, ui.Cmd(searchAgain(q, p.Next)))
	}
}
