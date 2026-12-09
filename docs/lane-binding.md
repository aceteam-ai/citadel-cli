# Local lane binding

Linux only. Every other operating system refuses all lane operations (verify,
capture and send), and the node does not advertise `LANE_OPERATION` there.

`citadel lane bind` is intended to run as a SessionStart command hook that is
still a child of the active harness process. The tmux pane root must inherit
`ACETEAM_SESSION_NAME` before the harness starts. The command does not accept a
lane name, node ID, pane ID, API URL, or ticket from its caller.

The node worker and hook process must run under the same non-root Linux user.
The worker creates a mode `0600` Unix socket in a private mode `0700` child of
the node configuration directory. It checks the socket peer's process
ancestry, the installed harness executable, the tmux pane and server, and the
lane label from the pane root's environment. A readable harness environment
must carry the same label. The harness may be a descendant of the pane root or
the pane root itself (a pane started directly with the harness, or a wrapper
that exec'd it).

As a rule, the bind is refused when two harnesses appear in the chain from the
peer up to and including the pane root: a harness started inside another
harness does not get a binding. There is one exception. A pinned native
harness whose direct parent is a pinned script wrapper of the same kind counts
as one harness. A third harness in the chain is always refused, wrapper or not.

Linux Yama `ptrace_scope` must exist and be between 1 and 3. A missing file or
a value of 0 refuses binding.

The worker holds the socket peer's pidfd (`SO_PEERPIDFD`, Linux 6.5 or newer)
for the life of the ticket. It refuses to issue a ticket if that process has
exited, even if its socket is still held open by a child. The pidfd is closed
when the ticket is consumed or its connection ends. An expired ticket's pidfd
usually closes at about expiry, when the connection's read deadline (set to the
ticket lifetime) ends the connection. It also closes at the next issue sweep or
when a consume attempt rejects the ticket, if either comes first. A kernel
without `SO_PEERPIDFD` cannot tie a process ID to the connection, so binding is
refused on it and `citadel lane bind` says so. The worker keeps a random ticket
in memory for 60 seconds. The hook keeps its socket connection open while it
calls the `lane_bind` MCP tool. When the ticket is consumed the worker checks
again that the peer is alive and unchanged, that the process proof still holds
and that the tmux pane and server are the same.

Installed harness executables are pinned from the worker's own `PATH` at
startup. If the service unit's `PATH` does not include the harness directory,
or the harness replaces itself, every bind refuses until the worker restarts.

The hook needs `ACETEAM_API_KEY` for the current lane lease. The CLI reads the
node ID and API base URL from the saved device configuration. The backend
requires an active owner-approved `lane:operate` grant for that exact key and
node. A missing proof, grant, or lease leaves the binding unchanged.

Capture and send jobs carry the node-attested tmux server and harness process
identity (`tmux_server_pid`, `harness_pid` and `harness_start`), and a job
without them is refused. The worker checks that identity again before capture
and before each send mutation. Shell permission and the node passcode continue
to gate capture and send. Verification of a local bind ticket is exempt from
the passcode but not from the live shell permission, which is read before the
ticket is consumed and again before facts are returned. The ticket is a
retained-payload secret and is dropped from every retained copy.

## Supported harnesses

`laneop.harnessExecutables` is the list of harnesses a binding can name, and
the executable names each is pinned from on the worker's `PATH`. Codex, Claude
Code, Qwen Code and opencode take the same path: the same process, pane and label proof,
the same pinned-inode process check, the same ticket, and the same
bound-process recheck around capture and send. A Qwen Code install is the npm
script `@qwen-code/qwen-code` (the harness registry's `binary` for the `qwen`
entry is `qwen`), so the process must be the pinned `node` binary running that
exact script, as for the other node-based harnesses. A pinned Qwen process never
satisfies a Codex or Claude Code binding, or the other way round.

