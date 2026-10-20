package pane

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const liveCheck = "munsu-live-check/"

// TestHerdrLive is the §8 herdr live check against the real herdr: a pane's label survives
// the pane's own OSC title writes, Alive and Kill accept only the recorded program, and a
// closed pane's id is never reused. It runs whenever herdr is on PATH, fails when HERDR_ENV=1
// claims herdr but the binary is missing, and skips only when neither holds.
func TestHerdrLive(t *testing.T) {
	if _, err := exec.LookPath("herdr"); err != nil {
		if os.Getenv("HERDR_ENV") == "1" {
			t.Fatalf("HERDR_ENV=1 but herdr is not on PATH: %v", err)
		}
		t.Skip("herdr is not on PATH and HERDR_ENV is unset: the §8 herdr live check did not run")
	}
	host, err := New("herdr")
	if err != nil {
		t.Fatal(err)
	}
	h := host.(*herdr)
	// A killed run cannot clean up after itself, so each run first closes what one left.
	sweep(t, h)
	t.Cleanup(func() { sweep(t, h) })
	run := liveCheck + randHex()
	a, b := run+"/a", run+"/b"

	spawn := func(tag, script string) Ident {
		t.Helper()
		if err := h.Spawn(tag, t.TempDir(), []string{"sh", "-c", script + "; exec sleep 60"}); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
			if pid, err := h.PanePID(tag); err == nil {
				if id, err := Probe(pid); err == nil && sameProgram(id.Program, "sleep") {
					id.Program = "sleep"
					return id
				}
			}
		}
		t.Fatalf("pane %s never ran sleep", tag)
		return Ident{}
	}

	id := spawn(a, `printf '\033]0;`+b+`\007\033]2;`+b+`\007'`)
	pa, err := h.resolve(a)
	if err != nil {
		t.Fatalf("label %s after OSC title writes: %v", a, err)
	}
	if _, err := h.resolve(b); !errors.Is(err, errGone) {
		t.Fatalf("an OSC title set to %s resolves as that label: %v", b, err)
	}
	if st := h.Alive(a, id); st != Alive {
		t.Fatalf("recorded program sleep reads %v", st)
	}
	other := id
	other.Program = "claude"
	if st := h.Alive(a, other); st != Dead {
		t.Fatalf("another program reads %v", st)
	}
	if err := h.Kill(a, other); !errors.Is(err, ErrMismatch) {
		t.Fatalf("Kill with another program: %v", err)
	}
	if err := h.Kill(a, id); err != nil {
		t.Fatal(err)
	}
	if _, err := h.resolve(leadPrefix + pa.PaneID); !errors.Is(err, errGone) {
		t.Fatalf("closed pane %s still resolves: %v", pa.PaneID, err)
	}

	spawn(b, "true")
	pb, err := h.resolve(b)
	if err != nil {
		t.Fatal(err)
	}
	if pb.PaneID == pa.PaneID {
		t.Fatalf("pane id %s was reused", pa.PaneID)
	}
}

// sweep closes every pane a live check labelled.
func sweep(t *testing.T, h *herdr) {
	ps, err := h.panes("")
	if err != nil {
		t.Errorf("list herdr panes: %v", err)
		return
	}
	for _, p := range ps {
		if strings.HasPrefix(p.Label, liveCheck) {
			if _, err := h.run(false, "herdr", "pane", "close", p.PaneID); err != nil {
				t.Errorf("close live check pane %s: %v", p.PaneID, err)
			}
		}
	}
}
