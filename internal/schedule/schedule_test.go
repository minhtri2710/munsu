package schedule

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

// TestFire: a schedule that is not due writes its state only when it has none yet; a due one
// whose state is removed while it starts does not write it back.
func TestFire(t *testing.T) {
	for _, tt := range []struct {
		name    string
		initial string
		removed bool
	}{
		{"first seen", "", false},
		{"seen before", "first_seen: 2026-01-02T08:00:00Z\nlast_fire: 0001-01-01T00:00:00Z\nlast_task: \"\"\nlast_error: \"\"\nskipped: false\n# kept\n", false},
		{"removed while it starts", "first_seen: 2026-01-01T08:00:00Z\n", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := store.Home{Root: t.TempDir()}
			if err := os.MkdirAll(h.Schedules(), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := store.WriteYAML(h.Schedules("daily.yaml"), Spec{Name: "daily", Cron: "@daily", Project: "app", Brief: "x"}); err != nil {
				t.Fatal(err)
			}
			path := h.Schedules("daily.state.yaml")
			if tt.initial != "" {
				if err := os.WriteFile(path, []byte(tt.initial), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
			e := Engine{Home: h, Now: func() time.Time { return now }, Live: func(string) bool { return false }, Start: func(context.Context, Spec, string) error {
				if !tt.removed {
					t.Fatal("not-due schedule started")
				}
				return os.Remove(path)
			}}
			if _, err := e.Fire(context.Background(), "daily", false); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(path); tt.removed {
				if !os.IsNotExist(err) {
					t.Fatalf("state written back after its removal: %v", err)
				}
				return
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if tt.initial != "" && string(got) != tt.initial || tt.initial == "" && !strings.Contains(string(got), "first_seen: 2026-01-02T09:00:00Z") {
				t.Fatalf("state %q", got)
			}
		})
	}
}
