# Release signing

Citadel's self-update installs a binary only when the release's
`checksums.txt` carries a valid signature from a release-signing key compiled
into the running binary. This document describes the signature format, how
the release flow produces it, how the updater checks it, and how keys rotate.

## What is signed

Every published release contains these assets before it becomes immutable:

- the platform archives (`citadel_<tag>_<os>_<arch>.tar.gz` / `.zip`);
- the optional Windows setup executables for both supported architectures;
- `checksums.txt`: `sha256sum` output, one `<64 hex>  <asset name>` line per
  archive and setup executable;
- `checksums.txt.sig`: a detached signature over the **exact bytes** of
  `checksums.txt`.

In the primary flow, CI creates the unsigned draft with archives, setup
executables and checksums;
the operator attaches the signature before publication. The emergency legacy
flow supplies all three asset kinds in its single release-create operation.

`checksums.txt.sig` is a single-line JSON object:

```json
{"v":1,"key_id":"acc280898c1b8791","sig":"<standard base64 of the 64-byte signature>"}
```

| Field | Meaning |
|-------|---------|
| `v` | Format version. Only `1` is accepted. |
| `key_id` | First 16 hex characters of SHA-256 over the raw 32-byte Ed25519 public key. It selects a key; it confers no trust by itself. |
| `sig` | Pure Ed25519 (RFC 8032, no pre-hash, no context) signature over the `checksums.txt` bytes. |

Unknown fields, other versions, a signature that is not exactly 64 bytes, and
trailing data are all rejected. `internal/releasesig` owns the format; both
the signer (`scripts/releasesign`) and the updater use it, so there is a
single implementation of every derivation.

Because the signature is over the raw file, it can also be checked with
OpenSSL 3 by extracting `sig` (base64-decoded) into a file and running
`openssl pkeyutl -verify -pubin -inkey <public key PEM> -rawin -in checksums.txt -sigfile <sig file>`.

## Binding to the release tag

The signature alone does not say which release a `checksums.txt` belongs to.
`releasesig.ParseChecksums` therefore requires every entry to name an asset
of exactly the tag being installed (`citadel_<tag>_...`), and the updater
looks up this platform's archive by exact filename. A validly signed
`checksums.txt` from one release cannot be presented for another: its entries
name a different tag. Tags must also match `v<major>.<minor>.<patch>` with an
optional pre-release suffix before they are used in any URL.

## Release flow

The primary path cuts a release branch, merges a reviewed `VERSION` bump PR
into it, then CI, then local signing. No release key is stored in GitHub or
given to the CI workflow.

### Release branches

Every release lives on its own branch, `release/vX.Y.Z`, derived from the tag
by `release_draft.release_branch`. A release spans hours (draft build, Windows
stage, canary, Apple stage, publication), so no stage reads `main`: main keeps
moving and cannot make an in-flight draft unsignable.

