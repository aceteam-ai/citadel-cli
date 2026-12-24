# Local session transcript reader

`citadel sessions show <lane>` prints the newest turns of a bound Claude Code,
Codex, Qwen Code, opencode or pi lane from this node's own harness files. The
same `Reader` API also serves Antigravity conversation databases; binding an
Antigravity lane is left to its ACP/presence work. `--json` prints the page and
an index entry; `--before <cursor>` pages further back and `--after
<newer_cursor>` returns turns appended since a page was read. It is local and
read only: no network, no backend, no logger.

`sessiontranscript.Reader` owns reading. It works on a file size plus
`ReadAt`, starts at the last newline and walks backwards over complete lines,
so it never loads or scans a whole file and has no per-file cap. A line over
4 MiB is skipped and counted; one call reads at most 32 MiB, and a cursor that
sits inside such a line resumes discarding it. A final line without its
newline is not returned until it is complete. Cursors are opaque, bound to the
session, and refused unless they sit on a line boundary of the current file.

Bounds: a page is at most 50 turns and 64 KiB marshaled; turn text is at most
32 KiB and ends with a visible marker when cut; each tool result keeps its
first and last 2 KiB plus its size. Reasoning blocks are never read into a
turn. `redact.Text` runs on the whole value before any clip, so a cut cannot
leave part of a secret behind.

`sessiontranscript.OpenSession` owns file choice. The lane's observed harness
session id is the only selector. The lane inventory takes it from the pane's
open transcript descriptors or, when none is open, from the harness process
arguments (a resume or session-id flag); either way it names a session of the
invoking user's own process and is confined to that user's files. `allowedRel` is the per-adapter path allowlist: a Claude file is
`projects/<slug>/<id>.jsonl`, a Codex file is the dated `rollout-*-<id>.jsonl`
a Qwen Code file is `.qwen/projects/<slug>/chats/<id>.jsonl` and a pi file is
`.pi/agent/sessions/--<cwd>--/<timestamp>_<id>.jsonl`. Settings,
`oauth_creds.json`, the `<id>.runtime.json` and title sidecars and every other
name in that home never match. The `chats` directory is classified with `Lstat`
too, so a link there is refused and cannot make a real session ambiguous.
Auth and credential files never match. Opening uses the owner-checked, pinned-parent opener
shared with session search. Because `os.Root` follows a symlink leaf inside the
root whatever the open flags say, the reader classifies the leaf with `Lstat`
(a link is refused, and cannot make another match look ambiguous) and, after
opening, requires the descriptor to be the file it checked. Lookup reads directory names only, in
fixed bounds (a version 7 Codex id names its date), opens just the one match,
and refuses an id that matches twice.

Each adapter carries a version tag (`claude/1`, `codex/1`, `qwen/1`,
`opencode/1`, `opencode/2`, `pi/1`, `antigravity/1`) and the release
line its synthetic fixtures were modelled on. A harness version outside that
line sets `degraded` with a fixed reason; turns that still parse are returned,
and the raw version text is never echoed. The fixtures are synthetic and no
real harness file was read to build them.

`Reader.Summary` gives the index entry: `turns` (a lower bound unless
`turns_exact`), `last_turn_at`, `bytes`, `adapter_version` and a digest of the
last turn, scrubbed and at most 280 characters.

## Qwen Code (`qwen/1`)

The mapping follows `ChatRecord` in qwen-code's
`packages/core/src/services/chatRecordingService.ts` at release v0.29.5 (commit
`a0e171c6590aee49c8f4301c77daabe8f466e959`; the shape is the same at v0.29.2).
The fixtures under `internal/sessiontranscript/testdata/qwen` are synthetic and
record the same release. Each line is one record with a `type`:

- `user`, `assistant` and `tool_result` records with a `message.parts` list are
  turns. A `text` part is turn text, a `functionCall` part is a tool call and a
  `functionResponse` part is a tool result (`tool` role). A `user` record with
  no subtype, or `mid_turn_user_message`, and a `real_user` or `mod_prompt`
  provenance is a turn; notification, cron, background-task, goal and agent
  records are injected by the harness and are skipped, as is any record with
  `isSidechain` or `agentId`.
