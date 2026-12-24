# Offline harness protocol checkpoint

Refs #1734. This is a **candidate contract**, not a working vendor adapter or
completed acceptance. `internal/harnessdriver` supplies typed envelopes and
payloads, an embedded JSON Schema and shared synthetic NDJSON fixtures. The
vocabulary follows the requested command/event families; it is not a claim of
wire compatibility with another repository's current adapter types.

## Contract and unknown values

`protocol.schema.json` owns required keys, closed payload fields, vocabulary,
length limits and JSON-safe integer bounds. `DecodeEvent` and `DecodeCommand`
also refuse duplicate keys, invalid UTF-8, excessive depth/token count and
envelopes over 64 KiB. They return finite errors without peer contents. Golden
fixtures cover all eight commands and twelve event types and round-trip through
the same embedded schema. Changing this candidate requires updating its fixtures;
cross-repository adoption and version negotiation are not implemented here.

A running turn accepts `turn.steer` text. A transport that cannot steer reports
`steer: false` in `session.started` capabilities, and the caller queues the text
as the next turn instead. `question.requested` (bounded options, optional free
text) and `question.respond` are an answer verb only: they never approve or
deny. Approval `kind` is `command`, `file_change` or `other`. `session.start`
accepts an optional `resume_ref`, and `session.started` reports the capability
booleans `resume`, `steer`, `questions` and `usage`.

Exactly one `turn.completed` follows each `turn.submit`. A native completion is
forwarded once and a duplicate is refused. If the process dies or the supplied
stream ends mid-turn, the driver emits one completion with outcome `unknown`
and source `driver`; it never claims success. Sequence allocation stays with the
reducer, and the driver completion takes one past the highest observed sequence.

Every event carries session name, incarnation, native and turn IDs, sequence,
timestamp, source and fidelity. Native and turn IDs use an empty string until
known, never an invented vendor identity. Sequences are positive integers no
larger than 2^53-1; allocation, monotonicity and incarnation fencing belong to
the eventual adapter. Source, timestamp and fidelity are supplied assertions,
not authenticated provenance. Parsing a command never authorizes it.

Unknown token counts, tool exit/error state and quota/reset values are null,
distinct from explicit zero or false. Usage represents supplied per-turn
counts, not inferred remaining plan capacity. Model discovery is not proof of
entitlement. A tool's failed state carries `is_error: true`; started tools do
not assert an exit code. A completed model turn can still contain tool errors
and denials. Assistant text is never a tool-success signal. An idle observation
without authoritative completion must not become a successful turn outcome.

### Additive seat reports

Refs #1749. `SeatQuota` adds a complete seat metadata block to `quota.reported`:
`seat_ref`, `scope`, nullable `reached`, `overage`, `reset_credits_available`,
`source`, `confidence`, `adapter_version` and `observed_at`. Optional bounded
`window_minutes`, model-scoped `model` and machine-readable `reason` complete
the observation. Account-scoped rows cannot claim a model. The candidate also
names weekly, session, plan-period and credit windows for future collectors;
this does not add collectors or establish those vendors' wire schemas.

Any extension field requires the complete metadata block. Unknown and
consumption-only observations cannot carry a known quota percentage. Known
percentages require exact or derived confidence and a known window. Five-hour
and seven-day durations, when supplied, must agree with their named window.
Reset counts remain report-only. Legacy minimal `Quota` and `Usage` payloads
and earlier golden fixtures remain valid and serialize unchanged.

`ProjectSeatQuota` copies the normalized supplied observation into that
validated payload; absent windows become explicitly unknown. `ProjectSeatUsage`
adds a seat reference and an optional actual model, leaving the legacy `model`
empty rather than substituting a requested model. Unknown counts remain null,
not zero. Both return owned pointers and finite errors without partial reports.
These functions do not produce an authenticated event envelope, prove identity,
advance freshness, replenish quota after reset or enable admission. A future
caller still owns trustworthy binding, receipt time, sequence and isolation.

