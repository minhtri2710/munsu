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

Heavy lanes (linux and darwin on beos-max, plus local e2e) run from scripts/lanes/; see scripts/lanes/README.md.

## Rules

- **Spec.** The spec holds intent, invariants, refusals with their Words, and external
  contracts; never output wording, JSON field lists, flags, help text, shipped-file contents,
  test plans or history. Each rule appears once, in its owning section, cited as `§N Name`.
- **Words.** A commit that adds or widens a refusal, including a new `refuse` path in a
  first-party plugin, carries a `Words:` trailer: grantor, channel, verbatim quote, e.g.
  `Words: Human, typed, 2026-10-19: "..."`. The same commit adds its R row to spec §12, and a
  W row for new words. Ids are append-only: never renumber or reuse an `R-n` or `W-n`. No
  words, no refusal.
- **Refusal tests.** Each R row names its test table. That shared table gives each refusal two
  rows, one blocking and one for the nearest valid case.
- **Test growth.** Extend an existing test or table row before adding a new test; a closeout
  reports the net test-line change with a reason, and a reviewer files an unneeded or duplicate
  test as a finding.
- **Assertions.** Tests assert the exit code, the refusal id and key tokens, not whole sentences.
  Data-safety text is the exception.
- **Dependencies.** Only these: cobra (with its `pflag` flag types), `charm.land/lipgloss/v2`
  (with its `table`, `tree` and `list`), `charm.land/huh/v2`, `charm.land/bubbletea/v2`,
  `charm.land/bubbles/v2` (whose `progress` brings `github.com/charmbracelet/harmonica`),
  `golang.org/x/term`, `go.yaml.in/yaml/v3` (spec §12 W-13, W-17, W-20, W-54, W-81, W-92, W-93).
- **Self-merge.** The agent merges a munsu PR itself once an independent reviewer has passed
  that exact head and the local lanes pass; if either is missing, it asks. Spec content, new
  refusals and scope stay with the Human, who may revoke this at any time (spec §12 W-19).
- **Comments.** Only where the code cannot say it.
- **Pty captures.** Capture munsu screens only through `scripts/pty-capture.sh`; it refuses
  to run munsu against the real HOME or with `HERDR_*` set.
- **No compat.** Pre-release: no shims, aliases, fallbacks or dual paths. Change the
  interface and update every caller.