- A part with a `thought` flag that is anything but `false` is reasoning and is
  never read; `thoughtSignature` is never read. A record that holds only
  reasoning is not a turn.
- `system` records (compression checkpoints, telemetry, titles, snapshots) and
  the fields `usageMetadata`, `toolCallResult` (which can hold file contents),
  `systemPayload` and inline data are never decoded into a turn.
- Each record carries the CLI `version`. A major other than 0, or the literal
  `unknown`, degrades with `unsupported_schema_version`; the text is not echoed.
  A known record type whose `parts` is not a list degrades with
  `unrecognized_shape`.

Limits specific to Qwen Code:

- The session comes from the harness process arguments (`--resume`/`-r` or
  `--session-id` with a UUID). Qwen Code opens its chat file per write rather than
  holding it, so the pane's descriptors rarely name it. A plain `qwen` lane with
  neither flag resolves to `session_not_bound`. With `--fork-session` the
  argument names the parent, so no session is bound.
- Only the default home is read (`~/.qwen`). A custom runtime directory
  (`QWEN_RUNTIME_DIR`) is not found and the read fails closed. Nothing sweeps
  the `*.runtime.json` sidecars.
- Turns are returned in file order, so turns from a branch that was rewound
  still appear.
- No real Qwen Code file was read to build this: the shape comes from the public
  source, so acceptance against a live session happens after merge.

## opencode (`opencode/1` and `opencode/2`)

opencode keeps every session in one SQLite database, so there is no file per
session and no byte offset to tail. `sessiontranscript.OpenOpencode` opens
`~/.local/share/opencode/opencode.db` read only and `NewDBReader` gives the same
`Reader` surface (`Tail`, `Before`, `After`, `Summary`, the same caps and
redaction). The mapping follows the opencode source at release v1.19.6 (commit
`f4e363c8295fa90a03dddc451882fffe8fbce357`): the `session`, `message` and `part`
tables in `packages/core/src/session/sql.ts`, the JSON in their `data` columns
from `packages/schema/src/v1/session.ts`, and the two indexes created by
migration `20260312043431_session_message_cursor`. The fixtures under
`internal/sessiontranscript/testdata/opencode` are synthetic databases built from
that DDL and record the same release. No real opencode database was read. This is
also the version the harness registry lists as tested.

Turns. A `user` or `assistant` message is one turn. Its `text` parts (not
`synthetic` or `ignored`) are the text and its `tool` parts are calls, with the
result of a completed tool, or the error of a failed one. `reasoning` parts are
never read into a turn, and files, patches, snapshots, step markers, retries,
subtasks and compaction parts are skipped. A message with nothing left is not a turn.

Selection. The node never scans sessions. The session is the one named by the
harness argv, `--session <id>` or `-s <id>` (also `=` forms), where the id is
opencode's `ses_` identifier. That identifier is mixed case and is never case
folded, anywhere. Binding comes from argv only: a session switched inside the TUI
(`/new`, the session picker) is not seen, and the lane keeps reporting the session named on
argv until the process is restarted with another id. `--fork` binds nothing (the argv id would be the parent), and
`--continue` or a bare `opencode` names no session, so such a lane resolves to
`session_not_bound`. opencode's open descriptors name no session (the one database
holds all of them), so they are not consulted, and recency is never used.

Reading. The connection is opened with the SQLite `mode=ro` flag and, separately,
`query_only`, with every pragma in the DSN so any pooled connection has it. It never
writes, checkpoints or vacuums, and does not use `immutable`, so a running opencode's
WAL is read in place. If the database has no live writer and its `-shm` file is
missing, SQLite builds that index file beside the database; the database and WAL
bytes are never changed (`TestOpencodeReadLeavesTheDatabaseByteIdentical`). A busy
or locked reply is retried a few times with a short wait, then fails. Every query is
a keyset seek on an index with a `LIMIT`: messages by
`(session_id, time_created, id)` and parts by `(message_id, id)`. If those indexes
are absent the database is reported degraded, not scanned. Each page reads inside
one read transaction. A message row over 64 KiB, a part over 4 MiB or beyond the 256th
part of a message is counted in `skipped` and never copied into Go memory (the size is
`octet_length`, which SQLite answers without reading the value); a call looks at most at
2000 message rows and at most its read budget in bytes, and then says `bounded`. The first
message of every call is always returned, with the parts that fit and `truncated` and
`bounded` set, so a message larger than the whole budget cannot stop paging in either
direction.

