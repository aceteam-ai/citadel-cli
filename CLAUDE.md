# CLAUDE.md

> See [aceteam-ai/.github](https://github.com/aceteam-ai/.github/blob/main/CLAUDE.md) for organization-wide conventions.

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## How to keep this file from lying

Three entries here were found stale on 2026-08-05 — the `ConfigDir()` paths, the
compose `-p` scheme (#693), and the manifest-loading algorithm — and each one had
already cost someone real time, because a confidently wrong doc is worse than a
missing one: it stops you looking at the code. The `ConfigDir()` entry nearly
turned #696's fix into a silent no-op.

All three failed the same way: **they restated a fact the code owns.** Restated
facts drift the moment the code changes, and nothing fails when they do.

So, when adding to this file:

- **Name the function that owns the behaviour, and say what it decides** — not the
  values it currently returns. `platform.resolveConfigDir` cannot go stale; a copied
  list of paths can, and did.
- **Exact values are worth writing down only when something else pins them** — a
  test, a const, a compose file. Say what pins them, so a reader can check in one
  step (see the port table in `services/ports.go`, guarded by the collision test).
- **Prefer the consequence over the mechanism.** "A bare `docker compose ps` is
  scoped to the shared project, so filter by container name" stays true across
  refactors; "we pass `-p citadel-<name>`" did not.
- **If you change behaviour this file describes, grep for the old value** — the
  `-p` claim survived #528 because nobody did.

## Project Overview

`jobprivacy.IsPrivateMedia` owns the malformed-safe diagnostic classification
for MEDIA_GENERATE inputs; its retention helpers never mutate execution data.
`redactedError.Unwrap` exposes original classification through a private
closure so reflected diagnostic wrappers cannot traverse the original error.
`jobprivacy.DeliveryError` owns pre-kind decoder diagnostic omission;
`redisapi.decodeWSDelivery` preserves original frame observation capture.
`redis.mediaACKClassifier` is an unregistered pure Go/Lua retention-parity
preparation. It contains no Redis calls and is not ACK or deletion authority;
shared-stream skip/owner semantics must be settled before wiring purge.
`jobprivacy.CaptureMedia` owns the separate opaque execution/raw-byte copy;
explicit projections preserve execution types and exact digest input, never
derive execution authority from the passive delivery observer or raw-only data.
Parsed Redis/API Jobs seal before return; worker conversion transfers that
opaque snapshot. `worker.Job.executionField` owns trusted control projections,
`rawOrPayload` owns exact receipt digest input and `LegacyHandlerAdapter.Execute`
owns explicit handler projection. Observable diagnostic maps grant no authority.
The complete pre-mint privacy/ACK gates remain in
`docs/media-input-freezer.md`; helper tests alone are not C2 completion.

`newHarnessSeatRoot` owns explicit local registry metadata commands; the owner
resolver refuses privileged or mismatched callers. These commands do not probe
or launch a harness. Add/enable require terminal input; add creates a disabled
declaration and prints, never executes, login instructions. `isHarnessLocalCLI`
scopes the startup exemption (these leaves and `harness list`) after run-profile
admission. See
`internal/harnessseat/README.md` for the incomplete
seat-registry boundary and focused tests.
`seatCLIHoldReasons` keeps probe/admission holds explicit: initial seat identity
is the local directory, not proof of a unique vendor account. A saved digest
cannot clear the current Codex unknown-identity hold.
`harnessseat.AdoptDefaultSeat` permits only an explicit, terminal-guarded
Codex default-home binding. It checks the existing private directory without
opening vendor files and saves a disabled, unknown-auth declaration. Other
default homes, probes and launch admission remain unwired.

`harnessseat.reconcileProbeObservation` owns the internal, unwired status-result
metadata handoff: exact identity and snapshot fencing, salted account binding,
duplicate refusal and preservation of local enable/policy. It is not a probe,
freshness attestation or launch authorization.

`housekeeping.Plan` owns the dry-run candidate decision over an observation, never
a deletion permit. `newHousekeepingCommand` builds the `plan`, `status`, `receipt`
and `run` leaves; `isHousekeepingReadOnlyCommand` scopes the startup exemption to
the first three, after profile admission. `plan` reads stdin metadata or scans:
`inspectHousekeepingRoot` decides what one root's observation holds (the tree walk
`housekeeping.InspectAgedTree`, free space `housekeeping.AvailableSpace`, the Linux
`/proc` check `housekeeping.ObserveOpenHandles`, and for a worktree
`housekeeping.InspectWorktree`, which runs local Git with repo-local config and is
negative evidence only), and `inspectHousekeepingPolicy` decides which roots a
policy file may name (no overlaps). `readHousekeepingPolicyFile` and
`housekeepingPolicyTrusted` decide which policy file is read at all (no symlink, no
FIFO, owned by this user and not group or other writable, like the journal).
`status` reads the node journal from `housekeepingJournalPath` by default (absent
is reported, never created), and `housekeepingDoctorFromJournal` and
`housekeepingDoctorFromPolicy` are the path-free doctor projections. None of
these delete, install a timer or publish remote cleanup authority. See
`docs/housekeeping-plan.md` for that boundary.
`housekeeping.BeginCleanup` owns a durable run journal, not native
cleanup admission. Closing its process lock preserves unsettled receipts;
only explicit settlement may clear a pending run.
`housekeeping.RunNativePrune` (behind the manual, non-root `citadel housekeeping
run`) is its only caller: below a target's keep-free threshold it runs the
package manager's own prune, and `housekeeping.NativePruneCommand` owns which
kinds have one (uv and pnpm only). Both tools delete unrelated files in a directory
that is not their store, so `looksLikeStore` must accept the root first. A failed prune keeps the journal hold. No
timer or platform trigger invokes it, and no whole-entry cache, scratch or
worktree deletion is enabled.

`computeruse.Allowed` owns the local `computer_use` gate for `citadel computer-use target add|check`
(citadel-cli#2582, S7.1): a strict permissions load, so an unreadable file or a setup-posture PC reads as off,
and `citadel permission computer-use` is the only writer (`savePermissionsChecked` and `writeSetupPosture`
keep or clear it). `computeruse.Registry` owns the owner-only target records, `Target.Validate` what a target
may name, and `computeruse.ReadToken` which token file may be read (no symlink, owner-only, checked on the
descriptor, re-checked at every `check`). `computeruse.pinnedClient` decides trust: the leaf key pin is
verified in the handshake, so no request or token reaches a guest that fails it. `Check` owns the per-service
readiness route choice and `guest.screenshot` the saved image rules; the package never resolves the node
config dir, cmd injects it. It runs no model and no container, and does not dial-filter own or
hypervisor addresses yet (S7.3). Tests: `internal/computeruse/target_test.go`, `cmd/computer_use_test.go`.

`cmd.decideWorkspaceDisk` (`cmd/workspace_quota.go`, citadel-cli#2505) owns whether a GPU workspace volume is
capped, refused or uncapped. It asks the engine to create a throwaway volume with the cap
(`probeWorkspaceVolume`) rather than inspecting the host filesystem, because only the engine knows where its
volumes live and whether it may set project quotas. It runs before any teardown, so a refused update leaves the
installed workspace running. The uncapped opt-in is `workspace_uncapped_disk`, local only
(`citadel permission workspace-uncapped-disk` is its only writer, `savePermissionsChecked` keeps it): never read it
from an assignment's config, which a tenant may influence. It never removes a cap the engine can enforce, and
`workspaceDisk.validate` refuses the zero value. A project quota alone does not bind a tenant: a file's owner may move
it to another project, so a capped workspace also needs `workspaceSeccompProfile`, the vendored engine default with
the `workspaceDeniedIoctls` removed. Podman takes that profile through Docker Compose only from
`minWorkspaceCapPodman` on, so `workspaceSeccompSupport` counts an older one, or an unreadable version, as unable to
enforce the cap; never drop the seccomp option to make such a workspace start. Review that list if `browserruntime.SeccompProfileJSON` is updated to allow
`file_setattr`. The Workspace disk quota CI job runs `scripts/workspace-quota-runtime-fixture.sh`, which proves both
the cap and the refusal.

`streamserve.Run` (`internal/stream/serve`) owns the stream host behind `citadel stream serve`
(#1353): `LoadDefinitions` decides which local definitions load (digest, this node's own org and
fabric node id, the `stream.yaml` allowlist via `config.LoadStreamSettingsStrict`, a pinned local
pack), and `runner.commit` writes alerts, source positions and `rules.Engine.Snapshot` in one
fsynced transaction, which is what makes a kill -9 replay neither duplicate nor lose a file line.
`tailer` owns rotation by inode. `Permissions.Streams` is default off and changed only by `citadel
permission streams`; `cmd.streamSupervisor` (wired in `runWork` only) starts, backs off and stops
the child on that live gate. Nothing leaves the node yet. See `docs/stream-host.md`; tests in
`internal/stream/serve` re-exec a real host for the SIGKILL case.

`sessiontranscript.Reader` owns local, tail-first transcript paging for bound Claude Code
and Codex lanes (`citadel sessions show`), and `sessiontranscript.OpenSession` owns which
file may be opened: only the lane's observed session id selects it, and `allowedRel`
is the path allowlist. The package has no logger and no network, `redact.Text` runs
before any clip, and an unsupported harness version sets `degraded` without echoing it.
Its fixtures are synthetic. See `docs/session-transcript-reader.md`.

`status.RadiologyMonitor` owns the radiology module's optional heartbeat health
(citadel-cli#1304, C8 health half): an authenticated loopback `GET /system` with
no proxy, no redirect and a bounded body, one probe in flight, driven from the
heartbeat's `OnStatus` tick, with `Snapshot` the only thing the heartbeat reads.
`radiologyReasons` is the closed set of reason tokens the block may carry, and the
bridge is reported `absent`. `catalog.ReadModuleEnvValue` decides which module env
file may be read for the secret. `cmd.newRadiologyHealthMonitor` gates it on the
module. The FILE_READ_BYTES audit half is not built. Tests:
`internal/status/radiology_test.go`.

`status.collectCapacityMetrics` owns additive optional heartbeat placement
signals and per-source unknown handling. `nativeCapacityProbes` owns the
build-tagged OS readers; `TestCapacity*` exercises bounded procfs parsing and
both heartbeat transports without native sampling. See
`docs/heartbeat-capacity.md` for field semantics and platform limits.

`localcobrowse.UploadSettings` owns local mode's upload opt-out: environment
captured at owner construction, live bounded settings reads, and fail-closed
permissions/parsing. `Service.CheckUploads` and `Service.UploadsAllowed` are the
shared operation and dispatch gates for later upload slices. The reserved
`local config uploads` command never enters harness-config code. This setting
does not enable local staging, chooser interception or attachment by itself;
see Q8 in `docs/local-cobrowse-upload-and-edit.md`.

`mediainput.openWorkspaceInput` owns the inactive Linux workspace freezer's
descriptor acquisition: it checks a no-follow leaf pin before any readable
leaf open, and fails closed if the verified procfs FD route is unavailable.
`workspace_linux_test.go` covers ordering, replacement, refusal and cleanup
using owned fixtures, not real devices. This does not settle owner/hard-link
policy or authorize live media acquisition; see `docs/media-input-freezer.md`.

`coordinatorfetch.Get` owns the shared fixed-route, bounded HTTPS transfer used
by FILE_FETCH and the inactive media inbox freezer. Caller packages retain
permission, exact-size/hash and publication policy; the client grants none.
`mediainput.Freezer` adds live media-input checks and conditional Files checks
for mixed snapshots, without registering a task or reserving the future C5
holder admission. See `docs/media-input-freezer.md` for the activation gates.

`service.RematerializeManagedUnits` owns the bounded base-file refresh and
reload request, not worker restart or failed-unit counter recovery.
`cmd.reclaimEnrollmentNodesWith` owns current-grant selection and skips reclaim
on force-new enrollment; a saved node ID does not confer predecessor deletion
authority. See `docs/enrollment-service-recovery.md` for #1356's repair reach,
start-limit behavior, source references and remaining migration/acceptance gates.

`worker.registrationRefusals` owns non-executable evidence for withheld job
types; it follows the same live permission callbacks and static registration
inputs as `CreateLegacyHandlersWithOpts`. `Runner.unavailableJobRefusal` prefers
that evidence, then the fallback gate catalog, then a known-but-unregistered
refusal. Only types absent from `allKnownJobTypes` receive an update-node hint.
`LegacyHandlerAdapter.Execute` rechecks the live gate and returns the shared
typed refusal so a revocation after selection is terminal on its first attempt.
The refusal inventory never advertises or executes a job. Focused coverage is
in `internal/worker/job_refusal_test.go`.

`cmd.checkCaptureScope` owns which memory scope the SessionEnd transcript-capture hook may write
(#1916): an explicit one, with `global` needing `--allow-global-capture`; `cmd.wireCaptureHook` installs
the hook only for `citadel memory install --capture-scope` (otherwise it removes an older unscoped hook),
and `runMemoryCapture` and `memory.CaptureNote` both refuse an empty scope, since the server would
default it to `global`. Tests: `cmd/memory_test.go`, `internal/memory/capture_test.go`.

`workflow.LoadLLMPolicy` owns machine-local LLM endpoint grants and fail-closed
loading; `LLMPolicy.resolveURL` owns exact endpoint and every-answer address
validation separately from the HTTP node. Both worker entrypoints load once via
`workflowLLMPolicy`, so policy edits require a worker restart. The default permits
public endpoints and only the exact built-in Ollama endpoint; other private
targets require grants, and hard-denied ranges cannot be granted. See
`docs/workflow-llm-policy.md` for operator configuration and transport limits.

`lanesession.Bridge` owns the platform side of an ACP lane (`citadel lane acp-run
--session`): it is the supervisor's `WorkSource` and `EventSink`, with every
platform write on one background goroutine behind bounded queues. The only
credential it can use is the one `lanesession.CredentialProvider` returns for
the lane's own session name; `lanesession.CheckCredential` runs before anything
else, the production provider is `NotProvisioned` until the sealed lane store
exists, and `TestPackageCannotReachAnyOtherCredential` and
`TestLaneACPRunSourceNamesNoOtherCredential` pin that no device token or API key
is reachable. `lanesession.Client` calls the session tools as MCP tools and asks
the platform not to drain the inbox onto results. `acpsession.OpenDir` owns the
working-directory check and `Dir.Recheck` re-verifies it before each child start.
See `docs/lane-run.md` (platform mode).

`reconstruct.Runner` is the trusted-operator engine, not a registered dispatched
job. `publishDirectory` owns its create-only Linux bundle rename; unsupported
publication primitives fail closed. The remaining workspace, SPZ, container
custody and signed-event boundaries for #1381 are tracked in
`docs/reconstruct-splat-job.md`; helper source or historical GPU acceptance
does not prove those boundaries. `publish_linux_test.go` pins late collisions
and competing publishers with synthetic fake executors.

`acpsession.New` owns which harness may run as an ACP session: a seat-authenticated
registry entry with an ACP declaration, started with only `Entry.ACPLaunchArgs` and
`Identity.Env`. `acpsession.Supervisor.Run` owns the pull loop, restart backoff, stop
sequence and permission decisions; `acpclient.Client` owns the line and message caps and
refuses hostile input without stopping. `lane run` still refuses seat entries; only the
hidden `lane acp-run` command runs one. The quota signal is the `BlockClassifier` hook
and has no default. See `docs/lane-run.md`; tests use a re-exec fake server.

`jobs.FileFetchHandler` owns large-document staging policy. Its endpoint prefix
is pinned by `FileFetchEndpointPath`; `worker.CreateLegacyHandlersWithOpts`
advertises `FILE_FETCH` only with supported Linux anonymous staging, a workspace,
live Files permission and the trusted coordinator HTTPS origin from existing
device configuration. Tests in
`internal/jobs/file_fetch_test.go` and `internal/worker/file_fetch_test.go` cover
the URL/network/filesystem boundaries and live capability gating. The dedicated
coordinator endpoint owns capability HMAC verification and mint/fetch audit;
the node never needs the HMAC secret. Publication is FD-based and create-only;
the platform supplies a unique staging destination and receives that exact
relative path in the receipt. See `docs/file-fetch.md` for
the contract.

`browsersteps.Parse` (`internal/browsersteps`, citadel-cli#1847, first slice) owns the proposed
`browser-steps` builtin's declarative step list: the closed action set, exact keys per action, the
bounds, and the parse-time refusal of `type` into a credential-named field. `browsersteps.Allowlist`
owns which hosts a run may reach; it is fixed per template version and never read from the step list.
Nothing registers or runs it yet; see `docs/browser-steps.md` for the missing runner, proxy and output.

`jobs.FileWriteChunkHandler` owns chunked uploads (`FILE_WRITE_CHUNK`, citadel-cli#1831).
The staged file's length is the only upload state: `store` decides append, duplicate,
conflict or `out_of_order`, and `publish` rehashes the whole staged file before the
create-only link, so there is no session record to lose on a restart.
`openChunkStaging` owns the per-upload flock, the upload limit and the sweep of
abandoned uploads; the FILE_INDEX and FILE_SEARCH walkers skip `fileWriteChunkDir`.
Every refusal is terminal (`TerminalTransferRefusal`) because the sender owns retries.
The chunk bytes make the whole payload private in `jobprivacy.IsPrivatePayload`.
Tests: `internal/jobs/file_write_chunk_linux_test.go`,
`internal/worker/file_write_chunk_test.go`. Contract: `docs/file-write-chunk.md`.

`platform.containerRunner` (citadel-cli#1760) is the browserRunner that runs each node co-browse session in its own browser-runtime container. `selectingRunner.useContainer` is the one per-launch decision, made by `launch` before it lays out the session dir (`LaunchOptions.UseContainer`): only the node-wide manager, only while `containerRunner.healthy` holds (engine reachable, pinned image present or pulled, contract label AND the `browserruntime.ImageLabelSandbox` marker that #1788 must set, since the contract-1 image runs Chromium with `--no-sandbox`), otherwise the host runner, logged once per reason. The argv is only `browserruntime.RunSpec.Args` (name, owner label, pull policy, userns, cache env and the read-only staging bind are RunSpec fields); engine calls go through the `ContainerEngine` seam wired in `cmd.configureBrowserRuntime`, with output capped by `cappedBuffer`. Only `<session>/profile` (`containerProfileSubdir`) is mounted writable: the pidfile, `.citadel-profile` marker and `.citadel-stage` stay outside it, staging is bound read-only at `StageMountPath`, and `cobrowseProc.browserFilePath` fails closed for anything else. `Launch` owns the fresh per-session network, `checkIsolation`, and `cleanupFailedLaunch` (known id, else the deterministic name after a label check); `verifyCDPIdentity` compares the in-container and published-port browser ids; `containerIdentity` gives a Windows host (no uid) the image user. `ownerFor` (base dir, registry dir, uid) stamps the owner label, and `sweepContainers` removes only containers and networks matching owner, `purpose=cobrowse`, the name `aceteam-brc-<id>` and `sessionIDPattern`, skipping the rest. `adoptContainer` owns re-adoption (id, StartedAt, labels incl. owner, network, ports, CDP id); `recoverContainer` leaves a record on `errCDPCheck` or `errRecordNotOurs` (which includes an owner or purpose label mismatch, so another worker's container is never removed) and expires and discards one that fails verification; `discardContainer` removes a container only when `ownsLabels` (runtime, session, owner, purpose) holds and a network only when `networkOwned` finds the same labels on the network itself. `ShutdownSessions` retains container sessions like scoped ones. `browserruntime.PinnedImage` is empty until a release pins an image, which keeps host runners in charge. The slot count is `BrowserSlots` in device config via `platform.SetBrowserSlots`; `CITADEL_COBROWSE_MAX_SESSIONS` still wins. Tests: `internal/platform/cobrowse_container_test.go`.

The renderer sandbox in the browser-runtime container (citadel-cli#1788) has three owners and is opt-in per run. `browserruntime.RunSpec.Args` requires `SeccompProfile` (emits `--security-opt seccomp=<file>`) and passes `-e MEETING_REQUIRE_SANDBOX=1`; without that env the image behaves as it always did (`--no-sandbox`, no check), which keeps the catalog meeting module, which pulls `:latest` under the engine's default seccomp, unaffected. The profile is `browserruntime.SeccompProfileJSON` (Docker's default plus one unconditional allow of clone/unshare/chroot for Chromium's user-namespace sandbox, no capabilities, no `--privileged`), pinned by `SeccompProfileSHA256` and `TestSeccompProfilePinned`, written into the session dir by `WriteSeccompProfile` from `containerRunner.Launch`. Accepted risk: that rule lets every process in the container create user and network namespaces, the nf_tables/netlink CVE class Docker's default withholds; it is still better than `--no-sandbox`, and a `socket()` argument filter refusing netlink-netfilter is an optional follow-up. A host that forbids unprivileged user namespaces cannot run it and the session is refused. `sandbox_check.inspect_tree` (stdlib, `/proc`) is the proof, and it deliberately does not trust `Seccomp: 2` (the engine profile puts every container process in mode 2): every renderer must have a different user namespace and strictly more `Seccomp_filters` than the browser, a missing field fails, no process may carry `--no-sandbox` (cmdline is whitespace-tokenized because Chromium retitles processes), and no renderer is not a pass. `wait_for_sandbox` retries only "not there yet" verdicts and returns at once when the browser exits. `meetingd.start_session` runs it when `REQUIRE_SANDBOX` and tears the session down with `sandbox_unverified`; `defaultStartBrowser` trusts a 201 only when the reply says `sandboxed:true` and `browser=chromium`, with a POST timeout above meetingd's verify window. `meetingd.py --sandbox-selfcheck` implies require. The image label is `ARG SANDBOX_VERIFIED` (default empty, so nodes refuse the image); a build step may pass `1` only after the self-check exits 0 under the pinned profile, and that workflow step is not wired yet, so `PinnedImage` stays empty. `RunSpec.Browser` is a closed set (`browserruntime.browsers`, only `chromium`), stamped as `LabelBrowser` and `MEETING_BROWSER`; meetingd reports `browser` and `sandboxed` in session status. CloakBrowser is deferred: its binary license forbids redistributing it in a published image.

`platform.LaunchMeetingSession` (citadel-cli#1764, first slice of C6) runs one MEETING_JOIN in its own
browser-runtime container (purpose `meeting`, the workspace `meetings/` dir mounted, a fresh network, the
sandbox required), and `MeetingSessionContainer.Close` is what confirms teardown. `MeetingJoinHandler.defaultSelectMedia`
prefers it whenever `platform.MeetingSessionRuntimeReady` holds, before the shared module and the host stack;
`containerMedia.perSession` marks that media, which trusts meetingd's 201 only when it reports a sandboxed
chromium and verifies the CDP identity. The audio backup cannot exec into a removed container, so
`transcodeTargetFor` sends it to a one-shot, networkless container from the same image
(`browserruntime.TranscodeSpec`). Not yet per-session: HUDDLE_JOIN and its teardown-only job, a sweep of
orphaned meeting containers, and counting them against the shared slot count.

Container image platform checks (citadel-cli#1889) use the engine's JSON `info`
platform, including Docker Desktop's VM platform, and local image OS/architecture/
variant metadata. Informational discovery never pulls: an absent image is unknown.
The node-wide per-launch selection and explicit container launch may resolve and
pull an absent digest-pinned image before selecting it; an index must have a matching immutable
child, which is used for both inspection and the run contract. A single manifest
must pass the local image-config check after pulling. Contract and sandbox labels
remain mandatory. Tests in `cobrowse_container_platform_test.go` execute a fake
`ContainerEngine` process, not a real engine or registry.

`platform.BrowserRuntimeSnapshot` owns the heartbeat `browser_runtime` block
(citadel-cli#1766, first slice of C8): `browserRuntimeState` maps the runner's
discovery health check (never a pull) to a closed state set, and the slot counts
are the node-wide session manager's. `status.Collector` derives the `browser`
capability tag from the same read on every collection (`withTag`, which never
writes into the cached capabilities), so the tag is never advertised without a
`ready` block. It names no queue. `meeting` is still the module or host-stack
signal: deriving it from the runtime waits until meetings run on per-session
containers (C6). Tests: `internal/platform/browser_runtime_status_test.go`,
`internal/status/browser_runtime_test.go`.

The explicit `citadel appliance apply` command (citadel-cli#1890) reuses
`writeSetupPosture`, with the closed `appliance` audit source, and the existing
atomic config/update owners. It saves `browser_appliance`, `browser_slots` and
optional `browser_window_size` in device config, without changing default
permissions or restarting a worker. `configureBrowserRuntime` reads those
settings even before enrollment. `doctor_cobrowse.go` owns injected, read-only
readiness checks; browser/Xvfb absence is fatal for an applied appliance or
retained co-browse-only posture. Damaged/unreadable device configuration fails
readiness. Apply refuses node-directory overrides and POSIX elevation/foreign
ownership before creating locks or writing configuration.
Unknown namespace policy and missing fonts warn, not claim sandbox proof.
`ffmpegReadiness` (citadel-cli#1813) reports ffmpeg for the host and the pinned
browser-runtime image and never affects the exit code. `platform.FindFFmpeg` is
the one lookup shared by doctor and `cobrowsestream.NewSegmentEncoder`; use it
for new co-browse recording code so doctor's answer stays true. The image is
judged only by `browserruntime.ImageLabelFFmpeg`, which the Dockerfile build
proves by requiring the VP9 encoder.
See `docs/browser-appliance.md`; tests use temporary config and fake probes.

`platform.browserRunner` owns the per-OS half of a co-browse session:
discovery, launch, owner-lifetime binding and the orphan sweep. The Linux
`xvfbRunner` is the historical managed-Xvfb path, and its argument list is pinned
by `TestBuildChromeArgs_LinuxArgsUnchanged`. `discoverLinuxBrowser` owns its
browser choice (citadel-cli#1806): user-installed Chrome stable before Chromium,
and `CITADEL_COBROWSE_BROWSER` (a path, or `chrome`/`chromium`) wins without
fallback; `findChromiumOnPath` (meeting bot, render builtins) uses the same order
but ignores that override. `TestDiscover*Chrome*`/`TestDiscoverLinuxBrowser*` pin
Chrome first on all three OSes. Session status carries `browser_version`, read by
`fillBrowserVersion` after launch and filtered by `cleanBrowserVersion`. `windowsHeadlessRunner` launches
Chrome or Edge headless inside a kill-on-close Job Object, and
`discoverWindowsBrowser` owns the search order. On Windows the sweep never kills
by PID: it removes only dirs whose owner PID plus creation time no longer
match. The session base dir there requires an owner-only, protected DACL
(`validateCobrowseBaseDirPerms`), and a launch refuses without one. The
windows-latest CI job runs the real-browser tests against both browsers.
`darwinHeadlessRunner` (`cobrowse_runner_darwin.go`, citadel-cli#1635) is the
macOS runner: local mode uses it, and it is the node-wide manager's host
fallback behind `selectingRunner`, whose container selection it does not touch.
`discoverMacBrowser` (`cobrowse_macos_logic.go`) owns the search order (Chrome,
Edge, Chromium, Canary under `/Applications` then `~/Applications`, then PATH,
or `CITADEL_COBROWSE_BROWSER`) and lists what it searched on failure. macOS has
no job object or parent-death signal, so `startHeadless` starts a citadel-owned
placeholder as the leader of a process group and joins the browser to it
(`Pgid`). `groupGuard.teardown` is the only signaller: SIGTERM, a grace wait,
SIGKILL of the group, then the placeholder is reaped last, under one mutex, and
never signals again, so a group id is never signalled after it could be reused
(Stop and the exit waiter both call it). The placeholder polls the owner and
exits with it. A crashed owner's browser lives until the next sweep:
`sweepMacSessions` removes only dirs whose owner PID plus start time
(`processStartToken`, sysctl `kern.proc.pid`) no longer match, and
`killVerifiedBrowserGroup` kills a group only when the recorded PID's command
line (`ps`) names that session's exact `--user-data-dir` and the PID is in the
recorded group (the pidfile's third slot holds the leader); nothing is killed
by bare PID. A browser it cannot verify or kill keeps its dir and pidfile for a
later retry, and `killOrphanSessionProcs` returns that error so the
persistent-profile cleanup never reports "cleaned". On darwin the shared
`reapProfileUsers` reads `ps` (`listMacReapProcs`) instead of /proc, so a
surviving helper fails persistence and cleanup.
`validatePrivateSessionDir` refuses a non-0700, foreign-owned or symlinked
session dir before launch; the default base is `~/Library/Caches/Citadel`
(`macDefaultBaseDir`), and with no home dir the launch is refused rather than
falling back to a shared temp parent. `--use-mock-keychain` (`mockKeychain`)
keeps a hidden browser off the Keychain prompt: during a session the decrypted
working copy uses Chromium's mock key (the Linux basic-password-store posture),
while the at-rest sealed profile is unchanged. The
decision logic is untagged and tested on Linux (`cobrowse_macos_logic_test.go`);
the real-browser macOS acceptance is manual until CI has a macOS job.
`platform.CobrowseHostInfo` owns the per-OS requirement list (`cobrowseRequirementsFor`)
that the COBROWSE_SESSION status list and `local_cobrowse_status` report as `host`; it is
static (no discovery, no engine call, no local paths) and names the host runner only.

Browser account sign-in and sync are disabled per launch with
`--allow-browser-signin=false` and `--disable-sync` in `buildChromeArgs` and
the browser-runtime image's `meetingd.build_chrome_args` (#1799). The refusal
is command-line scoped, not a machine policy or registry change; restored
profile sign-in preferences cannot override it. Website cookies/SSO remain
separate. This also affects host and container meeting bots; seeded notetaker
profiles require authorized MEETING_JOIN acceptance before rollout. Existing
account material is not erased or revoked (follow-ups #1803 and #1804).
Node session status classifies known Chrome/Edge sign-in pages as
`interstitial: chrome_signin`, blanking titles and retaining only scheme/host.
Tracked target lists redact every entry, including the quarantined last page,
without making it active or bypassing the page fence. Account-page text is not
read: both the connected frame URL and the execution-context protocol are gated.
The backend formatter must preserve that field and never infer website auth
for browser-internal URLs. The opt-in Linux and Windows
`RealBrowserSigninDisabledAfterProfileRestore` tests inspect effective sign-in
prefs through CDP and use a synthetic website redirect, never Google SSO.

`cobrowseSession.runAction` owns one scripted co-browse action (click, type, key,
scroll): one WebSocket for all its CDP calls, bounded by
`platform.CobrowseActionDeadline`, which must stay below the platform's 15s job
wait with `cobrowseReportReserve` added. Untracked sessions discover the page
once; tracked (local mode) sessions dial the page `pinAction` pinned, and the
page-list reads left are target syncs that apply the page policy
(`pageActive`): before the before-probe and before every read-back, so no script
runs in a page that is refused or no longer active, and a URL is only reported or
cached after policy. Refusals (`ErrHandedOff`, `ErrNotStarted`,
`ErrTargetChanged`, `ErrPageRefused`) and failures that changed nothing return
the original error unchanged. Otherwise a deadline or failure after the action
may have acted returns `*ActionIncompleteError` with `ActionEffects` (scrolled
with offset, focused, clicked, typed length only; `Dispatched` only means input
may have been sent), and nothing is retried. A click that timed out between press
and release gets a best-effort release on the pinned page. On the job path the
error is returned as an error (platform tools treat any non-error result as
success); only a payload `report_partial: true` gets the structured `done:false`
result. Local mode returns the same details as a tool error. An approved commit
that was dispatched and then failed resolves as `unconfirmed`, not failed.
`TestCobrowseRealBrowserActionLatency` pins the budgets.
`CobrowseSessionManager.WithPageSignals` owns `page_text` and `password_field` on
the start and single-session status results (aceteam#13773): an isolated-world
read with the live driver fence re-checked after every await, node-wide sessions
only (which have no page policy, so `pageActiveErr` is a no-op there), omitted on
handoff or any failure, and never logged or put in the registry record. Its
isolated world is cached per session (`cobrowseSession.signalsWorld`, keyed by
target, root frame and loaderId); a failed evaluate drops it and omits the fields.
`TypeWith` and `KeyWith` (#1730) own the targeted replace and key modifiers, each still one
`runAction`: resolve the selector (or the focused field) to an element and bind to it, select the whole
content (refused unless the selection spans it), then insert (or a real Backspace for an empty clear, read
back as empty), with `midActionFence` between steps. The last awaited call before the destructive event is
`verifyBound`: same document (`loaderId`), same element still focused and, with clear, the selection still
spanning the content; only the insert round trip follows. After the insert the page confirms it holds
exactly the typed text (a boolean only), on every clear path, or `Cleared` stays false. A change after the page was touched is an incomplete action
(not a refusal) carrying what happened. Only an input, textarea or the contenteditable host itself is a
target, never under designMode; page-returned refusal strings are mapped to a fixed set. `CheckKeyChord` owns
the modifier allowlist and decides which chords are refused (clipboard and editing chords are not allowed);
`parseKeyAction` and `KeyWith` both call it before any dispatch. Other refusals (empty text without `clear`, selector over `MaxCobrowseSelectorLen`,
modifiers outside 0..15, a selector that matches nothing or is not editable) send nothing.
`ActionEffects.Cleared` is confirmed; `ClearedUnconfirmed` means the destructive event was sent without
confirmation. Status `input_edit` (`InputEditV1`, non-tracking sessions only, like `FileUploadPageFence`)
is the marker a caller checks first. Local mode does not pass the new fields.
`TestCobrowseRealBrowserTypeEdit` pins it on Linux and Windows.

`browserurl.SiteKey` owns the site key and `treeOnSite` the `expected_site` fence on `type`, `select`,
`key` and `scroll` (#2655): the page's site, read from `Page.getFrameTree` on the action's own page
connection (so a tab action checks its tab), must equal the key right before the input. The top document
counts, also for an action in an iframe. Another site or an unreadable page is `ErrTargetChanged` unchanged
with no input sent, even when the edit already moved focus; `offSiteRefusal` maps an edit step that a
redirect broke to the same refusal. In a bound edit the site and `loaderId` come from one tree read in
`verifyBound`, before the element verify. `SelectOnSite` sets the option from an isolated world that dies
with its document. One round trip remains between the last read and an unbound input. The platform computes
the same key, so change `SiteKey` only together with it (`TestSiteKey` pins the rules). `parseExpectedSite`
refuses an empty or malformed value, and refuses the field on `click`, `fill`, `navigate` and
`set_file_input`, which do not enforce it. Status `write_site_fence` (`WriteSiteFenceV1`, every session) is
the marker a caller checks first. `TestExpectedSiteFence*` and the `RealBrowserSiteFence` tests pin it.

`CobrowseSessionManager.Fill` owns the one-job batch fill (`action=fill`, status `batch_fill`,
`platform.BatchFillV1`): fields run in order on one pinned page and one connection, text through the
same `actionRun.typeEdit` as `TypeWith`, and every field must still be on the document the batch began
on. `classifyFillError` decides each field's fixed error code and which failures stop the batch whatever
`stop_on_error` says; results never carry a value or selector, and `safeFillTag` reduces the matched
element to a fixed tag. `jobs.parseFillAction` owns the payload (exact keys only) and `jobs.fillBudget`
the time, from `timeout_ms` bounded by the job deadline; without it the batch gets the single-action
budget. `jobprivacy.CobrowseInputField` drops `fields` from retained copies. There is no write dedupe
yet, so `idempotency_v1` is not advertised. Tests: `internal/platform/cobrowse_fill*_test.go`.

`CobrowseSessionManager.ConsoleRead` owns `action=console_read` (status `console_capture`,
`platform.ConsoleCaptureV1`, citadel-cli#2659). `cobrowseSession.watchConsole` starts and stops with the
chooser watcher and keeps one connection per page; `consoleTargets` decides which pages to follow. A followed
page can navigate anywhere, so `followConsole` decides recording per document: `mainDocument` names it before
any of its events arrive and `consoleAdmits` answers before more is read, so a refused page or a browser sign-in
page is never recorded, replayed events included. `targetSet.judge` is the one policy verdict, shared with `sync`. `consoleRing` is the only store: memory only, bounded, closed
at session end. Its text is page content, so never log it or add it to the registry record. A new connection
makes the browser replay a page's earlier events: `consoleCursor` drops the ones already recorded and
`consoleRing.dropUntilNow` those printed while a human drove or before a re-adoption. Replayed events also come
without object previews: `consoleQueue` asks the page for them and keeps the entries in order. `since_seq` is
inclusive, so a caller passes back `next_seq`. Tests: `internal/platform/cobrowse_console*_test.go`.

`CobrowseSessionManager.Snapshot` owns the visible-page read (`action=snapshot`, status `snapshot`,
`platform.SnapshotV1`, `docs/cobrowse-snapshot.md`). `perceivableTextScript` decides which text a person
could see and fails closed: `unsure` names the effects that withhold text, and `layerOf` and `grounds` trust a
background only where it is certainly painted, otherwise the text must be readable with and without it. Add a
new CSS effect there with a fixture case. Reuse the script for any
new page read an agent gets, and do not return ids, classes or tag names, which are page-chosen text nobody
sees. Field contents are never walked, so no value can leak through a name. `readMainFrame` is the shared
isolated-world read with the page and driver fence after every await; `FormSchema` uses it too. The bounds
are enforced in the page and again in `decodePageNodes`. `FindText` (`action=find_text`, status `find_text`,
`platform.FindTextV1`) runs the same walk with a filter, so it can never match withheld text. `extract` and `page_text` do not use this filter
yet (#2518). `runSnapshotRealBrowser` pins the hidden-text cases on Linux and Windows.

`CobrowseSessionManager.SetDevice` owns `action=set_device` (status `device` and `device_presets`,
`platform.DevicePresetsV1`, citadel-cli#2658): `devicePresets` is the fixed table and `desktop` clears all
emulation, an explicit viewport included. A preset and `set_viewport` share one `emulation` value and one
retained connection (`attachEmulation`), because Chrome ends an override when the connection that set it closes;
each replaces the other, and `restoreEmulation` reapplies it after re-adoption. It belongs to one page:
`deviceLocked` reports `desktop` while a popup is active. The page is not reloaded.
`ScreenshotFullPage` owns `full_page: true` and `fullPageScale` its size bounds. `captureFullPage` must run on the
retained connection when the page is emulated: a clipped capture from any other connection silently ends the
emulation. It must also be the page `ScreenshotFullPage` masked and measured, so `emulationFor` always compares
page URLs, untracked sessions included. Coordinates for click and scroll are in the status `viewport`, which on a page without a mobile
viewport tag is wider than the image. `TestCobrowseRealBrowserDevicePresets` pins it on Linux and Windows.

`platform.networkCapture` owns a guarded session's request log (`action=network_read`, status `network_capture`,
`platform.NetworkCaptureV1`): it is fed from the effect watcher's read loop, on the `Network.enable` that guard
already sends, so a session without a running effect guard has no capture and does not report the capability
(`networkCaptureLocked` decides both). `observe` returns nothing on purpose: no captured event may fail or steer the
guard. `redactCapturedURL` runs before anything is stored and `networkEvent` never decodes headers or bodies. An entry
gets its `seq` when the request ends, so it never changes after a read; a held request is not an entry yet. Memory
only: never put it in the registry record or a log. Tests: `internal/platform/cobrowse_network_capture*_test.go`.

`CobrowseSessionManager.SetThrottle` owns network throttling (`action=set_throttle`, status `throttle` and
`network_throttle`, `platform.NetworkThrottleV1`); `throttlePresets` is the closed table, pinned by
`TestThrottlePresets`. The browser drops the emulation when the DevTools connection that set it closes, so
`throttleConn` stays open while a preset is in force and its `readLoop` withdraws the reported preset when that
connection ends. Conditions belong to the page, not the connection, so one page never gets a second connection. It
covers the active page only (not popups or workers), is not persisted, and needs no effect guard. Tests:
`internal/platform/cobrowse_throttle*_test.go`.

`containersession.Runner` owns a declared session that runs as one container plus an
engine-managed named volume (#1533, #1165 S1; `Declaration.IsContainer` selects it). The
`aceteam.session*` labels (`RecordFromLabels` validates them, failing closed on a volume that is
not the name-derived one) are the only record: `Runner.Observe` recovers state from the engine,
with no store. `Runner.Wake` decides the argv (`buildRunArgs`: cap-drop, no-new-privileges,
preflighted cpu/memory/pids, the node's own binary bind-mounted read-only, `--restart no`, `--mount`
never `-v`, one bind of a host-built `Runner.ViewDir` at `/run/session`); `Runner.Sleep` records the
operator's durable sleep intent, stops, re-seals and removes the container but keeps the volume.
Wake, sleep and `Runner.ResealOnce` serialize on one flock in the host run dir (never mounted), and
a failed wake removes only the container id its own `run` returned. Credentials never
reach the volume: `SealedFileStore` keeps one bundle per session, sealed under
`nodevault.OpenKeyCompartment` (a node key file, so wake is unattended and the master PIN stays
human-only); `Materialize` writes them only under a run dir `Runner.RunDir` has proven tmpfs. That tmpfs tree is
bound over the whole harness config dir, and `declaredsession.HarnessConfigFor` pins which subpaths
(transcripts, memory) are bound from the volume on top, so a rename-based writer's temp file stays
on tmpfs. `ResealBundle` captures a rotated token before `Wipe`; the worker re-seals awake sessions
on a poll (`ResealOnce`) so a reboot does not lose a rotation; a failed re-seal keeps the secrets
for a retry. `nodevault.KeyCompartment` is deliberately not a `Session`, so it cannot satisfy an
at-rest passphrase-floor consumer. `SealedFileStore` binds a per-session compartment identity
(created by the first `Save`, so it exists before the first wake) into the AEAD context, and
`SealedFileStore.Erase` removes it before the bundle. `Runner.Destroy` (`citadel sessions destroy`,
refused by `cmd.refuseDestroyDeclared` while the name is still declared) erases the container,
volume, compartment, intent and view dir, so a name declared again inherits nothing (#1834).
`containersession.Decide` is the boot wake rule (`cmd.reconcileContainerSessions`, run by
the single-instance worker): a stopped container exiting non-zero is woken, exit 0 stays down
(`declaredsession.RunContainerHolder` exits non-zero whenever signalled, so a reboot-killed
session never looks like a clean exit), and no container with a volume is a deliberate sleep.
`LaunchCommand` decides resume inside the container from the transcript on the volume.
`containersession.ReportState` owns a container session's reported state (awake, asleep and the rest);
`Runner.Report` feeds `citadel sessions status` and, through `cmd.mergeDeclaredReports` and a cache the
worker's container loop refreshes, the heartbeat's `declared_sessions` with `runtime: container`.
`declaredsession.DialContainerHolder` owns host-side attach verification (the engine proves the
incarnation and that the socket peer is the container's PID 1; the host holder's PID checks do not
apply across the PID namespace). Known limit: on a kernel-TUN `citadel up` node the default bridge
may NAT container traffic out as the host's mesh address, which the expose self-origin gate (`requireSelfOrigin`) admits; no
dedicated network is created yet. And
`Manager` refuses container declarations with `ErrContainerSession`.

`declaredsession.Reconciler` owns host-process declared sessions for the life of the worker (#1177,
started by `cmd.startDeclaredReconciler` under the single-instance lock). `reconcileActionFor` decides
from one observation; `Manager.Ensure` and `Manager.StopDisabled` then prove custody again before
acting, so drift, an outdated holder and a stop marker are reports and never a restart. `Ensure` is the
unattended start: unlike `Manager.Start` it never clears a stop marker, and only `retireAbsent` may
close a record left by a reboot. The holder writes that marker for any exit that must stay down
(`holder.writeExitMarker`); a signalled holder writes none, which is how a reboot stays
distinguishable from an exit. `Manager.resumeRefusal` blocks an unattended start that would lose the
session's conversation. `declaredsession.Report` is the only projection of these sessions that leaves
the node (heartbeat `declared_sessions`): add a field there only if it cannot carry argv, a path, an
environment value or console output. See `docs/declared-session-reconcile.md`.
`declaredsession.launchableMode` decides which modes a holder runs (`headless`, #1180, on the host
backend only) and `spawnerFor` picks a PTY or `spawnHeadless`'s pipes; every headless viewer is
read-only (`holder.attach`) and `claudeManaged` never adds a resume id to a headless argv. See the
Headless mode section of `docs/declared-session-holder-s1.md`.

`TargetProbe.Frame` makes `inspectTargetCachedOn` read the target in the named iframe's own isolated
world (#2655): `page_url` is then the frame's document, `top_url` the embedding page, and the frame and
its `loaderId` are bound into the guard token. A frame target is never reported as a safe top-level GET.
`ClickFrameGuarded` probes by frame id and maps the probed point through `framePagePoint`, before the
move and again before the press. `framePagePoint` refuses a frame that `affineQuad` rejects (a
perspective transform) and runs its overlay hit test in an isolated world, because the embedding page
can replace `elementFromPoint` in its own. The `RealBrowserFrameGuard` tests pin it.


`citadel ace` (`cmd/ace.go`, #1660, first slice) declares and starts the declared session `ace`.
`cmd.selectAceHarness` owns the harness choice over the `agentsprobe` result: an explicit `--harness`
wins unless that harness is missing or known signed out; otherwise only a probe-verified sign-in is
chosen, in `aceHarnesses` order, and the others are named. opencode's sign-in is never verifiable, so it
runs only when named. `cmd.aceDeclaration` decides the entry (the lease name in
`ACETEAM_SESSION_NAME`, `aceteam.register`, no key). `declaredsession.Store.AddDeclaration` is the
package's only sessions.yaml write: append only, refuses a taken name or a file that does not load, and
publishes only a whole file `DecodeConfig` accepts. An existing `ace` declaration is started unchanged.
Not built yet: the brief, the MCP configuration and the per-harness hook adapter.

`InspectTarget` owns the browser-created isolated world used for the complete
target probe and form snapshot. The session caches only its latest target,
frame and loader context, invalidates a lost context without retrying the read,
and checks the live driver after every awaited call. `FormSnapshotScript` binds each File entry's
field name, native file name, size, type and lastModified; it normalizes the
browser's synthetic empty-file timestamp, refuses unreadable or excessive
metadata, and never reads bytes or paths. The local commit card copies bounded
metadata for display using text only, removes format/control characters and
preserves the filename's final extension; an extension too long to display is
unverifiable. `Classify` trusts only the probe's native-control chooser signal
for a non-actionable file input or associated label. Other labels are described
by the native control they activate, not the label's text; an uninspectable
associated custom control is refused. Interactive descendants stay their own
targets; actionable chooser controls retain commit checks. Agent views omit file
metadata while the human drives, without altering the human's card. It does not attach a file
or authorize staging; those remain separate upload slices. The rule version and
`TestRealBrowserCommitActionsFileSnapshots` pin this approval behavior.

`platform.StageFile` and `platform.SetFileInput` own file upload for remotely
dispatched sessions (#1721, node side of aceteam#13831). Staged files live in a
`cobrowseStagingDirName` dir inside the session's own working dir, so every
teardown, failed launch and orphan sweep removes it; teardown also removes it
before a persistent profile is sealed. `ValidateStagedName` owns the single
base-name rule and `resolveStagedFile` owns the proof that a path handed to the
browser is a regular file directly inside that dir; the size and count caps are
`MaxCobrowseStagedFileBytes` and `MaxCobrowseStagedFiles`. `set_file_input` is an
ordinary `runAction` action. `cobrowseSession.watchChooserOnce` keeps one extra
CDP connection that intercepts file choosers and `handleChooserEvent` owns the
pending-chooser state reported in status; it never fills anything. The stage
bytes ride in the `jobprivacy.BytesKey` payload field, which is dropped from
every retained copy. `CobrowseSessionHandler.filesAllowed` gates `stage_file` and
`set_file_input` on the live Files permission (same source as FILE_WRITE_BYTES,
read per job) and refuses with `jobs.ErrFilesDisabled`; no passcode; a handler with no permission source denies.
Teardown closes staging (`closeStaging`, under `stageMu`) before removing it and
refuses to seal a persistent profile if removal fails; `cobrowseprofile` also
never archives or restores `.citadel-stage`. A `backend_node_id` is accepted only
for the chooser the page opened. `set_file_input` requires `expected_url`:
the fence uses no page script: `checkFrameURL` takes the target frame's
browser-side URL from `Page.getFrameTree` (url plus urlFragment), the target
is resolved in an isolated world of that frame (`Page.createIsolatedWorld`),
and `setFilesIfPageIs` re-reads the frame URL, re-checks the driver, then
dispatches on that isolated object; any mismatch is `ErrTargetChanged`,
returned unchanged; status
reports `file_upload_page_fence: expected_url_v1`. The worker acks a `stage_file` entry with
`AckStagedFileJob` (XACK then XDEL, no payload decoding); other actions use the
plain ack (API mode has no equivalent yet). Page-tracking (local) sessions get
none of this.
`TestCobrowseRealBrowserFileUpload` and `TestWindowsRealBrowserFileUpload` are
the real-browser acceptance.

`platform.CobrowseSessionManager.HumanAttachStagedFile` owns the human's answer
to a pending file chooser (#1723): a `file_attach` stream input
(`cobrowsestream.InputTypeFileAttach`), not a job action, MCP tool or HTTP route,
so `fileAttachManagerSession` in `cobrowsestream/adapter.go` is its only caller
(`TestOnlyTheStreamAdapterCallsHumanAttach`; `TestNoLocalMCPToolCanAttachAsHuman`
and `TestCobrowseSession_NoActionReachesHumanFileAttach` pin the agent side).
`fileFill`/`fillFileInput` is the one dispatch path both it and `set_file_input`
use (isolated world, `checkFileInput`, `setFilesIfPageIs`, `redactPath`); the two
differ only in their fences. The agent's "refused while a human drives" becomes
`humanAttachFence` (requesting viewer connection still open, the captured
chooser still pending by pointer, then `humanControlFence`: viewer attached and
`explicitHandoff`), run after the lookups and again after the final frame read,
immediately before `DOM.setFileInputFiles`. A frame mismatch also drops that
stale chooser. And `expected_url` becomes the chooser binding:
the node id must be the pending chooser's, the chooser must still be the pending
one, and the frame URL `watchChooserOnce` read from `Page.getFrameTree` when the
chooser opened (`FileChooserPending.FrameURL`) must still be the frame's URL at
dispatch, since only a main-frame navigation clears a chooser. The node manager
has no per-session action lock: agent actions and the human attach are kept apart
only by the `explicitHandoff` flag, each checking it right before dispatch with
no lock held across the CDP call, so a handoff or resume landing in that gap can
let both dispatch (the gap every agent action already has; `attachMu` only
serializes human attaches). Files is read live (`SetFilesAllowed`, wired from `nodeFilesEnabled` in
`startCobrowseStreamServer`, nil denies) on the offer, up front and again before
dispatch. `HumanFileAttachSupported` is false for a page-tracking manager, so
a tracking session never handles the `file_attach` input; its viewer still gets
a read-only `file_chooser` frame (`targetManagerSession.FileChooser`, from
`AIFileChooserOffer`) carrying the chooser and target ids and the full frame URL,
query and fragment included, which an approved `set_file_input` fill names. The audit is
a `[cobrowse] audit file_attach actor=human` log line (name, size, sha256), like
`stage_file` and `set_file_input`; the target-event sink is local-mode only.
Errors reach the viewer only as the fixed codes `AttachFailureReason` returns.

`platform.CobrowseSessionManager.OwnerAttachStagedFile` (`cobrowse_owner_attach.go`,
citadel-cli#1739 S4) is local mode's only attach: the local viewer's HTTP action
and an approved agent attach, never the stream (a tracking manager is never
`HumanFileAttachSupported`). It runs only on a manager with both
`EnableLocalMode` and page tracking, and goes through `fillFileInput` with the
local fence set: `ownerAttachFence` (request ctx, uploads via `SetFilesAllowed`,
same browser, driver unchanged since the start, same chooser pointer and
generation, not cross-site, staged hash unchanged) runs after every awaited CDP
read through `ownerFencedCaller`, and the last one follows `pageActiveErr` and
`checkChooserTree` (loaderId and ancestor origins) with no await before
`DOM.setFileInputFiles`. `RevalidateChooser` clears a chooser whose page, frame
or isolated-world node no longer holds; `RemoveStagedFile` uses
`resolveStagedFile`'s rules. Tests: `cobrowse_owner_attach_test.go` and the
`OwnerAttach` real-browser tests.

`localcobrowse.Service` owns local mode's co-browse rules (aceteam#13503): the
per-domain write grant (default deny, see the next paragraph), the abuse limits, the
idle lifetime and `local_cobrowse_wait`. `localcobrowse.NewURLPolicy` owns the
navigation address filter, and its host parsing matches a browser's.
`localcobrowse.EgressGuard` is the local-mode browser's `--proxy-server`
(`platform.LaunchOptions`). It resolves and dials each destination itself and
refuses non-public addresses, so the policy also covers redirects,
subresources and DNS rebinding. Budgets are owner-wide and count reads, and
only the human can hand control back (`ErrOnlyUserHandsBack`). Grants
come only from the human-side methods (Approve, Deny, Revoke), which no MCP
tool reaches. `citadel local mcp` (`newLocalOnlyBridge`) never reads a key or
token. An unserved method or tool gets -32601 rather than the backend
fallthrough, and `isLocalModeCommand` skips the root pre-run's CA trust and
update check. `localcobrowse.AcquireOwner` enforces one co-browse owner per OS
user. `TestLocalMCPStdioMakesNoOutboundCalls` pins the no-egress contract.

`citadel local serve` (`cmd/local_serve.go`, first slice of S8) is the
long-lived local owner: `runLocalServe` claims the owner lock at startup
(`Service.ClaimOwner`), then `serveLocalMCP` runs one local-only bridge per
connection over one shared runtime, so sessions outlive a harness restart.
`internal/localipc` owns the per-user endpoint and decides who may use it in
both directions (Unix: owner-only dir and socket plus a peer uid check, other
Unix systems fail closed; Windows: a SID-named first-instance pipe with an
owner-only DACL and a peer-process user check). `relayToLocalServe` makes
`citadel local mcp` a relay when a serve answers; only `localipc.ErrNotServing`
falls back to in-process, any other dial error is a refusal. It also refuses
when only this process's `CITADEL_LOCAL_UPLOADS` turns uploads off
(`checkRelayEnvironment`), since the serve keeps its own environment. The serve never
updates or re-execs (a local-mode command, `TestLocalServeIsALocalModeCommand`).
Not built yet: auto-spawn with idle exit and the loopback Streamable HTTP
listener. Tests: `cmd/local_serve_test.go`, `internal/localipc`.

The guard itself is `browserurl.EgressGuard` (the `localcobrowse` names are
aliases), so remote sessions can use it too (citadel-cli#1867 C4b).
`CobrowseSessionManager.egressRequiredNow` decides, at every session start,
whether a node-wide session runs behind its own per-session guard. It reads
`Permissions.CobrowsePublicOnly` through the source `cmd` installs
(`platform.SetNodeCobrowseEgressSource`, `cmd.cobrowsePublicOnlyIn`). Absent or
false keeps the old behavior; an unparseable permissions file counts as on.
`startEgressForLaunch` refuses the start when the guard cannot listen. A guarded
session runs on the host browser, never in the container (the container's
network cannot reach the loopback guard) and never in a detached scope.
`guardProc` closes the guard whenever the browser stops, and `watchGuard` stops
the session if the guard's server exits on its own (`EgressGuard.Failed`).
Before the session is usable, `verifyEgressRoute` opens the guard's random
`.invalid` canary URL through CDP and refuses the session unless the guard saw
it (a managed proxy policy would otherwise route around it). Nothing loads
before that check: a guarded browser launches on about:blank, a restored
profile's saved tabs are removed first (`clearSessionRestore`), and
`startSession` sends the start URL once afterwards (`egressFirstNavigate`). A
start page that has not answered within `egressFirstNavigateWait` keeps the
session with `first_load: pending`; any other failure to open it stops the session.
Besides `BlockedAddr`, the guard refuses this machine's own addresses and
on-link networks (`egresspolicy.OwnNet`, refreshed every 30s, fail-closed with
no list). `internal/egresspolicy` owns both lists, shared with the VM slot
network (#2510), and `egresspolicy.Policy` is the pre-dial check (IPv4 only by
default, plus DNS answer filtering) a forwarder runs on the address it dials;
`browserurl.BlockedAddr` and `DefaultInterfacePrefixes` only delegate.
`egresspolicy.DefaultInterfacePrefixes` owns the own-network list, the interface masks plus
the directly connected (no-gateway) routes read by the per-OS
`osOnLinkRoutes` (procfs, GetIpForwardTable2, the route sysctl), so a /128
DHCPv6 or /32 address still covers its LAN, and the /64 around each global
IPv6 address is added (`ipv6Slash64s`, for an off-link prefix); a failed route
read falls back to the masks. Linux reads only the main routing table. Hairpin
NAT through the router's public IPv4 stays a known gap. The guard refuses
past `EgressGuardOptions.MaxConns` (503) and closes a tunnel idle for
`IdleTimeout` (`idleReader`); it has no proxy auth yet.
`EgressGuard.HoldTraffic` drains it before `ArmEffectGuard` attaches to a
running session: it ends admitted work on both the upstream and the browser
side, so a page that stops reading cannot stall the arm, and waits at most
`HoldWait`. A hold that fails closes the guard for good (`AllowTraffic` is then
a no-op) and `ArmEffectGuard` stops the session (`TestHoldTraffic*`,
`TestArmEffectGuardFailureEndsTheSession`). `externalProtocolLaunchProven`
gates effect-guard sessions on each host's native external-protocol proof.
Linux uses `hostBlocksExternalProtocols`, backed by
`TestCobrowseRealBrowserExternalProtocolBlocked`; its launch puts refusing
`xdg-open` and `xdg-email` programs first on the browser's PATH and refuses a
runner that does not report the block. Windows uses its native headless-browser
fixture, and macOS uses `TestDarwinEffectGuardBlocksExternalProtocolLaunch`,
which checks a test-owned Launch Services handler with a positive control in
macOS CI. A
proxied browser also gets `--disable-extensions`, `--disable-quic`,
`--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1` and BOTH
WebRTC policy spellings: Chrome 156 ignores `--force-webrtc-ip-handling-policy`
and honors only `--webrtc-ip-handling-policy`. An unguarded session on a
manager that reads the setting is stopped at its next action or by
`sweepUnguarded` (every 30s) once public-only turns on. `startEgressSweep`
runs after an unguarded launch, a re-adoption and `SetEgressRequired`, and
`StopAll`/`ShutdownSessions` end it; `stopUnguarded` never overwrites the end
reason of a session something else already stopped. Such sessions are
stopped before a self-restart and on shutdown, and `verifyAdoptable` never
re-adopts one: the browser still points at the old guard port. The legacy
single-browser `CobrowseManager` has no guard, so `refuseLegacyWhenPublicOnly`
refuses every legacy action on such a node, and stops a legacy browser
that was already running when the setting turned on. The APPLY_DEVICE_CONFIG
permissions block and every local writer (`citadel permission`, `citadel
passcode`, master-PIN migration, the Control Center) load strictly. The
Control Center saves a toggle by name (`toggleNodePermission`, its
`SaveToggle` callback), and `savePermissionsChecked` keeps the on-disk
`CobrowsePublicOnly`, so a modal opened earlier cannot turn it off. Nothing
rewrites a damaged permissions file from defaults, and the direct-Redis config
consumer and
subscriber carry the worker's `PermissionsDir`. Status reports
`egress: public_only`. Refusals are logged as scheme plus host
(`egressAudit`). APPLY_DEVICE_CONFIG `cobrowsePublicOnly` may only turn it on
(`jobs.applyCobrowsePublicOnly`); `citadel permission cobrowse-public-only`
turns it off locally. `TestEgress*` in `internal/platform` and the
`RealBrowserEgressGuard` tests for Linux and Windows pin it. #1858 is the
separate document-level host policy that sits above this address floor.
The same setting covers HTTP_PROXY and WEB_FETCH (#1881): `jobs.publicOnlyFor`
reads the source cmd installs (`jobs.SetNodePublicOnlySource`) once per job,
and while it is on every dialed address must pass the shared `egresspolicy`
check, ahead of `allow_private`, the local port allowlist and test seams.
Tests: `internal/jobs/public_only_test.go`.

`platform.targetSet` owns a session's open pages (S15, aceteam#13503): popups
and new tabs. A manager opts in with `EnableTargetTracking`;
both local mode and the node-wide manager (`newNodeCobrowseSessionManager`) do,
so tracking never identifies local mode. `reconcileTargets` is the pure rule: a page becomes
active only when the browser reports (`Target.getTargets` openerId; `/json` has
no opener) that the active page opened it, a page opened by a background tab
stays listed until the user picks it, and a closing page returns to the most
recent opener. Pages keep first-seen order, never the browser's list order.
`targetSet.sync` judges each new or navigated page after the fact: the page
opens, then is closed if it fails the policy (local mode passes
`Service.TargetPolicy`, the navigation address filter; an unconfigured set uses
the http(s) scheme rule), audited as `target_closed` (actor citadel). The egress
guard is what stops its network traffic, not the close. It bounds pages at
`MaxCobrowseTargets`, tolerates a flood through `cdpdiscovery.ListBounded`, and
never closes the last page. `pin` fixes the page an action works on: every CDP
command of one action goes to that page, `verify` refuses input if it stopped
being active, and `ExpectTarget` lets `Service` pin the page its gates checked.
The viewer protocol is shared with the future cloud viewer:
`cobrowsestream.TargetSession` (offered only for a tracking manager), a
`targets` TEXT frame, and `target_switch` / `target_close` input that need live
control and are audited. `TestRealBrowserPopupSignIn` is the real-browser
acceptance (windows-latest).

Local-mode write consent is per registrable domain, not per session
(aceteam#13687 D1-D5, citadel-cli#1636). `localcobrowse.RegistrableDomain` owns
the scope (public suffix list); `Service.grantEvalLocked` owns a grant's state
and the identity-bearing caps (a session a human drove is capped by
`IdentityGrantDuration` and `IdentityIdleTimeout`, checked at use time, so a
later handoff shortens an earlier grant). `localcobrowse.Classify` owns the
commit heuristic over the target `platform.CobrowseSessionManager.InspectTarget`
reads in the page; anything unresolved is a commit. A commit never rides a
grant: `Service.authorizeCommit` records a pending request (the action
reference and fingerprint only, never typed text), and only the human methods
`ApproveCommit`/`DenyCommit` (viewer routes, no MCP tool) answer it.
`ApproveCommit` executes on approve (D5): under the session write lock it
re-probes the target, requires the fingerprint to equal the approved one, then
runs the action and shows the outcome; a changed page runs nothing. `fingerprint`
binds the approval to the action: the complete page, link and form URLs
(query and fragment included, hashed privately, never shown) and a SHA-256 of the
full form content computed in the page; content too large to hash is `Oversized`,
a commit no approval can redeem. Every write is serialized per session (`wmu`)
and re-probed before dispatch. `TestNoLocalMCPToolCanApprove`,
`TestCommitAlwaysAsksDespiteGrantAndDenyBlocks` and
`TestRealBrowserCommitActions` (windows-latest) pin it. It is a label and
structure heuristic, not an effect-level guard; see `commit.go` for its limits.

`localviewer.Server` owns the local-mode loopback viewer. `guard` checks Host
and Origin. The only cross-site request it admits is the top-level navigation
to `/open`. `handleOpen` is the only place a cookie and bearer are issued, in
exchange for a single-use code, and it rotates both. The bearer appears only in
the `/open` page, which keeps it in sessionStorage. Every data request and the
WebSocket need it as well as the cookie: browsers send the cookie to any
127.0.0.1 port. Codes reach the user's browser only through an owner-only
one-time launch file (`writeLaunchFile`), never on a command line.
`cobrowsestream.NewStreamHandler` mounts the screencast behind these checks.
`TestGuardsReturn403`, `TestCookieOnlyFromSingleUseCode` and
`TestOpenKeepsTheCodeOffTheCommandLine` pin the boundary.

`cmd.runLocalSetup` owns the first-run setup page (`citadel local setup`, and a
Windows double-click: `cmd.runRootCitadel` calls `launchedFromExplorer`, which is
`platform.ConsoleProcessCount` == 1; `runBareCitadel` stays enrollment-only). It
is a `localviewer.Server` with `Config.Setup` set, so it keeps the same guard,
cookie, bearer and single-use `/open` code, but in its own `SetupDirName` private
dir so it never replaces a running owner's token file. Connect is
`cmd.setupConnect` over `mergeHarnessConfig`; the click consents only to adding
the entry (a different existing `citadel` entry is declined unless a second
dialog confirms replacing it), and the request must name the file the page showed.
Sessions come from the owner through the token-authenticated `/api/summary`.
`TestSetupRoutesAreGuarded` pins the boundary. Muse has no confirmed local
config file, so it is not a harness; the page offers the generic entry.
"Connect this PC to AceTeam" (#1867 C2) is `cmd.setupEnroller` over
`enrollDevice`: one enrollment at a time, options resolved at click time (the
node config dir, not the page's private dir), and only display fields plus
fixed copy per `enrollFailure` (`setupEnrollCopy`) reach the page; it is the
page's only outbound call. `setupApprovalLink` refuses an approval link off
the auth service's host, or carrying a different code, and opens only the bare
URL, so the user code is never on a command line. `checkSetupNodeDir` refuses
a node config dir outside the user's own folder, and on Windows an existing
`%ProgramData%\Citadel` that is not administrator-only
(`network.CheckMachineConfigDirTrusted`), because another local user could
create it and redirect the device key; `guardEnrollDeps` repeats the check
before the save and the connect. The setup process skips
private CA trust (local-mode pre-run), so a private-CA control plane cannot be
enrolled from the page.

The setup page decides from structured state, never from doctor prose (#2140 S2).
`cmd.setupCheck` gives each doctor line its id and tone, and
`cmd.workerCheckReason` the worker lines' reason codes; `assets/setup.js` owns
the copy per reason. `SetupCheck.Detail` is raw doctor text that only "Copy
report" uses. Doctor lines are cached, but `SetupConfig.Connection` and
`SetupConfig.Worker` are read on every poll, so they must stay cheap and
read-only. `cmd.productionSetupWorkerState` returns nil when the worker's state
is not known (Linux, an administrator's Windows install, unreadable launchd), and
the page then makes no claim. Tests: `cmd/local_setup_state_test.go`,
`internal/localviewer/setup_state_ui_test.go`.

Its small actions keep the page from naming anything to run or open.
`cmd.revealForSetup` resolves "Show in folder" from a fixed list of names, and
`platform.RevealPath` never opens a file itself. A connect with `replace` needs a
second field that repeats the shown path (`handleSetupConnect`), and only then
does `cmd.setupConnect` overwrite a different entry, with a backup.
`setupUpdateDeps.turnOn` is the human's explicit choice, so unlike `start` it
replaces a saved "off", and it refuses a copy that cannot update itself.
`TestNodePermissionGrantHasNoMCPPath` pins that no MCP path reaches them. Tests:
`cmd/local_setup_actions_test.go`.

Pause and Resume on the AceTeam card (#2137, first slice) are
`cmd.pauseSetupWorker` and `cmd.resumeSetupWorker`; neither changes sign-in
autostart. Unlike `startSetupWorker`, Resume needs no offer from this page
session, so it works on a later visit, but it still refuses unless the PC is
registered, `setupPostureHolds` and the worker's state is known, and it releases
the page's own network connection first. Tests:
`cmd/local_setup_worker_control_test.go`,
`internal/localviewer/setup_worker_control_ui_test.go`.

The co-browse-only posture of a setup-page PC (#1867 C5) is
`cmd.writeSetupPosture`, run by `setupEnroller` only after a successful
enrollment (and by the page's Retry): every surface off, services/SSH/provision
off, `cobrowse_public_only` on, the `setup_posture` marker, a passcode hash kept,
a damaged file refused, then `meeting_enabled: false` (the meeting browser has
no egress guard). Co-browse has no key of its own. `DefaultPermissions` and
other enrollment paths are unchanged. `config.SetupPostureActive` owns reading
the marker (a damaged file counts when the key is in it). While it is set,
`jobs.applySetupPostureFilter` drops every remote APPLY_DEVICE_CONFIG request
that turns something on (Console/Desktop/Files/Shell, meeting, egress relay,
default-serve, VNC, services) and every passcode push, reporting each in the
job result; turning things off still applies. The worker runs only
`worker.setupPostureAllowedJobTypes` there (co-browse sessions, the filtered
config job, self-update, worker restart, and the Shell/Files jobs that recheck
their own human-granted permission); every other type, including one added
later, is refused terminally (`ReasonSetupPosture`) through the source cmd
installs with `worker.SetSetupPostureSource` (`setupPostureCache` stats the file
per job). `TestSetupPostureClassifiesEveryJobType` fails until a new job type is
classified. `cmd.sshDeployAllowedIn` also refuses SSH key deployment (the
control listener's `/ssh/authorized-keys` and every
`syncAuthorizedKeysIfAllowed` sync) while the marker is set, even with SSH on.
A failed posture save runs `setupPostureQuarantine` (autostart off,
worker stopped) and offers Retry. The marker stays after Disconnect;
`citadel permission setup-posture disable` (`clearSetupPosture`) removes it.
The Control Center's `savePermissionsChecked` and `toggleNodePermission` keep
the marker and the public-only guard from disk. `cmd.setNodeSurface` is the one writer for
the human Files/Shell grant (setup page, viewer, `citadel permission
files|shell`): strict load, never a rewrite from defaults, one `[permission]
audit` log line per change. Both pages serve it at `/api/node-permissions`
(`localviewer.NodePermissionHooks`, behind the guard, cookie and bearer); Shell
on needs `confirm_shell` and still fails closed without a passcode.
The same writer owns the share-compute grant (`Permissions.ShareCompute`,
surface `compute`, `citadel permission share-compute`, on needs
`confirm_compute`, #1932): default off, reset by `writeSetupPosture`, kept from
disk by `savePermissionsChecked`, and set by no remote path.
`worker.setupPostureComputeJobTypes` decides which job types it admits under
the posture, read live per job through `worker.SetShareComputeSource`; a
refused one gets `ReasonShareComputeOff`. A job already running is not stopped
by a revocation.
`TestNodePermissionGrantHasNoMCPPath` pins which files may call the grant, and
`TestEnrolledBridgeCannotGrantOnAPosturePC` drives the enrolled bridge's backend
fallthrough into the refusal. `cmd.disconnectThisPC` (page and `citadel local
disconnect`) stops the per-user worker, removes autostart, runs
`logoutThisNode`, then `removeDeviceCredentialsIn(deviceConfigDirs())` (through
the enrollment rollback helper, never `clearSavedConfig`, in the node and the
legacy invoker config dir), so a later worker has no device token to take API
jobs with; a failed stop or autostart removal skips the logout
and the credential removal. Local-mode state is never touched.
`cmd.startSetupWorker` starts the worker only after this page connected the PC,
the registration still exists and the marker and public-only guard still hold,
and drops the page's own network connection first so one node key has one
endpoint; a Disconnect that logged out returns the page to idle.

`nodevault.Vault.UnlockAtRest` owns #820: every consumer that encrypts data
at rest unlocks through it, and it refuses a secret below
`nodevault.AtRestThresholdBits` (never below the 60-bit default, whatever
`policy.yaml` says; a non-finite value is the floor, since NaN compares false) before the KDF and without lockout accounting.
`nodevault.estimateEntropyBits` owns the estimate both this check and the header's E2E badge read, so they
move together; it is pattern-aware but has no dictionary (#1651). The access
gate (`Unlock`, `VerifyPIN`) still accepts a short PIN.
`cobrowseprofile.OpenHandle` uses it, so on an enrolled node a persistent
profile needs the master PIN to be a passphrase. `cobrowseprofile.RotateSecret`
owns a secret change on a vault that seals profiles (`citadel passcode rotate`,
`Store.ChangePassphrase`, #1649): off a secret below the at-rest threshold it
replaces the key (`nodevault.Vault.ChangePINRekey`) and re-seals every profile,
since an old vault copy plus a short PIN can be brute-forced offline; otherwise
it only re-wraps. The vault header write is the commit point and
`settleStaged` decides, on the next open or rotation, whether a leftover
`.rekey` copy was committed. `cobrowseprofile` also holds
an OS lock (`lockFile`, never unlinked) beside each sealed blob, so two
processes cannot open one profile. Local mode's saved logins
(aceteam#13503 S7) use `cobrowseprofile.Store` rooted at `cmd.localStateDir`:
its own per-user vault, never the node master-PIN vault. A
`local_cobrowse_start` with a profile creates a locked session with no browser
under an id from `platform.NewCobrowseSessionID`. `localcobrowse.Service.unlock`
starts it with `StartSessionWithID` once the human unlocks it in the viewer,
or chooses a throwaway. The passphrase reaches only the viewer's unlock and
setup routes and the store. `platform.closeBrowserGracefully` sends CDP
`Browser.close` before killing a persistent session's browser, within one
`gracefulCloseWait` budget, so cookies are flushed before `Persist` seals them.
`localCobrowseRuntime.close` is idempotent and every caller waits for the first
teardown, and both MCP entry points that host local co-browse install
`handleLocalCobrowseSignals`, so a signal during the stdin-EOF close cannot exit
mid-seal. Passphrases are used as typed on both surfaces (no trimming). A persistent
session's working dir carries a `.citadel-profile` marker (identity plus owner)
written before any plaintext; `platform.CleanOrphanedProfileSessions` removes
an interrupted session's decrypted copy whose owner is gone and reports any it
cannot, including any dir whose marker is present but unreadable or damaged, and `citadel local passphrase forget` refuses unless that comes back
clean. A persistent session's teardown returns a working-dir removal failure. `TestRealBrowserPersistentProfileRoundTrip`
is the real-browser acceptance (Windows Chrome and Edge, Linux Chrome).

`botprofile.OpenFor` owns the unattended bot-profile store (#1761, epic #1757 C3,
gate #1762 C4): `<node config dir>/bot-profiles/`, sealed through
`cobrowseprofile.OpenSealedHandle`
(same archive, lock and atomic write; only the `Sealer` key source differs). The
key is `deriveKey` over the node share (`loadOrCreateNodeShare`, a refuse-never-repair
0600 file in a 0700 dir) and an AceTeam share from a `ShareProvider`; the sealer
binds org id, identity id and the Chromium major (`ErrNewerChromium`) inside the
AEAD. `botprofile.DenyPath` owns the denial and decides by identity (`os.SameFile`
against the config dirs, case-insensitive name), so it holds for a store that does
not exist yet; every `os.Root` handler (FILE_FETCH, template inputs, mediainput,
memorygit) and every walker calls it. A share this process did not create is never
adopted (`ErrNodeShareContested`). Recovery is deleting `bot-profiles/`, which
crypto-shreds every bot profile.
`botprofile.OpenFor` is the only exported opener (`openStore` does the work): it
runs `botprofile.Authorize` first, so `ErrBotProfileRestricted` is returned before
any node share, store dir or blob exists unless the request is a MEETING_JOIN
whose `JobIdentityID` equals the profile's identity, or a live
`botprofile.SignInSession` (built only by the unexported `newSignInSession`,
capped by `MaxSignInLifetime`). No production code mints a sign-in session yet.
The future entry point must verify owner/admin evidence and call `CheckAction`
for each action using the actual actor. The production MEETING_JOIN caller must
fill `JobIdentityID` from the authenticated job payload, never from the same
source as `Identity`. No production MEETING_JOIN caller is wired yet. `bot_probe` is reserved and refused
until the probe (#1763) supplies evidence bound to the identity. Generic
co-browse surfaces call `jobs.RestrictGenericCobrowse` and refuse a bot profile
with the same error. The name reservation there is defense in depth only: the
separate `bot-profiles/` directory, enforced by `DenyPath`, is the real barrier.
The A0 payload key for the AceTeam share is not named yet: when it is, add it to
`jobprivacy` redaction. `internal/botprofile` tests pin the construction.
`botprofile.ImportLegacy` and `LegacyImport.Retire` (`legacy.go`, C9) own the
legacy shared meeting profile's one-way import: seal it into an identity that
has no sealed profile yet, and delete the plaintext dir only on a Google
`signed_in` verdict checked after the import. `InspectLegacy` reports a state
word only. Nothing calls them yet; see `docs/meeting-bot-profile-seeding.md`.

`internal/cobrowseclass` (citadel-cli#1674, first slice) owns the target-class rules the remote
co-browse path will enforce: `Category` decides a field's `field_category` from input type,
autofill token and the versioned keyword list (search controls retain credential and payment autofill tokens),
`DetectValue` the value detectors (an error means personal, via `ValueClass`), `ConsentControl`
the consent-banner list, `Stricter` how a server and node disagreement resolves, `Unresolved`
the class of an unidentified target, and `Refusal` the refusal payload. Bump `RuleVersion` when
any of it changes. Nothing calls it yet: the probe descriptor fields, remote `allowed_classes`
enforcement and the `target_classes` advertisement are later slices. Tests: `class_test.go`.

`botprobe.Check` owns the bot_probe signed-in verdict (citadel-cli#1763, epic
#1757 C5): one navigation to the provider's account page through a `Navigator`
(C2's session runner wires it) and a tri-state verdict `signed_in` / `signed_out`
/ `unknown`. `signed_in` needs positive evidence, never just "no redirect":
Google is signed in only on the `myaccount.google.com` home (`/` or `/u/<n>/`)
and signed out on `accounts.google.com` or the `/intro` landing; Microsoft is
signed in only under `outlook.office.com/mail` and signed out on
`login.microsoftonline.com`, `login.live.com` or `login.microsoft.com`. Any other
path on an account host is `unknown`. `Classify` fails closed to `unknown`
(exact hosts only, https, no userinfo or nonstandard port). A `Verdict` carries
only provider, state and `checked_at` (UTC) and never emails, cookies or tokens;
the observed final URL is consumed for classification and dropped, and the
navigation error text names no URL.

`cobrowseprofile.SealedUnlocker` owns the sealed unlock of a saved browser profile (citadel-cli#2595):
`ChallengeTable.Take` consumes the challenge before anything is decrypted, `SealingKeyStore.OpenSealed`
opens the browser's `sealed_unlock` and the platform's `sealed_share` (the construction and its committed
vector are in `sealedunlock.go` and `testdata/sealed_unlock_vector.json`), and `SealedUnlocker.classify`
decides the secret-free result code. A challenge or envelope failure never reaches the browser PIN lockout.
`SealingKeyStore` creates the key on first use and replaces it only through `Rotate`
(`citadel browser-unlock-key rotate`); a damaged key file is an error, never regenerated. The challenge
table is memory only. In jobs, `CobrowseSessionHandler.sealedUnlock` decides whether the channel exists
(only with a configured node id), `unlock_challenge` reserves the session id, and `sealedStart` launches
under it; a plain `pin` start is unchanged. `jobprivacy` drops both envelope fields from retained copies.
Tests: `internal/cobrowseprofile/sealedunlock_test.go`, `internal/jobs/cobrowse_session_sealed_test.go`.

`platform.pipeRequiredFor` decides whether a session is driven over a private pipe: one with a
saved profile, or any session of a manager marked with `EnableLocalMode` (#1584). Page tracking is not that
signal, because the node-wide manager tracks pages too. The pipe is used
instead of a loopback TCP port (citadel-cli#2597, Linux only so far). `cdppipe.Broker` owns the pipe and
serves the usual `/json` and `/devtools` endpoints in memory, so co-browse code still takes an int
"debug port": a value for which `cdppipe.IsHandle` is true is a broker, is above every TCP port, and is
reachable only through `cdppipe.DialContext`. New code that dials CDP must use `cdppipe.Dialer` or
`cdppipe.Transport`, or it fails on a pipe session. There is no TCP fallback: such a session never runs in
the container and never detaches, `prepareSelfRestart` stops it, its registry record holds no port and is never adopted, `defaultLaunchCobrowseProc` refuses a runner that ignored the pipe, and
`pipeBrowserBinary` starts the browser executable itself because launcher scripts leak the pipe to helpers.
The browser exits when the pipe closes. `platform.ProfileIsolation` stays `none` until the browser also
runs as its own user: a process of the node's user can still read the working dir. Root is out of scope.
`TestCobrowseRealBrowserProfilePipe` is the real-browser acceptance.

`computeruse.Ledger` (`internal/computeruse/ledger.go`, #2583, S7.2) owns the per-task controller action
ledger: `Open` resumes only a file that `Verify` accepts (a torn final line, edited record or broken link
refuses), `Append` decides what may be recorded (closed token fields, a path with its query reduced to a hash,
a body hash and length, never a body or typed text) and chains it with `aep.CanonicalizeJCS`. Any error from
`Open` or `Append` is a refusal the caller must not forward past, and a failed write truncates the partial
record and stops the ledger (`ErrLedgerFailed`). `Head` is what the task receipt binds; trimming whole records
off the end verifies, so only a held head hash catches it. Nothing calls it yet. Tests:
`internal/computeruse/ledger_test.go`.

`computeruse.ControllerFace` (`internal/computeruse/controllerface.go`, #2584, S7.3) is the guest side of the
computer-use broker: a per-run `http.Handler` with no listener of its own. `ServeHTTP` decides each request in a
fixed order: the per-run stand-in credential (constant time, `Authorization` only), the route (`ClassifyRoute`
over `controllerRoutes`, an exact allowlist taken from the upstream controller routers; an unlisted route is
refused, never guessed, and decides observe or act), `permit` (the approval mode and window), the real token
through `ReadToken` on every call, and then `Ledger.Append`, which runs BEFORE the forward; an append error is a
refusal and nothing is sent. The guest request is built fresh (no caller header survives) and goes through
`pinnedClient` with `ControllerFace.dial`, the only dial: it refuses any host or port but the registered target's,
and any resolved answer that `OwnAddr` (cmd passes `platformLocalAddress`) or `HypervisorAddrs` names. In `ask`
mode an act-class call needs a window opened by `OpenApprovalWindow` (the hook the later job and CLI call after a
human approves); `auto` is set per run by a human caller and cannot be reached from a request. `Close` ends the
run. Nothing wires it yet. Tests: `internal/computeruse/controllerface_test.go` with fake guests.

`cmd.runComputerUseTask` (`cmd/computer_use_run.go`, citadel-cli#2587, S7.6 of #1214) owns the order of one
`citadel computer-use run`: refusals first (permission via `computeruse.Allowed`, target, image pin through
`RunSpec.Validate`, a terminal for ask mode, `cmd.cuGatewayOrigin`, the S7.1 readiness check), and only then
the ledger, the two faces, `Engine.Prepare` and the container; it returns an exit code and never exits, so
every deferred teardown (faces, listener, `Engine.Teardown` on a fresh context, the scratch dir holding the
rendered stand-in credentials) has run when `RunE` calls `exit`. `cuGatewayOrigin` decides what "gateway
running" means: the facts file the running gateway wrote, plain http only (the model face refuses https),
and something answering on loopback. `cuApprover` is the pause the controller face does not have: only a
request carrying the run's stand-in credential and classified act by `ClassifyRoute` can prompt, the prompt
names service, method and path only, and a no (or end of input, a timeout, a cancel) leaves no window open so
the face records the refusal. `cuAnswer` owns what counts as success: only the agent's own `succeeded` task status, never just exit 0 or `ok`.
`cuPrompter` discards a line typed before its question was shown, and `cuHypervisorAddrs` hands the saved Proxmox
host to the controller face. `--auto` and `--agent-image` are plain flags, never read from config or
environment; `computeruse.PinnedAgentImage` stays empty. Tests: `cmd/computer_use_run_test.go`.

`localmodels.Host` owns the per-user local model host behind the hidden `citadel local models serve`
(#2148). Its GPU sharing hooks (#2161) are `Host.Unload` (returns once the engine is stopped) and
`Host.Hold`/`Host.ReleaseHold` (a hold refuses every load, including a request's or a crash restart's,
and answers requests with `model_held`). They are reachable across processes only on the host's
existing `/citadel/hold` and `/citadel/release` routes with the per-launch host-state control token,
separate from the app-facing inference key, so an agent app holding the endpoint key cannot unload or hold
the model. `localmodels.ControlHost` is the hold/release client; the existing status and unload commands
continue to use `localmodels.HostConnection`.
Nothing routes fabric jobs to the host yet (#2138). Tests: `internal/localmodels/host_control_test.go`.

`ghtoken.Cache` (`internal/ghtoken`, first slice of citadel-cli#1819) owns when a lane's GitHub
installation token is reused, re-minted or revoked: memory only, re-minted once `RefreshBefore` or less
of its life remains, one mint per lane at a time, and a mint failure is `ErrUnavailable` ("github token
unavailable"), never a stale token. `Revoke` forgets the token even when the revoke call fails, and a
`Get` that raced it refuses. `GitHubRevoker` is the `DELETE /installation/token` call (https or loopback
only, no redirects, no token or body in errors). The broker `Minter` is an interface; the mint client,
lane attribution, credential helper and `gh` wrapper are later slices and nothing wires the cache yet.
Tests: `internal/ghtoken/cache_test.go` (fake clock, fake minter, httptest GitHub).

`testrun.RunLocal` (`internal/testrun`, first slice of citadel-cli#1785) owns `citadel testrun`: one
verification command under a local CPU cap (process-group niceness, and a concurrency limit of
`worklock.AcquireFile` slot locks in a per-user `testrun-slots` dir) with a receipt whose exit code comes
from the process state, never from output, and which carries an argv digest, never the argv. Remote
placement on another node is not built, so every receipt says `placement: local` with a fallback reason.
`cmd.runTestrun` maps a timeout to exit 124. Tests: `internal/testrun/testrun_test.go`, `cmd/testrun_test.go`.

`lanerun.Score` and `lanerun.ValidateTask` own `citadel lane score` and `citadel lane
task validate`. Their argv is `buildSetup`/`buildTest` over the profile's toolchain row and
nothing else: `ParseTaskSpec` refuses a spec that names a command, `adapterFor` picks the
per-toolchain parser and target rule by the row's id, and `checkScoreInputs` refuses a
profile that is not offline. `gate_ok` is `EvaluateGate` over the patch recomputed by
`workspace.diff`, with the adapter's `lockFiles` added as protected paths, and it is decided
before any candidate test starts. `scorer.setup` builds the environment from the base checkout
before any patch exists, `restoreLocks` puts base lock files back before every command, and
`overlay` writes the key tests through `os.Root` after the candidate's own tests have run.
`testRun.passed` counts only an explicit pass record. `ScanHarnessLog` owns contamination,
which excludes a run from `resolved` but not from the record. Tests: `score_*_test.go` (a real
Go toolchain on synthetic repos, a stand-in `uv` for Python) and `adapter_test.go` (parsers
pinned to captured output). See `docs/lane-score.md`.

`localmodels.Host` (`internal/localmodels/host.go`, #2153) owns one local model's life for the current OS user, and
`Host.ServeHTTP` owns admission to its loopback listener: browser headers, then Host, then a key on every route. It
deliberately does not reuse the gateway's `v1AuthMiddleware`, which admits any loopback caller. The API key is shared
with agent apps, so `Host.serveControl` needs the separate per-start control token. `localmodels.FindHost` trusts the
state file only while the PID in it holds the host lock, so a key never goes to a process that took over a dead host's
port. `cmd.readyModelHost` finds it again before every message, so an open chat never reuses a dead host's address. The host is found only through `cmd.findModelHost`; do not add it to `status.DiscoverLocalEngines`, which feeds
the mesh gateway, GPU queues and heartbeat: running a model locally must not serve it. `cmd.keepModel` and
`cmd.startKeptModelHost` own the opt-in return at sign-in, through the worker's one Run entry; `citadel worker stop`
also stops the host because the Windows installer relies on it to free the binary. Tests: `internal/localmodels` and
`TestLocalModelsHost*` in `cmd`, which run a real second process over a fake engine (also on windows-latest).

`localaudit.Log` owns the local co-browse audit chain under
`<local state dir>/cobrowse-audit`, an owner-only dir with one JSONL file per UTC
month. `cmd.localStateDir` owns where local mode keeps its owner lock, audit
log and viewer token: the invoking user's config dir, never the
machine-convergent node config dir, which on an enrolled machine belongs to
the node's account (#1592). Each record's hash is over its RFC 8785 form (`aep.CanonicalizeJCS`).
`anchor.json` holds the head and what retention removed, so `Verify` catches a
missing tail or an unretained missing head. `Open` quarantines a torn final line,
and a failed prune is not fatal. Only the co-browse owner writes, so each chain
has one writer. A write gets a pending record before it runs
(`Config.BeforeAction`); if that write fails the action is refused and
co-browse turns off. The human's Stop and Take control bypass that precheck.
URLs are kept as origin plus a path hash (`RedactURL`), and error text is
sanitized. `TestLocalAuditRecordsEveryCallWithoutSecrets` greps the log for a
sentinel.

`cmd.harnesses` owns each agent app's MCP config location and entry shape for
`citadel local config`. Change them there, not in
`docs/local-browse-quickstart.md`. Locations that could not be confirmed from
the harness's own docs, such as Claude Desktop on Linux, carry an `unverified`
note that the command prints. `mergeHarnessConfig` parses TOML and merges JSON
without loss. A re-run with the same entry is a no-op. It writes through
symlinks and keeps a timestamped backup. `runLocalDoctor` owns the
first-run checks, and the windows CI job runs the built binary's
`citadel local doctor`.

`cmd.modelProviderApps` owns which agent apps `citadel local models connect`
(#2148 S10) writes an OpenAI-compatible provider entry into, and its shape; it
reuses `mergeHarnessConfig` (consent, backup, `--replace`). The entry comes
only from the model host's published state (`localmodels.ReadHostState`), with
the key path confined to the canonical private host-key file.
`worklock.IsHeldFile` must report a live holder with the published PID before
the command emits an endpoint or edits an app config.
It needs no account or network call, and the key is referenced by file
(opencode's `{file:...}`), never copied. The host's port is not yet stable
across restarts, so the command says to re-run it.

`harnessregistry.Parse` owns the harness registry (#2204): the embedded
`registry.json` decodes strictly (size cap first, unknown, alternate-case and
repeated fields, trailing data, closed enums, duplicate ids and aliases refused)
and `Registry.Lookup` resolves an id or an old alias. The data carries no command,
but two kinds of name in it still become argv and environment once a runner
renders them, so both are closed: `allowedFlags` is the only flag table (a flag
switch and the config_dir env switch carry no value), and `allowedEnv` (`envallow.go`) is the per-harness,
per-class allowlist of env names, so a proxy, CA bundle, git, editor, shell hook,
Electron or command-interpreter variable is refused by construction. The fixed
argv prefix comes from the `transportArgs` code table keyed by the entry's
`headless` id. `Entry.validate` decides when an entry may be `supported` (fully
bound, no VERIFY; config dir, autoupdate, project-config and instruction switches
and the trace header bound, or the closed literal `not_applicable` where there is
nothing to turn off (only at those three positions, on any entry); never the responses wire); no entry ships supported until a
gateway run is observed. Anything unconfirmed is
the literal VERIFY, which `Entry.VerifyPaths` reports. `registry.schema.json` is
a shape check, not a mirror: `Parse` owns cross-entry and cross-field rules, and
a test runs each bad-document case through both wherever the schema can express
it; `TestParseAndSchemaAcceptObservedSignalsAndEmptyLists` pins the accepting
side. `cmd.newHarnessListCommand` is `citadel harness list`; it writes nothing,
execs only a version query and skips the root pre-run (`isHarnessLocalCLI`).
`agentsprobe.OptionsForUID` decides its privilege rule (root resolves the node
owner and drops to it, and runs nothing when that fails),
`agentsprobe.ProbeBinary` is the hardened `--version` exec it shares with the
vendor probe (on Unix it searches absolute PATH entries only, on Windows `exec.LookPath` as before; root with no drop resolves the
path once, refuses a file or parent that is not root-owned or is writable by
others, and execs exactly that resolved path), and `harnessregistry.List` strips control
characters from probed text. `TestEmbeddedRegistryHasNoPrivateDetails` guards the
public file.

`Entry.validateAuthAndACP` owns how a harness authenticates and whether it serves
ACP (#2255). `auth` is a closed enum, absent meaning `gateway` (`Entry.AuthMode`),
so every older entry is unchanged. `seat` means the harness uses its own
signed-in seat: the entry then has wire `none` (only a seat entry may), gateway
status `unsupported`, no gateway or model binding and no config-dir env switch
(the seat lives in that directory), so it can never be gateway `supported` and the
supported rule never applies to it. `lanerun.ParseProfiles` and
`lanerun.CheckRenderable` refuse it with `seat_auth_unsupported` before any
credential is rendered: a lane run starts the harness in a fresh home, which would
be a signed-out harness, and driving a seat is #2265's job. `acp` declares stdio
ACP support by naming a closed launch id; the argv is only the
`acpLaunchArgs` code table (`Entry.ACPLaunchArgs`), and `session_transport: acp`
and `acp.support: yes` must agree. `TestRegistry*` in `seat_acp_test.go` and
`TestLaneSeat*` in `internal/lanerun/seat_test.go` pin it; `docs/lane-run.md`
records what was observed of the real CLI.

`appexplore.Run` (`internal/appexplore`, citadel-cli#2746) is the app explorer engine over its own `Driver`
interface (the device side is `appdrive`; no adapter is wired yet). `Normalize` decides a screen's skeleton (content
text, values and digit runs dropped) and `screenSet.match` which known screen it is (exact hash, else Jaccard at
`SameScreenThreshold`). `Gate.Check` is the only thing that lets an action reach the driver: the deny list
(`DefaultDeny` plus `deny_extra`, overridable per exact label by `allow_override`), never a secure field, and `type`
only with a profile fixture key; a refusal goes back to the chooser and the element is marked blocked, so an
insistent chooser cannot act on it. An exhausted screen is left with Back and no chooser call. A missing
`login_marker` stops the run (`login_lost`) and nothing signs in. `answerAlert` answers permission prompts with
Don't Allow unless `permission_prompts.allow` names them. `buildMap` owns map.json's canonical order, replaces
element keys with per-screen opaque ids, and omits element labels, identifiers and traits. It holds no time, so one
fake app explored twice gives identical bytes. `ParseProfile` owns profile.yaml (strict). `FirstUntried`
is the test chooser; the model chooser is separate work. Tests: `internal/appexplore` (a fake app graph).

`appdrive.Client` (`internal/appdrive`, first slice of citadel-cli#2745) is the W3C WebDriver client for a local
Appium 2 server: `NewClient` accepts only a plain http loopback origin and never follows redirects, and `Client.do`
retries only idempotent reads on a transport error, never an action that may have reached the device. `Platform`
builds the session capabilities (`IOS` is XCUITest; Android is meant to be another implementation).
`ParseIOSSource` owns the normalized tree and its bounds, and never reports a secure field's value; `ParseRef`
owns what an element ref may name. `Session.Type` refuses a secure text field (`ErrSecureField`) before any text
is sent. Sidecar management, device discovery and the `citadel appdrive` CLI are not built yet. Tests:
`internal/appdrive/client_test.go` (a fake WebDriver server).

`computeruse.ModelFace` (`internal/computeruse`, citadel-cli#2585, S7.4 of #1214) is the model side of the
computer-use broker: a per-run `http.Handler` with no listener of its own. `NewModelFace` decides what a run may
reach (an `http` loopback IP-literal gateway origin only, and a non-empty allowed model set), and `ServeHTTP` decides
each request in a fixed order: the per-run stand-in credential (constant time, `Authorization` only), the one chat
route, then `modelpin.Requested` against the allowed set. The upstream request is built fresh with no caller
header and no credential (loopback is admitted by the gateway), redirects are never followed, and replies are
flushed through. `forward` absorbs a `model_warming` 503 up to `WarmingRetries` and then hands the 503 to the
caller unchanged; `usageTap` reads the engine's own usage block for the per-call `ModelReceipt`, and a missing
block is `UsageKnown=false`, never zero. It reuses `modelpin` and copies the shape of `lanegateway.Forwarder`
rather than importing it (that type owns a real key and one pinned model). `computeruse.ListenBridge` binds it
(with the controller face, behind one mux) to the per-run bridge address. Tests: `internal/computeruse/modelface_test.go`
with a fake gateway.

`computeruse.RunSpec` (`runspec.go`, citadel-cli#2586, S7.5 of #1214) owns the per-run agent container's argv, and
`computeruse.Engine` runs it through the `catalog.ContainerRuntime` seam. `RunSpec.Validate` refuses first (unpinned
image: `PinnedAgentImage` is empty until a release pins one), then `Engine.Prepare` proves the cpu, memory and pids
controllers, creates the internal per-run network fresh (an existing one is a failure, never reused) and reads its
gateway; only a private IPv4 gateway counts. `ListenBridge` is the only place the broker binds, and a bind failure
refuses the run on that runtime: nothing falls back to loopback, host networking or a wider bind (rootless Podman is
the runtime expected to fail it, unproven). `RunSpec.RunArgs` publishes no port and puts no credential in argv; the
stand-ins reach the container only through the read-only `agent.toml` that `WriteAgentConfig` writes under an
owner-only parent. `RenderAgentConfig` (`render.go`) owns that file: its input has no target, token or guest address,
and its keys are the ones NVIDIA/NOCA `agent/src/noca_agent/config.py` accepts at the commit named there. Tests:
`runspec_test.go` (a fake engine behind `Engine.Exec`) and `render_test.go`.

`cmd.workspaceEgress` (`cmd/workspace_egress.go`, citadel-cli#2504) owns a public GPU workspace's only way out.
The workload always runs with no network: `workspaceCompose` never emits a route, and `workspaceEgress.begin`,
called from `startServiceForHostMode` around the compose up, starts a held `workspaceproxy.NodeGuard`, adds the
transport helper to the installed compose file and releases traffic only after the helper's canary arrives. The
guard decides and dials; the helper only copies bytes. The guard lives in the worker process, so `enable` is called
once by `runWork` under the single-instance lock and any other process is refused a public start. A start that skips
`begin` (a raw compose up) leaves the workspace without a network. `close` runs on Stop, Uninstall, a failed start
and worker exit; `watch` closes a guard whose server died. `listCatalogInstalled` reports a running workspace with
no live guard or helper as `HealthError`, which makes the reconcile engine start it again and still lets a desired
stop through (`transitionStep`). `ContainerRuntime.PreflightNetworkNone` refuses any `network_mode: none` compose file on
podman-compose, which can drop the setting silently; a new compose up site must call it. Tests: `cmd/workspace_egress_test.go` (real guard, fake engine) and
`TestWorkspaceEgressRuntime`, which only `.github/workflows/workspace-egress.yml` runs, on real engines.

`sandboxegress.Proxy` (`internal/sandboxegress`, first slice of citadel-cli#2536) is the agent task sandbox's
filtering proxy: CONNECT only, `ParseAllowlist` owns which names a task may list, and every resolved answer must pass
`egresspolicy.Policy` before the proxy dials the checked address. Each attempt is one `Record` with a closed-set
reason; `RunLog` is the bounded collector for the run record. Nothing wires it yet: the create job's
`egress_allowlist` field waits on the platform task schema, and every container still uses network `none`. See
`docs/sandbox-egress.md`. Tests: `internal/sandboxegress/proxy_test.go`.

Citadel CLI is an on-premise agent for the AceTeam Sovereign Compute Fabric. It connects self-hosted hardware (nodes) to the AceTeam cloud control plane, enabling users to run AI workloads (LLM inference via vLLM, Ollama, llama.cpp) on their own infrastructure while managing them through AceTeam's cloud platform.

**Key Components:**
- **Citadel**: The CLI agent that runs on user hardware
- **Nexus**: The cloud coordination server (nexus.aceteam.ai) that manages the distributed compute network
- **Node**: A physical/virtual machine running the Citadel agent
- **Services**: Dockerized AI inference engines (vLLM, Ollama, llama.cpp)

**User-Facing Terminology Convention:**
When writing user-facing content (CLI help text, README, error messages), use these terms:
| Internal/Technical | User-Facing |
|-------------------|-------------|
| tsnet, Tailscale | "AceTeam Network" |
| WireGuard | "secure mesh network" or omit |
| Headscale | "coordination server" or omit |
| TailscaleIP | "network IP" (keep `tailscale_ip` in JSON for backwards compat) |

This keeps implementation details hidden from users while maintaining technical accuracy in code comments and internal documentation (like this file).

## ⛔ CRITICAL: Git Workflow Policy

**NEVER commit directly to `main`, and NEVER work in the shared main checkout.** Both are hard rules with no exceptions.

**Always work in a dedicated git worktree.** This repo's main checkout is shared: a release (`./scripts/release.sh`) or another agent can `git checkout main`, pull, and tag *underneath you* at any time — orphaning your in-progress commit and silently moving your working tree onto `main`. (This happened on 2026-07-28: a concurrent `v2.92.0` release orphaned a commit and switched the tree to `main` mid-task.) A worktree isolates your branch from that churn.

Always:
1. Create an isolated worktree on a feature branch off the latest `main`:
   `git worktree add -b feat/description ../citadel-cli-wt-<name> main`
   (use `fix/`, `docs/`, or `chore/` prefixes as appropriate)
2. `cd` into the worktree and make all commits there — never in the shared main checkout.
3. Push the branch: `git push -u origin <branch-name>`
4. **Open a PR right after pushing** with `gh pr create` (use `--draft` when the test plan still needs manual or deploy-gated steps), then inform the user.

If you are about to run `git push origin main`, STOP. If you are about to commit while in the main checkout (i.e. `git rev-parse --git-common-dir` equals `git rev-parse --git-dir` — you are NOT in a worktree), STOP and move to a worktree first.

When the branch is done, remove the worktree with `git worktree remove <path>` (or leave it until the PR merges).

## Build and Development Commands

### Building
```bash
# Build for current platform only (default) - creates binary in ./build/
./build.sh

# Build for all platforms (linux/darwin/windows, amd64/arm64) - for releases
./build.sh --all

# Quick local build (current architecture only, no packaging)
go build -o citadel .
```

### Releasing

**ALWAYS use `scripts/release.sh` to create releases.** Never manually create tags, GitHub releases, or upload binaries. Manual releases break the auto-updater because they miss the `checksums.txt` asset.

The usage header of `scripts/release.sh` owns the command list and stage order;
read it there. In outline: `--cut X.Y.Z` creates `release/vX.Y.Z` and opens its
bump PR; merging that PR makes CI build the unsigned draft; the Apple and
Windows stages run; then `--sign-draft vX.Y.Z` and `--publish-draft vX.Y.Z`.
`--draft-status` is read-only, and `--legacy` is operator-only recovery with the
old all-local engine.

The pipeline as a whole produces:
1. Cross-platform builds (linux/darwin/windows, amd64/arm64), stamped with the tag through ldflags
2. **`checksums.txt`** (sha256 of every archive and setup executable, required by the auto-updater)
3. **`checksums.txt.sig`**, signed with the offline release key (`CITADEL_RELEASE_SIGNING_KEY`)
4. A GitHub Release with all binaries, checksums and signature; the tag is created at publish

**Why this matters:** The `citadel update` auto-updater downloads `checksums.txt` to verify binary integrity. If checksums are missing, nodes see `checksum fetch failed with status: 404 Not Found` and can't update.

**Release branch.** Each release is cut onto its own `release/vX.Y.Z` branch,
so main never freezes and never carries the version bump (main's `VERSION` file
is informational). `scripts/release.sh --cut X.Y.Z` (`release_draft.cut`)
requires green checks at fresh `origin/main`, refuses an existing branch, tag
or release, pushes the branch and opens a VERSION-only bump PR into it. Merge
any release fix into the branch before that bump PR. `release_draft.release_branch`
derives the branch from the tag, and `clean_release_branch` makes every stage
(CI draft, Apple, Windows, sign, publish) require a clean checkout equal to
fresh `origin/release/vX.Y.Z`, a CI run with that `head_branch`, and a bump PR
whose base is that branch. Never run a stage from main. The `--legacy` engine is
unchanged and still tags from main. The cut, the draft and every signing stage
also refuse unless `release/vX.Y.Z` has the admin-set ruleset
(`release_draft.require_release_ruleset`), and sign requires the checkout to equal
the draft's source commit exactly. Tags now sit on release branches that main never
reaches, so `build.sh`/`build.ps1` label dev builds from the newest `v*` tag (a
checkout exactly on a tag keeps it); `update.IsReleaseVersion` treats any such
`-g<sha>` or `-dirty` label as a dev build, so auto-update never replaces it. See [docs/release-signing.md](docs/release-signing.md).

**Draft release order.** After the cut and bump merge, CI builds the unsigned draft; the maintainer then runs,
in this order: the Apple stage (`scripts/notarize-draft.sh`), the Windows stage
(`scripts/sign-windows-draft.sh`), `scripts/release.sh --sign-draft`, then
`--publish-draft`. The two platform stages may swap places, and neither is
optional: `release_draft.sign_draft` validates a receipt from each
(`apple_receipt_from`, `windows_receipt_from`) before it touches the
manifest key, and there is no skip flag. `release_draft.patch_draft` owns every
PATCH of a draft release and restates its tag and target: GitHub renames a draft
whose tag does not exist yet when an update omits `tag_name` (#2009). `windows_sign.py` owns the Authenticode
signing and verification; the pinned jsign release, required environment and
failure behavior are in [docs/windows-code-signing.md](docs/windows-code-signing.md).

**Published release check (#2750).** `scripts/release_verify.py live <tag>` is
the read-only post-publish check: `check_assets` (every archive and setup
executable against `checksums.txt`), `check_signature` (releasesign verify),
`check_release_state` (not draft, immutable, Latest when newest),
`check_formula` (tap version and sha256s, polled with `--formula-attempts`) and
`check_receipts` (both stage receipts present, bound to this release id, final
digests equal to the manifest). `fixture <dir> <tag>` runs the same checks on
local inputs; `scripts/test_release_verify.py` pins the failures.

**Desktop app in the Windows setup.** `windows/installer.nsi` packs
`citadel-desktop.exe` beside `citadel.exe` when built with `DESKTOP_EXE`, which
only the amd64 setup is; it stays per-user (`RequestExecutionLevel user`). The
draft job does not build the app: `release_draft.fetch_desktop_app` takes it from
the `windows-desktop` job of the CI run named in the receipt, so that job must
build and upload on every push, never behind a path filter. The Windows stage
signs the app before it rebuilds the setup. Install and uninstall close a running
app with `citadel-desktop.exe --quit`; the uninstaller removes a `CitadelDesktop`
HKCU Run value only when it starts that installation's app, so app sign-in start
must use that name. The uninstaller's `un.RunValueStarts` decides whether the
`CitadelWorker` Run value is this installation's: by the executable path it
starts (quoting, case and slashes normalized), never by its arguments.
`scripts/test-windows-app-setup.ps1` covers both in CI.

**Signed releases (aceteam#12089).** `update.Client.DownloadAndVerify`, the one
download path behind auto-update, `citadel update install` and AGENT_UPDATE,
refuses a release unless `checksums.txt.sig` verifies against the compiled key
set in `internal/releasesig` and the signed entries all name assets of the
requested tag. A release without the signature can never be installed by a
verifying binary. Releases created since immutable releases were enabled
(2026-11-09) cannot gain or lose assets, so the signature cannot be added
later, and nobody can delete it to block updates; v2.212.0 and earlier are
still mutable. So `hook_preflight` fails the release before tagging when the
key is unusable, and `hook_pre_publish` refuses to publish without a verifying
signature. The root `release.sh` is retired (it cannot sign) and only exits 1.
Format, transition and key rotation: [docs/release-signing.md](docs/release-signing.md).

### Testing
```bash
# Run all tests
go test ./...

# Run tests with verbose output
go test -v ./...

# Run specific test
go test -v ./cmd -run TestReadManifest

# Integration tests (requires Docker)
./tests/integration.sh
```

### Windows E2E Test
```bash
# Set WIN_HOST, WIN_USER and WIN_PASSWORD for your Windows test machine first.
# Full E2E test (clean → install → init → verify) on a Windows machine via WinRM
./scripts/windows-e2e-test.sh --host "$WIN_HOST" --user "$WIN_USER" --password "$WIN_PASSWORD" --authkey tskey-auth-xxx

# Run a single phase
./scripts/windows-e2e-test.sh verify --host "$WIN_HOST" --user "$WIN_USER" --password "$WIN_PASSWORD"

# Skip clean phase (test on already-dirty machine)
./scripts/windows-e2e-test.sh --skip-clean --host "$WIN_HOST" ...

# Install a specific version
./scripts/windows-e2e-test.sh --version v2.3.0 --host "$WIN_HOST" ...

# Dry run (show commands without executing)
./scripts/windows-e2e-test.sh --dry-run --host "$WIN_HOST" ...
```

Requires `pywinrm` (`pip install pywinrm`) and WinRM enabled on the target machine. See `scripts/windows-e2e-test.sh` header for WinRM setup instructions.

### Running Locally
```bash
# Most commands require the citadel.yaml manifest in the current directory
# See citadel.yaml for an example configuration

# Check status
go run . status

# View node information
go run . nodes --nexus https://nexus.aceteam.ai

# Test a service
go run . test --service vllm
```

## Development Workflow

### Git Workflow

**See "⛔ CRITICAL: Git Workflow Policy" above — it is the authority. NEVER push to main, and never commit from the shared main checkout.**

```bash
# Always: an isolated worktree on a branch off the latest main
git fetch origin
git worktree add -b fix/description ../citadel-cli-wt-<name> origin/main
cd ../citadel-cli-wt-<name>

git add <files>
git commit -m "message"
git push -u origin fix/description

# Open the PR right after pushing; --draft while the test plan
# still needs manual or deploy-gated steps.
gh pr create --title "fix: description" --body "..."
```

Even for "small fixes" or "quick changes" — always a worktree, a branch, and a PR.

Already on a feature branch in your own worktree? Keep committing to it; do not
branch again. Branch off `origin/main`, never off a local `main`, which is
frequently stale.

### Future Work and TODOs

When identifying future work or improvements during development, create GitHub issues instead of leaving TODO comments in the code. This ensures:
- Visibility and tracking of all planned work
- Ability to prioritize and assign tasks
- Discussion and context in one place

```bash
# Create an issue for future work
gh issue create --title "feat: description" --body "Context and details..."
```

### Multi-Phase Implementation Plans

When working on features with multiple implementation phases, follow this process:

1. **Create a branch** for the work (if on main)
2. **Create a PR** containing the plan as a markdown document in `docs/`
3. **For each phase**: make a commit, push, and add a PR comment explaining what the commit did
4. **Add tests** at the end or alongside each phase

This ensures:
- Clear documentation of the implementation approach
- Reviewable progress with context for each change
- Easy rollback if needed

### Bug Fix and Issue-Driven Development

When fixing bugs or implementing changes based on user feedback/issues:

1. **Document the problem**: In the PR description, include:
   - **Context**: Why this change is needed (link to issue, user feedback, onboarding problems)
   - **Root Cause Analysis**: What was causing the issue
   - **Solution**: What changes were made and why

2. **Include verification steps**: Always document how to test the changes:
   - Manual testing commands
   - Expected behavior before/after
   - Edge cases to verify

3. **Update CLAUDE.md**: If the fix reveals architectural patterns or important implementation details that future developers should know, add them to this file.

**Example PR structure:**
```markdown
## Context
[Link to issue or description of the problem encountered]

## Root Cause
[Technical explanation of what was wrong]

## Changes
- [List of changes with file paths]

## Testing
[Commands and steps to verify the fix]
```

## Architecture

### Command Structure
Built with Cobra. Main command files are in `cmd/`:
- `init.go`: Provisions fresh servers (installs deps, generates config, connects to network)
- `up.go`: Brings node online, starts services, runs agent loop
- `agent.go`: Long-running job dispatcher that polls Nexus for work
- `work.go`: Unified worker for Redis Streams (private cloud) or Nexus (on-prem), with optional terminal server
- `terminal_server.go`: Standalone WebSocket terminal server for remote access
- `status.go`: Health check dashboard (system vitals, GPU, network, services)
- `login.go`: Interactive AceTeam Network authentication
- `logout.go`: Disconnect from AceTeam Network
- `run.go`: Ad-hoc service execution without manifest; also owns `citadel stop` (despite the name, `stop.go` is where that command lives)
- `logs.go`: Service log streaming
- `test.go`: Service diagnostic testing

Stale-doc note found while fixing citadel#853/#854: there is no `down.go`.
`citadel down` (defined in `up.go`) reverses `citadel up`'s machine-wide TUN
mode -- it restores routing/DNS and never reads `citadel.yaml`. The
manifest-mutating "stop services" command is `citadel stop` (`cmd/stop.go`).

### Read-only session viewer (#1118, partial S3)

`sessionview.Model` owns only status observations and viewer cancellation; do not
reuse ControlCenter's collectors or node-owning callbacks for this client.
`network.SessionControlStatusRequest` owns the fixed local status GET and redirect
refusal. The exact `session attach` root pre-run exception skips mutating startup
hooks only for that explicit leaf. Bare dispatch and Control Center retain their
legacy startup/monitor-only paths; no independent state observer or lock probe
is part of this viewer. `runSessionAttach` owns bounded preflight and seeds the
model before terminal startup, using the same legacy state resolver as local
session commands. Its returned errors distinguish status refusal from terminal
failure without reflecting peer diagnostics. The model, command, legacy-seam
and status-client fixtures pin these boundaries; they are not native acceptance.
See `docs/unified-session-viewer.md`
for remaining full-#1118 work and native/ownership limitations.

### Core Architecture Patterns

**Manifest-Driven Configuration**: The `citadel.yaml` file defines node identity and services. Generated by `citadel init`, it's the source of truth for node configuration.

**Embedded Network (tsnet)**: Network connectivity uses the embedded tsnet library (Tailscale's Go library) for secure WireGuard mesh networking. This eliminates the need for external Tailscale installation - everything is built into the citadel binary.

**Network Package**: All network operations use `internal/network/` package which wraps tsnet:
- `network.Connect()` - Establish connection to AceTeam Network
- `network.Logout()` - Disconnect and clear state
- `network.IsGlobalConnected()` - Check connection status
- `network.GetGlobalIPv4()` - Get assigned network IP

**No Root Required**: Unlike external Tailscale, tsnet uses userspace networking and doesn't require root/admin privileges for network operations.

**Job Handler Pattern**: The agent uses a pluggable handler system for remote job execution:
```go
type JobHandler interface {
    Execute(ctx JobContext, job *nexus.Job) (output []byte, err error)
}
```
Handlers in `internal/jobs/` implement specific job types (shell commands, model downloads, inference requests). The agent polls Nexus, dispatches to appropriate handler, and reports status back.

**Embedded Services**: Docker Compose files for services are embedded in the binary at `services/compose/*.yml` using Go's `embed` package. The `services.ServiceMap` provides lookup by name (vllm, ollama, llamacpp, sglang, bonsai, ...). (lmstudio was retired in citadel-cli#1066: its pinned image `technovangelist/lm-studio:latest` does not exist on Docker Hub — "object not found" — and LM Studio ships no maintained multi-arch headless server image, so the engine was removed from `ServiceMap` entirely rather than left failing at image pull on every OS.)

**Docker Compose Management**: Services are managed through `docker compose` commands. The code uses subprocess calls to docker/docker-compose CLI for container lifecycle.

**Capability-Based Queue Routing**: Nodes auto-detect hardware (GPUs via `nvidia-smi`, engines via `docker ps`) and generate tags (e.g., `gpu:rtx3090`, `engine:vllm`). Tags map to Redis Streams queues (`jobs:v1:tag:gpu:rtx3090`) via `capabilities.TagQueueName()`. Capabilities can also be declared manually in the `capabilities:` section of `citadel.yaml`, which takes precedence over auto-detection.

**Job-Type Capability Contract**: `worker.Runner.SupportedJobTypes` is the
authority for the live handler set after platform, configuration, and permission
gates. `cmd/work.go` publishes that set as `capabilities.job_types` through the
status collector; do not infer handler availability from a version threshold.

`cmd.resolveWorkerQueues` and `cmd.resolveDirectRedisQueuesForRole` own the
control-only worker policy. `config.ResolveWorkerRole` defaults legacy nodes
to full; control sources pin their sole per-node stream before connecting,
including later resubscribe paths. `controlWorkerIdentity` refuses missing
identity instead of allowing an empty queue list to activate shared defaults.
Role edits require restart. See `docs/control-worker-role.md` for configured
versus active reporting and the fake-broker/native-acceptance boundary.

**Node Installer**: `install.sh` is a standalone script served at `get.aceteam.ai/citadel` that provisions a fresh Ubuntu machine end-to-end (NVIDIA drivers, Docker, citadel binary, systemd service, vLLM pre-pull). `uninstall.sh` reverses it. The Packer template (`packer/`) bakes the same stack into a qcow2 VM image for Proxmox-based fleet deployment.

### Key Packages

- **`cmd/`**: Cobra command implementations
- **`internal/network/`**: Embedded tsnet wrapper for AceTeam Network connectivity
- **`internal/nexus/`**: HTTP client for Nexus API, SSH key sync, device authentication
- **`internal/platform/`**: Cross-platform utilities (OS detection, package managers, Docker, GPU)
- **`internal/jobs/`**: Job handler implementations (shell, inference, model download, config)
- **`internal/worker/`**: Unified job runner for Redis Streams and Nexus sources
- **`internal/heartbeat/`**: Status publishing (HTTP to AceTeam API, Redis Pub/Sub + Streams)
- **`internal/status/`**: System metrics collection (CPU, memory, GPU, services)
- **`internal/redis/`**: Redis Streams client for job queue
- **`internal/terminal/`**: WebSocket terminal server with PTY management and token caching
- **`internal/ui/`**: Interactive prompts using survey library
- **`internal/capabilities/`**: GPU and engine auto-detection, tag normalization, queue routing resolution
- **`services/`**: Embedded Docker Compose files and service registry

### Network Architecture

Citadel uses embedded tsnet (Tailscale's Go library) to create a secure WireGuard mesh network:
1. Node authenticates using device authorization flow or pre-generated authkey
2. tsnet establishes WireGuard tunnel to Nexus (Headscale coordination server)
3. All traffic between nodes is encrypted end-to-end via WireGuard
4. No external Tailscale installation required - everything is embedded in the binary

**Network State**: Connection state is stored in `~/.citadel-node/network/` and persists across restarts.

**Tailscale/tsnet Interoperability**: Citadel nodes (using embedded tsnet) work alongside regular Tailscale CLI clients on the same Headscale network. Both implement the same Tailscale v2 control protocol:

```
                    Nexus (Headscale)
                   nexus.aceteam.ai
                          │
          ┌───────────────┼───────────────┐
          │               │               │
          ▼               ▼               ▼
    Citadel Node    Tailscale CLI    Other tsnet
    (embedded tsnet) (system-wide)    applications
```

| | Citadel (tsnet) | Tailscale CLI |
|---|---|---|
| Root required | No (userspace networking) | Yes (system VPN) |
| Scope | Per-application | System-wide |
| State directory | `~/.citadel-node/network/` | `/var/lib/tailscale/` |
| Protocol | Tailscale v2 + WireGuard | Tailscale v2 + WireGuard |

Both can coexist on the same machine (separate state directories) and reach each other on the mesh network.

### Machine-wide network mode (`citadel up`, citadel #643)

`citadel login` connects the citadel **process** (userspace tsnet). `citadel up`
puts the **whole machine** on the mesh via a real kernel TUN, so `ssh`, `curl`,
a browser — anything on the box — reaches `100.64.x.x` directly. Root/admin
only, and strictly opt-in.

**Backends** (`internal/network`, all behind the `Backend` interface):

| Mode | Device | Privilege | Dial/Listen |
|---|---|---|---|
| `userspace` | none (gVisor netstack) | none | tsnet netstack |
| `tun` | real `utun` / `/dev/net/tun` / Wintun | root/admin | plain stdlib |
| `attached` | none — rides a running `citadel up` | none | plain stdlib |

**tsnet cannot do TUN, despite appearances.** `tsnet.Server` has a public
`Tun tun.Device` field, but tsnet builds `wgengine.Config{Tun: ...}` with
**neither `Router` nor `DNS`**, so wgengine substitutes `router.NewFake()` and
a no-op DNS configurator: packets cross a real interface while the OS routing
table is never touched and the resolver never configured. There is no hook to
supply them, so `backend_tun.go` assembles the tailscaled-style stack itself
(`tsd.System` → `netmon` → `tstun.New` → `router.New` →
`dns.NewOSConfigurator` → `wgengine` → `netstack` → `ipnlocal.LocalBackend`).

**Two non-obvious requirements in that stack** — omit either and the node
breaks in a way that is hard to trace:
- `netns.SetEnabled(true)`: binds outbound WireGuard packets to the physical
  interface so they do not re-enter the tunnel. tsnet never needs it (always
  netstack, so no tunnel to loop through).
- `dns.CleanUp` + `router.CleanUp` on **every** `Up`, not just teardown. A
  crash or reboot-without-shutdown strands routes and a rewritten resolver that
  restarting would not otherwise undo. tailscaled does the same.

**One machine is one node.** `citadel up` shares the state dir — and therefore
the node identity — with `citadel login`. `SelectBackend` checks for a live
`citadel up` FIRST, so `citadel work` on such a host **attaches** rather than
starting a second WireGuard endpoint on the same node key. Callers need no
changes: they already go through `network.Dial` / `network.Listen` /
`network.GetGlobalPeers`.

Selection deliberately does NOT refuse when another *userspace* citadel is
connected — several processes running tsnet against one state dir (background
`citadel work` + ad-hoc `citadel status`) is long-standing behavior. Only the
new userspace/TUN collision is blocked, in `ConnectMachineWide`.

**Windows needs citadel's own Wintun identity.** `tstun`'s init pins the tunnel
type to `"Tailscale"` AND a static adapter GUID, and Wintun keys on the GUID —
so citadel collided with an installed Tailscale (`0x800700B7`, "file already
exists") regardless of the interface name. `internal/network/tun_windows.go`
overrides both (its init runs after tstun's). The GUID is fixed so restarts
re-attach instead of leaking adapters. Verified on a Windows test machine with
Tailscale running and undisturbed — but note that test (`--check`) installs no
routes, so it proves only that the **adapter** no longer collides. Both
products want to route `100.64.0.0/10`; route-level coexistence is untested.

**`citadel up --check`** creates the interface and immediately removes it
without starting the engine, installing routes, or touching DNS. It is the safe
way to answer "will machine-wide mode work here?" — including on a box already
running other VPN software — and the right thing to run under a remote exec
that might be killed, since `citadel up` itself runs in the foreground until
interrupted and a SIGKILL skips teardown.

**Two imports that are load-bearing and invisible to the compiler.**
`internal/network/backend_tun.go` blank-imports
`tailscale.com/wgengine/router/osrouter` — `router.New` dispatches through a
feature hook that ONLY that import populates, so without it machine-wide mode
fails at runtime on EVERY platform with `unsupported OS "..."`. Do not
"simplify" it to tailscaled's `feature/condregister`: that umbrella links the
AWS SSM client and 76 aws/smithy packages into citadel. Separately, the Windows
init calls `com.StartRuntime` because osrouter's `setPrivateNetwork` assumes
COM is already initialized process-wide (tailscaled does it in its own init);
without it the adapter is silently left in the Public firewall profile.

Design doc: [docs/machine-wide-tun.md](docs/machine-wide-tun.md).

### Provisioning Flow (`citadel init`)

By default, `citadel init` only joins the network (no sudo required). Use `--provision` for full system provisioning.

```bash
citadel init                    # Default: network-only (no sudo)
sudo citadel init --provision   # Full provisioning (requires sudo)
```

**Default Mode (network-only):**
1. Prompts for device authorization or accepts `--authkey`
2. Connects to AceTeam Network using embedded tsnet
3. Services can be configured later via AceTeam web management page

**Full Provisioning Mode (`--provision`):**
1. **Network Choice**: Checks if already connected to AceTeam Network, prompts for device authorization/authkey/skip
2. **Service Selection**: Interactive prompt or `--service` flag to choose inference engine
3. **Node Naming**: Prompts for node name or uses `--node-name` flag
4. **System Provisioning**: Smart installation of dependencies (skips already-installed packages):
   - Installs core dependencies (curl, gpg, ca-certificates) only if missing
   - Installs Docker (using official Docker install script if needed)
   - Configures user permissions for Docker access
   - Installs NVIDIA Container Toolkit (silently skips on non-GPU systems)
   - Configures Docker daemon for NVIDIA runtime

   **Note**: Package manager operations include retry logic for apt lock conflicts.
   **Note**: No external Tailscale installation is needed - network is handled by embedded tsnet.

5. **Config Generation**: Creates `~/citadel-node/` directory with:
   - `citadel.yaml` manifest
   - `services/*.yml` Docker Compose files
6. **Network Connection**: Connects to AceTeam Network using tsnet if authkey provided
7. **Service Startup**: Runs `citadel run` to start configured services

Use `--verbose` flag to see detailed output during provisioning.

### Agent Loop (Nexus HTTP Polling)

The agent (`citadel up` or `citadel agent`) runs continuously:
1. Polls Nexus `/api/v1/jobs/next` every 5 seconds
2. Receives job with `{id, type, payload}` structure
3. Dispatches to registered handler based on job type
4. Executes handler and captures output
5. Reports status back to Nexus with `{status: "SUCCESS"|"FAILURE", output: "..."}`

Job handlers registered in `cmd/agent.go:init()` map job types to handler implementations.

### Hosted agent turn callbacks (citadel-cli#1212)

`internal/jobs/instance_message_handler.go` owns the node-side `INSTANCE_MESSAGE`
delivery to `/hooks/agent`. It requires a canonical UUID `turnToken` from the
platform and passes it unchanged alongside the message. The Claude Code and
Hermes runtime wrappers keep that token as a per-turn argument through their
background thread and include it in both success and error `/reply` bodies. A
turn without a valid UUID token is rejected before execution or callback. All
AceTeam BYOC job and non-node kickoff producers must send a UUID token before
this stricter contract can roll out. Do not derive a callback token
from instance identity or retain it as mutable instance-level state: retries
of one instance can finish out of order. The exact token and credentials must
not appear in diagnostics. `tests/test_hosted_turn_token.py` and
`internal/jobs/instance_message_handler_test.go` pin this contract.

### Worker Mode (Redis Streams) - High-Performance Private Cloud

`worker.TmuxSessionHandler` owns `TMUX_SESSION`. Like `LANE_OPERATION`, it
runs only from this node's exact per-node stream with a matching payload node
id, checked before the shell gate. `ensure`/`create` (and any other action)
then pass `jobs.ShellGateReason` with the shared passcode throttle; `list` and
`has` need only the stream and the live Shell permission. It is advertised only
while Shell is on, is wired in `buildNodeJobHandlers`, and is not on the
diagnostic Nexus path or the setup-posture allowlist. `jobs.TmuxSessionHandler`
still owns name and lease validation.

`worker.LaneOperationHandler` serves aceteam's `lane_capture` and `lane_send`
(`LANE_OPERATION`, #1659). It accepts only this node's exact per-node stream and
payload node id. Those checks run before the SHELL_COMMAND shell gate and shared
passcode throttle, so a misrouted job never counts as a wrong passcode. It is
advertised only while tmux accepts `-N`, the gates are wired and shell is on.
`laneop.Service.Send` owns once-per-offer submission. The `laneop.Ledger` record
is written before any paste, and a redelivered offer replays it without calling
tmux. The message reaches tmux only on stdin, through a bracketed paste. Enter
is pressed only when `laneop.ReadScreen` shows an empty, framed input box before
the paste and exactly the message after it. Unrecognized screens refuse.
A message holding LF refuses (`multiline_unsupported`) before any tmux call,
because tmux adds the paste markers only when the pane asked for them;
`draftHolds` accepts a collapsed-paste placeholder only when its line count
matches, and a key press seen after Enter makes the outcome unknown.
`Service.capture` scrubs history lines above the screen too
(`scrubVisible`), so a secret wrapped across the top edge cannot escape.
A send refusal is a successful result with `status: rejected`, because the
server reads send status only from an end event. `jobprivacy.Retained` drops
the message and the bind ticket from every retained rendering. The recognizer
fixtures are synthetic, so acceptance against a live harness happens after
merge. `laneop.AttestedPlatform` decides whether the node advertises
LANE_OPERATION at all (Linux only); capture and send also require the
node-attested tmux server and harness identity, which
`laneop.NewBoundProcessRechecker` re-reads before capture and around every
send mutation.

`laneop.Service.sendRefusal` owns which bound harness a send may reach (#2323): the kind comes from
`Service.HarnessKind` (`laneop.NewHarnessKindResolver`, the node's own process table, never the payload), and
only `sendableHarnesses` kinds proceed. Qwen and opencode refuse `harness_send_unsupported` and a process the node cannot
positively identify refuses `harness_unverified`. The first check runs after the pane and identity checks and
before preflight and the ledger `Reserve`, so it writes no record; the recheck before the paste is recorded.
Capture is unaffected. `kindResolver` keeps a record per process incarnation (executable and script inode,
persisted next to the ledger) and re-pins the installs on a miss, so a harness that updates itself keeps
sending. See `docs/lane-binding.md`.

Local lane binding (#2191): `laneop.ServeBindTickets` owns the private
same-user socket, `newBindProver` (via `NewBindProver`) owns the process, pane
and label proof, and `laneop.BindTickets.Consume` owns single use plus the
consume-time recheck. The peer pidfd (`peerHold`) is the only thing tying a
process ID to the connection, so a kernel without it refuses; do not add a
fallback. Verify (`worker.LaneOperationHandler`) is exempt from the passcode but
follows the live shell permission, before and after the ticket is consumed. The
real-path tests in `internal/laneop/bind_real_linux_test.go` fail rather than
skip when `CI` is set. The label is only as trustworthy as the pane root's
environment, so same-user processes are outside the threat model; see
`docs/lane-binding.md`. Whether anything writes `mcp:lane:binding` is decided
by the platform side, not by this repo.

`laneop.harnessExecutables` owns which harnesses a lane binding can name (Codex,
Claude Code, Qwen Code, #2309, and opencode) and the executable names pinned for each;
`supportedHarness` gates `VerifyBinding` and `BindTickets.Issue`, and
`pinnedTargets` builds the pins for `NewBindProver` and `NewHarnessVerifier`.
Qwen Code is `qwen` (its pinned executable is the registry binary,
`TestHarnessKindsMatchRegistry`) and goes through the same pinned-inode check as
the others; the bound-process recheck is harness-agnostic. The platform's lane
vocabulary does not name `qwen` or `opencode` yet. opencode is `opencode` (registry
binary, `TestOpencodeExecutableMatchesRegistry`), as either the native executable or a
node launcher script, both through the same pinned-inode check, and is not in
`sendableHarnesses`. `ReadScreen` has no live Qwen or opencode fixtures:
only that unrecognized screens refuse and type nothing is pinned, and send
acceptance against a live Qwen Code is pending; see `docs/lane-binding.md`.

`laneinventory.piThread` owns which pi session a lane is bound to: only a full
lowercase UUID given as the separate argument after `--session` or `--session-id`,
and nothing for `--fork`, `--continue`, `--resume`, `--no-session`, `--session-dir`,
`--agent-dir` anywhere in the line (pi strips it before parsing), a leading bare word
(a subcommand or a message), an id prefix, a path or a custom id. `sessionIDArg`
exempts that id from the argv scrub only when the detected harness is pi and only in
the separate form. `sessiontranscript.piCandidates`
finds the file by exact name (`<timestamp>_<id>.jsonl`) under the one allowed
sessions directory, in bounded name listings, and `piAdapter` maps schema version 3.
pi sets its own process title, which on Linux under Node can leave
`/proc/<pid>/cmdline` as just `pi`, so a live pi lane may have a harness and no
session; `laneop.harnessExecutables` does not list pi, so a remote
`SESSION_TRANSCRIPT_READ` cannot bind a pi lane yet. Source verification and
these limits: `docs/pi-session-store.md`. Nothing here was verified against a
live pi run.

`worker.SessionTranscriptReadHandler` owns `SESSION_TRANSCRIPT_READ`: a bounded
page of a bound lane's Claude Code, Codex, Qwen Code, opencode or pi conversation (`sessiontranscript.qwenAdapter`, `sessiontranscript.opencodeAdapter`, `sessiontranscript.piAdapter`, `docs/session-transcript-reader.md`). It takes the same exact
per-node stream, payload node id, live shell permission with passcode and
`laneop.Service.VerifyBound` fence (before and after the read) as `LANE_OPERATION`
capture. The harness and session id come from `cmd.newTranscriptResolver`'s
observation of the pane, so a payload key naming a path or session is refused.
The answer is only the terminal event: it is never retained or logged, and the
request's cursor and passcode are dropped from retained copies. Acknowledgment
deletes the request entry in direct Redis (the `acknowledgeFileFetch` script);
API mode can only acknowledge through the proxy. `laneinventory` adds a bounded
`transcript` summary per lane through `Deps.Transcript`. See
`docs/session-transcript-reader.md`. Tests: `internal/worker/session_transcript_read*_test.go`,
`internal/laneinventory/transcript_test.go`.

`sessiontranscript.OpenAntigravity` owns the Antigravity reader's one allowed path per
binding (`allowedRel`: `.local/state/antigravity/conversations/<conversation id>.db`, nothing
else in the state directory), opens it read only (`mode=ro` and `query_only`), and pages by
an `a1.<time_created>.<row id>.<check>` cursor (`antigravity_db.go`,
`reader_antigravity.go`). The OAuth token, history file, artifacts and the database's
sidecars never match, and the opener never lists the directory or follows a link at the
bound path. `antigravityAdapter` maps the synthetic conversation shape and reports
`degraded` for another version or shape. No real Antigravity database was read; lane
binding and presence are still separate work.

`sessiontranscript.OpenOpencode` owns the opencode reader's one allowed path (`allowedRel`:
the default data directory's `opencode.db`, nothing beside it) and opens it read only
(`mode=ro` and `query_only`, two independent pins; `TestOpencodeReaderCannotWrite`,
`TestOpencodeReadLeavesTheDatabaseByteIdentical`). `OpenReader` is the one opener for every
harness; the opencode `Reader` (`NewDBReader`) pages by a row cursor, queried by keyset on an
index (`messageQuery`, `messageQueryV2`, `TestOpencodeQueriesUseTheIndexes`,
`TestOpencodeV2QueriesUseTheIndexes`). `OpencodeDB.probe` owns which table layout a session is
read through (`session_v2` first, then the 1.x tables; a layout it does not know degrades), and
`opencodeAdapterFor` picks the adapter and its version tag from that. The 2.x layout orders and
cursors on `seq` (unique per session, so no tiebreak), not on `time_created` or the message id
(`docs/session-transcript-reader.md`). The session is selected by the `--session`/`-s` id on
the harness argv (`laneinventory.Detect`) and never by a scan or by recency; an opencode id
is case sensitive, so every stage folds ids through `laneinventory.NormalizeThreadID`. A
newest message that is still being written is held back by `opencodeHeld` (1.x) and, for 2.x,
by `opencodeV2Unfinished` plus `OpencodeDB.laterTurn`. The mappings follow opencode v1.19.6
(`opencodeSchemaSource`) and v2.4.5 (`opencodeSchemaSourceV2`); another layout reports `degraded`.

`laneinventory.Collector` owns the read-only #1699 metadata projection and its
bounded redaction. `worker.LaneInventoryHandler` requires the exact configured
own-node stream; paired platform key-bound session-read admission is #14139,
not something pane/process metadata can prove. The CLI and worker share
`laneinventory.Encode`; native acceptance and limits are in
`docs/lane-inventory.md`. Do not run native inventory to test fixture source.

`lanerun.Run` owns `citadel lane run` (#2205): one task, one harness, one run, as
a quarantined lane. `lanerun.ParseProfiles` owns the per-repo lane profile
(class `quarantined`, its own file read through `harnessdriver.ReadPrivateLeaf`,
not harness.yaml, whose parser stays unchanged). It refuses unknown keys, soft
limits, free-text commands, an unknown toolchain id and any harness whose
registry gateway status is not `supported` (`gateway_wire_unsupported`, rechecked
by `lanerun.CheckRenderable` at run time), and `Profile.Digest` (written into
every run.json) covers the toolchain row. `lanerun.toolchainTable` owns the
closed setup, test template and target rule rows; this package does not execute
them (#2206 does). `lanerun.Render` builds the child from the registry entry
alone: env names come from its bindings, argv is `harnessregistry.TransportArgs`,
the closed flag switches, `lanerun.approvalArgs` and one fixed prompt, and the
task text goes in a file in the checkout, never argv. `approvalArgs` gets its first
row with the live verification that first marks an entry supported (until then
`TestRenderRefusesWithoutAVerifiedApprovalRow` pins the refusal), and a
template-bound entry is refused until a renderer exists.
`lanerun.prepareWorkspace` leaves history up to the base only. `workspace.diff`
owns the patch boundary: after the kill sweep it creates a fresh directory
(repository without templates, index, empty home, and a copy of the checkout made
by `snapshotTree` through `os.Root`) and runs git there with the attributes read
from the empty tree, so nothing the contained harness tree could write except
plain file contents reaches a git the runner starts. That holds only while no
same-user process survived the kill (one started through a user service or
multiplexer can write into the fresh directory), which is what #2207's separate
uid fixes. `treeProcess.Kill` (Linux only; other
platforms refuse) kills by process tree under child-subreaper, so a setsid or
double-forked descendant dies too; it does not reach a process started by a
service outside the tree, and it kills every descendant that was not already a
child when the harness started, so it is for a dedicated process. Until the
identity separation of #2207 the harness runs as the runner's own user and can
reach the node's credentials, the profile file, the bundle past the base and
earlier outboxes; an outbox directory is not an authority until then (see
`docs/lane-run.md`). `lanerun.Classify` owns the outcome order (runner exit and
timers, registry signals, gateway receipts, then the gate); content with no
gateway receipt is not publishable. `lanerun.EvaluateGate` covers added lines
and REPORT.md. The seams other slices fill are `lanerun.Gateway` (sealed key
store and forwarder, #2207; the production `UnwiredGateway` fails closed as a
credential outcome), `lanerun.EgressLock` (#2208; told the harness uid) and
`lanerun.IdentityCheck` (#2207); a private repo profile refuses without a proven
lock and a wired identity check.
`lanerun.ForwarderGateway` (#2207) is the real `Gateway`: `lanegateway.SealedKeys`
reads the lane key the enrollment flow sealed (`laneenroll.FileStore`, the
`nodevault.OpenKeyCompartment` pattern; `FileStore.StatePaths` names what must be
out of the harness's reach), and `lanegateway.Forwarder` is the per-run listener
that holds it (loopback, or a lane container's per-run bridge gateway address
through `Config.Listen`). `Forwarder.ServeHTTP` owns the order of its gates:
per-run stand-in credential first (constant time, accepted in `Authorization` or
`x-api-key`, and it is also what `Endpoint.HarnessKey` hands the harness), then the
two exact POST routes and the local-only `GET /v1/models`, then the body, then the model through `modelpin.Requested`
(shared with `meshclient.NewPinnedHandler`); the upstream request is built fresh
from an allowlist, so no caller credential, cookie or forwarding header crosses,
redirects are never followed, and the stream is flushed through. Every upstream
request carries the run's trace id in `lanegateway.TraceHeader` (`Config.TraceID`,
defaulting to the run id) for cost attribution, and a receipt records that value
with the pinned model and status. A refused request
is never a receipt. `lanegateway.Check` owns the identity rule (harness uid is
not root, is none of this process's real, effective or saved uid, owns no store
path or ancestor, and cannot traverse to and read any entry of it by uid/gid/mode;
ACLs and MAC are not evaluated), and `ForwarderGateway.Open` runs it before it
reads the key, for public and private profiles alike. `Run` still passes the
launcher's uid (the runner's own) to the egress check, and `cmd.liveLaneForwarder`
tells the identity rule the same uid, so on a real host `lane run --gateway-url`
refuses until a launcher can start the harness under another uid (the remaining
#2207 work); a real second-user test needs that launcher and a CI that can create users. The worktree cap covers the whole per-run
directory. `lanerun.SweepStaleRuns` (#2246) runs before each run directory is
created: it removes a `lane-run-*` directory only when this user owns it, it
carries a `owner` marker (pid and kernel start time, written with the directory),
and that process is gone (no such pid, a reused pid, or a zombie), and it never
signals anything; the report goes to the operator through `Deps.ReportSweep` and
never into a record. A directory without a marker, or a `lane-diff-*` directory,
is not swept. Memory and process-count caps are not in the schema until they can be
enforced. See `docs/lane-run.md`.

`meetingcapacity.Capacity` owns the inactive #1505 meeting-intake custody
model: one shared reservation, exact incarnation/job binding, uncertain-read
quarantine and post-executor-exit resource confirmation. It has no wire or
native adapters, and no current JobSource invokes it. Its fake intake proofs
do not establish API/Redis/WS pre-claim admission or authorize activation.
aceteam-ai/aceteam#12916 blocks the paired routing, old-reader exclusion and
credit contract before transport wiring; the internal types are not wire fields.

`jobs.NewMemoryGitHandler` owns the inactive memory-git construction contract:
live permission, strict passcode State and the actual shared node throttle are
required; legacy callbacks and zero-value construction cannot enable it.
`ShellGateReason` still owns runtime refusal precedence. The partial #1436
activation gates remain in `internal/memorygit/doc.go`; no registry or
capability advertises this source.

`redisapi.RateLimitError` owns bounded ordinary error/fmt/diagnostic-JSON
projections without changing original typed metadata or `Wait`. Peer `Body`,
`Message` and `Window` are explicit-access fields, not diagnostic arguments.
The actual retry-loop fixtures pin omission of separately supplied raw window
strings; see `docs/media-input-freezer.md` for the projection and its limits.

The worker (`citadel worker`) is the high-performance job queue mode designed for AceTeam's private GPU cloud infrastructure. Written in Go for maximum concurrency and throughput, it routes inference requests to private vLLM/Ollama/llama.cpp clusters.

**Why Go?** The Citadel worker is intentionally written in Go (not Python) for:
- High concurrency via goroutines (thousands of concurrent jobs)
- Low memory overhead per connection
- Fast startup and minimal latency
- Designed for high-throughput GPU cluster routing

**Architecture: Python Worker vs Citadel Worker**
```
                         Redis Streams
                              │
          ┌───────────────────┴───────────────────┐
          │                                       │
          ▼                                       ▼
┌─────────────────────┐               ┌─────────────────────┐
│   Python Worker     │               │   Citadel Worker    │
│   (lightweight)     │               │   (high-perf Go)    │
│                     │               │                     │
│   → OpenAI API      │               │   → Private vLLM    │
│   → Anthropic API   │               │   → Private Ollama  │
│   → Google API      │               │   → GPU clusters    │
└─────────────────────┘               └─────────────────────┘
      Superscalers                     AceTeam Private Cloud
```

- **Python Worker**: Lightweight proxy for external API calls (OpenAI, Anthropic, etc.)
- **Citadel Worker**: High-performance router for AceTeam's private GPU infrastructure

```bash
# Start worker after 'citadel init' (recommended - uses API mode)
citadel work

# For development/debugging with direct Redis (hidden flag)
citadel work --debug-redis-url=redis://localhost:6379
```

**Worker Architecture:**
1. After `citadel init`, uses the secure Redis API proxy (API mode)
2. Fetches worker config (queue, org) from AceTeam API
3. Consumes jobs via XREADGROUP through the HTTP proxy
4. Routes jobs to private GPU cluster endpoints
5. Streams responses back via Pub/Sub (`stream:v1:{jobId}`)
6. ACKs messages on success, moves to DLQ on repeated failure

**Supported Job Types:**
- `llm_inference` - Routes to private vLLM, Ollama, or llama.cpp clusters

**Job Handler Pattern (Worker):**
```go
type WorkerJobHandler interface {
    Execute(ctx context.Context, client *redis.Client, job *redis.Job) error
    CanHandle(jobType string) bool
}
```

**Worker Features:**
| Feature | Description |
|---------|-------------|
| Job source | Redis Streams |
| Streaming | Redis Pub/Sub |
| Retry handling | Consumer groups + DLQ |
| Scaling | Horizontal via consumer groups |
| Default endpoint | redis.aceteam.ai (AceTeam private cloud) |

### Direct-Redis redelivery: XREADGROUP alone never retries anything (citadel #871, #998, #999)

`RedisSource.Nack` (`internal/worker/redis_source.go`) deliberately doesn't
ACK, with a comment that reads "let it retry" -- but `XREADGROUP`'s `>` ID
hands each message to the consumer group exactly ONCE and never again, not
even back to the SAME consumer that originally read it (verified against
miniredis, a Redis-protocol reimplementation:
`internal/redis`'s `TestXReadGroupNeverRedeliversAlreadyDeliveredMessage`).
`ReadJobBlock`/`ReadJobMultiBlock` only ever read with `>`. So before #871,
nothing in this codebase ever redelivered a Nacked message -- it just sat in
the consumer group's pending-entries list (PEL) forever. Combined with issue
#826's `willRetry` (which suppresses the terminal `error` stream event
whenever it believes a retry is coming), a truly-failed or
transient-fail-then-abandoned job in direct-Redis mode produced ZERO
terminal stream events, permanently.

A disabled Files permission is different from a transient handler failure.
`jobs.ErrFilesDisabled` survives the legacy handler adapter;
`Runner.executeJob` publishes it immediately and calls `source.Fail` (failed
status plus ACK), even when the delivery metadata permits another attempt.
`TestRunnerFilesDisabledPublishesTerminalErrorWithoutRetry` pins this boundary.
The handler checks the live Files policy, but a refused job is terminal. After
enabling Files, the caller submits a new upload.

A gate refusal returned as a `*jobs.ShellRefusal` is terminal on the first
delivery too (one error event, then Fail with the reason): SHELL_COMMAND, the
desktop handlers, and WORKFLOW_RUN when its Shell gate refuses at submit. A
Shell node refused mid-run fails the workflow as an ordinary failure.

**A SHELL_COMMAND runs only inside a containment that holds every process it
starts.** `jobs.openShellContainment` decides, per platform: a child cgroup of the
worker's own on Linux, a kill-on-close job object on Windows, always an error
elsewhere, so macOS refuses shell. `ShellCommandHandler.Execute` asks after the
gate passes and refuses with `ReasonContainmentUnavailable` rather than run
uncontained; do not add a process-group fallback, because a child leaves its group
with `setsid`. The containment is killed on a revoke, a deadline or a cancellation,
and when the command ends, so a background child does not outlive its job.
A long-lived process belongs in a service or a `TMUX_SESSION`. A non-root worker in
a system unit needs `Delegate=` (`service.generateSystemUnit`) to create the child.
Not contained: work the command asks another service to start (Docker, cron, an
already running tmux server), and a command that writes its own pid into another
cgroup the same account owns. The workflow Shell node does not use this; see
`docs/workflow-cancellation.md`. `TestShellContainment_NothingSurvivesTheJob` pins
the kill, and CI runs it as root because the runner's cgroup is not delegated.

Files/Desktop permission refusals retain static tool names and enable/confirm
hints, including the direct `FILE_WRITE_BYTES` classifier. `MEETING_JOIN` and
`HUDDLE_JOIN` share one live meeting gate for dispatch and refusal; re-enabling
joins does not rebuild handlers or remove exact-attempt huddle teardown.

`workflow.Executor.Cancel` owns per-run context cancellation; a cancelled
status records the request, not proof that a Shell process or callback exited.
`Execution.Done` supplies executor/slot completion, which the workflow handler
waits for before returning. That is not runner-level fencing:
`worker.Runner.executeWithDeadline` can return before a normal-lane workflow
handler exits. `workflowShellCombinedOutput` owns Linux/macOS cancellation
through the full Wait and output drain; its numeric process-group signal is
not identity-pinned containment. See `docs/workflow-cancellation.md` for the
PID/group reuse, escaped-descendant and custody boundaries. Native Windows
process-tree containment is not implied.

The five desktop handlers (FILE_SCREENSHOT, VNC_SCREENSHOT, VNC_TYPE, VNC_KEYS,
VNC_ACTIONS) honor the node passcode like SHELL_COMMAND, through
`jobs.DesktopGateReason` in `newDesktopLegacyHandlerAdapter`, after the live
desktop permission check. Unlike the shell gate, a node with no passcode set
runs desktop jobs unchanged, so a false "no passcode" would open the gate. The
gate therefore takes one `jobs.PasscodeState` read per job from
`cmd.nodePasscodeState` (the SHELL_COMMAND and workflow Shell gates use the same
state through `ShellGate.State`, so an unreadable state is `passcode_unavailable`
there too, not `passcode_not_set`), which uses `config.LoadPermissionsStrict` and
`nodevault.Vault.Configured`: an unreadable or unparseable permissions file, or
a vault that cannot be stat'ed, refuses with `passcode_unavailable` instead of
reading as unset. `config.SavePermissions` replaces the file atomically for the
same reason, keeping the existing file's owner (`keepOwner`) so a save by root
does not lock the worker out; it refuses when the owning user cannot be kept
and tolerates a group it cannot set. The payload `passcode` key never reaches a desktop handler, and
`jobprivacy.Payload`/`Text` plus the `Job` JSON and fmt renderings in
`internal/worker`, `internal/redis` and `internal/redisapi` drop it, and the
COBROWSE_SESSION profile `pin` (`jobprivacy.PINKey`), for every job type, so
neither is ever written to a dead-letter entry or a log.
`internal/worker/desktop_gate_test.go`, `cmd/passcode_state_test.go` and
`internal/redis/passcode_privacy_test.go` pin this.

`jobs.PasscodeThrottle` limits wrong passcodes across those surfaces: one
process-wide instance (`cmd.nodePasscodeThrottle`) is shared by SHELL_COMMAND,
the WORKFLOW_RUN Shell gate and the desktop gate, so failures on one count for
all. After `DefaultPasscodeMaxFailures` within the window, every passcode-gated
job is refused with `passcode_throttled` for the cooldown without checking the
passcode. Only a non-empty wrong passcode counts (an absent one is a caller
without a credential, not a guess); a correct passcode does not clear earlier
failures, which expire only with time; and a check reserves a slot under the
throttle's lock but runs outside it (so a KDF or disk read never holds the
lock), with recent failures plus checks in flight never exceeding the limit. It is in memory, so a worker
restart resets it. A vault or permissions error that is not a wrong PIN or a
lockout is `passcode_unavailable` and is not counted. A master-PIN vault
lockout is a separate reason, `passcode_locked`: `cmd.vaultPasscodeVerdict`
maps `nodevault.IsLockedOut` to `jobs.PasscodeLockedOut`, so a correct
passcode presented during a vault lockout is never reported as
`passcode_invalid`, and a lockout refusal does not count toward the throttle.
Only node passcodes presented in job payloads are throttled; the gateway's HTTP
passcode checks are not.

`Client.ReclaimStalePendingOnQueue` (`internal/redis/client.go`) is the fix:
a reclaim tried on every poll (`RedisSource.nextSingle`/`nextMulti`) before
the normal blocking read. A successful claim increments the Redis-native
delivery count -- including a self-claim back to the consumer that already
owned it (verified against miniredis: `internal/redis`'s
`TestReclaimStalePendingOnQueue`) -- so the existing DLQ cutoff and
`willRetry`'s retry signal both keep working unmodified; this only supplies
the missing "does redelivery actually happen" half.

**The reclaim floor is resolved dynamically from the operator-tunable
watchdog, not a hardcoded constant (citadel-cli#998 review fix).** The
straightforward first cut hardcoded `Client.StalePendingReclaimMinIdle` to
4h, matching `WORKER_JOB_TIMEOUT_LONG_SECONDS`'s *default* -- but that
default is itself operator-tunable, and reclaim-eligibility (counted from
DELIVERY time) can precede the watchdog's own deadline (counted from
EXECUTION-START time, a gap `citadel-cli#908`'s claim/execute split
introduced) even at matched values. So an operator who raises
`WORKER_JOB_TIMEOUT_LONG_SECONDS` above the hardcoded 4h would make a
HEALTHY, still-executing `MEETING_JOIN`/`COBROWSE` deterministically
reclaim-eligible before its own watchdog ever fires -- stealing and
re-dispatching a live job, not just a dead one.

`internal/redis` is a leaf package and must not import `internal/worker`
(the same constraint as the `ConfigDir()`/leaf-package notes elsewhere in
this file), so it cannot resolve `WORKER_JOB_TIMEOUT_LONG_SECONDS` itself.
`internal/worker.ResolveStalePendingReclaimFloor()` (`deadline.go`) does
that resolution on the worker side -- reusing the same
`envTimeoutSeconds(jobTimeoutLongEnvVar, ...)` `resolveJobTimeout` already
uses -- and adds `ReclaimFloorMargin` (default 10min, covering the
claim-gap above) so the floor is STRICTLY GREATER than the resolved
watchdog ceiling, never merely equal to it. `RedisSource.Connect` threads
the result across the package boundary via
`Client.SetStalePendingReclaimMinIdle`, a plain `time.Duration` setter --
the clean seam the leaf-package constraint requires. When the long-tier
watchdog itself is unbounded (`WORKER_JOB_TIMEOUT_LONG_SECONDS=0`), no
finite floor can be proven safe against it, so this falls back to
`StalePendingReclaimFloorFallback` (4h, deliberately kept in sync with
`internal/redis`'s own construction-time default by
`TestStalePendingReclaimFloorFallbackMatchesRedisDefault`).
MEETING_JOIN has its own finite #1505 budget instead of the long tier, so the
resolved floor is also never below `meetingReclaimFloor` (the largest valid
meeting STUCK point plus the margin; `TestResolveStalePendingReclaimFloor`
pins it). A redelivered MEETING_JOIN (delivery count above 1) is refused
terminally rather than rejoined. In API mode the same guard reads the
proxy's optional message-level `deliveryCount` (`redisapi.deliveryAttempts`
owns its parsing; `APISource.convertJob` maps it to `Metadata.Attempts`, never
`MaxAttempts`). Absent or malformed reads as unknown and fails open, so the
guard does nothing until the proxy sends the field (#1525,
`TestAPIModeMeetingRedeliveryGuard`). Consequence: a crashed node's pending jobs
now wait roughly 10.5h, not 4h10m, before a self-claim.

With this in place: every job type with a BOUNDED per-job watchdog is
always ACKed out of the PEL by its own watchdog abandon (routes to
`source.Fail`) before it can become eligible for reclaim here, under the
resolved (env-aware) floor with its margin -- this is NOT an absolute
guarantee independent of configuration, it is a guarantee that holds for
any watchdog value because the floor is derived from that same value.

**Gap (1) (cross-consumer steal under horizontal scaling) is now closed for
the provable case (citadel-cli#999).** Before #999, `ReclaimStalePendingOnQueue`
called a blanket `XAUTOCLAIM`: it only moves PEL *ownership* in Redis, and
does nothing to stop whichever process is still actually running the
handler it already pulled into memory -- if more than one `citadel work`
process shares a consumer group (horizontal scaling) and a job legitimately
ran past the resolved floor, a DIFFERENT process could reclaim and
re-dispatch it while the original was still executing.

The fix: `ReclaimStalePendingOnQueue` no longer claims unconditionally. It
first lists stale candidates via `XPENDING` (no claim, no side effect), then
claims a candidate via a targeted `XCLAIM` only when ONE of two things is
true -- (a) the candidate is SELF-owned (`Consumer == c.workerID`), claimed
exactly as before with no extra check, since a self-claim can never cause
cross-process double-execution and #871/#998's whole point (a Nacked
message from THIS SAME process eventually retrying) depends on this path
staying unconditional; or (b) the candidate is CROSS-owned (a different
consumer name) AND that consumer is independently confirmed dead via
`consumerLiveness` (real `XINFO CONSUMERS` by default, `Idle` at least
`consumerDeadAfter`). `consumerDeadAfter` defaults (at `Client` construction)
to a value sized off `BlockMs` -- enough to absorb ordinary poll jitter --
but that alone is NOT safe: a live process also stops polling entirely
while the fetch loop is blocked on a job's own execution -- either dispatched
INLINE (`maxConcurrency<=1`) or synchronously acquiring a FULL semaphore pool
slot (`maxConcurrency>1`, `runner.go`'s `sem <- struct{}{}`) -- for any job
type that is none of long-session, `needsSerializedLane` (the unbounded-lane
superset), or GPU-bound-with-a-tracker, all three of which always dispatch
onto their own lane/goroutine instead (see the Node execution model /
always-async-lane sections below). `internal/worker.ResolveConsumerDeadAfter`
(mirroring `ResolveStalePendingReclaimFloor`'s shape exactly) resolves the
REAL production value: strictly greater than the resolved DEFAULT-tier
watchdog (`WORKER_JOB_TIMEOUT_SECONDS`) by `ConsumerDeadAfterMargin`, since
that ceiling bounds the longest such a job can legitimately block polling
either way -- `RedisSource.Connect` threads it across the leaf-package
boundary via `SetConsumerDeadAfter`, the identical pattern
`SetStalePendingReclaimMinIdle` already uses. (A payload `timeout_ms` above
that env ceiling -- #552's opt-in per-job budget -- can still exceed this
threshold, the same pre-existing floor-vs-explicit-budget shape #998 already
accepts for the message-idle floor; not new here.) With this, "still
polling, or blocked on a job no longer than its own watchdog allows" cleanly
distinguishes "the owning process crashed" from "the owning process is fine
and just slow" -- no per-job signal needed. A liveness lookup that fails, or
a consumer simply absent from
`XINFO CONSUMERS`, fails OPEN (never claimed): `ConsumerLivenessFunc`'s
contract is "only a name present with `true` may ever be claimed from."
`SetConsumerLivenessChecker` is the injectable seam tests use, because
miniredis only updates a consumer's `idle`/`inactive` XINFO timestamps from
an explicit `XCLAIM`, not from `XREADGROUP` -- unlike real Redis, where any
interaction (including a plain poll) refreshes it -- so the cross-consumer
decision logic is tested against a fake, not miniredis's incomplete
semantics; a separate test exercises the real default checker's XINFO
CONSUMERS wiring directly, driven via XCLAIM (the one interaction miniredis
does track).

**Gap (2) (a healthy UNBOUNDED job that outlives the reclaim cycle is
reported DEAD) is narrowed but not closed, and remains a deliberate,
accepted gap.** A job type with NO watchdog (model pulls, `SERVICE_START`,
builds -- `unboundedJobTypes`) that legitimately runs past the resolved
floor on the SAME process it started on is still a self-owned candidate, so
#999's fix does not change its self-claim eligibility: it is still reclaimed
by its own still-alive process, and if it keeps running past roughly
`(MaxAttempts-1) x floor` (~21h at today's defaults: `MaxAttempts` 3, floor
~10h30m) the DLQ cutoff in `nextSingle`/`nextMulti` still fires: `MoveToDLQ`
+ `Ack`. That is NOT merely "re-dispatched" -- the message is permanently
removed from the PEL and reported as a dead/failed job to the DLQ consumer,
even though the original execution may still be legitimately in progress.
A dedicated per-job-type opt-out for this case (see citadel-cli#999) remains
a separate, not-yet-built follow-up.

**API mode has no equivalent, and this fix does not add one (issue #865,
stays open).** The AceTeam Redis API proxy `APISource` uses exposes no
per-message delivery count to the node at all -- `job.Metadata.MaxAttempts`
is `0` for every API-mode job, which routes `willRetry` through its own
"no signal, don't guess" fallback (always publish, matching pre-#826
behavior) rather than through the reclaim path above. Fixing that is
cross-repo proxy work and is out of scope here.

### Redis Status Publishing

The worker supports real-time status publishing to Redis for live dashboard updates and reliable status processing.

**Key Packages:**
- **`internal/heartbeat/redis.go`**: Redis status publisher
- **`internal/jobs/config_handler.go`**: Device configuration job handler

**Architecture:**
```
Citadel Node                                Redis
┌─────────────┐    PUBLISH node:status:X   ┌─────────────┐
│   Redis     │ ────────────────────────▶  │  Pub/Sub    │ → Real-time UI
│  Publisher  │                            └─────────────┘
│   (30s)     │    XADD node:status:stream ┌─────────────┐
│             │ ────────────────────────▶  │  Streams    │ → Python Worker
└─────────────┘                            └─────────────┘
```

**Usage:**
```bash
# Status publishing is enabled by default
citadel work

# With device code for config lookup (from device auth flow)
CITADEL_DEVICE_CODE=abc123 citadel work

# Disable status publishing if needed
citadel work --redis-status=false
```

**Redis Keys:**
| Key Pattern | Type | Purpose |
|-------------|------|---------|
| `node:status:{nodeId}` | Pub/Sub | Real-time status updates for UI |
| `node:status:stream` | Stream | Reliable status processing by Python worker |
| `jobs:v1:config` | Stream | Config jobs pushed by Python worker |

**Device Configuration Flow:**
1. User runs `citadel init` with device authorization
2. Citadel publishes status with `deviceCode` to Redis
3. Python worker consumes status, looks up config from onboarding wizard
4. Python worker pushes `APPLY_DEVICE_CONFIG` job
5. Citadel applies config (starts services, updates manifest)

**APPLY_DEVICE_CONFIG Job Handler:**
Handles device configuration from onboarding wizard. Config fields:
- `deviceName`: Node display name
- `services`: Services to run (vllm, ollama, etc.)
- `autoStartServices`: Auto-start services after config
- `sshEnabled`: Enable SSH access
- `customTags`: Tags for node classification
- `healthMonitoringEnabled`, `alertOnOffline`, `alertOnHighTemp`: Monitoring settings

### Local MCP tools (`citadel mcp`, aceteam #8249 v1)

`citadel mcp` (`cmd/mcp.go`) is primarily a stdio-to-HTTP bridge: it proxies JSON-RPC to the AceTeam backend's hosted MCP tool set (fabric/node/agent tools, all REMOTE — a `node_id` argument picks the target). On top of that, `cmd/mcp_local.go` registers a second tool set, all `local_*` prefixed, that runs entirely on THIS node with no backend round-trip and no API key required: `local_module_stop/start/restart` (reuses `runModuleControl`, the #846 primitive `citadel module stop|start|restart` drives — not a second implementation), `local_list_models`/`local_chat` (reuses `status.DiscoverLocalEngines` + the exported `gateway.ResolveChatModel`, the same model→port resolver the gateway's `/v1/chat/completions` route uses), and `local_read_file`/`local_list_files` (reuses the `FILE_READ`/`FILE_LIST` job handlers' own `jobs.ValidateReadPath` sandbox, read-only). `mcpBridge.run()`'s JSON-RPC loop intercepts `tools/list` (merges local + backend) and `tools/call` (dispatches local names directly, falls through to backend forwarding otherwise) to wire this in.

**The local module-control tools cannot call the CLI helper directly — it writes to the same stdout the JSON-RPC transport owns.** `runModuleControl` (and, worse, the `docker compose up|down` subprocess it shells out to via `startService`/`stopServiceByCompose`, both of which hardwire `cmd.Stdout = os.Stdout`) prints human-readable progress straight to `os.Stdout`. Under `citadel mcp`, `os.Stdout` IS the JSON-RPC transport, so that output would corrupt every response for the rest of the session. `captureStdout` (`cmd/mcp_local.go`) swaps `os.Stdout` for a pipe for the duration of the call, with a background goroutine draining it the whole time so it can't deadlock regardless of output volume (a build-based service's first-start build log can be megabytes — see the Bonsai service notes above). Any new local tool that shells out or otherwise touches `os.Stdout` needs the same treatment; a writer parameter threaded through the Go call chain alone would NOT be enough, because the subprocess's own stdout is hardwired, not injected.

**"Never more than one redirection in flight" is now an enforced invariant, not an implied one (citadel #858).** The MCP stdio loop is still single-threaded and synchronous, but `callLocalToolWithTimeout` (`cmd/mcp.go`) gives every local tool call a real deadline (`localToolCallTimeout`, 5min): on timeout it returns immediately and the loop moves on, while the abandoned goroutine keeps running INSIDE `captureStdout`, still holding `os.Stdout` redirected, for however long the underlying compose call takes to actually finish. That makes two concurrent `captureStdout` calls a real possibility, not just a theoretical one. `stdoutCaptureInFlight` (an atomic guard, deliberately not a mutex — blocking would reintroduce the wedge #858 fixes) makes `captureStdout` refuse to nest: a second call while one is still in flight fails fast with a clear error instead of racing the shared `os.Stdout` variable. Separately, `mcpBridge` writes every JSON-RPC response through a `stdout` field captured ONCE at construction (`runMCP`, before any tool call can run) rather than reading the live `os.Stdout` variable at write time — otherwise a timeout response written while an orphaned call still has `os.Stdout` redirected would silently land in that orphan's pipe instead of reaching the client. Read both together before assuming either alone makes timeout handling safe.

Deliberately deferred to a follow-on (documented in the PR, not silently dropped): model deploy/evict and `run --exclusive`. Those need a VRAM-reservation/eviction primitive (aceteam #8248 part 2, citadel #832/#851) not merged as of v1.

### Terminal Service

The terminal service provides WebSocket-based terminal access to nodes. See [docs/terminal-service.md](docs/terminal-service.md) for full documentation.

Connections are tmux-backed by default (`internal/terminal/tmux.go:sessionCommand`
decides this per connection; `sessionDisabled` owns the disable-sentinel check).
A power user running their own tmux (console, ssh elsewhere, `tmux a`) can avoid
nesting by setting `CITADEL_TERMINAL_SESSION` to `none`/`off`/`disabled`/`false`/`0`
on the node (citadel #780) — this is node-wide. The CLI (`citadel ssh`/`citadel
connect`) is unaffected either way: it always defaults to a bare shell and only
opts into tmux persistence with `--tmux` (citadel #759).

`tmux.PersistentSessionCommand` owns the systemd-scope decision and logs the
selected path plus its reason through the package logger wired in
`cmd/root.go`. `tmux.Manager.ReapExpiredSessions` owns persistent-session
cleanup. Citadel marks only sessions it successfully creates; an existing
unmarked name is an operator collision and must never be adopted or attached.
Create+mark is one tmux command queue, and subsequent renew/attach commands are
conditioned on the inspected session ID plus tmux server PID; never split these
back into name-targeted check-then-act invocations.
The server renews an explicit retention lease while attached and on detach.
The reaper does not use `session_activity` (it misses detached pane output and
`send-keys`); after the lease expires, even a running disconnected task may be
terminated. The kill is one tmux `if-shell` operation that atomically requires
the session ID, tmux server PID, detached state, marker, and exact observed
expired lease to remain unchanged, so concurrent attach/renewal or a killed and
recreated tmux server fails closed. `terminal.DefaultSessionTTL`
pins the seven-day default, the minimum non-zero value is one minute, and the
server runs the sweep hourly; `0` disables it. Never replace ownership with a
name prefix or an all-server sweep — operators may share that tmux server.
The terminal and `TMUX_SESSION` job paths both resolve the lease from
`CITADEL_TERMINAL_SESSION_TTL` through the same parser: literal `0` is the only
disable value, enabled leases have a one-minute floor, and malformed, negative,
or shorter values fail clearly. A graceful server Stop renews every tracked
attached lease before canceling maintenance, and the detach path performs an
independent bounded final renewal, so a short lease cannot expire during a slow
worker restart. Each renewal still uses the immutable identity guard. The
reaper continues after a per-session command or verification failure and
returns an aggregate error after processing the remaining candidates.

`tmux.Resolve` executes `tmux -V` and requires tmux 2.6 or newer. This is the
first release containing both `#{==}` and `#{&&}`, which the atomic ownership
guards require; `if-shell -F` is older. Explicit overrides, PATH binaries, and
managed binaries all pass through that probe. Managed artifact metadata also
pins a supported release before an artifact can become installable. The
`citadel tmux install` non-force path runs the same version-aware `Ensure` path:
it must never report an old managed binary as installed, and it may replace one
only when a checksum- and version-vetted artifact exists. `--force` likewise
fails honestly on a gated platform instead of claiming a replacement.

**A Citadel-started tmux server must not remain in citadel.service's control
group (citadel-cli#1166).** `tmux.PersistentSessionCommand` is the single launch
boundary shared by `TMUX_SESSION` detached creation and the terminal PTY's
verified attach path. On Linux, when Citadel is running in a systemd USER unit,
it wraps the tmux command in a uniquely named `systemd-run --user --scope`; a
root SYSTEM unit uses the system manager instead. The scope is a sibling of the
worker unit, so systemd's default `KillMode=control-group` remains intact for
ordinary worker subprocesses while the tmux server survives a worker restart.
Do not replace this with `KillMode=process`: that would also strand interrupted
Docker, ffmpeg, download, and job-handler children. Non-systemd platforms,
interactive invocations, a missing `systemd-run`, and non-root system units that
cannot create a sibling system scope retain the direct command as a fail-open
compatibility path. The last case is an explicit limitation; the shipped
`citadel.service` acceptance path is the user unit, and the root install.sh
fleet unit is also covered. If a selected `systemd-run` fails at execution time,
creation re-inspects the name and retries the exact atomic create+mark+lease
queue directly only when no session exists. A racing unmarked session remains a
collision, and a racing marked session is identity-bound before renewal.

`cmd.ccApplyPermissionToggle` owns what a Control Center Built-in Services
toggle does in the running process (citadel-cli#1502): Console starts or stops
the terminal listener, Desktop the VNC and H.264 listeners, Shell and Files are
already live because their job gates read the permission per job, and anything
else is reported as restart pending. `ccSurfaceMu` serializes it with
`ccStartPermittedSurfaces` (the network-connect start). The Control Center
worker still has no status server, so remote introspection tools do not reach
it.

**Key Packages:**
- **`internal/terminal/server.go`**: WebSocket server with rate limiting
- **`internal/terminal/session.go`**: PTY session management (creack/pty)
- **`internal/terminal/auth.go`**: Token validation (HTTP and caching validators)
- **`internal/terminal/protocol.go`**: JSON message protocol

**Running the Terminal Server:**
```bash
# Standalone (for testing)
citadel terminal-server --test --port 7860

# Integrated with work command (production)
citadel work --terminal --terminal-port 7860
```

**Token Caching (CachingTokenValidator):**

The terminal server uses a caching validator to avoid API calls per connection:
1. Fetches token hashes from API at startup and hourly
2. Validates tokens locally via SHA-256 hash comparison
3. Refreshes on cache miss before rejecting
4. Exponential backoff (1s → 5min) on API failures
5. `lookupCached` (citadel #792) also accepts a `previous_hash` still inside its
   `previous_hash_expires_at` window, so a client that fetched the new token
   just before rotation and a node that hasn't re-polled yet still agree. Both
   fields are optional on `TokenHashEntry` and inert today — the platform does
   not yet send them, so behavior is unchanged until it does.
6. `TokenHashEntry.UnmarshalJSON` (citadel #815) decodes `previous_hash_expires_at`
   leniently: a malformed value (empty string, wrong type, non-RFC3339) degrades
   that one entry to "no grace window" rather than erroring. This matters beyond
   the single entry — `TokensResponse.Tokens` decodes as one slice, so a plain
   `time.Time` field failing there would otherwise reject the ENTIRE token list,
   and on a cold start (`Start()` with no prior cache) that means every terminal
   connection is denied until the platform fixes the payload. The current-hash
   fields (`hash`/`user_id`/`org_id`/`expires_at`) are still parsed strictly.

```go
// Create caching validator
auth := terminal.NewCachingTokenValidator(baseURL, orgID, time.Hour)
auth.Start()  // Starts background refresh
defer auth.Stop()

// Validate locally (no API call)
info, err := auth.ValidateToken(token, orgID)
```

**Platform Support:**
- Linux/macOS: Full PTY support via `creack/pty`
- Windows: Not yet supported (requires ConPTY implementation)

### On-node pairing-code display (`internal/pairingdisplay`, citadel #659 P0)

Design doc: [docs/design-pairing-display.md](docs/design-pairing-display.md)
(Part II, §8-14, is the plan of record). Lets aceteam's node:exec grant flow
(`_node_screen_delivery`, `aceteam_mcp_node_exec_grant.py`) render a
short-lived pairing code on a headed node's own console instead of always
falling through to the operator's linked device. `SHOW_PAIRING_CODE`/
`CLEAR_PAIRING_CODE` (`internal/worker/pairing_display.go`) are per-node-
stream-gated jobs, same posture as `AGENT_UPDATE`/`EXPOSE_SET`.

**`pairingdisplay.Manager` owns the whole lifecycle** — render, TTL
auto-clear, latest-grant-wins replacement, and crash-safe cleanup — behind an
injected `Renderer` interface, so it never needs a real console to test.
`pairingdisplay.Get()` is a process-wide singleton (mirrors
`platform.GetCobrowseManager()`) because the job handler and the heartbeat
capability probe must observe the same pending-code state; `Configure` points
it at `network.GetNodeConfigDir()` (machine-convergent, so a root `citadel
work` and a later invocation agree on the crash-marker path).

**`KDGETMODE`, not `session.DetectDesktop()`, is the load-bearing "is this a
real headed console" check** (`render_linux.go`'s `openTextConsole`).
`session.DetectDesktop()` reads `DISPLAY`/`WAYLAND_DISPLAY` off the calling
process's own environment — for a root systemd `citadel work` unit those are
always unset, so it reports "headless" unconditionally even when a desktop
session owns the seat for some other user. `KDGETMODE` asks the KERNEL
whether the active VT is `KD_TEXT` or `KD_GRAPHICS`; writing to a
`KD_GRAPHICS` VT succeeds silently, which is exactly the false
`delivered:true` this package must never produce. The open also carries
`O_NOCTTY` — without it, opening `/dev/ttyN` from a session leader with no
controlling terminal (the systemd worker) can make it one, after which a
signal at the physical console reaches the worker process; this bites the
heartbeat capability probe too, since `DetectSurfaces()` opens the same
device on every ~30s collection on every headed node.

**`delivered: true` suppresses the backend's linked-device fallback — the
single rule every reason code in this package exists to protect.** A false
positive means the human never receives the code at all (strictly worse than
a false negative, which only costs one push notification), so every
ambiguous case (`no_console`, `graphical_session`, `permission_denied`,
`render_error`, `unsupported_os`, `bad_payload`) resolves to
`delivered: false`. Windows/macOS build-tag to a stub that always returns
`unsupported_os` (P3 desktop-session rendering is deferred).

**A same-grant retry racing its own stale TTL timer is closed by a
generation stamp, not the grant id.** §8.2 lets a re-`SHOW` for the SAME
`grant_request_id` (a delivery retry) reset the TTL. `time.Timer.Stop()`
cannot un-run an already-fired callback, so the ORIGINAL timer's goroutine
can still reach `onExpire` after the retry has replaced the pending state —
comparing only `grantRequestID` would match (it's the same grant) and clear
the fresh render. `pendingCode.gen` (a monotonic counter, captured in the
`time.AfterFunc` closure) disambiguates "my own Show call" from "some earlier
Show for the same grant"; `TestManager_SameGrantRetryResetsTTLWithoutStaleExpiry`
pins it by driving `onExpire` directly with a captured stale generation
(real timer scheduling can't force this interleaving deterministically).

**The no-leak invariant is enforced by two tests, not one, because a fake
`PairingDisplayOps` bypasses `Manager` entirely.**
`internal/worker/pairing_display_test.go`'s
`TestPairingDisplayHandler_SentinelNeverLeaks` scans the job result, the
error, and every captured log line across the HANDLER's failure branches.
`internal/pairingdisplay/manager_test.go`'s
`TestManager_SentinelNeverLeaksThroughRenderer` does the same thing one
layer down — through the real `Manager`, a fake `Renderer`, and
`SetLogFunc` — so `Manager`'s own log lines and the on-disk crash marker
(which `cmd/work.go` routes to the real `Debug` logger) are covered too. A
future "log the payload on parse failure" edit to either layer trips one of
these.

Per Owner's product decision, the console render is unconditional (never
refused because the console appears "in use") but always carries an
explanatory banner ("someone is requesting access to this machine") so a
person at the physical console understands why their screen changed.

**Graceful-shutdown clearing is real but conditional, not guaranteed.**
`runWork`/`runTUIWorker` `defer pairingdisplay.Get().Shutdown()`, which DOES
run on a clean SIGTERM (the runner's `Run(ctx)` returns `context.Canceled`,
`runWork` falls through to its closing brace, defers unwind normally) — but
`cmd/work.go`'s shutdown watchdog `os.Exit(1)`s on a second signal or if
teardown exceeds the grace period, and a SIGKILL skips every defer either
way. `ReconcileStale()` (called at startup, before job consumption) is the
actual backstop for both cases — see the design doc §12's three-layer
mitigation; the deferred `Shutdown()` is the fast path, not the only path.

### The pull command for the headless fleet (`citadel pairing-code`, citadel #659 P1)

The console renderer above only reaches a genuinely-headed node; the
realistic fleet majority has no VT at all. `citadel pairing-code`
(`cmd/pairing_code.go`) is a short-lived CLI invocation a human runs with
their OWN independent node access (SSH key, physical login) to read back
whatever code the long-running `citadel work`/control-center process is
currently holding.

**The hard part Part I glossed over: the code lives in a DIFFERENT
process's memory, so this needs real cross-process IPC — a persisted file
was never on the table (§10's invariant: the code exists in memory only,
never disk).** `Manager.startSocketLocked`/`stopSocketLocked`
(`internal/pairingdisplay/socket_posix.go`) open/close a one-shot Unix
socket at `<network.GetNodeConfigDir()>/pairing.sock`, mode `0600`, for
exactly the lifetime of a pending code — started from `Show` (see below for
WHEN), stopped from `clearPendingLocked` (Clear, TTL expiry, replacement, or
`Shutdown`). `RequestPendingCode` is the client half `cmd/pairing_code.go`
calls, resolving the SAME machine-convergent `network.GetNodeConfigDir()`
`Configure()` already points the worker's `Manager` at (the #383/#845 rule),
so a root `citadel work` and a non-root `citadel pairing-code` invocation
agree on the socket path without new plumbing.

**The access boundary differs per platform; the protocol does not.**
`socket_serve.go` owns the transport-independent half (accept loop, one-shot
JSON response, client decode and expiry check). On POSIX (`socket_posix.go`)
the boundary is the socket file's `0600` mode (§10.4's actor-equivalence). On
Windows that would be no boundary (`os.Chmod` only toggles the read-only
attribute), so `socket_windows.go` (citadel #962) serves the same protocol
over a named pipe: `pipeNameForStateDir` derives the name from the node config
dir, `pipeSDDL` owns the protected DACL (the worker's account plus elevated
Administrators; a non-elevated admin who is not the owner is refused), and
`checkPipeServer` reads the connected pipe handle's owner SID, and
`pipeServerAllowed` decides which owners the client trusts. go-winio
supplies first-instance creation (a name another account already holds makes
the worker fail to listen rather than share it) and remote-client rejection;
the client dials at the Identification impersonation level. The DACL is SDDL
through go-winio, as in `internal/localipc`, not `internal/network`'s ACL
helpers, because this package is a leaf. The CLI's TTY check stays the design
doc's admitted "cosmetic" guard on top, `--json` bypasses it, and failures
still render a `{"pending": false, "error": "..."}` body
(`renderPairingCodeError`).

**`Manager.Show` now tracks a pending code's `code`/`requestedBy` in
`pendingCode` UNCONDITIONALLY — including when console rendering fails —
because P0's original behavior (discard the code entirely on
`no_console`/`graphical_session`/`unsupported_os`) would make the pull
command permanently blind on precisely the headless nodes it exists to
serve.** The console-delivery `ShowOutcome` (`Delivered`/`Surface`/`Reason`,
still job-result-visible and still governed by the "never a false
`delivered:true`" rule) is unchanged; `pendingCode.target` is simply empty
when no console ever actually rendered, which `clearPendingLocked` checks
before calling `Renderer.Clear` so a never-rendered code doesn't generate a
spurious console-clear attempt.

Verified cross-process, not just cross-`Manager`-instance:
`internal/pairingdisplay/socket_test.go`'s
`TestRequestPendingCode_ServesRealPendingCode` shows console delivery
FAILING (`no_console`) and the pull-command endpoint still serving the code
to an independently-dialing client. Those tests are transport-independent and
build on both platforms; `socket_posix_test.go` pins the file mode,
`socket_windows_test.go` reads the live pipe DACL back from the kernel, and
`socket_pipe_test.go` pins the naming and trust rules on every host. CI does
not run tests ON Windows (see Windows E2E Test Infrastructure), so the
Windows tests and the cross-account check need a real Windows machine.

**Still deferred** (design doc §14): a Control Center TUI banner (P2), and
non-Windows-adjacent desktop-session rendering (P3). The aceteam-side
`_node_screen_delivery` body and capability ingestion (P4) are a separate,
not-yet-built repo.

### Mesh Model Discovery & Remote Chat (citadel #576, Phase 2)

`citadel mesh` discovers the models served by OTHER citadel nodes on the mesh and
routes chat to them node-to-node. Node->node mesh traffic is DIRECT (the Railway
SOCKS relay caveat only affects backend->node), so a node can probe peers itself.

**Discovery route (`internal/mesh`):** each node already exposes its full
heartbeat (`services[].models`, `services[].port`) at `GET /status` on its mesh
VPN listener. `mesh.Discover` enumerates online peers (`network.GetGlobalPeers`),
probes each peer's `/status` over the mesh (dialing via `network.Dial`), and
aggregates a fabric-wide `model -> (node, engine, port)` view. Unreachable peers
are skipped and recorded with their error (a probe never fails the whole call).

**Standalone by design:** `internal/mesh` does NOT import `internal/network` or
`internal/status`. Callers inject a `Dialer` and a `PeerLister`, and the payload
subset is decoded into a local struct — this keeps the aggregation pure and
unit-testable without a live mesh (`discover()` takes a mock `statusFetchFunc`;
the HTTP + chat paths are tested via `httptest` + an injected dialer). Phase 1's
local chat REPL (#575) can import the same `Inventory`/`Client` to add a
remote/peer selection mode. The CLI is deliberately `citadel mesh` (not
`citadel chat`) to avoid colliding with #575.

**Routing:** all engines (vLLM, llama.cpp, bonsai, Ollama's OpenAI shim) expose
`/v1/chat/completions`, so `mesh.Client.ChatCompletion(ip, port, body)` routes on
`(ip, port)` alone; the `engine` field is informational. The function is generic
and reusable (by #575's REPL too); it lights up the moment a node exposes a
mesh-reachable chat endpoint.

**Discovery reachability caveat:** a plain `citadel work` (default
`--status-port 0`) does NOT serve `/status` on the mesh — only `--gateway` (or the
provisioned gateway, which forces `:8080` + a VPN listener) does. Discovery
therefore sees only gateway-enabled peers; the probe port is configurable via
`--port` (`mesh.Options.Port`, default `services.GatewayPort` = 8080).

**Chat reachability (was the #581 gap, now IMPLEMENTED):** on **embedded-tsnet
nodes the engine's host port is not reachable over the mesh** — verified by
self-dialing this node's own mesh IP:8210 via `network.Dial` while bonsai served
fine on `localhost:8210` → `connection refused`: embedded tsnet's userspace
netstack does not forward inbound mesh traffic to a host-bound port lacking a
`srv.Listen()` (only ports citadel explicitly `ListenVPN`s — status 8080, gateway
8443, terminal, vnc, modules — answer over the mesh). This was also the
reasoning for the engine compose files' old `0.0.0.0` bind ("peers reach this
engine directly over the mesh"), which held only on a full-Tailscale/kernel-TUN
node, not embedded tsnet, and bought unauthenticated LAN reach on every node
regardless. vllm/llamacpp/bonsai/unlimited-ocr/sglang are now loopback-only
(`aceteam-ai/aceteam#9523`), as are extraction/diffusers/transcribe
(the `aceteam-ai/citadel-cli#1060` follow-up sweep — all three are dialed only by
HOST processes over localhost, so no `host.docker.internal` bridge consumer
blocks loopback); Ollama now also publishes on loopback. The managed web UI
uses the Compose network; a native Linux Ollama web UI requires explicit
`--host-network` opt-in, recorded in `InstalledApp.HostNetwork` and guarded by
`requireNativeWebUIOptIn`. See `TestServiceMapBindSweep` in
`services/embed_test.go` for the current bind of every `ServiceMap` entry.

**The per-service `bind:` escape hatch (aceteam-ai/citadel-cli#1023).**
`services.ResolvePortSpecBind` / `services.ComposePublishesLoopbackOnly`
(`services/bind.go`) are the SINGLE authority for a compose port spec's effective
host bind, resolving the two-substitution form
`${CITADEL_<SVC>_BIND:-<default>}:${HOST}:<cport>` the loopback engines (+
ollama) now publish. The `Service.Bind` manifest field (`"all"`/`"loopback"`)
becomes a `CITADEL_<SVC>_BIND` env var (`services.BindEnv`, injected at
`docker compose up` by `startService`/`serviceStart`, plus the two secondary
starts the `#1060` follow-up wired — the llama.cpp model-swap restart and the
`APPLY_DEVICE_CONFIG` compose-up in `internal/jobs`) ONLY when set — unset falls
through to the compose `:-` default (loopback for the no-auth engines and
Ollama).
`TestServiceMapBindSweep` and the #1030 drift loop-guard
(`cmd/compose_refresh.go`'s `composePublishesLoopbackOnly`, now bind-env-aware so
a `bind: all` engine is never drift-recreated into a boot loop) both resolve
through that same authority. `citadel doctor`/`citadel status` warn (never refuse)
when an embedded engine will publish on all interfaces
(`engineBindExposureWarning`, `cmd/service_bind.go`). Which engines carry the
hatch is `services.serviceBindEnv` (NOT kokoro/omnivoice — co-located-only). The
`aceteam-ai/citadel-cli#1060` sweep added extraction/diffusers/transcribe
to the hatch (loopback default). `ManifestService.Bind` must be modeled in BOTH
`cmd/manifest.go` and `internal/jobs/config_handler.go` (the APPLY_DEVICE_CONFIG
round-trip struct), or a `bind:` opt-in is silently dropped on the next device
config save (the #528/#850 field-drop failure mode).

**Fix (#581, node-side complement of aceteam #6236):** the gateway now routes
`/v1/chat/completions` (plus `/v1/completions` and `/v1/models`) by model. Both
`citadel work --gateway` and `citadel serve` register a dynamic chat handler
(`internal/gateway/chat_route.go`) that reads the request body's `model`,
resolves it to the LOCAL serving engine's citadel-owned host port via
`status.DiscoverLocalEngines` (behind a short TTL cache in `cmd/gateway_chat.go`),
and reverse-proxies to `http://127.0.0.1:<port>/v1/chat/completions` — streaming
SSE included (`ReverseProxy.FlushInterval=-1`). Model matching mirrors
`mesh.FindModel` (exact case-insensitive → substring); an unknown model returns a
404 OpenAI-shaped `model_not_found`. Because these routes sit on the same gateway
mux, they ride the primary (loopback by default) listener AND the tsnet VPN
listener, so `mesh.Client.ChatCompletion(ip, gatewayPort, body)` reaches them over the mesh. `mesh chat`
now works end-to-end (target the node's gateway port, not the engine port).

Auth posture: `categoryForPath` still returns `""` for `/v1/*` (not a permission
category); `gateway.v1AuthMiddleware` (`internal/gateway/v1_auth.go`) is the sole
caller gate for every `/v1/*` route, including the `/v1/embeddings` upstream. It
admits a loopback `RemoteAddr` (same-host processes are trusted as for the status
server's loopback routes) and otherwise requires a verified mesh peer: the
injected `MeshIdentityResolver` (`gatewayMeshResolver` -> `network.WhoIsPeer`)
plus `serviceborrow.Decide` (stable and owner id present, same-owner OR a login on
the operator's `platformAllowedLogins` allowlist (behind `cachedAllowedLogins`, keyed on device, inode, mtime, ctime and size via `statFileStamp`, with a racy-window guard; a loader error is never cached and platforms without a stamp do not cache), wired through
`Server.SetV1AllowedLogins`). The source address range is never a credential, a
forwarding header is never read, and a nil resolver, resolver error or
allowlist-loader error is refused (the loader error narrows to same-owner only).
`Server.Start` binds loopback unless `Config.ListenAddress` names another host:
`cmd.defaultGatewayBind` is the `--gateway-bind` / `serve --bind` default, the mesh
listener is added separately, and a non-loopback value is the explicit LAN opt-in,
announced by `cmd.warnGatewayLANBind` and `Server.Start` (the notice says plainly that loopback-proxied routes are LAN-reachable on such a bind). `citadel gateway` (the metering proxy) follows the same rule through `cmd.gatewayListenAddr`. The gateway does NOT
wire the ACET-ledger `SetMetering`; a call served to a mesh peer is metered by
`SetMeshChatMeter` instead (next paragraph). A single chat response is bounded by
the gateway `http.Server` `WriteTimeout` (120s), a pre-existing server-wide cap.
Tests: `internal/gateway/v1_auth_test.go`, `cmd/gateway_bind_test.go`.

**Mesh chat is metered and refused when it cannot be** (`docs/mesh-chat.md`).
`gateway.Server.admitMeshChat` decides, from `isLoopbackRemote` and not from
whether an identity exists, whether a chat/completions call is metered: loopback
is never, every other caller must carry the identity `peerReadMiddleware` put in
the context after the gate passed (never a header) and a wired
`gateway.MeshChatMeter`, or it is refused before the engine is contacted.
`cmd.usageMeshChatMeter` is the production meter: `Begin` reserves the record with
`usage.Store.Reserve` (a row the syncer skips), `End` finalizes it, and
`sweepHeldMeshChat` (run at start and periodically by `startHeldMeshChatSweeper`)
releases reservations older than a bound as interrupted calls, so each call is one
record and a live `citadel serve` reservation is never released under it. The
reservation is made only for a call that will reach an engine, after the model
bound check (`willReachEngine`); `OpenStore` puts its pragmas in the DSN and uses
one connection, so concurrent calls queue instead of failing with SQLITE_BUSY. Both gateway entry points must wire it
(`TestEveryChatGatewayWiresTheMeshChatMeter`). Only the usage record is written; a
signed receipt needs an action the platform agrees to attest and is not guessed.
The caller side is `internal/meshclient`: `meshclient.Admit` decides which local
uid (SO_PEERCRED) may use the client socket, from the explicit allowlist
`config.LoadMeshChat` reads (empty admits nobody); `cmd.planMeshChatSocket` is the
one decision the worker and `citadel doctor` share; `serviceborrow.MeshGateway`
verifies and pins the peer before anything is forwarded.
Per-lane loopback HTTP (`client_http` in `mesh-chat.yaml`) reuses that handler:
`meshclient.PeerUID` owns admission, deciding the owning uid of the connecting
socket from the kernel table (exactly one established match, else refuse; the table
is the `SocketTable` seam), `meshclient.NewPinnedHandler` fixes the lane's target
and model so a request cannot override them, and `cmd.planMeshChatHTTP` is the one
decision the worker and `citadel doctor` share. `config.LoadMeshChat` owns the
strict validation (including refusing ports in `services.ClaimedHostPorts`) and
rejects the whole file on any error. A lane port another user holds is a refusal,
not a degraded start: `meshclient.ServeLoopback` returns `PortHeldError` naming the
holder, and doctor judges the port from `meshclient.LoopbackListeners` (the same
table), never from a bare dial.

```bash
citadel mesh models                 # list model -> node/engine/addr across the mesh
citadel mesh models --json          # includes unreachable nodes + their errors
citadel mesh chat --model M "hi"    # one-shot chat to a uniquely-named model
citadel mesh chat --node N "hi"     # pick a node (hostname or mesh IP) explicitly
```

`citadel mesh status [--json]` (citadel-cli#2212, first slice) is this node's own
tunnel and per-peer view for the desktop app. `network.BuildMeshStatus` owns the
fixed JSON schema (`MeshStatusSchemaVersion`; add fields, never rename them), the
same-owner peer filter and the path rule (a peer's `Relay` is its home region even
while direct, so it is reported only when no direct or peer-relay path is in use).
The control-plane state comes from the worker's marker, not this process, and
`cmd.collectMeshStatus` reports a down tunnel with a closed-set detail, never error
text. Rate is the caller's job from two readings; ping, the panel and the tray are
later slices.

### On-node SOCKS5 egress relay + relay-only mode (`citadel egress-relay`, #787/#980/#1033)

The egress relay (`internal/egressrelay`) lets ANOTHER same-org citadel node on
the mesh tunnel its outbound traffic through THIS node's internet egress — the
server side of `citadel socks`. It is default OFF, mesh-only
(`network.ListenVPN`, never a LAN/localhost bind), authorized SOLELY by verified
same-org mesh-peer identity (`egressRelayMeshResolver` → `network.WhoIsPeer`;
there is no token/passcode fallback), and refuses to CONNECT into RFC1918 /
loopback / link-local / `100.64.0.0/10` by default (`resolveEgressAllowLAN`,
relaxed only via `citadel egress-relay allow-lan on` / `CITADEL_EGRESS_ALLOW_LAN`
— fail-closed, deliberately no flag to force it off).

**The relay never reaches this node's own addresses, on any port (#2262).** The
node's own listeners trust a loopback or same-node source as the node itself
(the gateway `/v1` admission, the status server, engines, co-browse CDP,
mesh-chat loopback lanes), and no port list can be complete from inside this
process (a separate `egress-relay serve` cannot see another process's ports, and
CDP and lane ports are ephemeral). So `egressrelay.PolicyDialer` runs the
`OwnAddrFunc` on every dial in both `allow_lan` modes: it checks the literal, or
resolves a hostname and checks every answer, then dials the pinned address, and
refuses with `ErrOwnAddress`. `cmd.egressRelayOwnAddr` supplies it as
`platformLocalAddress`, the exposure relays' own-address rule (loopback,
unspecified, interface and mesh addresses, mapped forms unmapped, failing closed
when they cannot be listed); `egressrelay.New` requires it. `allow_lan` only
lifts the deny-list for OTHER hosts. Docker bridge container addresses are not
own addresses, so an engine on its container IP stays reachable with `allow_lan`
on; leave it off on a node that runs engines.

**`startEgressRelayListener` (`cmd/egress_relay_server.go`) is the SINGLE
relay-start implementation** — the SOCKS5/policy/same-org-authz wiring is not
duplicated. Two callers share it: `startEgressRelay` (the `citadel work`
auto-start, enable-gated on `workEgressRelay || resolveEgressRelay()` and
best-effort — a failed optional listener never fails the worker) and
`egressRelayServe` (`cmd/egress_relay_serve.go`). The `egressRelayIsConnected` /
`egressRelayListenVPN` package vars are indirection seams so both call sites are
hermetically testable against a loopback listener + fake mesh IP — swapping the
ONE `egressRelayListenVPN` seam is observed by both, which is the proof there is
a single implementation (`cmd/egress_relay_serve_test.go`).

**Relay-only mode — `citadel egress-relay serve` (#1033).** `citadel work
--egress-relay` starts the relay but `citadel work` ALSO requires a reachable
Redis job source: it retries then EXITS on connect failure, taking the relay
down with it — so a node could not be a PURE egress exit without also being a
full Redis-connected worker. `serve` is a long-running FOREGROUND command
(mirrors `runWork`'s network-connect + signal/teardown, but with NO Redis, job
source, or worker loop) that joins the mesh (`VerifyOrReconnect`, with
`recoverStaleVPN` on `ErrStaleState`; a not-logged-in node gets an actionable
error pointing at `citadel login`/`citadel init`), starts the shared listener,
and blocks until SIGINT/SIGTERM (teardown is a single ctx cancel — the relay's
`Serve` closes its listener on `ctx.Done`; no docker teardown that can hang, so
unlike `runWork` it needs no grace-period force-exit watchdog, and it never
`Logout`s — the identity must persist). Being an explicit "be a relay now"
command, it force-enables the relay (ignores the `egress-relay enable` toggle)
but still resolves allow_lan only from config/env. #1006's egress harness can
use `serve` instead of side-installing Redis on the relay host.

### Mesh-ingress reverse proxy (`citadel ingress`, `internal/ingress`, citadel #1055)

`citadel ingress` (`cmd/ingress.go`) is a public HTTPS reverse proxy that fronts
hosted app pods at `<slug>.<apps-domain>` and dials them over the mesh. It joins
the AceTeam Network by the SAME path `citadel egress-relay serve` uses
(`VerifyOrReconnect` + `recoverStaleVPN` on `ErrStaleState`, never `Logout` on
exit — `ingressServe` is a near-copy of `egressRelayServe`), so an ingress
enrolls like any node and holds ZERO mesh-control secrets.

**THE ROUTES MAP IS THE AUTHORIZATION BOUNDARY, enforced in two places, both in
`internal/ingress`.** `decodeRoute` (`routes.go`) rejects any map entry whose
address is outside `meshPrefix` (`100.64.0.0/10`) or whose port is out of range
— per-entry DROP, never a whole-map reject, so one control-plane typo can't dark
every app. `Client.Resolve` returning `ok=false` is a 404 with NO upstream dial;
`TestProxy_UnknownSlug404NoDial` pins that the injected dialer is never called
for an unknown slug. An on-miss single-slug lookup happens at most once per
`negativeCache` TTL (a slug scan can't amplify into control-plane traffic).

**Three injectable seams keep it testable with no live infra** (the DoR's
requirement): `RoutesSource` (the control-plane feed), `Authorizer` (the gated
server-to-server check), and `CertProvider` (`Start(ctx) error` + `TLSConfig()`
— `Start` is separate so the ACME provider can BLOCK on `ManageSync` or fail
loudly). `ingressServe` also takes the listener factory and `isConnected` as
params, so no test ever binds a public port or touches the real node.

**Cross-context rule (CLAUDE.md #787):** `internal/ingress` never calls
`network.GetNodeConfigDir()`. The cert-cache storage dir is resolved in the cmd
layer (`resolveIngressCertProvider`) and passed into `ACMEConfig.StorageDir`.

**Gated-app header discipline** (`authz.go`, pinned by `TestStripInbound*` /
`TestRewriteSetCookie`): `stripInbound` deletes every trust header
(`X-Forwarded-*`/`X-Ingress-*`/`X-Citadel-*`/`X-Auth-*`/`Forwarded`/`X-Real-IP`)
and the named session cookies before the pod sees the request — hop-by-hop
`Connection`/`Upgrade` deliberately survive (WebSocket), unrelated cookies
survive; then only the vouched-for headers (incl. `X-Ingress-Subject` from the
authz decision) are set. `ModifyResponse` runs `rewriteSetCookie` to strip
`Domain=` and add `Secure` on every upstream `Set-Cookie`.

**TLS:** wildcard via certmagic DNS-01. `ingress.dnsProviderFor` owns the
backend choice: a Cloudflare API token (for an apps zone hosted on Cloudflare,
which has no RFC 2136 interface) or an RFC 2136 / TSIG server, exactly one,
with both or neither refused. certmagic's `DNS01Solver` does NOT follow CNAMEs
(verified against v0.25.x), so the RFC 2136 path requires `ACMEConfig.DNSZone`
as `DNSManager.OverrideDomain` and publishes the challenge TXT directly on the
delegated zone its credential can write; the Cloudflare token writes the apps
zone itself, so `DNSZone` stays optional there. `StaticFileCertProvider` (mount
an already-issued wildcard) remains the simplest first deployment.

**Health lives on the public :443 listener under the reserved host
`_health.<apps-domain>`** (`server.go`), not a loopback endpoint — a completed
wildcard-TLS handshake IS the origin-authenticity signal a redundancy nameserver
(separate design) checks. `_health` can't collide with a slug (underscore fails
`slugRegexp`). The `http.Server` sets `ReadHeaderTimeout`/`IdleTimeout` but
leaves `WriteTimeout` at 0 — a non-zero `WriteTimeout` silently kills SSE and
WebSocket.

Deliberately out of scope (tracked separately in #1055): the redundancy-DNS
strategy and the rootless per-app pod runtime.

### Hosted-app pod-per-app runner (`APP_*`, CRAM slice A1, aceteam#9672)

Runs a real server-side web app as one pod on a node and fronts it with a
gateway route. Design of record: aceteam#9641 comment 5641273114 (§3.3 is A1).
Three layers, mirroring the EXPOSE_SET shape so the routing/validation is
unit-testable without an engine:

- **`internal/worker/app_deploy.go` (`AppHandler`, `AppOps`)** owns the six
  `APP_DEPLOY`/`APP_STOP`/`APP_START`/`APP_STATUS`/`APP_LOGS`/`APP_DESTROY` job
  types (one handler, `CanHandle` over the family, switch on type, like
  `InstanceHandler`). Privileged in the EXPOSE_SET sense: `isPerNodeStream`
  only, fail closed on the shared pool. `parseAppDeployRequest` is the field
  boundary check (refuses `platform` visibility as A5, and `git`/`workspace`
  source as A2); the node-edge validation (image/runtime allowlist, volume
  confinement) is in `jobs.ParseAppSpec`. A `Deploy` error wrapping
  `worker.ErrAppTransient` retries; anything else fails terminally.
- **`internal/jobs/app_pod.go` (`ParseAppSpec`, `AppPodRunner`)** is the pod
  logic. It EXTENDS `service_payload.go` (reuses `validateImageRef`/
  `validateRuntime`), not a sixth launcher. It does NOT use
  `resolveStateVolumePath` — an app ignores any `state_volume_path` and always
  mounts a per-app engine-managed named volume, so the instance resolver's
  `~/.citadel/instances` confinement (citadel-cli#1163) does not touch apps. Every
  engine call goes through the `catalog.ContainerRuntime` seam (the #1041 CI
  guard forbids a literal `exec.Command("docker"/"podman")`), so podman gets a
  real pod (`pod create` + `run --pod`) and docker gets a single labeled
  container with the identical publish/limits/labels (`pod_id` = container id).
  The `aceteam.app*` labels (incl. `host_port`/`health_path`) are the durable
  record: there is NO store, so STATUS/LOGS/DESTROY/redeploy recover everything
  by resolving the container by its `aceteam.app` label (works on both engines;
  only pod stop/start branch). `execFn` is the injectable seam its argv tests
  drive.
- **`cmd/app_ops.go` (`liveAppOps`)** wires the three cmd-only edges the worker
  package must not import: the runtime seam, the gateway (via the SAME
  `liveExposeOps{}.Expose`/`Unexpose` funnel EXPOSE_SET uses, so an app route
  gets the durable exposure record + epoch high-water + restart restore for
  free), and the node signing key. It checks the gateway ref FIRST (transient
  retry) so a not-ready gateway never strands a routeless pod; DESTROY
  Unexposes BEFORE pod teardown; redeploy reuses the existing pod's host port
  (label read) and re-Exposes with `Rotate:false` so the epoch and any link
  token survive.

Load-bearing details a future edit must preserve:

- **The `app-` gateway prefix is reserved** (`gateway.AppExposePrefix`). Only
  `liveAppOps` mints `app-<short_code>` routes (it bypasses the operator
  parsers); `worker.parseExposeRequest`/`parseUnexposeRequest` and the
  `/agent/expose` control path (`cmd/agent_tools.go`) refuse the prefix, so an
  operator can neither shadow nor tear down an app route.
- **APP_DESTROY route teardown is gateway-independent, and the allocator
  reserves durable `app-` routes** (`teardownAppRoute` / `exposedAppRoutePorts`,
  `cmd/app_ops.go`, citadel-cli#1157). `teardownAppRoute` ALWAYS calls
  `liveExposeOps.Unexpose` (no `getProvisionedServiceGateway` guard): with a live
  gateway that drops both the live route AND the durable exposure record, but
  `Unexpose` NEEDS a running gateway. Its "no in-process gateway" error is the
  deliberate UNEXPOSE-job retry signal (`internal/worker/unexpose.go`
  `isNoGatewayErr`), so it must NOT be changed to swallow it; a pod destroyed
  while the worker is gateway-off therefore deletes the durable record directly
  (`config.DeleteExposure` under `exposeOpsMu`) as the backstop, or the route
  re-exposes on the next restart onto a host port a later deploy could reuse.
  Separately, `Deploy`'s allocator folds `exposedAppRoutePorts` into its in-use
  predicate, so a host port still claimed by ANY durable `app-` record (a live
  pod's route, or one that outlived its pruned container) is never handed to a
  new pod. Reusing it would place two app routes on one upstream under different
  visibility policies, letting a visitor authorized for one reach the other.
- **`APP_DEPLOY` is in `unboundedJobTypes`** (`internal/worker/deadline.go`):
  the image pull is opaque-long (no watchdog cap), and unbounded membership
  ALSO puts it on the serialized (exec-1) lane, which is what makes
  `services.AllocateAppPodPort` race-free without a lock. The other five verbs
  are quick and take the default tier. `TestSerializedLaneJobTypes` pins the
  set; extend it there when adding a manifest/lockfile-shaped verb.
- **Host ports come from `services.AppPodPortRange` (18900-18999)**, distinct
  from the apps catalog (8100-8199), the 8200 module block, and the BYOC
  instance range; `AllocateAppPodPort` allocates over an in-use predicate.
- **cgroup limits are preflighted before create** (`rt.PreflightLimitControllers`,
  E2): a rootless-podman node that cannot enforce cpu/memory/pids refuses fast
  rather than running unlimited (DoR §3.7/§6, the highest-probability landmine).
  Every container carries `--cap-drop=ALL`, so an app must listen above 1024.
- **The AEP receipt** (`aep.BuildSignedAppDeployReceipt`, a thin
  `BuildSignedReceiptV2` wrapper) has `action="app_deploy"`, empty
  engine/model/verdict_hash, zero grounding, `input_sha256` = the coordinator's
  `manifest_sha256` (fallback: node-canonical), `output_sha256` =
  sha256("<image_digest>\n<pod_id>"). It gates on `CITADEL_SIGN_AEP_RECEIPTS`
  ALONE (no grounding prerequisite) and fails open.
- **Heartbeat Apps entries** for `aceapp-*` pods ride
  `CollectorConfig.AppPods` (injected from cmd's `appPodListings`, so
  `internal/status` stays free of the runtime/catalog import, mirroring
  Reservations/PinnedServices); the entry `Name` is the short code A7's
  reconcile keys on.

Deliberately deferred (documented, not silent): git/workspace source delivery
and dependency install (A2 runtime images); the coordinator MCP tools + the
`node:apps` API-key scope (A4, aceteam-side; citadel's gate is the per-node
stream); the public relay/ingress + subdomain (A5); placement/tenancy and idle
sleep/metering (A6/A7); GPU app requests; `preflightRuntime` is NOT called (it
is docker-shaped) so a missing OCI runtime fails at `run`, loud not silent;
`--read-only` rootfs and a forced non-root `--user` (the runtime image owns
the non-root user).

### Verified mesh identity + mesh-only transport for cache-transfer (`internal/meshtransfer`, citadel-cli#1068, aceteam#8553 S3.0)

The first, identity-only slice of source-local peer-cache delegation. It preserves
a rename- and IP-reuse-stable device id and owner id through the mesh identity
paths and provides the client-side transport a later cache-transfer flow (S3.1)
will use — but adds NO lease, passcode bypass, Redis credential, cache-serving
change, or HF transfer.

`network.PeerIdentity` / `gateway.MeshPeerIdentity` now also carry `StableID`
(tailcfg.StableNodeID) and `OwnerID` (tailcfg.UserID string). `NetworkServer.WhoIs`
populates them from the WhoIs response the coordination server vouches; the cmd
adapter (`gatewayMeshResolver`) threads them. They are ADDITIVE: `SameOwner` /
`LoginName` are still the gate for org exposures and the #1013 cache-serving gate,
unchanged. `NodeName`/`LoginName` are display values (change on rename); `StableID`
/`OwnerID` are the trust keys, and EMPTY means unverified.

`internal/meshtransfer` is a stdlib-only leaf (injected `PeerResolver` +
`Dialer`; cmd will wire `network.WhoIsPeer`/`network.Dial` at S3.1's first caller —
the client-resolver path is a tested seam today, the standalone-by-design pattern
of `internal/mesh`/`internal/ingress`, not a gap):
- **`meshtransfer.Verify` is the authority for who a target peer is** — fails
  closed on a non-mesh address (a non-mesh RemoteAddr never resolves), resolver
  error/nil, non-same-owner, missing stable/owner id, or a device/owner mismatch.
  A rename that keeps the SAME `StableID` still verifies (name is never a trust
  key). Identity comes ONLY from the resolver, never a header (the gateway's
  `resolvePeer` keys on `RemoteAddr`, so a spoofed `X-Forwarded-For` is ignored).
- **`VerifiedPeer.Client` is the strict mesh-only transport** — dials ONLY the
  verified peer's pinned mesh IP (refuses non-mesh IPs, hostnames — so no public
  DNS — proxies, and redirects), and pins the bootstrapped leaf (rejects any
  other/unverified cert). Request URLs MUST use the mesh IP literal.
- **`meshtransfer.BootstrapPeerCert` verifies identity BEFORE dialing**, then
  captures the peer's self-signed leaf at the TLS handshake to the existing
  status endpoint. `want.StableID` is REQUIRED here (the cert-pin is the
  trust-commitment point), which makes "IP reuse fails closed" unconditional at
  bootstrap; post-bootstrap a different device is also caught by the cert pin.
  Trust-on-first-use is sound because WhoIs binds the mesh IP to the verified
  device and embedded tsnet answers only on ports the node itself `ListenVPN`s.

Test gotcha worth an hour: every `httptest.NewTLSServer` presents the SAME
built-in certificate, so a second test server is NOT a distinct cert — the
pinned-cert-mismatch test mints its own self-signed leaf
(`genSelfSignedLeaf`).

### OpenAI tool calling through `llm_inference` (citadel #603, aceteam #6555)

`executeChatCompletionsAt` (`internal/worker/llm_inference.go` — vllm/
llamacpp/bonsai/unlimited-ocr) forwards `tools`/`tool_choice` on the request
and returns `tool_calls` on the response. `jobs.LLMInferencePayload.Tools`/
`ToolChoice` and `jobs.ChatMessage.ToolCalls`/`ToolCallID`/`Name` carry raw
JSON/strings rather than a typed Go struct, so an engine-specific
`function.parameters` JSON Schema is never lossily re-typed. Absent on a
text-only request, pinned by
`TestLLMInferenceHandler_ToolsRequestByteIdenticalWithoutTools` (asserts key
ABSENCE, not an empty value).

**`executeOllamaChat` (ollama's native `/api/chat` path) now forwards tools
too** — the gap this section used to describe as unfixed. Ollama's own wire
shape differs from OpenAI's in two ways the conversion functions isolate at
the boundary rather than leaking into the rest of this file's OpenAI-shaped
contract: `function.arguments` is a JSON OBJECT on the wire (not a JSON
STRING like OpenAI/this worker's own contract —
`ollamaToolCallsToOpenAI`/`openAIToolCallsToOllama` convert both directions),
and Ollama assigns no `id` to a tool call (a synthetic `call_<n>` is
generated on the way out). `tool_choice` is deliberately NOT forwarded to
Ollama — its support for it is inconsistent across versions/models, unlike
the OpenAI-compatible engines' native support. Streaming differs from
`streamChatCompletions` too: Ollama emits a tool call already complete in a
single NDJSON frame (no per-token delta the way OpenAI's SSE streams
`delta.tool_calls`), so `streamOllamaChat` just keeps the latest non-empty
sighting rather than running it through `toolCallAccumulator`.
`TestLLMInferenceHandler_OllamaToolsRequestByteIdenticalWithoutTools`/
`_OllamaToolsForwardedInRequest`/`_OllamaBufferedToolCallsResponse`/
`_OllamaStreamingToolCallsResponse` pin this half.

**Streaming tool-call deltas are NOT emitted per-chunk** — `StreamWriter.
WriteChunk(content string, index int)` has no field for structured data, and
widening it would ripple through both stream-writer implementations,
`internal/redis`/`internal/redisapi`'s `PublishChunk`, and every existing
caller (the #717 `SwapRecord.Pulled` "guessed field is worse than no field"
tradeoff). Verified against the real consumer before choosing this scope:
`aceteam/python-backend/agents/fabric_client.py`'s `_event_to_chunk` already
reads `tool_calls` off the terminal **`end` event's `data.result`** — exactly
what `bufferedChatCompletions`/`streamChatCompletions` return as
`JobResult.Output` (published via `stream.WriteEnd`) — so this is not a gap
for that consumer today. `streamChatCompletions`' `toolCallAccumulator` merges
the engine's own incremental deltas into one final array before returning it.

### Approved job-template builtins (`RUN_JOB_TEMPLATE`, citadel-cli#1161)

`template_builtin_video_compose.go` is inactive source for aceteam#11481.
`runVideoComposeBuiltin` owns the proposed closed film decoder, declared-basename
binding and media composition core, but has no registry entry; its live dependency
set fails before effects until the pinned v3 card/disclosure renderer lands.
`videoComposeAddDuration` owns the owner-approved total-film duration bound for
both projected cards/chapters and actual timeline accumulation;
`videoComposeCheckOutputDuration` separately checks concat and both encode paths
without turning frame drift tolerance into extra duration allowance. Container
metadata changes remain a separate reviewed design, not part of that bound.
`template_builtin_video_compose_command.go` owns its proposed bounded, separate
stdout/stderr captures and overflow cancellation without changing audio-mix.
`renderPapercraftLandscapeCard` shares the existing capture lifecycle for one
landscape with silent audio; it does not supply card assets. The proposed contract
and remaining activation gates are in `docs/run-job-template-contract.md`.

`cmd.registerAttestedTemplateRunner` registers a builtin whose run is bound to
the node, job and stream organization (`templateRunBinding`; the org comes from
`worker.templateQueueOrg`, never params). For it, `liveTemplateRunOps.Run`
preflights the signer before execution and `signAttestedReceipt` signs a
`run_job_template` receipt whose input_sha256 is the builtin's binding object;
it ignores `CITADEL_SIGN_AEP_RECEIPTS` and never fails open. `local-flow-run`
(`cmd.admitLocalFlowRun`, `cmd.runLocalFlowBuiltin`) is the first: every
refusal precedes the container start, and `localFlowPinnedImage` stays empty
until a release pins the engine image, so it refuses today. It runs only with
`--network none` (`buildLocalFlowRunArgs` refuses any other mode); any
`LocalInference` graph is refused as `llm_unavailable_without_base_url` until
the engine takes an endpoint and a per-run bridge forwarder exists. See
`docs/local-flow-run.md` for the engine contract, binding and activation gates.

`cmd.templateStepLog` owns the bounded RUN_JOB_TEMPLATE step log every result
carries (#1445); `cmd.signTemplateStepsBinding` signs its hash, tied to the
receipt's own signature, with the receipt's key, because the step hash is not a
v2 receipt field. A failed run returns `worker.TemplateRunError`, which unwraps
to the original error. The hash and verifier recipe are in
`docs/run-job-template-contract.md`; tests in `cmd/run_job_template_steps_test.go`.

`cmd/run_job_template_ops.go` remains the workspace/hash/receipt adapter;
`cmd/template_builtin_papercraft.go`, `template_builtin_audio_mix.go`,
`template_builtin_papercraft_scene.go`, `template_builtin_papercraft_scene_v2.go`
and `template_builtin_storyboard.go` own the five production registry entries:
`papercraft-render`, `audio-mix`, `papercraft-scene-render`,
`papercraft-scene-render-v2` and `storyboard-render`. The scene owners
assemble their separately embedded shells and delegate to the same papercraft
capture lifecycle; v2 also validates its embedded theme registry. The render and
audio paths invoke fixed argv directly, never a shell. `papercraft-render` shares
Chromium discovery with
`platform.FindChromium` and the persistent request/response CDP transport in
`internal/cobrowsestream`. Its HTTP target discovery accepts only a complete
512 KiB/64-page reply, pins the debugger WebSocket to the probed loopback port,
refuses redirects and unsuccessful statuses, and closes
the response before returning. See `docs/cdp-target-discovery-bounds.md`; these
limits do not prove aggregate capture memory or native browser acceptance.
`startPapercraftAssetServer` is the browser's
non-forwarding HTTP proxy: its random route serves declared inputs only, while
every other HTTP/HTTPS/WebSocket request fails there and CDP blocks `file://`,
`data:`, `blob:`, WebSocket, and FTP before navigation. Keep Chromium's
`<-loopback>` proxy rule -- allowing ordinary
loopback bypass would turn render HTML into a localhost-SSRF primitive. The
browser also disables non-proxied WebRTC UDP, captures the Paper Trail 10 fps
animation states, and pipes them to a 30 fps ffmpeg encode for both required
stages. `newRenderLimitedCommand` owns the Linux cgroup ceilings inherited by
Chromium, its helpers, and ffmpeg. A rootless launch preflights delegated
`cpu`/`memory`/`pids` controllers, and every child crosses an `env -i` boundary
with only the render allowlist rather than worker credentials. Each launch owns
a random named scope; shutdown stops that scope as well as its process group so
a `setsid` descendant cannot escape, and cleanup failure is a run failure. The
constructor deliberately fails closed on missing systemd launch/cleanup tools
and on non-Linux systems. The Windows process helper is only a compile stub; it
is unreachable behind that non-Linux refusal, not a partial taskkill fallback.
The shared render and audio paths additionally apply the independent
`renderJobWallTimeout`.
Browser cancellation must terminate and wait for the process tree before
profile removal.

**The Chromium profile dir is a short OS temp directory, never nested under
outDir (citadel-cli papercraft profile path fix).** `outDir` is the on-node
RUN_JOB_TEMPLATE attempt workspace (`cmd/run_job_template_ops.go`'s
`templates/<key>/<job_id>/attempt-<32hex>/out`), which is nested deep enough
that a profile dir derived from it plus Chromium's own
`com.google.Chrome.<rand>/SingletonSocket` suffix overflows the AF_UNIX
`sun_path` limit, aborting Chromium with a FATAL `Socket path too long` on
every real dispatch. `runPapercraftRenderBuiltin` allocates `profileDir` via
`os.MkdirTemp("", "pcr-<format>-")` instead (per-format, per-render-unique,
cleaned up through the same `cleanupPapercraftRender`/`removePapercraftProfile`
path as before), while render output still lands under `outDir` unchanged.
The seam is `papercraftRenderDeps.mkdirTemp`, mirroring `removeAll`'s existing
injectable pattern for tests.
`audio-mix` is the portable ffmpeg `amix` plus two-pass -14 LUFS bridge; Paper
Trail's numpy procedural synthesis is deliberately not copied here. The exact
input, param, and output contract is in
[docs/run-job-template-contract.md](docs/run-job-template-contract.md).

The adapter resolves the workspace's absolute path before opening its `os.Root`,
then derives every path given to a builtin from that resolved root identity. This
matters when the configured workspace itself is a symlink: retargeting the
symlink after staging must not redirect what the builtin consumes. Inputs are
staged and hashed in a read-only snapshot and re-hashed after execution. Returned
output paths are relative to an already-open per-attempt `out` root, not merely
checked against the whole workspace. Each delivery uses a random 128-bit attempt
namespace because the watchdog can release the serialized lane before an
uncooperative handler goroutine exits; a retry must never reset paths that the
orphan still owns. Staging, verification, and output hashing check cancellation
between I/O operations, and failure paths join cleanup errors instead of hiding
retained state. `jobs.MaxTemplateInputFiles` and the code-owned limits beside
`liveTemplateRunOps` cap declared inputs at 128/4 GiB and retained outputs at
16/8 GiB. Successful attempts carry a completion marker and are swept after the
fixed seven-day lazy-read window; an attempt retaining `inputs` is active or
incomplete and is never swept. In `internal/worker/deadline.go`,
`RUN_JOB_TEMPLATE` deliberately remains in `serializedLaneJobTypes` while using
the long-tier watchdog fallback; lane selection and deadline selection are
separate decisions.

The schema gate is not the builtin decoder. `walkClosedSchema` requires an
explicit type at every `properties`/`items` binding site, while each builtin
separately uses `decodeBuiltinParams` for exact-key decoding. Preserve both
layers: Go struct decoding is
case-insensitive, so replacing the builtin decoder with `json.Unmarshal` into a
struct reopens the alternate-case bind hole even if today's approved schemas are
closed.

## Important Implementation Notes

### Passcode lockout transactions (citadel-cli#1395)

`nodevault.withLockoutFile` owns cross-process lockout state transactions.
Failure/success/reset updates lock a persistent sidecar, not the atomically
replaced YAML inode. `Lockout.Attempt` and vault unlock/rotation keep secret
checks outside that OS lock and refuse unavailable accounting. `Lockout.Status`
reports unavailable state explicitly; only the local-presence `Lockout.Reset`
may discard unreadable/corrupt history and its untrusted verification anchor.
See `docs/nodevault-cross-process-lockout.md` for the mixed-version, ownership,
publication-review and native-platform boundaries.

### HPC profile: job-scoped, API-only worker (aceteam#12715)

`cmd.resolveProfileSelection` owns profile selection (`--profile` /
`CITADEL_PROFILE`; a disagreeing pair or an unknown name is refused, so a stray
`CITADEL_PROFILE` makes every command exit 2 on an ordinary host).
`cmd.hpcEarlyRefusal` runs from `Execute` before cobra dispatches and refuses
any command path that `cmd.hpcProfileAllowsCommand` (the positive list) does
not name, including commands with their own pre-run. `cmd.applyRunProfile`
installs the profile for the allowed ones. `hpc.ResolveLayout` decides the
job root from `SLURM_JOB_ID` (plus `SLURM_RESTART_COUNT`) under
`--hpc-state-root` / `CITADEL_HPC_STATE_ROOT` or `TMPDIR`, refusing missing or
ambiguous input; `hpc.Prepare` owns the owner-only checks, including refusing
a state base or ancestor that group or other can write without the sticky bit. `hpcscope.Install`
makes the layout authoritative through the one-shot production scopes
`platform.ScopeProcessDirectories` and `network.ScopeProcessStateDirectories`
(test fixtures still win), and calls `nodeidentity.DisableLegacyReadThrough`
so a shared home's key is never adopted. `internal/hpcscope`'s
two-allocation subprocess test pins that no resolved path leaves the job root.
`runWork` hands off to `runHPCWork` before anything else; the HPC worker is a
separate positive list (`newHPCRunner`, `hpcQueueNames`), not gates inside
`runWork`. `llm_inference` routes only through `hpcEngineBackends` (the job's
own engine port, no default-port fallback). `hpc_work_tripwire_test.go` lists
the entry points it must never reference (it follows the named `work.go`
helpers and resolves import aliases), `hpc_work_listen_linux_test.go` asserts
the production entry opens no listener, and `hpcTemplateBuiltinPolicy` owns
which template builtins run.
`cmd.enrollHPCNode` owns non-interactive enrollment (aceteam#12717): it
resolves labels with `hpc.ResolveLabels` (the platform's strict label schema,
so a missing Slurm value refuses before the token is read), generates the
job key and CSR, then `hpc.ReadTokenFile` (opened O_NOFOLLOW and non-blocking,
judged on the descriptor, removed only if the path still names it), and
persists the response into the job-local `config.yaml` and identity store.
`hpc.VerifyLeafKey` requires a leaf for the job key; any local failure after
the server accepted the token makes a bounded best-effort deregister.
`hpcShutdown` owns exit ordering: on the drain signal (SIGUSR1) stop claiming,
wait up to `--hpc-drain-timeout`, deregister, cancel; SIGTERM, including one
that arrives during the drain wait, deregisters at once. Deregistration runs
once on every exit path after enrollment.
Approve-on-arrival (aceteam#12717): with `--org` (`--hpc-org` on `work`) and no
token file, `enrollHPCNode` calls `hpc.Client.EnrollByApproval`, which owns the
create/poll flow (poll interval floored at 2s, jittered, 10m default via
`--hpc-approval-timeout`; denied, expired and timeout exit non-zero). The poll
secret stays in that call's memory. A token file wins when both are given. A
stop signal during the wait cancels it (`hpc.ErrApprovalInterrupted`, exit 0,
nothing to deregister). `JobSpec.Normalize` requires wall time to exceed the
approval wait plus the drain lead. Server routes are not built yet.
The launcher (aceteam#12718): `hpc.JobSpec.Normalize` validates every value
`hpc.RenderSbatch` writes (golden in `internal/hpc/testdata`), and `citadel hpc
launch`/`setup` run on a login node with no profile. `hpc.Supervisor` owns the
job body `citadel hpc run`: engine on a per-job 127.0.0.1 port in its own
process group, `/v1/models` readiness, then the worker as a child
`citadel work --profile hpc` with `CITADEL_VLLM_HOST_PORT` set (that env var,
resolved at process init by `services.resolveVLLMHostPort`, is the adoption
seam; the adoption record needs a numeric node id). `hpc.reservedFlag` owns
the vLLM flag refusal (abbreviations, underscore spellings, `--config`), and
`EngineSpec.Command` appends the fixed flags last. `hpc.WaitModelsReadyOwned`
with `hpc.CheckListenerOwner` refuses a port held by another uid before any
probe. `Supervisor.Run` keeps the first signal's deadline and exits non-zero
for a worker error or kill. `status.filterVisibleGPUsWithUUIDs` maps UUID and
MIG entries through `nvidia-smi -L`; `hpc.TensorParallelFor` falls back to
`SLURM_GPUS_ON_NODE`. `hpc.companionPins` owns the extra pins installed with vLLM
(transformers<5 through 0.11.x); `--check` refuses a venv without them. The
version probe parses one sentinel line, since warnings share the output. Signals forward to the
worker; the engine group is stopped on every exit path. Only `--runtime venv`
runs; `hpc.ParseRuntime` refuses the reserved ones.

### Manifest Loading
`cmd/manifest.go:findAndReadManifest()` is the authority. It is an **indirection**,
not a search path: it reads `<ConfigDir>/config.yaml` for a `node_config_dir` key
and loads `citadel.yaml` from there, falling back to `~/citadel-node/citadel.yaml`
(and self-healing the config) when the key is missing. It does NOT consult the
current directory, and it does not look for `/etc/citadel/citadel.yaml` directly —
`/etc/citadel` only enters via `ConfigDir()` (see below), and only for root.

Read the function for the exact order; do not re-copy it here. A restated
algorithm is what went stale before.

### Status-server routes: mesh origin is not an identity (#5028, #1305, #1318)

The status server's plaintext listener (LAN bind plus the tsnet VPN listener)
hands `status.Server.AddRouteRegistrar` callbacks `requireAgentCaller` (a
mesh peer the PeerVerifier vouches for, or a valid org token); no gate there
trusts a `100.64.0.0/10` source by itself, and
`TestRouteRegistrarGateDoesNotTrustMeshOrigin` pins that. Even so, a same-owner
peer is not a coordinator. A route that mutates node state, runs code, or reads node
content belongs on the mTLS control listener: register it with
`status.Server.AddControlRouteRegistrar`, which hands it `requireCoordinator`
(a verified fabric-CA coordinator client cert). Have the package's plain
`RegisterRoutes` serve a fail-closed 403 stub on the old path (see
`internal/workflow/server.go`, `internal/provision/handler.go`,
`internal/rag/server.go`). The control listener only starts when the fabric CA
bundle loads, so on a CA-less node a moved route is simply unavailable; that is
the intended fail-closed direction. (Constructing it also needs the verifier
and the control server cert.) Check callers before moving a route, in aceteam
as well as in this repo's own CLI commands. Wire both sides with
`cmd.registerControlOnlyAPI`, whose test pins which listener each side lands on.

A coordinator cert does not override the operator's permission toggles: a
control route for a toggled surface also takes that permission, read strictly
per request, as its extra gate (`registerRAGControlAPI` and
`registerProvisionControlAPI` own this for `/rag` and provisioning), and
`/ssh/authorized-keys` takes it through `status.ServerConfig.SSHDeployAllowed`,
where nil refuses.

`status.Server.bindAddr` owns the plaintext listener's bind: loopback by default,
all interfaces only on the explicit `cmd.statusBindLAN` opt-in (logged loudly at
start); mesh reachability comes only from the `AddListener` VPN listener. The
`/agent/*` table is `status.Server.agentRoutes`: its `sensitive` routes (logs,
config, log level, resubscribe, worker restart) answer a flat fail-closed 403
on the plaintext listener (`agentMovedToControl`) and are served for real by
`registerAgentControlRoutes` behind `requireCoordinator`; the read-only routes
use `requireAgentCaller`, which admits only a mesh peer that
`cmd.meshPeerVerifier` (WhoIs: same owner, stable device and owner id) vouches
for, or a valid org token. Neither a CGNAT source nor loopback is an identity
(the exposure relay and the gateway dial loopback for remote callers), and a
forwarding header voids the mesh branch. `cmd.platformTarget` refuses a
platform exposure that would forward to loopback on the node's own status or
control port. Change a route's class in that table, not at the registration
sites.

`status.Server.ControlTLS` reports the public certificate held by the active
control listener, using the same immutable DER snapshot as its TLS config.
Changing certificate files takes effect only after listener restart. The API
heartbeat emits this as `control_tls.cert_pem` through its cached provider;
disabled or stopped listeners omit it, and legacy direct Redis never emits it.
This is authenticated-device evidence through the platform's existing relay
HMAC envelope, not a device-origin signature. No control transport consumes it.
After device-grant registration, `cmd.linkDeviceEnrollment` completes the
server's reserved registration proof through the existing device link route;
link refusal must propagate before enrollment can report success (#1344).
`cmd.linkDeviceEnrollmentGated` decides when a link failure is fatal: only a
definite refusal (`nexus.DeviceLinkRefusedError`: a 4xx, or a 200 without
`success:true`) from a server whose `/api/version` reports at least
`deviceLinkEnforcedFrom` (v1.520.0, aceteam#11743, the first release that
creates a missing device configuration). A transport error or 5xx is retried
once, then reported. A refusal from an older server, or one whose version
cannot be read, is also reported; enrollment continues in both cases (#1350
tracks linking such a node later). A fatal refusal runs
`rollbackEnrollmentCredentials`, which removes only the node-file fields this
enrollment wrote, and only while that file still holds this enrollment's own
credential. Never replace it with `clearSavedConfig`: that relogin wipe also
drops operator keys and a prior enrollment's credentials.
Control Center passes the approved modal's `deviceCode` into its connect
callback and gates both success display and worker startup on completed linking.
The public link request uses that grant and the server's reserved used
registration-key proof; it sends no device bearer and needs no token-scope
expansion. If `init` obtains a fresh grant while already connected, its link
can refuse the old registration: run `citadel logout && citadel init` to
register through a fresh reservation. Saved credentials alone never establish
completed device binding; the link response must confirm it.

`cmd.enrollDevice` (`cmd/enroll_core.go`, #1867) owns the non-interactive
enrollment sequence: it never prints, prompts or exits, saves to the explicit
`enrollOptions.ConfigDir`, and keeps grant secrets out of its result,
callbacks and errors (`redactEnrollError`). It is single-flight per process,
refuses a machine with saved mesh state unless `ForceNew` (which then forces the
new key past the saved state), and passes its resolved control URL to connect
instead of setting `nexusURL`. A failure after the save and before the link is
sent disconnects and rolls back this grant, restoring the values the save
overwrote (`rollbackEnrollmentCredentialsRestoring`); link outcomes keep
`linkDeviceEnrollmentGatedWith`'s rules. Cancellation is honored until the link
starts; a started link completes. `citadel enroll` is a terminal wrapper over it
(`terminalEnrollDeps` keeps the QR UI and the name offer); `init` does not use
it yet.

### Two ActualState reporters, two different module sets (#733)

A node ships `ActualState` to the control plane from TWO independent paths.
Both are wired in `cmd/work.go`, and (since #739) both now share the SAME
enumeration authority — the **lockfile** (`catalog.LoadLockfile`) — but still
differ in how they fill in per-module health:

- `nodestate.BuildActualState` decides the report the 60s `nodestate.Emitter`
  sends. It enumerates `lf.Modules` directly and determines health via a live
  `ModuleInspector.Inspect` per entry. No lockfile means it returns early with
  an EMPTY module list, and the control plane's ingest writes zero module rows.
- `liveModuleOps.ListInstalled` (`cmd/module_ops.go`) decides the report the
  reconcile loop sends and enumerates candidates for explicit tombstones in
  the reconcile engine (`internal/reconcile`). It also enumerates
  `lf.Modules`, then consults the manifest `services:` list ONLY to read the
  durable stopped marker (`Service.DesiredStatus`) for health, falling back to
  a live container check when the manifest doesn't have the entry.

**The consequence that bites:** a node running services with no lockfile entries
(started by `citadel run`, provisioned by `citadel init`, or any embedded engine
brought up outside the module system) reports fine and still shows up as "has
not reported any modules" upstream, so that message says nothing about whether
the node is healthy or reporting. Check which path you expect to carry the data
before concluding a node is silent.

**Why this scoping matters more than it looks (#739, fixed):**
`liveModuleOps.ListInstalled` used to enumerate the manifest `services:` list
instead of the lockfile — every embedded/catalog service in `citadel.yaml`
counted as "installed" to the reconcile engine, whether or not the module
system ever installed it. The previous `internal/reconcile.Reconcile` treated anything in
`actual` but not in the control plane's `desired` set as drift to UNINSTALL, and
that check was NOT the empty-desired-set full-wipe guard in
`internal/reconcile/loop.go` — that guard only fires when desired is entirely
empty. The FIRST non-empty desired state (even a single module) would have torn
down every OTHER manifest service alongside it: install/uninstall + drop from
the manifest + delete lockfile entries + remove materialized compose/env files.
Latent (nothing wrote durable desired rows at the time), but real the moment
something does. `TestOneDesiredModuleDoesNotWipeManifest`
(`cmd/module_ops_test.go`) pins the fixed contract directly against
`reconcile.Reconcile`.

**Every real install path must call `catalog.UpsertLockEntry`, or it's invisible
to converge.** The "present in lockfile ⇒ module-installed" direction only holds
if every code path that genuinely installs a module also records it: `citadel
module install <source>` (`cmd/module.go`, external git sources), `citadel
module update` (`cmd/module_update.go`), the reconcile engine's own `Install`
(`cmd/module_ops.go`), and `citadel catalog install <name>` / `citadel module
install <catalog-name>` (both funnel through `runCatalogInstall`, `cmd/catalog.go`
— this one was MISSING the lockfile write until the #739 follow-up that added
`recordCatalogModuleLock`; pre-#739 that gap was harmless because the manifest-wide
scan papered over it, but post-#739 it meant a catalog-CLI-installed module was
invisible to `ListInstalled`, so a later MODULE_SET retargeting it by name would
uninstall+reinstall instead of converging as a no-op — `TestCatalogInstalledModuleNoLongerReinstallsOnRetarget`
pins the fix). If you add a new install entry point, it needs this too, or this
same gap reopens under a new name.

**Residual, accepted gap:** even with every path wired, the reverse direction
isn't airtight — every write above is best-effort (a failed lockfile write is
logged, not fatal, so the install/compose-up still proceeds). A false negative
here means `ListInstalled` under-reports a genuinely module-installed service,
which the engine resolves with a harmless idempotent re-`Install`, not an
uninstall of something else — the direction of error this scoping fix cares
about. Hardening those writes to be non-best-effort is a documented,
low-priority follow-up, not part of #739's fix.

**MODULE_SET `absent` on a lockfile-less service is a silent no-op.** In
`internal/worker/module_set.go`'s `scopeToSingleModule`, a `desired_status:
absent` (remove) targeting a service with NO lockfile entry — an
operator-run/embedded service, or any install path that hasn't recorded one —
now converges to an explicit tombstone + empty actual = an empty plan, rather than
the old compose-down/deregister/cleanup. This is the safe direction (nothing
gets destroyed that reconcile doesn't recognize as its own), but it means a
remote "remove" request for such a service does nothing and reports success.
`TestModuleSetAbsentNoOpForUnrecordedService` (`internal/worker/module_set_test.go`)
pins this.

Reporting is on the observability path, never the apply path. The full-wipe
guard in `internal/reconcile/loop.go` refuses the destructive converge and still
reports, deliberately leaving `AppliedRevision` empty because nothing was
applied. `TestRefuseFullWipeReportOmitsAppliedRevision` pins that.

### Local module supervision (citadel-cli#2535, first slice)

`supervise.Prober` owns the health probes (http and tcp dial loopback only with no proxy
or redirect; command is an argv through a `CommandRunner`, `ContainerCommandRunner` for
the runtime seam) and fails closed on any error, timeout or missing seam;
`HealthCheck.Validate` decides what a check may name. `supervise.Supervisor.Step` owns
the restart decision per `RestartPolicy`, the burst budget (`Backoff`, reset by
`HealthyResetAfter` of healthy uptime, lifetime `RestartCount` kept), the crash record
and the immediate, rate-limited unresponsive push. A container target must run with the
engine restart policy `no`. Nothing wires it yet: the wire fields wait on the control
plane freezing the proto field numbers. Tests: `internal/supervise`.

### Provenance-scoped uninstall + the WhatsApp bridge as a module (citadel#624 Part 1)

`reconcile.Reconcile`'s tombstone branch (`internal/reconcile/engine.go`)
proposes `ActionUninstall` only when an explicit `absent` assignment matches the
installed module's source and its `ManagedBy ==
reconcile.ManagedByDesiredState` (`"desired-state"`). A missing desired row
does not authorize removal. An UNSTAMPED entry — every
pre-#624 lockfile row, an operator/catalog CLI install
(`recordCatalogModuleLock` leaves it empty), an embedded engine, the bespoke
bridge — is never removed by a tombstone, even in a non-empty desired set. It is NOT immune to
all change: a desired assignment that NAMES it still adopts/replaces it in place
(`liveModuleOps.Install`'s update-in-place teardown is gated on
`hasService(manifest, name)`, the manifest, not on provenance — that is how
bespoke→module adoption works). The guard covers only explicit tombstone removal. This
is the aceteam#4273 blast-radius fix: a single-row desired assignment can no
longer tear down every OTHER module-recorded service. It is DISTINCT from
the empty-desired full-wipe guard (`loop.go`), which fires before `Reconcile`.
Only `liveModuleOps.recordLock` (the desired-state/MODULE_SET converge path)
stamps `ManagedByDesiredState`; `ListInstalled` plumbs `LockEntry.ManagedBy` onto
`InstalledModule.ManagedBy`. **Consequence to know: a MODULE_SET `absent` for an
UNSTAMPED service is now a silent no-op** (the same safe direction as the
lockfile-less no-op already documented above). Pinned by
`TestReconcileDoesNotUninstallUnstampedModule` (engine, direct), the extended
`TestOneDesiredModuleDoesNotWipeManifest` + `TestBridgeDesiredDoesNotUninstallUnstampedSibling`
(`cmd`), and `TestRecordCatalogModuleLockEntryShape` (asserts the CLI path stays
unstamped).

Supporting the bridge becoming a first-class module (catalog entry
`whatsapp-bridge` in `aceteam-ai/citadel-services`, D2):
- **`config[].carry: true`** (`internal/catalog`, alongside `generate:`): a value
  the node CANNOT re-mint (minted out of band — the bridge admin API mints
  `TENANT_*`). `resolveConfig` AND `CarryGeneratedConfig` reuse a persisted carry
  value so it survives update-in-place (which deletes `<name>.env`); unlike
  `generate:`, a carry var with nothing persisted stays unset, never fabricated.
  The `resolveConfig` reuse (not just `CarryGeneratedConfig`) is what covers the
  bespoke→module TRANSITION install, where `CarryGeneratedConfig` never runs
  (service not yet in the manifest). `TestModuleSetBridgeReassignCarriesAdminAndTenantKeys`
  / `TestCarryVarReusedOnNonTeardownInstallPath` pin both classes.
- **`health_check.compose_service`** (persisted as `LockEntry.HealthComposeService`):
  `ListInstalled` resolves such a module's run-state via `docker compose -p
  <project> ps <service>` (the generic form of `bridgeContainerRunning`), because
  its real container is `<project>-bridge-N`, not `citadel-<name>` — which the
  default `isRunning` check never matches, so it would report STOPPED forever and
  drive a redundant `ActionStart` every pass. `TestListInstalledBridgeHealthViaComposeService`
  asserts the converged plan is EMPTY.
- **Synthetic-row decorator** (`whatsapp.AttachBridgeModule`, called by BOTH
  `nodestate.AppendBridgeModule` and `reconcile.ProtoProvider.Report`): once a
  real lockfile-derived bridge row exists (matched by `Source`), the Phase-A
  endpoint facts attach to THAT row (and adopt its compose-probe Status/Health,
  never overwriting a converge ERROR) instead of appending a duplicate synthetic
  row the upsert-by-source ingest would flap on. Pinned in both reporter tests.
- **D5 delegation** (`deployWhatsAppComposeOnce`, gated on `bridgeModuleInstalled()`):
  when a lockfile entry exists the module system owns the compose lifecycle, so
  the bespoke git-clone+`compose up` is skipped (env still persisted); the bespoke
  deploy is the fallback for lockfile-less/old nodes only.

### CI runner role: native module, supervisor, handoff socket (citadel-cli#1536, S1 of #1532)

Three processes, three accounts. The desired-module row keyed `ci-runner` is a
NATIVE module: `liveModuleOps.Install/Uninstall/Start/Stop/ListInstalled` route
it to `cmd/ci_runner_module.go` before any catalog resolve or manifest lookup,
and its "install" is only a lockfile entry stamped `ManagedByDesiredState`
(so an explicit `absent` really removes it) plus a stopped marker beside the
lockfile. `cirunner.ParsePolicy` owns the flat config keys and refuses unknown
ones. `cirunner.Controller` (started by `startCIRunnerController` in the
worker only) reads that record every pass, asks the broker for one JIT config
per warm slot (`redisapi.MintCIRunnerJIT`, which bypasses `doRequest` because
that debug-logs bodies), and hands it to the supervisor over the handoff
socket. `cirunner.Supervisor` runs as root under a root-owned unit, separate
from the dedicated unprivileged CI job account. It drops to that account for
every Podman operation and starts one attached,
`--rm` runner container per slot through the `ContainerRuntime` seam
(`cirunner.BuildRunArgs`); the JIT config reaches the container on stdin only
(`handoffScript`), never argv, env flags, the engine's stored config or disk.
`cirunner.Secret` redacts every rendering.

Fail closed: the supervisor builds its runtime with `cirunner.PodmanRuntime`
(never auto-detection, which can fall back to docker) and its `Preflight`
(the firewall marker, `CheckRuntime`'s cgroup delegation check, the engine
socket) gates every arm. `cirunner.RenderRuleset` confines EVERYTHING the CI
account and its subordinate uids send, not the slot's own network, because a
job can start sibling or host-network containers through the engine socket;
`TestFirewallEnforcesInNetns` applies it in a throwaway namespace (root, opt-in
env). The root-owned firewall oneshot is required before the CI account's
user manager can start, including at boot. The handoff socket is root-owned,
0660 with a dedicated group and checks the client uid (`SO_PEERCRED`); `Call`
checks the server uid before sending JIT. Each job and supervisor start reset
the complete job account, its home, runtime, Podman resources and slot work
area before the next JIT can be minted. A failed reset keeps the supervisor
unready and a visible unreconciled slot. Pilot capacity is one job. The
heartbeat `ci` block is
`ciStatusFrom`; `TestCIShapeParity` pins the per-job facts the savings ledger
consumes. `thermalState.evaluate` owns the thermal guard: a hot reading pauses (no new slot, idle registrations released,
busy slots finish; never a kill), only consecutive cool readings from the
sensors that tripped lift it, an absent reading never counts as cool, and a
`required` guard with no CPU sensor refuses the role. `ReadCPUPackageTemp`
decides which sysfs sensor is the CPU package. The S0 server has no `paused`
state, so `ciStatusFrom` reports it as draining or disabled with
`pause_reasons`. Container jobs (`container:`) and `ports:` plus localhost access to
service containers are not supported by this layout; `docker exec` against a
service container is.

On Windows (#2551) the same Linux container slots run in the dedicated
`citadel-ci` WSL2 distro. `cirunner.WSLHost` owns that distro's lifecycle:
the supervisor still resets the account in place after each job, while the
controller's `Reimage` hook replaces the whole distro with a fresh import of
the retained signed image on every supervisor start, failed reset
(`ResetFailedReason`) and disable, and `Remove` unregisters it once the module
is absent. `WSLHost.HostState` answers from local files first, so a Windows
worker without the module never starts `wsl.exe`. Linux passes no hooks.
In NAT mode the guest cannot see the host's LAN, so `cirunner.RefreshWSLEgress`
pushes the host's on-link prefixes (`HostOnLinkPrefixes`, normalized by
`NormalizeHostOnLink`) into the distro's `HostOnLinkPath`, which the in-distro
firewall merges on every application (`cirunner.ReadHostOnLink`, a damaged file
fails closed), then probes as the CI account. It runs before every supervisor
start (`WSLHost.Egress`) and every arm (`EgressGuardedClient`); a failure
refuses the arm. It never touches `.wslconfig` or another distro.

A Windows node is a shared desktop (`ControllerConfig.SharedDesktop`):
`cirunner.evaluateOwner` refuses the role unless the policy sets a positive
`guards.owner_active.idle_minutes` and `cirunner.UserIdle` (input idle time
only, no reading from session 0) answers, and pauses like the thermal guard
while the user was active within that threshold. Its pause reason carries a
fixed word and no time. On other nodes that guard is carried, not enforced.

### GPU Detection
Status command detects NVIDIA GPUs using:
1. `nvidia-smi` command output parsing
2. Falls back to checking `/proc/driver/nvidia/gpus/` directory
3. Displays "No GPU detected" if neither method succeeds

### Service Management
Services are started with `docker compose -f <path> up -d` — **no `-p`**. Compose
therefore derives the project name from the compose file's directory basename
(`services`), so every service shares ONE project rather than getting its own.

**Every checked-in `services/**` compose image is registry-qualified
(citadel-cli#1188).** Rootless Podman deliberately refuses short image names
when the host has no `unqualified-search-registries`; Docker's implicit
Docker-Hub resolution hid that defect. Pullable Docker Hub images therefore use
`docker.io/...`, while a compose-built local image uses the explicit
`localhost/...` storage namespace. `services.TestCheckedInComposeImagesAreRegistryQualified`
walks the whole service tree and owns this invariant, including the rule that a
`localhost/` image must have a sibling `build:` declaration.

`cmd.checkManagedServiceHealth` is the shared expected-state decision used by
`citadel status` and `citadel doctor`: a manifest service defaults to expected
running, while `desired_status: stopped` requires that no managed component or
native alternative remains running. A missing compose
file, absent container/native process, non-running container, or failed status
probe is unhealthy and makes doctor exit non-zero; an explicit native service
does not require a compose file. For a multi-container compose module, every
non-profiled service key must have a running container; a stack with only some
components running is explicitly partial and unhealthy for either desired state.
Profile-gated services are not expected because citadel does not enable profiles.
The native fallback
applies only to a single-service compose file, so one native socket cannot hide
a failed sibling component. Keep both operator surfaces routed through this one
decision so a failed compose-up cannot be red in one and silently stopped in the
other.

That is deliberate (#528): the per-service `-p citadel-<name>` form is legacy, and
`removeLegacyCitadelProject` (`cmd/service.go`) exists solely to clean up
containers left behind by it — a pinned `container_name` owned by another compose
project makes `up` fail, and `--force-recreate` does not clear a cross-project
name conflict.

**The consequence that bites:** a bare `docker compose ps` in a service's
directory is scoped to the shared project, not to that service, so it lists
sibling services too. Anything reasoning about "is THIS service up" must filter
by the service keys declared in its compose file rather than trusting project
scoping — see #692, which this stale doc helped hide.

**The vLLM endpoint has two explicit owners (citadel-cli#1076/#1167/#1186).**
`services.resolveVLLMHostPort` and `services.resolveVLLMHost`
(`services/ports.go`) own the process-level environment fallback and validation
rules. Their tests pin the exact defaults, including the IPv4 loopback literal
needed by an IPv4-only managed vLLM bind. `externalengine.VLLMEndpoint` owns the
active routing endpoint: it gives an adopted record precedence over that
process-level configuration. Consumers that must follow adoption use that
function. Native lifecycle readiness is the deliberate exception:
`internal/services.serviceDialHost` uses the process-level host because external
adoption short-circuits before native startup/readiness. Preserve those ownership
boundaries rather than copying endpoint rules into consumers.

**Adopt an already-running EXTERNAL vLLM instead of launching one — even with NO
docker runtime (citadel-cli#1081 + #1084, aceteam#9945).**
`status.AdoptableExternalEnginePort` (the allowlist — vLLM only) +
`status.OpenAICompatServing` (the probe) are the authority. The consequence: a
`SERVICE_START vllm` (or a boot-time start) on a box where an external OpenAI-compat
engine already answers `GET /v1/models` on `services.VLLMHostPort` and citadel has NO
managed `citadel-vllm` container running means ADOPT (report success, do not launch),
never start a competing container on that port.
`internal/jobs.ServiceHandler.adoptedExternalEngine` is the SINGLE shared decision;
`maybeAdoptExternalEngine` wraps it for the docker branch of `serviceStart`, and
`serviceStatus`/`serviceStop` consult it too (see below); `cmd.maybeAdoptExternalEngineOnStart`
mirrors it for `startService` (the boot / `citadel run` path). Advertise + dispatch
were ALREADY handled by #1076 (`enginePortIfRunning` → `IsNativeServiceServing` → the
`CITADEL_VLLM_HOST_PORT` probe → `DiscoverModels`, and `llm_inference`'s
`baseURLs["vllm"]`; none of which reads `desired_status`), so this is only the
"don't launch a competing container, and don't fight an externally-managed one" half.

Rules that are load-bearing and easy to get wrong: (1) adoption is scoped to the
docker KIND — if the manifest does NOT pin `type` AND the vendor `vllm` CLI is on
PATH, `resolveKind` returns "native" and the pre-existing #649
`IsNativeServiceServing` short-circuit already skips the launch (a `type: docker`
entry pins docker regardless of PATH, so it reaches this branch); (2) **#1084 fixed
#1083's docker-reachability gate.** #1083 DECLINED adoption whenever the container
runtime was unreachable — which meant a docker-less appliance (vendor vLLM under its
own systemd on `CITADEL_VLLM_HOST_PORT`) errored on `SERVICE_START vllm` instead of
adopting. Ownership (`ourContainerRunning`'s two-state return / the `runtimeAvailable`
seam) now DECLINES adoption ONLY when the runtime is reachable AND our own container
is running (`determinable && running` — "the thing on this port is ours"). An
unreachable runtime no longer declines: a box with no container runtime cannot be
running our container, so a live OpenAI-compat engine there is necessarily external
and is adopted. Consequence for hermeticity: post-#1084 the external probe fires on
a neutered-PATH box, so a docker-branch unit test that must not hit the real
resolved vLLM endpoint (a dev box may serve a real vLLM) injects the probe via
`externalEngineServingFn` (jobs) / the `servingCheck` seam (cmd) — `newModelTestHandler`
seams it to "nothing serving" for exactly this reason. TCP reachability is necessary
but not sufficient: the body must decode as OpenAI-shaped `{"data":[...]}` (an empty
list still counts — a live engine with no model loaded, consistent with
`DiscoverLocalEngines`). (3) **`SERVICE_STOP`/`SERVICE_STATUS` now treat an adopted
engine as external (the #1083 follow-up #1084 closed).** For an adopted vLLM,
`serviceStatus` reports `running:true` + "externally managed" sourced from the
`/v1/models` probe (not a citadel container that doesn't exist), and `serviceStop` is
a clear no-op ("externally managed … not stopping", `running:true`) instead of
consulting/compose-downing a nonexistent container. A remote `SERVICE_STOP` still sets
the durable `desired_status: stopped` marker first (operator intent), but that does
NOT stop advertising — the #1076 advertise path never reads `desired_status`; a
requested model the external engine doesn't serve is logged as a mismatch and adopted
anyway (launching would collide on the port). No feature flag — adoption only fires
when something is genuinely serving OpenAI-compat on the resolved port.

**The NATIVE analogue: a host-systemd-managed native engine is reported, not
falsely stopped (citadel-cli#1144).** The stock ollama install runs as a host
`ollama.service` (`User=ollama`, `Restart=always`), which citadel did not start
and cannot stop (EPERM / relaunched in 3s). `services.classifyExternalSupervisor`
(`internal/services/external_supervisor.go`, pure core over two cgroup strings;
the `/proc` read is Linux-only, `_linux.go`/`_other.go`) OWNS the rule: a native
engine's live process is externally managed when its LEAF-owning systemd unit is a
`*.service` OTHER than this process's own (`/proc/<pid>/cgroup` vs
`/proc/self/cgroup`). The self-comparison is load-bearing — a citadel-STARTED
engine is a child in citadel's own unit, so from inside `citadel work` it matches
self and is NOT external; the leaf-owning rule (stop at the first `.service` OR
`.scope` walking up) is what keeps a graphical-terminal `.scope` from being
misattributed to `user@<uid>.service`. `StopNativeService`
(`native_stop.go`) returns the `ErrNativeExternallyManaged{Unit}` sentinel on its
no-pidfile fall-through BEFORE `stopMatchingProcesses` signals anything (the
citadel-owned verified-pidfile path is unchanged); both stop call sites —
`serviceStop`'s native branch (SERVICE_STOP) and `stopSingleService`'s new native
branch (`citadel stop`, previously compose-only and thus a false success) — map it
to `services.ExternallyManagedGuidance` (a clear no-op, `running:true`, "run
`systemctl stop <unit>`"), never a doomed kill. **Known gap:** a native engine
`citadel work` started as a child, stopped from a SEPARATE shell `citadel stop`,
is reported external (pointing at `citadel-worker.service`) because the pidfile
lives under invoker-scoped `ConfigDir()/run` and is invisible cross-context — an
honest "this CLI can't stop it" rather than the prior silent false success.
launchd/SCM detection is a documented follow-up (Linux-only today).

### WhatsApp bridge deploys must pull (#718)

The bridge compose pins a FLOATING tag, so `docker compose up -d` alone can never
upgrade it: with that tag already present locally, compose sees an unchanged
config and an unchanged image ID and does nothing, while `whatsapp.Provision`
went on to report `already_linked` success on the stale image. `startBridgeStack`
(`cmd/whatsapp.go`) owns the rule: pull the `bridge` service, then up. The pull is
best-effort (a node without `docker login` still serves its cached image) but
never silent: `whatsapp.ProvisionDeps.BridgeImageID` samples the RUNNING
CONTAINER's image before and after the deploy, and `ProvisionResult` carries
`Upgraded` + both IDs + `ImagePullError`. On the ORDINARY (non-force) provision
path the `status` string keeps its two original values (`provisioned` /
`already_linked`) — the aceteam backend branches on `status == "already_linked"`
by equality, so the #718 image-change signal is additive (`Upgraded` + the two
IDs), never a new status. `TestStartBridgeStackPullsBeforeUp` pins the argv.

**The FORCE upgrade path (#1124, aceteam#10220) is the one case that emits the
third value `status: "upgraded"`.** A `WHATSAPP_PROVISION` payload with `force:
"true"` (a truthy STRING, as the aceteam PR #10226 sends it —
`payload["force"]="true"`, omitted entirely on the default path so an older
Citadel sees an unchanged payload) routes `whatsapp.Provision` through the new
`ProvisionDeps.ForceRecreateCompose` edge INSTEAD of `DeployCompose`. That edge
(`forceRecreateBridgeStack`/`bridgeComposeForceRecreateUp`, `cmd/whatsapp.go`)
re-pulls the resolved bridge tag then `up -d --no-deps --force-recreate bridge` —
never `down`, never `-v`, never `--remove-orphans`, so the Postgres auth-state
volume (the Baileys session) is preserved with no re-QR. It deliberately BYPASSES
the #624 D5 delegation short-circuit (which pulls/recreates nothing on a
module-managed node — the exact reason a stuck bridge had no self-service
upgrade), and REFUSES rather than clones when the bridge is not already deployed
(`!whatsapp.IsDeployed`), keeping force git-credential-free on a D5 node. Two
force-only rules, both load-bearing: `--no-deps` is REQUIRED (compose v2 cascades
`--force-recreate` to the dependency set, so without it the Postgres sidecar is
recreated too), and the force pull is FATAL (unlike `startBridgeStack`'s
best-effort pull) — a force-recreate onto the same stale image after a failed
pull would report an upgrade that never happened. `ProvisionResult.Forced` (set
by `Provision` when the force edge ran) is what the handler maps to
`status="upgraded"`, gated on `AlreadyLinked` (a forced recreate of a NOT-linked
bridge stays `provisioned` with its QR). `TestForceRecreateBridgeStackPullsThenForceRecreatesBridgeOnly`
+ `TestForceRecreateBridgeStackPullFailureIsFatal` pin the argv/fatal-pull;
`TestProvisionForceRoutesThroughForceRecreateCompose` pins the routing;
`TestWhatsAppProvisionForceUpgrade` pins `status="upgraded"`. Default path
(force absent) is byte-identical.

### Per-service llama-server `extra_args` (citadel-cli#2200, slice of #2171)

`services.ValidateExtraArgs` owns which llama-server flags a manifest service
may pass (`extra_args:` on the services in `extraArgsEnv` only) and what it refuses:
listen address, port, API key, model paths outside `/models`, network model
downloads, non-CPU `-ot` targets, unknown flags, and any list element that is
not exactly one compose-safe argument. Read the allowlist table there, not here.
`services.ExtraArgsComposeEnv` turns the list into one `CITADEL_<SVC>_EXTRA_ARGS`
value and, like the `OLLAMA_*` policy entries, always leaves exactly one such
entry (explicitly empty when unset or refused), so an ambient shell or `.env`
value cannot carry unvalidated flags. The templates end their `command:` with
`${CITADEL_<SVC>_EXTRA_ARGS:-}`; unset, the command is unchanged. Every
compose-up path normalizes it: `composeEnvForStrictServiceStart` (refuses),
`composeEnvForServiceValues` (logs), `ServiceHandler.composeEnvForEngineStart`
(refuses), and the best-effort APPLY_DEVICE_CONFIG and llama.cpp model-swap
sites through `extraArgsComposeEnvFromManifest`. A materialized compose file
that never references the variable is first upgraded in place when it is an
unedited older citadel template (`compose.RefreshStaleKnownCompose`, same GPU
flavor only); a hand-edited one refuses the start rather than silently ignoring
the flags (`ComposeConsumesExtraArgs`). A native llamacpp/bonsai warns that the
flags have no compose command to land in. The field must be
modeled in `cmd/manifest.go` `Service` AND both `internal/jobs` manifest
structs (the field-drop failure mode); `TestUpdateManifest_PreservesExtraArgs`
pins it. `citadel services` and `citadel status` show the effective list or the
refusal (`extraArgsSummary`). A change only applies at the next start: an
already-running container is not recreated for an `extra_args` edit.

### Per-service memory cap (citadel-cli#2171)

`services.ParseMemoryLimit` owns which manifest `memory_limit:` values a
service may set (the services in `memoryLimitEnv` only) and
`services.MemoryLimitComposeEnv` turns it into one `CITADEL_<SVC>_MEM_LIMIT`
entry, explicitly empty when unset, so an ambient value cannot cap or uncap an
engine. The templates read that one variable for both `mem_limit` and
`memswap_limit`, so a capped engine has no swap and an unset one resolves to 0
(no limit). Because that interpolation is not a limit by itself,
`compose.RequiredLimitControllers` and `catalog.GenerateGPUMemoryOverride` do
not count it (`services.IsConditionalMemoryLimit`, and the catalog copy pinned
by `TestConditionalMemLimitAgreesWithServices`); the strict start paths add the
memory controller with `compose.WithMemoryController` when the manifest sets a
cap, and `applyRAMIsolation` derives no ceiling then, so the manifest cap wins.
The compose-up sites are the same as for `extra_args`, and a stale or
hand-edited file is upgraded or refused through `ComposeConsumesMemoryLimit`.
The field is modeled in `cmd/manifest.go` and both `internal/jobs` manifest
structs. Tests: `services/memory_limit_test.go`, `cmd/service_memory_limit_test.go`,
`internal/jobs/memory_limit_test.go`, `internal/compose/memory_limit_test.go`.

### llama.cpp engine image pin (citadel-cli#2202, slice of #2171)

Both `llamacpp` compose files (the CUDA one and the shared CPU one) name their
upstream image by digest, so a start never silently runs an older build than the
pin. A container already running keeps its old build until it is next recreated
(a stop and start, or a swap's compose up); the boot refresh only rewrites the
template and recreates nothing unless a host port moves. `thirdPartyDigestPinnedComposeFiles` and
`TestThirdPartyEngineImagesArePinnedByDigest` (`services/image_refs_test.go`)
own which files are guarded and the accepted ref shape;
`TestLlamaCppImagesShareOneBuild` keeps the two flavors on one upstream build.
`darwinVariants` in `services/darwin_variants_test.go` carries the expected
refs. A bump also needs the two new template hashes in
`KnownComposeHashes["llamacpp"]` (old ones stay, so an unedited older file is
refreshed in place); `TestKnownComposeHashesCoverCurrentTemplates` and
`TestKnownComposeHashesCoverDarwinVariants` fail otherwise. The release operator
runs `scripts/smoke-llamacpp-image.sh` with a small local GGUF before the
`VERSION` bump merges; the procedure, current build and how Qwen4 support was
verified are in `docs/llamacpp-image-pin.md`. Bonsai builds its own image and
is out of scope. Both `ollama` compose files are pinned the same way (`TestOllamaImageIsPinnedByDigest`, one shared ref); a bump also registers the new template hashes in `KnownComposeHashes["ollama"]`.

An upgraded node holds only the old floating-tag image, so the pinned ref is
absent locally. `status.effectiveEngineImageRef` owns which ref that is
(citadel-cli#2233): the image of the compose file the swap will START, not the
build-time template. The materialized `<configDir>/services/<name>.yml` wins
(a hand-edited or preserved file included), except a file identical to a known
template of the other GPU flavor, which the start rewrites to the host
selection (`services.SelectComposeForHost`, the rule `ensureEmbeddedComposeFile`
and `compose.ReconcileCPUComposeOnDisk` apply); with no file the host selection
is used, so a GPU-less Linux node judges and pulls the CPU ref, never the CUDA
one. `engineImageStateFor` inspects that one full `tag@digest` ref, so an older
build never satisfies the pin, and an absent digest-pinned remote ref is
`imagePullable`, not `image_missing` (`imagePinnedByDigest`; a `localhost/`
build, a variable ref or an unpinned ref that is gone is still a miss). The
preflight, the hotswap advertisement and the pull all take the same ref;
`SwapManager` gets the config dir from `worker.WithComposeDir`.
`SwapManager.runSwap` calls `status.EnsureEngineImagePulled` after the
preflight and before any eviction, so an unreachable registry or refused pull
fails the swap with that error while the resident engine keeps running. A
failed pull of a ref is remembered for `imagePullCooldown` and the same error
returned without another pull. The pull runs under the swap's own
`backgroundMax` context, with a tail-capped output buffer and `WaitDelay`, so
it cannot hold the single swap slot past that ceiling. The pull is
`<engine> pull`, the same for Docker and rootless Podman (both resolve
`tag@digest` by digest). Tests: `TestSwapImage_*`, `TestEngineImageState_*`,
`TestEnsureEngineImagePulled*`, `TestSwap_ImagePull*`,
`TestSwap_LongImagePullIsBoundedByTheCeiling`.

### llamAmpere engine for Ampere cards (citadel-cli#2612)

`llamampere` is a llama.cpp fork wired as its own engine with llamacpp's CLI, API and model
selection. It passes the same compute-capability gate as Basalt (see "Basalt engine for Blackwell
GPUs"), but its entry in `services.engineComputeCap` holds every GPU to the rule, because its compose
file reserves them all. It deliberately shares llamacpp's default GGUF directory
(`services.EngineCacheDirs`), so cache GC asks every engine mounting a GGUF directory before a delete
(`jobs.newlyResidentEngine`); `model_store.llamampere` is still separate. Its extra flags are in
`extraArgServiceAllowlist`, because stock llama-server exits on them. The compose file turns off the
image's prompt-cache disk tier so prompts are not written to the node.
MODEL_CACHE_PULL and MODEL_CACHE_EVICT take the llamacpp path with the engine passed through;
`jobs.parsePLEFile` owns the optional `ple_file` payload key, one extra GGUF from another repo for
`--ple` (the flag itself still goes in `extra_args`). `services.PreferMainGGUF` sets drafter and
embedding companions aside when a main model also matches, for every GGUF engine. Tests:
`services/llamampere_test.go`, `internal/jobs/llamampere_test.go`,
`TestRunCacheGCPass_SharedGGUFDirAsksEveryEngine`.

### llama.cpp model selection by SERVICE_START (citadel-cli#2201, slice of #2171)

`services.ResolveGGUFModel` owns how a SERVICE_START `model` for `llamacpp` or
`bonsai` (`services.IsModelFileEngine`) becomes the one GGUF file the container
loads; read it for the exact rules and refusals, they are not restated here.
It decides: an exact relative `.gguf` path is used as is; a repo id (through the
files its pull recorded in the cache index, since `--local-dir` pulls keep no
repo id in the path), a directory or file stem, or a quantization token with an
optional `name:quant` narrowing resolves to the single file or to shard 00001 of
a complete sharded set; more than one candidate refuses and lists them; absolute
paths, `..`, symlinks leaving the store (every access goes through `os.Root`)
and incomplete shard sets refuse. `internal/jobs.resolveServiceModelFile` is the
job-side wrapper (store dir from `ggufStoreDir`, the same directory the compose
file mounts at `/models`), called by `serviceStart` BEFORE `persistServiceModel`,
so `<name>.env` holds the resolved file, not the reference, and a refused
reference leaves the previous selection untouched. `serviceModelEnvVar` maps
the engines to their compose variable, `citadel run` and the boot path only read
that env file, and `internal/status.resolveInstalledModel` reports the same
persisted value, so what hotswap advertises is what a start loads
(`TestServiceModelEnvVarAgreesWithHotswap`). `citadel services` shows the file
in the NOTE column (`servedModelFileFor`). A native llamacpp has no compose env
to persist into, so its model is still ignored with a log line.
`ggufRepoFiles` maps the bonsai catalog repo id to its one default file with or
without a cache index (a catalog deploy sends the repo id as the model); other
repo ids need the cache index, which the control-center worker does not open.
`swapStartModel` (`cmd/hotswap.go`) makes a hotswap start pass the persisted
file for these engines rather than the inference request's model string.

### Operator-configured model store root per engine (citadel-cli#2203, slice of #2174 and #682)

The manifest's top-level `model_store:` (engine to absolute host path, for the
engines `services.ModelStoreEngines` lists) moves the directory the engine mounts at `/models`, so weights
already on a mounted shared cache are not copied. `model_store_allow_foreign_owner:`
lists engines whose store may belong to another user. `services.ResolveModelStore`
is the ONE authority for what a configured path means; the compose mount, the
`MODEL_CACHE_PULL` gate, the eviction refusal and `citadel services` all call it
(through `services.ModelStoreComposeEnv`, `jobs.modelStoreFor`/`modelStoreRoot`
and `cmd.describeModelStore`), so they cannot disagree. Read its refusals there,
not here. Unset means the Citadel-owned default under `~/citadel-cache`, untouched.

A store is refused unless it is an absolute, existing directory that is not a
symlink, whose symlink-resolved path (the one that reaches the compose volume
entry, so it is checked again for `:`, control characters and a filesystem root)
is not world-writable and is owned by the user running Citadel (or allowed by the
flag), and whose ancestors are not other-writable and non-sticky. A
group-writable, non-sticky ancestor the running user owns is accepted only when
its group is the process's effective group (the private-group norm); one owned by
someone else -- the shared setgid cache tree the feature targets -- is accepted
only under `model_store_allow_foreign_owner` (#2238). An owned, writable store is `Owned`; anything else (a
foreign owner, or a directory its owner cannot write) is mounted read-only and
never written, indexed, garbage-collected or evicted. Windows has no uid or
meaningful mode bits (`model_store_stat_windows.go`), so there the flag is
always required and the store is always read-only. Lookups go through
`ModelStore.LocateFile`, which reads via `os.Root` (a symlink leaving the store,
including a symlinked repo directory, is an error, not "missing") and accepts a
flat GGUF directory or a Hugging Face hub layout
(`models--org--repo/snapshots/<rev>/...`, revision from the request, else
`refs/main`, else the only snapshot); a hub file's `Rel` is its path under
`/models`. A pinned `revision` resolves only in the hub snapshot (a top-level
file of the same name never satisfies it) and the repo tree's sizes, which
describe the default branch, are not applied to it. `ModelStore.SnapshotFiles`
lists a snapshot's files so GGUF selection (`ggufStoreDir`, `ggufRepoFiles`)
resolves a repo id in a hub store; `ggufStoreDir` goes through `modelStoreFor`, so
a refused store errors instead of scanning the default directory. A repo-id
lookup narrows the store walk to the directories holding the repo's files, so a
large shared hub cache around the repo cannot hit the scan bound; when the repo
has a root-level file the walk is the whole store, once (#2238).
`jobs.gateModelStore` makes `MODEL_CACHE_PULL` a no-op when every requested file
is present and verified (a known size from the repo tree when no revision is
pinned, or a sha256 the payload's `sha256` map pins; a file with neither is
unverified, which is how a zero-byte bonsai file is caught), refuses when the
store is read-only, and lets only an owned flat store reach the downloader.
A payload `revision` or `sha256` pin with an unreachable repo tree is refused
rather than downloaded from the default branch, and the same pins are refused
outright when no `model_store` is configured (the default store verifies
nothing). Under a pinned revision with no sha256, existence in
`snapshots/<commit>` is the verification -- only as honest as the store's local
`refs/<name>` file when the revision names a branch, so pin a sha256 when the
verification must not rest on the ref file (#2238). The pull passes the gated
`store.Root` to the disk preflight and the downloader and never re-resolves it,
and `MODEL_CACHE_EVICT` deletes from the gated root the same way (#2238). `llamaCppCacheDir()` and `bonsaiCacheDir()` return the
resolved root for read-only callers (they fall back to the default on a refusal,
so nothing that writes may use them); the default dirs remain
`llamaCppCacheDirFn` and `defaultBonsaiCacheDir`.

The templates mount `${CITADEL_<SVC>_MODEL_STORE:-~/citadel-cache/<dir>}:/models`
plus a `${CITADEL_<SVC>_MODEL_STORE_MODE:+:ro}` suffix. `ModelStoreComposeEnv`
leaves exactly one entry for each variable at every compose-up site (explicitly
empty when unset or refused, so an ambient value cannot redirect a mount), and
runs before the extra-args entry so that stays last. Strict starts refuse a refused
store (`composeEnvForStrictServiceStart`, `ServiceHandler.composeEnvForEngineStart`);
best-effort sites log it and mount the default (`composeEnvForServiceValues`,
the APPLY_DEVICE_CONFIG and llama.cpp model-swap sites through
`modelStoreComposeEnvFromManifest`), and the pull refuses the same store. A compose
file that never references the variables is upgraded in place when it is an
unedited older template, else the start refuses (`ComposeConsumesModelStore`).
The fields must be modeled in `cmd.CitadelManifest` AND both `internal/jobs`
manifest structs; `TestUpdateManifest_PreservesModelStore` pins it. Not done yet:
download into an owned hub-layout store, downloading a pinned revision (the gate
refuses it), and cache index, GC or hotswap sizing for a configured store (all
treat it as unmanaged).

### Canonical per-engine cache paths (citadel #682 P0/P1, #906, model-cache ownership design)

`services.EngineCacheDirs` (`services/caches.go`) is the single source of
truth for where EVERY embedded `services.ServiceMap` engine's weights live on
disk — one map from engine name to its canonical `~/citadel-cache/<dir>`
subdirectory and on-disk layout family (HF hub-cache blob layout, raw GGUF
directory, or an engine-native store), asserted against the embedded compose
files' actual volume mounts by `TestEngineCacheDirsMatchComposeMounts`
(`services/caches_test.go`) — string-matched, not hand-copied, so (unlike the
prior P0-only state this note used to describe) the table cannot silently
drift from what the compose files actually mount. See
`docs/design-cache-ownership.md` for the full ownership/GC design; this note
covers P0+P1 only (P2 durable index / P3 reporting / P5 GC are separate,
not-yet-built follow-ons).

**HF-hub-layout engines** (vllm, sglang, diffusers, extraction, transcribe,
unlimited-ocr, kokoro): `internal/jobs.canonicalHFCacheDir()` is the authority
for where a host-side HF pull must write so it agrees with what the engine
containers mount — sourced from `services.HFHubCacheDirName`, not a
hardcoded literal. `hfCacheBaseDir()` (the disk-preflight/no-op-detection/
`MODEL_CACHE_EVICT` resolver) and `hfDownloadEnv()` (the actual pull
subprocess's env) both resolve through it — that agreement is the P0 fix;
before #682 the pull subprocess had no `HF_HOME` set at all and silently
wrote to the CLI's own host default instead, which no container could see.

**GGUF engines are NOT routed through the HF-hub path (citadel #906, the P1
fix).** Before #906, llamacpp was dispatched identically to vllm
(`pullHuggingFace`), writing the HF hub-cache blob layout into
`~/citadel-cache/huggingface` — but `services/compose/llamacpp.yml` mounts
`~/citadel-cache/llamacpp:/models` expecting flat, raw GGUF files, a
directory and layout that path never touched. `internal/jobs.
pullLlamaCppGGUF`/`llamaCppCacheDir()` (sourced from
`services.LlamaCppCacheDirName`) fix this: a `--local-dir` download into the
correct directory, mirroring `pullBonsai`'s existing single-file idiom but
generalized to an arbitrary bring-your-own-GGUF repo, with its own disk
preflight (`runGGUFDiskPreflight`) pointed at the same directory. Its no-op
detection (`dirTotalSize` before/after) deliberately gates on the AFTER state
being non-empty, not on the delta being positive: `hf download` is idempotent
and MODEL_CACHE_PULL is dispatched on every deploy, so a redeploy of an
already-cached repo legitimately re-fetches nothing (delta == 0) without that
being a #566-style CLI no-op.
`runGGUFDiskPreflight` nets against `alreadyCachedGGUFBytes`, NOT
`hfCacheModelSizeFn` (#840's HF-hub netting) — the raw, flat directory has no
`models--org--repo` naming to trust, but a repo-relative PATH match (the repo
tree entry's own path, checked for existence under `llamaCppCacheDir()`) is
still exact provenance for THIS pull's own files (`--local-dir` preserves the
repo's file layout), so no durable cache index (#682 P2) is needed to net
correctly here. Skipping this netting entirely was tried and reverted during
review: it reintroduced, for llamacpp, the exact "redeploy of an
already-cached model fails closed on the full repo size" regression #840's
review caught and fixed for the HF-hub path. `MODEL_CACHE_EVICT` for llamacpp
(`evictModelFile`, `internal/jobs/model_cache_evict.go`) is similarly
routed to the raw directory instead of falling through to
`evictHuggingFace`'s HF hub-cache resolver (which always failed with "not
found" for llamacpp — safe, but didn't free any space); for the same
provenance reason it only supports removing an exact, existing cached
filename, not resolving a repo id to "whichever files belong to it".

**Known limitation, not yet fixed:** an unfiltered `MODEL_CACHE_PULL` for a
multi-quant GGUF repo (the common TheBloke-style shape: 10+ sibling
quantizations, several GB each) downloads EVERY sibling into the shared
`/models` mount, same as an unfiltered `pullHuggingFace` would for a
multi-checkpoint HF repo pre-#828. The disk preflight bounds the worst case
(refuses rather than fills the disk) but does not select a subset the way
`deriveDiffusersAllowPatterns` does for diffusers — deliberately, since no
GGUF-shape heuristic exists yet. The payload's `allow_patterns` (#828) is the
escape hatch for a caller that knows the desired quantization (e.g.
`["*Q4_K_M.gguf"]`); the aceteam backend does not send it yet.

`bonsaiCacheDir()` is unchanged in behavior but now also sources its
subdirectory name from the table (`services.BonsaiCacheDirName`) rather than
a second hardcoded `"bonsai"` literal, so all three engine families
(HF-hub, GGUF, bonsai's single-file GGUF) read their directory name from ONE
place.

### Bonsai service (PrismML Bonsai-27B, 1-bit)

Bonsai-27B is PrismML's 1-bit quantized Qwen3.6-27B. The `bonsai` service serves
`Bonsai-27B-Q1_0.gguf` (~3.8GB) via an OpenAI-compatible `llama-server`, fitting
an RTX 3090 (24GB) easily (~5-12GB VRAM by context length).

**Why it needs its own service (not `llamacpp`):** stock llama.cpp lacks the
`Q1_0_g128` hybrid-attention kernels the GGUF requires. Bonsai builds the
**PrismML fork** (`https://github.com/PrismML-Eng/llama.cpp`, default branch
`prism`) with `-DGGML_CUDA=ON`.

**Files:**
- `services/compose/bonsai.yml` — embedded compose (in `services.ServiceMap`).
  Serves on container `:8080`, host port `8210` (`services/ports.go`
  `BonsaiHostPort` / `CITADEL_BONSAI_HOST_PORT`). Mounts `~/citadel-cache/bonsai`
  at `/models` and serves `/models/${BONSAI_MODEL:-Bonsai-27B-Q1_0.gguf}` with
  `-ngl 99`.
- `services/compose/bonsai/Dockerfile` — self-contained; clones the fork and
  builds `llama-server`. Base `nvidia/cuda:12.4.0-devel-ubuntu22.04`.

**First build-based embedded service (important):** every other `ServiceMap`
entry uses a prebuilt `image:`; bonsai uses `build: {context: ./bonsai}`. On-node
materialization historically wrote only `<name>.yml`, so a `build:` context would
be missing its Dockerfile and `docker compose build` would fail. `services.
ServiceAuxFiles` + `services.WriteAuxFiles()` fix this: both materialization
sites (`cmd.ensureComposeFile`, `ServiceHandler.ensureEmbeddedComposeFile`)
now also write `services/bonsai/Dockerfile`. Any future build-based embedded
service should register its context files the same way.

**Model pull:** `MODEL_CACHE_PULL` with `engine: "bonsai"` (see
`internal/jobs/model_cache_pull.go`) runs
`huggingface-cli download prism-ml/Bonsai-27B-gguf Bonsai-27B-Q1_0.gguf
--local-dir ~/citadel-cache/bonsai` — the SINGLE GGUF file, not the whole repo
(which also carries a ~53GB F16 and a drafter). The `--local-dir` is a
deliberate deviation from a bare `huggingface-cli download` so the file lands at
a predictable path the compose mount serves (the HF hub cache path carries an
unpredictable snapshot hash). `bonsaiCacheDir()` and the compose mount must stay
in sync (guarded by a test).

**Worker inference routing:** the `llm_inference` handler routes
`backend: "bonsai"` to the bonsai host port via `executeLlamaCppAt` (the bonsai
llama-server exposes the identical llama.cpp-server API). See
`internal/worker/llm_inference.go` — the Redis-interface handler that used to
live at `internal/jobs/llm_inference.go` was ported to this native
`worker.JobHandler` by issue #590 (that old path no longer exists; see the
Worker Mode section above). Bonsai's host publish is loopback-only
(`aceteam-ai/aceteam#9523`, `TestServiceMapBindSweep`), so direct mesh HTTP to
`:8210` no longer works from another node; use `citadel mesh chat` (routes
through the target node's gateway) instead.

**First start builds inline (~7min on Ampere):** because bonsai is build-based,
the first `SERVICE_START` (or `citadel run --service bonsai`) runs `docker
compose up -d`, which builds the image before returning. This is safe on the
deploy path: `SERVICE_START` is in the worker watchdog's *unbounded* tier (see
Consume-Loop Watchdog above) and the compose-up exec carries no context deadline,
so the inline build is not killed. Subsequent starts reuse the cached image.

**Known limitations:**
- **Ampere-only image (compute 8.6).** The Dockerfile defaults
  `CUDA_ARCHITECTURES=86` (RTX 3090, citadel's target node) — this also cuts
  build time. On a different GPU (4090=89, A100=80, ...) the built image starts
  but fails at inference with "no kernel image available for execution on the
  device". Override via the build ARG (`--build-arg CUDA_ARCHITECTURES=89` or a
  `;`-list) for other hardware.
- `MODEL_CACHE_EVICT` (`internal/jobs/model_cache_evict.go`) does not yet handle
  engine `bonsai` (only vllm/llamacpp/ollama), so a bonsai GGUF must be removed
  manually from `~/citadel-cache/bonsai`. Low-priority follow-up.

**VRAM tuning (default-on, citadel #567):** the compose now bounds context and
quantizes the KV cache: `--ctx-size ${BONSAI_CTX:-8192} --flash-attn on
--cache-type-k q4_0 --cache-type-v q4_0`. Without `--ctx-size`, llama-server
allocates Bonsai's full 262K training context, whose KV cache alone is ~17GB — the
3.9GB model then pins ~21GB VRAM. Bounding context to 8192 (32x smaller) is what
does ~all the VRAM work (~5-6GB total); the 4-bit KV quant trims a little more.
Quantized V-cache requires flash attention, so `--flash-attn on` is mandatory here.
Flag names verified against the PrismML fork's `common/arg.cpp` (`-fa` takes an
`[on|off|auto]` value). Override the context via the `BONSAI_CTX` env var.

**Live inference is a documented human step:** a shared GPU node may be VRAM-contended
(vLLM holds ~21GB); do NOT stop vLLM to validate. Bonsai fits alongside once VRAM
is free.

**AceTeam-side follow-up (different repo, NOT done here):** to make Bonsai
deployable from `/fabric/models` (`fabric_catalog_models`), add a catalog entry
in `aceteam` `data/model_catalog.json` (and the `fabric_catalog_models` source)
shaped like:
```json
{
  "id": "bonsai-27b",
  "name": "Bonsai-27B (1-bit)",
  "engine": "bonsai",
  "source": "prism-ml/Bonsai-27B-gguf",
  "gguf_file": "Bonsai-27B-Q1_0.gguf",
  "vram_gb": { "min": 5, "recommended": 8, "max_context": 12 },
  "context_length": 262144,
  "tags": ["gguf", "1-bit", "qwen3.6", "cuda", "llamacpp-fork"]
}
```
The `engine` must be `bonsai` so the node routes `MODEL_CACHE_PULL` to the
single-file GGUF pull and `SERVICE_START` to `services/compose/bonsai.yml`.

### Basalt engine for Blackwell GPUs (citadel-cli#2613)

Basalt is an OpenAI-compatible engine built for one GPU generation. Three things
set it apart from the llama-server engines.

**It is gated on compute capability, not just on having a GPU.**
`services.ComputeCapFitFor` is the one rule, reading each engine's entry in
`services.engineComputeCap`. For Basalt only the first GPU counts, since that is
the one it runs on by default. `services.FilterByComputeCap` applies
it wherever the node lists what it can run (the heartbeat's
`populateServices`, `controlCenterAvailableServicesForHost`), `ComputeCapStartRefusal`
at the start gates, and `engineGPUBlockReason` for hotswap. Unknown evidence
withholds the advertisement but does not refuse a start, the same split
`CUDAStartRefusal` makes. The probe is `platform.GPUComputeCapsCached`.

**Its image is built on the node.** Upstream publishes release archives and a
Dockerfile, no image, so there is no upstream image digest to pin.
`services/compose/basalt/Dockerfile` pins the base images by digest, the archive
by sha256 and the Python packages through the archive's lock file. The image tag
carries the engine version so a bump is not masked by the old image;
`TestBasaltImageInputsArePinned` holds all of it. A bump also registers the new
template hash in `KnownComposeHashes["basalt"]`.

**It listens, and lists its model, before it can serve.** The compose passes
`--health-loading 503`, so readiness is `/health`; `DiscoverModels` checks it
before believing `/v1/models`. Basalt also answers 404 to any model name but its
own, so the worker sends no `model` (`omitModelForSinglePackEngine`). The gateway
forwards a request as it came, so callers there use the advertised id.

Models are `.basalt` packs under `~/citadel-cache/basalt` or a `model_store`.
`services.ResolveBasaltPack` resolves a SERVICE_START reference with the same
grammar and refusals as the GGUF resolver; split packs are `NAME-01.basalt` and up.
`pullBasalt` always narrows a repo to exactly one pack (`services.SelectBasaltPack`),
since a repo holds several of tens of gigabytes each, and refuses an ambiguous
reference. `evictModelFile` removes one by exact file name.
**Windows has a second, native path, in the foreground only.**
`localmodels.InstallWindowsBasalt` and `RunWindowsBasalt` sit beside the
llama.cpp engine behind `citadel local models` and keep its rules: compiled pins,
a private per-user directory, staging that is published only after a check
(`basalt doctor`), a loopback port with a private API key, and a process whose
lifetime the command owns. It is not in `services.NativeServices`, because
stopping a native engine by verified PID is not implemented for Windows
(`native_stop.go`), so the worker neither starts nor advertises it. See
`docs/local-basalt-engine.md`.

Not done: `extra_args`, a non-default GPU, and a variant for older GPUs. No
Blackwell node has run this engine yet, so the first one is its acceptance test.

### Depth point-cloud sequence proposal (citadel-cli#1385)

The separate #1385 depth-service proposal is not a registered engine/job.
`internal/pointcloud` owns its inactive packed-sequence reference codec and
synthetic camera-distance projection, not model calibration, Files authority or
artifact publication. `docs/pointcloud-depth-service.md` owns the proposed wire
layout and unresolved runtime/consumer acceptance gates.

### Diffusers sidecar: per-request model selection (citadel-cli#1335)

`services/diffusers-service` serves one image model on the GPU at a time and
swaps on demand. `image_models.CATALOG` owns which models may be served (and
their licence, pipeline class, and load variants); `image_models.choose_variant`
owns which variant fits `DIFFUSERS_VRAM_BUDGET_GB`; `image_swap.ImageModelManager`
owns residency, the drain-then-unload swap, and the warming contract. A request's
optional `model` must be allowlisted (400 otherwise). A cold or swapping model
answers HTTP 503 with a typed `model_warming` body, and
`internal/jobs/media_generate.go` retries it (Retry-After) within its request
budget and only then returns the body as the job output (not an error). Other 503s (`insufficient_vram`) and 4xx
stay failures. The VRAM figures in the catalog are estimates; `/health`
`last_load.measured_vram_gb` records the real delta on each load. Pinned image
stack and its rationale live in `requirements.txt`. The default `DIFFUSERS_MODEL` is FLUX.2-klein-4B; sdxl-turbo (non-permissive licence) is selectable only if an operator names it. `ImageModelManager.prepare` (preflight + download) runs BEFORE the resident model is evicted; a fresh model is protected until used (`DIFFUSERS_MIN_RESIDENCY_SECONDS`); and the single uvicorn worker is what enforces one model at a time.
The compose env passthrough is covered by `KnownComposeHashes`.
`ImageModelManager` also owns lease-counted idle eviction for the independent
video pipeline (live only after a separately gated image pin bump).
`Lease.release` must drop its pipeline reference before idle
cleanup; app handlers must drop their own references before releasing. Auto
variant selection ranks GPU-only variants ahead of CPU offload. See
`docs/diffusers-idle-residency.md` for pins, health fields and the separate
real-RSS/image-promotion acceptance gates; source tests are not those receipts.
The compose image is pinned by digest, not `:latest` (citadel-cli#1346):
compose pulls only a missing image, so a node that already held an old
`:latest` kept serving it under newer compose defaults (FLUX.2-klein-4B on a
diffusers 0.33 image failed every request). A new sidecar build therefore needs
a follow-up PR that bumps the pin and registers the template hash;
`TestOwnSidecarImagesArePinnedByDigest` lists the pinned compose files.

### Meeting media stack — virtual mic / bot speaking path (aceteam#7079)

The `meeting-service` module (`services/meeting-service/`) is a headed Chromium +
Xvfb + PulseAudio container (`meetingd` control API on host 8207 / container 8102,
CDP on host 8208) that lets the bot HEAR a meeting via a null sink whose monitor
ffmpeg records. The bot->room SPEAKING path adds a **virtual microphone**:
`citadel.pa` boots a `citadel_mic` null sink whose monitor is **remapped**
(`module-remap-source`, `device.class=sound`) to a real source `citadel_virtmic`,
set as the default input device so the Chromium tab publishes it as its mic.

- **Inject audio** via meetingd: `POST /sessions/{id}/mic/play` (JSON `{"path": "<ws-rel file>"}`,
  streamable WAV/MP3 through pipe-only bounded ffmpeg → `paplay`) or
  `POST /sessions/{id}/mic/play/pcm` (raw s16le body,
  `?rate=&channels=` → `pacat`). Node-wide, serialized (409 `already speaking`),
  synchronous (returns when the clip finishes); no barge-in yet. Go transport:
  `containerMedia.SpeakFile` (own 3-min client, not the 30s control client).
- **Strictly additive & gated:** capture sinks and the `/health` canary name
  `<sink>.monitor` explicitly, so making `citadel_virtmic` the default *source*
  can't touch capture. `/health` **reports** `virtual_mic:{present,sink,source,
  required}` but only 503s on absence when `MEETING_MIC_REQUIRED=1` — a node that
  never speaks behaves exactly as before.
- **Load-bearing subtlety:** Chromium filters *monitor*-class sources out of
  `getUserMedia`, which is why the monitor is remapped to a `device.class=sound`
  source rather than used raw. Live-validation #1: `pactl list sources` must show
  `citadel_virtmic` with **no** `Monitor of Sink:` line (see the meeting-service
  README + `smoke_test.py` step 6).
- **NOT done (next wave):** mic-permission grant (`build_chrome_args` has no
  `--use-fake-ui-for-media-stream`; rely on the profile's prior grant or a CDP
  `Browser.grantPermissions`), realtime-engine WS streaming, and barge-in.

### Per-request Energy Receipt (footprint energy, aceteam#6635)

The footprint sampler can record a per-interval node energy estimate so the
sovereignty pitch has an auditable watt-hours signal. It is **opt-in, default
OFF**: when off, the sampler runs exactly as before (no power probe, no energy
columns), so a node with energy disabled produces byte-identical footprint CSVs.

**Columns (appended AFTER the core schema, only when enabled):** `power_w`,
`energy_wh`, `power_source`. Written on the node-level (`_node`) row only;
per-service/per-request attribution is a deliberate next increment.

**Estimation waterfall (`internal/footprint/energy.go`, pure + unit-tested).**
Tiers are never combined, so a `measured` label always means a real sensor:
1. GPU board power (`nvidia-smi power.draw`, summed) -> `measured`
2. GPU `util% x TDP` (TDP = `nvidia-smi power.limit`, or `CITADEL_GPU_TDP_WATTS`) -> `estimated`
3. CPU `util% x CPU_TDP` (`CITADEL_CPU_TDP_WATTS`, default 65W) -> `estimated`
4. nothing usable -> blank

`energy_wh = power_w x interval_hours`. Apple Silicon and CPU-only nodes fall to
tier 3 (powermetrics needs sudo and is never invoked). The `nvidia-smi` power
probe runs ONLY when energy is enabled and a GPU is present.

**Enabling (per node, three ways):**
- Env var: `CITADEL_ENERGY_SAMPLING=1` (truthy `1`/`true`/`yes`/`on`; wins when set).
- Node config file: `energy.yaml` (`sampling_enabled: true`) in `platform.ConfigDir()`,
  via `config.LoadEnergy` / `config.SaveEnergy` (mirrors telemetry.yaml).
- Platform: `APPLY_DEVICE_CONFIG` with `DeviceConfig.EnergySampling *bool`
  (`energySampling` in the JSON), which load-modify-saves the same energy.yaml
  (default-DENY pointer semantics, like ShellEnabled).

Resolution precedence (`cmd/work.go:resolveEnergySampling`): env var if set,
else energy.yaml, else OFF.

**Backward-compat:** `query.go` gates parsing on the core (pre-energy) column
count, so both 9-column (energy-off) and 12-column (energy-on) CSVs read cleanly.
A daily file can mix schemas if energy is toggled mid-day; the Go query path is
index-based and fine. A direct DuckDB glob over both schemas needs
`union_by_name=true`.

| Variable | Default | Purpose |
|----------|---------|---------|
| `CITADEL_ENERGY_SAMPLING` | unset (OFF) | Enable the energy estimate. Truthy: `1`/`true`/`yes`/`on`. Overrides energy.yaml when set. |
| `CITADEL_GPU_TDP_WATTS` | unset (use `power.limit`) | Override TDP for the GPU util estimate (tier 2). |
| `CITADEL_CPU_TDP_WATTS` | `65` | CPU package TDP for the coarse CPU floor (tier 3). Apple Silicon runs lower than 65W. |

### On-node Grounding Guardrail (`internal/trust`, aceteam #8253, guardrail half)

`trust.CheckGrounding(input, output string) GroundingResult` is a pure, local,
deterministic check (regex/tokenization, NOT an LLM judge — no network call)
for whether numeric/statistic claims in a model's OUTPUT are supported by its
INPUT. It exists because an insight-extraction run on llama3.1:8b turned the
source's "a majority" / "a small fraction" into fabricated "68%" / "7%" —
exactly the case `TestCheckGrounding_FabricatedPercentages_Flagged` pins.

`eligible(kind ClaimKind)` decides which extracted claims are even checked —
read it before assuming "every number is a claim": years and list-index/
ordinal tokens are classified but never flagged, everything else (percent,
ratio, currency, bare count) is. `isSupported` decides what counts as
grounded: exact numeric match after normalization, rounding-tolerance
equality, or an "N out of M" ratio and its derived N/M*100 percentage
matching each other — deliberately NO semantic derivation (no word→number
mapping like "majority" implies ">50%"); adding one would silently un-flag
the incident this guardrail exists to catch.

**`GroundingResult.Score`/`Grounded` are not a truthfulness signal.** A
claim-free reply is `Grounded=true, Score=1.0` — vacuously, because there was
nothing to check, not because anything was verified. `ClaimsChecked` is the
denominator that disambiguates "nothing to check" from "everything checked
out"; read it alongside Score, never Score alone.

**Wiring is opt-in and consolidated into ONE post-completion hook, not
duplicated per engine path (citadel #1001, aceteam #8253 S1).** `llm_inference`
serves general chat, code generation, and vision/OCR through the SAME handler
(`internal/worker/llm_inference.go`), and "a number in the output not in the
input" is normal for those (arithmetic answers, port numbers, facts recalled
from training data) — attaching the guardrail unconditionally would flag most
of that traffic. `groundingGuardrailEnabled()` gates it behind
`CITADEL_GROUNDING_GUARDRAIL` (default OFF, like every other advisory-signal
toggle in this codebase). `Execute`'s `applyTrustEngine` is the single call
site — run once, after `Execute`'s backend switch has produced a result from
whichever of the ten buffered/streaming engine functions actually served the
request (vLLM/SGLang completions, ollama generate/chat, llama.cpp/bonsai
completion, and the shared OpenAI-compatible chat-completions path — each
buffered AND streaming) — rather than inside each function individually. Every
one of those functions already sets `result.Output["content"]` before
returning, which is what makes one hook sufficient: it is a POST-completion
check (never a gate) precisely because a streamed reply is already fully on
the wire by the time `Execute` sees the final `Output` (tokens went out via
`stream.WriteChunk` first), so flag-only (the shipped default; see
`Policy`/`Block`) is safe and gating would not be. Before #1001, the ONLY
wired call site was `bufferedChatCompletions`, so the streaming agent-chat
path and every llamacpp/ollama buffered/stream pair left the node with no
verdict at all (aceteam #8253's "G6" gap) — `applyTrustEngine`'s no-op guard
(nil result, non-success status, or no string `"content"` key) is what keeps
a `model_warming`/failure result untouched while still covering every
content-bearing success path uniformly. `internal/worker/llm_inference_test.go`'s
`TestApplyTrustEngine_HookCoverageAcrossAllEnginePaths` drives all ten
functions through a fake engine and pins that the hook fires on every one.

**Known false negative:** `extractClaims`' regex priority gives years
(`ClaimYear`) precedence over bare counts, so a fabricated count that looks
like a plausible year ("1,950 respondents") slips through unflagged —
`TestCheckGrounding_YearPriorityIsAKnownFalseNegative` pins this as a
documented v1 tradeoff, not a bug to silently fix by making the guardrail
guess at year-vs-count from context.

**Receipt-signing (aceteam #8253's AEP half) is implemented — see
`internal/aep` and the Signed AEP Receipt section below.** This package
(`internal/trust`) still attaches only the plain `grounding` map to job
output (`groundingReceiptMap` in `internal/worker/llm_inference.go`,
mirroring `synthesizeReceiptFromHeaders` in
`internal/jobs/synthesize_speech.go`) and does not sign, persist, or
transmit anything itself — signing is a separate, additional opt-in layered
on top by the caller, described below.

**`output["trust_verdict"]` (citadel #1001, aceteam #8253 S1/S6) rides
alongside `grounding`, unsigned.** `trustVerdictMap`
(`internal/worker/llm_inference.go`) is a thin adapter over
`trust.BuildVerdict` (`internal/trust/verdict.go`), which owns the pure
assembly: an aggregate `action` (`"pass"`/`"flag"`; never `"block"` on-node
yet — that is S5's policy posture), an ordered `checks[]` list, and a
`verdict_hash`. The adapter adds two receipt-level convenience digests the
pure package deliberately does not own — `output_sha256` (binds the content)
and the full legacy `grounding` block (kept verbatim inside for pre-#1001
consumers).

`checks[]` carries grounding FIRST, then the three pure detectors S6 ported
from aceteam-aep into `internal/trust/detectors.go` — `secrets`, `pii`,
`ferpa`, each a network-free/model-free `(input, output) -> []Finding` regex
check registered via `trust.DefaultDetectors()`. Findings never appear in the
verdict; only a per-check `evidence_hash` does (bare-hex, the same shape/
encoding as `internal/aep`'s `flagged_hash`, so grounding's `evidence_hash`
equals a signed receipt's `flagged_hash` for the same input). `verdict_hash`
is `sha256:<hex>` over `BuildVerdict`'s DoR §3 canonical trust_verdict object
(action + the uniform check fields + grounding minus its flagged list) — the
mechanism the S6 acceptance mutation test pins (drop a detector from the
injected set → it leaves `checks[]` AND `verdict_hash` changes). On the
unsigned `trust_verdict` map, `output_sha256` and `verdict_hash` are
convenience copies of the receipt's own fields; the SAME `verdict_hash` is a
SIGNED canonical field of the emitted v2 `aep_receipt` (S3 shipped, #1026 /
citadel-cli#1002). `computeVerdictHash` (`internal/trust/verdict.go`) hashes
the DoR §3.5 preimage through the aep `canonical_json` port (`trust.CanonicalJSON`
over `trust.VerdictHashPreimage`, `score` as its `'f' 6` string), NOT
`json.Marshal` — pinned byte-exact against `internal/aep/testdata/v2/verdict_preimage.json`
by `TestGoldenReceiptV2`, the form the Python verifier recomputes.

Excluded from S6 by the ratified DoR (`internal/trust` has no place for
them): PAW/MoE, CostAnomaly (needs cost context), Content classification
(needs a model).

| Variable | Default | Purpose |
|----------|---------|---------|
| `CITADEL_GROUNDING_GUARDRAIL` | unset (OFF) | Attach the `grounding` receipt AND the `trust_verdict` (grounding + secrets/PII/FERPA checks, `verdict_hash`) to chat-completion results. Truthy: `1`/`true`/`yes`/`on`. |

### Node identity persistence + signed AEP receipt (aceteam #8139/#8253, `internal/aep`)

Design doc: [docs/design-node-identity-receipts.md](docs/design-node-identity-receipts.md).
Two adjacent slices, both citadel-Go only — the aceteam-side halves (backend
echo of the fabric node ID, backend signature verification, public-key
registration) are separate, not-yet-built work this doc's §4 table tracks.

**#8139 — fabric node ID persistence.** `DeviceConfig.FabricNodeID`
(`cmd/work.go`) and `config.DeviceCreds.FabricNodeID`
(`internal/config/devicecreds.go`) read/write the numeric AceTeam
fabric/platform node ID from the SAME machine-convergent `config.yaml` as
`org_id`/`org_name`/... (see the Device/org config note under
`ConfigDir()`/`GetNodeConfigDir()` above). Two write paths: `nexus.
TokenResponse.FabricNodeID` (an additive, inert field on the device-auth
`/token` response, persisted by `saveDeviceConfigToFile`) for one candidate
backend echo point, and the standalone `saveFabricNodeIDToConfig` (`cmd/
init.go`) for the other (a future heartbeat-ack handler) — both use the same
read-existing-map/merge-one-key/write-back discipline, DELIBERATELY not
reusing `SSHSyncConfig.NodeID`'s writer pattern: that one clobbers
`api_token` to `""` when a caller supplies only the node ID (no non-test
callers exist today for exactly this reason — see
`docs/whoami-fabric-id-gap.md`). `cmd/whoami.go`'s `gatherIdentity` prefers
`DeviceConfig.FabricNodeID` over the legacy `SSHSyncConfig.NodeID` fallback
(`resolvePlatformNodeID`). **Inert today**: no backend process sends either
echo point yet, so this reads empty on every real node — the same "not
available locally" state as before this landed, just with a real read/write
path instead of no path at all.

**#8253 — signed AEP receipt.** `internal/aep` (`AEPReceiptV1`,
`Canonicalize`, `BuildSignedReceipt`) signs the `internal/trust` grounding
receipt (see above) with `internal/nodeidentity`'s ECDSA P-256 key — NOT
`internal/nodevault`: nodevault is a PIN-gated symmetric secrets vault
(`Session.DeriveSubkey` + AES-GCM) with no asymmetric primitive and no
unattended-unlock story, so it structurally cannot back signing under a
headless `citadel work` (design doc §1c). `nodeidentity.Store` already
generates an unattended-capable ECDSA key at every `citadel init`
(`ensureNodeIdentity`, for a currently-inert mTLS CSR/leaf flow, #4583) —
`Store.Sign`/`Store.PublicKeyFingerprint` (added here) are its second
consumer.

`Canonicalize` signs a fixed-shape, newline-delimited byte sequence over
nine explicit fields (`node_id`, `job_id`, `issued_at`, `engine`, `model`,
`grounded`, `score`, `claims_checked`, `flagged_hash`) — deliberately NOT
`json.Marshal` of the receipt or a generic map, because `Score` (a float64)
can change byte representation across an unrelated re-serialization (a Redis
hop, the backend's own re-marshal of the job-output envelope) without
changing value, which would silently break a naive byte-signature. A
verifier must recompute this SAME canonical form from the receipt's own
fields, not from a generic re-marshal. `Signature`/`PublicKeyFingerprint` are
populated AFTER signing and are excluded from what's canonicalized — a
signature covering its own field is the standard way this class of scheme
breaks silently.

**Wiring is nested inside the existing grounding gate, plus one more opt-in
on top** (`internal/worker/llm_inference.go`'s `applyTrustEngine` — the single
post-completion hook since #1001, NOT the per-path `bufferedChatCompletions`):
signing only runs when `CITADEL_GROUNDING_GUARDRAIL` has already computed a
`GroundingResult` (there's nothing to sign otherwise) AND
`CITADEL_SIGN_AEP_RECEIPTS` is separately on — a node can run the guardrail
without ever touching a private key. `AEPReceiptV2.ToMap()`
(`internal/aep`) converts the signed `*AEPReceiptV2` to a plain
`map[string]any` before it's attached to job `Output["aep_receipt"]` —
Output crosses the wire via StreamWriter/Redis/API serialization elsewhere
in the worker, so attaching a typed Go pointer directly would be the only
one of its kind in that map and risks a downstream consumer that
stringifies rather than `json.Marshal`s it. Signing failure (e.g. the node's
key is unavailable) fails OPEN: the job still succeeds with `content`/
`grounding` intact, just without `aep_receipt` (`h.aepLogf` logs it,
non-fatally — an injectable field, not a bare `log.Printf`, since this
package otherwise imports no logger at all).

**The EMITTED receipt is the fifteen-field v2 shape (`AEPReceiptV2` /
`CanonicalizeV2` / `BuildSignedReceiptV2`, `internal/aep/receipt_v2.go`,
aceteam #8253 S3 / citadel-cli#1002, PR #1026).** On top of v1's fields it
binds `input_sha256` / `output_sha256` / `policy_hash` (the last =
`aep.EmptyPolicyHash`, hash of `{}`, until real policy delivery lands at S5 —
#1003) and the trust `verdict_hash` (`action` + `verdict_hash` from the SAME
`trust.BuildVerdict` the unsigned `trust_verdict` map uses, so the two
`verdict_hash` values can never diverge). `receipt_version` is the first
canonical field so the deployed verifier (aceteam#9287) branches before
recomputing. The v1 primitive (`AEPReceiptV1` / `Canonicalize`) is retained
and still pinned by its own tests, but no node emits it anymore. The Go golden
that pins the exact v2 canonical bytes + a sign→canon→verify round-trip lives
at `internal/aep/testdata/v2/` (regenerate with
`go test ./internal/aep -run Golden -update-golden`). The messages-path
`input_sha256` byte-match (raw-payload retention, design §2.2 option I-A) is a
deliberately deferred open question, so `content_bound` on a messages payload
stays false today; a bare-`prompt` payload already matches.

**A v3 RFC 8785 JCS canon exists but is NOT emitted (citadel-cli#1021,
`internal/aep/jcs.go` + `receipt_v3.go`).** The v1/v2 newline-delimited
`Canonicalize`/`CanonicalizeV2` are non-injective — a `\n` inside a free-string
field (engine/model are request-derived) shifts field boundaries without
changing the signed bytes, so one signature can vouch for two receipts (design
`docs/design-canon-framework.md` §2/§9.4; v2 mitigates with a refuse-to-sign
guard). `CanonicalizeJCS` (the ONE canonicalizer, over `gowebpki/jcs`) is
injective by construction and shared by both `CanonicalizeV3` (the receipt) and
`VerdictHashV3` (the verdict object). It is ready-but-not-default: **v2 stays the
emitted default** — the sole emission site is `buildAEPReceiptV2`
(`internal/worker/llm_inference.go`), gated on the aceteam verifier (aceteam
#9287) and its goldens moving to JCS first. The cutover is a SMALL COORDINATED
flip, not one line: `BuildSignedReceiptV2`→`V3`, `V2Inputs`→`V3Inputs`, AND the
`VerdictHash` must switch from `verdict.VerdictHash` (trust's canonical_json
port) to `aep.VerdictHashV3` in BOTH the signed receipt and `trustVerdictMap`
(the v3 golden pins the JCS verdict_hash, so skipping the third edit emits a
receipt whose verdict_hash disagrees with the golden AND the unsigned
`trust_verdict`). `cmd/aep.go`'s verifier already branches `receipt_version "3"`. Two rules
JCS leaves to the implementation are enforced in `CanonicalizeJCS` by walking the
Go value (a large float and a large int are indistinguishable in marshaled JSON,
so the check must be by Go type): non-finite floats rejected, and integers
outside the I-JSON safe range `[-(2^53)+1, 2^53-1]` rejected — `jcsMaxSafeInteger`
rejects `|n| >= 2^53` to match Python `rfc8785` (which refuses 2^53 itself, per
design §9.2), NOT the design prose's `<= 2^53`. Goldens + a cross-language
conformance corpus live at `internal/aep/testdata/v3/` (`corpus.json`'s
`sha256_16` fields — six cases, five distinct — are independent references from
design §9.2's three-library run, asserted on every regen); regenerate with `go test ./internal/aep -run
'TestGoldenReceiptV3|TestJCSConformanceCorpus' -update-golden` (NOT `-run Golden`,
which also rewrites the v2 golden's randomized signature).

**Machine-convergent AND the same key the CA registered — one convergent
identity store (K-A, `docs/design-trust-receipt-v2.md` §4, citadel-cli#1002 /
aceteam#8253).** `nodeidentity.Convergent(nodeConfigDir)`
(`internal/nodeidentity/nodeidentity.go`) is the authority: it roots the store
at `<nodeConfigDir>/identity` and, on first key/leaf access, does a one-time
read-through of a key registered under the legacy invoker-scoped
`platform.ConfigDir()/identity` location. `reconcileFromLegacy` owns the exact
rule — never displace a REGISTERED convergent key (`node.crt` present is the
proof), never destroy key material (a differing leafless convergent key is
copied aside to `node.key.displaced-<ts>`, never removed), never mint a second
key beside a registered legacy one (a legacy key present but unreadable is a
HARD error out of `GetOrCreateKey`, not a fall-through to generate). Adoption
is byte-identical, so the SPKI — and thus any already-issued CA leaf — stays
valid; no re-pair.

Both the AEP receipt signer AND every CSR/enrollment site now construct this
same store: `defaultAEPSigner()` (`internal/worker/llm_inference.go`) and
`ensureNodeIdentity` (`cmd/init.go`) / the three `cmd/device.go` sites all call
`nodeidentity.Convergent(network.GetNodeConfigDir())`. Before K-A the signer
rooted at `GetNodeConfigDir()` while the CSR path used `nodeidentity.Default()`
(`platform.ConfigDir()`) — two keys, so a real receipt's
`public_key_fingerprint` could never match a `fabric_node_certs` row (every
real receipt `unverified` while the golden passed). `nodeidentity.Default()`
still exists but is DEPRECATED for production identity paths (a new
`Default()` call site is how the split comes back); it is threaded in from
`cmd`/`internal/worker` because `nodeidentity` is a leaf that must not import
`internal/network`. Pins: `internal/nodeidentity/convergence_test.go` (adoption
byte-identical, signer==CSR key, displaced-vs-registered, hard-fail, leaf/chain
adoption), `TestDefaultAEPSigner_MachineConvergentAcrossInvocationContexts` +
`TestDefaultAEPSigner_SameConvergentStoreAsCSRPath`
(`internal/worker/llm_inference_test.go`). `ensureNodeIdentity` is split into a
store-injected `ensureNodeIdentityWithStore` so its smoke test stays hermetic
(the real `network.GetNodeConfigDir()` resolves to a live node dir on a box
with `/etc/citadel/config.yaml`). `LLMInferenceHandler.WithSigner` remains the
override seam for tests.

`prepareDeviceAuthIdentity` owns the default-off certificate opt-in shared by
`runDeviceAuthFlow` and `ccStartDeviceAuthIdentityFlowWith`; it opens no identity
state without that opt-in. `persistLoginIdentityBundle` owns bundle validation.
`deviceEnrollmentHostname` keeps the operator display name for these enrollment
and reclaim paths even when a certificate UID is accepted. `Store.InspectCertificate`
reports local presence/SPKI evidence, not remote verification. See
[docs/enrollment-certificates.md](docs/enrollment-certificates.md) for fallback,
current-token admission and the still-open leafless bootstrap requirement.

**Residual, documented (not closed here):** the legacy read-through SOURCE is
still invoker-scoped (`platform.ConfigDir()`), so a systemd-root `citadel work`
whose `ConfigDir()` (`/etc/citadel`) holds no key, running with signing enabled
on a legacy node BEFORE any `citadel init`/enroll re-run in the registering
user's context, mints a fresh convergent key (no legacy key visible to adopt).
The operator's next `citadel init`/enroll heals it: it sees a leafless
convergent key differing from the now-visible legacy key and adopts the legacy
one (copying the fresh key aside). Signing is OFF by default, so this window is
narrow. Raw-path leaf readers (`internal/devicemode/reenroll.go`/`renew.go`,
which read `store.LeafPath()`/`KeyPath()` directly rather than via a Store
method) are covered only transitively (the key-access on the same flow triggers
adoption) — acceptable because that mTLS flow is dormant (CA not activated
fleet-wide).

**Inert until the aceteam-side lands** (design doc §4): signing is fully
wired citadel-side, but the backend does not yet hold this node's public key
to verify against, and does not yet echo a fabric node ID for `#8139`'s
`node_id` field to use (it falls back to the signer's own
`PublicKeyFingerprint` — `aep.ResolveNodeID`'s phasing rule — until it does).

**`citadel aep verify <receipt.json>` (`cmd/aep.go`, citadel-cli#1034) is the
offline verifier** — the read side of the signing above. `verifyAEPReceipt`
(the pure core `runAEPVerify` wraps) branches on `receipt_version` to pick
`aep.Canonicalize` (v1) or `aep.CanonicalizeV2` (v2), resolves a verifying key
(`--cert` > `--pubkey` > the local node identity via
`nodeidentity.Convergent(network.GetNodeConfigDir())`), then — the load-bearing
ordering — recomputes the key's fingerprint and compares it to the receipt's
`public_key_fingerprint` BEFORE `ecdsa.VerifyASN1`, so "signed by a different
node" is a distinct reason from "signature is invalid". The fingerprint on both
sides comes from ONE derivation, `nodeidentity.FingerprintPublicKey` (extracted
from `Store.PublicKeyFingerprint`, which now calls it), so signer and verifier
can never drift. `Store.PublicKey()` is the read-only key accessor the default
path uses: it LOADS (never `GetOrCreateKey`-mints) — a verifier that generated
identity as a side effect would mask the honest "no key present" failure and
strand a leafless key for `reconcileFromLegacy` to displace.

| Variable | Default | Purpose |
|----------|---------|---------|
| `CITADEL_SIGN_AEP_RECEIPTS` | unset (OFF) | Attach a signed `aep_receipt` alongside `grounding` on buffered chat-completion results. Requires `CITADEL_GROUNDING_GUARDRAIL` also on. Truthy: `1`/`true`/`yes`/`on`. |

### Signed work receipts + typed-unit work records (aceteam#10876 C7, citadel-cli#1272)

Dispatched node WORK — indexing (`FILE_INDEX`) and serving an embedding
(`embedding`) — attaches an **event-style v2 AEP work receipt** plus a
typed-unit `usage` record to its job output. This is a DELIBERATE POSTURE SPLIT
from the chat-completion receipt above, and the split is the single most
load-bearing thing to preserve:

| | Chat receipt (`CITADEL_SIGN_AEP_RECEIPTS`) | Work receipt (FILE_INDEX / embedding) |
|---|---|---|
| Default | OFF (opt-in env flag) | ON for dispatched work (no flag) |
| Signing unavailable | fail **OPEN** (job succeeds unsigned) | fail **CLOSED** (`jobs.ErrReceiptSigningUnavailable`) |

Do NOT change the chat path to match, or vice versa. `internal/aep`'s
`BuildSignedWorkReceipt` (a thin wrapper over `BuildSignedReceiptV2`, mirroring
`BuildSignedAppDeployReceipt`) is event-style: empty grounding, empty
`verdict_hash`, `action` ∈ `{index, embed_served, extract, ocr}` (unknown action
rejected). `citadel aep verify` needs NO change — the v2 branch is action-agnostic.

**The fail-closed sentinel and its routing.** `jobs.ErrReceiptSigningUnavailable`
mirrors `jobs.ErrFilesDisabled` exactly: the runner (`executeJob`,
`internal/worker/runner.go`) treats it as terminal on the FIRST delivery
(`source.Fail` + one terminal `error` event, reason `receipt_signing_unavailable`,
never Nack/retry — a retry can't make a missing key appear). The handlers
PREFLIGHT the signer (`WorkReceiptConfig.Preflight`) before the expensive walk and
also fail closed if `Sign` fails at emit time. `internal/jobs/work_receipt.go`
owns `WorkReceiptConfig` and the manifest hashing.

The convergent `nodeidentity.Store.Sign`/`PublicKeyFingerprint` MINT a key on
first use (via `GetOrCreateKey`), so `receipt_signing_unavailable` fires only on a
genuine unavailability — a nil signer (test/legacy posture), an unwritable/corrupt
identity dir, or a `Sign` error — NOT on first-use absence, where a work job
mints identity as a side effect exactly like the chat signer does (inheriting the
K-A "Residual" window: a root worker on a never-inited node can mint an
unregistered key whose receipts carry a fingerprint no `fabric_node_certs` row
matches until the operator's next `citadel init`/enroll heals it).

**Dispatched vs local_cli — the distinction is explicit, pinned by tests.** The
handler zero value (no `Signer`, `Dispatched=false`) NEVER signs and NEVER fails
closed — that is what `rag.Service` (`origin=local_cli`), the C1/C2 tests, and the
legacy `cmd/job_handlers.go` Nexus/diagnostic path get. Only the WORKER
construction site (`worker.CreateLegacyHandlersWithOpts`, wired from `cmd/work.go`
AND `cmd/controlcenter.go` via `LegacyHandlerOpts.WorkReceiptSigner` =
`nodeidentity.Convergent(network.GetNodeConfigDir())`) sets `Dispatched=true` + a
signer → fail-closed. The signer is INJECTED, never resolved inside
`internal/worker` (so a worker test never signs with the live node identity).
Because `nodeidentity.Convergent` never returns nil, production is always
fail-closed; nil-signer is the test/legacy posture. Pins:
`internal/jobs.TestFileIndexDispatchedFailsClosedWithoutSigner` /
`...LocalUnsignedIndexesFine`, `internal/worker.TestRunnerReceiptSigningUnavailablePublishesTerminalErrorWithoutRetry`
/ `TestCreateLegacyHandlers_FileIndexSignsWhenSignerWired` (the construction-site
guard).

**Namespace binding (the cross-org isolation).** A FILE_INDEX work receipt's
`input_sha256` is the hash of a per-stage manifest that BINDS the C2 index
namespace (`org_<id>/<name>`), so two orgs indexing byte-identical content produce
DISTINCT receipts (`TestFileIndexNamespaceBindsReceipt`). The result map carries
`work_manifest_sha256` == the receipt's `input_sha256` (the "manifest hash matches"
acceptance).

**The usage-record key fix.** A legacy handler's whole JSON output is wrapped by
`LegacyHandlerAdapter` as `Output["output"] = "<string>"`, so `buildUsageRecord`'s
top-level `_usage_*` read never saw FILE_INDEX/embedding metrics (zero tokens/bytes
recorded). `buildUsageRecord` now ALSO decodes that nested string and reads a
`usage` object (attribution + typed `units` + token/byte metrics + receipt
binding). The embedding handler meters `request_bytes`/`response_bytes` so
tokens AND bytes are non-zero (the acceptance). `internal/usage` schema is v2
(`PRAGMA user_version`, idempotent `ADD COLUMN` migration — node-local SQLite, no
tooling); the stream payload is `usage.PayloadVersion` "2.0". `OpenStore` sets
`busy_timeout` so a separate `citadel rag index` process can insert while
`citadel work` holds the WAL.

**Outbox = usage.db, exactly-once drain.** The syncer (`internal/usage/syncer.go`)
publishes ONE record per call and `MarkSynced`s it immediately, looping until the
backlog drains — so a node offline for an hour drains ALL buffered records on
reconnect in one cycle, and a partial-batch publish failure never re-sends an
already-published record. Dedup is `INSERT OR IGNORE` on the unique `job_id`;
`citadel rag index` generates a unique `local:index:<rand>` id so repeated local
runs don't collide. Pins: `TestSyncerOutboxReplayExactlyOnce`,
`TestSyncerPartialFailureNoDoubleSend`, `TestSchemaV2MigrationPreservesV1Rows`.

**Deferred (documented, not silent):** `extract`/`ocr` work-receipt actions are
defined in `BuildSignedWorkReceipt` but not WIRED to any handler — those are the
sandboxed-extractor (A-side) slice; wiring the fail-closed gate onto
`ExtractionHandler` would be scope creep on this security PR. The legacy
`cmd/job_handlers.go` Nexus agent path is unsigned (not the dispatched-worker
target). The aceteam Python verifier (aceteam#9287) may need the new actions
added to its event-style "skip verdict recompute" set — cross-repo.

### Service Idle Detection and Auto-Stop (citadel #416)

Managed services carry a per-service usage/idle signal so a node can tell whether an engine is actually being used or is pinning VRAM/RAM while idle. This is surfaced on the heartbeat and to operators, and can optionally drive auto-eviction.

**Signal sources** (`internal/status/`):
- `idle.go`: `IdleTracker` scrapes the engine's own Prometheus `/metrics` (vLLM request counters + running/waiting gauges) for a precise `last_request_at` / `idle_seconds`. When it cannot scrape, it reports NO signal rather than a misleading "idle since startup". `idleCapableEngines` (`engines.go`) names which engines this covers — read it, don't assume it's "every engine" (citadel #691 is exactly that assumption failing).
- `footprint.go`: `FootprintIdleTracker` derives idle from CPU/GPU utilization for engines with no request counters, plus `ServiceFootprint` (CPU/RAM/VRAM) and the `IsHeavyAndIdle` eviction-candidate predicate; `RecordActivityCounter` (`idle.go`, used from `attachDerivedIdle`) derives a `last_request_at` from a container's NetIO counter (#433) when a real reading is available. Both are coarser than a scraped request counter and depend on the container runtime reporting usable stats.
- `request_recorder.go`: `RecordEngineRequest` (citadel #691) is a third, DIRECT source — not scraped or inferred. The gateway's chat router (`internal/gateway/chat_route.go`) and the worker's `llm_inference` handler (`internal/worker/llm_inference.go`) call it at the moment THIS node dispatches a request to a local engine, so an engine with no cooperating metric (ollama, bonsai, a backstop-reported diffusers/sglang) still gets a real `last_request_at` instead of "never". Coverage limit: it only sees requests that flow through this node's own routing paths (a peer or human hitting the engine's host port directly is invisible to it, same limit the other two signals have for non-vLLM engines) — and it is process-local, unpersisted memory, so a short-lived `citadel status`/`citadel services` invocation and a long-lived `citadel work`'s heartbeat can disagree about the same engine's `last_request_at` (see `request_recorder.go`'s package comment for why, before concluding either is wrong).
- `Collector.applyNodeRoutedRequestSignal` (`collector.go`) is what owns the merge order between these three, run once on the fully-assembled heartbeat status: it may only ADD a `last_request_at` or REDUCE reported idleness relative to what the scrape/footprint signals already decided, never manufacture idleness a more precise signal ruled out (`mergeNodeRoutedSignal` states the exact rule and why the direction is load-bearing, not cosmetic — `SERVICE_AUTO_STOP_WHEN_IDLE` reads the result).
- All three attach an `*IdleState` inline to each `ServiceInfo`/`AppInfo` in the heartbeat (`idle` / `idle_seconds` / `last_request_at`). Additive and back-compatible: absent when unknown. The platform reads these per-service fields directly; there is deliberately no separate `service_usage` map.

**Operator view:** `citadel services` runs one collection and prints each managed service/app with usage (busy / idle `<dur>` / unknown), footprint, and eviction-candidate notes. Distinct from `citadel service` (alias `svc`), which manages Citadel itself as a system service.

**Optional auto-stop-when-idle** (`autostop.go`, default OFF): when `SERVICE_AUTO_STOP_WHEN_IDLE=true`, `citadel work` stops any service confirmed idle past a threshold to reclaim GPU/RAM. Safety contract:
- Default OFF; never auto-evicts unless explicitly enabled.
- Acts ONLY on a concrete idle signal past threshold (`IdleState.Idle && idle_seconds >= threshold`); an absent/unknown signal is never treated as idle.
- Threshold: `SERVICE_AUTO_STOP_IDLE_SECONDS` (falls back to `SERVICE_IDLE_THRESHOLD_SECONDS`, default 300s; a zero/invalid value is clamped to the positive default).
- The reconciler runs off the heartbeat's existing collection (an `OnStatus` callback on the publisher), so enabling it adds no extra `docker stats` / `nvidia-smi` sweeps on an already-contended node.
- Routes stops by entity kind: manifest/embedded services via the compose `down` path (`ServiceHandler.StopServiceByName`), catalog apps via `apps.Stop`. Both are covered so the common idle-GPU-hog case (a catalog app) is not silently skipped. Every stop is logged.
- A pinned service is never a candidate (`AutoStopReconciler.Candidates` skips `ServiceInfo.Pinned`).

**Per-service idle unload (citadel-cli#2884, first slice).** A manifest service may set `idle_unload_after` (for example `15m`); `status.ParseIdleUnloadAfter` owns the accepted form and `status.IdleUnloadThresholds` drops pinned services and refused values. `cmd.newAutoStopReconciler` builds the reconciler when the node-wide gate is on or any service sets one, and with the gate off only those services are touched. The stop is `StopServiceByName` (no durable marker), so the next request brings the engine back through model hotswap with its `model_warming` answer. Values are read at worker start. The field is modeled in `cmd/manifest.go` and both `internal/jobs` manifest structs. Not built yet: the background GPU class, external consumers and per-GPU holder visibility. Tests: `internal/status/idle_unload_test.go`.
- Runtime assumption: the stop calls use the `docker` runtime (matching the existing SERVICE_STOP job path and the docker-only `apps` package). On a podman-preferred node the engine idle *detection* is podman-aware but the auto-stop call would fail safe (logged warning, no eviction). Making the shared stop path runtime-aware is a documented follow-up.

Environment variables:

| Variable | Default | Purpose |
|----------|---------|---------|
| `SERVICE_IDLE_THRESHOLD_SECONDS` | `300` | Seconds without a request before a service is reported idle in the heartbeat. |
| `SERVICE_AUTO_STOP_WHEN_IDLE` | unset (OFF) | Opt-in to auto-stop idle services. Truthy: `1`/`true`/`yes`/`on`. |
| `SERVICE_AUTO_STOP_IDLE_SECONDS` | idle threshold | Idle seconds before auto-stop acts. |

### Dynamic Inference-Queue Resubscription (citadel #612)

`capabilities.InferenceQueues(caps, serving)` is evaluated ONCE, at `citadel
work` startup (API-mode queue resolution in `cmd/work.go`). A node with no
static GPU-derived queue (`GPUInferenceQueues` empty -- no discrete GPU) and no
serving engine yet at boot gets no inference queue at all there. Previously
that was permanent for the process's lifetime: a platform `SERVICE_START` that
starts an engine minutes later (the console model-deploy path onto a fresh
node) would never be picked up without a worker restart.

`worker.InferenceQueueReconciler` (`internal/worker/inference_queue_reconciler.go`)
closes the gap by re-checking `nodeIsServingModels` (the same
`status.DiscoverLocalEngines`-backed, #649-safe check startup already uses) on
every heartbeat tick and calling the source's existing `AddQueue` on the
false->true transition. It does not poll on its own -- it rides the
heartbeat's existing ~30s `OnStatus` tick, which now **fans out to multiple
registered callbacks** (`SetOnStatus` in `internal/heartbeat/redis.go` /
`api.go` appends rather than replaces) so this reconciler and #416's auto-stop
reconciler can both subscribe without clobbering each other.

Deliberately subscribe-only, matching what `JobSource.AddQueue` actually
offers (there is no `RemoveQueue`): once subscribed the reconciler stops
probing for good, and it never un-subscribes when an engine later stops --
direct-Redis mode already tolerates a node staying subscribed to
`jobs:v1:gpu-general` while idle unconditionally, so this is not a new
tradeoff. Wired in API mode only: direct-Redis mode's `ResolveQueues` already
joins `jobs:v1:gpu-general` unconditionally regardless of `serving` (see
`cmd/work.go`'s direct-Redis queue-resolution block), so it has no analogous
startup-snapshot gap for this reconciler to fix.

**Construction is itself gated on the gap existing** (`missingQueues` in
`cmd/work.go`), not just what it does once built: `GPUInferenceQueues` is
unconditional on `serving`, so a GPU node's boot-time queue set already equals
`InferenceQueues(caps, true)` -- diff them, and a reconciler for that node
would have nothing to add, ever. Without this gate it would still self-limit
to one in-flight probe (see below) but would burn a `docker ps` every ~30s
forever with no possible payoff, which is exactly the sweep OnStatus reuse
exists to avoid. Only a node whose boot set is missing something (no discrete
GPU, not yet serving) gets a reconciler at all.

### Service Preemption and Node Pinning (citadel #577)

A `SERVICE_START` that declares a VRAM budget on a full GPU auto-evicts
(preempts) other services to make room — UNLESS they are pinned. Generalizes the
#416 idle signal + #6018 VRAM-fit + durable `desired_status: stopped`.

**Manifest field — `pinned_services` (node-wide allowlist):**
```yaml
# citadel.yaml
pinned_services:
  - bonsai          # never preempted
services:
  - name: bonsai
  - name: vllm      # preemptible (the default for anything not pinned)
```
Modeled on both `CitadelManifest.PinnedServices` (`cmd/manifest.go`) and the
minimal `serviceManifest.PinnedServices` (`internal/jobs/service_handler.go`).
Empty/absent ⇒ every service is preemptible.

**Pure decision (`internal/status/preempt.go`, unit-tested):**
`PlanPreemption(candidates, requiredVRAM, availableVRAM) PreemptPlan` decides
which non-pinned services to stop. Contract:
- `requiredVRAM==0` (no declared budget) ⇒ Fits, no preemption. Never evict on an
  absent signal.
- Already fits (`availableVRAM >= requiredVRAM`) ⇒ Fits, no preemption.
- **Pinned candidates are NEVER stopped.** If the deploy can't fit after stopping
  every non-pinned service, `Fits=false` and `Blocked` names the pinned VRAM
  holders → the deploy is REJECTED (job FAILURE).
- Ordering is **idle-first** (stop idle before busy) then **largest-VRAM-first**,
  name-ascending tie-break. Busy non-pinned services ARE preemptible — idle is
  ordering, not a gate.

**Executor (`ServiceHandler.preemptForVRAM`):** runs inside the docker
`serviceStart` branch, gated on the target **not already running** (an
already-running / model-recreate start already holds its VRAM). Collects live
node status once (free VRAM from `GPUMetrics`, per-service `Footprint.VRAMBytes`,
instantaneous idle via `status.FootprintActive` — NOT the debounced
`FootprintIdleTracker`, which reads non-idle on a fresh collector), builds
candidates, and executes the plan. Each eviction is **durable**: it sets
`desired_status: stopped` THEN compose-downs (the SERVICE_STOP path), so the
manifest reconcile does not restart it out from under the incoming deploy (the
#528 VRAM-cascade gotcha). Preemption is therefore **sticky** — an evicted
service stays down across reboots until an explicit `SERVICE_START` (which clears
the marker) brings it back.

**VRAM budget is a NEW payload contract, currently INERT.** `preemptForVRAM`
reads `vram_mb` (preferred) or `vram_gb` from the `SERVICE_START` payload
(`parseRequiredVRAMBytes`). The aceteam backend does **not** yet forward it
(`fabric_provision` dispatches only `{service, model}`; DeployModel's
`vram_budget_gb` is explicitly "not yet forwarded to Citadel"), so preemption is
a no-op until the backend sends one of these keys. **AceTeam-side follow-up (different
repo):** forward #6018's VRAM-fit budget as `vram_mb` on the model-deploy
`SERVICE_START` dispatch.

**Surfacing:** `ServiceInfo.Pinned` rides the heartbeat (`pinned`, omitempty);
`citadel services` shows a `PIN` column (`pinned` / `preemptible`; `-` for apps,
which are not pinnable via this service-level allowlist). Collectors are fed the
allowlist via `CollectorConfig.PinnedServices` (the `citadel work` heartbeat path
and `citadel services`).

**Known limitations / follow-ups:**
- The decision dimension is VRAM only; RAM preemption is a documented follow-up.
- Catalog apps are not pinnable and are excluded from preemption candidates here
  (the eviction path is the service compose-down); the #416 auto-stop reconciler
  still handles idle catalog apps separately.
- The TUI control center collector is not yet fed `PinnedServices` (heartbeat and
  `citadel services` are); low-priority follow-up.

### GPU arbitration: per-service `gpu:` block, priority preemption, restore

A service may declare `gpu: {vram_mb, priority, preemptible}`
(`status.GPURequirement`; defaults priority 0, preemptible true, vram from
`status.EngineVRAMEstimateMB` when `vram_mb` is unset). It is modeled on all
three manifest structs (`cmd.Service`, `jobs.manifestService`,
`jobs.ManifestService`) together with the `preempted_by` / `preempt_reason`
markers, so no rewrite drops them.

- `status.PlanGPUAdmission` owns the pure per-GPU decision: which strictly
  lower-priority preemptible holders to stop, or a refusal naming the
  shortfall in MB. Equal priority never preempts.
- Every request must fit with per-card headroom
  (`status.GPUAdmissionHeadroomMB`: 5% of the card, 512 to 2048 MB). A
  running holder that declares `vram_mb` is charged its declared peak
  (`GPUHolder.ReservedMB`): the part it has not allocated yet is subtracted
  from free memory, so a service still loading (or an idle engine that
  unloaded) is not invisible to the next admission. Effective free memory
  stays signed (an over-committed card is negative); clamping it would credit
  a victim's stop twice.
- A running holder with no measurable VRAM (a native engine: footprints only
  follow container pids; or a container whose footprint did not resolve) is
  credited with the cards' unattributed used memory (used minus every
  measured service and app footprint, handed out in name order), and only the
  rest of its declaration is pending. This avoids counting a loaded native
  twice; it can only under-charge (driver overhead and unmanaged processes
  look like the native's memory). `collectNodeStatusForAdmission` adds
  serving native services with a gpu block that the collector did not report
  (`addServingNatives`), and the collector's `compose ps` carries
  `services.HostPortEnv()` (`composeStatusEnv`) so embedded composes resolve.
- Every admitted start is a GPU transition (`internal/jobs/gpu_transition.go`):
  `beginGPUStart` takes a node-wide lock in `<config>/gpu-arbitration/`
  (taken AFTER the fine-tune reservation lock, never before; rollback starts
  inside it re-enter through a context marker), runs `admitGPUDetailed`,
  stops victims with `stopVictim` (verified down: an adopted or host-managed
  engine that reports running fails the preemption) and waits for their VRAM
  to show as free. `commit` / `abort` end it; `confirm` is the post-start
  placement check (an exit within the settle window fails the start, running
  without VRAM on the card only warns, because lazy loaders hold none; a
  cancelled context ends it as unconfirmed, not failed). A start that crashed
  in that window is stopped first (`stopFailedStart`: compose down even while
  the container is restarting, then verified down); if that fails its victims
  stay down. An aborted start that had preempted rolls its victims back
  (`RollbackPreemption`, highest priority first, operator-stopped victims only
  lose the tag) and enters a doubling restart backoff (30 s to 15 min, side
  file `backoff.json`) during which it may not preempt.
- Entry points: SERVICE_START (docker and native branches of
  `serviceStart`), and in cmd `beginGPUStart` / `gpuAdmittedStart`
  (`startServiceForHost`, `startNativeServiceWithOwnership`, the TUI start and
  restart, `citadel run --restart`). Targets without a block keep
  `preemptForVRAM`. Victims are tagged `preempted_by` BEFORE the stop and
  their `desired_status` is never written. A service still tagged by a
  running preemptor is refused unless admission proves it fits, so a
  block-less victim cannot be restarted beside the engine;
  `liveModuleOps.Start` answers a held victim without a manifest write.
- `jobs.ServiceHandler.RestorePreempted` owns restore after the preemptor's
  operator stop (SERVICE_STOP job, `cmd.afterOperatorStop` from `citadel
  stop`, module stop and the TUI). Each victim is re-read before it is acted
  on: one now desired-stopped only loses its tag, one tagged by another
  service since is left alone, and a tag is cleared only while it still names
  the stopped preemptor. It waits for the stopped preemptor's VRAM to clear and
  retries a refused restore until the release window ends.
- `cmd.servicePreemptionHeld` is the boot/health predicate: a tagged service
  stays down only while its preemptor is installed and not desired-stopped.
  After each boot pass `RestoreStalePreemptions` restarts victims whose
  preemptor is not running (also before `citadel run` exits on a failed
  start). Start loops (`citadel run`, `citadel run --restart`, the boot pass)
  re-read each service with `refreshManifestService`, and cmd
  `beginGPUStart` re-reads the service when given a config dir, so a service
  an earlier start in the same pass preempted is judged by its current tag.
- `neverPreemptSet` makes `preemptible: false` behave like `pinned_services`
  in `preemptForVRAM` too. Job-scoped reservations (`Reserve*`) still honor
  only `pinned_services`.
- Per-GPU placement of running services comes from
  `ServiceFootprint.VRAMMBByGPU` (compute-apps `gpu_uuid`). Without it, a
  holder is placed only on a single-GPU node. The heartbeat's
  `gpu_arbitration` looks up module services the heartbeat collector does not
  list by container name, without adding them to `services`.

Tests: `internal/status/gpu_admission_test.go`,
`internal/jobs/gpu_arbitration_test.go`, `internal/jobs/gpu_transition_test.go`,
`cmd/gpu_arbitration_test.go`.

### Per-job resource isolation: RAM cgroup ceiling + citadel-side VRAM preflight estimate (citadel #831)

Design doc: [docs/design-resource-isolation.md](docs/design-resource-isolation.md)
(read it for the full RAM-vs-VRAM tractability analysis; MIG/MPS hard VRAM caps
are explicitly parked there — #842/#843 — and NOT part of this). Both halves
below are gated behind ONE opt-in flag, default OFF:

| Variable | Default | Purpose |
|----------|---------|---------|
| `CITADEL_RESOURCE_ISOLATION` | unset (OFF) | Enables both mechanisms below. Truthy: `1`/`true`/`yes`/`on`. |

Off by default because both can newly refuse or durably affect a GPU-service
start on a node that has never seen that happen — the same posture this
codebase already uses for every toggle that changes eviction/refusal behavior
(`SERVICE_AUTO_STOP_WHEN_IDLE`, `CITADEL_GROUNDING_GUARDRAIL`,
`CITADEL_ENERGY_SAMPLING`, ...). The design doc's owner decision (2026-08-25,
on citadel#831) resolved the POLICY ("real cgroup for RAM," "preflight-only,
refuse fast for VRAM," "no on-node wait queue") but left exact reserved-floor
SIZING an open question (§6 Q1) — this flag is the deliberate way to light the
mechanism up on a node an operator has reviewed, without waiting for the
sizing question to be fully closed or for the backend to start forwarding
`vram_mb`/`ram_mb`.

**1. RAM cgroup ceiling for GPU services (`internal/jobs.applyRAMIsolation`,
`internal/catalog/ram_override.go`, `internal/status/ram.go`).** Extends the
existing `.sandbox.yml` override delivery (`catalog.GenerateHardeningOverride`,
Service Management section above) to the population it deliberately EXEMPTS —
GPU/inference services — but with a NARROWER override (`mem_limit` only, no
cap-drop/read-only-rootfs, delivered as a separate `<name>.ram.yml` so the two
overrides never collide) and a generous, dynamically-derived ceiling instead of
the Tier-2 2GB default. `status.RAMBudgetBytes(availableRAMBytes,
pinnedRAMBytes)` computes it: `SystemMetrics.MemoryAvailableGB` minus the
RUNNING `pinned_services`' own measured `Footprint.RAMBytes` minus a 2GiB OS
headroom. When that would fall below a 2GiB viable minimum, it returns 0 ("no
safe ceiling") rather than clamping UP to that minimum — a clamped-up value
would be a fabricated number with no relationship to what's actually free,
and applying it as a real inference engine's `mem_limit` reproduces the exact
failure this mechanism exists to prevent, just reached a different way;
`applyRAMIsolation` treats 0 as "skip isolation for this start" (fail open),
same direction as every other decision here. Regenerated on every
`SERVICE_START` for a GPU service that is not already running
(`ServiceHandler.serviceStart`'s docker branch, alongside `preemptForVRAM`) —
a runaway process is then killed by ITS OWN cgroup `memory.max` before the
host's global OOM killer has to pick a victim across every container on the
box (the incident that motivated #831: a CPU-offloaded ~19GB text encoder
OOM-killed an unrelated production container). `cmd/service.go`'s boot-time
start path (`composeFileArgs`) deliberately does NOT apply this override, even
though `catalog.ExistingGPURAMOverride` exists and would resolve it: that path
has no per-call access to `CITADEL_RESOURCE_ISOLATION`, so a file left over
from an earlier opted-in run would keep applying after an operator turns the
flag back off, silently defeating the opt-out. Only the job-driven
`SERVICE_START` path applies (and can refuse on) this override today.

**RAM preflight is a separate, narrower check bundled into the same call**
(`status.PlanRAMPreflight`): mirrors `PlanPreemption`'s (#577) and
`planDiskPreflight`'s (#828, `internal/jobs/disk_space.go`) fail-open/
fail-closed contract exactly — a `SERVICE_START` payload's `ram_mb`/`ram_gb`
(mirroring `vram_mb`/`vram_gb`; the aceteam backend does not send either
today) of `0` (absent) ALWAYS fits (never refuse on an absent signal); a
declared requirement that exceeds the RAM budget is the ONLY refusing case — a
confirmed shortfall, never a guess, returned as a job FAILURE with a precise
"needs X, node has Y" message, per the owner's "refuse fast, clear error"
decision. Unlike VRAM (#577), RAM isolation does NOT preempt/evict other
services to make room — the design doc scopes RAM preemption as a documented
follow-up; RAM safety here comes entirely from the per-service cgroup ceiling,
never from stopping something else.

**2. VRAM preflight's citadel-side estimate (`internal/jobs.
resolveRequiredVRAMBytes`).** #577's `preemptForVRAM`/`PlanPreemption` has
been real, tested, wired code since #577 shipped — but inert on a live deploy,
because it only fires when the `SERVICE_START` payload carries `vram_mb`/
`vram_gb`, which the aceteam backend has never sent (see the Service
Preemption and Node Pinning section above). `resolveRequiredVRAMBytes` closes
that gap WITHOUT waiting on the backend: the payload-declared value still
wins unconditionally when present; only when it's absent AND resource
isolation is opted in does it fall back to `status.EngineVRAMEstimateMB`, the
SAME per-engine VRAM provisioning-budget table the model-hotswap swap planner
(`internal/worker/swap.go`) already uses as ITS OWN fallback when it has never
measured a given (engine, model) pair (citadel#689) — one table, two
consumers, no new numbers invented. `EngineVRAMEstimateMB` is already a
conservative PROVISIONING budget (sized above half a 24GB card for the big
engines — see its doc comment in `internal/status/hotswap.go`), so no
additional margin is applied on top here; the swap planner's OWN separate
1.15× margin on a MEASURED footprint (`vramFitMarginFactor`, `internal/worker/
swap.go`, citadel#874) is a different code path entirely and is untouched by
this change.

### TEI batching and indexing failure boundaries (citadel-cli#1260)

`jobs.teiEmbeddingOperation` owns readiness and `/info` discovery once per job
or index walk, not in a process-wide URL cache. It applies bounded,
parent-context-aware requests and validates the complete ordered result before
a file can be published. `FileIndexHandler.Execute` keeps operation-wide
readiness failure, parent cancellation, root traversal failure, and storage
failure fatal; individual embedding failures against a ready service increment
`files_failed` and continue without pruning that file's prior row. Upstream
response bodies must never appear in continuation logs. Both local index CLI
entry points report `PARTIAL` when any file fails. Tests in
`embedding_handler_test.go`, `embedding_batch_test.go`, and `file_index_test.go`
pin these boundaries without reaching a live TEI service or index.

`doctext.KindOf` owns which files `FileIndexHandler.Execute` treats as documents
(PDF and DOCX, by extension) rather than raw text, and `doctext.Extract` owns
the bounded text-layer read. It never OCRs. PDF is parsed in a child process:
`doctext.RunChildIfRequested` (first call in `cmd/citadel/main.go`) turns this
same binary into the child, and `extractPDFInChild` owns the parent side, a
one-child-at-a-time semaphore held until the child is reaped, the wall-clock
kill (process group, or a kill-on-close job object on Windows), the stdout cap
and the minimal child environment. The memory bound belongs to the child:
`startMemoryGuard` exits it past `ChildMemoryCeiling` on every OS,
`applyHardMemoryLimit` adds an RLIMIT_DATA backstop (enforced on Linux, best
effort on macOS) and the Windows job object caps process memory; there is a
short window on Windows before the child joins the job. A child killed by any of
these is `ErrExtractorFailed`, one that rejects the file is `ErrMalformed`, one
past the deadline is `ErrTimeout`; each is `files_failed` and never aborts the
walk. DOCX stays in-process, bounded by `docxEntryCount` (checked before the
archive index is built), the inflated-entry cap, the nesting cap and
`appendCapped`, the single place the output cap is enforced. `max_doc_bytes` is
clamped to `doctext.MaxFileBytesCeiling`. A document with no text is
`doctext.ErrNoText`: `Execute` counts it as `files_no_text_layer`, never indexes
it and drops that path's earlier rows. A corrupt, timed-out or too-large
replacement of an indexed document keeps the earlier version's rows, as a text
file does, because prune removes only vanished paths. `hashDocumentIndexFile`
over the raw file is the skip identity, and `nodeindex.Store`
`SetDocumentOutcomeContext` remembers an outcome by that hash so an unchanged
file is not parsed again on later runs (`doctext.ChildStarts` lets tests prove
it). `doctext.Remember` owns which outcomes qualify: only a child that ran to
completion and rejected the file, a no-text document, or the child's own
memory-ceiling exit. A timeout, signal death, unknown exit code, unstartable or
mis-wired child is transient and never remembered; remembered `failed` rows also
expire (`failedOutcomeTTL`) and `doctext.Version` is part of the hash. The child
is `selfExe` (`/proc/self/exe` on Linux, so a binary replaced by an update cannot
change which build runs), carries a marker env var and its own deadline, and on
Linux dies with the worker (`Pdeathsig`); a binary started as a child that never
called `RunChildIfRequested` exits with a message instead of running as one. `UpsertFileExtractedContext` records the method per file
(`indexed_files.extraction`, added by `ensureExtractionColumn`, which tolerates
concurrent first opens). Fixtures come from `doctexttest`; the safety bounds are
pinned by `child_test.go` and `doctext_test.go`, and any test package that
indexes PDFs needs a `TestMain` calling `RunChildIfRequested`.

### Heavy slot: `citadel run --class heavy -- <command>` (citadel-cli#2181)

`heavyslot.Slots.Acquire` owns who may run a heavy command now: one OS file
lock per slot under `network.HeavySlotsDir`, so concurrent heavy runs on one
host queue instead of stacking, and a crashed holder's slot is freed by the
kernel. `heavyslot.ResolveCount` owns the slot count (`CITADEL_HEAVY_SLOTS`,
refused rather than defaulted when malformed). `heavyslot.Execute` returns the
command's own exit code (128 plus the signal for a killed one) and appends a
record to `heavyslot.Journal`, which carries the program's base name only,
never argv. Peak memory is the kernel's rusage max RSS of the command, labeled
by `peak_memory_source`; it is not a per-run cgroup figure yet. The worker
heartbeat reads the journal through `cmd.heavyRunActivity` into
`NodeStatus.HeavyRuns`. Locks are POSIX only; other platforms refuse. Tests:
`internal/heavyslot`, `cmd/run_heavy_test.go`.

### Job-scoped GPU reserve/evict/restore (citadel #832)

`internal/jobs.ServiceHandler.Reserve` / `.Release` / `.ReconcileOrphanedReservations`
extend #577's preemption with an auto-RESTORE leg, so a caller (a future job type,
not wired up yet) can hold a guaranteed VRAM budget for its own lifetime and have
whatever it evicted come back automatically — including across a crash. It reuses
#577's decision unchanged (`buildPreemptCandidates` + `status.PlanPreemption`); the
new piece is durable per-service tagging.

**The marker IS the reservation — no separate ledger file.** `Reserve` durably
tags every service it stops with `evicted_by_job: <jobID>` (plus
`evicted_prior_status`, the service's `desired_status` immediately before
eviction) via `setEvictedMarkersInManifestFile`, the same yaml.Node-surgery
pattern as #577's `desired_status`. `Release(jobID)` restarts exactly the
services carrying that tag and, only on a successful restart, clears both
markers — restoring `evicted_prior_status` rather than unconditionally
clearing it, so a service an operator had already marked stopped (e.g. a prior
`SERVICE_STOP` whose compose-down failed, leaving it running and therefore a
preemption candidate) comes back with that same stopped intent, not silently
flipped to start-on-boot. A service whose restart fails KEEPS its tag, so a
retried `Release` (or the crash reconcile below) picks it up again — this is
what makes `Release` idempotent and safe to call more than once.

**Tag-scoped restore, not blanket restore.** `Execute()`'s `SERVICE_START` and
`SERVICE_STOP` branches both clear a service's reservation tag as part of
handling an explicit operator/platform action — operator intent is a stronger
signal than a pending reservation, and clearing it here is what keeps a later
`Release` for the now-irrelevant reserving job a harmless no-op instead of an
unexpected extra restart of a service the operator stopped for an unrelated
reason.

**Crash-safety is a call-site precondition, not an assumption — and the
precondition covers only ONE of two competing-consumer doors.**
`ReconcileOrphanedReservations` takes a required `holdsWorkerLock bool` and
refuses outright when false — it does not infer or trust call order. The
argument "any `evicted_by_job` tag found here is orphaned" is only true when
exactly one worker can be live for this node: this `ServiceHandler` has
created no reservations of its own yet at that point, so a tag can only be
left over from a previous process invocation that exited before releasing it.
The only correct call site is `cmd/work.go`'s `runWork`, immediately after a
successful `worklock.Acquire`, before the job consume loop starts.

`internal/worklock` now guards both `citadel work` and the control-center TUI's
owned worker path. `cmd/controlcenter.go:acquireControlCenterWorkerLock` takes
the same lock before worker initialization; contention makes the TUI
monitor-only, and other lock errors refuse a job consumer. The lock stays held
until `runWorkerWithAutoUpdater` has cancelled and awaited the updater after
`Runner.Run` returns. Reservation reconcile is still wired only in `runWork`,
so a future control-center reservation caller must decide whether to reconcile
on its own startup; it must not assume the lock alone performs that restore.

**Reserve's fit-check divergence from #577 is deliberate.** `preemptForVRAM`
skips the check (logs and proceeds un-preempted) when free VRAM can't be
determined — safe there, since a `SERVICE_START` with no fit signal just
proceeds. `Reserve` is an explicit ask for a *guaranteed* hold, so an unknown
free-VRAM signal is a hard error instead: silently granting an unverifiable
reservation would defeat reserving at all.

**Heartbeat surfacing.** `NodeStatus.GPUReservations` (`gpu_reservations`,
omitempty) lists active reservations by job id, fed by
`ServiceHandler.ActiveReservations()` — a pure manifest read — via
`CollectorConfig.Reservations`, wired only in `cmd/work.go`'s two heartbeat
collector construction sites (same pattern as `PinnedServices`/`SwapStats`; the
TUI control-center collector has the same not-yet-wired gap noted above). The
projection lives in `cmd/work.go`'s `reservationsFrom`
(`jobs.ReservationSummary` → `status.GPUReservation`), mirroring #717's
`swapStatsFrom` for the same reason: `internal/status` cannot import
`internal/jobs`. `TestReservationShapeParity` pins the two shapes stay in sync.

**Scope boundary (deliberate, citadel #832):** this issue is the on-node
primitive only — reserve/evict/restore plus crash-safe reconcile plus
heartbeat state. It does **not** wire Reserve/Release to any job type (no
caller exists yet) and does **not** pick a dedicated node across the fabric
(that's the platform's scheduler, a heartbeat consumer of `GPUReservations`).
A routine platform `SERVICE_START` targeting a reservation-held service mid-
reservation is not refused here — it clears the tag (per "tag-scoped restore"
above) and proceeds, silently defeating the hold; whether to refuse a
`SERVICE_START` during an active reservation is a future caller's policy
decision, not this primitive's.

**Tag-clearing is a job-path-only guarantee, not a universal one.** Only the
`Execute()` job dispatch path (`SERVICE_START`/`SERVICE_STOP`, i.e. a remote
operator/platform action) clears a service's reservation tag. The LOCAL start
paths — `citadel run --service X`, and boot-time `startManagedServices` — call
into the service-start machinery directly, bypassing `Execute()`, so they do
NOT clear it. An operator manually running a reservation-held service back up
this way leaves it still tagged `evicted_by_job`; a later `Release` for that
job then still finds it and rewrites its `desired_status` (though not its
running state — the start-side helpers already short-circuit on
already-running, so this is a manifest-only side effect, not a second start).
Latent and low-severity today (no caller reserves anything yet), documented
alongside the other local-start limitations above rather than fixed, for the same reason:
narrow, deliberate scope for the primitive PR.

### Model exclusivity: `run --exclusive` + local MCP deploy/evict (aceteam#8248/#8249, citadel#851's first caller)

Design: [docs/design-model-exclusivity.md](docs/design-model-exclusivity.md).
`internal/jobs/model_exclusivity.go` is #832's reserve/evict/restore
primitive's first real caller: `citadel run <service> --exclusive`
(`cmd/run_exclusive.go`) and three local MCP tools
(`local_model_deploy`/`local_run_exclusive`/`local_model_stop`,
`cmd/mcp_local.go`).

**The naive VRAM budget ("whole card minus a margin" fed into `Reserve`) is
unsatisfiable by construction** whenever VRAM is held by something
`status.PlanPreemption` cannot see as a candidate (an unmanaged process,
driver/CUDA overhead) — `Reserve` would refuse even though evicting
everything non-pinned is exactly what was asked and would free real VRAM.
`ServiceHandler.ReserveExclusive(ctx, jobID, exclude)` fixes this by skipping
the fit-check arithmetic entirely: it evicts every non-pinned RUNNING
candidate unconditionally (including one reporting `VRAMBytes==0` — a
genuinely exclusive ask does not selectively spare a service just because its
footprint measurement happened to read zero), tags each exactly like
`Reserve` does, and reports the ACTUAL resulting free VRAM on the returned
`Reservation` (`FreeVRAMBytes`/`FreeVRAMKnown`) rather than asking the caller
to have predicted it. It collects node status TWICE — once for candidates,
once after eviction for the real free-VRAM reading — so a test stub must
expect two `collectStatus` calls. Unlike `Reserve`, an unknown pre-eviction
free-VRAM signal is NOT a hard error: `Reserve`'s hard-error contract exists
to protect a fit CLAIM it is verifying; `ReserveExclusive` makes no fit claim
at all. `Reserve` itself is still used for the bounded alternative
(`--vram`/`vram_mb`): an ordinary, satisfiable ask for exactly N bytes.

**Ownership shape is deliberately (a) from the design doc's §2.3, not (b):**
the CLI process (or `citadel mcp`) calls `Reserve`/`ReserveExclusive`/
`Release` DIRECTLY — no worklock, no job dispatched into a running worker —
mirroring how `citadel module stop|start|restart` (#846) already calls
`liveModuleOps` directly. The design doc found no existing local
job-submission path into `internal/worker.Runner`; building one was judged
real, non-trivial plumbing, not a thin wrapper, so it was deliberately not
built for this. **Crash-safety consequence, stated plainly rather than
assumed away:** the `evicted_by_job` tag is durable, and `cmd/work.go`'s
`runWork` already calls `ReconcileOrphanedReservations` right after acquiring
`internal/worklock`, before its consume loop — so a CLI/MCP process that dies
mid-exclusive-run does not strand evicted services forever; the NEXT `citadel
work` boot restores them. But this is the EXACT hazard
`ReconcileOrphanedReservations`' own doc comment already names for a future
`#8248` caller: neither this CLI/MCP process nor the control-center's consume
loop holds `worklock`, so a `citadel work` that boots WHILE an exclusive
run/deploy is still legitimately in progress can conclude the tag is
orphaned and restore the evicted peers out from under it. This is a real,
live race on any node that might also run `citadel work` (or the
control-center) concurrently with a standalone exclusive run — not a
theoretical one closed off by this design. Closing it (owner identity on the
marker, mirroring `worklock`'s own stale-lock classification, or making
every job-consuming path acquire `worklock`) is deferred, tracked follow-up
work. `citadel module reservations release <jobID>` is the manual escape
hatch if this race (or any other stuck reservation) needs it.

**`citadel module reservations list|release`** (`cmd/module_reservations.go`,
the design's §2.6 escape hatch) are thin wrappers over the already-tested
`ActiveReservations`/`Release` primitives, with the same `--dry-run`/
`--expect-node` posture `citadel module stop|start|restart` has.

**`--node-dir` as a FLAG (not `CITADEL_NODE_DIR` as an env var) is refused**
by all three CLI/MCP entry points
(`refuseIfReservationNodeDirUnsupported`, `cmd/nodedir.go`): these paths call
`internal/jobs.ServiceHandler` directly, and that package's own
`ensureEmbeddedComposeFile` container-name-namespacing (citadel#860) reads
`CITADEL_NODE_DIR` from the environment ONLY — it cannot see cobra flags. The
flag form would silently namespace nothing while still durably
evicting/starting the real node's services — the exact citadel#853/#856/#860
incident class. Using the env var instead of the flag is fine (no
divergence) and is not refused.

**Naming collision, resolved:** the release-half tool is `local_model_stop`,
not `local_model_evict` — `MODEL_CACHE_EVICT` (`internal/worker/job.go`) is a
DIFFERENT, already-existing job type that deletes cached weights from disk;
`local_model_stop` only stops serving, consistent with `local_module_stop`'s
existing naming. It is deliberately overloaded to do two things depending on
state: always stops the engine serving the given model (resolved via the
SAME `gateway.ResolveChatModel` lookup `local_list_models`/`local_chat` use),
and — ONLY if an active reservation exists under `jobs.ExclusiveReservationJobID(engine)`
(a pure `HasActiveReservation` read) — ALSO releases it afterward, restoring
whatever `local_run_exclusive` evicted. **Order is load-bearing: stop the
target FIRST, then release.** Releasing first would restart evicted peers
while the target still holds its own VRAM, which can fail to fit or
needlessly contend for it — `TestLocalModelStopOrderingStopsBeforeRelease`
pins the call order directly.

The deterministic reservation id — `jobs.ExclusiveReservationJobID(serviceName)`
= `"exclusive:" + serviceName` — is the stable, documented contract every
caller (the CLI, both MCP tools, the escape hatch) computes independently
rather than passing an in-memory handle around, since #2.3(a)'s shape means
no handle survives between two separately-invoked calls.

### Document parsing is an engine role (citadel-cli#2298, slice 1)

`engine.EngineSpec.Role` and `.OutputFormat` (tables.go's `roleByEngine` and
`outputFormatByEngine`) own which engines parse documents and what each emits
natively; `TestRoleSetIsClosed` and `TestOutputFormatIffDocumentParse` pin the
closed sets. `docparse.Backend` is the one node-facing contract (page image or
PDF page in; Markdown, blocks on a 0..1000 grid, page metadata and a degraded
flag out). `docparse.UnlimitedOCR` owns the Unlimited-OCR mapping, including
when a response is degraded; `docparse.Set` owns validation, engine routing and
the output bounds. `status.Collector.documentParseEngines` owns the
`document_parse` heartbeat field.

`docparse.GraniteDocling` (slice 2) owns the `granite-docling` engine's request
and degraded-reason policy; `parseDocLang` (`doclang.go`) owns the DocLang to
Markdown/blocks conversion and its bounds, and `testdata/granite_page.doclang`
is a synthetic fixture, not real engine output. Which DocLang tags it knows is
the function's own business: read `dlKnown`, do not copy the list. Its image is
pinned by digest and its compose hash is registered; the benchmark slice owns
confirming the image's transformers version and the tag coverage against real
output. `engine.ModelVRAMEstimateMB` holds the per-size estimates.
`scripts/granite-docling-smoke.sh` is the manual GPU-host check.

Selection and dispatch (slice 3). `worker.DocumentParseHandler` owns the
`DOCUMENT_PARSE` job: why it is its own job type rather than a route on
`llm_inference`, why the page rides the payload inline, and its gating are in
that file's header. `docparse.ResolveEngine` owns the order (request engine,
node default, single installed parser) and refuses a stale default rather than
substituting another parser. `status.InstalledDocumentParseEngines` is the live
"is a parser installed" answer (a compose-file stat, no probe) behind both
`CanHandle` and the resolution, so the job is advertised exactly while one is.
`config.DocumentParse` (`document-parse.yaml` in the node config dir) owns the
node default: strict load, atomic save, set by the `documentParse`
APPLY_DEVICE_CONFIG field; `status.CollectorConfig.DocumentParseDefault` feeds
the heartbeat's `default` marker. `engine.ResolveModel` owns the `2b`/`500m`
aliases. The handler asks the node's one `SwapManager` to make the selected
engine resident; `SwapManager.preferSameRole` is the only parser-specific swap
rule (a resident parser is evicted before a chat engine, and only when VRAM
does not fit both), and the planner now sizes by `(engine, model)`. A resident
engine serving a different size than the node asks for is refused, not
restarted. `docparse.NodeBackend` builds the adapters with `Node` set, which
confines them to the engine's own loopback port, with no proxy. On direct
Redis a `DOCUMENT_PARSE` entry is deleted from the stream at terminal ack or
fail, and `RequeueUnservedOnQueue` deletes the original entry it requeues from
(for every job type) so an unserved retry strands no copy of the page; a job
aimed at this node that cannot be served is a terminal refusal
(`docParseUnserved`), not a Nack. API and WebSocket delivery have no deletion
yet. The node default's model applies to any request that selects the default
engine, named or not.

Benchmark harness (slice 4). `citadel docparse bench` (`cmd/docparse_bench.go`)
wires `internal/docparse/bench`, which owns the measuring and the report: every
edge (GPU reader, engine target, clock) is injected, so its tests need no GPU or
engine. `bench.ManagedTarget` starts engines only through the swap controller,
the node's own start path, and `docparseBenchController.Restore` puts back the
model selection a start persists. `docparse.LoopbackBackend` is how `--base-url`
reaches an engine it did not start: `NodeBackend`'s loopback rules with the port
free. `bench.Summary` records an image digest only with the source that
established it (`DigestFromInspect`, `DigestFromComposePin`, `DigestDeclared`),
never inferred. What each metric means and its limits are in
`docs/document-parse-benchmark.md`. `benchManagedPreflight` owns what managed mode
refuses (worker lock held or unreadable, pinned engine, resource isolation, a
node-dir override) and holds the worker lock for the run; `--base-url` takes
none of it. The bundled sample pages are generated by
`bench.GenerateSample` and pinned by `TestSampleSetIsUpToDate`.

### Per-engine tables are hand-synced, not generated (citadel #685, #686)

Engine identity (host port, request dialect, default model, idle capability,
...) is spread across roughly a dozen hand-maintained tables/switches instead
of one adapter interface — deliberate today, not an oversight; see
`docs/design-engine-adapter.md` for the full inventory and the migration plan
(explicitly deferred: this is a design doc only, no interface exists yet).
Three latent gaps that doc surfaced were fixed as bounded bug fixes (#685/#686
follow-up), each pinned by a test rather than restated here:

- `internal/status.resolveInstalledModel` (`hotswap.go`) is the read path for
  "what model would a stopped engine serve" — it now recognizes an
  `engineModelEnvVars` entry for `llamacpp`, so a persisted `LLAMACPP_MODEL`
  resolves and the engine becomes a swap candidate (`TestResolveInstalledModel_
  LlamaCppEnvOverrideResolves`). It deliberately still has NO `engineDefaultModel`
  entry: unlike bonsai/unlimited-ocr, llamacpp's compose has no single stable
  default GGUF (bring-your-own-model, deferred-load/router mode when unset) —
  fabricating one would advertise a model the engine cannot actually serve.
  `services/compose/llamacpp.yml`'s `${LLAMACPP_MODEL:+...}` idiom is what makes
  the env var meaningful; it did not exist before. SERVICE_START now writes it
  (see "llama.cpp model selection by SERVICE_START").
- `internal/status.managedProbeEngines` (`engines.go`) is the list the
  heartbeat's model/health probe iterates; it was missing `sglang` entirely,
  making it invisible to that probe, `EngineTypeFromName`/`DiscoverModels`/
  `CheckServiceHealth` (`models.go`), and `mesh.EngineTypeFromName`'s standalone
  duplicate (`internal/mesh/discovery.go`) all at once — one root cause, several
  consumers. Fixed together in one change (a partial landing, e.g. adding the
  engine to the probe list without the `DiscoverModels` case, converts a silent
  gap into a live per-heartbeat error instead).
- `internal/gateway.Server.SetModelSwapper` makes the node's model-hotswap
  manager REACHABLE from the gateway's chat-route path — it was constructed
  (`buildNodeJobHandlers`, `cmd/work.go`) after the chat router was wired and
  after the gateway had already started serving, so there was no point in
  startup at which a caller could hand it a valid reference at all. The fix
  (`cmd/gateway_swap.go`'s `swapManagerAdapter`) wraps the SAME
  `nodeSwapManager atomic.Pointer[worker.SwapManager]` the heartbeat's swap-stats
  reporting already reads, so `SetModelSwapper` can be called at
  gateway-construction time and resolve correctly once that pointer is
  populated later — no reordering of the existing startup sequence.
  **`resolveWithFallback` (`internal/gateway/chat_route.go`) is the follow-up
  that actually wires the swapper INTO the routing decision** (the
  construction-order fix above only made the reference reachable — it did not
  yet call it): on a `chatLister` (running-engine) miss, it also checks
  `installedLister` (`cmd/gateway_chat.go`'s `newInstalledModelLister`, which
  reuses `status.Collector`'s hotswap logic — `applyModelHotswap`/
  `collectInstalledEngines` — behind its own 30s TTL cache, gated on the SAME
  `hotswapConfigDir` enable/configDir check the heartbeat's installed-engine
  advertising already uses) for an installed-but-stopped engine that would
  serve the model, and calls `EnsureResident` before routing. This is the fix
  for "one node answers the same question two ways": before it, an
  installed-but-stopped engine 404'd on the gateway's HTTP chat path even
  though the SAME node would happily swap it in and serve it via the worker's
  job path. `EnsureResident` blocks only up to the swap manager's own wait
  budget (currently 15s, `worker.swapWaitBudget`) — not the full model load —
  so a swap still in progress when that budget elapses returns a 503 with the
  `model_warming` contract (top-level `status`/`model`/`eta_seconds`/
  `retry_after`, plus a standard `Retry-After` header) mirroring the worker
  job path's identical shape (`LLMInferenceHandler.warming`), rather than
  blocking the HTTP request for the full load. `citadel serve` never wires
  `SetModelSwapper` (constructs no `SwapManager`), so the fallback is simply
  never consulted there — `citadel work --gateway`-only, a documented,
  deliberate scope boundary, not a gap.

### Model Hotswap: residency invariant and swap rate bound (citadel #632, #687)

With `CITADEL_MODEL_HOTSWAP` on, an inference request for an installed-but-absent
engine triggers a swap (`internal/worker/swap.go`, `SwapManager`). Two rules
decide whether a swap may take VRAM from a resident engine, both in
`filterResidencyProtected`:

- The min-residency floor, and on top of it the **served-once invariant**: an
  engine that has had no request dispatched to it since it became ready is not
  evictable yet. A load that served nothing was pure waste, and the floor alone
  was shorter than a real load (a measured 78s load under a 60s floor), so a
  model could become evictable before it finished loading.
- The ceiling on that protection is the engine's **own load time** —
  `unservedResidencyCeilingLocked` prefers a load this node has actually MEASURED
  (`MeasuredLoad`) over the coarse table in `defaultLoadEstimate`.

An engine with no `readyAt` record — operator-started, or resident since before
the worker started — is protected by neither, deliberately: "we have no record"
must not read as "recently loaded", or a worker restart would make every
long-resident engine unevictable.

**The rate bound** (`checkSwapRate`, ledger in `swap_ledger.go`) counts swaps that
actually EVICTED something, so a node starting engines into its own free VRAM is
never limited. At the ceiling the node REFUSES: `SwapRateLimitedError` becomes a
job **failure** carrying `reason: "swap_rate_limited"`, not a `model_warming`
success — refusing honestly beats thrashing politely, and a node that quietly
warmed forever is indistinguishable from broken hardware.

The knobs are package vars (so tests need not sleep an hour) with the shipped
values pinned by `TestSwapAccountingDefaults` — change them there. The ledger is
in-process: the bound resets on restart, so a crash-looping worker can exceed it.

**LRU is real, not absent — what blocked it was durability, not the sort itself
(citadel #688).** `sortByLRU` (`swap.go`) already orders `preempt`'s candidates
least-recently-used first, and `touch` (called from every `EnsureResident`)
already keeps `m.lastUsed` current — but that map was purely in-process, so a
worker restart zeroed it and every engine looked equally "never used" until
fresh touches rebuilt real signal. `WithPersistence` (`internal/worker/
swap_persist.go`, a `SwapManagerOption`) closes that: `cmd/hotswap.go`'s
`newModelSwapManager` wires it to `<network.GetNodeConfigDir()>/swap-lru.json`
— the machine-convergent node config dir, NOT the invoker-scoped `configDir`
parameter also threaded through that function (see the `ConfigDir()` note
above for why those two differ) — so `lastUsed` survives the exact restart
that motivated this. Writes are debounced (`persistMinGap`, default 5s;
`touch` fires on every inference request, not just swaps) and best-effort
(a failed write is logged via `persistLogf`, never surfaced as a swap error);
reads degrade a missing/corrupt file to "no persisted recency" rather than
failing startup, mirroring the `TokenHashEntry.UnmarshalJSON` (#815)
lenient-parse reasoning. `pruneStaleLastUsedLocked` bounds the file against
entries for engines that are gone for good (uninstalled/renamed) — harmless to
eviction ordering either way (`PreemptInputs` only ever lists currently-running
engines as candidates) but otherwise unbounded growth once the map is durable.

`forget()` (called on every eviction) has never deleted `lastUsed` — verified
against git history before touching it — and #688 is explicit that it must
stay that way: an evicted engine should re-enter as "used recently", not
"never used", or an LRU-ordered candidate set thrashes (evict A, forget A, A
now looks coldest, evict A again before it ever serves). The comment on
`forget()` pins this so a future edit doesn't add that line back believing it
is symmetric cleanup with `readyAt`/`startedAt`/`servedAt` (which DO get
cleared there, deliberately — different lifecycle, not an oversight to match).
Promoting LRU to preemption's PRIMARY sort key (ahead of idle) is #688's
suggested fix #3 and is explicitly NOT part of this — only the two durability
defects blocking it are fixed here.

**Swap activity on the heartbeat (citadel #717).** `SwapManager.SwapStats()`
(swaps-per-hour, the evicting subset, the ceiling, and recent records) is
attached to the heartbeat as `NodeStatus.Swap` — `internal/status.SwapActivity`
— so "is this node thrashing?" is answerable without shell access. The swap
manager is constructed inside `buildNodeJobHandlers` (`cmd/nodejobs.go`), not at
the collector site, so `buildNodeJobHandlers` returns it as a second value and
`cmd/work.go` threads it to the collector via `nodeSwapManager`, an
`atomic.Pointer[worker.SwapManager]` — deliberately NOT a plain var like
`pubSubTransportFn`: the status-publisher goroutines (Redis, API, the `/status`
HTTP server) are already running by the time `buildNodeJobHandlers` returns and
`Store`s it, so `swapStatsFn`'s `Load()` on every heartbeat collection is racing
that one write. `pubSubTransportFn` gets away with a plain var only because it
is assigned before any reader goroutine starts — an earlier version of this
wiring copied that pattern without checking the ordering and had a real data
race as a result; if you touch this again, check which side of goroutine
startup the assignment falls on before choosing plain-var vs atomic.
`internal/status` cannot import `internal/worker` (worker already imports
status), so `SwapActivity`/`SwapRecord` are a hand-maintained mirror of
`worker.SwapStats`/`SwapRecord`; the projection is `swapStatsFrom` in
`cmd/work.go`, tested by `TestSwapStatsFrom` plus a reflection-based shape-parity
test (`TestSwapShapeParity`) that fails loudly if either side gains a field the
other doesn't mirror — e.g. #835's `Pulled`. Additive/omitempty: nil when no
swap manager is wired (hotswap disabled via `CITADEL_MODEL_HOTSWAP`, or no
config dir), so a hotswap-off heartbeat is unchanged. The control-center-only
collector (`cmd/controlcenter.go`) does NOT get this field yet — it also
doesn't wire `WorkerLiveness`/`PinnedServices`/`ModelHotswap`, a pre-existing
gap this doesn't widen; low-priority follow-up alongside the other
TUI-collector gaps noted under Service Preemption above.

**"Whether a swap pulled" is now reported, as a TRI-STATE (citadel #835, #717
part 2 — fixed).** `SwapRecord.Pulled *bool`: `true` (weights fetched),
`false` (resident-cache start), or `nil`/absent (unknown). The Go code driving
`docker compose up` still cannot observe a docker-based engine's weights pull
directly — it happens opaquely inside the container's own startup — so
`worker.SwapManager.runSwap` (`internal/worker/swap.go`) derives the signal
indirectly instead: it samples the engine's canonical cache directory
(`services.EngineCacheDirs`, via the new `status.EngineCacheDirSize`)
immediately before issuing `Start` and again once the engine reports ready —
grew ⇒ `true`, unchanged ⇒ `false`. An engine absent from
`services.EngineCacheDirs` (a future `ServiceMap` entry not yet added there)
resolves to `nil`, NEVER a guessed `false` — the exact #717 rule ("a guessed
field is worse than no field") this field exists to honor, now enforced by
`TestSwap_Pulled_NilWhenEngineUnmapped`. A swap that never reaches `ready`
(a `warming`/`blocked`/`failed`/`rate_limited` outcome) also leaves `Pulled`
nil — the pull, if any, may still be mid-flight when the outcome is recorded
(`TestSwap_Pulled_NilWhenSwapNeverReachesReady`).

Native ollama deliberately does NOT get a separate, more-precise signal
plumbed from `ensureOllamaModel` (`internal/jobs/service_handler.go`, which
already knows whether its own `ollama pull` fetched anything) — that would
mean widening `SwapController.Start`'s signature for one engine family, judged
disproportionate. Ollama gets the SAME dir-sampling fallback as every docker
engine, and it is exact there (not approximate): `ensureOllamaModel` runs
synchronously inside `Start`, so by the time `Ready` reports true the pull (if
any) has already completed and the sampled "after" size already reflects it.
Mirrored onto the heartbeat via `status.SwapRecord.Pulled` (same tri-state,
`swapStatsFrom` in `cmd/work.go`); `TestSwapShapeParity` is what would have
caught a field added to one side and not the other.

### Consume-Loop Watchdog, Self-Heal & Liveness (citadel #548)

A hung job handler must never silently stall the whole node. The wedge that
motivated this: a meeting/transcribe handler stuck in a `permission denied` +
"waiting for service to become ready" retry loop blocked the sequential consume
goroutine for 4+ hours. Heartbeats kept flowing from a separate goroutine, so the
node showed green while executing nothing. Three defenses (`internal/worker/`):

1. **Per-job watchdog (root fix, `deadline.go` + `runner.go`).** Every handler
   dispatch runs in its own goroutine bounded by a deadline (`executeWithDeadline`).
   On timeout the loop abandons the job and advances. `LegacyHandlerAdapter.Execute`
   now threads the worker's `context.Context` into `jobs.JobContext.Ctx` (landed
   after this section was first written; read via `JobContext.Context()`, which
   falls back to `context.Background()` for a caller that predates threading), so a
   context-cancel CAN unblock a legacy handler that actually selects on it —
   `internal/jobs`' three MEETING_JOIN wait loops are the first to do so
   (citadel#488). Most legacy handlers still don't select on it, though, so for
   THEM the goroutine+select here remains what keeps the loop alive on a timeout:
   the orphaned handler goroutine leaks until it finishes on its own. Timeout
   precedence: an explicit payload `timeout_ms` (backend budget, PR #552) wins;
   otherwise a **generous per-class fallback** applies so the wedge is bounded even
   when the backend sends no budget (the exact wedge condition). Classes:
   - Default 60min (`WORKER_JOB_TIMEOUT_SECONDS`): inference, shell, file, VNC.
   - Long 4h (`WORKER_JOB_TIMEOUT_LONG_SECONDS`): `MEETING_JOIN`, `COBROWSE` —
     real human-session length; 4h catches a wedge without killing a live meeting
     — plus `TRANSCRIBE_AUDIO` (citadel#1045): a caller-selected larger model on
     CPU transcribing a long recording runs several-x slower than real time and
     the default 60min tier would abandon it mid-transcription — plus
     `RUN_JOB_TEMPLATE`, whose render/encode work needs a generous cap but must
     not be allowed to wedge its serialized lane forever.
   - Unbounded (no fallback cap): model pulls/downloads, builds, `SERVICE_START`,
     `INSTANCE_PROVISION`, `AGENT_UPDATE`, `WHATSAPP_PROVISION` — opaque long
     progress; a blanket cap would risk killing a legit job. Set either env to `0`
     to make that tier unbounded. A watchdog abandon is terminal: it routes to
     `source.Fail` (DLQ), not `Nack`, so a hung job isn't retried into a repeat
     wedge (esp. important in sequential mode).

2. **Self-heal monitor (`selfheal.go`, default ON).** Backstop for a wedge the
   per-job watchdog can't catch (outside a handler, or watchdog disabled). Reads
   the shared `WorkerState` and exits non-zero (systemd `Restart=on-failure`
   restarts clean) only on a clear loss of progress: no poll for
   `WORKER_SELF_HEAL_STALL_SECONDS` (default 600) **while `in_flight==0`** (a busy
   long job legitimately stops polling, so in-flight gates it), or a single job
   in flight past `WORKER_SELF_HEAL_STUCK_SECONDS` (default 18000/5h, above the
   long cap). Skips while draining (auto-update) and during a startup grace.
   Disable with `WORKER_SELF_HEAL=false`.

3. **Heartbeat liveness (`internal/status/` `WorkerLiveness`).** The heartbeat's
   `NodeStatus.worker` now carries `consuming`, `last_job_consumed_at`,
   `last_poll_at`, `in_flight` so the platform can flag a "green but wedged" node.
   Read them together: `consuming==false && in_flight==0` ⇒ wedged;
   `consuming==false && in_flight>0` ⇒ possibly a legit long job. `consuming`
   (poll freshness) is the alarm; `last_job_consumed_at` alone is ambiguous
   (stale on an idle node). Additive/omitempty; the same `WorkerState` pointer
   feeds both the runner and the collector.

**Remote restart break-glass (`cmd/agent_tools.go`).** `/agent/worker-restart`
(the `citadel_worker_restart` MCP tool) now performs a real restart — it exits
non-zero for the service manager to restart, but **only when
`managedByServiceManager()` is true** (systemd sets `INVOCATION_ID`); otherwise it
degrades to guidance so it can never exit into a node nothing will bring back. The
aceteam MCP side already POSTs to this endpoint (no wiring change needed); it
should render the new `{ok:true, restarting:true}` response instead of the old
"not yet supported" guidance.

`cmd.exitForIntentionalRestart` owns the exit of a deliberate restart (this
endpoint and the worker-control restart job): it first runs
`service.ResetOwnRestartCounter`, which decides from `/proc/self/cgroup` which
unit is ours and whether we may reset it (user unit, or root in a system unit),
because systemd clears the RestartSteps counter only on an explicit start or
reset-failed, so every exit-restart otherwise climbs the crash backoff
(citadel-cli#1557). Self-heal and crash exits do not reset it.

| Variable | Default | Purpose |
|----------|---------|---------|
| `WORKER_JOB_TIMEOUT_SECONDS` | `3600` | Fallback per-job deadline for ordinary job types. `0` = unbounded. |
| `WORKER_JOB_TIMEOUT_LONG_SECONDS` | `14400` | Fallback deadline for long-session types plus RUN_JOB_TEMPLATE. `0` = unbounded. |
| `WORKER_SELF_HEAL` | on | Set falsey (`0`/`false`/`no`/`off`) to disable the self-heal monitor. |
| `WORKER_SELF_HEAL_STALL_SECONDS` | `600` | No-poll gap (with nothing in flight) before self-heal restarts. |
| `WORKER_SELF_HEAL_STUCK_SECONDS` | `18000` | Single-job in-flight ceiling before self-heal restarts. `0` = disabled. |

### Node execution model: claim/execute decoupling + bounded lanes (citadel #908, aceteam#8254)

`redis.Client.parseMessage`, `redisapi.ParseStreamMessage`, and the worker source
conversions preserve original queue payload bytes in internal `Job.RawPayload`
metadata (#1239). Request digests must use those bytes, not a reserialization of
the decoded handler map: whitespace, key order and large integer lexemes can
change during decoding. Absent bytes stay nil; the metadata is excluded from JSON.
The raw-payload tests in the Redis, Redis API and worker packages pin preservation
and serialization exclusion. This preparation does not persist terminal results
or change execution, authorization or acknowledgement behavior.

HTTP consume and WS receive boundaries retain passive delivery observations
(#1241): `deliverymetadata.CaptureHTTP`/`CaptureWS` own bounded original-wire
snapshots; conversions clone them without rebinding identity from mutable jobs.
The stdlib JSON decoder remains unchanged, so manual decoding is not a freshness
or invalidation hook. `deliverymetadata.Observation` stores its immutable record
behind an opaque function: Go's nested bad-verb formatting can bypass Formatters
and print secret-bearing private pointer fields. Its formatting/shape tests pin
that boundary. These observations do not enable durable execution or ACKs.
Authenticated HTTP-only durable claims, renewal, commit-before-publish and
shutdown/refusal behavior are documented in
[docs/durable-http-delivery.md](docs/durable-http-delivery.md). That source path
remains inactive until the paired canary and activation gates are satisfied.

`Runner.Run`'s fetch loop no longer conflates "claim a job" with "execute it"
(this is what `processJob` used to do inline, blocking `source.Next()` for the
whole handler run). Design doc:
[docs/design-node-execution-queue.md](docs/design-node-execution-queue.md). The
split, all in `internal/worker/runner.go`:

- **`claimJob`** runs SYNCHRONOUSLY in the fetch-loop goroutine: target-node
  filter, `WriteClaimed` (the claim-ack the backend's ~12s window waits on), and
  the cancellation check. So the claim-ack fires the instant a job is read,
  independent of how long execution takes or waits — the direct #908 fix.
- **`executeJob`** is everything after: handler lookup, the #825 GPU-slot gate
  (unchanged), the #548 watchdog/deadline (still started AT execution, never
  counting lane queue-wait), and terminal Ack/Nack/Fail. `finishSuccess` is the
  ONE success-terminal implementation (usage record → `WriteEnd` → `Ack`), reused
  by the inference queue-wait path so there is never a second place that could
  Ack without a terminal event (#559).

**Lanes** (`internal/worker/lane.go`, the `lane` type): a bounded `admit` channel
(non-blocking send in the fetch loop → the loop NEVER blocks; at the bound it
Nacks, the #825-shaped transparent retry) plus a bounded `exec` channel (all
waiting happens inside the spawned goroutine). Two instances, constructed in
`NewRunner`:

- **unbounded lane**, exec-concurrency **1**, for `serializedLaneJobTypes`
  (`deadline.go` — the authority, pinned by `TestSerializedLaneJobTypes`; it is
  `unboundedJobTypes` plus the explicitly serialized state writers and
  `RUN_JOB_TEMPLATE`, whose per-job workspace must remain single-writer even
  though it now has a fallback deadline). Exec-concurrency 1 REPRODUCES
  today's implicit single-writer safety over the unlocked
  `citadel.yaml`/`modules.lock` read-modify-write paths EXACTLY — that is why v1
  needs no manifest locking (Phase 3 in the doc is deferred). `needsSerializedLane`,
  not the routing check, is where a new manifest writer is added — every job type
  that does a full read-modify-write of `citadel.yaml` (incl.
  `ConfigHandler.updateManifest` behind `APPLY_DEVICE_CONFIG`, which is neither
  gpu-bound nor long-session, so absent from this set it would fall to the inline
  branch and corrupt the manifest concurrently with a lane writer) must be a member.
- **inference lane**, exec-concurrency = `GPUTracker.Total()`, for
  `gpuBoundJobTypes`, and ONLY when a real discrete GPU exists (nil when
  `GPUTracker` is nil or `Total()<1` — a GPU-less node keeps the #903 inline
  fallback). On queue-wait exceeded (`runLaneJob`'s bounded select,
  `WORKER_INFERENCE_QUEUE_WAIT_SECONDS`) it returns the EXISTING `model_warming`
  success (the platform already retries it — zero backend change), NOT a Nack.
  The in-`executeJob` GPU-slot gate is retained but is effectively unreachable in
  production (lane exec-cap == `Total()` keeps them in lockstep), so the
  queue-wait is the real backpressure — the aceteam#8254 fix.

**WorkerState now tracks executing separately from in-flight**
(`RecordJobExecuting`/`RecordJobExecuteDone`, alongside the unchanged
`RecordJobReceived`/`RecordJobDone`). `InFlight = queued + executing`;
`Queued`/`Executing`/`OldestExecutingAt` are additive. **Self-heal STUCK
(`selfheal.go`) now gates on `Executing>0` and reads `OldestExecutingAt`**, so a
job legitimately QUEUED for hours behind a long pull on the exec-1 lane does not
false-trip a restart; STALL still reads `InFlight==0`.

**Heartbeat `LaneActivity`** (`internal/status.NodeStatus.Lanes`, projected from
`worker.LaneSnapshot` by `cmd/work.go`'s `laneActivityFrom`, pinned by
`TestLaneShapeParity`): per-lane queued/executing/exec-capacity + `BusySince`
(stamped when executing hits capacity). Wired via `nodeRunner atomic.Pointer`
(the runner is built AFTER the status-publisher goroutines start — plain var
would race, the #717 lesson). The control-center collector does NOT get it yet,
consistent with the WorkerLiveness/Swap/Reservations gaps there.

Env: `WORKER_INFERENCE_QUEUE_WAIT_SECONDS` (default 120), `WORKER_UNBOUNDED_LANE_QUEUE`
(admission depth, default 8).

Deliberate counter change: a foreign-`target_node` job (Ack-and-skip) and a
pre-cancelled job no longer touch `processed`/`failed` (claimJob has no counters,
per the design's exit-path table) — before #908 those bumped `failed`/`processed`
respectively.

### GPU-slot gate is job-type-scoped, not global (citadel #825)

`executeJob`'s GPU-slot acquire (`internal/worker/runner.go`, guarding the
`gpuTracker.Acquire()` Nack branch; was `processJob` before #908) only runs for
job types `needsGPUSlot`
(`internal/worker/gpu_tracker.go`) says actually dispatch to a node-local GPU
inference engine. `needsGPUSlot`/`gpuBoundJobTypes` is the authority for that
set — `TestGPUBoundJobTypes` (`gpu_tracker_test.go`) pins its exact membership,
so read the test rather than trusting a doc copy of it. Everything NOT in that
set — `SERVICE_START`, shell, file, config, etc. — skips the gate entirely and
can never be Nacked by GPU contention.

This matters because `--max-concurrency` (`cmd/work.go`) can be set above the
node's GPU count, so more jobs can be in flight than GPU slots. Before #825, the
gate applied unconditionally: a non-GPU job racing concurrent inference jobs
could hit "no GPU slots available" and Nack with **zero published terminal
events** (the same-job-ID-redelivery reasoning at that Nack deliberately omits a
terminal publish — see the #559 note inline), reproducing #559's
"backend waiter times out, degrades to polling" symptom via GPU contention
instead of a stream-publish failure. `needsGPUSlot` is the authority for which
job types can reach that Nack at all; extend `gpuBoundJobTypes`, not the check
site, if another job type turns out to genuinely contend for engine VRAM.

### Long-session and GPU-bound jobs get a dedicated always-async lane (citadel #489, extended by #903 Stage 1)

`Runner.Run` (`internal/worker/runner.go`) dispatches a job whose type is in
`longSessionJobTypes` (`internal/worker/deadline.go` — MEETING_JOIN, COBROWSE,
and TRANSCRIBE_AUDIO since citadel#1045) on its own goroutine UNCONDITIONALLY,
checked before the `concurrency > 1` branch. TRANSCRIBE_AUDIO is NOT in
`gpuBoundJobTypes`, so this membership (not the inference lane) is what makes it
always-async on every node; see the `longSessionJobTypes` comment in
`deadline.go` for why that is safe and what it changes. It **also** dispatches a job satisfying `needsGPUSlot`
(`internal/worker/gpu_tracker.go` — `llm_inference`, `LLAMACPP_INFERENCE`,
`VLLM_INFERENCE`, `OLLAMA_INFERENCE`) the same way, but ONLY when
`r.gpuTracker` is non-nil — see the nil-tracker gate below before assuming
every GPU-bound job takes this lane. This is a dedicated lane, not a special
case of the semaphore pool: it never touches `sem`, so it can never occupy a
pool slot either, and it applies regardless of `--max-concurrency`.

**#903 Stage 1 (GPU-bound extension):** on a `--max-concurrency=1` GPU node
(the incident node — a discrete GPU, so `cmd/work.go` constructs a
non-nil `r.gpuTracker`), a long-running `llm_inference` job used to run INLINE
in the fetch loop exactly like any other job — blocking `source.Next()` until
it returned, so a *targeted* dispatch to that node (e.g. `FILE_READ_BYTES` in
a `file_parse` pipeline that alternates file reads and GPU jobs) was never
even claimed within the backend's short claim-ack window and fast-failed as
"unreachable," even though the node was healthy and simply busy. On a node
WITH a tracker, this is a **fetch-loop fix, not a concurrency change**:
`r.gpuTracker` (#825) still gates actual execution inside `executeJob` (was
`processJob` before #908's claim/execute split) exactly
as before — it admits up to its slot count and Nacks (non-terminal,
redelivered) the rest. What changes is which jobs can even REACH that gate on
a maxConcurrency=1 node: previously a second GPU-bound job was never fetched
while the first ran, so the gate was unreachable there; now it's reachable,
and `TestRunnerGPUBoundAsyncLaneStillNacksUnderSlotContention`
(`runner_test.go`) pins that the gate's own behavior is unchanged under that
newly-reachable contention.

**The nil-tracker gate (caught by PR review before merge, not part of the
initial patch).** `r.gpuTracker` is only constructed when
`platform.GetGPUCountSimple() > 0` (`cmd/work.go`) — i.e. a discrete NVIDIA
GPU. Citadel explicitly supports a first-class node class with NO discrete
GPU that still serves GPU-bound-typed inference (CPU-only, native ollama,
Apple Silicon; #606/#612/aceteam#6634), where `r.gpuTracker` is nil. On such a
node nothing else throttles concurrent GPU-bound dispatch — the sequential
fetch loop (a GPU-bound job falling through to the inline `else` branch) was
the ONLY thing serializing inference there, accidental but real backpressure
against a single CPU-serving engine. An unconditional async lane for
GPU-bound jobs would remove that backpressure in the DEFAULT config
(`MaxConcurrency: 1`, no tracker), letting N concurrently-arriving inference
jobs hit one engine with zero throttle. The dispatch condition is therefore
`needsGPUSlot(job.Type) && r.gpuTracker != nil`: a tracker-less node keeps the
old sequential fallback for GPU-bound jobs, preserving its only safety net.
`TestRunnerGPUBoundJobsSequentialWithoutTracker` (`runner_test.go`) pins this
— it fails against the unconditional-async version of the fix. Real admission
control for the tracker-less node class (a semaphore/lock actually sized to
that node's serving capacity, not this GPU-count-shaped tracker) is
out-of-scope follow-up work, not part of this fix.

The general/unbounded case — every OTHER job type (`SERVICE_START`, model
pulls, `MODULE_SET`, ...) still blocking the fetch loop inline on a
maxConcurrency=1 node — is a separate, deliberately out-of-scope Stage 2
design issue (decoupling job receipt from execution generally). **Stage 2
landed as citadel-cli#908's serialized unbounded lane (see "Node execution
model" below) — this paragraph describes the PRE-#908 state and is kept for
history; `needsSerializedLane`'s superset (`unboundedJobTypes` plus the
explicitly serialized state/workspace writers) now dispatches onto that lane, never inline, on
every node regardless of `maxConcurrency`.** The remaining inline-blocking
case today is narrower: an ordinary job type that is none of long-session,
serialized-lane, or GPU-bound-with-a-tracker (shell, file, config, or
GPU-bound work on a tracker-less node) still runs inline at
`maxConcurrency<=1`, or synchronously blocks the fetch loop's semaphore
acquire once a `maxConcurrency>1` pool is full — see citadel-cli#999's
`ResolveConsumerDeadAfter`, which is sized against exactly this ceiling.

This matters because `cmd/work.go` defaults `maxConcurrency` to 1 on a
GPU-less node — meeting nodes are typically GPU-less — and before #489 a
`concurrency == 1` job ran INLINE in the main loop, blocking the next
`source.Next()` poll until it returned. A 4h `MEETING_JOIN` (the long-tier
deadline; see Consume-Loop Watchdog above) therefore monopolized the node's
only slot and starved every other job (deploys, shell, transcription) for up
to 4 hours — head-of-line blocking, not a wedge (the #548 watchdog/self-heal
machinery doesn't catch this: the loop was doing exactly what it was told,
just serially).

The async-dispatched job still runs through the SAME claim/execute path
(`claimJob`+`executeJob`, `processJob` before #908) every other job takes, so the per-job watchdog/deadline, terminal-event
publishing, cancellation, `WorkerState` in-flight accounting, and DLQ/ack
semantics are unchanged — only the sequential/semaphore gate is bypassed.
Mirrors the job-type-scoped pattern `needsGPUSlot`/`gpuBoundJobTypes`
established for the GPU-slot gate (#825, directly above): a `map[string]struct{}`
membership check decides which job types skip a concurrency gate entirely,
rather than threading a new special case through the gate itself.
`TestRunnerLongSessionJobDoesNotBlockOtherJobs` (`runner_test.go`) pins the
regression directly: with `MaxConcurrency: 1`, a blocked MEETING_JOIN handler
does not prevent a queued SHELL_COMMAND from completing.
`TestRunnerGPUBoundJobDoesNotBlockOtherJobs` is the #903 analogue for a
blocked `llm_inference` handler and a queued `FILE_READ_BYTES` (on a node
WITH a `GPUTracker` — see the nil-tracker gate above);
`TestRunnerGPUBoundJobsSequentialWithoutTracker` is its nil-tracker
counterpart, asserting the OPPOSITE (no async dispatch) when none is set.

**The async lane exposed a SEPARATE, pre-existing single-instance assumption
that #489's PR review caught before merge: the host meeting-browser profile.**
Before #489, a maxConcurrency=1 node's sequential dispatch INCIDENTALLY
enforced "at most one MEETING_JOIN at a time" as a side effect of serializing
every job. Making MEETING_JOIN always-async removes that incidental
serialization, so two overlapping meetings (back-to-back/overlapping calendar
joins) can now genuinely run concurrently — and `hostMedia`
(`internal/jobs/meeting_media.go`) launches Chrome against a FIXED, shared,
persistent `--user-data-dir` (`platform.preparePersistentProfileDir`,
`internal/platform/meeting_browser.go`), which Chrome locks to ONE process: a
second launch against an already-open profile silently FORWARDS into the
first, still-live instance instead of starting independently — the forwarded
launch can navigate/click inside the FIRST meeting's browser, disrupting an
in-progress call, while the second caller's own CDP port never comes up (an
opaque `waitForCDPReady` timeout).

The fix is a process-wide guard on the RESOURCE itself, not the dispatch lane
(so it protects against collision from ANY caller, not just the async lane):
`acquireMeetingProfileLock`/`meetingProfileLockFor` (`internal/platform/
meeting_browser.go`) key a `sync.Mutex` by the resolved, absolute profile
directory, mirroring `GetCobrowseManager()`'s process-wide-singleton pattern
but keyed rather than a single instance (the meeting bot legitimately supports
more than one profile dir via `EnvMeetingProfileDir`/per-browser override).
`MeetingBrowser.Start()` claims it with `TryLock` — never a blocking `Lock` —
so a collision fails FAST with a clear "meeting bot profile already in use"
error rather than blocking up to the 4h long-session deadline (a queued
meeting would be over by the time its turn came) or silently proceeding into
Chrome's own forwarding collision. `closeLocked()` releases it (idempotently —
the release func is `sync.Once`-wrapped), so Close() on every exit path
(success, join-flow error, the `defer media.Close()` in
`MeetingJoinHandler.Execute`, which fires on cancellation and panic-unwind
alike) frees the profile for the next meeting — **unless the caller passed an
already-held lock in via `WithHeldProfileLock()` (citadel-cli#927): then
`closeLocked()` releases nothing, and the CALLER (`internal/jobs.hostMedia`)
owns the single release call instead, in its own `Close()`, after `m.br.Close()`
has torn the browser down.** See the setup-lock hand-off note below.

**Scope: HOST backend only.** The container backend (`containerMedia`,
meetingd) is NOT exposed the same way — it already enforces "one meeting per
node" server-side (meetingd's own session state returns 409 on a second
`POST /sessions`, and `containerMedia.createSession` surfaces that as an
immediate, clear error), so it needed no change here.

`TestAcquireMeetingProfileLock`/`TestAcquireMeetingProfileLock_Concurrent`/
`TestAcquireMeetingProfileLock_ReleaseIsIdempotent`/
`TestMeetingBrowser_CloseReleasesProfileLock` (`meeting_browser_test.go`) pin
this hermetically — the lock-acquisition seam is tested directly, with no real
Chrome/Xvfb launched.

**The lock is acquired before ANY other Start() setup work, not just before
Xvfb/Chrome exec (citadel#896 hardening).** `Start()` originally called
`findChromium()` and `preparePersistentProfileDir()` (a real `mkdir`/`chmod`)
BEFORE `acquireMeetingProfileLock` — those two still ran unconditionally even
against an already-locked profile, so only Xvfb/Chrome were actually skipped
on a collision, not the doc's stated "before touching anything". Reordered so
the lock (keyed by the same `resolveMeetingProfileDir` resolution
`preparePersistentProfileDir` uses internally, so the key is unchanged) is
claimed first and everything else — including the two calls above — sits
inside the deferred-release span. This closes a real gap
(`TestMeetingBrowser_CloseReleasesProfileLock` hand-constructs a
`MeetingBrowser` with a pre-set `profileLockRelease` and so would stay green
even if a future refactor dropped the `acquireMeetingProfileLock` call from
`Start()` entirely) and is what makes
`TestMeetingBrowser_StartAcquiresProfileLockFirst` — which calls the REAL
`Start()` against a pre-locked profile and asserts it fails fast with no
Chrome/Xvfb process and no profile-dir creation — hermetic on a host with no
Chromium/Xvfb installed at all.

**Setup-lock hand-off closes the residual acquire-order gap (citadel#927).**
`internal/jobs.hostMedia.Start()` also needs this SAME mutex, but earlier —
across its own pre-browser setup phase (mark-owned + orphaned-sink sweep +
`NullSinkRecorder.LoadSink()`, guarding the citadel#925 sink-unload race) —
via `platform.AcquireMeetingProfileSetupLock`. Before #927 it released that
setup lock immediately before calling `MeetingBrowser.Start()`, which then
re-acquired its own hold: a brief but real release-then-reacquire window in
which a second concurrent `Start()` for the same profile (a genuine
possibility — MEETING_JOIN runs on its own always-async lane, see above)
could interleave. `MeetingBrowser.WithHeldProfileLock()` closes it: the
caller keeps holding the ONE lock continuously from before its setup phase
through the browser's full launch, hands it to the browser instead of
releasing it, and `claimProfileLock()` (the seam `Start()` uses to decide
whether to `TryLock`) skips acquisition entirely when told the caller already
holds it. `hostMedia.Close()` — not `closeLocked()` — releases it, once,
after `m.br.Close()` has torn the browser down; every failure path inside
`hostMedia.Start()` itself still releases it via a deferred guard, since
`MeetingMedia.Start`'s contract is that the caller only defers `Close()` on
success. `TestMeetingBrowser_WithHeldProfileLockSkipsReacquire`/
`TestMeetingBrowser_CloseDoesNotReleaseHeldProfileLock`
(`meeting_browser_test.go`) pin the platform-side seam hermetically;
`internal/jobs`'s
`TestHostMediaStart_HandsOffProfileLockRatherThanReleasingBeforeBrowserStart`
(`meeting_orphan_order_test.go`) is the one that actually catches a revert of
the `hostMedia.Start()` wiring itself — it asserts the full call order
through the real (unmocked) `LoadSink()`+`MeetingBrowser.Start()`, since a
release call moving from "deferred, after the placeholder-clear defer" back
to "synchronous, before the browser launch" changes that order but would
otherwise pass every platform-level test unchanged.

**Self-heal STUCK detection hardening (non-blocking review WANT, also fixed
here).** `LivenessMonitor`'s STUCK check (`internal/worker/selfheal.go`) used
to measure `WorkerState.LastJobAt` — the time the MOST RECENT job started,
overwritten by every `RecordJobReceived()` call. On a maxConcurrency=1 node
with the async lane, a wedged MEETING_JOIN can sit in-flight for hours while a
stream of ordinary SHELL_COMMAND jobs completes beside it; each one used to
reset `LastJobAt`, so the STUCK ceiling would never trip for the wedged
meeting as long as short jobs kept arriving. `WorkerState` now also tracks
`oldestInFlightUnixNano` (surfaced as `WorkerSnapshot.OldestInFlightAt`): the
time the CURRENT in-flight streak began (the last `0 -> >0` transition),
untouched by jobs that start after it and cleared only when in-flight fully
drains back to 0. `RecordJobReceived`/`RecordJobDone` serialize the
increment/decrement against this conditional stamp under a small
`inFlightMu` — without that serialization, a decrement-to-zero and a
concurrent increment-to-one could apply their stamps out of order and
silently erase a legitimate in-flight start time. The STUCK check now reads
`OldestInFlightAt`, not `LastJobAt` (later narrowed to `OldestExecutingAt`,
its `Executing`-scoped analogue — see #908 above).
`TestLivenessMonitorCheck_StuckUsesOldestInFlightNotLastJob`
(`selfheal_test.go`) pins the fix by driving real `WorkerState` transitions
(a wedged 6h job plus an interleaved short job) through the actual
`RecordJobReceived`/`RecordJobDone` API.

**`Snapshot()` reads each pair under that same mutex too (citadel#896).**
`inFlight`/`oldestInFlightUnixNano` (and the `executing`/
`oldestExecutingUnixNano` pair `inFlightMu`'s comment above describes) were
originally read here as two INDEPENDENT lock-free atomic loads apiece, so a
snapshot could land between a writer's count bump and its conditional
timestamp store/clear and observe a torn pair (e.g. `Executing==1` with
`OldestExecutingAt==nil`) — harmless for the pair the STUCK check actually
reads today (it already gates on both being set), but with no such safety
net for `InFlight`/`OldestInFlightAt`, which is surfaced on the heartbeat
directly with no internal gating. `Snapshot()` now takes `inFlightMu`/
`executingMu` around each paired read, closing the window instead of relying
on gating to keep it harmless.
`TestWorkerState_SnapshotInFlightPairingIsConsistent` (`state_test.go`) pins
the resulting invariant (`InFlight>0 <=> OldestInFlightAt!=nil`, and the
`Executing` analogue) under concurrent writers.

### Cloned-machine detection (citadel-cli#2432, node half)

`machineclone.Compare` owns whether this machine is the one that enrolled its
credential: only identifiers both sides could read count, a differing hardware
UUID or OS machine id is a mismatch, and MAC addresses decide only when neither
id is comparable. `platform.ReadMachineIdentifiers` owns which identifiers are
read. `cmd.recordEnrollmentMachine` writes the record at every enrollment
(`saveDeviceConfigToDir`); `cmd.workerMachineReport` records it on a pre-#2432
node's first worker start, backfills it on a match and never rewrites it on a
mismatch. The heartbeat's `machine` block carries the fingerprint, a
per-process `instance_id` and the verdict; `citadel status` prints the banner
(`printCloneBanner`, read only). A byte-for-byte clone on identical virtual
hardware matches locally, so seeing two live instance ids for one credential
and refusing jobs to one copy is the backend's job and is not built here.
Tests: `internal/machineclone`, `cmd/machine_clone_test.go`.

### Node self-identity and the missing numeric fabric ID (`citadel whoami`, aceteam #8139)

`citadel whoami` (alias `id`, `cmd/whoami.go`) answers "am I on a Citadel node,
and what is its identity?" from local/persisted state and caches the answer at
`<node config dir>/identity.json`. `gatherIdentity` (`cmd/whoami.go`) is the
authority for which sources feed which field — read it, don't assume.

**A real persistence path for the numeric AceTeam fabric node ID now exists
(citadel-Go side), but no backend process sends one yet, so it still reads
empty on every real node.** See the "Node identity persistence + signed AEP
receipt" section above for the implementation
(`DeviceConfig.FabricNodeID`/`config.DeviceCreds.FabricNodeID`,
`nexus.TokenResponse.FabricNodeID`, `saveFabricNodeIDToConfig`) and
[docs/design-node-identity-receipts.md](docs/design-node-identity-receipts.md)
for the design. `gatherIdentity` prefers `DeviceConfig.FabricNodeID` over the
legacy `SSHSyncConfig.NodeID` slot ("Node ID in AceTeam platform",
`internal/nexus/sshkeys.go`), which is kept only as a documented last-resort
fallback: its writer (`SaveSSHSyncConfig`) has zero non-test callers AND, if
ever wired up naively, would clobber `api_token` to `""` for a caller that
supplies only the node ID (see the design doc §1a — this is exactly why the
new persistence uses `DeviceConfig`/`config.yaml` instead). The only
fabric-adjacent identifier ALSO resolvable LIVE (no persistence needed) is
the Headscale/mesh numeric node ID, the same saved-state `VerifyOrReconnect`
+ `GetGlobalStatus` probe `citadel status` already performs. Full trail on
the original gap, including why `internal/devicemode`'s superficially-similar
`NodeUID` is NOT this (different identity, different — non-overlapping —
population of hosts):
[docs/whoami-fabric-id-gap.md](docs/whoami-fabric-id-gap.md).

### Vendor coding-agent probe in the worker (`citadel work`, aceteam #8993 S2)

Design: [docs/design-agents-probe-s2.md](docs/design-agents-probe-s2.md). S1
(`internal/agentsprobe.Probe`, `citadel agents probe`) detects installed/authed
vendor CLIs (claude/codex/gemini/opencode) AS the operator. S2 runs that same
`Probe` inside the long-lived `citadel work`, where neither `HOME` nor `PATH`
is the operator's — so it must decide WHOSE environment to inspect, and must not
exec a user-writable binary as root.

**`agentsprobe.ResolveTargetUserForNode` (`resolver.go`) owns the owner signal:**
a layered resolver, first match wins — explicit `agents_probe_user` (manifest) >
owner uid of `network.GetStateDir()` (home from PASSWD via `user.LookupId`, NOT
the dir path) > `SUDO_USER` (the #1012 branch) > process user. Each `Target`
carries a `Signal` (`config`/`node-dir-owner`/`sudo-user`/`process`) so "probed
the operator's env" is distinguishable from "probed root's env on a root-owned node" —
the two outcomes that look identical otherwise. A configured user missing from
passwd is an ERROR (→ honest Unknown probe), never a silent fallback. Do NOT add
systemd `User=` reading (answers the wrong question) or `/home/*` enumeration (a
privacy/exec-surface reach). The package stays stdlib-only (leaf): the node dir
is passed IN as a string, the node-dir-owner stat is behind `owner_unix.go`/
`owner_windows.go` build tags (Windows has no numeric uid → falls to process).

**`Target.probeOptions` owns the privilege-drop decision, `applyExecHardening`
(`exec_hardening_unix.go`) applies it — the LOCAL PRIVESC this feature would
otherwise introduce.** On the fleet root worker the target's PATH starts with
dirs the target user WRITES (`~/.npm-global/bin`); exec'ing `<vendor> --version`
there as root is arbitrary-code-as-root. The drop fires ONLY when `os.Getuid()==0
&& target.UID != 0`: `SysProcAttr.Credential{Uid,Gid}` (nil Groups + unset
NoSetGroups → the runtime `setgroups(0)`-clears the worker's supplementary
groups), a MINIMAL env (`HOME`/`PATH`/`USER`/`LOGNAME` of the target, not the
worker's), and `cmd.Dir = target home` (a `WorkingDirectory=/root` cwd else
EACCEs a dropped Node child). `Setpgid` + a process-group-kill `cmd.Cancel` are
set ALWAYS so a daemonizing grandchild (a vendor update-check helper) is reaped
on timeout, alongside the existing `WaitDelay`. `buildVersionCmd` is the
inspectable seam (`TestBuildVersionCmd_DropSetsCredential`). A non-root worker
cannot drop and runs normally; Windows has no drop (stub).

**`jsonFileNonEmptyObjectState` reads the target's credential file as the worker
(root bypasses `0600`) but reads ONLY existence + JSON-object SHAPE, never a
value** — the S1 contract. It `Lstat`s + requires `IsRegular` (a
target-controlled FIFO would block a root `ReadFile` forever, wedging the
singleflight probe) and reads through a `LimitReader`. A future "log the parse
error with a snippet" edit breaks the contract and must not be added.

**`agentsprobe.Service` (`service.go`) is the cadence/cache; the heartbeat NEVER
probes.** An `atomic.Pointer[Snapshot]`, a `probeMu` singleflight, and a min-gap.
`Get()` (the read path) never execs. `Refresh(ctx, force)`: `force` for the
async startup probe + hourly timer (`Start`), `force=false` for the endpoint's
`?refresh=1` (skips when a probe ran within `MinRefreshGap`, 60s). Wired in
`cmd/work.go` (`agentsProbeResolver`/`agentsProbeDisabled`/`agentsProbeInterval`);
`Start()` is called only inside the `workStatusPort > 0` block so a probe never
runs with no reader. `GET /agent/vendor-agents` (`internal/status/agent.go`
`handleVendorAgents`, behind `requireAgentCaller`, provider closure in
`cmd/agent_tools.go`) serves the snapshot; `node_agents_list` is the aceteam-side
tool (#9157, not built here). Deferred (design §6): the `NodeStatus.VendorAgents`
heartbeat mirror, `--target-user` on the operator command, the aceteam route.

**Bundled gate fixes.** #1017: `ensureMachineStatePointerForRootWorker`
(`cmd/init.go`) calls `network.EnsureMachineStatePointer` from the network-only
init path when root (the `--provision` path already did via `createGlobalConfig`;
network-only — what install.sh runs — returned first, so a root worker after a
human-sudo install resolved an empty `/root/citadel-node`), making the node-dir-
owner tier work on that fleet shape. #1015: `Options.HomeUnknown` distinguishes
"use the process home" (the S1 operator's empty `HomeDir`) from "target
unresolved" — the latter reports `AuthStateUnknown`, never a confident false "no"
against `/root`.

| Variable | Default | Purpose |
|----------|---------|---------|
| `CITADEL_AGENTS_PROBE` | unset (ON) | Kill switch. Any falsey value (`0`/`false`/`no`/`off`) disables the probe (endpoint returns `disabled:true`, nothing execs). |
| `CITADEL_AGENTS_PROBE_INTERVAL_SECONDS` | `3600` | Periodic refresh interval. `0` disables the timer (startup + `?refresh=1` only). |

### Safe node targeting: `--node-dir`, `--dry-run`, `--expect-node` (citadel#853, #854)

Motivated by a real incident: a subagent smoke-testing `citadel module` had set
an isolated `$HOME` for one shell call, but a LATER call in the same session
ran without it (shell state does not persist between an agent's tool calls),
so `citadel module stop/restart` fell through to the default
`$HOME`/`ConfigDir` resolution and cycled a LIVE production container.

**`--node-dir` (also `CITADEL_NODE_DIR`, global persistent flag,
`resolveNodeDirOverride` in `cmd/nodedir.go`)** redirects manifest + services-dir
resolution. It is wired at the single choke point almost every manifest command
already goes through — `findAndReadManifest`/`findOrCreateManifest`
(`cmd/manifest.go`) — so it is honored consistently by every command that
reads the node manifest through those two functions (module stop/start/
restart, `run`, `stop`, `status`, `services`, `logs`, module/catalog install,
...) with no per-command checklist to keep in sync or fall out of. When set,
the `$HOME`/`platform.ConfigDir()`/global-`config.yaml` indirection is bypassed
ENTIRELY: `citadel.yaml` is read directly from the override dir, and a missing
manifest there errors rather than silently falling back to `$HOME`.

**Scope — what it does NOT redirect (corrected by the citadel#856 review — the
original PR overclaimed isolation here; read this before assuming
`--node-dir` alone makes a target "safe to run against"):** network/mesh
state (`internal/network.GetStateDir`/`GetNodeConfigDir`, the tsnet identity),
the module lockfile (`catalog.LockfilePath`, still hardcoded to
`platform.ConfigDir()`), anything under `nodevault`/`worklock` — and, the
sharp one, **Docker container identity**. Every embedded compose file pins a
GLOBAL `container_name: citadel-<svc>` (`services/compose/*.yml`), unaffected
by which directory citadel materialized/read the compose file from. On a
machine whose Docker daemon ALSO runs a real citadel node — the exact
production topology `--node-dir` exists to be used safely against —
`citadel run vllm --node-dir /tmp/x` materializes a `vllm.yml` in `/tmp/x`
naming the SAME `citadel-vllm` container the real node manages. `--node-dir`
alone does not stop a compose action against that file from touching the real
container; see "Compose-project scoping" below for what closes (part of) that
gap, and what still doesn't.

This means `citadel module install <source>` / `module update` / `catalog
install` (which write BOTH the manifest and the lockfile) are deliberately NOT
override-aware end to end: `refuseIfLockfileWriteUnsupported`
(`cmd/nodedir.go`), called from their RunE functions, REFUSES rather than
silently splitting a module's manifest entry (override dir) from its
provenance (real machine's `modules.lock`) — half-honoring an override here
would be worse than not honoring it. `citadel work` refuses the SAME way, but
at boot rather than per-call: its reconcile loop and MODULE_SET handler drive
the identical `liveModuleOps.Install`/`Uninstall` from inside a long-running
process, so a per-job refusal there would just be an infinite quiet converge
failure (a silently-dark node) rather than a fixable operator error — `runWork`
(`cmd/work.go`) checks the override once, before any job source connects, and
exits loudly if set. `citadel module stop|start|restart` never touch the
lockfile (only the `desired_status` marker + compose up/down), so they — and
the service startup `citadel work` does before reaching its reconcile loop —
are fully override-aware for MANIFEST resolution. Threading the override into
the catalog lockfile path is a deferred follow-up.

**Compose-project scoping (citadel#856).** `composeProjectOverride`/
`composeArgsWithProject` (`cmd/nodedir.go`) derive a `-p`/`--project-name`
compose flag from a hash of the resolved override directory, and every
compose invocation `module stop|start|restart`/`run`/`stop` drive
(`composeCommandFor`, `startServiceComposeArgs`, `stopComposeArgs`) applies it
— when no override is active this is a byte-identical no-op, preserving the
#528 no-`-p` default exactly. Under an override, this converts the failure
mode from "silent" to "safe and loud": `down` selects containers by the
`com.docker.compose.project` label, so it cannot match a DIFFERENT project's
container and becomes a no-op; `up` on a `container_name` already owned by a
different project fails outright (`composeFailureMessage` detects this and
names the cause instead of leaking raw docker output).

**Container-name namespacing for EMBEDDED services (citadel#860).** #856
alone was project-identity isolation, not container-identity isolation: two
override dirs both materializing the same `services.ServiceMap` entry still
pinned the identical `container_name: citadel-<svc>` and collided with each
other (loudly, but still) on `up`. `embeddedContainerName` (`cmd/nodedir.go`)
closes that: under an active override it returns `citadel-<hash>-<svc>`,
`<hash>` the SAME value `composeProjectOverride` derives for `-p`, so the
compose project and the container it starts always agree on which override
owns them. `cmd.ensureComposeFile` / `internal/jobs.ServiceHandler.
ensureEmbeddedComposeFile` write that name at materialization time — both
sites reconcile it on EVERY call, not just first-write, because the
"the .yml already exists, leave it alone" fast path predates #860 and would
otherwise leave a file materialized before an override was set (or by a
pre-#860 binary) carrying the unnamespaced name forever, which is worse than
cosmetic: a later `up` against that stale file targets the REAL node's global
`citadel-<svc>` container, and #856's "safe and loud" guarantee only holds
while that real container currently exists — `internal/compose.
EnsureNamespacedContainerName` owns the exact reconcile-vs-refuse rule
(rewrite the unnamespaced default in place; refuse loudly on anything else,
e.g. a hand-edited file or a different override's hash). `containerIsRunning`
(`cmd/module_ops.go`) and `dryRunContainerNames`'s fallback
(`cmd/module_control.go`) resolve the same namespaced name via
`embeddedContainerName`/`resolveModuleContainerName`, so materialization and
lookup can never disagree. Scoped to `services.ServiceMap` entries ONLY (the
ServiceMap-membership check every call site applies first): catalog/
third-party module compose files author their own `container_name` and are
NOT namespaced by `--node-dir` — a documented follow-up-of-the-follow-up, not
done here. A few read-only/display-only sites were deliberately left
un-namespace-aware (informational only, never decide what to start/stop):
`internal/status/footprint.go`'s container-name candidates (feeds `citadel
services`/`citadel status`, which — since those ARE override-aware for
manifest resolution — could misattribute the REAL node's footprint to the
override node's row; nothing acts on this, since auto-stop only runs inside
`citadel work`, which refuses `--node-dir` outright), and the TUI control
center's footprint enrichment (`cmd/controlcenter.go`), consistent with the
pre-existing TUI-collector gaps noted under Service Preemption and Model
Hotswap above.

**`citadel service diagnose` refuses, rather than silently disclosing the
REAL node's container, under a not-yet-materialized override (citadel#863,
follow-up to the paragraph above).** Even though diagnose is read-only
(inspect + log tail, never start/stop), its pre-materialization fallback
(`resolveComposeContent` returning the embedded `services.ServiceMap`
template, or nothing at all) left `in.ContainerName` at the bare
`citadel-<name>` convention — and `servicediag.Diagnose` inspects and tails
logs from that name UNCONDITIONALLY, whether or not compose content was
found. Under `--node-dir` before a service has ever been started under that
override, that silently rendered the REAL node's container state and log
tail to an operator who believed they were diagnosing an isolated override
service — a disclosure/misdiagnosis hazard, not a helpful fallback.
`diagnoseNodeDirRefusalError` (`cmd/service_diagnose.go`) closes this the
same way `stopServiceByContainer` does (`cmd/stop.go`, citadel#856 review):
refuse outright when an override is active and `resolveComposeContent`'s
source isn't `"manifest"` (i.e., no compose file has actually been
materialized inside the override's resolved config dir yet — `"embedded"`
or `""` both mean the container name in play is still the unnamespaced
global default). A `"manifest"` source is safe to proceed with because
`configDir` is itself `--node-dir`-aware and citadel's own materialization
already namespaces the `container_name` (citadel#860) the moment the service
is actually started under that override. No-op when no override is active.

Two RAW (non-compose) container-name paths cannot be protected by `-p` at all,
because plain `docker inspect`/`stop`/`rm` take a bare name with no
project-scoping mechanism: `startService`'s pre-flight "does this container
already exist" check (`cmd/service.go`) SKIPS entirely under an active
override — the project-scoped `up -d` alone is sufficient for idempotency and
fails loudly on a real conflict instead of this code reading/deleting the
wrong container first — and `stopServiceByContainer`'s fallback (`cmd/stop.go`,
used when a service isn't in the resolved manifest) REFUSES outright under an
active override rather than stop/remove a container it cannot verify belongs
to this node.

**`citadel module stop|start|restart --dry-run`** (`cmd/module_control.go`)
prints the resolved node dir, the compose file, the compose project (when an
override is active), and the container name(s) — read from the compose
file's own `container_name:` fields where possible (`dryRunContainerNames`),
not just the `citadel-<name>` convention (see the Service Management section
above on why that convention alone isn't trustworthy) — and returns before
`newLiveModuleOps` is ever constructed, so nothing is touched.

**`--expect-node <name-or-id>` is the actual cross-node guarantee — not
`--node-dir` alone.** It refuses (fails CLOSED) unless the resolved node's
identity matches, checked BEFORE anything else runs — including before
printing a `--dry-run` plan, since a preview a real run would refuse is the
wrong direction of error — and regardless of what the Docker/compose layer
above would have done. It reuses citadel#844's identity resolution
(`gatherIdentity`, `cmd/whoami.go`) rather than reinventing node-identity
logic; `nodeIdentityMatches` compares case-insensitively against the manifest
node name (itself `--node-dir`-aware), OS hostname, and the live Headscale
mesh node ID. If a caller genuinely needs "refuse unless this is definitely
the intended node" (rather than "a friendlier failure mode if it isn't"),
`--expect-node` is that primitive; `--node-dir` by itself is a targeting
convenience with improved failure modes, not isolation.

`citadel whoami --node-dir ...` deliberately skips writing `identity.json`
(which lives at the REAL machine's `network.GetNodeConfigDir()`, not the
override) rather than caching an overridden node's identity into the real
machine's cache file.

### Meeting progress, denial and Stop (citadel-cli#1506, S4a)

`jobs.MeetingJoinHandler.Capabilities` owns MEETING_JOIN's declaration: a
cooperative (graceful) Stop and the progress stages in `meeting_progress.go`
(joining, waiting_admission, admitted, ended with a closed-set `reason`,
transcribing). The platform cancel marker therefore no longer hard-cancels a
meeting. Every join, admission and recording loop polls `CancelRequestedNow`.
A Stop before recording returns `errMeetingStopped` (wraps `context.Canceled`,
reported as "Meeting cancelled"); a Stop while recording leaves the call, then
backs up and transcribes, and the result is `status: stopped`, never
`completed`. A Stop during setup waits for the setup phase to finish. Denial
probes match explicit refusal wording only and run after the admitted probe
fails, so an unknown page degrades to `admit_timeout`, never a false
`denied`; the selectors are English-only and untuned live. Ctx cancellation
(shutdown/deadline) remains the hard abort described below.

### llm_inference liveness and mid-job cancel (citadel-cli#1571)

`LLMInferenceHandler.startInferenceLiveness` owns the `progress` event an
llm_inference job publishes while its engine request runs (every
`inferenceLivenessEvery`): elapsed seconds and, only when the node observes it,
a phase (`livenessStream` decides it from the writes it forwards). It never
carries payload content, and it stops before Execute returns, so no tick
follows the terminal event. `inferenceCancellable` decides which jobs the
platform's cancel flag stops mid-run (every llm_inference job, batched or not),
through the same watch, drain and partial-usage `cancelled` terminal as the
batched lane. Tests: `internal/worker/inference_liveness_test.go`.

### Retained MEETING_JOIN terminal result (citadel-cli#1553)

`worker.retainsTerminalResult` decides which job types also store their first
terminal stream:v1 envelope under `worker.TerminalResultKey`, so a coordinator
that was restarting during the publish can recover it (aceteam#13175).
`RedisStreamWriter.publishTerminal` publishes first, then
`SET NX EX` (first writer wins, so a refused redelivery cannot overwrite a good
transcript), and never returns a retention error to the publish retry. API mode
retains too: `worker.apiTerminalRetainer` posts the same envelope to the scoped
`POST /api/fabric/redis/jobs/{jobId}/result` route via
`redisapi.Client.RetainTerminalResult`, after the terminal publish, best-effort
and bounded. An envelope over `redisapi.MaxTerminalResultBytes` is skipped with a
log, never truncated. Do not route retention through `/api/fabric/redis/kv`. Contract for the backend
reader: `docs/meeting-join-terminal-result.md`; tests in
`internal/worker/terminal_retention_test.go`.

### Meeting-bot wait-loop cancellation (citadel#488, cancellation half)

Every poll loop in the MEETING_JOIN join/wait chain now `select`s on
`ctx.Context().Done()` each tick instead of a bare `time.Sleep`: the pre-join
click loops (`pollForJoinClick`, Meet; `pollForTeamsJoinClick`, Teams — both
run BEFORE their platform's admission wait), the admission waits
(`waitUntilAdmitted`, Meet; `waitUntilTeamsAdmitted`, Teams), and the two
in-call wait loops (`waitForMeetingEnd`, the plain path; and
`waitForMeetingEndInteractive`, `internal/jobs/meeting_interactive.go`, the
DEFAULT loop since `config.Meeting.StreamingEnabled` defaults true) — the
latter two alongside the existing recorder-death signal (citadel#490) they
already watched. All are in `internal/jobs/meeting_join.go` except the two
Teams functions (`meeting_join_teams.go`) and the interactive loop. On
cancellation each returns within one poll tick with a distinct error
(`errors.Is`-compatible with `context.Canceled`/`context.DeadlineExceeded` via
`%w`); the two in-call loops additionally report a distinct `"cancelled"`
reason rather than the misleading `recorder_died`/`recording died` shape —
`meeting_join.go`'s `Execute` branches on `outcome.endReason == "cancelled"` to
log and wrap it distinctly. Cleanup is unaffected either way: `Execute`'s
`defer media.Close()` and the `media.StopRecording()` call after
`runMeetingLoop` returns both already ran regardless of *why* the loop
returned (recorder death, cancellation, or a clean end) — this fix only makes
that return happen promptly instead of after up to `p.maxDuration()` (default
4h) or, for the pre-join/admission loops, `joinButtonTimeout`/`admitTimeout`.

**What actually cancels the context in production, and what still doesn't:**
`cmd/work.go`'s own top-level `signal.Notify` goroutine (separate from
`internal/worker.Runner.Run`'s internal one) calls the root `cancel()` on
SIGINT/SIGTERM; that root context is what flows into
`Runner.Run(ctx)` -> `executeJob(ctx, job)` (was `processJob` pre-#908) ->
`LegacyHandlerAdapter.Execute`'s
`jobs.JobContext{Ctx: ctx}` -- so it reaches these loops even when
`Runner.Run`'s OWN internal signal handling can't (in sequential mode,
`concurrency<=1`, a non-laned job's `executeJob` is called inline in the poll
loop's `select`,
so `Runner.Run`'s internal `sigs` case can't be reached — and thus can't itself
call `cancel()` — until the in-flight job returns; `cmd/work.go`'s separate
goroutine has no such gate). A **drain** (`Runner.Drain`, e.g. the auto-updater
readying a new binary) is a DIFFERENT signal and deliberately does NOT cancel
any job's context — `internal/update.AutoUpdater.runOnce` only stops new job
pickup and waits (bounded, deferring to the next cycle on timeout) for natural
completion, matching the general worker convention that a drain waits rather
than kills. This fix does not change that: a live meeting still blocks an
auto-update until it ends on its own or the duration cap trips. Only true
process-level cancellation (SIGINT/SIGTERM, or a future explicit per-job
cancel) is observed here.

**A side effect of returning promptly: `backupAndPrune`'s upload now reliably
no-ops on a cancelled shutdown.** `Execute` still calls
`h.backupAndPrune(ctx, ...)` after `runMeetingLoop` returns, and
`uploadAudioBackup` (`meeting_audio_backup.go`) derives both its transcode and
HTTP-upload deadlines from the SAME job `ctx.Context()` via
`context.WithTimeout`. On the cancellation path that parent is already Done,
so the derived contexts are too, and the docker-exec/HTTP calls fail
immediately — logged as an ordinary "non-fatal" backup failure, same as any
other transcode/upload error. This was already possible before this fix (a
cancellation reaching Execute at all was the rare/slow case); this fix just
makes it the COMMON case on shutdown. No data loss: `backupAndPrune`'s
`uploadConfirmed=false` path protects the local WAV from the retention sweep
either way, and the WAV is what `citadel#488`'s orphan-reaper half (next
paragraph) would need to reconcile regardless.

**Orphan-reaper half is a separate, not-yet-built follow-up.** A SIGKILL (the
watchdog's grace-period force-exit, `citadel#312`, or an external `kill -9`)
still skips every defer, so the null-sink module, Xvfb display, Chrome
process, and `citadel-meeting-profile-*` temp dir it left behind are not
reclaimed by anything in this fix — cobrowse's `cobrowse_orphan.go` reaper
only sweeps the fixed cobrowse `:9222`, not the meeting bot's random CDP port
or `citadel_meeting_*` sink naming. Tracked separately under citadel#488.

### Heartbeat auto-update telemetry (citadel-cli#1134)

The heartbeat ENVELOPE carries an optional `auto_update` block (effective policy
+ last attempt outcome) so the platform sees per-node update health without
shell access. It rides `heartbeat.StatusMessage.AutoUpdate` via
`SetAutoUpdateProvider` on BOTH publishers — the same envelope-provider pattern
as `Stats`/`SetStatsProvider`, NOT a `NodeStatus`/collector field — so the
serialization path does a pure atomic cache read (no release lookup, no disk).
Owners: `update.ReportCache` (the atomic snapshot the provider reads, created
before any publisher starts — the #717 race lesson), `cmd.buildAutoUpdateSnapshot`
(policy + persisted-outcome assembly, off the heartbeat path), `cmd.resolveAutoUpdatePolicy`
(effective bool + source; `resolveAutoUpdateEnabled` delegates to it so they
can't drift), `autoUpdateReportFrom` (the hand projection, pinned by
`TestAutoUpdateShapeParity`), and `update.{RecordCheckResult,RecordStagedUpdate,
ReconcilePendingOnStartup,ReadStateForReport}` (the atomic, preference-preserving
state writes under `update.stateMu`). The periodic updater refreshes the cache
via `AutoUpdaterConfig.Refresh` (threaded through `autoUpdateRuntime.refresh`);
`buildAutoUpdateSnapshot` and `agentNodeInfo` use `update.StagedVersionIsNewer`
for pending_version/restart_required. `ReconcilePendingOnStartup` clears stale
restart results only when valid staged metadata is equal to or older than the
running release. Invalid metadata is not proof of recovery. Corrupt state
degrades to `configured_enabled=null`/`last_result=state_corrupt` and never supplies
pending versions or timestamps. `resolveAutoUpdatePolicy` keeps opt-out/dev veto,
then flag, then environment ahead of the file preference; corruption replaces
only that last preference with unknown. Explicit enables still run, while
telemetry writes preserve the broken bytes. `SetAutoUpdate` alone repairs malformed
JSON and first attempts a private UTC-stamped `state.json.corrupt-*` backup.

`update.InspectSelfUpdateCapability` owns current-process install authority and a
same-directory probe, without provisioning locks or changing the binary. Worker
startup/refresh observes it for the cached report, independently of preference.
Periodic and remote/manual update paths consult it before download. Deliberately
privileged installs remain supported: auto-update off reports capability rather
than a failed update. `RecordApplyNotPermitted` owns refusal persistence, and the
updater's refusal notice is emitted only when the observed condition changes.
See `docs/update-install-capability.md` for the wire contract and remaining
service/installer and native acceptance scope.

`update.keepStateOwner` owns Windows update-state replacement ownership. Its
fallback permits a user-owned file to replace an Administrators-owned state
only when the current token carries the Administrators group; a plain user or
service token cannot take over that state.

**Lesson that bit the live node: every `internal/update` test MUST sandbox HOME.**
The update state file resolves from HOME (`getUserHomeDir`), and the shipped
`citadel.service` is a systemd USER unit (HOME=the operator's home), so that file is the
LIVE node's updater state — not a throwaway. `runOnce` now records a result on
every terminal path (not just apply-success as before), so a `go test
./internal/update/` with no HOME sandbox writes bogus telemetry (e.g.
`current_version: v9.9.9`) into the operator's real state.json, which then shows
as a false `restart_required` on the heartbeat. `internal/update/main_test.go`'s
`TestMain` redirects HOME/LOCALAPPDATA/APPDATA/USERPROFILE for the whole package
run; keep it, and keep per-test `t.Setenv("HOME", t.TempDir())` for isolation.

### Manual `citadel update install` vs the two automatic update paths (citadel #454)

Three code paths swap the citadel binary; only two of them restart the process
that needs to run it. `internal/worker/agent_update.go` (the `AGENT_UPDATE` job)
and `internal/update/autoupdater.go` (the hourly background check) both run
*inside* the worker they update, so they drain in-flight jobs, wait for idle,
and `syscall.Exec`-restart themselves. `cmd/update.go`'s `installUpdate()`
(`citadel update install`, run by an operator) is a separate, short-lived CLI
process — swapping the on-disk binary there does nothing to the already-running
managed worker, which keeps executing the pre-swap code indefinitely
(citadel#454's split-brain incident).

**Updater drain ownership (citadel-cli#1133):** `Runner.Drain()` is permanent
for shutdown and remote `AGENT_UPDATE`. The periodic updater instead calls
`Runner.BeginDrain()` through `cmd/work.go` and owns the returned release
function. `AutoUpdater.runOnce` releases that scope after idle timeout,
cancellation, apply failure, or restart failure; on a successful restart it
keeps the scope until process replacement. Runner serializes drain acquisition
with claim processing and cancels an in-progress source poll before a drain
call returns, so no new claim begins while the updater owns its scope. A
separate permanent drain or another scope remains effective when one scope
is released. `Runner.ActiveJobs()` also counts the gap between claim and
dispatch, plus a job returned by a poll cancelled at drain acquisition. The
updater cannot observe false idle while it owns a source-claimed job. The
control-center worker has no periodic updater; its shared remote-update
handler keeps the permanent drain. External-engine `MODULE_SET` also owns a
separate `BeginDrain()` scope: its failed re-exec path releases only that
scope after rollback, rather than clearing a concurrent permanent drain.

**Co-browse sessions across a self-update restart (citadel-cli#1546).**
`update.AutoUpdaterConfig.Busy` (wired to `platform.CobrowseBusy`) defers the
cycle while a session has a viewer attached or a handoff outstanding, checked
before download and again before the swap; `AutoUpdater.deferForBusy` owns the
`deferred_busy` result and the bound (`update.ResolveMaxDefer`, env
`CITADEL_UPDATE_MAX_DEFER_SECONDS`, 0 never forces). Every in-process exec goes
through `update.RestartProcess`, which runs the hook `cmd` registers
(`platform.PrepareSelfRestart`). `platform.recoverSessions` owns re-adoption:
each session has a registry record (state live/suspended/expired, generation
counter) in a registry dir that `platform.SetRegistryDirResolver` points at the
node config dir (the single place the location is chosen; the profile and session
dirs stay in the temp base). A restart re-adopts a live record under the same id
only if owner, browser and Xvfb start times, role, CDP identity and dir all
verify, BEFORE the orphan sweep (which treats a dir owned by our own PID as
stale). Chrome's download routing ends with the old worker's CDP connection, so
`platform.adoptDownloadRouting` re-arms it on every adoption (host and
container) and a failure stops the browser and expires the record instead of
adopting it. A live record that fails becomes `expired` with its `ended_reason`, never
a silent delete; suspended records are never touched. Adoption is Linux only
(`adoptionSupported`); elsewhere it stops sessions cleanly.
Only the node-wide manager adopts, and only a record whose owner is this very
process (same PID and start time, as after exec) or, for a full service restart,
one that passes `platform.verifyDetachedOwner`; local mode and a live sibling's
records are never adopted or modified. Persistent-profile sessions are sealed and
stopped by `prepareSelfRestart` on every OS, and ended reasons are recorded on
every OS.

**Surviving a full service restart (Linux, citadel-cli#1546 item 2).**
`platform.planCobrowseScope` owns the detach decision and mirrors
`tmux.PersistentSessionCommand` (#1166): `launchXvfbCobrowseProc` starts each
session's Xvfb and browser in their own uniquely named transient scope
(user manager for a user unit, system manager only for a root system unit), so
the default control-group kill leaves them running. Every other context, or a
scoped launch that fails, retries as a direct child and logs once; that session
then dies with a restart as before. The scope names ride in the registry record.
`verifyDetachedOwner` owns the extra rule for a record whose owner is gone: the
process is the managed worker (`platform.EnableDetachedCobrowse`, called by
`runWork`, requires a service manager's `INVOCATION_ID`), the record is from the
same OS user, the browser and Xvfb are alive in the recorded scopes, and the
usual start-time, role and CDP checks pass. Any other process, including local
mode, sweeps such a record instead. `stopScope` is the only way scopes are
stopped (stop, failed adoption, sweep) and acts only while the recorded PID
still has its recorded start time and cgroup. `ShutdownSessions` leaves scoped,
non-persistent sessions running on the worker's shutdown signal; a permanent
`systemctl stop` therefore leaves them until the next worker start re-adopts or
sweeps them. Windows is unchanged: its kill-on-close Job Object ends sessions on
any restart, and a breakaway job is a tracked follow-up.

Detach rules added after review: `platform.StartManagedCobrowse` is the one
startup call (enable the managed-worker mark, THEN recover); only a
resolver-backed node manager of the marked worker sets `LaunchOptions.Detach`,
so local mode and `citadel mcp` always launch directly. A non-worker `Recover`
leaves a live scoped record and its dir alone. Scope names are validated
(`validScopeName`, unit is the leaf cgroup component, `--` before the unit)
before any `systemctl` call. A scoped session outlives a permanent `systemctl
stop` for at most `CITADEL_COBROWSE_DETACH_GRACE_SECONDS` (default 900, measured
from the record's last write); after that it is refused and swept, and status
carries that window as the ended detail. The first failed scoped launch makes
later launches direct for the process. `INVOCATION_ID` can be inherited by
desktop terminals, so an interactive `citadel work` started from one is treated
as the managed worker and detaches its sessions.

**`service.ActiveManagedUnit`** (`internal/service/detect.go`, Linux; a no-op
stub on `!linux`) is the authority for "is a managed citadel service running
**on this host**", not "is *this process* service-managed". It scans the
citadel-owned systemd units on disk (`candidateManagedUnits`,
`isCitadelManagedUnit` — the same enumeration `RematerializeManagedUnits`
already uses) and their live `systemctl` state directly, so it gives the right
answer from an unrelated process. `managedByServiceManager`
(`cmd/agent_tools.go`) answers the different question "is *this* process
running under systemd" via `INVOCATION_ID`, and is only correct from inside
the worker being restarted — using it (or a `CITADEL_SERVICE` env check) from
`citadel update install` would read the operator's own SSH shell, which never
inherited the worker's environment, so the gate would silently never fire in
exactly the scenario #454 reported. `resolveManagedServiceRestartTarget`
(`cmd/update.go`) instead uses `service.DiscoverActiveWorkers` on Linux for
the manual update restart path. It inspects arbitrary active service names,
matches the resolved binary and literal `work` command, and requires one
verified target. The target is revalidated after draining. It does not expand
the fixed list of unit files that rematerialization may rewrite. macOS and
Windows retain `service.Manager.Status()` (`launchd.go`/`windows.go`).

`citadel update install` now warns loudly by default when a managed service is
detected, and restarts it only with an explicit `--restart` flag.

**The managed-unit refresh runs on the ALREADY-LATEST path too, not just after a
download (citadel-cli#1266).** Both branches of `installUpdate` — the post-install
one AND the early return when `release == nil` — now call
`cmd/update.go`'s `refreshManagedServiceUnits` (the single wrapper over
`service.RematerializeManagedUnits`, exposed as the `rematerializeManagedUnitsFn`
seam for tests, and also driving the new `citadel service refresh-unit`). Before
this, `sudo citadel update install` on an up-to-date node exited at "You are
running the latest version" without ever re-materializing the unit, so a node
deployed by a pre-#444 binary never received the restart-storm hardening (seen on
a production node). `finishManualNoOp` also honors an explicit `--restart`: a managed
worker may still run an older image even when the CLI is already current. A
requested restart without a verified active target exits nonzero. Separately, the
unprivileged-system-unit remediation (`service.rootRemediationCommand`) resolves
`os.Executable()` to an ABSOLUTE path and targets the network-free
`service refresh-unit`, because a bare `sudo citadel …` is "command not found"
under sudo's secure_path for a `~/.local/bin` install.

**The restart is preceded by a bounded, best-effort drain (citadel#887), not
the unconditional immediate `systemctl restart` / `Stop()+Start()` this
section used to describe.** `drainManagedServiceBeforeRestart` (`cmd/update.go`)
polls `GET /worker` (`internal/status/server.go`'s `handleWorker`, added by
citadel#735 for an unrelated reason — reading the running worker's
`WorkerLiveness.InFlight` from an in-memory snapshot without a full `/status`
collection) until in-flight drops to zero or `managedServiceDrainTimeout`
(30s) elapses, then restarts regardless. The stale claim this replaced — "the
CLI process has no way to observe the other process's in-flight job count" —
was wrong the moment #735 shipped `/worker`; #887 is what actually wired that
observation in here. This is still not the AGENT_UPDATE/auto-updater paths'
hard drain: it never stops new jobs from being *picked up* while waiting, and
it restarts anyway once the timeout elapses (an operator who passed
`--restart` wants the new binary running, not an indefinite hang). A GET
`/worker` that cannot be read at all — no status listener
(`--status-port 0`), an older worker predating the route (404), or any other
probe failure — is treated as "could not determine", never as "zero
in-flight": the wait is skipped entirely and the restart proceeds
immediately, i.e. the exact pre-#887 behavior, not a new failure mode.

Known, accepted gaps: `ActiveManagedUnit` returns only the first active unit
found, so a host running both a fleet unit and a `citadel service install`
unit gets one warned/restarted and the other left stale (a narrower version of
the same split-brain); detection does not verify the swapped binary is the
one the unit's `ExecStart=` actually runs (a dev binary at a different path
would produce a spurious warning); and the drain above only observes *this*
node's own worker over loopback — there is still no cross-process signal for
whether the jobs it is waiting on are individually safe to interrupt, only a
count.

### `citadel init` finishes Linux worker setup (citadel-cli#1080)

Before this, a network-only `citadel init` on Linux joined the mesh but left
`whoami`/`status` warning "missing node_config_dir" (no global pointer + no
manifest, so `findAndReadManifest` errored) and started no worker — an enrolled
node that served nothing. `cmd/init_service.go:maybeFinishLinuxNodeSetup` is the
Linux counterpart to `maybeInstallDarwinNodeService`: deferred from `cmd/init.go`
via a closure (so `nodeName` is read at exit, not at register time), no-op off
Linux, and **guarded exactly like the darwin hook** — skips on `NetChoiceSkip`
or `!hasDeviceConfigured()`, so a `Restart=always` worker never crash-loops
credless. That guard is ALSO why it never fires inside install.sh: install.sh
runs `citadel init --authkey`, which writes NO device creds
(`saveDeviceConfigToFile` is reached only on the device-auth path), so
`hasDeviceConfigured()` is false there and install.sh keeps sole ownership of
`citadel-worker.service` — there is no competing-unit race. It fires on the
interactive device-auth enroll (the Jetson demo path).

Two halves:
- **Scaffold (`ensureNodeScaffoldAt`, root or not):** writes a minimal
  `citadel.yaml` (only when ABSENT — never clobbers a provisioned manifest) at
  `network.GetNodeConfigDir()` plus the merge-preserving global `node_config_dir`
  pointer, so `findAndReadManifest` resolves. The pure core takes
  `globalConfigFile` as a param (the ConfigDir/#787 rule — a test must never
  write through the real resolved path on a box with a live node).
- **Worker start (`decideLinuxWorkerSetup`, the pure root-vs-non-root decision):**
  root + an existing citadel-managed unit on disk (`service.InstalledManagedUnit`
  — the installed-not-just-active counterpart to `ActiveManagedUnit`) →
  `ManagedUnit.EnableNow()` (`systemctl enable --now`, idempotent — never
  restarts a running worker, so no dropped jobs, which is why it must NOT
  `Install`); root + no unit → `service.Manager.Install` a fresh system unit,
  refusing via the existing `competingManagedUnit` guard; non-root → print the
  EXACT next command (`unit.EnableNowCommand()` for an installed unit, else
  `sudo citadel service install --system`), never a silent half-enrollment.

`writeGlobalConfig`/`createGlobalConfig` are now **merge-preserving**
(`writeGlobalConfigFile`, `cmd/manifest.go`): the pre-#1080 clobber wiped the
`hostname` key `saveHostnameToConfig` writes to the same file (a
`getSavedHostname` re-run-stability regression).

### macOS launchd node service + Homebrew-aware updates (citadel-cli#1043)

`citadel init` installs and starts the node worker as a managed launchd service
on macOS so a fresh install leaves a running, self-updating service that
survives reboot/login. On Linux the equivalent unit ships via install.sh
(`citadel-worker.service`) and `citadel init` itself now enables/starts it (see
the citadel-cli#1080 section above); macOS previously had a launchd
`service.Manager` that **no installer ever called**.

**`cmd/init_service.go:maybeInstallDarwinNodeService` owns the WHEN and WHICH
FORM.** It is a top-of-`Run` defer (`cmd/init.go`), so it fires on every
normal-return success path (network-only and `--provision` alike) and is skipped
by `os.Exit` failure paths. It refuses to install unless `hasDeviceConfigured()`
is true and the network wasn't skipped — otherwise a `KeepAlive` `citadel work`
with no creds crash-loops at launchd's throttle. `platform.IsRoot()` decides the
form: **root → system LaunchDaemon** (`/Library/LaunchDaemons`, domain `system`,
boot-time), **non-root → user LaunchAgent** (`~/Library/LaunchAgents`, domain
`gui/<uid>`, LOGIN-time — "survives reboot" for the no-sudo path means
"re-registers at next login"). The root-daemon path emits no `UserName` (runs as
root with whatever HOME `os.UserHomeDir()` gave under sudo) and relies on
`ensureMachineStatePointerForRootWorker`/`createGlobalConfig` to converge the
node dir — **untested on darwin**; the exercised path is the no-sudo LaunchAgent.

**The launchd plist's `ExecPath` and `PATH` are both load-bearing and easy to
get wrong.** `internal/update.StableDarwinExecPath` (the single brew authority)
is what `service.DefaultConfig` uses on darwin to bake the STABLE
`<prefix>/bin/citadel` symlink instead of the versioned Cellar path
`EvalSymlinks` resolves to — a Cellar path is deleted by the next `brew upgrade`,
silently breaking the service. `renderLaunchdPlist` (non-tagged, so the
RunAtLoad/KeepAlive/PATH contract is tested on the Linux CI host, not just a
never-run darwin-tagged test) sets `PATH=launchdServicePATH`
(`/opt/homebrew/bin:/usr/local/bin:...`) because launchd hands a job a minimal
PATH that omits Homebrew and Docker Desktop — without it the worker heartbeats
but every `docker`/`brew` job fails.

**`launchdManager` uses modern bootstrap/bootout with a legacy load/unload
fallback.** `bootstrap gui/<uid>` fails from an SSH session with no Aqua session
(`Bootstrap failed: 5: Input/output error`), so `reload`/`Start`/`Stop` fall
back to `launchctl load`/`unload`. `Install` is idempotent (skips the
bootout/bootstrap when the plist is byte-identical AND running, so a re-run
`citadel init` never drops a healthy worker's jobs).

**Darwin `RematerializeManagedUnits` (`rematerialize_darwin.go`) is FILE-ONLY —
it never calls launchctl.** It heals only a Cellar-baked `ExecPath` (repointing
it to the stable symlink), and rewrites the plist without reloading, because it
runs at worker boot (`cmd/work.go`) as well as on `citadel update install`: a
bootout from inside the running worker would kill the caller and restart-loop.
The rewritten plist is re-read when the update flow restarts the service on its
own terms (`mgr.Stop`+`Start`), same "never restart here" contract as the
systemd path. `rematerialize_other.go` is retagged `!linux && !darwin` (Windows
stays a no-op).

**Homebrew-managed nodes defer to `brew upgrade`, never an in-place swap.**
`update.IsHomebrewManagedPath(resolved, goos)` (true only on darwin AND under a
Cellar — which distinguishes a brew symlink from a curl|bash plain file at the
same `/usr/local/bin` path on Intel) gates this. `update.ApplyUpdate`/`Rollback`
return `ErrHomebrewManaged` as the single backstop; on top of it `citadel update
install`, the `AGENT_UPDATE` handler (`BrewManaged` config field), and the
auto-updater (`HomebrewManaged` config field) each check BEFORE downloading so a
brew node never fetches an asset it will never apply. A remote `AGENT_UPDATE`
deliberately does NOT shell `brew` unattended — it returns a structured
`{updated:false, reason:"homebrew-managed..."}`. The default installer
(`scripts/install.sh`, curl|bash) is NOT brew, so its self-update path is
unaffected and the acceptance ("self-updating service") holds there.

**All Go-owned self-update mutations share the resolved executable's persistent
sibling lock.** Exact `AGENT_UPDATE` decisions read non-executing build metadata
from the installed file at preflight and again inside commit; requested,
fetched, and completed-stage versions must match before backup or rename.
Downloads use one private attempt directory and commits copy from one held
candidate descriptor into a validated same-directory stage. Keep rollback,
Windows recovery, and artifact cleanup lock-assuming internally—never acquire
the lock recursively or use `cmd.Version`/state JSON as installed authority.
Shell/package installers and older binaries do not participate in this lock.

### Node transcription: sidecar is the SENSOR, Go is the POLICY (citadel #1045)

`TRANSCRIBE_AUDIO` on low-SNR/distant-mic audio used to emit confident
training-prior hallucinations ("Thank you very much." for a 38-min silent clip,
a looped Welsh gibberish, "It's a pleasure to meet you." on repeat) with no
caller control and no "no speech" signal. The fix splits cleanly:

- **`services/whisper-service/app.py` is the SENSOR.** It loads a caller-chosen
  `model_size` on demand (single-slot cache under `_model_lock` — one model
  resident at a time so a memory-tight node doesn't OOM; a concurrent
  transcribe keeps its own reference across a swap), optionally denoises via
  ffmpeg (`_denoise_to_tmp`, afftdn+band-pass → a CONTAINER-local temp file,
  never under the read-only `/workspace` mount), passes `vad_filter` /
  `no_speech_threshold` / `compression_ratio_threshold` / `logprob_threshold`
  (→ faster-whisper's `log_prob_threshold`) / `condition_on_previous_text`
  through to decoding, and EXPOSES per-segment `no_speech_prob` / `avg_logprob`
  / `compression_ratio`. It makes no verdict.

- **`internal/jobs/transcribe_guard.go` is the POLICY.**
  `evaluateTranscriptionGuard` is a pure, deterministic verdict over those
  signals + the transcript text; `attachTranscriptionGuard` adds it as the
  additive `transcription_guard` object on the relayed result (top level decoded
  as `json.RawMessage`, so every other field is VALUE-preserved — its floats are
  never re-serialized, though `json.Marshal` does compact the raw messages; any
  parse failure relays verbatim). Thresholds are consts mirroring faster-whisper
  1.0.3's own decoding defaults. Repetition detection is signal-INDEPENDENT
  (pure text), so it catches looped filler even against an OLD sidecar image
  that emits no signals; `signalsPresent` per segment ensures absent signals are
  never read as a confident `no_speech`. The guard is always-on and advisory —
  it never alters the transcript.

Param plumbing/validation lives in `applyTranscribeOptions`
(`internal/jobs/transcribe_audio.go`): only adds a key the payload actually
carries (so a no-new-param request is byte-identical — pinned by
`TestApplyTranscribeOptions_NoNewParamsByteIdentical`), validates `model_size`
against `allowedWhisperModelSizes` (kept in sync with `app.py`'s
`ALLOWED_MODELS` and faster-whisper's `_MODELS`), and validation runs BEFORE
`waitForReady` so a bad param fails fast. **The request budget is model-aware:**
`transcribeTimeoutFor(sizeBytes, modelSize)` scales the base
(`transcribeTimeoutForAudioBytes`) by a per-model factor + one-time load
allowance, because a larger model runs several-x slower and downloads+loads its
weights INSIDE the first `/transcribe` call — a short clip with `medium` would
otherwise abort at the 2-min floor mid-download. `modelSize==""` reduces to
exactly the base budget (existing tests unchanged).

**Rebuild + pull required for the sensor half.** The compose pins
`whisper-service:latest` (a FLOATING tag), so a `SERVICE_START`/`up` alone won't
upgrade it (the #718 lesson). CI (`.github/workflows/build-whisper-service.yml`)
rebuilds+pushes on any `services/whisper-service/**` change to main; a node must
then `docker compose pull` transcribe to get the per-segment signals AND the
`duration` field. Until it does, the Go guard still runs but reports
`signals_available:false` and relies only on the checks that need neither
(text-repetition, empty-transcript, and — since `language_probability` already
existed — uncertain-language). The low-speech-coverage check needs the new
`duration` field, so it too only activates post-rebuild (fail-open without it).

### Container Runtime GPU and Limit Requirements

Docker retains the legacy NVIDIA runtime configured in
`/etc/docker/daemon.json`:
```json
{
  "default-runtime": "nvidia",
  "runtimes": {
    "nvidia": {
      "path": "nvidia-container-runtime",
      "runtimeArgs": []
    }
  }
}
```
The current `init` command configures that Docker path automatically.

Rootless Podman does not use Docker's `default-runtime` setting. At launch,
Citadel rewrites Compose GPU requests (`deploy` reservations, `gpus:`, and
`runtime: nvidia`) into NVIDIA CDI devices such as
`nvidia.com/gpu=all`; `ContainerRuntime.GPUArgs` performs the equivalent
translation for direct engine runs. The host must have an NVIDIA CDI spec and
GPU device nodes readable by the Citadel user. `citadel doctor` verifies this
with a one-line CUDA-container probe on Linux GPU nodes.

CPU, memory, and PID limits under rootless Podman require cgroup v2 controller
delegation to the user's systemd service. A start that declares one of those
limits fails closed when its required controller is not delegated, and
`citadel doctor` reports the complete delegated-controller list. Cache-index
scans and disk-pressure GC account for Podman's rootless graph root at
`$XDG_DATA_HOME/containers/storage` (or
`~/.local/share/containers/storage`) rather than assuming Docker's
`/var/lib/docker`.

### Authentication Patterns
Two auth flows supported:
1. **Device Authorization** (RFC 8628): OAuth 2.0 device flow with code display (Claude Code-style)
   - User runs `citadel init` → CLI displays device code → User enters code at aceteam.ai/device
   - Implemented in `internal/nexus/deviceauth.go` and `internal/ui/devicecode.go`
   - Default/recommended flow for interactive use
   - Sends machine hostname to API for device name auto-fill in web UI
2. **Authkey**: Non-interactive, uses pre-generated single-use keys from Nexus admin panel
   - Supported via `--authkey` flag for automation/CI/CD

The device flow polls `/api/fabric/device-auth/token` endpoint until user approves at aceteam.ai/device.

**Configuration:**
- `--auth-service <url>` flag or `CITADEL_AUTH_HOST` env var sets auth service URL (default: https://aceteam.ai)
- `--nexus <url>` flag sets Headscale server URL (default: https://nexus.aceteam.ai)

## Testing Philosophy

Integration tests in `tests/integration.sh` use `docker-compose.test.yml` to spin up a mock Nexus server and test the full agent lifecycle.

Unit tests focus on manifest parsing and utility functions. Most command logic is tested through integration tests since it requires Docker/Tailscale.

## Common Gotchas

**Sudo Requirements**: `citadel init` requires sudo only for full provisioning (Docker, NVIDIA toolkit, system user setup). Use `--network-only` to skip system provisioning and run without sudo. `citadel login` does NOT require sudo (uses embedded tsnet for userspace networking).

**Docker Group Membership**: After `init`, users must log out and back in (or run `exec su -l $USER`) for Docker group membership to take effect.

**Compose File Paths**: Service compose files in citadel.yaml use relative paths from the manifest location, not from the current working directory.

**Version Injection**: The `build.sh` script injects version via linker flags: `-ldflags="-X '${MODULE_PATH}/cmd.Version=${VERSION}'"`. Version is set as global var in `cmd/version.go`.

**Reading one field off the running worker**: use `GET /worker`, not `GET /status`.
`/status` runs a full collection (docker stats per running service plus
`nvidia-smi`), which on a busy gateway node takes seconds; `/worker` serves the
same `worker` envelope from an in-memory snapshot and shells out to nothing. A 404
on `/worker` means the *serving* worker predates it (the probing binary is
whatever `citadel status` you just ran; the serving one is a long-lived `citadel
work`), so callers fall back to `/status`. See `probeWorkerPubSubTransport`
(#735). Related: `httpGetBodyErr` (`cmd/work_attach.go`) derives its deadline from
the caller's `client.Timeout`; it used to impose its own constant instead, so
raising a caller's timeout was a silent no-op.

**Mock Mode**:
- The Nexus client in `internal/nexus/client.go` has a mock mode using `mock_jobs.json` for local testing
- Device auth client has mock server in `internal/nexus/deviceauth_mock.go` for testing without backend
  - Usage: `mock := nexus.StartMockDeviceAuthServer(3); defer mock.Close()`
  - Returns `authorization_pending` for N polls, then returns success

## Cross-Platform Support (Linux, macOS, Windows)

Citadel CLI has full cross-platform support for Linux, macOS (darwin), and Windows. The codebase uses platform abstraction layers in `internal/platform/` to handle OS-specific operations.

### Platform Abstractions

**Core Platform Utilities** (`internal/platform/platform.go`):
- `IsLinux()`, `IsDarwin()`, `IsWindows()` - OS detection
- `IsRoot()` - Privilege checking (works on Linux, macOS, and Windows Administrator)
- `HomeDir(username)` - Cross-platform home directory resolution
- `ConfigDir()` - **User-local by default, system-wide only for root.** Not root
  (the common case, including a `User=`-scoped systemd worker): `~/.citadel-cli`
  on Linux/macOS. Windows: `%LOCALAPPDATA%\Citadel`, *regardless of elevation*.
  Root on Linux/macOS: `/etc/citadel` or `/usr/local/etc/citadel`, but only after
  trying to resolve the invoking user's `~/.citadel-cli` via `HOME` and
  `SUDO_USER` (so `sudo citadel ...` keeps using the config `citadel init` wrote).
  `platform.resolveConfigDir` is the authority — read it before assuming a path.

  This entry previously claimed the root paths unconditionally. That is wrong for
  almost every real invocation, and it is not a harmless docs nit: anything that
  writes under `ConfigDir()` and reasons about writability from the doc will
  conclude it needs root and quietly no-op. It nearly did exactly that to #696's
  pidfile.

  **`ConfigDir()` is invoker-scoped; do not use it for cross-context state.**
  Anything one invocation context writes and another reads (a systemd-root
  `citadel work` writing, an interactive non-root `citadel status` reading) must
  use `network.GetNodeConfigDir()` instead — the machine-convergent node config
  dir, hardened for exactly this divergence by #383 and already used by
  `worklock.LockPathForStateDir`. `ConfigDir()` silently resolves to different
  directories for those two callers, so the reader sees nothing and reports
  "unknown" forever rather than erroring. #726's cross-process heartbeat
  freshness marker (`internal/heartbeat/marker.go`) uses `GetNodeConfigDir()`
  for this reason, not `ConfigDir()`.

  **`GetNodeConfigDir()`'s machine-convergence is exactly what makes it unsafe
  to call directly in a test on a machine that runs a real citadel node
  (citadel#787's discovery).** It resolves via `getNodeConfigDirFromGlobalConfig`
  reading `/etc/citadel/config.yaml` (or the platform-equivalent) FIRST, before
  any owner-home fallback — and that path is NOT `$HOME`-scoped, so a test's
  `t.Setenv("HOME", tempdir)` does not redirect it on a dev box where
  `/etc/citadel/config.yaml` already points `node_config_dir` at a real,
  possibly-live node's directory (a maintainer's dev machine can be such a box). A test that calls
  `config.SaveX(network.GetNodeConfigDir(), ...)` to seed a scenario silently
  WRITES into that real node's config, not a sandbox — caught only because the
  written file was visible afterward, not because any test failed. The fix
  (see `internal/egressrelay`'s config wiring, `cmd/work.go`'s
  `resolveEgressRelayFrom`, `internal/jobs.applyEgressRelayConfig`): split any
  `GetNodeConfigDir()`-backed logic into a pure core taking `configDir string`
  as an explicit parameter, test the pure core with `t.TempDir()`, and reserve
  the real `network.GetNodeConfigDir()`-calling wrapper for production wiring
  (or, at most, a test that only compares the RESOLVED PATH as a string — never
  one that goes on to read or write through it). A read-only call (e.g.
  `LoadEgressRelay`) is lower-risk but still resolves the real path; prefer the
  pure-core split there too rather than relying on "this particular load
  function happens not to write."

  **Device/org config (`device_api_token`, `org_id`, `org_name`, `user_email`,
  `user_name`, `redis_url`, `aceteam_api_key`) is machine-convergent state too
  (#845), and had the identical bug until fixed:** `cmd.getDeviceConfigFromFile`
  (the single read path behind every `deviceConfig := getDeviceConfigFromFile()`
  call site) and its writers (`saveDeviceConfigToFile`, `saveRedisURLToConfig`)
  now agree on `network.GetNodeConfigDir()`, with a read-only fallback to the
  legacy `ConfigDir()` location for a node registered before #845.
  `cmd.deviceConfigDirs` (`cmd/devicecreds_hooks.go`) is the authority for the
  search order — read it before assuming a path. `internal/config` is a leaf
  that must not import `internal/network` (see `cmd/nodevault_hooks.go`'s
  comment on `config.VaultConfigured`/`VaultVerify`, the identical pattern),
  so `internal/worker`'s `config.LoadDeviceCredsConverged` reaches the same
  order through `config.DeviceConfigDirsHook`, wired at `cmd` init
  (`cmd/devicecreds_hooks.go`) — not by importing `network` directly.

**Package Management** (`internal/platform/packages.go`):
- `GetPackageManager()` - Returns apt (Linux), brew (macOS), or winget (Windows) manager
- `EnsureHomebrew()` - Installs Homebrew if not present on macOS

**User Management** (`internal/platform/users.go`):
- `GetUserManager()` - Returns Linux (useradd/usermod), Darwin (dscl), or Windows (net user) manager
- Handles user and group creation across platforms

**Docker Management** (`internal/platform/docker.go`):
- `GetDockerManager()` - Returns Docker Engine (Linux) or Docker Desktop (macOS/Windows) manager
- Handles installation, startup, and permissions appropriately per platform

**GPU Detection** (`internal/platform/gpu.go`):
- `GetGPUDetector()` - Returns NVIDIA (Linux/Windows) or Metal (macOS) detector
- Linux: Uses `nvidia-smi` and `lspci` for NVIDIA GPU detection
- macOS: Uses `system_profiler SPDisplaysDataType` for Metal-compatible GPU detection
- Windows: Uses `nvidia-smi.exe` (primary) and WMI queries (fallback) for NVIDIA GPU detection

### Platform-Specific Behavior

**Linux**:
- Uses apt package manager for dependencies
- Installs Docker Engine via official script
- Configures NVIDIA Container Toolkit for GPU support
- Uses systemctl for service management
- Creates system users with useradd/usermod

**macOS**:
- Uses Homebrew for package management (auto-installs if missing)
- Installs Docker Desktop via `brew install --cask docker`
- No NVIDIA Container Toolkit (not applicable)
- Creates users with dscl (Directory Service command line)
- Global config path differs (see `ConfigDir()` above) — but only when running as root; a normal invocation uses `~/.citadel-cli` like everywhere else

### GPU Support Notes

**Linux**: `platform.NvidiaGPUCountForCompose` owns the bounded tri-state observation.
`services.SelectComposeForHost` chooses the supported CPU variant only on proven
NVIDIA absence; unknown evidence preserves an existing flavor. `services.ComposeMapForRefresh`
withholds uncertain variants from boot refresh. See `docs/cpu-compose-selection.md`.

**macOS — no GPU in containers, and the nvidia reservation is NOT ignored (citadel-cli#1048, corrects a stale claim this section made).**
Docker Desktop for macOS exposes **no GPU to Linux containers** at all — Metal is not passed through to the Linux VM, and there is no nvidia device driver, on Apple Silicon or Intel. The previous claim here ("Metal GPU support in containers", "`driver: nvidia` is ignored", "services still run") was wrong on all three counts: Docker Compose v2 honors `deploy.resources.reservations.devices` outside swarm, so a mandatory `driver: nvidia` reservation makes `docker compose up` **fail container creation** with `could not select device driver "nvidia" with capabilities: [[gpu]]`.

Consequence, owned by the per-hardware variant data in `services/variants.go`
(`HardwareTarget` -> `ComposeVariant`; this replaced `services.darwinCapableServices` /
`linuxOnlyServices` and the build-tagged `services/compose_variants_{other,darwin}.go`
embeds in citadel-cli#1367):
- CUDA-only engines (vllm, sglang, bonsai, diffusers, unlimited-ocr, omnivoice) are not advertised on darwin.
- ollama and llamacpp ship a **darwin CPU/arm64 compose variant** (`compose/{ollama,llamacpp}.darwin.yml`) that drops the reservation (and, for llamacpp, uses the native-arm64 `server` CPU image instead of `server-cuda`, both pinned by digest). `TestDarwinComposeVariantsOnlyDropGPU` pins that the variant differs from its linux original by exactly that.
- lmstudio was retired from `ServiceMap` entirely (citadel-cli#1066): its pinned image `technovangelist/lm-studio:latest` does not exist on Docker Hub ("object not found"), so it could never pull on any OS, and LM Studio ships no maintained multi-arch headless *server* image (`linuxserver/lm-studio` is an amd64-only Selkies desktop-GUI container, not a headless OpenAI server). Removed rather than left dead. If a real, pullable server image lands, re-add it.
- The CPU utility services (transcribe, kokoro, tei, extraction) carry no reservation and stay advertised, but their images are amd64-only, so on Apple Silicon they run under Rosetta/QEMU emulation.

**Unverified pending a real Apple Silicon Mac:** whether ollama/llamacpp actually start end-to-end via the variants, and whether the emulated amd64 utility images start (Rosetta does not translate AVX/AVX2 pre-Sequoia — a common SIGILL source for MKL/PyTorch builds). See the Mac-verification steps in citadel-cli#1048's PR before relying on any of these on macOS.

### Known Limitations on macOS

- NVIDIA Container Toolkit steps are skipped (not applicable)
- systemctl commands are not used (Docker Desktop manages the daemon)
- User/group management uses different commands (dscl vs useradd)
- Passwordless sudo configuration only applies to Linux
- No GPU inside Linux containers; GPU-dependent engines are either dropped or shipped as CPU/arm64 variants on darwin (see GPU Support Notes above)

## Windows Support

Citadel CLI has full Windows 10/11 support using Windows-specific platform implementations.

### Windows Platform Abstractions

**WingetPackageManager** (`internal/platform/packages.go`):
- Uses Windows Package Manager (winget) for software installation
- Built-in on Windows 10 1809+ and Windows 11 (no bootstrap required)
- Silently handles already-installed packages
- Package IDs: `Docker.DockerDesktop`, `Tailscale.Tailscale`, etc.

**WindowsDockerManager** (`internal/platform/docker.go`):
- Manages Docker Desktop for Windows with WSL2 backend
- Checks for WSL2 availability before installation
- Waits up to 5 minutes by default for Docker Desktop's Linux engine to be ready
- Discovers elevated Docker executables only in machine-wide Program Files install directories and appends the CLI directory to PATH
- No group management needed (Docker Desktop uses Windows ACLs)
- Installs via: `winget install Docker.DockerDesktop`
- Starts via: `C:\Program Files\Docker\Docker\Docker Desktop.exe`

**WindowsUserManager** (`internal/platform/users.go`):
- Uses `net user` and `net localgroup` commands for user/group management
- Generates secure random passwords for user creation (required by Windows)
- Sets passwords to never expire for system accounts
- Error code 1378 indicates user already in group (treated as success)

**WindowsGPUDetector** (`internal/platform/gpu.go`):
- Primary: Uses `nvidia-smi.exe` from `C:\Program Files\NVIDIA Corporation\NVSMI\`
- Fallback: Uses PATH to find nvidia-smi
- Final fallback: WMI query via `wmic path win32_VideoController get name`
- Same CSV output format as Linux for GPU info parsing

**Windows Privilege Detection** (`internal/platform/platform_windows.go`):
- Uses Windows API via `golang.org/x/sys/windows` package
- Checks if current process token is member of Administrators group
- Build-tagged file (only compiles on Windows)

### Platform-Specific Behavior

**Windows**:
- Uses winget (Windows Package Manager) for dependencies
- Installs Docker Desktop for Windows (requires WSL2)
- GPU support via WSL2 integration with NVIDIA drivers
- No NVIDIA Container Toolkit (handled by Docker Desktop + WSL2)
- No group management needed (ACL-based permissions)
- Config lives under `%LOCALAPPDATA%\Citadel` — user-local even when elevated (see `ConfigDir()` above)
- Uses `%USERPROFILE%\citadel-node` for user config
- Administrator elevation required (no sudo equivalent)

### WSL2 Requirements

Docker Desktop on Windows requires WSL2:
- **Minimum**: Windows 10 version 2004 (May 2020) or Windows 11
- **Installation**: `wsl --install` (requires restart)
- **Detection**: Checks for "WSL 2" in `wsl --status` output
- **Error handling**: Clear error message with installation instructions if WSL2 not found

### GPU Support on Windows

**NVIDIA GPUs**:
- Requires NVIDIA driver 470.76+ on Windows host
- Requires Docker Desktop 3.1.0+ with WSL2 backend
- Docker Desktop automatically handles GPU passthrough to WSL2
- No NVIDIA Container Toolkit needed (Linux-only)
- Services use same compose files with `driver: nvidia` (handled by Docker Desktop)

**Detection**:
1. `nvidia-smi.exe` in standard path: `C:\Program Files\NVIDIA Corporation\NVSMI\nvidia-smi.exe`
2. `nvidia-smi` in PATH
3. WMI query: `wmic path win32_VideoController get name` (checks for "nvidia")

### Per-user worker for a standard user (citadel-cli#1867 C3)

A standard user cannot install the LocalSystem service, so `citadel work
--background` keeps the worker running instead. `cmd.handleBackgroundModes`
owns the three roles: the launcher (what the HKCU Run value starts) spawns
`work --supervise` hidden and returns; the supervisor holds
`service.SupervisorLockPath` (a `worklock.AcquireFile` lock beside the worker
lock) and runs `service.RunSupervisor`, which owns restart policy (backoff,
reset after stable uptime, immediate relaunch on
`update.SupervisorRestartExitCode`, stop on exit 0). On that restart code
`service.SupervisorHandover` moves supervision to a fresh supervisor started
from the updated path (spawn, then release, then confirm; retake on failure),
because a supervisor left on the renamed `.old` image makes the next update's
`os.Remove(.old)` fail. The worker carries `--supervisor-pid` and
`--supervisor-lock`. `cmd.supervisedByUserSupervisor` is the only way that
worker counts as service-managed (`managedByServiceManager`, AGENT_UPDATE's
`IsService`): the named PID must be the live parent and still hold the
supervisor lock. The Windows update restart instead keys on the flag alone
(`update.SetSupervisedRestart`), so a failed probe never spawns a copy. Never
set `INVOCATION_ID` for it. `service.CheckUserWorkerDir` refuses a node dir
outside the user's profile; stop requests are per-PID files
(`service.SupervisorStopPath`) so none is lost to a supervisor that started in
between. `cmd/work_background_windows.go` owns the process
flags (the supervisor gets a hidden console, not `DETACHED_PROCESS`, so console
children never open a window) and puts the worker in a kill-on-close job;
graceful stop is CTRL_BREAK, and `citadel worker stop` asks through
`service.SupervisorStopPath`. `service.BuildRunValue` and `service.UserAutostart`
own the Run value (local drive paths only, no UNC); only `citadel worker
autostart enable` writes it, and `cmd.enableUserAutostart` refuses an exe this
user does not own (`update.ExecutableOwnership`).

`cmd.checkNoMachineService` keeps the per-user worker from starting while an
administrator-installed service is active on the PC, or when that cannot be
read (#2136). `runWorkLauncher` owns the refusal, so sign-in, the page and the
desktop tray all get it; `startSetupWorker` checks first to refuse before any
step. `citadel worker state` (`cmd.collectWorkerState`) is the JSON the desktop
tray polls. It must stay read-only and make no outbound call:
`isWorkerStateCommand` skips the startup work in `PersistentPreRun`, and the
connection comes from the running worker over the owner-only session control
endpoint, never a new route. `can_resume` applies the setup page's posture rule.
An app-hosted setup also writes its enrollment stage to the app's private stdout
pipe after the handshake (`reportSetupProgress`; stage names only, no code or
link). Tests: `cmd/worker_state_test.go`.

### Per-user worker on macOS: a LaunchAgent (citadel-cli#1903 M3)

launchd is the supervisor, so none of the Windows `--background` supervisor is
ported. `service.LaunchAgent` owns the per-user agent (label and plist shape
shared with the `init` agent through `renderLaunchdPlist`, so an earlier init
agent is adopted and rewritten only when its content differs). Every side effect
is a field (`Run` launchctl runner, `StatExe`, `Home`, `Euid`, `WritePlist`), so
`launchagent_test.go` and `cmd/local_setup_worker_mac_test.go` run on Linux
with a fake runner and a temp home; `NewUserLaunchAgent` (`user_darwin.go`) is
the only production wiring. What each method decides: `Enable` writes the plist
(refuses root, and a binary this user does not own or others can write,
`checkExe`) and boots out a job loaded from older content; a failed stop rolls the plist back, and a rollback that also fails returns both errors so the kept plist is visible; `Start` is a no-op
for a running job, refuses a Login Items switch-off (`print-disabled`), empties
a log past `LaunchAgentLogMaxBytes` (through an `O_NOFOLLOW` descriptor), then
bootstraps into `gui/<uid>`. There is no legacy `load`/`unload` fallback: those
verbs act on the caller's session domain (an SSH login has another), so a
failed bootstrap or bootout fails closed and says to use the desktop session.
`Stop` boots out by service target (`gui/<uid>/<label>`) and returns nil only
once `launchctl print` exits 113 ("service not found", the only absent signal;
any other exit is an error, as is a missing launchctl), so a failed bootout
that left the job loaded is an error. `checkExe` also refuses a binary whose
folder (or symlink-target folder) group or other can write, or another user
owns. `Remove` deletes the plist, and Disconnect keeps it when the stop failed.
`citadel worker start` is the macOS start command (`citadel service start`
still has `launchdManager`'s load fallback for the `init` agent and can place
the label outside `gui/<uid>`, so no macOS copy points at it). Never a LaunchDaemon, never `SUDO_UID`.
`cmd.darwinSetupWorkerDeps` maps the setup page's three worker steps onto
`Enable`/`Start` (`startSetupWorker` still refuses unless this page connected
the PC and `setupPostureHolds`, exactly as on Windows). `cmd.darwinDisconnectDeps`
swaps `stopWorker` and `disableAutostart` for `Stop` and `Remove`;
`disconnectThisPC` already skips the logout and key removal when either fails,
so a KeepAlive worker cannot restart against deleted credentials.
`cmd.agentChecks` (via `userWorkerStateFromAgent`) is the doctor's and setup
page's Autostart/Worker/Worker-log lines on macOS; they read launchd only and
show no log content. `citadel worker autostart enable|disable` and `worker stop`
map to the same methods on macOS. Native acceptance on Apple Silicon is
post-merge (checklist in the PR).

### Known Limitations on Windows

- WSL2 is required (not available on older Windows versions)
- NVIDIA Container Toolkit steps are skipped (not applicable)
- systemctl commands are not used (Docker Desktop self-manages)
- User/group management uses net user commands instead of useradd
- Passwordless sudo configuration is skipped (Windows uses different privilege model)
- GPU device reservations in compose files rely on Docker Desktop's WSL2 integration
- **tsnet syspolicy Access Denied (#92)**: Fixed. `citadel init` previously failed on Windows in non-interactive sessions (WinRM, services) because tsnet's `syspolicy` package tried to acquire a Group Policy read lock via `EnterCriticalPolicySection()`, which requires an interactive logon session. The fix calls `gp.RestrictPolicyLocks()` before `tsnet.Server.Start()` (same approach as `tailscaled_windows.go`), then lifts the restriction after startup. See `internal/network/syspolicy_windows.go`.

### Windows E2E Test Infrastructure

A remote E2E test script (`scripts/windows-e2e-test.sh`) validates the full first-time user experience on a Windows machine via WinRM. It tests: clean → install → init → verify.

**Test machine**: a Windows 11 machine on the maintainers' LAN (8 GiB RAM, a local test user)

**WinRM prerequisites** (one-time on the Windows machine, elevated PowerShell):
```powershell
Enable-PSRemoting -Force
winrm set winrm/config/service/auth '@{Basic="true"}'
winrm set winrm/config/service '@{AllowUnencrypted="true"}'
New-NetFirewallRule -Name "WinRM-HTTP" -DisplayName "WinRM HTTP" -Protocol TCP -LocalPort 5985 -Action Allow
```

**Running**:
```bash
# Requires pywinrm in a venv
PYTHON=~/.venvs/winrm/bin/python3 ./scripts/windows-e2e-test.sh \
  --host "$WIN_HOST" --user "$WIN_USER" --password "$WIN_PASSWORD" --authkey tskey-auth-xxx
```

**Current test status** (as of v2.3.0):
| Phase | Status | Notes |
|-------|--------|-------|
| Clean | PASS | Removes Docker, Citadel dirs, PATH, WSL |
| Install | PASS | install.ps1 works, binary at `%LOCALAPPDATA%\Citadel` |
| Provision | PASS | Fixed in #92 (syspolicy lock restriction) |
| Verify | PENDING | Needs re-run after #92 fix |

### Build Script Updates

**Windows Binary Packaging** (`build.sh`):
- Detects Windows via `mingw*|msys*|cygwin*` in uname output
- Builds with `.exe` extension: `citadel.exe`
- Packages using `.zip` instead of `.tar.gz`
- Cross-compilation: `GOOS=windows GOARCH=amd64 go build -o citadel.exe`
- Release artifacts: `citadel_VERSION_windows_amd64.zip`

### H.264 desktop stream in work mode (citadel-cli#501, first slice)

`cmd.startGatewayH264` owns the work-mode H.264 stream: with the desktop
permission on, it starts a loopback `deskstream.Server` marked `GatewayOnly`
and routes the gateway's `deskstream.StreamPath` to it, so the stream rides
the gateway's TLS, desktop permission and passcode like `/vnc`, with no raw
mesh listener. A `GatewayOnly` server counts toward `deskstream.GatewayServing`
(heartbeat `h264_gateway`), never `deskstream.Serving` (heartbeat `h264`,
which means the raw mesh port the control center binds). Not done: the
platform viewer using `h264_gateway`, and a macOS VNC provider or status.

### Desktop jobs and Windows session 0 (citadel-cli#1602, first slice)

`session.DesktopRefusal` owns whether a desktop job (FILE_SCREENSHOT, VNC_*)
can reach the console screen from this process, over a `session.ConsoleState`
the Windows-only `probeConsole` fills. `newDesktopLegacyHandlerAdapter` runs it
after the permission and passcode gates, so a worker in session 0 refuses at
once with the terminal `session0_isolated`, or `no_interactive_session` when
nobody is signed in, instead of timing out. An unreadable console user never
becomes `no_interactive_session`. The heartbeat's `desktop.session` carries
`console_session`, `console_user` and `session_helper_attached`. The per-user
session helper that would carry jobs into the console session is not built yet,
so `HelperAttached` is always false.

### Typed container host source boundaries

`ContainerJobHandler` owns per-node/original-byte intake;
`containerjobs.Engine.RunDelivery` owns enrolled-org rechecks and host-lock
custody. `HostLimits` owns mandatory local ceilings, and
`openContainerHostRoot` refuses unsafe ancestry before effects.
`Native.ClaimExecution` spends original source job IDs durably before EXEC;
its journal refuses replay, uncertainty and exhaustion rather than pruning.
See `docs/container-host-jobs.md` for the Docker-only runtime exception and
remaining native/activation gates. No device-config push can enable hosting.
