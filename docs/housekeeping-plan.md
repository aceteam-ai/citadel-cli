# Housekeeping dry-run checkpoint

Refs #1895. This increment provides a pure policy evaluator and
`citadel housekeeping plan`, not an installed cleaner. It accepts one JSON
document on stdin and emits a JSON receipt on stdout:

```
citadel housekeeping plan < inventory.json
```

The command also accepts an explicitly selected directory for a bounded,
read-only metadata scan:

```
citadel housekeeping plan --inspect-root /absolute/owned/cache --id cache-a --kind go_build_cache
```

This form accepts optional `--minimum-age-hours` and `--keep-free-bytes`
policy values for the selected target. Zero uses the defaults; the flags are
rejected with stdin metadata input. Both the policy and the inspection remain
read only.

`citadel housekeeping plan --node-policy` is an explicit opt-in to inspect the
declared JSON policy at `<node config dir>/housekeeping/policy.json`. It uses the
same bounded policy parser and root inspection as `--policy-file`; the two
selectors cannot be combined. An absent policy fails without creating the
housekeeping directory. The file lists up to 16 canonical absolute roots with
nonidentifying aliases and policy thresholds. This is a dry-run observation,
not automatic cache discovery or cleanup admission.

The policy decides which directories are walked and where Git runs, so on
Linux and macOS it must be a regular file owned by the effective user that no
group or other user can write, the same owner rule the journal applies. A
policy file that fails this check is refused by `plan` and reported as
`unavailable` by the doctor and `status`. Other platforms check only that it
is a regular file.

Roots must not overlap: each root is resolved and compared with the earlier
ones before it is inspected. That comparison and each root's own inspection
are separate lookups, which is enough for advisory output. A future cleanup
step must not reuse it as proof that two targets exclude each other.

An explicitly supplied policy file, or one placed at the reserved node path,
can declare a cache in this format:

```json
{
  "version": 1,
  "targets": [
    {
      "id": "cache-a",
      "kind": "go_build_cache",
      "root": "/absolute/owned/cache",
      "minimum_age_hours": 168,
      "keep_free_bytes": 21474836480
    }
  ]
}
```

Native policy accepts the cache, scratch and worktree kinds listed below.
It refuses protected model, module, data and container-image kinds; those
can appear only in supplied metadata plans, where they are always skipped.

The live node doctor response reports `housekeeping_policy` as `declared` with
the target count when that file passes bounded schema validation. An absent
policy is omitted; an invalid or unreadable policy reports `unavailable`.
This health summary reads no cache contents and includes no root paths or
target aliases. It does not inspect roots or authorize cleanup.
Default `citadel housekeeping status` includes the same summary as `policy`
alongside journal status; `--journal-dir` keeps its explicit journal-only view.

The explicit-root and declared-policy scans report total logical file bytes,
`age_eligible_files` and
`age_eligible_bytes` for regular files whose modification time is at or before
the configured age cutoff, and available bytes on that directory's filesystem.
A newer file or directory does not hide older file counts. On Linux the scan
also reports positive use if a process holds a file descriptor or has its
working directory inside the target; no match remains `unknown`. These age counts
are estimates, not proof of inactivity or reclaimable allocation. Cache and
scratch plans use the aged file count; worktrees use whole-target age. It never
marks a target as a cleanup candidate because neither
open-handle nor producer exclusion is proven. It has no default roots, shell
commands, deletion, timer installation or remote trigger, and does not persist
plan receipts. Stdin and explicit-root plans need no node configuration.
Profile admission still runs first; the HPC command list is unchanged. Only
the exact read-only `housekeeping plan`, `status` and `receipt` leaves receive
the startup exemption.

