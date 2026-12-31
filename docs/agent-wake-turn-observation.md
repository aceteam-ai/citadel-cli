# Wake turns: human-vs-wake observation and custody contract

Refs #1442 and #1528. This is a design DRAFT for review, not an adapter,
storage format, wire field or permission to wake a lane. The
[supervisor design](agents-wake-design.md), the
[quota contract](agent-wake-quota-policy.md) and the
[atomic reservation proposal](agent-wake-atomic-reservation.md) keep their
gates. Nothing here activates #1442, which stays inactive.

The contract is written so a platform-side pinned Codex capability preflight
can target it: the preflight answers "can this native build give the node the
evidence this document requires", and the node never admits a wake when the
answer is anything but yes.

## The gap

Wake admission needs to tell three situations apart for one lane:

1. A human is working in the lane (a turn they started is running, or they are
   present and may start one).
2. A wake turn the supervisor started is running.
3. Neither, proved.

The node has no authenticated way to make that distinction today. The tmux
screen recognizer behind `harness_busy` (`laneop.ReadScreen`) is a layout
heuristic: it can say "something is busy", never who started it, and an absent
busy marker proves nothing. `harnessdriver.CodexTurn` projects a supplied
stream, but its source and identity are caller assertions
([turn projection](codex-turn-projection.md)). Neither is custody evidence.

## Principles

- **Origin is positive evidence of the supervisor's own act, never an
  inference.** A turn is a wake turn only when the supervisor can bind it to
  its own committed attempt. Every other turn is human or unknown.
- **Unknown is treated as human.** An unknown origin, an unbound turn or an
  unreadable observation holds the lane. It never admits a wake and never
  releases wake custody.
- **Observations can hold, never authorize by themselves.** A busy hint, a
  completion event or an idle reading may move a lane toward hold. Only the
  exact receipts below may release custody.
- **No credentials, no transcripts, no prompt content.** Observation uses the
  node's own process table, the supervisor's own native channel and the
  operator's lane declaration. It never opens a harness credential file, a
  session transcript (`sessiontranscript` is out of bounds for this purpose)
  or the content of a turn.
- **Uncertainty never refunds and there is no fresh ledger**, exactly as in the
  quota and reservation proposals. Nothing here adds a release path those
  documents do not already have.

## What makes an observation authenticated

An observation counts only when every field comes from a node-owned source:

| Field | Source | Never from |
| :- | :- | :- |
| Lane and harness binding | The operator's private lane declaration, rechecked by the existing lane binding proof (`laneop.NewBindProver`, `laneop.NewBoundProcessRechecker`) | A payload, a peer message, a lane name alone |
| Harness kind | The node's process table (`laneop.NewHarnessKindResolver`), per process incarnation | Argv text alone, a payload claim |
| Process incarnation | Pid plus kernel start time plus executable identity, the same shape the kind resolver keys on | A bare pid |
| Native thread or session id | The supervisor's own channel reply (Codex) or the argv of a process the supervisor itself started (Claude Code) | Recency, a "most recent session" selector, a scan |
| Native turn id | The reply to the supervisor's own submission on that channel | A notification the supervisor cannot correlate to its own request |
| Observation time | The quota model's trusted clock context | Wall clock alone, a caller timestamp |

An observation that is missing any field, or whose binding no longer
rechecks, is `unknown`.

## Turn origin per harness

### Codex

The wake attempt is a submission on a channel the supervisor opened itself,
against the operator-declared exact thread. A turn is `wake` only when:

1. the supervisor's submission returned a native turn id on that same channel,
2. that turn id is recorded against the exact reservation and attempt before
   any later observation of the thread is believed, and
3. the native protocol, on the pinned build, reports turns on that thread
   started by other clients, so a turn the supervisor did not start is visible
   as foreign rather than invisible.

Any running turn on the thread whose id is not bound to the supervisor's own
attempt is `human`. If the pinned build cannot report foreign turns on a
thread, or the supervisor cannot hold the thread exclusively, every reading
outside its own channel is `unknown` and the lane stays held. A separate
interactive process of the same harness bound to the same lane (from the
process table) is `human present` even with no turn running.

### Claude Code

