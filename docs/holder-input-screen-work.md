# Holder input and screen work

Refs #1656 and #1442. This branch is **WIP**, not a completed holder feature or
native acceptance. The holder now owns a generation input ledger separately
from the shadow renderer for supported harnesses. Explicit host-declared status
reads now expose live metadata only for host and container declarations. A
separate explicit local screen command returns bounded sensitive text. There is
no wake path, and an observation never authorizes input.

## Current component

- A VT renderer keeps current main/alternate screen buffers, bounded to 160
  columns by 64 rows. Output is fed in the existing 16 KiB chunk ceiling, and
  rendered text is checked against 8 KiB after every admitted output chunk, not
  just when sampled. Cell count alone does not bound combining-cluster bytes.
  Nonvisual title/directory/hyperlink OSC payloads are ignored without retention.
  Partial escape/UTF-8 frames hold
  `unknown`; an overlong sequence, unsupported sequence, invalid resize or lost
  response drain invalidates the observation rather than reusing an old screen.
- Terminal response bytes go only to a discard drain, never to a real terminal,
  harness or clipboard. No external logger or callbacks are installed. An
  internal diagnostic sink accepts only the pinned renderer's exact finite
  known-mode notification; every other diagnostic invalidates the model without
  formatting or retaining its arguments. Retirement closes the response pipe,
  joins the reader, closes the emulator and detaches the borrowed ledger and
  parser references. Only the generation owner retires input accounting.
- An input record contains connection alias, sequence, timestamp, length,
  holder-derived origin and a keyed digest, not content. The origin includes
  the connection's kernel peer PID plus controller epoch and child generation
  when known. The in-memory history holds 64 records; a bounded metadata-only
  `input_intent` also precedes each terminal input queue admission in the
  existing owner-private event log. Intent is not delivery or submit proof.
  HMAC-SHA256 uses a supplied
  per-generation ephemeral key so short inputs do not become reusable plain-hash
  fingerprints. The holder generates a fresh ephemeral key per child generation,
  never persists or exposes it, and clears the temporary key copy. Tests supply
  deterministic synthetic keys.
- A local controller connection is not proof of a human or a remote principal.
  Records deliberately do not make either assertion. The peer PID identifies
  the connection's kernel credential, not an independently reverified live
  process or whoever may later receive a passed descriptor. Metadata is not
  process-control or wake authority. Missing peer evidence remains `unknown`;
  there is no admitted remote/human source label. Time reversal, sequence
  exhaustion or byte-counter overflow invalidates accounting and holds unknown.
- Prompt layout observations reuse the conservative framed-input recognizer.
  Unsupported harness/layout, busy markers and dialogs report `unknown`. A
  recognized empty layout is not native idle evidence. Enter, LF, bracketed
  paste and empty redraws do not erase unconfirmed input bytes.
- Screen text is excluded from ordinary observation JSON and diagnostic
  formatting. Only the separate explicit local screen read returns text, using
  its bounded representation and existing peer/attach-policy checks.

## Holder shadow integration

- The model starts only after successful child setup, at the native initial
  80x24 geometry rather than the previous viewer's dimensions. A failed spawn
  cannot retain an earlier model. Unsupported harnesses do not allocate one.
- Only current-generation output accepted past the existing console
  backpressure boundary reaches the renderer. Deferred chunks do not advance
  the model before their existing stream/console admission, or get fed twice
  when retried. Queued/deferred output makes observations unknown.
- Controller input first prepares metadata without mutating accounting,
  flushes earlier console/lifecycle records, and synchronously appends its exact
  intent through the existing record lock and synced, rotated event writer.
  Only a successful append advances the independent ledger and permits enqueue.
  A busy record lock refuses the batch without retaining input for automatic
  replay. An ambiguous append failure holds storage/accounting unavailable and
  admits no further terminal input. Missing accounting also refuses input.
  Readonly and already-full-queue refusals do not enter that accounting.
  An intent survives a later enqueue failure as uncertainty, never as delivered
  bytes, and later intents cannot reuse its sequence. Event validation binds
  controller, epoch, child generation and timestamp and accepts only a keyed
  digest and bounded length; unrelated events cannot carry input metadata.
  This is bounded local history, not an unbounded audit archive or a source of
  restored live authority. A write outcome is separate from a submit receipt.
  Enqueue is not proof of
  a human, a completed write or submission. Controller-transfer barriers,
  lifecycle transitions, missing children, storage failures and EOF all prevent
  current observations. Existing child custody and console bytes are unchanged;
  input now requires successful audit admission before its queue effect.