For `--kind worktree`, the explicit-root plan also checks local Git status and
reports `worktree_clean` and `fully_pushed` in the target row. Local commits
absent from remote-tracking refs yield `fully_pushed: no`; otherwise remote
reachability remains `unknown`. A dirty worktree yields `worktree_clean: no`.
An assume-unchanged or skip-worktree index marker also yields
`worktree_clean: no`, because Git status can hide changed tracked files behind
those markers. Oversized or unreadable index evidence fails the inspection.
This remains advisory and never proves the worktree safe to remove.

## Native package-manager prune (`housekeeping run`)

`citadel housekeeping run` is the first executor. `housekeeping.RunNativePrune`
owns its decisions and `housekeeping.NativePruneCommand` owns the only argv it
runs: `uv cache prune --cache-dir ROOT` for `uv_cache` and
`pnpm store prune --store-dir ROOT` for `pnpm_store`. Inside a
real store those commands remove only entries the tool considers unreferenced
and coordinate with that tool's own writers. In any other directory they also
delete unrelated files, so `looksLikeStore` first requires the root to be a
store of the declared kind that holds nothing else. Every
other kind (Go build cache, npm, Gradle, Docker builder, scratch, worktree)
is reported as `native_prune_unsupported` and left alone, because removing
whole entries still needs the producer exclusion described below.

The command reads only the node policy at
`<node config dir>/housekeeping/policy.json` and refuses to run as root, since
it executes the tool found on `PATH`. Targets run in alias order. For each one,
the guard reads available space on the target's filesystem and skips it when
that is at or above `keep_free_bytes` (default 20 GiB), so a prune that frees
enough space stops later targets on the same filesystem. A target is also
skipped when its root is missing, a symlink or not owned by the effective
user, when free space cannot be read, when a process is positively observed
holding the root, or when the tool is not installed. Unknown open-handle
evidence does not block a native prune; it must still block any whole-entry
removal. A root with any entry the check does not know, such as a parent of the
store or a layout from a newer tool, is skipped as `root_not_a_store`; the tool
never runs on it. The age threshold does not apply, because reachability, not age,
decides what a native prune removes.

Each prune is journaled in `<node config dir>/housekeeping/journal`, created
private when absent. The pending marker is written before the tool runs and
settled with the measured growth in available space afterwards. Other writers
on the same filesystem can make that figure larger or smaller than what the
tool removed. A failed or timed-out prune (ten minutes) keeps the pending hold
and stops the run, so later runs refuse until an operator has inspected it.
Skips appear in the command's JSON output but are not journaled, so repeated
runs do not consume journal capacity. `housekeeping status --latest-receipt`
and the doctor summary show the latest settled prune. The output never carries
root paths, commands or tool output.

There is no timer, install hook or platform trigger yet. Run it manually.

## Input contract

The versioned metadata input is limited to 1 MiB and 256 targets. Unknown fields,
invalid versions, duplicate target aliases, invalid states and out-of-range age
policy fail with a generic error. Target aliases are bounded ASCII identifiers;
the format intentionally has no path, command, user or remote identity fields.
Use nonidentifying aliases, not private infrastructure or customer identifiers.

This is a synthetic example, not a captured inventory. A real supplied
observation must use its own timestamps and filesystem-specific free space:

```json
{
  "version": 1,
  "targets": [{
    "id": "cache-a",
    "kind": "go_build_cache",
    "minimum_age_hours": 168,
    "keep_free_bytes": 21474836480,
    "observation": {
      "observed_at": "2030-01-02T12:00:00Z",
      "newest_entry_at": "2029-12-01T00:00:00Z",
      "estimated_bytes": 4096,
      "available_bytes": 1073741824,
      "open_handles": "no",
      "in_use": "no"
    }
  }]
}
```

Kinds are `go_build_cache`, `pnpm_store`, `npm_cache`, `uv_cache`,
`gradle_cache`, `docker_builder_cache`, `scratch` and `worktree`. Explicit
`model_cache`, `module_store`, `data_directory` and `container_images` entries
are always skipped as protected. An alias or kind declaration never proves
that an actual path belongs to that category.

