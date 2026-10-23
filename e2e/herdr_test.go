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
// survives the pane's own OSC title writes, a token value keeps every '=', Alive and Kill
// accept only the recorded program, a closed pane's id is never reused, and a workspace
// merely labelled munsu is never used or touched.
func TestHerdrLive(t *testing.T) {
	present(t, "herdr")
	r := hostRig(t, "herdr")
	t.Setenv("PATH", r.path("bin")+":"+os.Getenv("PATH"))
	t.Setenv("HERDR_SOCKET_PATH", r.path("h", ".config", "herdr", "herdr.sock"))
	host, err := pane.New("herdr", r.path("h", ".munsu"))
	if err == nil {
		err = os.MkdirAll(r.path("h", ".munsu"), 0o700)
	}
	if err != nil {
		t.Fatal(err)
	}
	var decoy struct {
		RootPane struct {
			WorkspaceID string `json:"workspace_id"`
		} `json:"root_pane"`
	}
	r.herdr(&decoy, "workspace", "create", "--label", "munsu", "--cwd", r.root, "--no-focus")
	const a, b = "live/a", "live/b"
	spawn := func(tag, script string) pane.Ident {
		t.Helper()
		if err := host.Spawn(tag, r.root, "", []string{"sh", "-c", script + "; exec sleep 60"}); err != nil {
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
	if err := host.Report(a, "k=v=w", ""); err != nil {
		t.Fatal(err)
	}
	var tokens struct {
		Panes []struct {
			PaneID string `json:"pane_id"`
			Tokens map[string]string
		}
	}
	r.herdr(&tokens, "pane", "list")
	summary := ""
	for _, p := range tokens.Panes {
		if p.PaneID == pa {
			summary = p.Tokens["summary"]
		}
	}
	if summary != "k=v=w" {
		t.Fatalf("summary k=v=w on pane %s reads %q", pa, summary)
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
	var ps struct {
		Panes []struct {
			PaneID string `json:"pane_id"`
			Label  *string
		}
	}
	r.herdr(&ps, "pane", "list", "--workspace", decoy.RootPane.WorkspaceID)
	if len(ps.Panes) != 1 || ps.Panes[0].Label != nil || strings.HasPrefix(pa, decoy.RootPane.WorkspaceID+":") {
		t.Fatalf("the unrecorded munsu workspace %s was used: %+v, seat pane %s", decoy.RootPane.WorkspaceID, ps.Panes, pa)
	}
}