- The serial worker returns bounded, metadata-only write outcomes: sequence,
  controller epoch, child generation, length, accepted byte count, completion
  time and a finite outcome code. Complete, failed, revoked, cancelled and
  expired writes retain all input debt. An adapter error never enters metadata.
  Invalid byte counts refuse progress claims. The native adapter's zero/nil
  poll result still retries after rechecking authority/deadline, with a short
  cancellable pause rather than a busy loop.
- The actor matches each outcome to its retained intent before adding a local
  `input_outcome` event. A result from a retired generation cannot update current
  accounting; duplicate, misbound, time-reversed or evicted evidence holds
  accounting unavailable. Both the result channel and in-memory outcome history
  hold at most 64 records. A full result channel never blocks takeover barriers
  or worker retirement: it marks result loss, holds observation unknown and
  refuses later input admission for that generation. Outcome events retain
  existing storage backpressure and ambiguous-write handling. On retirement,
  outcomes not consumed/persisted remain uncertain intents, not inferred writes.
  The generation owner clears outcome history together with its other metadata.
- The serial terminal worker returns bounded resize acknowledgements, including
  the admitted serial, controller epoch, child generation, dimensions and a
  fixed outcome code. Expired/revoked/cancelled work does not call the adapter;
  a failed resize is not reported applied or retried. A blocked resize still
  precedes the controller-transfer barrier. Neither raw adapter diagnostics nor
  screen contents enter the acknowledgement.
- Both pending admissions and result queues hold at most 32 resize records.
  Result loss never blocks a controller barrier or cleanup join: it makes
  screen evidence unavailable and refuses later resize admission. The actor
  matches results in admission order; misbound, duplicate or reordered results
  invalidate the observer. Old-generation results cannot update a new one.
  Retirement clears the metadata and refuses serial reuse until a new child
  generation begins. No resize outcome clears input debt or proves submission.
- The holder factory now shares one cancellable gate between completed reads
  and resize effects. Prior read bytes enter the existing bounded output queue
  before the resize marker, and later reads cannot pass that marker. The actor
  applies geometry only when it consumes the matching successful marker, by
  resizing the existing model rather than constructing an empty one. Pending
  admission or queued output hides current screen evidence. Markers never enter
  console output, replay or persisted records. A legacy unordered worker still
  retires geometry-changing observations rather than guessing their order.
- Native reads use 50 ms context slices so an idle reader does not indefinitely
  hold the ordering gate. Only an explicit deadline result is a poll boundary;
  EOF, final bytes and arbitrary errors remain terminal evidence. The resize
  wait shares its existing operation deadline and rechecks authority before the
  effect. Console backpressure may expire the resize without running it, but
  cannot strand a controller barrier. A full marker queue holds unknown instead
  of blocking the worker or replaying the resize. Idle polls reuse their chunk
  buffer; queued bytes retain independent ownership.
- Parser fragments, current buffers and the independent input ledger survive
  an ordered resize. Partial output still holds unknown; neither a resized
  empty-looking frame nor a completed write clears input debt. Model bounds are
  checked after geometry changes too. Failed, unordered, lost or misbound
  evidence cannot revive an observer already retired for another reason. This
  wiring has synthetic acceptance only; native resize/rendering acceptance is
  still required before the feature is done.
- Model failure invalidates only the observer and records a finite internal
  reason; it does not turn unsupported terminal evidence into a child/process
  storage failure. Resize, unsupported output, renderer-construction failure,
  unsupported harnesses and EOF do not clear the independent input ledger;
  later admitted input still advances its bounded metadata and byte accounting.
  EOF is not proof of process exit. A same-generation reset cannot clear debt.
- Cleanup, quarantine, child replacement and every holder return retire both
  components. The ledger owner clears its key, metadata backing array, timing
  and counters. A partially constructed renderer cannot retire its borrowed
  ledger. Failed/zero-key ledger construction admits no renderer and is not
  silently retried within the generation.