States are `yes`, `no` or `unknown`; omitted states are unknown. Worktrees
additionally require `worktree_clean: yes` and `fully_pushed: yes`. These are
input assertions, not results of native verification. A later inventory adapter
must check all refs and remote reachability under its own safe Git contract;
`git status --short` alone cannot prove fully pushed work. Explicit-root
inspection can rule out some unsafe cases, but never asserts `fully_pushed: yes`.

## Guard and receipt

Policy defaults are seven days minimum age and 20 GiB keep-free per target.
Zero policy values select those defaults; explicit age is one hour through
365 days. Unknown available bytes do not mean zero. A known zero does mean disk
pressure. A target becomes a candidate only below its keep-free threshold,
with a fresh observation no more than five minutes old, no open handles or
in-use state, sufficient age and affirmative clean/pushed assertions for a
worktree. Future observation timestamps and missing/future entry times skip.
When aged file counts are supplied for caches or scratch, a positive aged count
passes the age check; worktrees and metadata without aged counts use the newest
entry time. A directory mtime alone never proves that its files are old.
For every kind except worktree, one old-enough file is enough to make the
whole target a candidate, while the candidate byte estimate counts only the
aged files' bytes. The decision is about the target, not about which files a
cleaner may remove; newer files in the same target are not cleared by it.

Every receipt says `mode: dry_run`, `deletion_enabled: false` and
`freed_bytes: 0`. Stdin receipts have `source: supplied_metadata_only`;
explicit-root receipts have `source: explicit_root_metadata_only`; declared node
policy receipts have `source: node_policy_roots_metadata_only`. Each target has its policy,
estimated logical bytes, available filesystem bytes when known, and one stable
decision/reason. Candidate rows say
`native_revalidation_required`. Order is deterministic by alias; input is not
mutated. Estimated candidate bytes are a checked sum of supplied values, not
guaranteed physical reclaimable space: overlapping observations, hard links and
filesystem allocation can invalidate that estimate. No plan is a deletion
permit, authenticated receipt or durable proof. Do not feed it to a shell.

## Remaining integration

The existing `pruneUnreferenced` in `cmd/module_update.go` remains the separate
module-cache authority; this evaluator never calls its destructive prune path.
`status.DiskMetricsOnly` owns existing root-filesystem telemetry. Explicit-root
plan measures the selected filesystem, but does not establish ownership, mount
boundaries, live open-handle and in-use checks, remote worktree reachability or
revalidation at execution time.

Native exclusion and pruning, scheduled execution, measured free-space recovery,
and authorized platform operations remain unfinished #1895 scope. The advisory
plan and read-only status views do not establish cleanup authority.

The private-journal
`housekeeping status --latest-receipt` option
validates each observed receipt and includes the most recently settled one.
Status reads the canonical node journal by default. `--journal-dir ABSOLUTE_DIR`
selects an existing private journal for inspection instead.
`--receipts` instead includes every validated settled record, ordered by
settlement time within the 256-record journal bound. The two options are
mutually exclusive.
The default status stays metadata-only. Optional receipt records are observations
from a bounded scan, not an atomic latest-run claim or proof of reclaimed disk
allocation. Its validated count is separate from the initial metadata count
because writers can change the directory between scans. An invalid receipt
makes the opt-in read fail without exposing its
contents; no journal entry is changed.

## Durable cleanup journal checkpoint

### Read-only journal status

`citadel housekeeping status` observes the canonical node journal on Linux or
macOS. An absent journal reports `state: absent` without creating it.
`--journal-dir /absolute/private/journal` selects a different existing private
journal. Neither mode creates a lock file or journal entry. Status reports an
interrupted marker, capacity exhaustion, bounded entry counts and unknown-entry
counts. Receipt-shaped private regular files are counted as **unverified**;
their contents are not opened or parsed. No path, entry name, receipt content or
console output is emitted. Special entries and links are never opened or followed.

