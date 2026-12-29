package task

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/redact"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// EvidenceReport describes recorded work, not permission to integrate it.
type EvidenceReport struct {
	Task       string             `json:"task"`
	UUID       string             `json:"uuid"`
	Base       string             `json:"base"`
	Sha        string             `json:"sha"`
	Workflow   string             `json:"workflow,omitempty"`
	Checks     GateState          `json:"checks"`
	Deliveries []DeliveryEvidence `json:"deliveries"`
	Results    []CheckEvidence    `json:"results,omitempty"`
	Reviews    []ReviewEvidence   `json:"reviews,omitempty"`
	Partial    []string           `json:"partial,omitempty"`
}

type DeliveryEvidence struct {
	Plugin    string `json:"plugin"`
	Status    string `json:"status"`
	Complete  bool   `json:"complete"`
	Uncertain bool   `json:"uncertain"`
	InFlight  bool   `json:"in_flight"`
}

func evidenceOf(rec taskdir.CheckRecord) (out []CheckEvidence) {
	for _, res := range rec.Results {
		out = append(out, CheckEvidence{res.Name, res.OK, res.ExitCode})
	}
	return out
}

type CheckEvidence struct {
	Name string `json:"name"`
	OK   bool   `json:"ok"`
	Exit int    `json:"exit"`
}

type ReviewEvidence struct {
	Round     int             `json:"round"`
	Outcome   taskdir.Outcome `json:"outcome"`
	Seat      string          `json:"seat"`
	Verdict   taskdir.Verdict `json:"verdict"`
	Dismissed bool            `json:"dismissed"`
	Findings  []ReviewFinding `json:"findings,omitempty"`
}

// Passed and Against are what v says of the hand-in; a FAIL dismissed says nothing.
func (v ReviewEvidence) Passed() bool  { return v.Verdict == taskdir.VerdictPass }
func (v ReviewEvidence) Against() bool { return v.Verdict == taskdir.VerdictFail && !v.Dismissed }

type ReviewFinding struct {
	taskdir.Finding
	Key         string `json:"key"`
	State       string `json:"state"`
	Since       int    `json:"since"`
	FollowUp    int    `json:"follow_up,omitempty"`
	FollowUpSHA string `json:"follow_up_sha,omitempty"`
}

func HandInEvidence(e Env, id, uuid, sha string) (EvidenceReport, error) {
	_, v, err := handInRecords(e, id, uuid, sha)
	return v.Evidence, err
}

// A reader owns its IDs. Across rounds require the same path (line numbers
// move), or the same text for an unlocated finding. Empty items stand alone.
func findingKey(seat string, rd int, f taskdir.Finding) string {
	n, _ := taskdir.ParseName(seat)
	n.Round = 0
	basis := "path:" + f.Path
	if f.Path == "" {
		basis = "text:" + f.Text
		if f.Text == "" {
			basis = fmt.Sprintf("round:%d", rd)
		}
	}
	sum := sha256.Sum256([]byte(basis))
	return fmt.Sprintf("%s/%s/%x", n, f.ID, sum[:12])
}

