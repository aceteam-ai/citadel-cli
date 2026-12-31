# Declared session reconcile (S2)

`citadel work` converges host-process declared sessions to `sessions.yaml`
(#1177, slice S2 of #1165). Container sessions keep their own wake rule. See
`declared-session-holder-s1.md` for the holder itself.

`declaredsession.Reconciler` runs only in the worker that holds the
single-instance lock. It makes a pass at worker start, when `sessions.yaml` or a
session record changes, when a failed start falls due, and at a slow safety
interval. Ending the worker ends the loop and leaves every holder running.

## What a pass does

| Observed | Result |
|---|---|
| Enabled, no holder, no stop marker | Started once |
| Record or socket left by a reboot or power loss | Retired, then started, only after the exact scope and the old process birth are proven absent |
| Stop marker (operator stop, clean `on-failure` exit, any `never` exit) | Stays down, also after a reboot |
| Stop marker and the declaration has changed since | `config_conflict`, stays down |
| Running, declaration edited | `config_drift`, no restart |
| Running, older binary | `holder_outdated`, no restart |
| Dead holder with a live child | `holder_lost`, no second spawn. `citadel sessions restart` stops the exact scope first |
| `enabled: false` | That holder is stopped gracefully. Setting it back to `true` starts it again |
| Declaration removed from the file | The holder is left running |
| `sessions.yaml` does not load | `config_error`, nothing is started or stopped |

A session that already ran is recreated with `command_restart` when one is
declared, the same argv the holder uses after a failed child. Repeated starts
back off up to a fixed maximum.

## Resume rules for unattended starts

An unattended start must return to the session's own conversation. When the
declared command names `claude` or `codex` directly:

- a form that opens a picker or takes the most recent conversation (`claude -c`,
  a bare `claude -r`, `codex resume --last`) is refused as `resume_unpinned`;
- a pinned conversation id with no transcript on disk is refused as
  `resume_missing`, never replaced by a fresh conversation.

`citadel sessions start` is an operator action and does not apply these checks.

## Status and heartbeat

`citadel sessions status` with no name prints one summary per session, and the
heartbeat carries the same shape as `declared_sessions`. `declaredsession.Report`
owns the fields: state, mode, lane class, child PID, holder uptime, restarts,
last exit, viewers and holder version. It never carries argv, paths, environment
or console output. PID, uptime, viewers and version appear only for a holder that
authenticated in its verified scope.

- The heartbeat reads the reconciler's last pass from memory, so its viewer count
  and uptime can be one safety interval old.
- A node with no declared sessions omits the block.
- `config_error` is set while `sessions.yaml` does not load. The worker keeps
  reporting the last good set; the command, which has no history, lists none.
- `orphan` is a live holder whose declaration was removed.
- A holder older than the viewer count omits `viewers`.

Container sessions are listed in the same block with `runtime: container`.
`containersession.ReportState` owns their state, read from the engine and the
operator's sleep intent: `awake`, `asleep` (container removed, volume kept),
`sleep_incomplete`, `stopped_clean`, `interrupted`, `transitional`,
`never_started`, `disabled`, `foreign_container`, or `observe_failed` when the
engine cannot be read (never reported as an absence). The worker refreshes them
in the container session loop every 30 seconds, so the heartbeat reads memory.
That loop runs only when `sessions.yaml` declared a container session at worker
start. These entries carry no PID, uptime, viewers or exit details yet.

`class` is an optional declaration field, `build`, `chat` or `light`, so the
control plane can count lanes for placement.
