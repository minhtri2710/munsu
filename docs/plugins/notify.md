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
- `ntfy: <topic URL>`, http or https.

At least one is set. An optional ntfy access token lives in
`~/.munsu/secrets/notify/ntfy-token`, mode 0600, and is sent as `Authorization: Bearer`.

**`notice`** gets the task, kind, key and the notice text under `seat_text` (§9). The text
holds seat screens and repo content, so no notice text leaves the machine: the plugin never
reads `seat_text`, and both channels carry only the title `munsu <task>: <kind>` and the body
`notice <key>; run munsu inbox` (words: §12, "làm 1-9 thêm các giá trị đáng giá vào luôn đi").
- **Desktop:** on darwin `/usr/bin/osascript` runs a constant `on run argv` script that reads
  both as argv items; on linux, `notify-send -- <title> <body>` from the filtered `PATH`.
- **ntfy:** a POST with the body and a `Title` header. A non-2xx answer fails, and a
  redirect is never followed, so the token never reaches an http URL.
- A failure exits non-zero, which the watcher logs; the hook fails open and is never
  replayed. Errors never carry the topic URL, which is the secret on a public server.

**`doctor`** checks only what it can locally: it runs no desktop tool and sends no request.
It refuses when (words: §12, "làm 1-9 thêm các giá trị đáng giá vào luôn đi"):
- neither `desktop` nor `ntfy` is set;
- the desktop tool is not found at `/usr/bin/osascript` or on the filtered `PATH`;
- `ntfy` is not an http or https URL;
- a token is set and `ntfy` is not https;
- the token file is readable or writable by group or others.

Each of these also fails a `notice`, before anything is sent.

Accepted exposure: a public ntfy server's topic, and so each task id, notice kind and key, is
readable by anyone who knows the topic's name.

**Budget:** 160 lines.

**Words records.**
- `Words: Human, typed in manager 3d61478's dialog (paseo), 2026-10-22: "làm 1-9 thêm các giá trị đáng giá vào luôn đi, vì cũng chỉ là 1 phần nhỏ nhưng không cài gì cả nhỉ nên nếu rule"`:
  the `notify` plugin, its channels, and its `doctor` and `notice` refusals.