The root must be owned by the effective user at mode 0700; a selected root
symlink is refused. Other platforms refuse. The directory enumeration is bounded,
and a truncated inventory reports a lower-bound entry count, not an exact total.
Pending evidence is checked independently of that listing and takes precedence
over capacity. Even a corrupt, partial or non-file `pending.json` retains the
unsettled classification. Unknown entries remain in place and count toward
capacity. Status neither removes history nor recovers an interrupted run.

This is a non-atomic metadata observation, not a validated receipt history,
cleanup admission or evidence that work/handles have settled. Concurrent writers
can change it immediately. `cleanup_enabled` remains false. The fixed plan/status
startup exceptions stay after run-profile admission; `run`, neighboring commands
and the bare group receive no exception. Native pruning, scheduling and worktree
exclusion remain unfinished; validated receipt display is opt-in.

`BeginCleanup` is an internal, unwired filesystem journal for a future cleanup
executor. It has no CLI, timer, native cache discovery or deletion caller.
This checkpoint does **not** complete
#1895 or prevent disk exhaustion by itself.

The caller supplies an already opened, exclusively owned private journal root.
Linux and macOS require that directory to belong to the effective user with
mode 0700. A nonblocking process lock serializes the whole journal; lock files
must be private, regular, owner-held, singly linked and not symlinks. Other
platforms refuse before writing. The directory and entries must remain under
the caller's exclusive control; these checks are not coordination with an
external writer or a hostile same-user process.

`journalCapacity` bounds admission before writing a pending record. At most 256
terminal receipts can be created by this writer in one journal root. Every
existing entry other than the verified lock consumes a slot, including unknown
or special entries; names are read in a bounded batch without opening their
contents or following links. The last available slot is reserved under the
process lock. A full root refuses with `housekeeping_journal_capacity_reached`
without creating a pending marker, pruning history or removing any entry.
An existing unsettled marker still reports its hold before the capacity check.
This bounds growth by this API, not arbitrary external writers or filesystem
allocation. It is not automatic retention rotation: a future scheduled caller
must surface exhaustion and provide separately reviewed operator maintenance,
rather than hiding it or automatically discarding receipts. No such maintenance
or scheduler is implemented here.

Pending records omit the zero settlement timestamp; completed receipts include
it. Unsupported platforms return `housekeeping_journal_platform_unsupported`
before creating even the lock file. Linux and macOS mode checks intentionally
refuse a lock whose owner bits were stripped by an unusual process umask. A
future installer must use an appropriate private-file creation mask and report
that refusal for operator inspection, not auto-repair or loosen the modes.
Do not remove an unsettled marker to recover from a mode or capacity refusal.
Native macOS directory-sync and lock execution acceptance is still outstanding;
cross-compilation alone does not prove it.

Before returning, the journal creates `pending.json` exclusively, writes a
bounded alias-only record, fsyncs it, and fsyncs the root. Partial, corrupt or
old markers are never overwritten, adopted or expired. The marker survives
`Close` and process death. A new process cannot use the absence of an active
flock as proof that detached children have stopped using a target.

The original trusted executor may call `Settle` only after all work and handles
are settled and producers can safely be readmitted. It first persists and
fsyncs a unique terminal receipt, then removes the pending marker and fsyncs
the directory. The process lock remains held until `Close`. Uncertain child
completion, cancellation and errors must use `Close` without settlement, leaving
the hold in place. A settlement I/O error never reports success; a terminal
receipt may already exist, and recovery must reconcile it rather than retrying
destructive work. There is intentionally no automatic recovery or receipt
garbage collector in this checkpoint.

The unwired `Skip` path settles a run only before destructive work starts. It
records one allowlisted reason code with `outcome: skipped` and `freed_bytes: 0`.
The strict receipt reader rejects arbitrary reasons, missing reasons and
skipped records that claim reclaimed bytes. A skip is visible through the
explicit receipt and validated status readers. An uncertain cleanup failure
must retain the pending hold; it cannot be recast as a skip. No CLI, timer or
platform caller uses this path.