Cursor. A cursor is `o1.<time_created>.<row id>.<check>`: the position of a row, ordered
by creation time and then row id, so rows sharing a time are neither skipped nor repeated
at a page boundary, whatever the writer inserts meanwhile. `Older` continues strictly
before the oldest row a page covered and `Newer` strictly after the newest. As with the
other adapters the check ties a cursor to a session; it is not authentication.

Rows being written. opencode updates rows in place while a turn streams. A newest message
that has no parts yet, or an assistant message with neither a completion time nor an error,
is not returned and not passed by a cursor, so a later call returns it once, complete. Once
a newer message exists the older one is final whatever it holds, so an abandoned turn never
blocks what follows.

Path. `allowedRel` accepts exactly `.local/share/opencode/opencode.db` under the owner's
home. The credentials file (`auth.json`), the config under `~/.config/opencode`, the WAL and
`-shm` names, other databases and any other name never match, and nothing in that directory
but the database is opened. The path is checked as for the other adapters (owned parents, no
links, an owned regular file, pinned through `os.Root`), SQLite then opens it by name because
it must derive the sidecar names, and after the open the name must still be the file that was
checked. That last window is reachable only by the same account. A channel database
(`opencode-<channel>.db`), an `OPENCODE_DB` override and an `XDG_DATA_HOME` override are not
found, and the read fails closed.

Schema. A database whose tables, columns or indexes match neither layout reports
`degraded` with `unrecognized_shape` and no turns. A database that has the 2.x tables
(`session_v2`) but not as the mapping below expects reports `unsupported_schema_version`. A
session whose recorded opencode version is outside the layout's supported majors returns the turns
that parse with `unsupported_schema_version`. A message row or part that does not decode is counted
in `skipped` and degrades the page.

### opencode 2.x (`opencode/2`)

opencode 2.x stores a session in `session_v2`, `session_message` and `session_part` in the same
`opencode.db`, and keeps the 1.x tables beside them for sessions that predate it. The layout is
chosen per session when the database is opened (`OpencodeDB.probe`): a session found in
`session_v2` is read as 2.x, even if the 1.x tables hold a stale copy of it; a session found only
in `session` is read as 1.x; one found in neither is not found. Everything above (path, read only
open, retry, caps, `octet_length` size checks, held-back newest message, always-yield first row,
redaction) applies unchanged. Only the mapping and the cursor key differ. The mapping follows
opencode v2.4.5 (commit `891bb1ba27226896e237752663fa4d9e5067ed1d`, repository `sst/opencode`, now
`anomalyco/opencode`; the owners are listed in `adapter_opencode_v2.go`), and the synthetic fixture
DDL in `testdata/opencode/schema_v2.sql` is copied from its migrations.

- Rows. A `session_message` row has a `type` column and `data` JSON without `id` or `type`. `user`
  rows hold the prompt in `data.text`; `assistant` rows hold their parts as `session_part` rows
  (`message_id`, `ordinal`, `type`, `data`), and a row an older build wrote inline keeps
  `data.content`. Part rows are read first, then the inline content, which is the order opencode
  itself replays them in.
- Turns. A `user` message's text and an `assistant` message's `text` and `tool` parts become
  turns, with a completed tool's text content (files are references and are skipped) or a failed
  tool's `error.message`. `reasoning` parts are excluded in the query (only `text` and `tool`
  part rows are selected) and again when decoded. A streaming tool's partial input is not read.
  Provider `native` data, `metadata`, file attachments and an error's response body are never
  read. Every other message type (agent, model and location switches, system, synthetic and skill
  notices, shell runs, compactions, idle markers) is skipped without its `data` being selected, and
  is not counted in `skipped`.
