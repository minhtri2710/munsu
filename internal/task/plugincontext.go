package task

import "github.com/minhtri2710/munsu/internal/taskdir"

// HookContext is the v1 context shared by start, done, tick and command calls.
// Fields follow the original JSON key order; nil means absent, not empty.
type HookContext struct {
	BaseBranch string        `json:"base_branch"`
	BaseSha    *string       `json:"base_sha,omitempty"`
	Branch     *string       `json:"branch,omitempty"`
	Layout     *string       `json:"layout,omitempty"`
	Primary    string        `json:"primary"`
	Project    *string       `json:"project,omitempty"`
	Rounds     []hookRound   `json:"rounds,omitzero"`
	Seat       *string       `json:"seat,omitempty"`
	SeatText   *hookSeatText `json:"seat_text,omitempty"`
	Sha        *string       `json:"sha,omitempty"`
	Task       string        `json:"task"`
}

type hookRound struct {
	N       int             `json:"n"`
	Outcome taskdir.Outcome `json:"outcome"`
	Sha     string          `json:"sha"`
}

type hookSeatText struct {
	Summary string `json:"summary"`
}

func (t *Task) hookContext(primary string) HookContext {
	return HookContext{BaseBranch: t.BaseBranch, Primary: primary, Project: new(t.Project), Task: t.ID}
}

func (t *Task) startContext(primary string) HookContext {
	c := t.hookContext(primary)
	c.BaseSha, c.Layout = new(t.BaseSha), new(t.Layout.Name)
	return c
}

func (t *Task) DoneContext(e Env, seat, sha, summary string) HookContext {
	c := t.hookContext(e.Config.Projects[t.Project].Path)
	c.Project = nil // Done has no project key in v1.
	c.Seat, c.Branch, c.Sha = new(seat), new(t.Branch(seat)), new(sha)
	c.SeatText = &hookSeatText{Summary: summary}
	return c
}

func (t *Task) TickContext(e Env) HookContext {
	c := t.hookContext(e.Config.Projects[t.Project].Path)
	if hs := t.HandinSeat(); hs != "" {
		c.Branch = new(t.Branch(hs))
	}
	return c
}

func (t *Task) CommandContext(e Env) (HookContext, error) {
	rs, err := t.dir.Rounds()
	if err != nil {
		return HookContext{}, err
	}
	c := t.TickContext(e)
	c.Rounds = make([]hookRound, len(rs))
	for i, r := range rs {
		c.Rounds[i] = hookRound{N: r.N, Outcome: r.Outcome, Sha: r.Sha}
	}
	return c, nil
}
