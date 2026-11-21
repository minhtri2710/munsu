# Configuration

## Projects and defaults

The main file is `~/.munsu/config.yaml`. A project records a Git checkout and can override the host, base, worktree provider, layout, and role settings (harness, model, effort). The file also holds limits, prompt settings, and plugin enablement and pins. Use `munsu init` to record a project, `munsu config show` to inspect configuration, and `munsu config edit` to change it.

For layout selection at start, `--layout` wins over the project's layout, which wins over the home default. The task saves its resolved layout, so editing a definition does not change a running task's saved copy. See [`config.Config`](../internal/config/config.go) and [`StartOpts.newLayout`](../internal/task/start.go).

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
