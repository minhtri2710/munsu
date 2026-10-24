# AGENTS.md

munsu v2 is a Go CLI. [docs/spec.md](docs/spec.md) is the approved spec; build what it says.

## Commands

```sh
go build ./...
go vet ./...
gofmt -l .          # must print nothing
go test -race ./...
```

CI runs the last three on ubuntu and macos, with tmux installed.

## Rules

- **Words.** A commit that adds or widens a refusal, including a new `refuse` path in a
  first-party plugin, carries a `Words:` trailer: grantor, channel, verbatim quote, e.g.
  `Words: Human, typed, 2026-10-19: "..."`. No words, no refusal.
- **Refusal tests.** Each refusal gets two rows, one blocking and one for the nearest valid
  case, in one shared table per group.
- **Dependencies.** Only those spec §10 names: cobra (with its `pflag` flag types),
  `charm.land/lipgloss/v2`, `charm.land/huh/v2`, `charm.land/bubbletea/v2`,
  `charm.land/bubbles/v2`, `golang.org/x/term`, `go.yaml.in/yaml/v3`.
- **Comments.** Only where the code cannot say it.
- **Pty captures.** Capture munsu screens only through `scripts/pty-capture.sh`; it refuses
  to run munsu against the real HOME or with `HERDR_*` set.
- **No compat.** Pre-release: no shims, aliases, fallbacks or dual paths. Change the
  interface and update every caller.
