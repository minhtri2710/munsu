# AGENTS.md

munsu is a pre-release Go CLI. The code, its tests and the branch's commit messages are the
contract.

## Commands

```sh
go build ./...
go vet ./...
gofmt -l .          # must print nothing
go test -race ./...
shellcheck scripts/*.sh scripts/lanes/*.sh
staticcheck ./... && GOOS=linux staticcheck ./...   # lib.sh STV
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
- **Refusal tests.** Each refusal's test table gives it two rows, one blocking and one for the
  nearest valid case.
- **Test growth.** Extend an existing test or table row before adding a new test; a closeout
  reports the net test-line change with a reason, and a reviewer files an unneeded or duplicate
  test as a finding.
- **Assertions.** Tests assert the exit code and key tokens, not whole sentences.
  Data-safety text is the exception.
- **Dependencies.** Only the modules in `allowedDeps` of `deps_test.go`, which fails on any other
  direct require. Ask the Human before adding one. `github.com/a-h/templ` renders the browser
  workbench (`internal/web`); its generated `_templ.go` files are committed, so a build needs no
  templ CLI. After editing a `.templ` file run `go generate ./internal/web/...`. The workbench's
  browser assets (htmx, htm with Preact inside, xterm.js and its fit addon) are vendored under
  `internal/web/static/vendor` and pinned by SHA-256 in `internal/web/vendor.pins`.
