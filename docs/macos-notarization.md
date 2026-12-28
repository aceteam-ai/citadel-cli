# macOS maintainer signing and notarization

This is a two-machine maintainer operation for an unsigned CI **draft** release.
CI builds the Darwin archives without a Developer ID identity or notary
credential. Stage A uses Apple credentials on macOS. Stage B signs the checksum
manifest on the separate release machine. The offline Ed25519 key never leaves
that release machine and must not be copied to the Mac. Both stages leave a
draft; publication remains a third, explicit human decision.

## One-time setup

1. Install a **Developer ID Application** certificate and private key in the
   dedicated `~/Library/Keychains/citadel-signing.keychain-db` keychain. When
   that keychain exists, the script requires exactly one valid matching identity
   there and does not search login. Until the dedicated keychain is installed,
   it uses the current login keychain with a fixed notice; this temporary
   fallback will be removed after native setup. Verify the identity locally with
   `security find-identity -v -p codesigning`.
2. Store notary credentials under the profile name `citadel-notary` with
   `xcrun notarytool store-credentials citadel-notary`. Stage A always looks
   the profile up through the default keychain search list, which holds the
   login keychain and, once set up, the dedicated signing keychain. So a
   profile saved before the dedicated keychain existed keeps working, and
   moving the signing identity never requires entering the notary credentials
   again. Use an App Store Connect API key (key file, key ID and issuer ID) or
   an Apple ID, team ID and app-specific password. Follow the tool's credential
   prompts or its documented flags. Keep the credentials out of this
   repository, CI, shell history and release assets. The same lookup is used
   for the preflight history query and for submissions; the script neither
   creates the profile nor reads its secret.

   `scripts/setup-macos-signing-keychain.sh --p12 FILE` does steps 1 and 2
   for the dedicated keychain in one run. FILE is the Developer ID Application
   identity exported from Keychain Access as a .p12; delete it afterwards. The
   helper creates the keychain (locked on sleep and after two idle hours),
   appends it to the user search list, imports the identity, lets `codesign`
   use the key without a per-file prompt (`set-key-partition-list`), reuses a
   readable `citadel-notary` profile or else stores one, and test-signs a
   scratch binary. Every password goes
   into a macOS prompt, never a command line. Afterwards stage A asks at most
   once per run, to unlock the keychain, instead of once per signed file from
   the login keychain. `--check` reports the state without changing it, and a
   rerun skips completed steps. To undo, run
   `security delete-keychain ~/Library/Keychains/citadel-signing.keychain-db`;
   stage A then falls back to the login keychain.
3. Only on the separate release machine, keep the offline Ed25519 release key
   configured as described in [release-signing.md](release-signing.md). No
   Ed25519 key or manifest-signing configuration is needed on the Mac.
4. Stage A uses a separate Ed25519 attestation private key at
   `~/.config/citadel-release/stage-a-attestation-ed25519.pem` on the Mac.
   The release machine pins its matching public key at
   `~/.config/citadel-release/stage-a-attestation-ed25519.pub.pem`, outside
   the repository. Neither key may be an updater-trusted release key. Each
   file must be a regular file (not a symlink) owned by the user running the
   command; the private file must be accessible only to that user and the
   public file must not be writable by group or others. Each is opened once
   and judged on the open file (`releasesign.readKeyFile`). Provision
   these files manually until the setup helper lands; the release command
   does not create keys.
5. On the release machine, pin the expected 10-character Apple team ID in
   `~/.config/citadel-release/expected-apple-team-id`. Keep the file owned by
   the release operator and not writable by group or others. The value comes
   from the approved Developer ID identity, not a draft asset or receipt.

## Per-release procedure

After the reviewed version bump and green exact-commit CI have created an
unsigned draft, use the same clean checkout of fresh `origin/release/vX.Y.Z` (never main)
and authenticated GitHub CLI required by the existing signing path:

### Stage A: Apple-only, on macOS

Run the read-only preflight first:

```bash
scripts/stage-a-preflight.sh
scripts/stage-a-preflight.sh --profile alternate-profile
```

It checks the selected keychain's owner and unlock state, its one valid
Developer ID Application identity, signing and verification of a temporary
copy of a system binary, a read-only notary history query, GitHub release-read
access, the local Go version against `go.mod` with automatic toolchain
download disabled, and that the stage A attestation private key loads
(`releasesign check-attest-key`, which prints only the key id). It removes
the temporary copy and never selects or changes a draft release. Each failure
reports a fixed reason without tool output.
The Apple-only path also takes a fixed per-user stage A lock before it can
make a network write; a concurrent manual or agent run refuses without
touching the draft.

```bash
scripts/notarize-draft.sh vX.Y.Z --apple-only
scripts/notarize-draft.sh vX.Y.Z --apple-only --profile alternate-profile
```

