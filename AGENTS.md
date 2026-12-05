# AGENTS.md

munsu is a Go CLI. The code, its tests and the PR body are the contract.

## Commands

```sh
go build ./...
go vet ./...
gofmt -l .          # must print nothing
go test -race ./...
```

No hosted CI runs. The lanes run these checks and the e2e selections, each on one exact full sha
from a `git archive`, never the checkout: `sh scripts/lanes/linux.sh <sha> [e2e]` and
`sh scripts/lanes/darwin.sh <sha> [mac|e2e|all] [tag]`. Read a script's header for its
prerequisites, logs and what a run may touch before running it. `go test -race ./...` includes
`./e2e`, which starts tmux servers and fake seats under `/tmp/munsu-e2e.*`.

## Rules

- **Commits.** Conventional Commits: a `type: subject` or `type(scope): subject` line of at
  most 72 characters, imperative, no trailing period. munsu's usual types are `feat`, `fix`,
  `refactor`, `perf`, `test`, `docs` and `chore`; a scope names the package or area, e.g.
  `fix(stop): ...`. Then a blank line and a body saying why; `feat`, `fix`, `refactor` and
  `perf` always carry one. Trailers go last. A message git writes itself (`Merge ...`,
  `Revert ...`, `fixup!`, `squash!`, `amend!`) is exempt, so a local merge keeps
  `Merge branch '...'`. `sh scripts/commit-msg.sh main..<sha>` checks a branch.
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
- **Dependencies.** Only the modules in `allowedDeps` of `deps_test.go`, which fails on any other
  direct require. Ask the Human before adding one.
- **Review.** A reviewer checks the change against the code, the tests and the PR body.
- **Self-merge.** The agent merges a munsu PR itself once a `/code-review` or open-code-review
  run on that exact head leaves no finding open and the local lanes pass; if either is missing,
  it asks. New refusals and
  scope stay with the Human, who may revoke this at any time.
- **Comments.** Only where the code cannot say it.
- **Pty captures.** Capture munsu screens only through `scripts/pty-capture.sh`; it refuses
  to run munsu against the real HOME or with `HERDR_*` set.
- **No compat.** Pre-release: no shims, aliases, fallbacks or dual paths. Change the
  interface and update every caller.
