# munsu

<p align="center"><img src="docs/images/munsu-mascot.png" alt="Munsu — Shin Angyo Onshi / Ám Hành Ngự Sử" width="600"></p>

munsu is a CLI that drives coding-agent harnesses in tmux or herdr panes. It starts agent
seats from adapter files, runs writers in the project's checkout or, when configured, in their
own trees, relays messages, runs review rounds, and recovers after a crash. Without plugins it
is purely local: writers commit, a round of readers decides on the sha, and the Human, or a
lead outside the fence, integrates the branch with git, gh or gh-axi. Outside integrations,
such as a forge, an OS fence or a worktree provider, are plugins.

## Status

Pre-release. munsu is built from [the spec](docs/spec.md); `munsu --help` lists its
commands.

## Install

```sh
go install github.com/minhtri2710/munsu@latest
```

The repo is private until M4, so set `GOPRIVATE=github.com/minhtri2710/munsu` first.

To uninstall, run `munsu stop` on every task, then remove munsu's home and the binary
`go install` placed:

```sh
rm -rf ~/.munsu
rm "$(go env GOBIN)/munsu"         # when GOBIN is set
rm "$(go env GOPATH)/bin/munsu"    # when GOBIN is unset
```

`munsu --version` prints the module version and commit from Go's VCS stamp. A build without one
(`-buildvcs=false`, a source tarball) takes them from the linker:

```sh
go build -ldflags "-X github.com/minhtri2710/munsu/internal/cli.buildVersion=v0.1.0 -X github.com/minhtri2710/munsu/internal/cli.buildCommit=$(git rev-parse HEAD)" .
```

## Plugins

First-party plugin specs live in [docs/plugins/](docs/plugins/).
