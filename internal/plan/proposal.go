package plan

import (
	"cmp"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/store"
)

// Proposal is a plan as the agent of a chat wrote it, kept with the chat so that the Human sees what
// he was asked, whatever became of the plan's file. Each revision is one of its own.
type Proposal struct {
	Digest string
	At     time.Time
	Plan   formula.Definition
	// Decided is when the Human said yes or no to it, and Why his reason for a no.
	Decided time.Time `yaml:",omitempty"`
	Yes     bool      `yaml:",omitempty"`
	Why     string    `yaml:",omitempty"`
}

// The states of a proposal.
const (
	Waiting  = "waiting"
	Approved = "approved"
	Declined = "declined"
	Replaced = "replaced"
	Removed  = "removed"
	Ran      = "run"
)

// maxProposal is above what a plan's file may hold.
const maxProposal = 2 << 20

func (p Proposal) file(h store.Home, chat string) string {
	return h.Chats(chat, "plans", p.Plan.Name+"-"+p.Digest[:16]+".yaml")
}

// propose records in chat that its agent wrote d. One recorded already keeps its place and its
// answer.
func propose(h store.Home, chat string, d formula.Definition) error {
	if err := os.MkdirAll(h.Chats(chat, "plans"), 0o700); err != nil {
		return err
	}
	p := Proposal{Digest: d.Digest, At: time.Now().UTC(), Plan: d}
	if _, err := os.Lstat(p.file(h, chat)); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return Record(h, chat, p)
}

// Record writes p over its proposal in chat.
func Record(h store.Home, chat string, p Proposal) error { return store.WriteYAML(p.file(h, chat), p) }

// Proposals are the plans that the agent of chat wrote, the oldest first, and err what kept one from
// being read. A plan changed since by another hand is there as it is now, too.
func Proposals(h store.Home, chat string) (ps []Proposal, err error) {
	ents, err := os.ReadDir(h.Chats(chat, "plans"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	last := map[string]Proposal{}
	for _, d := range ents {
		if !strings.HasSuffix(d.Name(), ".yaml") {
			continue // a write in progress
		}
		var p Proposal
		if rerr := store.ReadYAML(h.Chats(chat, "plans", d.Name()), maxProposal, &p); rerr != nil || len(p.Digest) != 64 || p.Plan.Plan == nil {
			err = cmp.Or(err, rerr, errors.New(d.Name()+" is no proposal"))
			continue
		}
		ps = append(ps, p)
		if p.At.After(last[p.Plan.Name].At) {
			last[p.Plan.Name] = p
		}
	}
	for name, l := range last {
		now, lerr := formula.Load(h, name)
		if lerr != nil || now.Plan == nil || now.Plan.ID != l.Plan.Plan.ID || slices.ContainsFunc(ps, func(p Proposal) bool { return p.Plan.Name == name && p.Digest == now.Digest }) {
			continue
		}
		at := l.At
		if fi, serr := os.Stat(h.Formulas(name + ".yaml")); serr == nil && fi.ModTime().After(at) {
			at = fi.ModTime().UTC()
		}
		ps = append(ps, Proposal{Digest: now.Digest, At: at, Plan: now})
	}
	slices.SortFunc(ps, func(a, b Proposal) int { return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.Digest, b.Digest)) })
	return ps, err
}

// State is what became of p, by the plan's file and its run.
func (p Proposal) State(h store.Home) (string, error) {
	var run formula.Run
	switch err := store.ReadYAML(h.FormulaRuns(p.Plan.Plan.ID, "run.yaml"), 32<<20, &run); {
	case err == nil && run.Digest == p.Digest:
		return Ran, nil
	case err == nil:
		return Replaced, nil
	case !errors.Is(err, fs.ErrNotExist):
		return "", err
	}
	if _, err := os.Lstat(h.Formulas(p.Plan.Name + ".yaml")); errors.Is(err, fs.ErrNotExist) {
		return Removed, nil
	}
	now, err := formula.Load(h, p.Plan.Name)
	switch {
	case now.Digest != p.Digest:
		return Replaced, nil // whatever it holds now, it is not this
	case err != nil:
		return "", err
	case p.Decided.IsZero():
		return Waiting, nil
	case p.Yes:
		return Approved, nil
	}
	return Declined, nil
}
