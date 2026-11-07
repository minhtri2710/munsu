package task

// PluginContext is a tick hook's context.
func (t *Task) PluginContext(e Env) map[string]any {
	c := map[string]any{"task": t.ID, "project": t.Project, "primary": e.Config.Projects[t.Project].Path, "base_branch": t.BaseBranch}
	if hs := t.HandinSeat(); hs != "" {
		c["branch"] = t.Branch(hs)
	}
	return c
}

// CommandContext is a plugin command's context.
func (t *Task) CommandContext(e Env) (map[string]any, error) {
	rs, err := t.dir.Rounds()
	if err != nil {
		return nil, err
	}
	rows := []map[string]any{}
	for _, r := range rs {
		rows = append(rows, map[string]any{"n": r.N, "sha": r.Sha, "outcome": string(r.Outcome)})
	}
	c := t.PluginContext(e)
	c["rounds"] = rows
	return c, nil
}
