# Deployment

How to run munsu on a host where it must keep working: its filesystem, its watcher, a backup, and
what to do with a task that is stuck. Each munsu home is `$HOME/.munsu`; see
[State on disk](state.md) for what lives there.

## Filesystem

Put the home on a local POSIX filesystem. munsu relies on `flock` locks, hard links, atomic renames
and change detection. On a filesystem with an attribute cache (NFS, SMB, sshfs, a VM or container
bind mount from the host) the watcher can see mail, requests, hand-ins and seat changes late. A
container's own writable layer or a named volume is local; a bind mount of a host directory
through a VM (Docker Desktop, colima) is not.

## Watcher

No task starts, spawns or restarts a seat until the home's watcher is ready, and mail and hand-ins
wait for it. When no watcher runs and no service is registered for the home, a lead's `munsu start`
(`--dry-run` only says it would), `review`, `restart`, `spawn` or `schedule run` starts `munsu watch` in the
background in a session of its own, logging to `watch.log`, waits up to 30s for it to be ready,
and prints its pid; it runs until killed or the machine restarts. A registered service that is
not running is never raced: those commands name `munsu service restart` instead.

- **On a workstation**, `munsu service install` registers the watcher with launchd or
  `systemd --user` and waits until it is ready. `munsu service status` shows its registration and
  readiness; `munsu service restart` replaces it, for example after installing a new binary.
- **In a container, CI or a sandbox `HOME`**, where no user manager should run it, run
  `munsu watch` in the foreground under the container's supervisor (its init, `tini`, s6,
  supervisord), with restart on exit. It runs until `SIGTERM`, `SIGHUP` or Ctrl-C and logs to
  stderr. Run one per home: another `munsu watch` waits for `watch.lock`.

`munsu ls` notes a stopped or stale watcher, and `send`, `done` and `status` warn when they queue
for one that is not ready. `munsu doctor` checks tools, the host, the provider, plugins and stuck
state. With `munsu serve` running, `GET /v1/health` reports `watcher` and its last heartbeat
`watcher_beat`, for a probe from outside (see [HTTP API](api.md)).

## Web service

`munsu service install web` registers `munsu serve` with the same user manager, so the
[workbench](workbench.md) comes up at login and after a crash. It is a service of its own: a home
gets it only by this command, and it needs no watcher service. `status`, `restart` and `uninstall` take
`web` too. Without it, `status` shows both, `restart` restarts the watcher and then the web, and
`uninstall` removes the watcher only.

- **Loopback only.** It runs `munsu serve` with no flags, on `127.0.0.1:7373`. For `--lan`, webhooks or
  another port, run `munsu serve` yourself instead.
- **One at a time.** Install refuses while another `munsu serve` of the home runs or another program
  has the port, and says how to find it. munsu ends neither. At login the service waits for the port
  and logs that to `serve.log`.
- **Chats go on.** An agent in a turn outlives a restart, a crash or a kill of the service, and the next
  serve takes it back. One between turns is ended, and started again when it is needed.
- **What it gets from your shell.** The registration holds `HOME`, `PATH`, `LANG`, `LC_*`,
  `HERDR_SOCKET_PATH` and `REX_SERVER`, as the watcher's does, and no other variable. An API key or
  another setting that only your shell exports is therefore missing in a chat's agent: sign the agent
  in so that it keeps its login in its own files. After `PATH` changes, install again.

## Local desktop bundles

From the repository root, run `sh scripts/package-desktop.sh` with Go and the module cache
available. It builds for the local architecture (or set `GOARCH=amd64` or `arm64`). Nothing
is installed. The macOS bundle is not signed with a distribution identity or notarized;
Gatekeeper may block it. Linux needs a graphical session with `xdg-open`.

Keep the files in each platform directory together. On macOS run
`./dist/macos/munsu.command` in Terminal. On Linux run `./dist/linux/munsu-desktop` in a
terminal. The launch was tested only with a test opener, not through Finder, `open` or a browser. The Linux package was cross-built, not run.

