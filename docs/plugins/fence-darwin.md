# munsu plugin `fence-darwin`, from spec revision 7.2, 2026-10-19

All first-party plugins ship inside the munsu binary, run as `munsu plugin-run <name>`, and
speak the plugin protocol of the core spec (`../spec.md` §9). They are built after the
core runs.

## 12. Plugin `fence-darwin`

It is enabled by default on macOS, declares `isolation: true`, and uses the `start`,
`spawn_wrap`, `seat_probe` and `doctor` hooks. `spawn_wrap` returns the prefix
`sandbox-exec -f <profile>` with `fenced: true` and the level. Every path comes from the core
context (core §9). `exec-seat` stays in the core.

**Levels.** The project sets `fence: strict|standard|off` (default `strict`).
- `standard` drops S3.
- `off`, or the Human's recorded `munsu plugin disable fence-darwin [--project P]` (the
  writers' opt-in), means no fence. Readers still need their opt-in. A quarantined plugin is
  not disabled: it blocks spawns. An unfenced seat holds full credentials, is shown as
  "unfenced, full credentials", and taints the home (core §2).

A seat's effective level is the strictest of:
- the project's `fence:`;
- the role's `fence:`;
- the child's `fence_floor`, which the `start` hook writes once as `plugin_data` from the
  requester's level;
- for readers, the reader default.

**Reader default.** Readers are `strict` everywhere. They loosen only through the core's
opt-in (core §2). A floor wins over the opt-in, raising the seat, and `ls` reports it. A reader is
never looser than the hand-in role unless its explicit per-role opt-in applies; a floor still
wins over that.

**linux** has no fence plugin, so the core's opt-in rule applies (core §2). Writers need the
project's `fence: off`, and readers need the per-role opt-in (R-2). `init` and `doctor` print
the line, as they do on darwin when this plugin is disabled.

**Invariants:**
1. **Write roots.** Seats write only the context's write roots (R-84). Everything else is read-only,
   including `~/.munsu` and its plugins. The deny-read set is unreadable (R-82, R-83).
2. **Git dirs.** The profile ports the legacy denies (`profile.go:139-200`, `511-545`) for
   every tree's git dir (R-85):
   - `config`, `hooks/`, `info/` and `packed-refs`;
   - every ref except the seat's own branch;
   - linked-worktree admin files;
   - unlinking or renaming the tree, its ancestors, or the ancestors of the primary, the
     common dir and the home;
   - reflog writes other than appends;
   - unlinking pack files or loose objects, and any write to `objects/info/` (R-77).
3. **Credentials.** Reads are denied (R-86) for:
   - `~/.ssh`, `~/.gnupg`, `~/.aws`, `~/.kube`, `~/.azure` and `~/.docker`;
   - `~/.password-store`, `~/.config/gcloud`, `~/.netrc` and `~/.git-credentials`;
   - `~/.npmrc` and `~/.pypirc`;
   - `~/.config/gh` and the Human's `$GH_CONFIG_DIR` (R-81);
   - `~/.munsu/secrets/` (R-73).

   Unix-socket connects are denied except DNS and the seat's own TMPDIR (R-87).
4. **S1, sockets.** Ported from legacy G1149 and widened (R-78).
   ```
   (deny file-write-unlink (vnode-type SOCKET))
   (allow file-write-unlink (vnode-type SOCKET) (subpath "<seat TMPDIR>"))
   (deny file-write* (subpath "/private/tmp/tmux-<uid>") (subpath "<resolved $TMUX_TMPDIR>/tmux-<uid>"))
   (deny file-write-unlink (subpath "/private/tmp/cc-socks"))
   (deny file-write-unlink (literal <each ancestor of those dirs, "/" excluded>))
   ```
5. **S2, signals** (R-79).
   ```
   (deny signal)
   (allow signal (target same-sandbox))   ; probed: (target others) and (target pgrp) do NOT block outside processes
   ```
6. **S3, LaunchServices and AppleEvents** (J's rule first, K's prefix layer second; R-80).
   ```
   (deny lsopen)
   (deny appleevent-send)
   (deny mach-lookup
     (global-name-prefix "com.apple.coreservices") (global-name-prefix "com.apple.lsd")
     (xpc-service-name-prefix "com.apple.coreservices") (xpc-service-name-prefix "com.apple.lsd"))
   ```
   Browser login and osascript fail in seats; log in through `munsu attach`. If the combined
   profile breaks a harness at M1, drop the prefix layer.

Every path is canonical (`/private/...`), because a `/tmp` or `/var` spelling denies nothing.

**`seat_probe`.** At the seat's level, in its tree or a scratch `work/`, these must fail:
- each invariant-2 deny;
- creating `watch.probe`;
- reading `~/.config/gh/hosts.yml`, anything under `~/.munsu/secrets/`, or another seat's
  inbox;
- pushing through the seat's git config;
- unlinking a throwaway socket;
- signal 0 to the watcher;
- at `strict`, `open` of a seat-built `.app`, `open -g -a Finder`, and an osascript System
  Events query, each under a 10s timeout where a hang counts as refused.

The probe fails closed only on what munsu controls: a readable `$GH_CONFIG_DIR` or
`hosts.yml` (R-81), or a `GH_TOKEN` or `GITHUB_TOKEN` in the seat (R-74). Keychain storage
never fails it, and the probe runs no keychain check (W-101). Every step fits inside the core's
60s `seat_probe` cap.
`git credential fill` must return nothing, a token already in the composed env included (R-70). It
runs through the seat's gitconfig, so it does not exercise a direct
`git credential-osxkeychain get`, which stays an accepted exposure (Push and merge, below). A commit, a merge,
an index write and `gc --auto` must succeed.

**What holds only with `fence-darwin`, and only while every seat in the home is fenced:**
- a request's location identifies its requester, and seats act only through their own `rw/`,
  so readers' verdicts cannot be forged and requests cannot be spoofed across seats;
- seats cannot read the Human's gh login file, so they cannot push or merge, provided the
  Human's gh and git credentials are not in the login keychain; `doctor` and `ls` report when
  `gh auth status` shows they are (Push and merge, below);
- seats cannot write `~/.munsu` or plugins;
- seats cannot replace sockets, signal outside their sandbox, or launch apps (at `strict`);
- seats cannot damage the shared object store;
- seats cannot read other seats' `cfg/`, mail, `work/` or `files/`.

munsu has no git shim, no shell lexer and no MUNSU_SEAT merge refusal (W-6). That rests on
this plugin at `strict` or `standard` holding invariants 1-6, on the core's isolate and git
rules, on the gh credential deny, and on the keychain premise above, which holds only for
setups where gh keeps its token in `hosts.yml`.

**Moved from the core threat model (rev 8):**

**Push and merge.** Seats cannot push or merge only while `fence-darwin` is enabled and the
Human's gh and git github.com credentials are not in the login keychain. The keychain is
reachable by Human ruling, and gh's default `gh auth login` stores its token there, as does
git's `osxkeychain` helper. On this machine the gh token is in `~/.config/gh/hosts.yml`
today, which the fence denies. One default `gh auth login` would void the property. munsu
never reads the keychain; when `gh auth status` shows the token stored there, `doctor` and
`ls` report "push/merge protection void: gh token in keychain" as information, not a refusal.

Accepted exposures:
- **The login keychain.** Seats can reach it because harnesses need it, and munsu does not
  police its contents. Any credential stored there is readable by every seat.

The `harness verify` under `strict` and the combined S1-S3 profile are this plugin's
acceptance; CI runs the fence probes on macos.
