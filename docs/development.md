# Development

The checks every change runs are in [`AGENTS.md`](../AGENTS.md) under Commands. Besides Go **1.27.4 or newer** (see [`go.mod`](../go.mod)) and Git, the tests need tmux for the tmux tests and `lsof` for teardown checks.

For a standalone CLI binary, run `go build -o <path> .`. For a quicker check without race instrumentation, run `go test ./...`; the full suite still includes E2E and can take several minutes. Package tests live beside the Go sources, and [`e2e/`](../e2e) builds the real CLI and exercises it with sandbox homes, pane hosts, and fake harnesses.

The browser workbench has a Playwright suite in [`e2e/browser/`](../e2e/browser) with its run instructions in [`e2e/browser/README.md`](../e2e/browser/README.md); it is not part of `go test`. See [Browser workbench](workbench.md).

## If a process holds a test tree open

E2E roots are created under hard-coded `/tmp/munsu-e2e.*`, so changing `TMPDIR` alone does not move them. On a managed Linux runner, a repo indexer can start `git cat-file` in one of those trees. The teardown check then refuses with `a process has its cwd in a tree` instead of removing a tree still in use. See [the E2E temp-root setup](../e2e/e2e_test.go) and [`cwdFree`](../internal/task/stop_own.go).

If you have permission to create a private Linux mount namespace, bind a fresh local directory over `/tmp` **inside that namespace only**. This keeps the test roots out of the runner's shared `/tmp`, without changing the code or stopping other processes:

```sh
mkdir -p "$HOME/.cache/munsu-tests"
test_tmp=$(mktemp -d "$HOME/.cache/munsu-tests/tmp.XXXXXXXX")
chmod 1777 "$test_tmp"
sudo unshare -m sh -c '
  mount --make-rprivate / &&
  mount --bind "$1" /tmp &&
  exec sudo -u "$2" env HOME="$3" PATH="$4" go test -race -count=1 -timeout 30m ./...
' sh "$test_tmp" "$(id -un)" "$HOME" "$PATH"
```

Run local demos in a sandbox `HOME`, not against the home holding real tasks. Capture munsu screens only through [`scripts/pty-capture.sh`](../scripts/pty-capture.sh), which refuses the real `HOME` and a set `HERDR_*`.

## Platform lanes

For heavier checks, [`scripts/lanes/linux.sh`](../scripts/lanes/linux.sh) runs the Linux unit lane in a dedicated Colima profile, or the tmux E2E lane with the `e2e` argument. [`scripts/lanes/darwin.sh`](../scripts/lanes/darwin.sh) runs the Darwin lane selections. Both take an exact full Git SHA and test its archive rather than the working tree. Each script's header gives its prerequisites, selectors, log paths, and cleanup boundaries; read it before running the script.