Neither the journal lock nor a pending receipt establishes native ownership,
exclusive producer admission, open-handle absence, filesystem boundaries, Git
safety or cleanup permission. A plan receipt cannot call `Settle` or `Skip`. No supplied
JSON or platform input is connected to either journal API. The journal accepts
only known target kinds and bounded aliases, not paths or commands; protected
model/module/data/image categories are refused. `freed_bytes` is a future
executor's measured allocation result, never the plan's logical-byte estimate.

Remaining implementation includes independently reviewed native exclusion and
pruning adapters, filesystem-specific free-space recovery, clean/fully-pushed
and merged-or-gone worktree checks, a run command, build-role admission,
installation and scheduling. Unsupported or unknown safety evidence must retain
the target. Until those callers exist, housekeeping is not enabled by default
on any node and no disk space is reclaimed.

## Read-only tree metadata inspector

`InspectTree` is a separate internal, read-only helper used by explicit-root
and declared-policy plans. There is no production cleanup caller for it. Its
caller must explicitly open an `os.Root` and
provide a context, entry limit (1 through 1,000,000) and depth limit (1 through
64). The caller owns and closes that root. The helper opens directories only,
reads entries in batches of 64 and uses metadata without opening regular file
contents. Entry count excludes the root; a depth of one permits direct child
directories but not their child directories. An empty root is valid.

The result contains entry/file counts, logical bytes for regular files only,
and the newest mtime including directories and the root. It retains no names
or paths in the result. A read error names the quoted root-relative path of the
failing entry and stage, never the caller's absolute root. Directory bytes are
excluded. Hard links may be counted more than
once, sparse files are logical sizes, timestamps are not verified activity
history, and a concurrent walk is not an atomic snapshot. The result is not an
estimate of physically reclaimable space or evidence of complete live state.

Observed symlinks and special entries, read failures, exceeded limits or
cancellation return a finite error and no partial result. Opened child
directories are checked against their observed identity. On Linux and macOS,
entries on a different filesystem device are refused, including nested mounted
directories or files seen during inspection. The selected root must match its
opened descriptor, and its path is rechecked after path-based observations.
These checks cannot guarantee no-follow or mount isolation: `os.Root` can cross
same-device bind
mounts, directory entries can change, and filesystem calls can block.
Cancellation is checked between operations, not a deadline on individual
system calls. Ownership, target category and safe root selection remain the
responsibility of a future reviewed cleanup caller. An explicit-root plan on
a live directory is metadata inspection, not cleanup acceptance.

Conversion through `TreeInventory.Observation` leaves target free space,
open handles, in-use state and Git state unknown. Its observation time is a
caller assertion. The existing planner therefore skips an unmodified converted
observation. Supplying free space alone still cannot clear the unknown handle
state. No metadata result authorizes deletion; the same exact command startup
boundary applies to both stdin and explicit-root plans. Native exclusion,
cleanup, timer and platform integration remain incomplete.

## Read-only worktree evidence

`InspectWorktree` checks an explicitly supplied absolute top-level Git
worktree during `plan --inspect-root` or a declared-policy plan. It refuses a
symlink root, a non-repository, and a child directory. The top level Git
reports is compared with the root's symlink-resolved path, so a worktree under
a symlinked parent is accepted. The Git subprocesses have a five-second
deadline, bounded output, no terminal prompts, no inherited environment, no
system or global Git config, no fsmonitor, and no optional index locks.
Repository-local config is still honored: `git status` can run the
repository's own clean and process filter drivers, in submodules too. Without
global config there is no `safe.directory` exemption, so Git's ownership check
limits this to repositories the invoking user owns. Errors and results contain
only fixed reason codes, never worktree paths or Git output.

