# macOS maintainer signing and notarization

This is a local maintainer operation for an unsigned CI **draft** release. CI
builds the Darwin archives without a Developer ID identity or notary credential.
The existing `release.sh --sign-draft` source, receipt, and exact-commit checks
run before the macOS binaries are changed. Publication remains a separate
human decision. Do not run this command for a published release.

## One-time setup

1. Install a **Developer ID Application** certificate and private key in the
   maintainer's login keychain. The script requires exactly one valid matching
   identity in that keychain and never accepts a certificate from another
   keychain. Verify the identity locally with
   `security find-identity -v -p codesigning`.
2. Store notary credentials in a keychain profile named `citadel-notary` with
   `xcrun notarytool store-credentials citadel-notary`. Use an App Store Connect
   API key (key file, key ID and issuer ID) or an Apple ID, team ID and
   app-specific password. Follow the tool's credential prompts or its documented
   flags. Keep the credentials out of this repository, CI, shell history and
   release assets. The script neither creates the profile nor reads its secret.
3. Keep the existing offline Ed25519 release-signing key configured as described
   in [release-signing.md](release-signing.md). This is a separate signature for
   `checksums.txt`; Apple signing does not replace it.

## Per-release procedure

After the reviewed version bump and green exact-commit CI have created an
unsigned draft, use the same clean, current-main checkout and authenticated
GitHub CLI required by the existing signing path:

```bash
scripts/notarize-draft.sh vX.Y.Z
# To select a different existing keychain profile:
scripts/notarize-draft.sh vX.Y.Z --profile alternate-profile
```

The command checks the CI receipt and all six original archive digests before
opening the Darwin archives. It signs each `citadel` Mach-O with hardened
runtime and a timestamp, verifies the code signature, submits a temporary ZIP
to `notarytool` using the stored profile, requires `Accepted`, and checks the
signed binary with `spctl`. It then repacks both tarballs, regenerates all six
checksum entries, verifies the transformed assets, signs the new manifest with
the existing offline key, and verifies that signature. Only after those checks
does it replace the two Darwin draft assets and manifest, upload the signature,
and verify the draft again. It stops there: inspect the notarized draft before
running `scripts/release.sh --sign-draft vX.Y.Z` to verify and publish it.
The draft body keeps the CI source receipt and adds a digest for the signed,
notarized manifest. The publishing command, and a later tap-only retry, verify
both the source receipt and the signed transformed manifest.

A bare Mach-O inside `tar.gz` cannot carry a stapled ticket. Gatekeeper looks
up the accepted ticket online when a user first runs the binary. This command
does not claim offline Gatekeeper acceptance or an `.app` bundle. If offline
first-run acceptance is required, the bundle/installer work is a separate gate.

## Refusal and recovery

An invalid profile, missing or ambiguous Developer ID identity, failed
`codesign`/`spctl`, non-`Accepted` notary result, changed draft, or failed
checksum/signature check stops publication. Command output and credential
values are not printed by the release runner. Inspect the local keychain and
the notary submission using the maintainer's own tools; do not copy private
output into an issue or PR.

Draft asset replacement is not transactional. If a network error occurs after
an asset deletion or upload starts, **do not rerun automatically**. Inspect the
draft release's asset names, IDs and digests, reconcile the partial draft with
the CI receipt and the signed local result, then decide whether to recreate a
fresh unsigned draft. A published release is never repaired by replacing an
asset. Do not publish a partial draft or bypass a failed verification gate.
If all notarized assets, signature and draft-body digest are present and match,
the ordinary `scripts/release.sh --sign-draft vX.Y.Z` path can verify and finish
publication. It must not be used to guess the outcome of a partial upload.
