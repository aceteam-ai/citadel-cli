# Local session transcript reader

`citadel sessions show <lane>` prints the newest turns of a bound Claude Code
or Codex lane from this node's own harness files. `--json` prints the page and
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
`projects/<slug>/<id>.jsonl`, a Codex file is the dated `rollout-*-<id>.jsonl`.
Auth and credential files never match. Opening uses the owner-checked, pinned-parent opener
shared with session search. Because `os.Root` follows a symlink leaf inside the
root whatever the open flags say, the reader classifies the leaf with `Lstat`
(a link is refused, and cannot make another match look ambiguous) and, after
opening, requires the descriptor to be the file it checked. Lookup reads directory names only, in
fixed bounds (a version 7 Codex id names its date), opens just the one match,
and refuses an id that matches twice.

Each adapter carries a version tag (`claude/1`, `codex/1`) and the release
line its synthetic fixtures were modelled on. A harness version outside that
line sets `degraded` with a fixed reason; turns that still parse are returned,
and the raw version text is never echoed. The fixtures are synthetic and no
real harness file was read to build them.

`Reader.Summary` gives the index entry: `turns` (a lower bound unless
`turns_exact`), `last_turn_at`, `bytes`, `adapter_version` and a digest of the
last turn, scrubbed and at most 280 characters.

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
   of the pane (the lane inventory). A pane with no observed Claude Code or Codex
   session returns `session_not_bound`. Only then is the file opened, by
   `sessiontranscript.OpenSession`.

Request: `cursor` (from an earlier result), `direction` (`older`, the default, or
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
observed Claude Code or Codex session: `available`, `turns`, `turns_exact`,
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
