package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
)

type event struct {
	Task, UUID, Kind, Seat, Detail string
	Seq                            int64
}

func (ev event) print(out io.Writer) error {
	if ev.UUID == "" || ev.Seq <= 0 || ev.Task == "" || ev.Kind == "" {
		return errors.New("invalid activity event")
	}
	_, err := fmt.Fprintln(out, esc.OneLine(fmt.Sprintf("%s %s:%d %s %s %s", ev.Task, ev.UUID, ev.Seq, ev.Kind, ev.Seat, ev.Detail)))
	return err
}

// The page and its after cursor are one snapshot. A follow starts there, then
// reconnects from the last complete, printed event, never from a partial frame.
func (c *client) activity(ctx context.Context, out io.Writer, follow bool) error {
	pageCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := c.request(pageCtx, "/activity/events", nil, "")
	if err != nil {
		return errors.New("activity unavailable")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("activity refused (HTTP %d)", res.StatusCode)
	}
	var p struct {
		Events      []event
		After       string
		Gaps, Notes []string
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&p); err != nil || !validCursor(p.After) {
		return errors.New("invalid or oversized activity page")
	}
	for _, note := range append(p.Gaps, p.Notes...) {
		fmt.Fprintln(out, esc.OneLine(note))
	}
	for i := len(p.Events) - 1; i >= 0; i-- {
		if err := p.Events[i].print(out); err != nil {
			return err
		}
	}
	if !follow {
		return nil
	}
	var disconnected bool
	for ctx.Err() == nil {
		// Bound a half-open connection as well as an unresponsive host.
		streamCtx, end := context.WithTimeout(ctx, 5*time.Minute)
		err := c.follow(streamCtx, out, &p.After, &disconnected)
		rotating := errors.Is(streamCtx.Err(), context.DeadlineExceeded)
		end()
		if err != nil {
			return err
		}
		if !rotating && !disconnected && ctx.Err() == nil {
			fmt.Fprintln(out, "Activity disconnected; reconnecting")
			disconnected = true
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Second):
		}
	}
	return nil
}

func validCursor(s string) bool {
	return len(s) > 0 && len(s) <= 8192 && !strings.ContainsAny(s, "\r\n\x00")
}

func (c *client) follow(ctx context.Context, out io.Writer, cursor *string, disconnected *bool) error {
	res, err := c.request(ctx, "/activity/events?follow=1", nil, *cursor)
	if err != nil {
		if errors.As(err, new(*tls.CertificateVerificationError)) {
			return errors.New("activity TLS verification failed")
		}
		return nil // retry transport failures only
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		return fmt.Errorf("activity stream refused (HTTP %d)", res.StatusCode)
	}
	if *disconnected {
		fmt.Fprintln(out, "Activity reconnected")
		*disconnected = false
	}
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(nil, 1<<20)
	var id, kind, data string
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "id: "):
			id = line[4:]
		case strings.HasPrefix(line, "event: "):
			kind = line[7:]
		case strings.HasPrefix(line, "data: "):
			data = line[6:]
		case line == "" && kind != "":
			if kind == "gap" || kind == "resync" {
				return errors.New("activity gap: reopen the workbench to check history")
			}
			var ev event
			if kind != "activity" || !validCursor(id) || json.Unmarshal([]byte(data), &ev) != nil {
				return errors.New("invalid activity frame")
			}
			if id != *cursor {
				if err := ev.print(out); err != nil {
					return err
				}
				*cursor = id
			}
			kind, id, data = "", "", ""
		}
	}
	if errors.Is(sc.Err(), bufio.ErrTooLong) {
		return errors.New("activity frame too large")
	}
	return nil
}