The wake attempt is a print-mode exact resume the supervisor started itself.
The wake turn is identified by that process incarnation and the exact session
id in its own argv; no socket capability is assumed until its own pinned proof
exists. Any other live process of the harness whose observed session id is the
lane's session, or any interactive process bound to the lane, is `human
present`. A process the node cannot positively identify is `unknown`.
Session ids are compared through `laneinventory.NormalizeThreadID`, never by
prefix.

### Screen hints

`laneop.ReadScreen` stays a hint for both harnesses. A busy or dialog screen
holds; a quiet screen does not establish absence of a human or of a turn.

## Observation verdicts

A future observer reduces the evidence for one lane to one closed verdict:

| Verdict | Meaning | Wake admission |
| :- | :- | :- |
| `wake_running` | A turn bound to this lane's own committed attempt is running | Hold. New messages belong to the next batch |
| `human_running` | A turn not bound to a wake attempt is running | Hold |
| `human_present` | An interactive harness process is bound to the lane, no turn proved running | Hold |
| `idle_proved` | Exclusive custody of the thread, no foreign client, no running turn, binding rechecked | May proceed to quota and resource admission, nothing more |
| `unknown` | Anything else, including a capability the pinned build lacks | Hold |

`idle_proved` is not permission to launch. It is one required input to the
existing reserve path, which still needs its own clock, store and disk
evidence and the single host/pool commit.

## Custody record and release

Custody is the existing `agentquota` per-lane record. This contract adds the
facts a future adapter must bind into it, not a second ledger.

| Quota phase | Turn evidence this contract requires |
| :- | :- |
| `Reserved` | No native submission yet. No turn id. Release still needs a stop id and confirmed inactivity |
| `Attempting` | The submission was sent on the supervisor's own channel or the process was started. The native turn id (Codex) or process incarnation (Claude Code) is bound as soon as it is returned, at most one per attempt |
| `AttemptUnknown` | The reply was lost, the turn id never arrived, or a turn appeared on the thread that could be either. Charge and custody stay; the lane is held |
| `Stopping` / `StopUnknown` | Unchanged from the quota contract. An interrupt sent is not a stopped turn |
| `Inactive` | Reached only through `PlanConfirmInactive` with the receipt below |

The inactivity receipt for a wake turn must bind the exact lane, reservation,
attempt and stop ids from the quota contract, plus:

- **Codex:** the bound native turn id reported terminal on the supervisor's
  own channel, and the supervisor's native process for that attempt observed
  exited by the supervisor itself (reaped, with the same incarnation). Idle
  alone is an unknown completion in the turn projection and does not count.
- **Claude Code:** the exact process incarnation the supervisor started,
  reaped by the supervisor, with no descendant left in its process group or
  scope.

Release rules, each pinned by a later fixture:

- A timeout, a deadline, a restart, a worker exit or an age boundary never
  releases custody. The quota contract's `HoldDeadline` stays a stop
  requirement.
- A human turn never releases wake custody and is never charged as a wake.
  If a human starts a turn while a wake turn holds custody, the wake custody
  stays and the lane reads `human_running` until both the wake receipt exists
  and the human turn is no longer observed.
- A turn that appears between the wake submission and the binding of its
  turn id cannot be attributed. The attempt becomes `AttemptUnknown`; it is not
  retried, not resubmitted through another adapter and not refunded.
- A receipt observed for one attempt is never reassigned to a later attempt
  on the same lane, and is re-observed, not rewritten, after an unrelated
  aggregate commit, as the quota contract already requires.
- A config, harness, credential, lease or process incarnation change does not
  select a new empty ledger. A replaced lease inherits no wake custody and no
  wake authority; the old custody stays until its own receipt.

## What the platform preflight must prove

For one pinned Codex build, the preflight answers each question with
evidence, and the node treats any missing answer as `unknown`:

1. A turn submission returns a native turn id synchronously on the submitting
   channel.
2. Turns started on the same thread by another client are reported to the
   supervisor's channel, or the thread can be held exclusively so no other
   client can start one.
3. Turn completion is reported per turn id, distinct from idle.
4. The native process for the attempt is a child the supervisor can reap and
   identify by incarnation.
5. The effective sandbox and approval configuration match the governed lane
   policy, as the supervisor design already requires.

The result is a closed verdict, proposed as `supported`, `unpinned_build`,
`missing_turn_id`, `missing_foreign_turn_signal`, `missing_turn_completion`,
`missing_process_custody`, `config_mismatch` and `unknown`. Only `supported`
can lead to `idle_proved`. The verdict carries no credential, path, prompt or
transcript. Claude Code needs its own equivalent proof before its print-mode
path is admitted.

## Fake proofs required before an implementation review

Deterministic fixtures, with a fake native channel, fake process table and
fake clock only, for:

- a wake turn bound and confirmed inactive through the exact receipt;
- a foreign turn on the thread while idle, and while a wake turn runs;
- a turn appearing before the wake turn id is bound (`AttemptUnknown`, no
  refund, no resubmission);
- a lost submission reply, a lost completion, an idle without completion and a
  completion without process exit (all keep custody);
- an interactive process bound to the lane with no turn (`human_present`);
- a build lacking each preflight capability (each `unknown`, lane held);
- a binding that fails its recheck, a replaced lease, a restart and a
  config change (no fresh ledger, no inherited authority);
- a receipt offered for the wrong attempt or a later attempt (refused).

Fake fixtures prove only these invariants. They do not prove native protocol
behaviour, process containment, exclusive thread custody or deployment safety.

## Not in this draft

No observer, adapter, native client, process launcher, hook, installer, wire
field or backend change. Live intake, native submission and activation remain
held behind the gates in the supervisor design. The next source slice, after
review of this contract, would be an inactive pure verdict reducer over typed
fake observations, with no production caller.
