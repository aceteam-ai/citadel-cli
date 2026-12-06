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
      offline: true               # recorded in the digest; consumed by #2206 (scoring) and #2208 (egress lock), not by lane run itself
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
6. The wall cap, log cap and worktree cap are supervised; everything below the
   harness is killed when the run ends, including setsid and orphaned
   descendants.
7. The patch is computed from the runner's own repository, then the output gate
   runs over added lines and REPORT.md, then the outcome is classified: runner
   exit and timers first, registry signals second, gateway receipts third, then
   the gate, then the content.

## Outbox

`<outbox>/<run id>/` holds `patch.diff`, `patch.sha256`, `REPORT.md` (when the
harness wrote one), `run.json` and, for any run that is not publishable, an
`UNPUBLISHABLE` marker. `run.json` carries the profile digest, the run id, the
outcome and class, a host class (never a host name), counts and gate findings
(kind, repository-relative path, line; never matched text).

## Known limits

- The harness runs as the runner's own user until the identity separation of
  #2207 exists, so it can reach the node's own files. Containment of descendants
  is by process tree, not by cgroup, and memory and process-count caps are not
  part of the schema until they can be enforced.
- A gate-refused outbox keeps the offending patch and report for audit by design.
- No harness transcript is kept (the outbox carries a patch and a report), and
  there is no sweep of run directories left behind by a SIGKILLed runner.
- Template-bound harness configs (no renderer yet) and approval-mode rows (added
  with the first live verification) are refused.

## Seams for later slices

- Sealed key store and loopback forwarder (#2207): `lanerun.Gateway`. Until it
  exists the production gateway reports the credential as unavailable.
- Egress lock (#2208): `lanerun.EgressLock`. A profile with `private_repo: true`
  refuses without a proven lock.
- Identity separation (#2207): `lanerun.IdentityCheck`.
- Validation and scoring (#2206) consume the toolchain table.
