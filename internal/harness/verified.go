package harness

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/minhtri2710/munsu/internal/store"
	"go.yaml.in/yaml/v3"
)

// VerifiedRow is one live pass (§5 verified.yaml).
type VerifiedRow struct {
	Harness, Version, Provider, Level, Date string
}

type Verified struct{ Rows []VerifiedRow }

func LoadVerified(h store.Home) (*Verified, error) {
	v := &Verified{}
	data, err := os.ReadFile(h.Path("verified.yaml"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(v); err != nil && err != io.EOF {
		return nil, fmt.Errorf("%s: %w", h.Path("verified.yaml"), err)
	}
	return v, nil
}

// Pass reports a pass for exactly this version, provider and level, and otherwise
// whether one exists at another version.
func (v *Verified) Pass(name, version, provider, level string) (ok, otherVersion bool) {
	for _, r := range v.Rows {
		if r.Harness == name && r.Provider == provider && r.Level == level {
			if r.Version == version {
				return true, false
			}
			otherVersion = true
		}
	}
	return false, otherVersion
}

// Record adds row, replacing an earlier pass with the same harness, version, provider and level.
func (v *Verified) Record(h store.Home, row VerifiedRow) error {
	rows := []VerifiedRow{row}
	for _, r := range v.Rows {
		if r.Harness != row.Harness || r.Version != row.Version || r.Provider != row.Provider || r.Level != row.Level {
			rows = append(rows, r)
		}
	}
	data, err := yaml.Marshal(&Verified{Rows: rows})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(h.Root, 0o700); err != nil {
		return err
	}
	if err := store.WriteFile(h.Path("verified.yaml"), data, 0o600); err != nil {
		return err
	}
	v.Rows = rows
	return nil
}
