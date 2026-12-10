# citadel lane run

`citadel lane run` runs one coding task through one harness in a per-repo
quarantined lane (citadel-cli#2205). The harness and the model are untrusted;
the runner is the only trusted party. Run it as a non-root user: a root runner
is refused, and the Linux process containment is the only implemented one.

## The profile

Lane profiles live in `lane-profiles.yaml` in an owner-only directory (the node
config directory by default; directory mode 0700, file mode 0600). The parser is
strict: unknown keys, anchors, aliases, custom tags, soft limits and free-text
commands are refused, and every profile must name a registry harness whose
gateway status is `supported`.

```yaml
version: 1
profiles:
  - name: example
    class: quarantined            # the only class
    harness: <registry id or alias>
    model: <model id>             # pinned to every model variable
    credential_ref: <sealed-store name>   # a name, never a value
    private_repo: false           # true requires a proven egress lock
    keep_repo_instructions: false # true leaves the harness's own instruction files on
    protected_paths: [".github/**", "go.mod"]   # patterns, per path segment, "**" spans segments
    caps:                         # hard maxima, all enforced
      max_wall_seconds: 3600
      max_log_bytes: 67108864
      max_worktree_bytes: 1073741824
      max_patch_bytes: 1048576
      max_report_bytes: 65536
      max_changed_files: 50
    repo:
      toolchain: go               # go or python_uv, a row of a closed code table
      size_cap_bytes: 1073741824
      offline: true               # recorded in the digest; consumed by lane score and lane task validate ([lane-score.md](lane-score.md)) and the egress lock (#2208), not by lane run itself
```

### Example: a quarantined profile for an OpenAI-compatible gateway harness

This is a documentation example and a parser test fixture
(`internal/lanerun/testdata/lane-profile-example.yaml`, kept identical to this
block by a test). It is not shipped node config and nothing installs it. It
names the OpenAI-compatible harness `qwen`, which the shipped registry does not
mark `supported` yet, so today `lane run` refuses it with
`gateway_wire_unsupported`; it runs once that entry is verified and marked
supported, and every other field below already passes the strict parser.

<!-- lane-profile-example:begin -->
```yaml
# Example only: not shipped node config. Copy it to lane-profiles.yaml in the
# owner-only node config directory and edit the names.
version: 1
profiles:
  - name: gateway-example
    class: quarantined
    # An OpenAI-compatible harness reached through the gateway. It runs only
    # once its registry entry is marked supported.
    harness: qwen
    model: example-model-1
    credential_ref: example-lane-key   # a sealed-store name, never a value
    private_repo: true                 # needs a proven egress lock
    keep_repo_instructions: false
    protected_paths:
      - ".github/**"
      - go.mod
      - "**/*.sum"
    caps:
      max_wall_seconds: 1800
      max_log_bytes: 16777216
      max_worktree_bytes: 536870912
      max_patch_bytes: 262144
      max_report_bytes: 32768
      max_changed_files: 30
    repo:
      toolchain: go
      size_cap_bytes: 536870912
      offline: true
```
<!-- lane-profile-example:end -->

The toolchain table owns the setup argv, the test command template and the
target selection rule. A profile can name a row and nothing else about commands.
`.git`, `.gitmodules`, `.gitattributes` and `.lane` are always protected.

## Harness authentication: gateway or seat

A registry entry's `auth` field says where the harness gets its credential.
Absent (every entry that predates the field) means `gateway`: the harness is
pointed at the AceTeam gateway through the entry's own bindings, and a lane
profile may name it only once the entry is gateway `supported`.

`auth: seat` is for a harness that authenticates with its own signed-in seat. The
registry then requires wire `none`, gateway status `unsupported`, no base URL, key,
trace-header or model binding, and no environment variable that relocates the
config directory (the seat lives there). The runner never reads, copies or
renders a seat credential. Because such an entry can never be gateway `supported`,
the stricter supported rule (every variable bound, config relocatable) does not
apply to it, and it is not loosened for gateway entries either. `lane run` and
profile parsing refuse a seat entry with `seat_auth_unsupported`: a run starts the
harness in a fresh per-run home, which is a signed-out harness. That refusal is
unchanged; a seat entry runs only under the ACP supervisor described below
(`citadel lane acp-run`). `citadel harness list`
shows the `AUTH` column.

An entry may also declare `acp`: stdio Agent Client Protocol support, with a
closed `launch` id. The argv for that id is a code table
(`harnessregistry.acpLaunchArgs`), never registry data, and nothing from a
profile, task or platform message is added to it. `session_transport: acp` and
`acp.support: yes` must agree.

### The ACP supervisor (experimental `citadel lane acp-run`)

`internal/acpsession` drives a harness's ACP stdio server as a supervised
session (citadel-cli#2265); `internal/acpclient` is its bounded JSON-RPC
client. With `--prompt-file` (or `-` for stdin) the command takes one prompt,
runs one turn and prints events and lane states as JSON lines. With
`--session <lane-name>` it serves the platform session inbox instead (see
"Platform mode" below). `internal/acpsession` and `internal/acpclient` import no
networking; only `internal/lanesession` talks to the platform.

- **Seat only.** `acpsession.New` accepts a seat-authenticated entry with an ACP
  declaration and refuses everything else (`ErrNotSeat`). The harness runs as
  the invoking OS user with that user's home, where it is already signed in
  (`--home` may name another directory, which must be owned by the user and not world-writable; root is refused). There
  is no privilege drop and no other user in this slice. Nothing under the home
  is opened, read, copied or rendered by the supervisor.
- **Argv and environment.** The child's argv is the registry's code-table row
  for the entry's ACP launch id (`Entry.ACPLaunchArgs`) and nothing else. Its
  entire environment is `acpsession.EnvNames` (HOME, PATH, USER, LOGNAME, LANG,
  TERM, NO_COLOR); no value comes from a prompt, a message or the ACP stream.
  The session is opened with an empty `mcpServers` list, and the client
  advertises no fs or terminal capability, so an agent's fs or terminal request
  is answered method-not-found.
- **Pull, not poll.** A `WorkSource` yields the next prompt and blocks when there
  is none. The harness is not started until there is a prompt and an idle lane
  makes no harness calls. Turns run one at a time. A prompt is never re-sent
  after a crash: `WorkSource.Done` reports `child_crashed` and the source decides.
- **Events and states.** Updates map to the closed `acpsession.EventKind` set
  (message, thought, tool_call, tool_update, plan, permission, other, ...); an
  update kind the client does not know is `other`. The lane state is `busy`
  while a turn runs, `idle`, or `blocked` with a reason (`quota_exhausted`,
  `auth_required`, `crash_loop`). Event text and every harness-provided
  string is bounded. Every harness-driven event (updates, unknown
  notifications, refusals, permission requests) counts against
  `MaxEventsPerTurn` during a turn and `MaxIdleEvents` per `IdleWindow` while
  idle; past the bound the rest are dropped and one summary event is reported.
  There is no internal queue: a slow sink slows the harness's output.
- **Permissions (advisory).** Each `session/request_permission` is decided by a
  `PermissionPolicy` over the closed tool-kind enum, never the title. The
  default denies. This is advisory, not a sandbox: the tool kind is reported
  by the harness, which runs its own tools and may label a request wrongly or
  never ask, so the policy constrains a cooperative harness only. Allow picks an `allow_once` option only (never a remembered
  grant); deny picks `reject_once`, then `reject_always`, else answers
  `cancelled`.
- **Quota is a hook, not a guess.** ACP defines no quota or usage signal, and the
  registry's throttle and auth signals for the Antigravity entry are still
  `VERIFY`, so the default `BlockClassifier` never blocks. A classifier passed
  in `Config.Classify` turns a prompt or session/new failure into
  `quota_exhausted` or `auth_required`; once a real signal is observed it is
  added as a code-table classifier next to the registry signal. After a quota
  block the supervisor waits `QuotaCooldown` before taking more work.
- **Hostile input.** A line over 1 MiB is discarded to its newline, a malformed
  line, a response to an unknown id, a request whose id is over 256 bytes or not
  a string or number (never echoed; answered with a null id), an update for
  another session and an unknown agent request are refused (the last with method-not-found) and
  reported as `refused` events; none stops the supervisor.
- **A stuck harness cannot wedge the supervisor.** Writes to the child wait only
  as long as their context: a deadline that passes while the child has stopped
  reading closes its stdin, and setup is bounded by `InitTimeout` and by a stop,
  both ending in terminate then kill. A `session/cancel` that cannot be written
  within a short deadline is dropped.
- **Directories.** The working directory (`--cwd`) and the home (`--home`) must
  be clean absolute paths. `acpsession.OpenDir` resolves symlinks once, checks
  the real directory (owned by the invoking user; no world-write bit and no
  group-write bit except for the user's own primary group, which keeps a
  umask-002 setup working) and every ancestor (owned by the user or root, and
  not group- or world-writable unless sticky), and holds an open handle. The
  supervisor uses only the resolved path and calls `Dir.Recheck` before each
  child start; a directory or parent swapped since the check ends the run
  (`ErrDirChanged`). Where users share one primary group, members of that
  group are not excluded by this check.
- **Supervision.** A crash (mid-turn or while idle) restarts the child on the
  next prompt after a capped exponential delay (`Backoff`); a completed turn or
  a long-lived child resets the count, and `MaxConsecutiveFailures` in a row
  ends the run with a `crash_loop` block. On Linux the child also carries a parent-death SIGKILL, so a killed supervisor
  does not leave the harness's own process running (only that process gets the
  signal; anything it started in turn lives on, and a clean stop sweeps the
  group instead). The child is forked from one dedicated OS thread, since the
  signal is tied to the forking thread. A stop sends `session/cancel`, waits
  `StopGrace` for the turn to end, then SIGTERM to the child's process group, then
  SIGKILL after another grace. The supervisor opens no listener.
- **Containment is not claimed.** The child gets its own process group; the group
  is signalled on stop and is killed as soon as the leader is reaped; a descendant that leaves it with `setsid` is not
  contained (a setsid escape, #2243), and the lane-run launcher's subreaper tree kill is not used because
  it kills every non-exempt descendant of the whole process and owns the stdio
  of a one-shot run. Cgroup containment and a separate OS identity (#2243,
  #2207) are what would close that.

### Platform mode (`--session`, experimental)

`internal/lanesession` connects the supervisor to the platform's session tools.
It is not live: it needs the platform to issue a lane-scoped credential and the
node to hold it in a sealed lane credential store, and neither exists yet.

- **Credential.** One lane-scoped bearer for exactly the lane's session name,
  from a `CredentialProvider.Bearer(ctx, origin, lane)`. `origin` is the
  scheme://host[:port] the client will send the bearer to (`lanesession.Origin`
  normalizes it), asked for at start and on every call. A provider returns a
  bearer only for the origin it was issued for and refuses any other with
  `ErrOriginRefused`, because the origin comes from a flag or the environment.
  The production provider (`NotProvisioned`) never
  supplies one, so `--session` stops at "lane credential not provisioned"
  before any request is made and before the registry, the binary or the
  harness is touched. The node's device token, an API key variable and any
  other credential are never used and there is no fallback; a guard test scans
  the package and the command for them. The bearer prints as a placeholder in
  every format, is sent only as the `Authorization` header, and is never put in
  an error, a log line or a body.
- **Transport.** The session tools are MCP tools, called as the `citadel mcp`
  bridge does: `initialize`, `notifications/initialized`, then `tools/call`
  against `{origin}/api/mcp/aceteam/mcp` (`--api-url`, else `ACETEAM_URL`, the
  enrolled URL, or the public origin; https only, or http to a loopback host).
  Every call has a deadline and a bounded response, redirects are refused, and
  failures are a closed set of kinds without the response body. Each call asks
  the platform not to append claimed inbox messages to its result
  (`_meta` `ai.aceteam/inbox: off`); content that comes back anyway is reported
  as a warning line.
- **Mapping.** `session_register` (never `takeover`) at start; `session_inbox`
  with `limit` 1 for work; `session_heartbeat` in its lease-state form
  (`busy`, `idle`, or `blocked` with `blocked_on` `external:<reason>`);
  `session_send` for replies; `session_event_append` for events.
- **Work.** `lanesession.Bridge` is the `WorkSource`: one claimed message becomes
  exactly one prompt (the message id is the prompt id), served one at a time.
  A claim is at-most-once, so every message the platform returns is kept, and
  a message is never re-run after a crash. Empty reads wait `PollInterval`;
  transient failures back off; a refused credential or a lease that cannot be
  re-registered ends the lane; a lane the platform marks supervised (its
  messages are held for a channel bridge) is refused.
- **Replies.** The harness's final output for the turn (its message chunks,
  bounded to `MaxReplyBytes`, UTF-8 safe, with a truncation marker) is sent with
  `session_send` to the sender's collision reference (or `--reply-to`), with
  `reply_to` set to the message id. A turn that did not complete sends a fixed
  sentence, never harness text. A reply is one attempt: an uncertain outcome is
  logged, not replayed.
- **Heartbeats and events.** The `EventSink` never blocks the supervisor: one
  background goroutine does every platform write behind bounded queues. State
  is a latest-wins slot, sent on change (at most one per `MinStateGap`) and on a
  fixed `HeartbeatInterval`. Events are batched at most once per
  `EventInterval`; past `EventQueue` they are dropped and counted, and one
  `events_dropped` summary follows. Events are never typed `tool_result`,
  which the platform reads as gate evidence. `session_event_append` needs a
  control-plane session UUID that is not the lane name and not obtainable with
  the lane credential, so events stream only when `--events-session` is given;
  without it only heartbeats and replies flow.
- **Close.** On stop, queued replies and the last state are flushed within a
  bounded time; queued events are dropped. Claimed messages that will not run
  (held when the lane ends) and a read whose response may have been lost after
  the platform claimed the message are logged, since a claimed message is not
  delivered again. A failed heartbeat is retried with a growing delay, and a
  queued reply is sent ahead of a heartbeat. A credential refused at any point
  fails the lane, and the command stops the supervisor at once.
- **Trust boundary.** Every message the platform lets reach the lane's session
  name runs as a prompt in the user's harness, with the user's own seat and the
  working directory the lane was started in. The permission policy is advisory
  (above), so it does not limit what an accepted message can ask for.

#### Not yet live: activation gates

Platform mode stays inert until all of these hold:

1. The platform issues a lane-scoped credential (scope `session:<lane-name>`,
   accepted only by the session tools for that name) and the node's sealed lane
   credential store holds it.
2. **Origin binding.** The store's provider returns the bearer only for the
   origin it was issued for and refuses any other (`ErrOriginRefused`); a
   stray `--api-url` or `ACETEAM_URL` must not be able to receive it.
3. **Sender restriction.** Who may message a lane is restricted before going
   live, for example to senders with the same owner, by the credential, the
   platform or the bridge. Today any sender that can reach the session name
   runs a prompt as the user.
4. A way to obtain the control-plane session id for `--events-session` with the
   lane credential, if event streaming is wanted.

### What was observed of the Antigravity CLI entry

Observed with read-only probes (`--version` and `--help` output only; no prompt,
login or network call) against version 1.5.25 on Linux:

- Binary name `agy`; `agy --version` prints the bare version, `1.5.25`.
- Headless transport: print mode, `--print` (alias `-p`), with
  `--output-format text|json|stream-json` and `--input-format text|stream-json`.
  The help text does not say whether the prompt is the flag's value or a
  positional argument, so the transport row is only `--print` and a runner must
  put the prompt immediately after it. The stream-json event shapes were not
  observed, so `usage_source` and every signal stay `VERIFY`.
- `agy acp` is documented as "Start the Agent Client Protocol (ACP) stdio server"
  and `--stdio` is its default transport, so the entry declares ACP with launch
  argv `acp` and nothing else. The ACP message shapes were not observed.
- Permissions: a permission prompt exists, with `--dangerously-skip-permissions`
  to auto-approve and `--mode accept-edits|auto|plan` (`permissions.policy: flag`).
  Not bound by the registry (the flag table is closed).
- `agy mcp` manages MCP servers (`mcp.support: yes`); the config shape and any
  tool filter were not observed.
- Authentication: sign-in is Google account based (`agy acp --login`), and quota is
  shown by `agy usage`. No environment variable for the config directory,
  autoupdate, project config or instruction files was observed, so those stay
  `VERIFY` and the allowlist names none.

## How a run is assembled

1. Refusals first, before anything is created: platform, root, profile, registry
   (`gateway_wire_unsupported` for anything but `supported`), approval mode,
   task, egress lock for a private repo, identity check, harness executable.
2. A per-run directory (home, harness config dir, tmp, checkout) is created and
   is removed on every exit path. A config dir is never reused. Before this
   directory is made, a startup sweep removes per-run directories that a killed
   runner left behind: only a `lane-run-*` directory owned by this user whose
   owner marker names a process that is gone (no such pid, a reused pid with a
   different start time, or a zombie) is removed, and the sweep never signals a
   process. A directory without a well-formed marker is left alone; the removed
   paths are reported to the operator. A `lane-diff-*` directory a kill
   interrupted is not swept (it carries no owner marker); #2207's separate uid
   and #2243's cgroup are where that cleanup belongs.
3. The gateway session opens (credential outcome on failure) and its model list
   must contain the pinned model (`model_unavailable` before any harness cost).
4. The checkout is built from a bundle at the base commit with history up to the
   base only and no remote. `.lane/OVERLAY.md` and `.lane/TASK.md` carry the
   instruction overlay and the task; the harness writes `.lane/REPORT.md`.
5. The child is rendered from the registry entry: the environment is built from
   scratch (registry env names, runner values), argv is the transport prefix,
   closed flag switches, the approval row and one fixed prompt.
6. The wall cap, log cap and run-directory cap (checkout, home, tmp and config
   together) are supervised; the wall timer and cancellation never wait on a
   directory scan. Everything below the harness is killed when the run ends,
   including setsid and orphaned descendants (see the limits below for what this
   does not cover).
7. The patch is computed after the kill sweep, from a fresh directory the
   harness never saw: a new git repository (no templates, so no hooks), a new
   index, an empty home, and a copy of the checkout's files made through
   `os.Root` (no link followed out, the checkout's own `.git`, any nested `.git`,
   devices and pipes not copied). The base objects are fetched into the new
   repository from the bundle, and git verifies each object by hash, so an edited
   bundle cannot change what the base commit contains. Attributes are read from
   the empty tree, so no `.gitattributes` can select a filter or rewrite
   content, and config comes only from the new repository. The result is
   protected from the harness's repository metadata, objects, index, config,
   commondir, hooks, attributes and home, because none of them is read.
   This holds against the contained process tree, which is dead before the
   patch is computed. It holds only if no same-user process survived the kill:
   a process started through a user service, a terminal multiplexer or the
   scheduler is not in the tree, runs as the same uid, can list and write into
   the fresh directory between the repository's creation and the add, and can
   change the checkout during the copy, and the runner's own git would then
   run what it planted. Until #2207 gives the harness a separate uid, the
   boundary is a defence against the tree, not against that process; after
   #2207 the runner-owned 0700 directory is out of the harness's reach and the
   boundary holds.
   The output gate then runs over added lines and REPORT.md, and the outcome is
   classified: runner exit and timers first, registry signals second, gateway
   receipts third, then the gate, then the content. Content with no gateway
   receipt at all is `receipts_unavailable`, not publishable.

## Outbox

`<outbox>/<run id>/` is written into a staging directory (the `UNPUBLISHABLE`
marker first, `run.json` last) and renamed into place, replacing anything already
there under that name. It holds `patch.diff`, `patch.sha256`, `REPORT.md` (when the
harness wrote one), `run.json` and, for any run that is not publishable, an
`UNPUBLISHABLE` marker. A publisher takes the result the runner returned, or
accepts a directory only when `run.json` is present and says `publishable`,
there is no marker and the patch digest matches; it never trusts a directory it
did not just receive from the runner (see the limits below). `run.json` carries the profile digest, the run id, the
outcome and class, a host class (never a host name), counts and gate findings
(kind, repository-relative path, line; never matched text). A finding's path may
be shown as `(redacted)`, or omitted when it is not a clean repository-relative
path.

## Known limits (until #2207 separates the identities)

The harness runs as the runner's own OS user. Until the identity separation of
#2207 exists it can:

- start processes outside the contained tree by asking any service the user
  already runs (a user service manager, a terminal multiplexer server, the
  user's scheduler); those are not descendants and are not killed;
- read the node's own credentials and identity material in the node config
  directory, which is also where this command keeps its profiles and outbox by
  default;
- rewrite `lane-profiles.yaml` to weaken protected paths and caps for later
  runs;
- read the bundle, including commits after the base;
- change the patch or run code through the runner's own git by writing into the
  fresh directory the patch is computed in, if a process it started survives the
  kill (see step 7);
- hard-link a file from outside the checkout into it (refused as a finding when
  the link count is above one, but only on files the snapshot sees);
- read and tamper with earlier outboxes, and create its own outbox directory
  early (it knows its run id from its environment). The runner replaces such a
  directory, but an outbox directory is not an authority: only the runner's own
  result is, and any publisher must follow the rule above.

Containment of descendants is by process tree, not cgroup (#2243), and the
launcher is for a dedicated process: it kills every descendant that was not
already a child when the harness started, so a forwarder or any other child
(#2206, #2207) must exist before the harness starts. Memory and process-count
caps are not in the schema until they can be enforced. The run-directory cap
covers the checkout, home, tmp and config directories together.

Other limits: a gate-refused outbox keeps the offending patch and report for
audit, so a later sync must never upload an unpublishable directory; no harness
transcript is kept; a SIGKILLed runner leaves its run directory and harness
behind, and the next run sweeps the directory once its owner is gone but never
the harness (#2246); SIGINT, SIGTERM and SIGHUP are handled; template-bound harness
configs and approval-mode rows are refused until they exist (#2244).

## Seams for later slices

- Sealed key store and loopback forwarder (#2207): `lanerun.Gateway`, implemented
  by `lanerun.ForwarderGateway` and selected with `citadel lane run --gateway-url`.
  Without the flag the production gateway reports the credential as unavailable.
  See "Sealed key and forwarder" below.
- Egress lock (#2208): `lanerun.EgressLock`, told the harness uid. A profile with
  `private_repo: true` refuses without a proven lock for that uid.
- Identity separation (#2207): `lanerun.IdentityCheck`. A private repository
  profile refuses while no check is wired, because the harness would otherwise
  run as the runner's user The rule exists
  (`lanegateway.Check`); what is still missing is a launcher that starts the
  harness under a different uid, so the live wiring tells the rule the runner's
  own uid and refuses.
- Validation and scoring (`citadel lane task validate`, `citadel lane score`) consume the toolchain table; see [lane-score.md](lane-score.md).

## Sealed key and forwarder

The lane key never enters the harness. The enrollment flow (`internal/laneenroll`)
seals it under the node's key compartment; the runner reads it only inside
`ForwarderGateway.Open`, copies it into a per-run `lanegateway.Forwarder` and zeroes
its own copy. The harness gets two things through the registry bindings: the
forwarder's base URL (the Anthropic wire at the root, the OpenAI chat wire under
`/v1`) and a per-run stand-in key. A host lane reaches it on loopback; a lane
container reaches it at the per-run bridge gateway address.

The forwarder:

- binds `127.0.0.1` on a free port for a host lane. A lane container passes its
  per-run bridge's gateway address instead; only a loopback, private or
  link-local address is accepted, never a wildcard or a public one;
- serves exactly `POST /v1/chat/completions`, `POST /v1/messages` (the only query
  it forwards is `beta=true`) and `GET /v1/models`. The model listing is answered
  from the run and names only the pinned model, so a harness cannot discover an
  id the run may not use;
- accepts a request only with the run's stand-in key, in `Authorization` or
  `x-api-key`; any other value, including the real key, gets 401 before anything
  else is read;
- builds its own upstream request: caller credentials, cookies and forwarding
  headers are dropped, the real key is set in `Authorization` and `x-api-key`, and
  the run's trace id in `X-Lane-Run-Id` (the run id unless `Config.TraceID` names
  another value) so the gateway can attribute cost to the run;
- refuses a request whose `model` is not the profile's model (403, never rewritten)
  on both routes, including a missing, duplicated, differently cased or non-string
  `model`;
- bounds the body, does not follow redirects, and streams the response as it arrives;
- stops with the run on every exit path; afterwards nothing listens and the key copy
  is zeroed.

`lanegateway.Check` is the identity rule. It refuses when the harness uid is root,
equals this process's real, effective or saved uid, owns the store or an ancestor,
or can reach and read the key file, the sealed bundle directory or anything in it
through uid, gid and mode bits. `ForwarderGateway.Open` runs it before reading the
key, so it applies to public profiles too.

Limits: ACLs, capabilities and mandatory access control are not evaluated; the
stand-in key is readable by anything that shares the harness's uid; the real key
exists in the runner's memory (the process is marked non-dumpable as defense in
depth); token counting and the OpenAI responses wire are not served; a receipt
records the pinned model and the upstream status, not the model the upstream says
it used; and until a launcher starts the harness under another uid the rule
refuses every real run. Binding a private address prepares the container case,
but no lane-container launcher is wired yet: a lane still runs as a host process.
