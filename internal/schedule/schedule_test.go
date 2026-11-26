package schedule

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

// TestFireNotDue: a schedule that is not due writes its state only when it has none yet.
func TestFireNotDue(t *testing.T) {
	for _, tt := range []struct {
		name    string
		initial string
	}{
		{"first seen", ""},
		{"seen before", "first_seen: 2026-01-02T08:00:00Z\nlast_fire: 0001-01-01T00:00:00Z\nlast_task: \"\"\nlast_error: \"\"\nskipped: false\n# kept\n"},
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
			e := Engine{Home: h, Now: func() time.Time { return now }, Start: func(context.Context, Spec, string) error {
				t.Fatal("not-due schedule started")
				return nil
			}}
			if _, err := e.Fire(context.Background(), "daily", false); err != nil {
				t.Fatal(err)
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
