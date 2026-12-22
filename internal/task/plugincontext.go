package task

import "github.com/minhtri2710/munsu/sdk"

func (t *Task) hookContext(primary string) sdk.TaskContext {
	return sdk.TaskContext{BaseBranch: t.BaseBranch, Primary: primary, Project: new(t.Project), Task: t.ID}
}

func (t *Task) startContext(primary string) sdk.TaskContext {
	c := t.hookContext(primary)
	c.BaseSha, c.Layout = new(t.BaseSha), new(t.Layout.Name)
	return c
}

func (t *Task) DoneContext(e Env, seat, sha, summary string) sdk.TaskContext {
	c := t.hookContext(e.Config.Projects[t.Project].Path)
	c.Project = nil // Done has no project key in v1.
	c.Seat, c.Branch, c.Sha = new(seat), new(t.Branch(seat)), new(sha)
	c.SeatText = &sdk.SeatText{Summary: summary}
	return c
}

func (t *Task) TickContext(e Env) sdk.TaskContext {
	c := t.hookContext(e.Config.Projects[t.Project].Path)
	if hs := t.HandinSeat(); hs != "" {
		c.Branch = new(t.Branch(hs))
	}
	return c
}

func (t *Task) CommandContext(e Env) (sdk.TaskContext, error) {
	rs, err := t.dir.Rounds()
	if err != nil {
		return sdk.TaskContext{}, err
	}
	c := t.TickContext(e)
	c.Rounds = make([]sdk.Round, len(rs))
	for i, r := range rs {
		c.Rounds[i] = sdk.Round{N: r.N, Outcome: string(r.Outcome), Sha: r.Sha}
	}
	return c, nil
}