func (t *Task) evidence(e Env, v HandInView, rs []taskdir.Round) EvidenceReport {
	r := EvidenceReport{Task: t.ID, UUID: t.UUID, Base: t.BaseSha, Sha: v.Sha, Workflow: t.Workflow, Checks: t.Gate(e, v.Sha).State}
	if c := v.Checks; c != nil && c.UUID == t.UUID && c.Sha == v.Sha {
		r.Results = evidenceOf(*c)
	}
	if r.Checks != GatePassed && r.Checks != GateFailed {
		r.Partial = append(r.Partial, "required checks: "+string(r.Checks))
	}
	if t.Workflow != "" {
		r.Partial = append(r.Partial, "workflow approval: not read here; see munsu formula status")
	}
	for _, d := range t.Deliveries() {
		if d.Err != nil {
			r.Partial = append(r.Partial, "unreadable delivery: "+d.Plugin)
		} else if d.SHA == v.Sha {
			r.Deliveries = append(r.Deliveries, DeliveryEvidence{d.Plugin, redact.Text(d.Status), d.Complete, d.Uncertain, d.InFlight})
		}
	}
	if len(r.Deliveries) == 0 && e.Plugins != nil && len(e.Plugins.ActiveForHook(t.Project, hook.Delivery)) > 0 {
		r.Partial = append(r.Partial, "no delivery recorded for this SHA")
	}
	if len(v.Rounds) == 0 {
		r.Partial = append(r.Partial, "no review round on this SHA")
		return r
	}
	first := map[string]int{}
	latest := rs[len(rs)-1]
	follow := map[string]taskdir.Verdict{}
	repeated := map[string]bool{}
	// Gaps of a latest round on a later SHA, by reader.
	later := map[string][]string{}
	for _, rd := range rs {
		if rd.Sha != v.Sha && rd.N > v.Rounds[len(v.Rounds)-1].N && rd.N != latest.N {
			continue
		}
		readers := t.Readers(rd.N)
		if rd.Sha == v.Sha && rd.Outcome == taskdir.RoundOpen {
			r.Partial = append(r.Partial, fmt.Sprintf("round %d: still open", rd.N))
		}
		if rd.Sha == v.Sha && len(readers) == 0 {
			r.Partial = append(r.Partial, fmt.Sprintf("round %d: no readers", rd.N))
		}
		for _, seat := range readers {
			var gaps []string
			rev := t.reviewEvidence(rd, seat, &gaps)
			for i := range rev.Findings {
				f := &rev.Findings[i]
				if first[f.Key] == 0 {
					first[f.Key] = rd.N
				}
				f.Since = first[f.Key]
			}
			if rd.Sha == v.Sha {
				r.Partial = append(r.Partial, gaps...)
				r.Reviews = append(r.Reviews, rev)
			} else if rd.N == latest.N {
				later[seat] = gaps
			}
			if rd.N == latest.N {
				follow[seat] = rev.Verdict
				for _, item := range rev.Findings {
					repeated[item.Key] = item.State == "unresolved"
				}
			}
		}
	}
	// Do not infer a fix from silence. Only a passing round on a later
	// hand-in and that reader's own PASS are positive evidence of resolution.
	unknown := map[string]bool{}
	for _, rev := range r.Reviews {
		if rev.Round == latest.N {
			continue
		}
		n, _ := taskdir.ParseName(rev.Seat)
		n.Round = latest.N
		next := follow[n.String()]
		for i := range rev.Findings {
			f := &rev.Findings[i]
			if f.State == "dismissed" {
				continue
			}
			f.FollowUp, f.FollowUpSHA = latest.N, latest.Sha
			f.State = "unknown"
			if !taskdir.ValidSHA(latest.Sha) {
				continue
			}
			if latest.Sha != v.Sha && latest.Outcome == taskdir.RoundPass && next == taskdir.VerdictPass {
				f.State = "resolved"
			}
			if repeated[f.Key] {
				f.State = "unresolved"
			}
			if f.State == "unknown" {
				unknown[n.String()] = true
			}
		}
	}
	// An unknown follow-up depends on its reader, and on every reader of a
	// round that did not pass.
	if len(unknown) > 0 {
		for _, seat := range t.Readers(latest.N) {
			if unknown[seat] || latest.Outcome != taskdir.RoundPass {
				for _, gap := range later[seat] {
					r.Partial = append(r.Partial, fmt.Sprintf("%s (round %d on %s)", gap, latest.N, latest.Sha))
				}
			}
		}
	}
	return r
}

func (t *Task) reviewEvidence(rd taskdir.Round, seat string, gaps *[]string) ReviewEvidence {
	d := t.SeatDir(seat)
	m, err := d.ReadMark()
	rev := ReviewEvidence{Round: rd.N, Outcome: rd.Outcome, Seat: seat}
	if err == nil {
		rev.Verdict = m.Verdict
	}
	gap := func(why string) { *gaps = append(*gaps, seat+": "+why) }
	switch {
	case errors.Is(err, fs.ErrNotExist):
		gap("missing verdict")
	case err != nil:
		gap("unreadable verdict")
	case m.Verdict == taskdir.VerdictPass:
	case m.Verdict == taskdir.VerdictFail:
		items, err := t.findingBody(seat, m)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			gap("missing FAIL body")
		case err != nil:
			gap("unreadable FAIL body")
			return rev
		case len(items) == 0:
			gap("unstructured FAIL")
		}
		if len(items) <= 1 {
			x, err := d.ReadDismissal()
			rev.Dismissed = err == nil && t.validDismissal(rd, seat, m, x)
		}
		all := len(items) > 0
		for _, item := range items {
			f := ReviewFinding{Finding: item, Key: findingKey(seat, rd.N, item), State: "unresolved"}
			f.Text = redact.Text(esc.Strip(f.Text))
			f.Path = redact.Text(esc.Strip(f.Path))
			x, err := d.ReadFindingDismissal(item.ID)
			if rev.Dismissed || err == nil && x.Finding == item.ID && t.validDismissal(rd, seat, m, x) {
				f.State = "dismissed"
			} else {
				all = false
			}
			rev.Findings = append(rev.Findings, f)
		}
		rev.Dismissed = rev.Dismissed || all
	case m.Verdict == taskdir.VerdictAbsent || m.Verdict == taskdir.VerdictBlocked:
		gap(string(m.Verdict))
	default:
		gap("unknown verdict")
	}
	return rev
}
