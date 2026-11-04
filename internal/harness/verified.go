package harness

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"

	"github.com/minhtri2710/munsu/internal/store"
)

// VerifiedRow is one live pass. Hookless is a pass whose seat wrote no hook state.
type VerifiedRow struct {
	Harness, Version, Provider, Args, Date string
	Hookless                               bool `yaml:",omitempty"`
}

// Key is what a live pass covers besides harness and version: the role's worktree provider,
// and its spawn fingerprint (ArgsKey).
type Key struct{ Provider, Args string }

// Describe names k as the start gate does.
func (k Key) Describe() string {
	return fmt.Sprintf("%s with spawn fingerprint %s", k.Provider, k.Args)
}

// ArgsKey is a role's spawn fingerprint under a: the first 12 hex digits of the sha256 of a's
// spawn fields, its model and effort templates, its ready and attention markers, and the role's
// model, effort and args as the spawn gets them, each word quoted and each map sorted by key.
func (a *Adapter) ArgsKey(model, effort string, args []string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q", []any{a.Command, a.VersionCmd, a.SessionNew, a.SessionResume, a.PromptArg,
		a.Args, a.Approval, a.DenyTools, a.Isolate, a.EnvVars, a.EnvPass, a.Model, a.Effort, a.ReadyMarkers, a.Markers,
		model, effort, args}))
	return hex.EncodeToString(sum[:])[:12]
}

func (r VerifiedRow) key() Key { return Key{r.Provider, r.Args} }

type Verified struct{ Rows []VerifiedRow }

func LoadVerified(h store.Home) (*Verified, error) {
	v := &Verified{}
	data, err := os.ReadFile(h.Path("verified.yaml"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := store.DecodeYAML(data, v); err != nil && err != io.EOF {
		return nil, fmt.Errorf("%s: %w", h.Path("verified.yaml"), err)
	}
	return v, nil
}

// Pass reports a pass for exactly this version and key, and otherwise whether one exists at
// another version.
func (v *Verified) Pass(name, version string, k Key) (ok, otherVersion bool) {
	for _, r := range v.Rows {
		if r.Harness == name && r.key() == k {
			if r.Version == version {
				return true, false
			}
			otherVersion = true
		}
	}
	return false, otherVersion
}

// Covers reports a pass of harness name for k at any version: start refuses none for k.
func (v *Verified) Covers(name string, k Key) bool {
	return slices.ContainsFunc(v.Rows, func(r VerifiedRow) bool { return r.Harness == name && r.key() == k })
}

// Record adds row, replacing an earlier pass with the same harness, version and key.
func (v *Verified) Record(h store.Home, row VerifiedRow) error {
	rows := []VerifiedRow{row}
	for _, r := range v.Rows {
		if r.Harness != row.Harness || r.Version != row.Version || r.key() != row.key() {
			rows = append(rows, r)
		}
	}
	if err := os.MkdirAll(h.Root, 0o700); err != nil {
		return err
	}
	if err := store.WriteYAML(h.Path("verified.yaml"), &Verified{Rows: rows}); err != nil {
		return err
	}
	v.Rows = rows
	return nil
}
