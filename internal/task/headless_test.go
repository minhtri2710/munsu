package task

import (
	"context"
	"os"
	"path/filepath"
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
	// Use OS Sys probe/kill for the real subprocess.
	osSys := OS()
	f.e.Sys.probe = osSys.probe
	f.e.Sys.kill = osSys.kill

	wait, err := StartHeadless(context.Background(), f.e, tk, "soldier-1")
	noErr(t, err)
	noErr(t, wait())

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
