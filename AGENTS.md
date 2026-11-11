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

Heavy lanes test one exact full sha from a `git archive`, never the checkout, on this host:

```sh
sh scripts/lanes/linux.sh <sha>              # unit lane in colima profile ci; `<sha> e2e` for tmux e2e
sh scripts/lanes/darwin.sh <sha> [mac|e2e|all] [tag]   # darwin lanes, logs in ~/.paseo/reports/munsu/darwin-lanes/<sha7>-<tag>
```

They need tmux, herdr, jq, go, and for `linux.sh` colima and docker; `linux.sh` creates profile `ci`
(2 cpu, 4 GiB, 30 GiB) if missing, starts it, and stops it when it is the last holder of the shared
`~/.paseo/locks/colima-ci`. Logs: `~/.paseo/reports/munsu/linux/`. Run one darwin lane at a time.
Agents may not run rex, so the rex selection never runs (`rex: NOT RUN`). The tmux e2e selection
skips the herdr, rex and gate tests; a new top-level e2e test owned by herdr, rex or a gate joins the
`-skip` list and its own list in `scripts/lanes/e2e-select.sh`.

A darwin run touches only `~/.cache/munsu-lanes/<sha7>-<pid>`, its `TMPDIR`
(`$DARWIN_USER_TEMP_DIR`m.<pid>), the e2e suite's `/tmp/munsu-e2e.*`, the tmux and herdr servers
on sockets in those dirs, the go module cache, `~/.paseo/locks/munsu-darwin` and its log dir. A linux run touches only colima profile `ci`, the shared
`~/.paseo/locks/colima-ci` and `munsu-linux-slots`, and containers named `munsu-linux-*` through `docker --context colima-ci`; never colima `default`, the global docker
context, another project's files, containers or processes, or a server the run did not start.
Signal only processes the run recorded, never `pkill` or `killall`.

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