The harness name is `qwen`. That matches the harness name the transcript reader
and the lane inventory already use for Qwen Code. It is a node-side choice: the
platform's lane vocabulary today is `codex` and `claude-code`, and the platform
side has to learn `qwen` before it can bind a Qwen lane. The registry alias
`qwen-code` and any unknown name are refused.

If a Qwen Code process starts a child whose command line also names the pinned
script, two processes of the same chain match; `selectHarness` accepts that only
for a script wrapper whose direct child is a pinned native binary, so any other
shape refuses. A child that does not name the pinned script as its first
argument does not match and is not a candidate. Neither shape has been observed
against a live Qwen Code.

### opencode lanes

The harness name is `opencode`, the name the transcript reader and the lane
inventory already use, and the harness registry's `binary` for that entry is
`opencode` (`TestOpencodeExecutableMatchesRegistry`). As for Qwen, the platform
side has to learn the name before it can bind an opencode lane. `opencode-ai`,
`OpenCode` and `opencode2` are refused.

An opencode install is one of two shapes, and both are covered by the existing
pinned-inode rules with no opencode-specific code:

- The native executable itself: a curl or Homebrew install, or the 2.x npm
  wrapper package after its postinstall has hard-linked the native binary over
  its `bin` stub (`script/postinstall.mjs` and `script/pack.ts` at v2.4.5). The
  pane then runs the pinned file, checked by `/proc/<pid>/exe` against the
  pinned inode.
- A node launcher script that spawns the native binary and waits (the 1.x
  `bin/opencode`, and the 2.x `opencode.cjs`). The identified process is the
  pinned `node` running that exact script, as for Qwen Code. The native child
  is not pinned and is never the identified process, and the launcher lives as
  long as the child does.

A 2.x npm install made with scripts disabled leaves a stub that exits at once,
so nothing ever matches it. The shapes are read from the packaging source of
opencode v1.19.6 (the node launcher `packages/opencode/bin/opencode`) and v2.4.5;
no live opencode install was inspected. A pinned opencode
process never satisfies another harness's binding, or the other way round. The
`opencode2` alias command is not pinned: a pane started through it does not
bind.

A pinned launcher attests the wrapper, not the program it runs. The pinned
`node` and script prove that the process in the pane is the installed
`opencode.cjs`; they say nothing about the child it spawns. That launcher runs
whatever `OPENCODE_BIN_PATH` names, or a cached `.opencode` beside the script,
or else the platform binary found under `node_modules`, so a same-user process
that controls its environment or those files decides what actually runs. This
is outside the same-user threat model above and costs nothing for capture,
which only reads the pane. It must be resolved before opencode becomes
sendable: either attest the child (its executable inode, or the launcher's
environment) or accept only the native shape. Do not add `opencode` to
`sendableHarnesses` without that.

opencode is not in `sendableHarnesses`. `lane_send` to an opencode lane refuses
with `harness_send_unsupported` before anything is typed or written to the
ledger, exactly as for Qwen Code (`TestOpencodeSendRefusesBeforeTypingOrLedgerWrite`),
and capture works (`TestOpencodeCaptureStillWorks`). There are no screens
captured from a live opencode terminal, so how its input box, busy marker and
confirmation dialogs read in a plain capture is not established. Lifting the
refusal needs live-capture fixtures and a reviewed recognizer in `screen.go`,
then adding `opencode` to `sendableHarnesses`.

### Screen recognition for Qwen Code lanes

`ReadScreen` is harness-agnostic and has no fixtures captured from a live Qwen
Code terminal. What is pinned (`TestQwenSendRefusesWhatItCannotRecognize`, with
synthetic screens): a send into a screen the recognizer cannot prove is an input
box refuses with `unknown_screen` and types nothing, and a box that shows text
refuses with `human_draft_pending`. What is not established: how Qwen Code's
real input box, placeholder text, busy marker and confirmation dialogs look in a
plain capture. If its box matches the generic framed-box rule with an empty
draft, a send would type into it; if its busy marker is not `esc to interrupt`,
the busy flag will read false.