The [app-server documentation](https://learn.chatgpt.com/docs/app-server)
informs the separate supplied quota parser. This candidate normalized schema is
not the native schema or a version-pinned compatibility check. Tests use only
synthetic observations; native collection, schema-diff CI and the seat probe
remain unimplemented. No runtime caller is wired by this checkpoint.

Input previews, output excerpts and assistant text are bounded **content**, not
safe diagnostics. The package does not scrub arbitrary secrets. In a future
adapter, preview/excerpt fields must remain empty until a reviewed projection
scrubs them, and content must never be logged as protocol diagnostics. The
fixture keeps tool previews empty. No arbitrary native detail object or raw
error message is carried by the error payload.

## Supplied-stream helpers

`LineReader.Next` uses one persistent buffered reader and `ReadBytes` with a
per-frame read budget. It preserves buffered lines, accepts a 5 MiB line and
refuses lines over 8 MiB without reading an unbounded delimiter-free stream.
The limit counts content bytes before LF, including an optional CR. Final
frames require LF; CRLF is accepted. Terminal read/size errors poison the
reader, so a partial suffix is never reused as another frame. The native line
bound is separate from the smaller envelope bound: an eventual adapter must
project/chunk large native text explicitly, not silently discard or truncate it.

`FrameWriter` serializes complete single-line JSON writes, retries short writes
and refuses reuse after an error or zero-progress write. Such a failure has an
unknown delivery extent, not automatic retry permission. It accepts trusted
caller values; it does not bound allocation performed inside a caller-supplied
custom marshaler.

`RunStreams` owns caller-supplied stdout/stderr read-closers. It reads them in
separate goroutines, discards stderr without retaining it, closes both readers
on cancellation or terminal failure and waits for both goroutines. A clean
stdout EOF ends the read pump, not a successful model turn. Reader `Close`
must interrupt blocked reads and handlers must cooperate with their context.
The helper has no process lifetime or descendant-management authority.

`TurnCompletion` is the driver-side completion guard for one submitted turn.
The caller routes every projected event through `Forward` and calls `Finish`
when the stream ends. The first native `turn.completed` passes through and
closes the turn; a second one is refused. If the stream ends first, `Finish`
returns exactly one driver-sourced `turn.completed` with outcome `unknown` and
the observed `tool_errors`/`denials` counts scoped to observed items. It does
not allocate identity, prove provenance or deliver the event: the caller must
still copy it into a queue or writer. Caller cancellation stops the pump; any
completion still owed remains the caller's responsibility to deliver.

`EventQueue` holds at most 64 validated envelopes, each at most 64 KiB. It copies
payload bytes and backpressures producers instead of dropping or coalescing
any event. Closing refuses new pushes and lets consumers drain queued controls
in insertion order. Producers must use cancellation and the future adapter
must bound producer concurrency. The queue does not allocate sequence numbers,
bind identities or offer durable delivery.

## Synthetic process transport regression

`TestHarnessProcessFixtureTransport` connects the existing stream reader/writer,
supplied model catalog, turn reducer and one-slot event queue through real stdio
pipes to **the Go test executable itself**. The child has an owned temporary
working directory/home and an explicit minimal environment; a synthetic parent
sentinel must not be inherited. It reads only embedded synthetic fixture data.
No installed vendor binary, credential file, user login directory or model turn
is involved. Its catalog/select messages are test control, not native RPC or
initialization/launch configuration evidence.

The child writes both catalog pages together and waits for explicit selection
of the second visible model before sending the turn fixture. A stderr flood
larger than pipe capacity precedes stdout, exercising the independent drain.
The normal and 5 MiB unprojected-detail variants must produce the same exact
golden events: tool failures and their exit state remain distinct from assistant
text saying DONE, and the completion retains observed error/denial counts.
All frames must arrive, in order, through the bounded queue. Stderr and raw
command detail must not appear in projected events.

Separate cases cover clean EOF before completion, an unterminated frame, and
cancellation while the child awaits more input. A clean EOF or truncation before
completion emits exactly one `turn.completed` with outcome `unknown` and source
`driver`; a clean native completion emits exactly one with the real outcome, and
no case emits two. Cancellation must release both stream and queue readers, and
the test waits for its own child to exit. Each case has a finite deadline and cleanup
of only its owned process/pipes. This is process-pipe regression evidence, not
native process-group/descendant lifetime, isolation or adapter acceptance.

## Agent Client Protocol transport

Refs #2024. `ACPTransport` (`internal/harnessdriver/acp_transport.go`) drives any
coding CLI that speaks the Agent Client Protocol over stdio (newline-delimited
JSON-RPC) and projects it onto `harness-driver/1`.
It speaks ACP protocol version 1 (`ACPProtocolVersion`, pinned by `TestACPProtocolVersionPinned`);
an agent that answers `initialize` with another version is refused. It reuses
the bounded `internal/acpclient` framing. The caller owns the process and both
pipes; the control plane sees only the projected envelopes.

| harness-driver/1 | ACP |
|---|---|
| `session.start` | `initialize`, then `session/new` |
| `session.start` with `resume_ref` | `session/load`, only when the agent advertises `loadSession`; otherwise `session/new` and `resume: false` |
| `turn.submit` | `session/prompt` (turn id is the command's `turn_id`, else its `request_id`) |
| `turn.interrupt` | `session/cancel` notification; pending permission requests and questions are answered cancelled |
| `turn.steer` | refused (`ErrACPSteerUnsupported`); `session.started` reports `steer: false` |
| `approval.respond` | the answer to `session/request_permission` |
| `question.respond` | the answer to `elicitation/create` |

Events: `agent_message_chunk` becomes `assistant.delta`; `tool_call` and
`tool_call_update` become `tool.activity` with local ids (started once, then one
terminal state); thoughts, plans and replayed history are not projected.
`usage_update` becomes `usage.reported` with session `context_tokens`,
`context_window` and an optional `cost`, per-turn counts null. A `usage` block
on the `session/prompt` response becomes a per-turn `usage.reported`
(`inputTokens`, `outputTokens`, `cachedReadTokens` to input, output and cached).

Exactly one `turn.completed` follows each prompt, from its response:
`end_turn` is `completed`, `cancelled` is `interrupted`, and `refusal`,
`max_tokens` and `max_turn_requests` are `failed` with the stop reason kept in
the optional `reason` field. An unrecognized stop reason is `unknown`, never
success. An error answer is `failed` (`interrupted` after a cancel). If the
stream ends first, the single driver-sourced `unknown` completion is emitted.

Permission mapping (security-relevant). `approval.requested` offers `accept`
only when the agent offered an `allow_once` option, `decline` only when it
offered `reject_once`, and always `cancel`. `allow_always` and `reject_always`
are never kept, so no answer can install a standing grant inside the harness
that would bypass later AceTeam approvals; a decision that was not offered is
refused (`ErrACPDecision`). Tool kind `execute` is `command`; `edit`, `delete`
and `move` are `file_change`; the rest are `other`.

`initialize` sends an empty `clientCapabilities` object: no `fs`, no
`terminal` and no elicitation in v1. The harness uses its own tools in its own
workspace and every action surfaces as a permission request; `fs/*` and
`terminal/*` requests get method-not-found. Because elicitation is not
advertised, `session.started` reports `questions: false` and a question arrives
as assistant text that ends the turn; the answer is the next turn. An
`elicitation/create` that arrives anyway is mapped to `question.requested` when
its form is one string field (free text, or up to eight options), and declined
otherwise.

Tests use a protocol-complete synthetic fake agent
(`acp_fake_agent_test.go`) over in-memory pipes, with the golden event stream
in `testdata/acp-prompt-events.ndjson`; no real CLI is started. Per-CLI launch
hooks (pinned versions of specific CLIs verified to speak ACP) are not part of
this slice.

## Remaining acceptance

An unwired supplied-item/turn reducer is documented in
`codex-turn-projection.md`. Its optional text item identity and explicit observed
count scope extend this candidate without changing earlier fixture decoding.

No CLI, remote job, process launcher, credential reader, active native transport adapter,
approval executor, storage or routing caller is added. Tests use synthetic
memory buffers and owned pipes only. No vendor binary or real user session is
inspected or invoked. This is not a registered remote tool and adds no remote
admission surface or admission-ledger entry.

The remaining R1 work includes the Codex initialize/model-discovery adapter,
versioned schema evidence, strict isolated launch and pinned configuration,
trusted per-session/turn and approval correlation, reviewed content projections,
native per-turn usage conversion and quota integration, a protocol-complete fake vendor server, the
local try command and separately authorized end-to-end/native acceptance. The
registry's existing identity/isolation holds are unchanged. No supplied protocol
field clears them. Source tests do not establish any of these runtime properties.