- Provenance comes from the stored holder viewer, not the caller's request
  pointer. The connection worker carries the existing same-user kernel peer
  result into that viewer; the actor adds its current epoch/generation.
  Client frames cannot supply these metadata fields. Existing protocol version,
  peer checks, role grants and readonly refusals are unchanged.

## Live metadata status

The declaration decoder admits the explicit `qwen` label for host-held sessions,
alongside the existing harness labels. It does not normalize aliases, select a
vendor executable, invent login/resume flags or inspect credentials. The declared
command and restart command remain operator-supplied. A decoded Qwen host now
reaches the same bounded observer through the ordinary holder factory.

Qwen container declarations remain refused: there is no admitted container
credential/transcript layout for that harness. The container spec and holder
config decoder retain that boundary. Synthetic framed-layout tests exercise
draft/empty/unknown states and retained input debt, not native Qwen UI acceptance
or proof that a submitted prompt has completed. Unknown vendor layouts stay
unknown; a host label is not positive idle evidence.

The separate optional `input_status` operation returns input state, draft/input
timing, unconfirmed byte count, sample time and its incarnation/generation. It
has no screen-text field. Existing v2 `hello`, `status` and persisted `State`
representations stay unchanged for older strict clients. The holder requires
the current incarnation and an interactive or readonly local attach policy;
existing local transport peer admission still applies.

Only explicit declared status/inventory reads probe the operation, after
the backend's live custody, peer and holder identity checks succeed. Lifecycle and
readiness observations keep their existing exchange. The optional probe has a
one-second deadline. Older holders may refuse or close; missing, stale,
misbound or invalid metadata becomes `input_state: unknown`, not a new holder
liveness failure. Draft timing is never reconstructed from a saved file.
Recognized empty layout is still not positive native idle or submit evidence.
Container read wiring is present, but native engine/holder acceptance is unfinished.

Synthetic/in-memory tests exercise holder policy, strict request/reply fields,
sample freshness, generation binding and absence of raw text or persisted live
evidence. The actual manager and CLI fixture paths are covered without a native
process, terminal or socket. Removing the manager projection makes its
regression fail; the restored selection passes repeated race runs.

## Explicit local screen read

`citadel sessions --node-config-dir /absolute/private/config screen NAME`
returns one JSON snapshot, not a live stream. Its `text` field may contain
sensitive terminal contents; do not pipe it to telemetry or shared logs. It is
separate from the metadata-only list/status output and never enters persisted
State, metadata events or diagnostic formatting. Existing console logging is
unchanged. The command uses only the existing local manager and does not start
the worker, log in, install trust or attach a controller.

The manager shares the ordinary live scope/peer/identity proof before requesting
the separate `screen` operation. Local interactive or readonly read policy,
current declaration/version, running classification, incarnation/generation
and fresh sample metadata must agree. The probe deadline is one second within
a five-second CLI operation. An unsupported old holder, denied policy,
incomplete output, uncertain resize, retirement or invalid sample refuses the
read without emitting partial/stale text. No fallback reads saved state or logs.

Text is UTF-8, at most 8 KiB, and uses plain newlines instead of renderer CRLF.
Other terminal controls are refused. Current main/alternate buffer content is
used, never scrollback. An unfamiliar layout can still be read locally while
its input state remains unknown. Snapshot reads do not enqueue input, change
controller ownership, submit text or prove native idle.

The failing-first explicit-read fixture, strict in-memory wire tests, actual
fake-manager path and CLI fixtures cover these boundaries. Removing the actual
manager read hook makes the regression fail. The restored combined race suite
passes five repetitions; macOS arm64/Windows amd64 package and CLI compile-only
checks pass. This is not native screen or prompt acceptance.

## Container read routing

The same explicit list/status/screen commands now select host or container
custody from the current declaration. Host lifecycle control remains unchanged:
start/stop/restart still refuse container declarations. A read never wakes,
sleeps, recreates or reconciles a container. Runtime selection retains the
existing preference/override policy but its read-path capability probes share
the operation's cancellation; cancellation is not evidence for engine fallback.

The container reader uses a runner with no credential store, tmpfs resolver,
ready wait or mutation callbacks. Its engine observations are fixed `inspect`
requests, and raw engine errors are replaced by a static refusal. A missing
container returns `not_started` with unknown input; a non-running one returns
`not_running`. It does not inspect volumes to guess whether a session is asleep.
A missing private holder view is refused without creating any directory or
reading logs. Runtime selection and the read share a five-second context, with
up to one additional second for subprocess pipe cleanup after cancellation.

