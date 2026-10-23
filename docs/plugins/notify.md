# munsu plugin `notify`, 2026-10-22

All first-party plugins ship inside the munsu binary, run as `munsu plugin-run <name>`, and
speak the plugin protocol of the core spec (`../spec.md` §9).

## Plugin `notify`

It tells the Human about a notice they must act on, away from the terminal: on the desktop,
through an ntfy topic, or both. Enable it with `munsu plugin enable notify [--project P]`; it
carries no pin.

**Hooks:** `notice` and `doctor`. The code is `plugins/notify/`.

**Config,** under `projects.<P>.plugin_keys.notify` in `~/.munsu/config.yaml`:
- `desktop: true`;
- `ntfy: <topic URL>`, http or https;
- `mute: true`, optional: every `notice` sends nothing and succeeds, until the Human removes
  it. The channels are still checked, and `doctor` says the plugin is muted.
  *Borrowed from herdr-projects `src/notify.rs:1-3` (`origin/legacy`), where `mute` silences all
  but munsu's own errors; this plugin sends no errors, so it silences everything.*

At least one of `desktop` and `ntfy` is set. An optional ntfy access token lives in
`~/.munsu/secrets/notify/ntfy-token`, mode 0600, and is sent as `Authorization: Bearer`.

**`notice`** gets the task, project, seat, kind, key and the notice text under `seat_text`
(§9). The text holds seat screens and repo content, so no notice text leaves the machine: the
plugin never reads `seat_text`, and both channels carry only the title
`<project> · <task>/<seat>`, or `<project> · <task>` for a notice with no seat, and the body
`notice <key>; run munsu inbox` (words: §12, "làm 1-9 thêm các giá trị đáng giá vào luôn đi").

**Sound.** Only a notice the Human alone can clear makes a sound (words: §12, "nếu cái gì tốt
thì cứ thêm"):
- `attention`: a seat shows an attention code, which the Human answers at the seat (§7);
- `held`: the mail cap holds a seat's messages until the Human runs `munsu release` (§6).

`exit`, `silent`, `decide`, `stalled`, `council` and `undelivered` are the lead's to act on
and stay silent.
*Borrowed from herdr-projects `src/notify.rs:7-15` (`origin/legacy`): a sound only when the user
is needed.*
- **Desktop:** on darwin `/usr/bin/osascript` runs a constant `on run argv` script that reads
  both as argv items, with `sound name "Glass"` for a sound; on linux,
  `notify-send <hint> -- <title> <body>` from the filtered `PATH`, where the hint is the
  `sound-name` `message-new-instant` for a sound and `suppress-sound` otherwise.
- **ntfy:** a POST with the body, a `Title` header, and `Priority: high` for a sound or
  `low`, ntfy's silent priority, otherwise. A non-2xx answer fails, and a redirect is never
  followed, so the token never reaches an http URL.
- A notice that does not finish within 10s fails.
- A failure exits non-zero, which the watcher logs; the hook fails open and is never
  replayed. Errors never carry the topic URL, which is the secret on a public server.

**`doctor`** checks only what it can locally: it runs no desktop tool and sends no request.
It refuses when (words: §12, "làm 1-9 thêm các giá trị đáng giá vào luôn đi"):
- neither `desktop` nor `ntfy` is set;
- the desktop tool is not found at `/usr/bin/osascript` or on the filtered `PATH`;
- `ntfy` is not an http or https URL;
- a token is set and `ntfy` is not https;
- the token file is readable or writable by group or others;
- the token file is a symbolic link or not a regular file (words: §12, "Duyệt cả lô
  (Recommended)");
- the token file is over 4096 bytes (words: §12, "Giới hạn 4 KiB (Recommended)").

Each of these also fails a `notice`, before anything is sent.

Accepted exposure: a public ntfy server's topic, and so each task id, notice kind and key, is
readable by anyone who knows the topic's name.

**Words records.**
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-22: "làm 1-9 thêm các giá trị đáng giá vào luôn đi, vì cũng chỉ là 1 phần nhỏ nhưng không cài gì cả nhỉ nên nếu rule"`:
  the `notify` plugin, its channels, and its `doctor` and `notice` refusals.
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-22: "nếu cái gì tốt thì cứ thêm"`:
  the title with project and seat, the sound only for `attention` and `held`, and `mute`.
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Duyệt cả lô (Recommended)"`:
  the refusal of a token file that is a symbolic link or not a regular file.
- `Words: Human, picked in manager 3d61478's dialog (paseo), 2026-10-23: "Giới hạn 4 KiB (Recommended)"`:
  the refusal of a token file over 4096 bytes.