The launcher runs its sibling `munsu serve --listen 127.0.0.1:0 --parent-stdin`, **not the
watcher**. Use the [watcher](#watcher) separately. If tmux, git or an agent is missing,
check the PATH in that terminal. The launcher never reads shell profiles. It opens the
workbench's address in the default browser and prints it in the terminal.
Do not install the web app from this random port; use a fixed-port serve instead.

Closing the browser window does not stop serve; reopen the address printed in the terminal.
Quit the launcher with Ctrl-C to terminate its child. The parent-only stdin pipe closes even
on a hard kill, so serve shuts down then too.

## Phones on the LAN

The [Windows client](../cmd/munsu-client/README.md) uses the same pairing for activity
and send.

The [browser workbench](workbench.md) that `munsu serve` offers at `/` is described there. `munsu serve` listens only on loopback unless you pass `--lan`. Without it, a `--listen` address
that is not loopback is refused. `munsu serve --lan` opens the workbench to phones and other
devices on the same network:

- **HTTPS only.** It opens one TLS listener, on `0.0.0.0:7373` unless you pass `--listen`. No
  plain HTTP listener and no redirect run. The certificate is self-signed (ECDSA P-256) and lives
  in `~/.munsu/tls/` (`cert.pem`, plus `key.pem` with mode `0600`). munsu makes it on first use
  and keeps it until it is about to expire (30 days left) or no longer covers the advertised
  address. serve prints its SHA-256 fingerprint at every start; on the device, check that the
  browser's certificate warning shows the same fingerprint before you continue.
- **Advertised address.** This is `--lan-host` if you give it, else a private (RFC 1918) IPv4
  address of an interface that is up. serve refuses to start when it finds no such address.
- **Pairing.** serve prints a QR code of `https://<host>:<port>/pair?code=<code>` with its expiry.
  The code is random, works once, and expires after 5 minutes. Opening the link shows a confirm
  page with a device name, so a link preview cannot use the code up. Confirming gives the device
  its own token in an `HttpOnly`, `Secure`, `SameSite=Strict` cookie. munsu keeps only the
  token's SHA-256, in `~/.munsu/devices.yaml`. Repeated wrong codes from one address are refused
  for a minute. To mint more codes, open the workbench's **Devices** page on this machine
  (loopback) and use **Pair a device**. A paired device cannot mint codes.
- **What a device can do.** A paired device gets the workbench. It does not get the HTTP API:
  `/v1/` answers only on loopback.
- **Revoke.** `munsu device list` shows each device's id, name, pairing time and last-seen time.
  `munsu device revoke <id>`, the **Revoke** button on the Devices page, or the device's own sign
  out unpairs it. Its next request is refused, including on a running serve.

Back up or omit `tls/` and `devices.yaml` like `secrets/`. If you lose them, pair again; a new
certificate also means a new fingerprint.

## Backup

The home holds state no remote has: the config, task records, unread mail, review rounds and the
queue. Worktrees under `trees/` hold writers' uncommitted changes.

- **What to copy.** All of `~/.munsu`, without following symlinks. Leave out sockets
  (`tmux.sock`), host-local locks and process records (`watch.lock`, `watch.pid`, `watch.beat`,
  `watch.needs`, `serve.beat`, `spawn.lock`, `queue.lock`, `verify.lock`, `herdr.yaml`, `rex.yaml`), temporary
  paths (`t/`) and rebuildable caches (`cache/`): they describe processes or caches of this host
  and mean nothing after a restore. `watch.log` and `serve.log` are optional. `secrets/` holds API and plugin
  credentials (`api-token`, `webhook-secret`, `notify/ntfy-token`), as do `tls/` and `devices.yaml` (serve's LAN pairing): either encrypt the backup
  accordingly or omit `secrets/` and recreate fresh secrets on restore.
- **Consistency.** The watcher and seats write the home all the time, and a copy taken while they
  do can hold a hand-in or a message half moved. For a consistent copy, stop the watcher first
  (`munsu service uninstall`, or end the supervised `munsu watch`), copy, then start it again
  (`munsu service install`). Seats keep running; what they queue meanwhile waits for the watcher.
  A filesystem snapshot (APFS, ZFS, btrfs, LVM) of the whole home is consistent at one instant and
  can be taken with the watcher running. A file-by-file copy with the watcher running is only a
  best-effort copy.
- **Restore.** Restore into a home with no watcher running, then start one and check the home with
  `munsu doctor` and `munsu ls`. Panes and seat processes are not part of a backup; restart a seat
  that is gone with `munsu restart <id>/<seat>`.

## Stuck tasks

1. **Is it queued?** `munsu queue --json` lists every start that waits, each with `id`, `project`,
   `state` (`ready`, `starting`, `blocked` or `failed`), `after` (its prerequisites) and
   `blocked` (why it waits); `stuck` is true when it never starts by itself, and then `munsu ls`
   and `munsu doctor` name its step, as they do for an unpaused schedule whose last fire failed. A
   prerequisite must exist and finish stopping without discarding its work. `munsu queue cancel <id>` removes an entry before it starts.
2. **Is the watcher ready?** `munsu ls` notes a watcher that is stopped or stale, with its next
   step; `munsu service status` shows its readiness.
3. **What are its seats doing?** `munsu ls <id>` shows its seats, rounds and hand-in;
   `munsu ls <id>/<seat>` a seat's screen, `munsu inbox` the mail waiting for the lead, and
   `munsu doctor` stuck state across the home.
4. **Retire it.** `munsu stop <id> --dry-run` runs the checks before the kills and prints what
   would be stopped. A plain `munsu stop <id>` keeps unmerged branches and refuses while a writer
   has uncommitted changes. Only when the work is to be dropped, preview with
   `munsu stop <id> --discard --dry-run`, read what it would drop, then run
   `munsu stop <id> --discard`: it drops unmerged work and writers' uncommitted changes. A task
   with live children also needs `--children stop` or `--children reparent`.
5. **Clean up.** `munsu gc --dry-run` lists stopped task state older than `--older`; `munsu gc`
   removes it.