Before optional input/screen reads, the source declaration revision, harness,
image, volume and canonical incarnation must match the engine record. A fresh
engine check also binds the actual socket peer's host PID to the same running
incarnation. The saved record, authenticated hello and live state must agree on
holder, container custody, incarnation, protocol, binary and rendered declaration
revision. The rendered holder revision is derived from the current source
configuration, not confused with the source revision stored on the engine.
Stops, drift, outdated holders and denied local read policy never yield current
input or screen claims. Older optional-operation failures keep input unknown.

Private-file, injected-peer, fake-engine and CLI fixtures cover these checks,
mixed inventory and the real factory's lazy router. Removing that factory hook
makes its regression fail. No native engine, socket, session, service or
credential action was used for these local tests. Native acceptance remains an
operator-owned requirement.

The wrong-peer engine-binding fixture also fails if its actual peer-PID guard
is removed. Both negative controls are restored before final verification.

## Shared read transport fixtures

In-memory duplex connections now exercise the actual client, framed codec,
holder server and request dispatcher together, with serialized synthetic holder
state. Both host and container custody record shapes are covered. The fixture
does not open a socket, authenticate a native peer, start the complete holder
runtime or prove either backend's custody.

The round trips preserve input debt after queued text containing Enter and a
later empty redraw. Explicit screen text remains separate from legacy status,
hello, input metadata and intent events. Read operations do not change the
controller or add terminal input. The same existing connection rechecks local
read policy, incarnation and current observation boundaries. A client bound to
an old hello rejects new-generation screen and input samples; a fresh handshake
can read the new child. Partial/queued/deferred output, control handoff, stop,
quarantine, storage failure and observer retirement yield no screen and unknown
metadata rather than stale text. Local readonly policy retains read access.

Removing the actual request-dispatch hook makes the round-trip fixtures fail.
Removing its per-read local policy check also makes the denied-policy fixture
fail. Both negative controls are restored. These are shared protocol regressions,
not native transport, vendor-layout, producer-admission or submission acceptance.

## Dependency boundary

The renderer is pinned to upstream
[`6f97b1495a3a`](https://github.com/charmbracelet/x/tree/6f97b1495a3a11e6347be780d7bb64114a9c1c77/vt).
Its compatible graph changes ANSI 0.10.1 to 0.10.2 and colorprofile to 0.3.2,
and adds VT/Ultraviolet support modules. The newer VT tag selected ANSI 0.11,
which did not compile with the existing cell-buffer UI dependency. That trial
was removed; this slice does not migrate the UI stack. Full repository CI and
native rendering acceptance remain required for the selected dependency graph.
The pinned upstream parser has a fixed 4 MiB data buffer per renderer; the 8 KiB
wrapper limits do not claim that the entire emulator uses only 8 KiB of memory.

## Remaining #1656 implementation

1. Complete native resize/rendering acceptance for the ordered marker path,
   without inferring geometry from a queued request or erasing input uncertainty.
2. Complete producer distinctions only through separately verified admission
   paths; the existing local-peer evidence does not attest a human. Reconcile
   submission only with separately verified harness evidence, not complete
   terminal writes, Enter or an empty redraw. Qwen host declaration admission is
   wired, but container admission and native vendor-layout acceptance remain held.
3. Finish lifecycle/submit reconciliation on top of bounded input intents and
   write outcomes. No terminal response wait or raw input persistence
   belongs in the actor's metadata audit. Keep existing record backpressure and
   never replay an ambiguous append as if it had failed without an effect.
4. Complete full host/container transport regressions and operator-owned native
   status/screen acceptance. Read wiring is implemented; neither saved state nor
   an empty-looking screen becomes current input authority.
5. Add holder/transport/CLI fixture coverage and native canary acceptance. Current
   tests do not prove that a real harness's redraw is idle, or that its inputs
   have been submitted. The issue stays open until its acceptance is satisfied.

The dependent #1657 wake operation must require positive idle evidence, coalesce
and back off before allocating offers, and retain pasted-but-unsubmitted uncertain
input. No second terminal-poke path, automatic Enter, live canary, installation,
credential operation or service action is part of this WIP checkpoint.