- Cursor. A cursor is `o2.<seq>.~.<check>`. `seq` is the order opencode replays a session in. It is
  unique per session (the schema check requires the unique `(session_id, seq)` index) and strictly
  increasing for new rows, including after a fork, so it needs no tiebreak and `time_created`
  (which a step rewrites) and the message id (a fork's ids do not sort as text) are not used. A
  seq can be 0, so the position before the first row is `-1`. The check is bound to the layout,
  so a 1.x cursor is refused by a 2.x session and the reverse. Queries are keyset seeks on
  `(session_id, seq)`; the parts query is on the `(message_id, ordinal)` primary key; the held-back
  lookahead below is on `(session_id, type, seq)`.
- Rows being written. An assistant message with neither `time.completed` nor an `error` is held
  back, as in 1.x, but the 2.x rule is not "newest": shell runs, notices and similar rows can be
  appended after an unfinished assistant message. It stays held (not returned, and not passed by
  either cursor) until a `user`, `assistant` or `idle` row follows it, because a new step marks
  the previous assistant message completed and the idle marker settles it. Nothing else settles it,
  so a crashed step never hides what follows it.
- Caps. A message row over 4 MiB (`maxOpencodeV2MessageBytes`) is counted in `skipped`; the
  prompt text is in the row, so the 1.x 64 KiB cap does not apply. Part and part-count caps are
  the same as 1.x.
- Version. The `session_v2.version` is the release that created the session, not the layout, so a
  1.x session moved into the 2.x tables is read as 2.x. Majors 1 and 2 are supported; anything else
  returns the turns that parse and degrades with `unsupported_schema_version`.
- Unverified. No real opencode 2.x database was read, so acceptance against a live 2.x session
  happens after merge.

## Antigravity (`antigravity/1`)

Antigravity keeps one SQLite database per conversation at
`~/.local/state/antigravity/conversations/<conversation id>.db`, and the same
state directory holds its OAuth token, a history file and per-conversation
artifacts. `sessiontranscript.OpenAntigravity` opens exactly the database named
by the conversation id, read only (`mode=ro` and `query_only`, with every pragma
in the DSN), and `NewAntigravityReader` gives the same `Reader` surface, caps and
redaction as the other SQLite adapter. `OpenReader(home, uid, "antigravity", id)`
dispatches to it.

Denylist. `allowedRel` accepts only
`.local/state/antigravity/conversations/<id>.db`, where `<id>` is a lowercase
UUID. The OAuth token file, `credentials.json`, `history.jsonl`, artifacts, the
database's `-wal`/`-shm`/`-journal` sidecars and every other conversation's
database never match; the open function never lists or sweeps the directory and
never follows a link at the bound path. The path is checked as for the other
adapters (owned parents, no links, an owned regular file, pinned through
`os.Root`), then SQLite opens it by name because it must derive the sidecar
names. After the open the name must still be the file that was checked.

Schema. The synthetic fixture under `testdata/antigravity` records the shape:
`conversation(id, version, ...)`, `message(id, conversation_id, time_created,
data)` and `part(id, message_id, data)`, with a keyset index on
`(conversation_id, time_created, id)` and `(message_id, id)`. A database without
those tables, columns or indexes reports `degraded` with
`unrecognized_shape` and no turns. A conversation whose recorded version is not
major 1 returns the turns that parse with `unsupported_schema_version`; the raw
version string is never echoed. A message row or part that does not decode is
counted in `skipped` and degrades the page.

Mapping. A `user` or `assistant` message is one turn. Its `text` parts are turn
text and its `tool` parts are calls, with a completed tool's result or a failed
tool's error. `reasoning` parts, files, patches and every other part type are
never read into a turn. The newest message is held back while it is incomplete
(no parts yet, or an assistant message with neither a completion time nor an
error), exactly as in opencode 1.x.

Cursor. A cursor is `a1.<time_created>.<row id>.<check>`: the position of a row,
ordered by creation time and then row id, so rows sharing a time are neither
skipped nor repeated at a page boundary. `Older` continues strictly before the
oldest row a page covered and `Newer` strictly after the newest. The check binds
the cursor to the conversation; it is not authentication. The tag is distinct
from both opencode cursor tags, so a cursor from another adapter is refused.

Limits. A message row over 64 KiB, a part over 4 MiB or beyond the 256th part of
a message is counted in `skipped` and never copied into Go memory. A call looks
at most at 2000 message rows and its read budget in bytes, then says `bounded`.
The first message of every call is always returned, with the parts that fit and
`truncated` and `bounded` set.

Unverified. No real Antigravity database was read. The path, table shape and
version are synthetic and must be checked against a live `agy` session after
merge; if the shape differs, the adapter reports degraded rather than sweeping
or guessing. Antigravity lane binding is also not wired yet: for now the reader
is reached through `OpenReader`, and `laneinventory` does not name an `agy`
session from argv or descriptors.

## pi (`pi/1`)

The mapping follows the pi source at release v1.7.0 (commit
`fb0fe823539f6d04850f6e34748c01f01f212e1f`, package `packages/coding-agent`:
`docs/session-format.md`, `docs/message-types.md` and
`src/core/session-manager.ts`). The fixtures under
`internal/sessiontranscript/testdata/pi` are synthetic and record the same
release. **No real pi file or process was read or run.** The path, format and
schema were verified from source only, and acceptance against a live pi session
happens after merge; `docs/pi-session-store.md` is the verification note and lists
what it does not establish.

Format. A pi session is an append-only JSONL file. The first line is a header
(`type: session`) that carries the session schema version (not the pi version);
later lines are entries with `id`, `parentId` and `timestamp`. Only `message`
entries carry conversation. `user`, `assistant`, `toolResult` and `bashExecution`
messages become turns: `text` blocks are the text, `toolCall` blocks are calls and a
tool result's `text` blocks are its body (the `tool` role). A direct bash command
the user ran (`!cmd`) is a `tool` turn with its output, except one marked
`excludeFromContext` (`!!cmd`), which is skipped. `thinking` blocks and their
signatures, image data, a tool result's `details`, `usage`, `nestedCalls`, the
`system` message (prompt and tool declarations), `custom` and `custom_message`
text and every summary, compaction, label, model, usage and other entry type are
never decoded into a turn. The file is a tree stored in file order, so turns from a
branch that was left still appear, as for Qwen Code.

Version. The header's `version` must be 3 (pi 1.7.0). Version 1 (no `version`
field), 2, a later version, a non-numeric one, or a first line that is not a session
header sets `degraded` with `unsupported_schema_version`; turns that still parse
are returned and the raw text is never echoed. A first line that is not complete
JSON yet is no verdict. A `message` entry whose known role has an unrecognized
content shape is counted in `skipped` and degrades the page with
`unrecognized_shape`.