The check treats tracked changes, untracked files, ignored files and submodule
changes as dirty. A commit reachable from this worktree's HEAD but absent from
all local remote-tracking refs is reported as `fully_pushed: no`; unrelated local
branches do not affect this evidence. Even with a clean status and no such commit,
`fully_pushed` remains `unknown`: local refs cannot prove that a remote still
has the commit or that all relevant branches are preserved. No result is a
deletion permit. The check neither contacts a remote nor inspects open handles,
ownership, age, producer activity or mount boundaries. It has no cleanup
caller; native worktree deletion remains unfinished.

## Read-only free-space measurement

`AvailableSpace` reads unprivileged available bytes from the filesystem that
contains an explicitly opened `os.Root` on Linux or macOS. Explicit-root and
declared-policy plans use it after tree inspection. It uses the open directory
descriptor, returns a generic error for read failure or overflow,
and does not expose mount names. Other platforms refuse. There is no default
target discovery, timer or cleanup caller. A future native adapter must
measure each actual target filesystem, establish root ownership and exclusions,
and remeasure at execution time. This reading alone cannot establish a cleanup
candidate or be substituted for open-handle and producer checks.

## Cooperative producer exclusion checkpoint

`AcquireProducerLease` and `AcquirePrunerLease` provide a per-alias shared and
exclusive advisory lock on Linux and macOS. They require an owner-private 0700
lock directory and a regular, owner-private 0600, single-link lock file. A
symlink, hard link, unsafe mode or busy lock is refused. Unsupported platforms
fail closed. Separate aliases do not block each other.

This is an unwired coordination primitive, not a cleanup permit. A future
trusted integration must bind each alias to one verified root, require every
producer to take a shared lease *before* opening that root, and keep the lease
until its children and open handles have settled. The pruner must hold its
exclusive lease across fresh ownership, mount, age, free-space, open-handle and
policy checks and through deletion and recovery. The journal's pending marker
and process lock remain separate requirements. A crashed wrapper can release
its advisory lock while a detached child still uses the root; recovery must
retain the pending hold until positive child and handle proof exists. Unmanaged
Go, package-manager and container-cache writers do not take this lock, so this
checkpoint does not make those shared stores eligible for pruning. No current
command, timer, status path or node job acquires either lease or deletes data.

A cooperating producer can call `ChildFile` and pass the returned descriptor
through `exec.Cmd.ExtraFiles`. It closes its copy after starting the child; the
child keeps the inherited descriptor open until its writers and descendants
finish. This keeps the shared lock held if the parent exits first. The method
refuses a pruner lease or a closed producer lease. It does not discover
detached children or prove that an uninstrumented child inherited the lock.

## Tests

`go test -race ./internal/housekeeping` exercises policy, unknown/unsafe input,
protected categories, freshness, per-target thresholds, worktree states and
bounded parsing with synthetic metadata. `go test -race ./cmd -run
'TestHousekeeping|TestNoSubcommandShadowsRootPersistentPreRun'` exercises stdin,
explicit-root metadata scans, sanitized errors, output failure and the narrow
offline startup boundary.
Owned temporary-directory tests cover bounded metadata walking, batch and
depth boundaries, empty roots, timestamps, symlinks, special entries, closed
roots and cancellation. They do not inspect live caches or prove cleanup safe.
Journal tests additionally cover exclusive admission, persisted interrupted-run
holds across new root handles, corrupt/partial records, private-file checks,
terminal receipt ordering, non-reused run IDs and failed settlement retention.
Capacity tests cover the last slot, repeated full-root refusal without pending
creation, preserved arbitrary prior receipts, interrupted-run precedence and
special entries counted without opening them. A platform fallback test asserts
the explicit unsupported error and no writes; it must run natively on that OS
to establish runtime acceptance.
They use only owned temporary fixtures, not native cache or worktree roots.
