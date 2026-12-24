# Guarded wake integration status

Refs #1442. This is a source checkpoint, not a running supervisor or live wake
acceptance. An existing harness screen recognizer supplies a busy observation;
guarded tmux delivery now uses that observation before paste and again before
Enter. An initial refusal records `harness_busy`. If activity starts after a
paste, the result stays `submission_unknown`, with no Enter and no automatic
retry. Existing human draft and dialog refusals retain precedence.

The recognizer is a bounded layout heuristic, not native execution or custody
proof. An absent busy marker does not establish that a harness is idle. This
change neither introduces a wake operation nor authorizes unattended input.
The proposed human-vs-wake turn observation and custody contract is in
[agent-wake-turn-observation.md](agent-wake-turn-observation.md) (design only).

## Remaining product path

| Component | Current boundary | Required follow-through |
| --- | --- | --- |
| Declared holder | Local protocol, lifecycle and controller ownership exist | Screen/input ledger (#1656), then fixed-template guarded wake (#1657); status must distinguish unknown input from an empty prompt |
| tmux operations | Capture and authorized literal delivery exist | Shared wake refusal rules, fixed template, per-target coalescing, exact declared binding and wake audit (#1659) |
| Inbox observation | No node supervisor listener is wired | Non-consuming observation of an existing exact session, authenticated binding, replay and honest liveness; no replacement inbox or credential borrowing |
| Durable schedule | No node schedule-to-wake adapter is wired | Schedule owned outside the harness sends an ordinary session message; pending inbox state feeds the same guarded wake path |
| Quota recovery | No seat-event-to-wake adapter is wired | Distinguish a usage-limit screen from a human question; quota recovery must retain the same draft, dialog and activity refusals |
| Native backend | No optional native wake is wired | Use the holder hook point only after exact-thread, input-preservation and uncertain-submission acceptance; never fall back after an ambiguous attempt |

A durable schedule must survive harness and node restarts without depending on
a harness-local timer. This repository checkpoint does not implement server
schedule persistence or renewal. Schedule hints carry no prompt content or
approval authority, and must not become a second terminal-poke path. Pending
work remains pending while a human draft, dialog, active turn or unknown state
holds the session.

Before the full issue can close, the product still needs durable coalescing and
backoff, restart and uncertain-attempt handling, exact session ownership,
installer and opt-in controls, and native canary evidence for both refusal and
successful delivery. No service installation, live session input, schedule
creation, credential access or configuration change is part of this checkpoint.
