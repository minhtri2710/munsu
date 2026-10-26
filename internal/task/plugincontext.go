package task

// PluginContext is a tick hook's context (§9): the task, its project and primary, the base
// branch, and the hand-in seat's branch when the layout has a hand-in seat.
func (t *Task) PluginContext(e Env) map[string]any {
	c := map[string]any{"task": t.ID, "project": t.Project, "primary": e.Config.Projects[t.Project].Path, "base_branch": t.BaseBranch}
	if hs := t.HandinSeat(); hs != "" {
		c["branch"] = t.Branch(hs)
	}
	return c
}

// CommandContext is a plugin command's context: PluginContext plus the round rows, an unended
// round's outcome being open.
func (t *Task) CommandContext(e Env) (map[string]any, error) {
	rs, err := t.Rounds()
	if err != nil {
		return nil, err
	}
	rows := []map[string]any{}
	for _, r := range rs {
		outcome := r.Outcome
		if outcome == "" {
			outcome = "open"
		}
		rows = append(rows, map[string]any{"n": r.N, "sha": r.Sha, "outcome": outcome})
	}
	c := t.PluginContext(e)
	c["rounds"] = rows
	return c, nil
}
