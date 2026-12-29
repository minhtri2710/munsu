package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/mcp"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/spf13/cobra"
)

func (a *app) mcpCmd() *cobra.Command {
	c := &cobra.Command{Use: "mcp", Short: "Serve munsu's tools to an MCP client", GroupID: "admin",
		Example: `munsu mcp serve`}
	var id, seat string
	serve := &cobra.Command{Use: "serve", Short: "Serve the tools of this seat's role, or the lead's, over MCP on stdio", Args: args(0, 0),
		Long: "Serve the tools of this seat's role over the Model Context Protocol on stdin and stdout until stdin ends. A writer seat gets " + mcp.Inbox + ", " + mcp.Send + ", " + mcp.Done + ", " + mcp.Status + ", " + mcp.ExchangeOpen + " and " + mcp.ExchangeReply +
			"; a reader seat, which gives its verdict with " + mcp.Done + ", gets the same without " + mcp.ExchangeOpen + ", and a seat that neither writes nor reads gets neither of the two; the lead, outside a seat, gets " + mcp.Ls + ", " + mcp.Inbox + ", " + mcp.Send + ", " + mcp.Review + ", " + mcp.Dismiss + ", " + mcp.ExchangeOpen + " and " + mcp.ExchangeTrace +
			". A tool outside the role is neither listed nor callable. The seat is MUNSU_TASK and MUNSU_SEAT; outside a seat, --task and --seat bind one.",
		Example: `# in an MCP client's config, run from a seat's pane or the lead's
munsu mcp serve
# the tools of one seat, from outside it
munsu mcp serve --task fix.login --seat reviewer-1.r1`,
		Annotations: opens(openWarn),
		RunE: func(c *cobra.Command, _ []string) error {
			role, err := a.mcpRole(id, seat)
			if err != nil {
				return err
			}
			s, err := mcp.New(role, version(buildVersion, buildCommit), a.mcpTools(role))
			if err != nil {
				return err
			}
			return s.Serve(c.Context(), a.in, a.out)
		}}
	serve.Flags().StringVar(&id, "task", "", "with --seat, serve that seat's tools; in a seat, only its own task")
	serve.Flags().StringVar(&seat, "seat", "", "with --task, serve that seat's tools; in a seat, only itself")
	c.AddCommand(serve)
	return c
}

// mcpRole binds the seat id and seat name, when given, and returns its role; with no seat bound
// it is the lead's. A seat can bind only itself, so its tools never widen.
func (a *app) mcpRole(id, seat string) (mcp.Role, error) {
	switch {
	case (id == "") != (seat == ""):
		return "", errors.New("--task and --seat go together; give both to bind a seat, or neither")
	case a.e.Seat != "" && id != "" && (id != a.e.Task || seat != a.e.Seat):
		return "", fmt.Errorf("this is seat %s/%s, which serves only its own tools; run munsu mcp serve without --task and --seat", a.e.Task, a.e.Seat)
	case id != "":
		a.caller.task, a.caller.seat = id, seat
		a.e.Task, a.e.Seat = id, seat
	}
	if a.e.Seat == "" {
		return mcp.Lead, nil
	}
	t, err := task.Load(a.e, a.e.Task)
	if err != nil {
		return "", err
	}
	name, err := t.Layout.SeatRole(a.e.Seat)
	if err == nil {
		_, err = t.SeatDir(a.e.Seat).Seat()
	}
	if err != nil {
		return "", fmt.Errorf("%s/%s is not a seat of the task: %w", a.e.Task, a.e.Seat, err)
	}
	switch t.Layout.Roles[name].Access {
	case layout.AccessWrite:
		return mcp.Writer, nil
	case layout.AccessRead:
		return mcp.Reader, nil
	case layout.AccessNone:
		return mcp.Coordinator, nil
	}
	return "", fmt.Errorf("seat %s/%s has no role access munsu mcp serve knows", a.e.Task, a.e.Seat)
}