The canary is `scripts/release-canary.sh vX.Y.Z <ssh-target>` (#2751): it
installs the draft's checksum-verified linux binary on a test node with a
timestamped backup, restarts the one active worker unit (refusing when it
cannot tell which) and prints PASS or FAIL for version, consuming, loopback or
mesh listeners, a post-quantum peer handshake and new worker log errors. The
report holds counts and fixed words only, so it can go into the bump PR.
`--rollback <ssh-target>` restores the backup. `release_canary.evaluate` owns
the verdicts; `scripts/test_release_canary.py` pins them on recorded fixtures.

0. **Cut.** From any checkout:

   ```bash
   scripts/release.sh --cut X.Y.Z
   ```

   The command fetches fresh `origin/main` and requires the exact commit to
   have green required checks (the same gate the signer uses). It refuses if
   `release/vX.Y.Z`, its bump branch, the tag or any release of that name
   already exists, or if the version is below the remote version floor. Only
   then does it push `release/vX.Y.Z` at that commit (create-only) and open a
   `VERSION`-only bump PR whose base is that branch. Land any release fix on
   `release/vX.Y.Z` (by cherry-pick through a PR) **before** merging the bump
   PR; the bump merge is the release trigger and must be the branch's last
   commit.

   **Required ruleset (admin setting, refused without it).** A ruleset on
   `refs/heads/release/**` must restrict creation (bypass: admins only),
   restrict deletion, block force pushes, require a pull request with at least
   one approving review (as on main: the branch is the code the offline-key
   signer runs), and require the `Build + Test` status check. `release-bump/**` is deliberately outside
   that pattern. A release branch is the trust anchor of its release (each
   stage runs that branch's own scripts), so `require_release_ruleset` reads
   `GET repos/<repo>/rules/branches/release/vX.Y.Z` and refuses unless
   `creation`, `deletion`, `non_fast_forward`, `pull_request` and
   `required_status_checks` (including `Build + Test`) are all present and a
   `pull_request` rule requires at least one approving review. It runs in the
   cut, the CI draft and every signing stage. Because those run the branch's
   own code, the rule-type and `Build + Test` checks are repeated by a step in
   `release-draft.yml`, which loads from the default branch and so cannot be
   changed by the branch. The ruleset itself is the control; the script checks
   are tripwires against misconfiguration.

   A cut is not re-runnable once its first push has happened. If a later step
   fails (the bump-branch push or the PR creation), the rerun refuses because
   the branch exists. Inspect the remote and finish by hand: open the
   `VERSION`-only bump PR into `release/vX.Y.Z`, or delete the new branch(es)
   (an admin action) and cut again.

   Main never carries the bump. Main's `VERSION` file is informational and may
   lag the latest release; the version floor comes from existing remote tags,
   not that file.

   Every later stage refuses unless its checkout is clean and equals the
   freshly fetched `origin/release/vX.Y.Z` (`clean_release_branch`). Each stage
   therefore runs the release scripts of that branch, so receipt and asset
   formats always match the draft.

1. After the push CI of `release/**` completes successfully,
   `release-draft.yml` checks its same-repository/push identity, with
   `head_branch` equal to the release branch derived from the version in the
   commit. The helper requires a clean checkout at fresh
   `origin/release/vX.Y.Z`, a real increasing version change in that exact
   commit, exactly one same-repository merged PR for it whose base is that
   release branch (a bump merged into main is refused), and green exact-commit
   checks. A push without a version change (including the branch creation
   itself) drafts nothing. The release source is bound through the triggering
   CI run (`ci_identity`). The drafting run itself is a `workflow_run` run, which
   GitHub attributes to the default branch, so `draft_run_identity` requires its
   path, event and repository, `head_branch` equal to `main`, and a `head_sha`
   that is the fresh `origin/main` tip or one of its ancestors (the commit whose
   `release-draft.yml` ran). Signing repeats that check and also requires the run
   to have completed successfully.
2. CI builds all six archives, including the Windows launcher, plus two optional
   Windows setup executables. It includes every asset in
   `checksums.txt`. Go uses GOMAXPROCS=4 and package parallelism 4, with a hard
   four-CPU container cap. It deliberately does not use `-trimpath`: Go would
   omit the linker flags required by the updater's non-executing version parser.
   CI verifies archive consistency and each CLI's recorded main package, exact
   version stamp and OS/architecture using that same parser. Each setup
   executable is bound to the successful CI build by its digest in the CI
   receipt; the release verifier does not unpack its embedded binary. The
   amd64 setup also carries the desktop app, which the draft job does not build:
   `fetch_desktop_app` downloads the `citadel-desktop-windows-amd64` artifact by
   ID from the same CI run the receipt names, and refuses unless the artifact's
   run, commit and branch match, its digest matches the one recorded at upload,
   and it holds exactly one unsigned amd64 executable. CI
   rechecks the fresh release branch and the gates, and creates an unsigned **draft** release whose tag name is
   the version and whose `target_commitish` is the exact source commit. CI
   pushes no tag (see "Where tags are created"). It never signs, publishes or
   updates Homebrew.
3. CI prints a `CITADEL_DRAFT_RECEIPT` in its Actions log binding the tag,
   source commit, merged PR, CI run, manifest SHA-256 and the unsigned desktop
   app's SHA-256 (`desktop_app_sha256`). The draft body holds
   a copy, but the signer requires equality with the successful workflow log.
   This prevents replacement of both the archives and unsigned manifest from
   being mistaken for the original CI output. Missing/deleted logs fail closed.
   `scripts/release.sh --draft-status` is read-only: it lists each draft with
   its stage (`unsigned`, `stage_a_done` or `signed`, from uploaded asset names)
   and age, and exits 2 when an `unsigned` draft is two hours old or its age
   cannot be read (`release_draft.draft_status`). The release operator's loop
   runs it and alerts on exit 2; it runs on the release side so the alert still
   fires when the Mac is down.
4. Complete the separate Apple-only Stage A and the Windows stage described
   below. On the operator's offline-key release machine, with a clean
   checkout of fresh `origin/release/vX.Y.Z` and authenticated GitHub CLI, use the receipt digests
   received directly from those stage operators:

   ```bash
   export CITADEL_APPLE_STAGE_A_SHA256='paste-stage-a-sha256-here'
   export CITADEL_WINDOWS_STAGE_SHA256='paste-windows-stage-sha256-here'
   scripts/release.sh --sign-draft vX.Y.Z
   ```

   The command checks workflow/source/PR provenance, that the draft targets
   exactly the receipt commit, that the tag does not exist yet, and all
   exact-source gates, downloads assets by immutable ID with byte/time
   limits, verifies the pinned Stage A receipt against the CI log digest, and verifies every
   archive against the updater's tag-bound parser. Only then does it load the
   local key and sign. It self-verifies the signature, re-reads the draft to
   reject changes, replaces the manifest and uploads the signature, checks the
   upload, and leaves a signed draft. After inspecting the draft, run
   `scripts/release.sh --publish-draft vX.Y.Z` with both receipt digests still
   set. Publication re-verifies the existing signature and source, publishes by
   the original release ID, checks the created tag and updates the package tap.

The draft follows two separate-machine stages before explicit publication.
On macOS, run `scripts/notarize-draft.sh vX.Y.Z --apple-only` to verify the
unsigned CI receipt, transform only the two Darwin archives and upload a
Stage A receipt. That machine never needs the offline Ed25519 key. Transfer the
printed receipt digest through a trusted operator channel, then set
`CITADEL_APPLE_STAGE_A_SHA256` to that digest on the separate release machine
and run `scripts/release.sh --sign-draft vX.Y.Z`. Stage B verifies the pinned
receipt and all assets, regenerates and signs the checksum manifest, verifies
the result and leaves a draft. After inspection, the separate
`scripts/release.sh --publish-draft vX.Y.Z` verifies and publishes it.
See [macOS maintainer notarization](macos-notarization.md) for
keychain setup, Gatekeeper behavior and partial-draft recovery.

A Windows stage runs between the Apple stage and manifest signing (the two
platform stages may run in either order): `scripts/sign-windows-draft.sh vX.Y.Z
--windows-only` Authenticode-signs every Windows executable in the draft and
uploads a Windows receipt. Manifest signing then also requires
`CITADEL_WINDOWS_STAGE_SHA256`, the digest that stage printed, and refuses a
draft whose Windows receipt is missing or does not match the Windows assets.
The full order is CI draft, Apple stage, Windows stage, `--sign-draft`,
`--publish-draft`. See [Windows code signing](windows-code-signing.md).

### Engine image smoke step

Before the `VERSION` bump PR merges, the release operator runs
`scripts/smoke-llamacpp-image.sh --model <small.gguf>` (and once more with
`--variant cpu`) against the llama.cpp image pinned in the embedded compose
files, using a small local GGUF. It does not run in CI because it needs a model
file and a container runtime. A failure blocks the release until the pin is
fixed or bumped. The pin, its tests and the bump procedure are in
[llama.cpp engine image pin](llamacpp-image-pin.md).

### Enrollment smoke step

A release whose changes touch any of these categories needs a clean-box
enrollment smoke run of the release binary before it is published:

- enrollment or device linking (`citadel init`, `citadel enroll`, the device
  link and its rollback);
- authentication (device authorization, tokens, saved credentials);
- service units (systemd, launchd or Windows service install, rematerialization,
  the worker's start path).

Run `scripts/smoke-enroll.sh --host <proxmox-host> --ct <ctid> --binary <vX.Y.Z|path>`
against a container created for that run. The script pushes the binary, runs
`citadel init --new-device --verbose` under `systemd-run`, prints the device code
(pass `--notify-cmd` to be told when one is waiting, since a code expires after
about 10 minutes), and after approval reports PASS or FAIL for each assertion:
init exited 0, the init log has no device link warning, the worker unit is
active with no restarts after the settle time, its journal has no
`read-only file system` lines, and `citadel status` shows the worker running and
publishing. It refuses a container whose hostname is listed in the operator's
known-nodes file (`--known-nodes`, default `~/.config/citadel/smoke-known-nodes`,
which must exist) or that already holds citadel state. It ends by printing the
network node id: delete that node from the platform and destroy the container.
A FAIL blocks the release. The checks themselves are covered by
`scripts/test-smoke-enroll.sh`, which runs without a container.

### Where tags are created

The repository's `protect-release-tags` ruleset covers `refs/tags/v*`
(creation, update, deletion, non-fast-forward) and lets only the admin
repository role bypass it. The drafting workflow runs as github-actions[bot],
so it cannot push a tag. The ruleset stays strict, so CI creates only the
draft: GitHub allows a draft release for a tag that does not exist yet and
creates the lightweight tag at `target_commitish` on publication. The admin's
`--publish-draft` operation is therefore the single place a release tag is
created. Before publishing, sign mode requires the draft target to equal the
receipt commit, the checkout to equal both that commit and fresh origin/release/vX.Y.Z
(a commit landed after the draft is refused; cut a new release), and no
remote tag of that name to exist, checked again immediately before the publish
call. After publishing it requires the new tag to be a lightweight ref at
exactly the receipt commit.

Drafts are not installable. Publication happens only after the signature is
present, before GitHub freezes the release assets. The compiled updater key set
and tag binding are unchanged. Existing local gentle-mode limits also apply to
the sign-draft command.

The earlier all-local flow remains available as operator-only emergency
recovery through `scripts/release.sh --legacy`, followed by its existing engine
options. Bare invocations refuse instead of accidentally cutting a release:

1. `hook_preflight` runs on legacy-engine invocations, including `--dry-run` and a
   resumed release, before anything is tagged. It loads the signing key and
   requires its public key to be in the compiled trusted set. A missing,
   unreadable, malformed or untrusted key fails the release. It prints only
   the key id.
2. `hook_build` writes `checksums.txt`, then runs
   `go run ./scripts/releasesign sign`, which refuses to sign a file that does
   not bind to the release tag and self-verifies the result against the
   compiled trusted set.
3. `hook_pre_publish` runs immediately before `gh release create` and refuses
   to publish unless `checksums.txt.sig` exists and verifies. A release
   published without its signature could never be fixed (see "Immutable
   releases" below).

The legacy `release.sh` at the repository root cannot sign and refuses to
run.

The key path is `CITADEL_RELEASE_SIGNING_KEY`, defaulting to
`$HOME/.config/citadel-release/release-signing-ed25519.pem` (PKCS#8 PEM,
mode 0600). The private key lives only on the offline release machine and its
owner-controlled backup.

### Refusals and recovery

- A bump whose CI was cancelled, is red, or is no longer the head of its
  release branch is not drafted. Do not bypass a gate. Rerun failed CI if
  appropriate. A draft is never overwritten: to rebuild, delete the draft
  explicitly and cut the next version, since the bump must be the branch's last
  commit and VERSION only increases. Main is not involved.
- A release commit that changes anything but `VERSION` is refused at draft and
  signing time (the diff against its parent), not only at cut time.
- A branch without the required ruleset is refused by the cut, the draft and
  every signing stage.
- A stage run from main, from another release's branch, from a checkout that
  differs from fresh `origin/release/vX.Y.Z`, or against a CI run whose
  `head_branch` is not that branch, is refused.
- Any existing remote tag of the version name (at any commit), an existing
  release (including a partial draft), unknown check provider, or incomplete
  forge pagination refuses the CI draft. CI never pushes or overwrites a tag or
  assets. Inspect and reconcile an uncertain creation/upload manually; no write
  is automatically retried.
- Sign mode refuses a draft whose target differs from the receipt commit, and
  refuses if the tag already exists before publication (for example, created by
  someone else in between). Inspect the tag and release; do not delete or move
  a tag to make it pass. If the tag exists at another commit after publication,
  the command stops before the Homebrew step with an inspect-state error. A
  published retry is accepted only when the tag is at exactly the receipt
  commit, and then finishes only the tap.
- Local signing refuses a changed/foreign/published-unsigned draft, mismatched
  CI receipt, incomplete assets, changed bytes or an unverifiable signature.
  Do not replace a failed archive or manifest by hand: fix source and rebuild
  through a reviewed bump instead.
- If publication succeeded but Homebrew failed, rerun `--publish-draft`. It
  accepts an already-published signed release only after the same provenance,
  manifest and signature checks, then finishes the tap without signing,
  uploading or publishing again. A signature uploaded before a failed publish
  is likewise verified and reused, never replaced.
- Download limits are 512 MiB per archive and 64 KiB per checksum/signature or
  Stage A receipt asset, with a 300-second per-asset timeout. Stage B streams
  only the bounded fixed Darwin binary member for receipt verification; Stage A
  extracts that member into a private temporary directory, never archive paths.
- The final re-read is not a transaction against a compromised GitHub writer.
  Publication uses the original release ID, and nodes still refuse any archive
  or manifest that no longer matches the trusted signature. Compromise of CI,
  reviewed source or the offline signing host is outside this proof.

## Version preparation helpers

`scripts/release_version.py` prepares local version edits and reads candidate
release snapshots. It does not authorize, build, sign, tag, upload or publish.
The draft workflow calls the planner after the CI and merged-PR gates. The
emergency all-local engine still derives its version from Git tags.

`VERSION` contains one canonical stable version and a final LF. Its initial
addition is a baseline, not a release candidate. On a feature branch, prepare
a version-only edit with one of:

```bash
python3 scripts/release_version.py bump minor
python3 scripts/release_version.py bump patch
python3 scripts/release_version.py bump 3.0.0
```

`scripts/release.sh --cut` calls the same bumper in a temporary worktree.
The bumper changes only `VERSION`, refuses main/production/detached branches,
refuses nonregular files, downgrades and uncommitted version edits, and checks
for a concurrent edit before replacement. It does not create a branch, commit,
tag or PR. Commit the edit through the normal hooks and reviewed-PR process.

The read-only planner accepts complete before/after commit IDs:

```bash
python3 scripts/release_version.py plan --before <BEFORE_COMMIT> --after <AFTER_COMMIT>
```

It reads the immutable Git blobs, never an uncommitted worktree version.
Both revisions must be commits and the before revision must be an ancestor of
after. A missing baseline, initial baseline or unchanged version returns a
non-candidate. Deletion, malformed versions, a downgrade or an existing target
tag naming a different commit is refused. An existing tag is accepted for a
retry only when it peels to exactly the after commit. Blob size and regular-file
mode are checked before reading version contents.

A `candidate: true` result is **not release authorization**. The CI caller must
separately prove the reviewed merged bump PR, its approved release-branch snapshot and
all existing exact-head release gates, and fetch complete history and tags
before planning. A locally absent tag is not proof that no remote tag exists.
Archive consistency is a separate check
with `releasesign verify-assets`; it does not establish source/CI provenance or
signature trust. The updater's compiled-key and exact-tag verification is
unchanged.

Both CI and the local signer compare against remote version tags, not just
VERSION. After an emergency legacy release, prepare a bump above that remote
floor. A signed older-release retry is refused too, so it cannot roll back the
Homebrew tap. Publication uses GitHub's semver-based latest selection instead
of forcing an older release to become latest. The write-scoped CI job pins
action revisions and does not restore a build/module cache.

Never re-run the source CI or drafting workflow after a successful draft
receipt. This first version requires the successful original runs and their
latest logs/checks; a later failed attempt deliberately invalidates signing.
If a run was accidentally re-run, or the release branch moved before drafting,
leave that draft untouched and cut a new release above the remote floor. Do not edit the receipt, overwrite assets or weaken the green-check
gate to recover. A retry of the local sign-draft command is different: after
manual reconciliation it can reuse a verified uploaded signature or finish
the tap update, without re-running CI, re-signing or replacing assets.

The signer checks the asset snapshot again immediately before publication.
GitHub does not offer an atomic asset-set precondition on the release PATCH,
so a concurrent trusted release writer can still cause an availability failure
in that final interval. Immutable publication plus the updater's signature and
archive checks prevent altered bytes from being installed; they cannot ensure
that every raced release remains usable. Do not edit a draft being signed.

## Updater verification

`update.Client.DownloadAndVerify` is the single download path for the
periodic auto-updater, `citadel update install`, and the `AGENT_UPDATE`
handler. Before fetching the archive it:

1. fetches `checksums.txt` and `checksums.txt.sig` (both size-bounded);
2. verifies the signature against the compiled trusted keys
   (`releasesig.Verify`);
3. parses and tag-binds the signed checksums;
4. only then downloads the archive and compares its SHA-256.

Any failure is fatal: `update.ErrUnsignedRelease` when no signature is
published, `update.ErrReleaseSignature` for anything else. A validly signed
release that lists no archive for this platform fails with
`update.ErrPlatformNotPublished`. The archive download is capped at
`update.MaxArchiveSize` (512 MiB), so an oversized response is abandoned
before it can fill the disk. Nothing is extracted or installed on any of
these failures.

Retrying the same release cannot change any of these outcomes
(`update.IsTerminalReleaseError`), so an `AGENT_UPDATE` job that hits one is
a terminal failure on its first delivery. The periodic updater records
`signature_missing`, `signature_invalid` or `platform_not_published`
(`update.DownloadFailureResult`) rather than `download_failed`, and the
heartbeat `auto_update.last_result` reports the same code.

## Immutable releases

GitHub immutable releases were enabled on this repository on 2026-11-09.
Only releases created after that date are immutable: their assets cannot be
added, replaced or deleted. v2.212.0 and earlier remain mutable.

This matters in two ways:

- A release must carry its signature when it is published. Draft assets remain
  editable so CI can upload unsigned archives and the local operator can attach
  the signature before publication. No signature can be attached afterward.
- Nobody can delete `checksums.txt.sig` from an immutable release to block
  updates to it. On a mutable release, removing the signature would make
  every verifying node refuse that release. Since all signed releases are
  created after immutability was enabled, signed releases are immutable.

## Transition

Releases published before signing was introduced have no `checksums.txt.sig`.
A binary that contains this verifier refuses them, including as an explicit
`AGENT_UPDATE` target. Nodes running older binaries keep their old behaviour
until they install a signed release. Consequences:

- The first release containing the verifier must itself be produced by the
  signing release flow, so that the nodes which install it can also install
  the next one.
- After a node runs a verifying binary, it can move only to signed releases.
  The updater already refuses downgrades, so this removes no update path.

## Key rotation

The trusted set (`trustedKeys` in `internal/releasesig`) is a list so a
rotation never strands a node:

1. Generate the new key offline. Add its public key and key id to the trusted
   set. `TestCompiledKeyIDsMatchKeyBytes` checks every entry's id against its
   bytes.
2. Publish that release signed with the **old** key. Nodes install it and now
   trust both keys.
3. Once the fleet runs a binary that trusts the new key, sign subsequent
   releases with the new key.
4. In a later release, signed by the new key, remove the old key from the
   trusted set.

A node that skipped step 2's release still trusts only the old key. It can
update only while some newer release is signed by a key it trusts, so keep
the overlap long enough for the fleet's update cadence. If a key is
compromised, remove it in a release signed by the other key as soon as one is
trusted fleet-wide.

The bootstrap installers (`scripts/install.sh`, root `install.sh`,
`packer/scripts/04-citadel.sh`, `install.ps1` and `scripts/citadel.ps1`)
carry their own copy of the trusted set, between the `# BEGIN RELEASE KEYS`
and `# END RELEASE KEYS` markers. Each selects the key named by the envelope's
`key_id` from that table and refuses any other id, so during an overlap they
accept a release signed by either key. Change every table in the same change
as `trustedKeys`, in steps 1 and 4 alike:
`TestBootstrapInstallerKeysMatchCompiledSet` and
`scripts/test_release_install_signature.py` fail until they match, and the
latter runs each installer against both overlapping keys, an unknown id,
malformed envelopes and the retired key. The macOS bootstrap additionally pins
the public Developer ID team and requires an accepted notarization check.
It requires OpenSSL with Ed25519 support to authenticate the manifest;
`openssl@3` supplies this on macOS. The tap update helper checks the same
signed manifest with the compiled verifier before changing formula hashes.

## Threat model

This protects against an attacker who can change release assets, release
metadata, or the bytes served on the download path, but who does not hold an
offline signing key. Such an attacker can deny updates; they cannot get a
node to install an archive whose digest is not in a `checksums.txt` signed by
a trusted key for that exact tag.

It does not protect against compromise of a trusted signing key, of the
machine that runs the release flow, or of the source tree before a release is
built. Downgrade refusal is a separate check in the install transaction
(`update.ApplyRelease`), which refuses a release older than the installed one
on every path. The CLI shell installers on Linux and macOS, the root-run node
installer, the Packer provisioner and both PowerShell entry points authenticate
the checksum manifest with the compiled release key before trusting an archive
hash. The macOS CLI installer also verifies the extracted binary's code
signature, notarization status, pinned Developer ID team and CLI identifier.
If Ed25519 verification is unavailable, installation stops before downloading
the archive. The Homebrew tap formula pins hashes per version, and its update
helper authenticates the signed manifest before changing those pins.
