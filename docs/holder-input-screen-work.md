# Holder input and screen work

Refs #1656 and #1442. This branch is **WIP**, not a completed holder feature or
native acceptance. The holder now owns a generation input ledger separately
from the shadow renderer for supported harnesses. Explicit host-declared status
reads now expose live metadata only. There is no raw-screen command or wake path,
and an observation never authorizes input.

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
  formatting. A later explicit local-only screen operation needs its own
  bounded wire representation and existing peer/attach-policy checks.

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
- Applied-resize acknowledgements are not implemented yet. An admitted
  nontrivial resize retires the model with `resize_unconfirmed`; its generation
  stays unknown, even if the native resize subsequently succeeds. Same-size
  repaint does not change renderer geometry. This limitation must be completed
  before the feature is considered done.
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

The separate optional `input_status` operation returns input state, draft/input
timing, unconfirmed byte count, sample time and its incarnation/generation. It
has no screen-text field. Existing v2 `hello`, `status` and persisted `State`
representations stay unchanged for older strict clients. The holder requires
the current incarnation and an interactive or readonly local attach policy;
existing local transport peer admission still applies.

Only explicit host-declared status/inventory reads probe the operation, after
the ordinary live scope, peer and holder identity checks succeed. Lifecycle and
readiness observations keep their existing exchange. The optional probe has a
one-second deadline. Older holders may refuse or close; missing, stale,
misbound or invalid metadata becomes `input_state: unknown`, not a new holder
liveness failure. Draft timing is never reconstructed from a saved file.
Recognized empty layout is still not positive native idle or submit evidence.
Container-manager status parity and the explicit bounded local screen CLI are
unfinished.

Synthetic/in-memory tests exercise holder policy, strict request/reply fields,
sample freshness, generation binding and absence of raw text or persisted live
evidence. The actual manager and CLI fixture paths are covered without a native
process, terminal or socket. Removing the manager projection makes its
regression fail; the restored selection passes repeated race runs.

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

1. Complete applied-resize acknowledgement and renderer recovery without
   inferring geometry from a queued request or erasing input uncertainty.
2. Complete producer distinctions only through separately verified admission
   paths; the existing local-peer evidence does not attest a human. Reconcile
   submission only with separately verified harness evidence, not complete
   terminal writes, Enter or an empty redraw.
3. Finish lifecycle/submit reconciliation on top of bounded input intents and
   write outcomes. No terminal response wait or raw input persistence
   belongs in the actor's metadata audit. Keep existing record backpressure and
   never replay an ambiguous append as if it had failed without an effect.
4. Finish container-manager live status parity and the explicit local screen
   operation/CLI, preserving peer, incarnation, scope and attach-policy checks.
   Host-declared metadata-only status is implemented; neither saved state nor
   an empty-looking screen becomes current input authority.
5. Add holder/transport/CLI fixture coverage and native canary acceptance. Current
   tests do not prove that a real harness's redraw is idle, or that its inputs
   have been submitted. The issue stays open until its acceptance is satisfied.

The dependent #1657 wake operation must require positive idle evidence, coalesce
and back off before allocating offers, and retain pasted-but-unsubmitted uncertain
input. No second terminal-poke path, automatic Enter, live canary, installation,
credential operation or service action is part of this WIP checkpoint.
