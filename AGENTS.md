# AGENTS.md

munsu is a Go CLI. The code, its tests and the PR body are the contract.

## Commands

```sh
go build ./...
go vet ./...
gofmt -l .          # must print nothing
go test -race ./...
```

CI runs the last three on ubuntu and macos, with tmux installed. `go test -race ./...` includes
`./e2e`, which starts tmux servers and fake seats under `/tmp/munsu-e2e.*`.

Heavy lanes test one exact full sha from a `git archive`, never the checkout:

```sh
zsh scripts/lanes/chain.sh <checkout> <full sha> <tag> [e2e|linux]   # linux lane, then e2e here
sh scripts/lanes/linux.sh <sha>                                      # linux lane on beos-max
sh scripts/lanes/darwin.sh <sha> all <tag>                           # darwin lanes on beos-max
```

`<tag>` (letters, digits, `.`, `_`, `-`) names the run's log dir `<sha7>-<tag>`, in a dir under
`~/.paseo/reports/munsu/`. The lanes need ssh to `beos-max` (BatchMode), colima profile `ci`
there for `linux.sh`, and for `chain.sh` ssh to `prod-vm` (BatchMode; `prod-health.sh` runs only
its `status`) and a `prod-health.sh` container list in `~/.config/munsu-lanes/prod-containers`:
chain.sh stops when production is unhealthy, unreachable or unconfigured.

Run one darwin lane at a time. The tmux e2e selection skips the herdr, rex and gate tests; a new
top-level e2e test owned by herdr, rex or a gate joins the `-skip` list and its own list in
`scripts/lanes/e2e-select.sh`.

On beos-max a run touches only `~/munsu-lanes`, its own per-run temp dirs, the e2e suite's
`/tmp/munsu-e2e.*`, the user-level brew tmux that `~/munsu-lanes/bin/tmux` links to, and colima
profile `ci` through `linux.sh`; never colima `default`, another project's files, containers or
processes, or a server the run did not start. Signal only processes the run recorded, never
`pkill` or `killall`.

## Rules

- **Words.** A commit that adds or widens a refusal, including a new `refuse` path in a
  first-party plugin, carries a `Words:` trailer: grantor, channel, date, then the words
  restated as an English imperative brief (goal, scope in and out, acceptance, limits,
  assumptions marked), never a verbatim quote, e.g. `Words: Human, typed, 2026-10-19: Refuse
  ...`. No words, no refusal.
- **Refusal tests.** Each refusal's test table gives it two rows, one blocking and one for the
  nearest valid case.
- **Test growth.** Extend an existing test or table row before adding a new test; a closeout
  reports the net test-line change with a reason, and a reviewer files an unneeded or duplicate
  test as a finding.
- **Assertions.** Tests assert the exit code and key tokens, not whole sentences.
  Data-safety text is the exception.
- **Dependencies.** Only these: cobra (with its `pflag` flag types), `charm.land/lipgloss/v2`
  (with its `table`, `tree` and `list`), `charm.land/huh/v2`, `charm.land/bubbletea/v2`,
  `charm.land/bubbles/v2` (whose `progress` brings `github.com/charmbracelet/harmonica`),
  `golang.org/x/term`, `go.yaml.in/yaml/v3`.
- **Review.** A reviewer checks the change against the code, the tests and the PR body.
- **Self-merge.** The agent merges a munsu PR itself once an independent reviewer has passed
  that exact head and the local lanes pass; if either is missing, it asks. New refusals and
  scope stay with the Human, who may revoke this at any time.
- **Comments.** Only where the code cannot say it.
- **Pty captures.** Capture munsu screens only through `scripts/pty-capture.sh`; it refuses
  to run munsu against the real HOME or with `HERDR_*` set.
- **No compat.** Pre-release: no shims, aliases, fallbacks or dual paths. Change the
  interface and update every caller.