Selection. The node never scans sessions or picks the newest. The session is the
one the lane inventory bound: a full lowercase UUID given as the separate argument
after `--session` or `--session-id`. `--fork` binds nothing (the argv id is the
parent), nor do `--continue`, `--resume`, `--no-session`, `--session-dir`,
`--agent-dir`, both session flags together, an id prefix (which pi also accepts), a
path or a custom id. pi's parser takes a value only as the next argument, so
`--session=<id>` binds nothing, and its option values are skipped so a value that
reads like an option is not taken for one. pi keeps no session file open between
writes, so descriptors are not consulted.

Path. `allowedRel` accepts exactly
`.pi/agent/sessions/--<cwd>--/<timestamp>_<id>.jsonl` under the owner's home: a
folder named like pi's encoding (`--`, anything except a separator or control
character, `--`), and a file name that is the 24 character header timestamp, an
underscore and exactly the bound id. The agent directory also holds `auth.json`,
`oauth.json`, `mcp-auth.json`, `models.json`, `settings.json`, `mcp.json`, logs and
legacy `*.jsonl`; none of them match, and `TestTranscriptPiOpensOnlyTheNamedSession`
makes each unreadable to prove none is opened. The file name carries a timestamp
the id does not, so `piCandidates` reads directory names (not file contents) to
find it: at most 4096 folders, 16384 names per folder and 65536 in all, and past
any of them the lookup fails closed. A name is a candidate only when it matches the
exact shape for this id; two matches are refused as ambiguous. Links are refused as
for the other adapters (owned parents, no links, an owned regular file, pinned
through `os.Root`, and the descriptor must be the file that was checked).
`--agent-dir`, `PI_CODING_AGENT_DIR`, a session directory override and a custom
(non UUID) session id are not found, and the read fails closed.

Limits specific to pi:

- pi sets `process.title = "pi"` at startup, and Node on Linux writes the title over
  the argument area, so `/proc/<pid>/cmdline` can read as just `pi`. This was
  observed with a plain Node process, not with pi. If it holds, an inventory
  that reads `cmdline` sees a harness named `pi` with no session, and the lane
  resolves to `session_not_bound`. The Bun build and macOS were not tested. Binding a
  pi lane then needs a source other than argv, such as a launch record, and is a
  separate piece of work.
- A `--session <id>` that exists only under another working directory is offered as
  a fork at a prompt, and a session can be switched inside the program
  (`/resume`, `/new`, `/fork`, `/clone`) without the command line changing. A lane
  keeps reporting the session named on argv until pi is restarted.
- `laneop.harnessExecutables` does not list pi, so a lane binding (and so a remote
  `SESSION_TRANSCRIPT_READ`) cannot name a pi lane yet. `citadel sessions show` and
  the inventory index do not need that and work from the inventory alone.
- Whether pi 1.8.0 and later keep this layout was not checked.

## SESSION_TRANSCRIPT_READ

`worker.SessionTranscriptReadHandler` serves one bounded page of a bound lane's
conversation to a remote caller. The caller never supplies a file path or a
session id. A key naming either is refused with `caller_selector_refused`, and
an unknown key with `invalid_request`.

Gating, in order (every refusal is a typed `reason`, with no content in it):

1. `stream_mismatch`: the job must come from this node's exact per-node stream
   (`jobs:v1:shell:org_<org>:node:<node>`) over a Redis adapter. `node_mismatch`
   when `node_id` or `target_node` is another node.
2. The live shell permission and node passcode, through the same gate and shared
   throttle as `LANE_OPERATION` capture. A page of conversation shows more than
   a screen capture does, so it is never available when capture is not.
   Advertisement follows the live shell permission and tmux availability.
3. The lane's binding envelope (`pane`, `pane_pid`, tmux `session_id`,
   `tmux_server_pid`, `harness_pid`, `harness_start`) is checked against the live
   node by `laneop.Service.VerifyBound` before anything is opened, and again after
   the file was read. A changed binding returns `binding_mismatch` and the page is
   discarded.
4. The node resolves the harness and session id itself, from its own observation
   of the pane (the lane inventory). A pane with no observed Claude Code, Codex, Qwen Code, opencode or pi
   session returns `session_not_bound`. Only then is the file opened, by
   `sessiontranscript.OpenSession`.

Request: `cursor` (from an earlier result; `t1.` for a file, `o1.` or `o2.` for opencode 1.x or 2.x), `direction` (`older`, the default, or
`newer`, which needs a cursor), `max_bytes` (4096 to 65536) and `max_turns` (1 to
50). A caller can lower the page caps and never raise them. A first page (older,
no cursor) also carries the session's `index` and gives up 2 KiB of the page for
it, so the whole result stays within 64 KiB.

Result: `turns`, `next_cursor`, `newer_cursor`, `start_reached`, `more`,
`bounded`, `truncated`, `adapter_version`, `degraded` (with `degraded_reason`),
`skipped`, and `index` on a first page. A reader failure is a typed refusal
(`transcript_unavailable`, `cursor_invalid`), never a partial body: a partial
page always carries `truncated`, `bounded` or `degraded`.

Durable HTTP delivery (inactive) never admits this type
(`APISource.adoptDelivery`): that protocol commits the terminal result to the
proxy before it is published, which would store the conversation server-side.

Privacy. The answer is the job's terminal event only. The node stores no copy of
it (`retainsTerminalResult` is false for this type), logs none of it, and the usage
record carries no body. The one audit line holds the job id, lane, byte count and
status. The request's page cursor and passcode are dropped from every retained
copy (`jobprivacy.Retained`). In direct Redis mode, acknowledging the job (also a
terminal failure) deletes its stream entry in the same script as `FILE_FETCH`. In
API mode the node can only call the proxy's acknowledge route, so deleting the
entry there is the proxy's part of the contract, as for `FILE_FETCH` and
`LANE_OPERATION`.

A job reads at most 8 MiB of file bytes for the page, plus the 4 MiB summary
window on a first page, and runs on the default watchdog tier.

