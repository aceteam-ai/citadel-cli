# pi session store: verification note

Status: verified from the public source code. It was not verified from a live run.
No pi process was started, pi was not installed, and no real pi data on any machine
was read for this note. Acceptance against a real pi session happens after merge.

## What was followed

| | |
|---|---|
| Repository | `earendil-works/pi` (the old `badlogic/pi-mono` address redirects to it) |
| Package | `@earendil-works/pi-coding-agent`, directory `packages/coding-agent` |
| Release | `v1.7.0` |
| Commit | `fb0fe823539f6d04850f6e34748c01f01f212e1f` |

The harness registry carries no source URL for pi, so the repository was matched
from the registry entry `pi`: binary `pi`, one-shot mode `-p`, the
`--no-context-files` flag, the `models.json` `baseUrl` provider setting, and the
tested version `1.7.0` (which is also the release tag followed). The files read
were `docs/session-format.md`, `docs/sessions.md`, `docs/message-types.md`,
`docs/security.md`, `src/core/session-manager.ts`, `src/config.ts`,
`src/cli/args.ts`, `src/main.ts`, `src/cli/setup.ts` and `src/migrations.ts`.
Where the prose docs and the code were both read, they agree.

## Path

```
<agent dir>/sessions/--<encoded cwd>--/<timestamp>_<session id>.jsonl
```

- The agent dir is `~/.pi/agent` by default. `PI_CODING_AGENT_DIR` or
  `--agent-dir <dir>` moves it. `--session-dir`, `PI_CODING_AGENT_SESSION_DIR`
  and the `sessionDir` setting move only the session directory.
- `<encoded cwd>` is the absolute working directory with its leading separator
  removed and every `/`, `\` and `:` replaced by `-`. Nothing else is replaced,
  so a directory name may hold spaces and other characters.
- `<timestamp>` is the header's ISO timestamp with `:` and `.` replaced by `-`,
  for example `2026-12-03T14-00-00-000Z`. It is always 24 characters.
- `<session id>` is a UUID version 7 by default. `--session-id` (and the SDK)
  accept a custom id of letters, digits, `.`, `_` and `-`, starting and ending
  with a letter or digit.
- The file is created only once the session holds a user or assistant message.
  Opening pi and quitting leaves no file.

## Format

Append-only JSONL, one JSON object per line, with a `type` field.

- The first line is the header:
  `{"type":"session","version":3,"id":"<session id>","timestamp":"<ISO>","cwd":"<cwd>"}`,
  plus `parentSession` for a session created by `/fork` or `/clone`.
  `version` is the session schema version, not the pi version: 1 (linear,
  migrated on load), 2 (tree) and 3 (current in 1.7.0). The pi version itself is
  not written into the file.
- Every later line has `id`, `parentId` (the entries form a tree) and an ISO
  `timestamp`. The tree can branch in place (`/tree`), so a file holds every
  branch in file order, not only the active one.
- Entry types: `message`, `model_change`, `thinking_level_change`, `usage`,
  `compaction`, `context_edit`, `branch_summary`, `custom`, `custom_message`,
  `label`, `session_info`.

### Message schema sketch

A `message` entry holds `message`, an `AgentMessage` with a `role` and a
millisecond `timestamp`:

| role | content |
|---|---|
| `user` | a string, or blocks `text` and `image` (`image.data` is base64) |
| `assistant` | blocks `text`, `thinking` (with signatures, possibly encrypted) and `toolCall` (`id`, `name`, `arguments`); plus `provider`, `model`, `usage`, `stopReason` |
| `toolResult` | `toolCallId`, `toolName`, blocks `text` and `image`, `isError`, and a tool specific `details` that can hold file contents |
| `system` | prompt `sections` and tool declarations (not conversation) |
| `bashExecution` | a command the user ran directly, with its `output` and `exitCode`; may be marked `excludeFromContext` |
| `custom` | text an extension injected, with a `display` flag |
| `branchSummary`, `compactionSummary` | harness generated summaries |

## Files in the same directory

The agent dir is not only sessions. Source and docs name these files beside the
`sessions/` directory:

- `auth.json`: API keys and OAuth tokens. Credential.
- `oauth.json`: legacy credential file that a migration folds into `auth.json`.
- `mcp-auth.json`: MCP server OAuth state. Credential.
- `models.json`: provider settings. It can hold an API key or a command that
  produces one.
- `settings.json`, `mcp.json`, `keybindings.json`, `crashes.json`, `mcp.log`,
  `pi-debug.log`, and the `bin`, `tools`, `prompts`, `themes` directories.
- Legacy `*.jsonl` files directly in the agent dir, which a migration moves
  into `sessions/`.

A reader must accept only the one session file shape above and never open any of
these. Beside the session files themselves, `sessions/<dir>/` was not seen to
hold anything other than `.jsonl` files in the source read.

## How a running pi can be tied to a session

- pi appends with `appendFileSync` (open, write, close). It holds no descriptor
  on the session file between writes, so a process's open files name no session.
- The command line can name one: `--session <path|id|id prefix>` (an exact id, an
  id prefix, or a path), `--session-id <id>` (opens the id, or creates it),
  `--fork <path|id>` (continues into a new session; the id on the command line
  is the parent), `--continue` and `--resume` (name nothing). Options take their
  value as the next argument; there is no `--option=value` form for them (a
  `--session=x` is parsed as an unknown extension flag).
- `--agent-dir <dir>` is removed from the line before anything else is parsed,
  so an option before it can take a later word as its value. A line that holds
  `--agent-dir` in any spelling, or that starts with a bare word (a subcommand
  such as `install`, or a message), binds no session.
- A reader line that does not decode as JSON is counted as skipped and marks the
  page degraded, since it could have been a message.
- A `--session <id>` that exists only under another working directory is offered
  as a fork at a prompt. If accepted, the live session is a new one and the id on
  the command line is its parent. A session can also be changed inside the TUI
  (`/resume`, `/new`, `/fork`, `/clone`) without the command line changing.
- **The command line is probably not observable on Linux under Node.** pi sets
  `process.title = "pi"` at startup (`src/cli/setup.ts`; the Bun build sets it in
  `src/bun/runtime-setup.ts`). Node on Linux writes the title over the process
  argument area, so `/proc/<pid>/cmdline` then reads as just `pi`. This was
  checked with a plain `node -e 'process.title="pi"; ...'` process (Node 22) and
  a script with arguments, not with pi: in both the arguments were gone from
  `cmdline`. If that holds for pi, an inventory that reads `cmdline` sees a bare
  `pi` and binds no session. The Bun build was not tested.

## What this note does not establish

- Real session files, the real directory contents, the pi runtime and the
  `cmdline` behaviour of pi itself were not observed.
- Whether pi 1.8.0 and later keep this layout. Release 1.8.0 exists (2026-12-03)
  and was not read.
- The registry field `session_transport` was not changed. Its allowed values
  (`acp`, `claude_stream`, `codex_app_server`, `pi_rpc`, `none`, `VERIFY`) name how
  a harness is driven, not where it stores sessions, and the registry has no way
  to record that a value is source-verified rather than run-verified. The
  qwen and opencode entries also still read `VERIFY` after their readers merged.
