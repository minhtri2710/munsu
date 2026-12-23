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

// VerifiedRow is a live pass. Headless marks a pass of the headless mode, which only a headless
// role's run takes, as a pane pass only a pane seat's; Writer one of a headless writer, which
// committed and handed in, as a reader's pass never did.
type VerifiedRow struct {
	Harness, Version, Provider, Args, Date string
	Hookless                               bool `yaml:",omitempty"`
	Headless                               bool `yaml:",omitempty"`
	Writer                                 bool `yaml:",omitempty"`
}

// FailedRow is the last failed verify of one harness, provider and spawn fingerprint: At is
// RFC3339 UTC and Cause one line. A pass of the same key removes it; it never counts as a pass.
type FailedRow struct {
	Harness, Version, Provider, Args, At, Cause string
	Headless                                    bool `yaml:",omitempty"`
	Writer                                      bool `yaml:",omitempty"`
}

func (f FailedRow) key() Key { return Key{f.Provider, f.Args, f.Headless, f.Writer} }

func (f FailedRow) Line() string { return "the last verify failed at " + f.At + ": " + f.Cause }

// Key is what a live pass covers: a provider and spawn fingerprint, in one mode, a pane seat's or
// a headless run's, a reader's or, with Writer, a headless writer's.
type Key struct {
	Provider, Args   string
	Headless, Writer bool
}

// Mode is the key's provider and mode, as verify reports and harness list heads it.
func (k Key) Mode() string {
	switch {
	case k.Writer:
		return k.Provider + " headless writer"
	case k.Headless:
		return k.Provider + " headless"
	}
	return k.Provider
}

func (k Key) Describe() string {
	return fmt.Sprintf("%s with spawn fingerprint %s", k.Mode(), k.Args)
}

// fmt prints maps sorted by key, so the fingerprint is stable. It covers the headless block,
// so a headless role's run needs a pass of the args it spawns with. It leaves out session_fork
// and session_rewind, which harness verify never runs, so a change to them alone makes no pass
// stale.
func (a *Adapter) ArgsKey(model, effort string, args []string) string {
	var headless Headless
	if a.Headless != nil {
		headless = *a.Headless
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%q", []any{a.Command, a.VersionCmd, a.SessionNew, a.SessionResume, a.PromptArg,
		a.Args, a.Approval, a.DenyTools, a.Isolate, a.EnvVars, a.EnvPass, a.Model, a.Effort, a.ReadyMarkers, a.Markers,
		headless, model, effort, args}))
	return hex.EncodeToString(sum[:])[:12]
}

func (r VerifiedRow) key() Key { return Key{r.Provider, r.Args, r.Headless, r.Writer} }

// Key is what r covers.
func (r VerifiedRow) Key() Key { return r.key() }

// Key is what f failed for.
func (f FailedRow) Key() Key { return f.key() }

type Verified struct {
	Rows   []VerifiedRow
	Failed []FailedRow `yaml:",omitempty"`
}

func LoadVerified(h store.Home) (*Verified, error) {
	v := &Verified{}
	data, err := os.ReadFile(h.Verified())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := store.DecodeYAML(data, v); err != nil && err != io.EOF {
		return nil, fmt.Errorf("%s: %w", h.Verified(), err)
	}
	return v, nil
}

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

func (v *Verified) Covers(name string, k Key) bool {
	return slices.ContainsFunc(v.Rows, func(r VerifiedRow) bool { return r.Harness == name && r.key() == k })
}

// Failure is the failed verify of name at version for k, if any.
func (v *Verified) Failure(name, version string, k Key) (FailedRow, bool) {
	i := slices.IndexFunc(v.Failed, func(f FailedRow) bool { return f.Harness == name && f.Version == version && f.key() == k })
	if i < 0 {
		return FailedRow{}, false
	}
	return v.Failed[i], true
}

// Record writes a pass, and removes the failure of its key: the file keeps every other row and failure.
func (v *Verified) Record(h store.Home, row VerifiedRow) error {
	rows := []VerifiedRow{row}
	for _, r := range v.Rows {
		if r.Harness != row.Harness || r.Version != row.Version || r.key() != row.key() {
			rows = append(rows, r)
		}
	}
	failed := slices.DeleteFunc(slices.Clone(v.Failed), func(f FailedRow) bool { return f.Harness == row.Harness && f.key() == row.key() })
	return v.save(h, rows, failed)
}

// RecordFail writes the failed verify of its key in place of the one before; the passes stay.
func (v *Verified) RecordFail(h store.Home, f FailedRow) error {
	failed := append([]FailedRow{f}, slices.DeleteFunc(slices.Clone(v.Failed), func(o FailedRow) bool { return o.Harness == f.Harness && o.key() == f.key() })...)
	return v.save(h, v.Rows, failed)
}

func (v *Verified) save(h store.Home, rows []VerifiedRow, failed []FailedRow) error {
	if err := os.MkdirAll(h.Root, 0o700); err != nil {
		return err
	}
	if err := store.WriteYAML(h.Verified(), &Verified{Rows: rows, Failed: failed}); err != nil {
		return err
	}
	v.Rows, v.Failed = rows, failed
	return nil
}
