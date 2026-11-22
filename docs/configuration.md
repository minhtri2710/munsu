# Configuration

## Projects and defaults

The main file is `~/.munsu/config.yaml`. A project records a Git checkout and can override the host, base, worktree provider, layout, and role settings (harness, model, effort). The file also holds limits, prompt settings, and plugin enablement and pins. Use `munsu init` to record a project, `munsu config show` to inspect configuration, and `munsu config edit` to change it.

For layout selection at start, `--layout` wins over the project's layout, which wins over the home default. The task saves its resolved layout, so editing a definition does not change a running task's saved copy. See [`config.Config`](../internal/config/config.go) and [`StartOpts.newLayout`](../internal/task/start.go).

## Schedules

Schedules live in `~/.munsu/schedules/<name>.yaml`:

```yaml
name: daily-review
cron: '0 9 * * mon-fri'
project: app
layout: solo
harness: claude
brief: Review recent changes and report findings.
paused: false
```

`layout` and `harness` are optional overrides, resolved as for `munsu start`.
Names use 1–26 lowercase letters, digits, dots, or hyphens, start with a letter
or digit, and have no doubled or trailing separators, `.lock`, or `.state` suffix.
The length leaves room for the generated task id `<name>.<YYYYMMDD-HHMM>`.

The five cron fields are minute, hour, day of month, month, and day of week.
Use `*`, comma-separated lists, inclusive ranges, `*/n`, or `a-b/n` steps.
Month/day names are `jan`–`dec` and `sun`–`sat` (case insensitive); both 0 and 7
mean Sunday. When day of month and day of week are both restricted, either
matches (Vixie semantics). `@hourly`, `@daily`, `@weekly`, `@monthly`, and
`@yearly` are supported. Times use the watcher's local timezone; nonexistent
daylight-saving minutes are skipped, and repeated minutes can run twice.
An expression with no matching calendar date has no next fire.

The watcher checks schedules on its pane-poll cadence. New schedules start at
creation by `schedule add`, or at first observation for files created manually.
After an attempt (including errors or a live-task skip), last fire advances to
now: downtime does not create a catch-up storm. A task remains live until stopped
and removed from the active tasks directory. Paused schedules retain their state;
resuming can fire one overdue interval. `schedule run` ignores pause and due time,
but not the live-task check. Run state is separate in `<name>.state.yaml` and
survives spec edits. `schedule rm` removes both files, not any tasks already started.
`munsu check` validates schedule specs and project references offline.

## Harness adapters

| Location | Source |
| --- | --- |
| `~/.munsu/harnesses/<name>.yaml` | User adapter; loaded first. |
| [`internal/harness/builtin/`](../internal/harness/builtin) | Embedded fallback: `claude`, `codex`, `omp`, `pi`. |

An adapter describes how to find and launch a harness, start or resume a session, set arguments and environment, and detect readiness or attention in its pane. It can describe isolation and approval behavior. Installing munsu does not install these harness programs. Use `munsu harness list`, `munsu harness show <name>`, or `munsu harness verify <name> --project <project>` to inspect or check one. The schema is [`harness.Adapter`](../internal/harness/harness.go).

## Layouts and prompts

| Location | Source |
| --- | --- |
| `~/.munsu/layouts/<name>.yaml` | User layout; loaded first. |
| [`internal/layout/builtin/layouts/`](../internal/layout/builtin/layouts) | Embedded fallback: `advisor`, `council`, `council-review`, `fleet`, `scout`, `solo`, `squad`. |
| `~/.munsu/prompts/` and [`internal/layout/builtin/prompts/`](../internal/layout/builtin/prompts) | User and embedded role prompts, looked up by file name. |

A layout groups roles with a `count`, `access` (`write`, `read`, or `none`), a prompt, and optional settings such as `reports_to`, `hand_in`, and delegated permissions. It can also set seat limits and watcher timings. See the [`solo.yaml` example](../internal/layout/builtin/layouts/solo.yaml) and [`layout.Layout`](../internal/layout/layout.go). Use `munsu layout list` and `munsu layout show <name>` to inspect definitions.

A missing user asset falls back to its embedded counterpart, but an invalid user file does not silently fall back. The lookup is in [`asset.Kind.Load`](../internal/asset/asset.go).

## Worktree providers and plugins

- `direct`: writers share the primary checkout. In a direct task, only the hand-in seat commits.
- `git-worktree`: seats get separate Git worktrees where configured; this is also the default provider for reader roles without a provider override.
- `clone`: seats get separate Git clones where configured.

These are core providers, not plugins. Additional providers and external integrations can use plugins, installed under `~/.munsu/plugins/<name>/` with a `plugin.yaml` manifest and an executable. See [`worktree.Core`](../internal/worktree/worktree.go) and [`plugin.Manifest`](../internal/plugin/plugin.go).