The session comes from the pane's own observed harness: the resolver
(`cmd.newTranscriptResolver`) requires the job's bound `harness_pid` to be one of
the processes the inventory observed that session from (`Pane.HarnessPIDs`). A
job bound to a sibling harness, or to a harness of another kind nested inside the
first, gets `session_not_bound`, not the first one's conversation. For a nested
harness of the same kind, the resolver serves the session that exact process was
observed holding (`Pane.PIDThreads`, from its own argv or open files). A process
that names no session of its own, such as a launcher child, gets the pane's
session only while every session observed in the pane is that one; with two
different sessions it is ambiguous and refused. A nested process that names no
session and shares a pane with exactly one session is still served that session.

## Lane inventory index

`laneinventory.Collector` adds a `transcript` object to each lane with an
observed Claude Code, Codex, Qwen Code, opencode or pi session: `available`, `turns`, `turns_exact`,
`last_turn_at`, `bytes`, `adapter_version` and `digest`. The digest is the
reader's scrubbed digest, scrubbed again and cut to 280 characters on encode.
At most 16 lanes per report get a summary (others report `available: false` and
the report is marked truncated), and when a report would pass its 64 KiB bound the
digests are dropped before any lane row. The seam is `Deps.Transcript`;
`cmd.newNativeLaneInventory` wires it to the owner-checked opener, and the
placement collector used by `sessions find` and `sessions show` does not read
transcripts.

## Redaction

Tool calls and tool results are JSON documents, in which a quote inside a value
is spelled `\"`. Text patterns cannot see through that, so `Reader` decodes
the call arguments or the result, redacts every string leaf (and the whole
value of any string stored under a credential-looking key such as `password`),
and only then renders. Tool arguments or results over 64 KiB are not decoded:
a call is shown in at most 512 bytes, so the call is replaced by a note with
its size, and a large result falls back to the text patterns, which also treat
a backslash-escaped quote as a quote.

`redact.Text` and `redact.Range` replace a secret whole when it touches a cut.
Head and tail clips redact a window that reaches 8 KiB past the kept range, so
the work per turn is bounded no matter how large the harness line is, and a
secret up to that size is never left as a fragment.

Recognized shapes: the shared secret detector's key formats; `sk-`, `sk-proj-`
and `sk-ant-` keys; `hf_` and `npm_` tokens; PEM private keys; JWTs; Authorization
headers and `Bearer` values, quoted or not; `name=value` and `"name":"value"`
pairs whose name contains password, secret, token, api key, private key,
credential or cookie; `--password X`, `--api-key X` and similar flags;
`sshpass -p X`; `curl -u user:pass`; `user:pass@` in URLs; and a 40 character
AWS secret next to its key name.

Known limits. Detection is by shape and key name, so these pass through:
- a secret with no recognizable prefix and no key name beside it, including a
  bare 40 character AWS secret and any other high-entropy string;
- a secret under a name that does not look like a credential;
- `mysql -pSECRET` style flags with no separator, and secrets split across
  lines or encodings (base64 of a recognized shape, for example);
- personal data that is not a credential.
The reader is meant for the owner's own lanes, not as a guarantee that a
transcript is safe to publish.

## Limits to know

- A cursor carries an unkeyed checksum that ties it to a session and an offset.
  It catches mix-ups and corruption. It is not authentication: do not rely on it
  when cursors come from a remote caller. A forged cursor can only land on a line
  boundary or inside a line that is being discarded, so it returns whole lines
  of the same session, never fragments.
- The cost of one local call is bounded by the 32 MiB read budget, not by the
  page caps. Hostile lines of about 4 MiB are decoded to find their turns; tool
  arguments over 64 KiB are not decoded and redaction works on bounded windows,
  and a file of many large `text` blocks still costs a decode per line (measured
  at about half a second for eight 3.5 MiB lines). `SESSION_TRANSCRIPT_READ` sets
  a tighter 8 MiB budget (`worker.JobReadBudget`, `Reader.SetReadBudget`) plus
  the 4 MiB summary window of a first page;
  `TestSessionTranscriptReadHostileFileCostIsBounded` pins the bytes read. A
  streaming decode would lower the per-line cost further and is not done.
- A final line still being written is not returned. If it grows past the read
  budget, `Tail` returns no cursor until it completes.