Release note: the Apple-only path selects the configured signing keychain;
`notarytool` finds its stored profile through the user's default keychain
search list. The path creates an attestation, holds a per-user stage A lock,
and checks the attestation key before submitting assets to Apple.

The command checks the CI receipt and all original asset digests before
opening the Darwin archives, and checks the attestation private key before
any notary submission, so a missing or invalid key refuses before Apple sees
the archives. The key check and the attestation run Go with
`GOTOOLCHAIN=local`. It signs each `citadel` Mach-O with hardened runtime and a
timestamp, verifies the code signature, submits a temporary ZIP
to `notarytool` using the stored profile, requires `Accepted`, and rechecks with
`codesign --verify --strict --verbose=2`. For the bare CLI it then requires
`codesign --verify --strict -R=notarized --check-notarization`, following
[Apple's guidance for non-app code](https://developer.apple.com/forums/thread/130560).
This performs an online ticket lookup and refuses if unavailable or unsuccessful.
Neither `spctl` nor `syspolicy_check` app assessment is used for bare executables,
and the script never attempts to staple them. It repacks both tarballs, signs
and staples both macOS apps and DMGs, then replaces the four Darwin assets,
adding `macos-stage-a.json` and its detached attestation
signature `macos-stage-a.json.sig` in the same upload. The original `checksums.txt`,
other assets and CI receipt remain unchanged. The old checksum manifest
is intentionally not valid for the transformed Darwin assets until Stage B.
The Mac reads only the separate stage A attestation key. It never reads the
offline release key or creates a manifest signature.

The bounded version-3 receipt binds the release ID, tag and CI source commit,
the original digests, the new Darwin archive, binary and DMG digests, the signing
team ID, accepted notary submission IDs and successful strict code-signature and
notarization-requirement checks (`codesign_notarization_verified=true`). Older
version-1 assessment receipts refuse; operators must reconcile any existing draft
before preparing a fresh Stage A receipt, never retry a partial upload blindly. It contains
no keychain path, identity subject, credential, or raw tool output. The command
prints the receipt's SHA256 only after verifying the remote upload. Its final
stdout line is `STAGE_A_SHA256=<64 lowercase hex characters>` for an optional
manual comparison. The Mac signs a separate domain-bound statement covering
the tag, release ID, CI source commit and receipt digest. The signature has no
private key material or credential in its arguments, output or draft asset.
Consumers must require a successful stage A command exit.

### Unattended stage A agent (one poll)

`scripts/stage_a_agent.py run` performs one poll; a later slice installs it as a
per-user LaunchAgent. Its state directory (default `~/.citadel-stage-a`) must be
owned by the user with no group or other access. The gates run in this order,
and each can only stop work:

1. The `enabled` flag file in the state directory. Remove it to stop the agent.
2. Any open issue in the repository labelled `release-hold`.
3. The release-script pin (`release-scripts.pin`) must match the local agent
   checkout. The clone is checked against the same pin before any cloned script
   runs. The pin includes the agent, release scripts, `scripts/releasesign` and
   `internal/releasesig`.
4. The agent's own lock (separate from the stage A lock the child takes).
5. Selection: exactly one draft whose tag is a stable `vX.Y.Z` above every
   published release, with one CI receipt matching the draft target, the full
   CI asset set, including both unsigned DMGs, and no completed-stage receipt
   or stage B asset.
   More than one such draft, or any malformed or partial draft, refuses.
6. The ledger (`ledger.json`): a release ID with an entry is never tried again.
   The entry is written before stage A starts; remove it by hand to allow a retry.

The pin is the digest that `scripts/stage_a_agent.py pin-digest <checkout>`
prints for the reviewed tree. Other packages compiled by
`go run ./scripts/releasesign` rely on branch protection.

It then runs the preflight and the Apple-only command from that clone with a
scrubbed environment (`GOTOOLCHAIN=local`), records the outcome and removes the
clone. Success requires exit 0 and a final `STAGE_A_SHA256` line. Each stage run
writes one owner-only log of at most 256 KiB under `logs/`, and only the newest
20 are kept. The agent reads only the hold-label issue query and the release list;
it never edits a draft body, signs a manifest or publishes.

### Stage B: manifest signing, on the release machine

```bash
export CITADEL_WINDOWS_STAGE_SHA256='paste-windows-stage-sha256-here'
scripts/release.sh --sign-draft vX.Y.Z
```

The Windows stage ([windows-code-signing.md](windows-code-signing.md)) is also
required and may run before or after Stage A. Where this document says the
other archives still match CI, the Windows assets may instead match the digests
pinned by the Windows receipt.

Stage B verifies the CI provenance again, then verifies the detached stage A
signature against its local pinned public key before using the offline release
key. If `CITADEL_APPLE_STAGE_A_SHA256` is set, it must match the attested
receipt digest; the variable is optional. Stage B checks the receipt's closed
metadata and archive/binary digests, and
confirms that the other four archives still match CI. A pure Linux-compatible
parser independently checks both thin Mach-O headers, the CMS-signature slot's
presence, non-ad-hoc/hardened-runtime CodeDirectories and matching team IDs in
the primary and any alternate directories. The parsed team must match the
local pin and the pinned receipt and be the same for both architectures. The
drafting workflow retains both original CI Darwin archives as a run-scoped
artifact for 30 days. Stage B downloads them from the attested drafting run,
checks their SHA256 digests against the original CI manifest, recomputes every
signed CodeDirectory page hash against the signed bytes, and compares both
executables byte for byte outside the signature blob and the specific header
and load-command fields that signing changes. Missing or expired artifacts,
changed code, extra files, or a different team ID refuse before release-key use.
It reconstructs and
checks the original CI manifest from the recorded original digests, then
regenerates all six current checksum entries, signs with the offline Ed25519
key and verifies the signature. It replaces only `checksums.txt`, uploads
`checksums.txt.sig`, records the transformed manifest digest and verifies the
draft again. No Apple tool or Apple credential is used on this machine.
Recorded Apple outcomes are checked as the Mac's signed operator attestation;
Stage B does not claim to repeat Apple's native verification on another OS.
The parser does not authenticate CMS, certificate trust, timestamps or
notarization tickets. These remain the native Apple stage's responsibility,
bound by the pinned attestation key and receipt digest. Older drafts without
the retained CI artifact refuse; use a new CI draft after this gate lands.

The parser accepts only the expected little-endian, thin 64-bit executables,
bounded command tables (1 MiB/4096 commands), bounded signing containers
(16 MiB/64 slots) and supported CodeDirectory versions. Missing or overlapping
blobs, duplicate signature commands/slots, invalid offsets/hash layouts,
unsupported scatter layouts, malformed team IDs and inconsistent directories
refuse before manifest-key use. It never executes a binary or invokes Apple
tools. Layout references are the upstream
[Mach-O header](https://github.com/apple-oss-distributions/xnu/blob/main/EXTERNAL_HEADERS/mach-o/loader.h)
and [signing structures](https://github.com/apple-oss-distributions/xnu/blob/main/osfmk/kern/cs_blobs.h).

Keep that same digest set for verification retries and the separate publication
command. A modified receipt refuses even if the manifest was already signed.
Stage B stops with a signed draft. A fully completed Stage B can be verified
again without resigning or uploading; partial work is never guessed or repaired
automatically.

### Separate publication

After inspecting both stages and their receipts:

```bash
scripts/release.sh --publish-draft vX.Y.Z
```

This path requires the existing signature, verifies provenance, receipt-bound
assets and the signature again, and rechecks the unchanged draft immediately
before publication. It cannot create a missing signature. Only this explicit
operation publishes and updates the package tap. A published retry verifies the
same release and finishes only the tap update.

A bare Mach-O inside `tar.gz` cannot carry a stapled ticket. Gatekeeper looks
up the accepted ticket online when a user first runs the binary. This command
does not claim offline Gatekeeper acceptance or an `.app` bundle. If offline
first-run acceptance is required, the bundle/installer work is a separate gate.

## Refusal and recovery

An invalid profile, non-macOS Stage A, missing or ambiguous Developer ID identity, failed
`codesign` signature or online notarization check, non-`Accepted` notary result, changed draft, or failed
checksum/signature check stops the operation. Stage B also refuses a missing
Stage A receipt, missing/mismatched operator digest, wrong source/release,
unsupported fields, malformed submission ID, failed recorded assessment or
changed Darwin/non-Darwin bytes, before any key use. Command output and credential
values are not printed by the release runner. Inspect the local keychain and
the notary submission using the maintainer's own tools; do not copy private
output into an issue or PR.

Draft asset replacement is not transactional. If a network error occurs after
an asset deletion or upload starts, **do not rerun automatically**. Inspect the
draft release's asset names, IDs and digests, reconcile the partial draft with
the CI receipt and the relevant stage's local result, then decide whether to recreate a
fresh unsigned draft. A published release is never repaired by replacing an
asset. Do not publish a partial draft or bypass a failed verification gate.
If all Stage B assets, signature and draft-body digest are present and match,
the ordinary sign command verifies without publishing; `--publish-draft` makes
publication explicit. Neither command guesses the outcome of a partial upload.

Native acceptance remains pending until a maintainer records both architectures,
the online Gatekeeper ticket lookup, the separate-machine manifest signature
and the retry behavior on the next ordinary release draft. Offline fake-command
tests do not establish native Apple acceptance.
