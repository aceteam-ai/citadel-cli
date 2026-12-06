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

The toolchain table owns the setup argv, the test command template and the
target selection rule. A profile can name a row and nothing else about commands.
`.git`, `.gitmodules`, `.gitattributes` and `.lane` are always protected.

## How a run is assembled

1. Refusals first, before anything is created: platform, root, profile, registry
   (`gateway_wire_unsupported` for anything but `supported`), approval mode,
   task, egress lock for a private repo, identity check, harness executable.
2. A per-run directory (home, harness config dir, tmp, checkout) is created and
   is removed on every exit path. A config dir is never reused.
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
(kind, repository-relative path, line; never matched text).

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
behind (#2246); SIGINT, SIGTERM and SIGHUP are handled; template-bound harness
configs and approval-mode rows are refused until they exist (#2244).

## Seams for later slices

- Sealed key store and loopback forwarder (#2207): `lanerun.Gateway`. Until it
  exists the production gateway reports the credential as unavailable.
- Egress lock (#2208): `lanerun.EgressLock`, told the harness uid. A profile with
  `private_repo: true` refuses without a proven lock for that uid.
- Identity separation (#2207): `lanerun.IdentityCheck`. A private repository
  profile refuses while no check is wired, because the harness would otherwise
  run as the runner's user.
- Validation and scoring (`citadel lane task validate`, `citadel lane score`) consume the toolchain table; see [lane-score.md](lane-score.md).