Remaining before Qwen Code lanes are fully supported for send: capture real
screens (idle, busy, confirmation) from a live Qwen Code, add reviewed fixtures
and recognizer rules for them, and confirm the busy wording. That is native
acceptance after merge. Capture needs no recognizer.

## Trust boundary

The lane label proves what the pane root's environment says, not the owner's
intent. Any process running as the same user can open a pane with any
`ACETEAM_SESSION_NAME` and run the pinned harness there, and then bind that
label. This feature does not defend against a hostile same-user process. The
protection against taking over a lane rests on the backend grant and lease, and
on the incumbent fields the backend sends with verify (`NewIncumbentDead`
accepts a replacement only when the previous harness is definitively gone).
The same user can also fill the 64 ticket seats for 60 seconds at a time and
delay other lanes' binds. A per-peer seat cap would not add protection: any
process running as that user can open more connections, so the limit is on the
user, not on a peer identity.

## Send is refused for Qwen Code and opencode lanes

A Qwen Code or opencode lane binds and can be captured, but `lane_send` refuses it with
`harness_send_unsupported` (a successful result with `status: rejected`, like
every other send refusal). `ReadScreen` has no reviewed Qwen recognizer: the
empty Qwen box always shows a placeholder, the busy guard looks for
`esc to interrupt` where Qwen shows `esc to cancel`, and an input holding only
whitespace during a turn reads as empty. Nothing is typed.

The harness kind is never read from the job. `laneop.Service.HarnessKind`
(production: `laneop.NewHarnessKindResolver`) identifies the attested
`harness_pid` from the worker's own process table, and `sendableHarnesses`
lists the kinds whose screens are reviewed (`codex`, `claude-code`). A process
the node cannot positively identify as exactly one kind refuses with
`harness_unverified`; nothing is ever allowed because it is not recognized as
Qwen.

Ordering: the pane and process-identity checks run first, so a dead or
restarted harness is still a recorded `binding_mismatch`. The first kind check
comes next, before preflight, the ledger `Reserve` and any buffer load, so a
refusal there writes no record and the same offer can be sent once the refusal
is lifted (at the node layer; the platform keeps its own per-offer receipt).
The kind is read again right before the paste, because an `exec` keeps the pid
and start time. That second refusal happens after the `Reserve`, so it is
recorded as `rejected` and the same offer replays it.

### Identification across harness self-updates

Codex and Claude Code update themselves while their old process keeps
running, so identification cannot depend on the install being unchanged. The
resolver identifies a process in two ways:

- A record of a positive identification: the pid, start time and boot id, the
  kind, the executable's device and inode (read from `/proc/<pid>/exe`, which
  still works after the file is deleted) and, for an interpreted entrypoint,
  the script's device and inode. It is accepted only while the same
  incarnation still shows that executable and script, so an `exec` into
  another binary or script is a miss. The record is made at bind proof and at
  the first send, kept in memory, and written to `lane-harness-kinds.json`
  (mode 0600, bounded, pruned when the process is gone) next to the lane
  ledger, so it survives a worker restart. A missing, damaged or unwritable
  file is only a miss.
- On a miss, the same pinned-install check run against both the startup pins
  and the installs as they are now. This recovers a script replaced in place
  (after the replace, the script path no longer names the file the process
  loaded, so its inode cannot match the record) without a worker restart.

Residuals, which refuse with `harness_unverified` rather than send:

- A process never identified while its install was still pinned (no bind proof
  and no send before the old version was removed), on a versioned install
  whose old version is gone.
- A versioned interpreted install whose old script is gone and whose launcher
  no longer names it.
- A record lost to a reboot, a deleted record file, or a process that was
  bound before this record existed and has not sent since.

Lifting the Qwen refusal needs live-capture fixtures and a recognizer in
`screen.go`, then adding `qwen` to `sendableHarnesses`; the opencode refusal is lifted the same way.
