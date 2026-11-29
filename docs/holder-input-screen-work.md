# Holder input and screen work

Refs #1656 and #1442. This branch is **WIP**, not a completed holder feature or
native acceptance. The current `holderScreen` is an actor-owned component with
synthetic callers only. No holder, socket operation, status projection, command,
service or wake path constructs it yet.

## Current component

- A VT renderer keeps current main/alternate screen buffers, bounded to 160
  columns by 64 rows. Output is fed in the existing 16 KiB chunk ceiling, and
  the plain-text observation is at most 8 KiB. Partial escape/UTF-8 frames hold
  `unknown`; an overlong sequence, unsupported sequence, invalid resize or lost
  response drain invalidates the observation rather than reusing an old screen.
- Terminal response bytes go only to a discard drain, never to a real terminal,
  harness or clipboard. No external logger or callbacks are installed. An
  internal diagnostic sink accepts only the pinned renderer's exact finite
  known-mode notification; every other diagnostic invalidates the model without
  formatting or retaining its arguments. Retirement closes the response pipe,
  joins the reader, closes the emulator and clears the model's key, retained
  metadata backing array, parser reference and input timing/counters.
- An input record contains connection alias, sequence, timestamp, length and a
  keyed digest, not content. The in-memory history holds 64 records; it is **not**
  the durable input audit required by the issue. HMAC-SHA256 uses a supplied
  per-model ephemeral key so short inputs do not become reusable plain-hash
  fingerprints. Production integration must generate a fresh key per model and
  never persist or expose it. Tests supply deterministic synthetic keys.
- A local controller connection is not proof of a human or a remote principal.
  Records deliberately do not make either assertion. Time reversal, sequence
  exhaustion or byte-counter overflow invalidates the model.
- Prompt layout observations reuse the conservative framed-input recognizer.
  Unsupported harness/layout, busy markers and dialogs report `unknown`. A
  recognized empty layout is not native idle evidence. Enter, LF, bracketed
  paste and empty redraws do not erase unconfirmed input bytes.
- Screen text is excluded from ordinary observation JSON and diagnostic
  formatting. A later explicit local-only screen operation needs its own
  bounded wire representation and existing peer/attach-policy checks.

## Dependency boundary

The renderer is pinned to upstream
[`6f97b1495a3a`](https://github.com/charmbracelet/x/tree/6f97b1495a3a11e6347be780d7bb64114a9c1c77/vt).
Its compatible graph changes ANSI 0.10.1 to 0.10.2 and colorprofile to 0.3.2,
and adds VT/Ultraviolet support modules. The newer VT tag selected ANSI 0.11,
which did not compile with the existing cell-buffer UI dependency. That trial
was removed; this slice does not migrate the UI stack. Full repository CI and
native rendering acceptance remain required for the selected dependency graph.

## Remaining #1656 implementation

1. Integrate one model per child generation into the holder actor, including
   output, resize, controller transfer, restart, failure and retirement paths.
2. Bind sender metadata to the actual local peer and existing controller epoch;
   do not accept caller claims of human or remote identity. Reconcile queued,
   partially written, cancelled and applied input without inventing submit proof.
3. Persist bounded metadata-only input events with existing record backpressure.
   Handle audit failure before advertising complete input accounting; do not
   block the actor on a terminal response or discard existing console bytes.
4. Add live-only input state and draft timing to status without turning a saved
   state file into current input authority. Review protocol compatibility before
   extending the strict frame decoder. Add the explicit local screen operation
   and CLI, preserving peer, incarnation, scope and attach-policy checks.
5. Add holder/transport/CLI fixture coverage and native canary acceptance. Current
   tests do not prove that a real harness's redraw is idle, or that its inputs
   have been submitted. The issue stays open until its acceptance is satisfied.

The dependent #1657 wake operation must require positive idle evidence, coalesce
and back off before allocating offers, and retain pasted-but-unsubmitted uncertain
input. No second terminal-poke path, automatic Enter, live canary, installation,
credential operation or service action is part of this WIP checkpoint.