// mcpTools are the handlers of role's tools; each does what its command does, with its result
// the command's --json.
func (a *app) mcpTools(role mcp.Role) map[string]mcp.Handler {
	hs := map[string]mcp.Handler{
		mcp.Inbox: func(_ context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				ID      string   `json:"id"`
				All     bool     `json:"all"`
				Compact bool     `json:"compact"`
				Peek    bool     `json:"peek"`
				Ack     []string `json:"ack"`
			}
			if err := mcp.Decode(raw, &p); err != nil {
				return nil, err
			}
			if p.Ack != nil {
				if p.All || p.Compact || p.Peek || len(p.Ack) == 0 {
					return nil, errors.New("ack takes one or more message ids and no all, compact or peek")
				}
				if len(p.Ack) > 64 {
					return nil, errors.New("ack takes at most 64 message ids")
				}
				done, err := task.Ack(a.e, p.ID, "", p.Ack)
				if err != nil && len(done) == 0 {
					return nil, err
				}
				res := struct {
					Acked []task.Acked `json:"acked"`
					Error string       `json:"error,omitempty"`
				}{Acked: done}
				if err != nil {
					res.Error = err.Error()
				}
				return res, nil
			}
			msgs, err := task.Inbox(a.e, p.ID, "", p.All, p.Peek)
			if err != nil && len(msgs) == 0 {
				return nil, err
			}
			if p.Compact {
				c := compactInbox(msgs)
				if err != nil {
					c.Error = err.Error()
				}
				return c, nil
			}
			// Printed messages are acked, so they go out with any error that came after them.
			res := struct {
				Messages []task.Message `json:"messages"`
				Error    string         `json:"error,omitempty"`
			}{Messages: append([]task.Message{}, msgs...)}
			if err != nil {
				res.Error = err.Error()
			}
			return res, nil
		},
		mcp.Send: func(_ context.Context, raw json.RawMessage) (any, error) {
			var p struct{ To, Text string }
			if err := mcp.Decode(raw, &p); err != nil {
				return nil, err
			}
			why, err := task.Send(a.e, p.To, []byte(p.Text), false, false)
			if err != nil {
				return nil, err
			}
			return sendResult{To: p.To, Route: why, Sent: true, Note: a.e.DeadNote(p.To), OnHold: a.e.HoldNote(p.To) != ""}, nil
		},
	}
	if role == mcp.Writer || role == mcp.Lead {
		hs[mcp.ExchangeOpen] = func(_ context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				To     []string `json:"to"`
				Text   string   `json:"text"`
				Return string   `json:"return"`
				Within string   `json:"within"`
				Parent string   `json:"parent"`
				Budget int      `json:"budget"`
			}
			if err := mcp.Decode(raw, &p); err != nil {
				return nil, err
			}
			var within time.Duration
			if p.Within != "" {
				var err error
				if within, err = time.ParseDuration(p.Within); err != nil {
					return nil, fmt.Errorf("within %q is not a Go duration such as 10m", p.Within)
				}
			}
			// An exchange opened with some legs lost goes out with its error, as inbox's does.
			res, err := a.openExchange(task.ExchangeOpts{To: p.To, Text: p.Text, Return: taskdir.Return(cmp.Or(p.Return, string(taskdir.ReturnEach))), Within: within, Parent: p.Parent, Budget: p.Budget})
			if res == nil {
				return nil, err
			}
			return res, nil
		}
	}
	if role != mcp.Lead {
		hs[mcp.ExchangeReply] = func(_ context.Context, raw json.RawMessage) (any, error) {
			var p struct{ ID, Text string }
			if err := mcp.Decode(raw, &p); err != nil {
				return nil, err
			}
			return map[string]any{"exchange": p.ID, "replied": true}, task.ReplyExchange(a.e, p.ID, p.Text)
		}
	}
	if role == mcp.Lead {
		hs[mcp.Ls] = func(_ context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				ID      string  `json:"id"`
				Compact bool    `json:"compact"`
				Since   *string `json:"since"`
			}
			if err := mcp.Decode(raw, &p); err != nil {
				return nil, err
			}
			if p.Since != nil && p.ID == "" {
				return nil, errors.New("since reads one task; give its id, and compact for its cursor")
			}
			if !p.Compact && p.Since == nil {
				return a.snapshot(p.ID, "", snapshot.In{})
			}
			c, err := a.compact(p.ID)
			if err != nil || p.Since == nil {
				return c, err
			}
			return snapshot.Since(c, *p.Since), nil
		}
		hs[mcp.ExchangeTrace] = func(_ context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				ID       string `json:"id"`
				Exchange string `json:"exchange"`
			}
			if err := mcp.Decode(raw, &p); err != nil {
				return nil, err
			}
			xs, err := task.TraceExchange(a.e, p.ID, p.Exchange)
			if err != nil {
				return nil, err
			}
			return traceResult{Task: p.ID, Exchanges: xs}, nil
		}
		hs[mcp.Dismiss] = func(_ context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				ID      string `json:"id"`
				Seat    string `json:"seat"`
				Sha     string `json:"sha"`
				Finding string `json:"finding"`
				Reason  string `json:"reason"`
			}
			if err := mcp.Decode(raw, &p); err != nil {
				return nil, err
			}
			return task.DismissFinding(a.e, p.ID, p.Seat, p.Sha, p.Finding, p.Reason)
		}
		hs[mcp.Review] = func(ctx context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				ID string `json:"id"`
			}
			if err := mcp.Decode(raw, &p); err != nil {
				return nil, err
			}
			if a.cfgErr != nil {
				return nil, fmt.Errorf("config.yaml does not load, so munsu opens no round; %s", a.configStep())
			}
			if err := a.ready(); err != nil {
				return nil, err
			}
			n, sup, err := task.Review(ctx, a.e, p.ID, "")
			if err != nil {
				return nil, err
			}
			return reviewResult{Task: p.ID, Round: n, Superseded: sup.N}, nil
		}
		return hs
	}
	hs[mcp.Status] = func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Message string `json:"message"`
			Percent *int   `json:"percent"`
		}
		if err := mcp.Decode(raw, &p); err != nil {
			return nil, err
		}
		return map[string]bool{"status": true}, task.Status(a.e, p.Message, p.Percent)
	}
	if role == mcp.Writer || role == mcp.Reader {
		hs[mcp.Done] = func(ctx context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				Verdict string `json:"verdict"`
				Message string `json:"message"`
			}
			if err := mcp.Decode(raw, &p); err != nil {
				return nil, err
			}
			return map[string]bool{"done": true}, task.Done(ctx, a.e, p.Verdict, []byte(p.Message))
		}
	}
	return hs
}
