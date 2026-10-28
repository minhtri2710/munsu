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

// VerifiedRow is one live pass (§5 verified.yaml).
type VerifiedRow struct {
	Harness, Version, Provider, Level, Args, Date string
}

// Key is what a live pass covers besides harness and version: the role's worktree provider,
// its isolation level and its args fingerprint.
type Key struct{ Provider, Level, Args string }

// Describe names k as the §7 start gate does.
func (k Key) Describe() string {
	return fmt.Sprintf("%s at level %s with args, command and version_cmd fingerprint %s", k.Provider, k.Level, k.Args)
}

// ArgsKey is a role's args fingerprint under a: the first 12 hex digits of the sha256 of a's
// command and version_cmd and the role's args, each word quoted.
func (a *Adapter) ArgsKey(args []string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q", [][]string{a.Command, a.VersionCmd, args}))
	return hex.EncodeToString(sum[:])[:12]
}

func (r VerifiedRow) key() Key { return Key{r.Provider, r.Level, r.Args} }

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
