# Windows code signing

Windows executables in a release are Authenticode-signed by a maintainer stage
that runs on the release machine, after CI has built the unsigned draft. CI
holds no signing credential. The certificate private key never leaves the
signing service, so this stage sends file digests to a managed service
(Azure Artifact Signing, formerly Trusted Signing) through the open-source
[jsign](https://ebourg.github.io/jsign/) tool and receives signed files back.

Signing is mandatory for every release. There is no flag, environment variable
or feature switch that skips it: `scripts/release.sh --sign-draft` refuses a
draft without a matching Windows receipt.

## Stage order

1. CI builds the unsigned draft (see [release-signing.md](release-signing.md)).
2. Apple stage: `scripts/notarize-draft.sh vX.Y.Z --apple-only`
   ([macos-notarization.md](macos-notarization.md)).
3. Windows stage: `scripts/sign-windows-draft.sh vX.Y.Z --windows-only ...`
   (this document).
4. `scripts/release.sh --sign-draft vX.Y.Z` signs the manifest.
5. `scripts/release.sh --publish-draft vX.Y.Z` publishes.

Steps 2 and 3 may run in either order. Each stage checks only its own inputs
against the original CI manifest, replaces only its own assets and writes its
own receipt. `checksums.txt` is untouched until step 4, which regenerates it
from the final bytes of all assets, so neither stage invalidates the other.
Step 4 validates both receipts. Each receipt validator accepts the other
platform's assets only if they equal either the original CI digest or the
digest the other receipt claims, and the other validator checks that claim
against the real bytes.

## What the stage does

```bash
scripts/sign-windows-draft.sh vX.Y.Z --windows-only \
  --endpoint https://REGION.codesigning.azure.net \
  --account ACCOUNT_NAME --profile CERTIFICATE_PROFILE_NAME
```

All three options are required and have no defaults in the repository. The
endpoint must be an `https` URL on a `*.codesigning.azure.net` host with no
user information, port, path or query. Account and profile are simple names.

1. Validates every local input first (options, credential file, tools, jsign
   pin, trust roots). Nothing is downloaded and no network call is made until
   this passes.
2. Runs the same release checks as the Apple stage: workflow log receipt,
   source commit, green checks, original digests against the CI manifest, and a
   draft with no manifest signature and no Windows receipt.
3. Downloads every draft asset. It signs only the four Windows assets: the two
   `windows_*.zip` archives and the two `windows_*_setup.exe` files.
4. Requests an access token, then signs each PE with jsign: `citadel.exe` and
   `citadel-start.exe` in each zip, and each setup executable. It refuses any
   executable that already carries an Authenticode signature (jsign would
   append a second one). Signatures are always timestamped (RFC 3161, SHA-256,
   Microsoft's timestamp service).
5. Verifies every signed file (below). Any problem fails the stage before any
   remote write.
6. Repacks each zip deterministically (fixed member order, times and
   attributes), replaces only the four Windows assets, and uploads
   `windows-stage.json`. It prints `WINDOWS_STAGE_SHA256=...`.

The binaries embedded in the setup executables are not signed by this stage. The
setup program embeds the unsigned CI-built `citadel.exe` and an NSIS
uninstaller, and this stage signs only the wrapper. Signing the embedded
binaries needs the installer to be rebuilt from signed inputs, which is a CI
change and is not done here.

## Verification

After signing, each file must pass all of these:

- `osslsigncode verify` with trust roots from `CITADEL_AUTHENTICODE_CA_FILE`
  (used for both `-CAfile` and `-TSA-CAfile`) exits 0, prints
  `Signature verification: ok` and does not print `Timestamp is not available`.
- The extracted signature carries a timestamp or countersignature attribute.
- `openssl pkcs7 -print_certs -text` shows exactly one certificate with the
  certificate profile's enhanced key usage
  (`1.3.6.1.4.1.311.97.29725282.143281162.512505229.659973010`) and a code
  signing usage, and that certificate's subject has exactly one common name,
  `AceTeam`.

No certificate thumbprint is pinned: these certificates live about three days
and rotate. Trust comes from the roots file you supply (the Microsoft identity
verification and timestamping roots in PEM form), the profile key usage and the
subject name.

## Receipt and the manifest-signing step

`windows-stage.json` is a closed, version 1 record: tag, source commit, release
ID, all eight original digests, and for each Windows asset the old and new
digest plus, per signed file, the unsigned and signed SHA-256, the signer
subject and the booleans `signature_verified`, `eku_verified` and `timestamped`.
It contains no credential, token or account name.

`--sign-draft` requires `CITADEL_WINDOWS_STAGE_SHA256` set to the digest the
Windows stage printed, the same out-of-band pattern as the Apple receipt. It then
checks the receipt against the CI manifest, hashes every Windows asset, opens
each zip to confirm the member set and each member's digest, and confirms by a
bounded structural read that every PE has an Authenticode certificate table.
That structural read does not verify a signature; the signature verification
happened in the Windows stage. A missing receipt, a missing digest, or any
mismatch refuses before the manifest key is touched. A published release that
was created before this stage existed, which has a manifest signature and no
receipts, can still finish a Homebrew tap retry.

## Credentials

Set `CITADEL_AZURE_SIGNING_ENV` to the path of a regular file, mode 600 or
tighter, owned by the current user, containing one `KEY=VALUE` per line
(comments and blank lines allowed; it is parsed, never run by a shell):

```
AZURE_TENANT_ID=...
AZURE_CLIENT_ID=...
AZURE_CLIENT_SECRET=...
AZURE_CLIENT_SECRET_EXPIRES=YYYY-MM-DD
```

The expiry line is optional. It warns within 30 days of the date, refuses on a
past date, and a missing line warns that expiry cannot be checked. The stage
requests a token with an OAuth client-credentials request (Python standard
library, no redirects, no `az login` token cache). The service principal needs
only the signer role on the certificate profile.

The client secret and the token never appear on a command line, in output, in
an error, in the receipt or on disk. The token reaches jsign through its
environment using jsign's `env:` password form, and the child environment drops
every `AZURE_*` and `CITADEL_AZURE*` variable. Failures print fixed text only.

## Tools

| Need | How it is found |
|------|-----------------|
| jsign | `CITADEL_JSIGN_JAR`, an absolute path to the jar. Its SHA-256 is checked against the pin in `scripts/windows_sign.py` before every use, and a verified copy is what runs. |
| Java 11+ | `java` on `PATH` |
| `osslsigncode` 2.x | `PATH` |
| `openssl` 3.x | `PATH` |
| Trust roots | `CITADEL_AUTHENTICODE_CA_FILE`, absolute path to a PEM file |

The pinned jsign release and its download URL are constants in
`scripts/windows_sign.py` (`JSIGN_VERSION`, `JSIGN_URL`, `JSIGN_SHA256`) and
the error text names them. Moving to another release means reviewing it and
changing all three together. The jar is not vendored.

## Failure and recovery

Every refusal is a fixed message and names no secret, path or command output.
Nothing is retried automatically. The stage writes to the release only in its
last step, one delete-and-upload of the four Windows assets and the receipt on
an unchanged draft, so a failure before that leaves the draft as it was. If the
final replacement is reported uncertain, inspect the draft, reconcile it by
hand, and do not rerun blindly: the stage refuses a draft that already has a
Windows receipt.
