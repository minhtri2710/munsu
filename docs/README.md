# munsu documentation

munsu runs coding agents in terminal panes and coordinates their work through local files. Start with the product [README](../README.md) for installation and `munsu --help` for the current commands.

- [Architecture](architecture.md): processes, package boundaries, and core terms.
- [State on disk](state.md): what lives in `~/.munsu` and which process writes it.
- [Runtime flows](flows.md): starting tasks, delivering mail, reviewing a commit, and showing status.
- [Configuration](configuration.md): projects, pane hosts, harnesses, team layouts, and worktree providers.
- [HTTP API and webhooks](api.md): local task control and signed outbound lifecycle events.
- [Deployment](deployment.md): filesystem, supervising the watcher, backups, and stuck tasks.
- [Development](development.md): test prerequisites, test isolation, and platform lanes.

For an agent leading tasks, run `munsu skill`; its source is [the lead guide](../internal/cli/skill.md). For the instructions embedded in every task brief, see the [seat protocol](../internal/task/protocol.md).
