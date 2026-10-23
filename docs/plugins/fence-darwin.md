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
project's `fence: off`, and readers need the per-role opt-in (W2). `init` and `doctor` print
the line, as they do on darwin when this plugin is disabled.

**Invariants:**
1. **Write roots.** Seats write only the context's write roots. Everything else is read-only,
   including `~/.munsu` and its plugins. The deny-read set is unreadable.
2. **Git dirs.** The profile ports the legacy denies (`profile.go:139-200`, `511-545`) for
   every tree's git dir:
   - `config`, `hooks/`, `info/` and `packed-refs`;
   - every ref except the seat's own branch;
   - linked-worktree admin files;
   - unlinking or renaming the tree, its ancestors, or the ancestors of the primary, the
     common dir and the home;
   - reflog writes other than appends;
   - (W3) unlinking pack files or loose objects, and any write to `objects/info/`.
3. **Credentials.** Reads are denied for:
   - `~/.ssh`, `~/.gnupg`, `~/.aws`, `~/.kube`, `~/.azure` and `~/.docker`;
   - `~/.password-store`, `~/.config/gcloud`, `~/.netrc` and `~/.git-credentials`;
   - `~/.npmrc` and `~/.pypirc`;
   - `~/.config/gh` and the Human's `$GH_CONFIG_DIR`;
   - `~/.munsu/secrets/` (words: pending Human approval of this spec).

   Unix-socket connects are denied except DNS and the seat's own TMPDIR.
4. **S1, sockets.** Ported from legacy G1149 and widened.
   ```
   (deny file-write-unlink (vnode-type SOCKET))
   (allow file-write-unlink (vnode-type SOCKET) (subpath "<seat TMPDIR>"))
   (deny file-write* (subpath "/private/tmp/tmux-<uid>") (subpath "<resolved $TMUX_TMPDIR>/tmux-<uid>"))
   (deny file-write-unlink (subpath "/private/tmp/cc-socks"))
   (deny file-write-unlink (literal <each ancestor of those dirs, "/" excluded>))
   ```
5. **S2, signals.**
   ```
   (deny signal)
   (allow signal (target same-sandbox))   ; probed: (target others) and (target pgrp) do NOT block outside processes
   ```
6. **S3, LaunchServices and AppleEvents** (J's rule first, K's prefix layer second).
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
`hosts.yml`, or a `GH_TOKEN` or `GITHUB_TOKEN` in the seat (words: pending Human approval of
this spec). Keychain storage never fails it:
the `gh auth token` keychain probe was dropped under the keychain words ("này chỉ là workflow
sao lại liên quan keychain?"). Every step fits inside the core's 60s `seat_probe` cap.
`git credential fill` must return nothing (words: §12, "Không bao giờ (Recommended)"). It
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

The words deleting the git shim and the shell lexer, and the denial of the MUNSU_SEAT merge
refusal, rest on this plugin at `strict` or `standard`. Both also rest on the keychain
premise above, which holds only for setups where gh keeps its token in `hosts.yml`.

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

**Words records.**
- `Words: Human, typed, 2026-10-19: "hỏi concil xem" (council 3/3)`: delete the git shim and
  the shell lexer, if the invariants hold. The condition spans core (isolate, the git rule),
  `fence-darwin` (invariants 1-6), and the keychain premise (Push and merge, above).
- `Words: Human, typed, 2026-10-19: "này chỉ là workflow sao lại liên quan keychain?"`: no
  keychain checks.
- `Words: Human, typed, 2026-10-19: "Token gh chỉ-đọc cho seat (Recommended), Ba mức fence theo project"`:
  the fence levels. The read token half is void: no `github` plugin (Human, 2026-10-22, §12).
- `Words: Human, typed, 2026-10-19: "Plugin `fence-darwin`, bật mặc định trên mac (Recommended)"`.
- `Words: Human, typed, 2026-10-19: "hỏi concil xem" (council 2/3 deny: env-unset bypass; the fence's gh deny is the real boundary)`:
  no MUNSU_SEAT merge refusal. Premise: the fence's gh deny, and no gh token in the keychain.
- `Words: Human, typed, 2026-10-19: "hỏi concil xem" (council 2/3: D, F)`: the gh credential
  read deny. Its keychain refusal was removed by the keychain words above.
- `Words: Human, typed, 2026-10-19: "hỏi concil xem" (council 3/3: G, H, I)`: W3, pack,
  loose-object and `objects/info` denies.
- `Words: Human, typed, 2026-10-19: "hỏi concil xem" (council 3/3: J, K, L)`: S1, socket
  unlink and tmux-dir denies.
- `Words: Human, typed, 2026-10-19: "hỏi concil xem" (council 3/3: J, K, L)`: S2, signals
  only within the seat's sandbox.
- `Words: Human, typed, 2026-10-19: "hỏi concil xem" (council 3/3: J, K, L)`: S3, `lsopen`,
  `appleevent-send` and the mach-lookup prefix deny.
- `Words: Human, typed, 2026-10-19: "Chặn (Recommended)"`: seats cannot read other seats'
  `inbox/` or `work/`.
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Không bao giờ (Recommended)"`:
  `seat_probe` fails when `git credential fill` returns anything, a token already in the
  composed env included.

Spec approval:
- `Words: Human, typed, 2026-10-19: "oki cho teammate chạy làm đi, xóa nhưng các cũ đi"`: the Human's approval of this plugin
  spec, the words for exactly these refusals, each marked "words: pending Human approval of
  this spec":
  - invariant 3: the read deny on `~/.munsu/secrets/`;
  - `seat_probe`: a stray `GH_TOKEN` or `GITHUB_TOKEN` in the seat.
