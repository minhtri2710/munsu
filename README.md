# munsu

munsu is a CLI that drives coding-agent harnesses in tmux, herdr or Rex panes. It starts agent
seats from adapter files, runs writers in the project's checkout or, when configured, in their
own trees, relays messages, runs review rounds, and recovers after a crash. Without plugins it
is purely local: writers commit, a round of readers decides on the sha, and the Human, or the
lead, integrates the branch with git, gh or gh-axi. Outside integrations, such as a forge or an
external worktree provider, are plugins.

Pre-release. `munsu --help` lists the commands: `init`, `start`, `spawn`, `ls`, `dashboard`,
`attach`, `send`, `inbox`, `done`, `review`, `stop`, `doctor`, `plugin` and more. `munsu skill`
prints the guide for the agent that leads tasks. No task starts until the home's watcher runs:
`munsu service install`, or `munsu watch` in the foreground where no user manager should run it.

munsu's home (`~/.munsu`) must be on a local POSIX filesystem, for its locks, hard links and change
detection. On one with an attribute cache (NFS, SMB, sshfs, a VM bind mount) the watcher can see mail, requests, hand-ins and seat changes late.

See the [documentation](docs/README.md) for the architecture, runtime flows, configuration, and local development.

## Install

Requires Go 1.27.2 or newer.

```sh
go install github.com/minhtri2710/munsu@latest
```

The repo is private, so set `GOPRIVATE=github.com/minhtri2710/munsu` first.

To uninstall, run `munsu stop` on every task, then remove the watcher service, munsu's home and
the binary `go install` placed:

```sh
munsu service uninstall
rm -rf ~/.munsu
rm "$(go env GOBIN)/munsu"         # when GOBIN is set
rm "$(go env GOPATH)/bin/munsu"    # when GOBIN is unset
```

`munsu --version` prints the module version and commit from Go's VCS stamp. A build without one
(`-buildvcs=false`, a source tarball) takes them from the linker:

```sh
go build -ldflags "-X github.com/minhtri2710/munsu/internal/cli.buildVersion=v0.1.0 -X github.com/minhtri2710/munsu/internal/cli.buildCommit=$(git rev-parse HEAD)" .
```
