package task

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStartHeadlessWritesIdentAndClearsLaunch(t *testing.T) {
	f := newFixture(t)
	adapter := fakeHarness + "headless: {args: [-p], format: claude-stream-json}\n"
	noErr(t, os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(adapter), 0o600))
	bin := t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(bin, "fakeagent"), []byte("#!/bin/sh\necho '{\"type\":\"result\",\"result\":\"ok\"}'\n"), 0o700))
	f.e.Environ = append(f.e.Environ, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	noErr(t, os.WriteFile(f.e.Home.Layouts("head.yaml"), []byte(
		"name: head\nroles:\n"+
			"  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md, headless: true, worktree: git-worktree}\n"+
			"  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md, headless: true}\n"), 0o600))
	hk := argsKey(adapter, "", "")
	v, err := os.ReadFile(f.e.Home.Verified())
	noErr(t, err)
	noErr(t, os.WriteFile(f.e.Home.Verified(), []byte(string(v)+
		"- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+hk+", headless: true, writer: true}\n"+
		"- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+hk+", headless: true}\n"), 0o600))

	tk, err := Start(context.Background(), f.e, StartOpts{ID: "thl", Brief: "do it", Project: "p", Layout: "head"})
	noErr(t, err)
	// A resume reports the runs the watcher has not started as queued, not running.
	resumeReport := func() string {
		got, err := Start(context.Background(), f.e, StartOpts{ID: "thl"})
		noErr(t, err)
		var have []string
		for _, r := range got.Resumed {
			have = append(have, r.Seat+" "+r.Outcome)
		}
		return strings.Join(have, ", ")
	}
	if got := resumeReport(); got != "soldier-1 queued" {
		t.Fatalf("resume report before any run = %q", got)
	}
	// Use OS Sys probe/kill for the real subprocess.
	osSys := OS()
	f.e.Sys.probe = osSys.probe
	f.e.Sys.kill = osSys.kill

	wait, err := StartHeadless(context.Background(), f.e, tk, "soldier-1")
	noErr(t, err)
	noErr(t, wait())
	if got := resumeReport(); !strings.HasPrefix(got, "soldier-1 running") {
		t.Fatalf("resume report once its run started = %q", got)
	}

	id, err := tk.ident("soldier-1")
	noErr(t, err)
	if id.PID <= 0 || id.Program != "fakeagent" {
		t.Fatalf("ident = %+v, want live PID and Program=fakeagent", id)
	}
	s, err := tk.seat("soldier-1")
	noErr(t, err)
	if s.Launch != nil {
		t.Fatalf("seat.Launch = %+v, want nil after StartHeadless", s.Launch)
	}
	if _, err := os.Stat(tk.SeatDir("soldier-1").HeadlessOut()); err != nil {
		t.Fatalf("headless.out missing: %v", err)
	}
	if _, err := os.Stat(tk.SeatDir("soldier-1").HeadlessErr()); err != nil {
		t.Fatalf("headless.err missing: %v", err)
	}
}
