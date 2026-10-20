package e2e

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
)

// TestHerdrLive is the §8 herdr live check, on a private herdr server: a pane's label
// survives the pane's own OSC title writes, Alive and Kill accept only the recorded
// program, and a closed pane's id is never reused.
func TestHerdrLive(t *testing.T) {
	present(t, "herdr")
	r := hostRig(t, "herdr")
	t.Setenv("PATH", r.path("bin")+":"+os.Getenv("PATH"))
	t.Setenv("HERDR_SOCKET_PATH", r.path("h", ".config", "herdr", "herdr.sock"))
	host, err := pane.New("herdr")
	if err != nil {
		t.Fatal(err)
	}
	const a, b = "live/a", "live/b"
	spawn := func(tag, script string) pane.Ident {
		t.Helper()
		if err := host.Spawn(tag, r.root, []string{"sh", "-c", script + "; exec sleep 60"}); err != nil {
			t.Fatal(err)
		}
		var id pane.Ident
		r.waitFor("pane "+tag+" running sleep", 15*time.Second, func() bool {
			pid, err := host.PanePID(tag)
			if err == nil {
				id, err = pane.Probe(pid)
			}
			return err == nil && strings.HasPrefix(id.Program, "sleep ")
		})
		id.Program = "sleep"
		return id
	}

	id := spawn(a, `printf '\033]0;`+b+`\007\033]2;`+b+`\007'`)
	pa := r.paneOf(a)
	if pid, err := host.PanePID(a); err != nil || pid != id.PID {
		t.Fatalf("label %s after OSC title writes: pid %d, %v", a, pid, err)
	}
	if _, err := host.PanePID(b); err == nil {
		t.Fatalf("an OSC title set to %s resolves as that label", b)
	}
	if pid, err := host.PanePID("lead:" + pa); err != nil || pid != id.PID {
		t.Fatalf("lead:%s resolves to pid %d, %v", pa, pid, err)
	}
	if st := host.Alive(a, id); st != pane.Alive {
		t.Fatalf("recorded program sleep reads %v", st)
	}
	other := id
	other.Program = "claude"
	if st := host.Alive(a, other); st != pane.Dead {
		t.Fatalf("another program reads %v", st)
	}
	if err := host.Kill(a, other); !errors.Is(err, pane.ErrMismatch) {
		t.Fatalf("Kill with another program: %v", err)
	}
	if err := host.Kill(a, id); err != nil {
		t.Fatal(err)
	}
	if _, err := host.PanePID("lead:" + pa); err == nil {
		t.Fatalf("closed pane %s still resolves", pa)
	}

	spawn(b, "true")
	if pb := r.paneOf(b); pb == "" || pb == pa {
		t.Fatalf("pane %q after %s closed", pb, pa)
	}
}
