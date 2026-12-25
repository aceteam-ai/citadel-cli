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
   draft with no manifest signature and no Windows receipt. It also requires
   `windows/installer.nsi` and `scripts/export-nsis-uninstaller.py` in the
   operator checkout to match the receipt commit exactly. A draft created
   before the export helper was added must be created again from a current CI
   build; the Windows stage refuses to rebuild it from newer packaging files.
3. Downloads every draft asset and signs `citadel.exe` and `citadel-start.exe`
   in each Windows zip with jsign. It verifies every signed PE before repacking
   the archives.
4. For each architecture, it takes the verified `citadel.exe` from the signed
   zip, builds a temporary NSIS installer to export its uninstaller, signs and
   verifies that uninstaller, and builds the final setup with both signed
   inputs. It signs and verifies the final setup executable. The signer token
   is passed only to jsign, never to NSIS or 7-Zip. For amd64 it first takes the
   unsigned `citadel-desktop.exe` out of the CI draft setup, requires its digest
   to equal `desktop_app_sha256` in the CI receipt, signs and verifies it, and
   packs that signed app into both builds.
5. It extracts every embedded executable from the final setup with 7-Zip,
   checks their digests against the signed inputs, and verifies their
   signatures again. Any problem fails the stage before any remote write.
6. It replaces only the four Windows assets and uploads `windows-stage.json`.
   It prints `WINDOWS_STAGE_SHA256=...`.

Every signed file is timestamped (RFC 3161, SHA-256, Microsoft's timestamp
service). A CI draft or generated file that already carries an Authenticode
signature is refused rather than signed twice.

## Verification

After signing, each file must pass all of these:

- `osslsigncode verify` with trust roots from `CITADEL_AUTHENTICODE_CA_FILE`
  (used for both `-CAfile` and `-TSA-CAfile`) exits 0, and its output contains
  each of these as a whole line, exactly once:
  `Timestamp Server Signature verification: ok`,
  `Signature verification: ok`, `Number of verified signatures: 1` and
  `Succeeded`. Any line containing `failed`, or `Timestamp is not available`,
  refuses. Exit status alone is not trusted: osslsigncode 2.8 can print a
  failed timestamp check and still finish with success.
- The extracted signature carries a timestamp or countersignature attribute.
- The signer is the certificate osslsigncode verified (its `Signer's
  certificate:` block, Signer #0, by subject, issuer and serial), and that exact
  certificate, matched by serial and issuer in `openssl pkcs7 -print_certs
  -text`, has the certificate profile's enhanced key usage, a code signing
  usage and a subject with exactly one common name, `AceTeam`. An extra
  certificate attached to the signature cannot satisfy these rules in the
  signer's place.

No certificate thumbprint is pinned: these certificates live about three days
and rotate. Trust comes from the roots file you supply, the profile key usage and
the subject name.

The profile key usage and the signer name are constants in
`scripts/windows_sign.py` (`PROFILE_EKU`, `SIGNER_CN`), not options. If the
signing identity is ever redone and its key usage changes, update the constant in
a reviewed pull request; the stage refuses every signature until it matches.

## Trust roots

`CITADEL_AUTHENTICODE_CA_FILE` needs one certificate, in PEM form: Microsoft
Identity Verification Root Certificate Authority 2020. It anchors both the
signing chain and the timestamp chain. Its SHA-256 fingerprint is:

```
53:67:F2:0C:7A:DE:0E:2B:CA:79:09:15:05:6D:08:6B:72:0C:33:C1:FA:2A:26:61:AC:F7:87:E3:29:2E:12:70
```

Fetch it from Microsoft's PKI repository and check the fingerprint before use:

```bash
curl -fsSLO 'https://www.microsoft.com/pkiops/certs/Microsoft%20Identity%20Verification%20Root%20Certificate%20Authority%202020.crt'
openssl x509 -inform DER -in 'Microsoft Identity Verification Root Certificate Authority 2020.crt' -out roots.pem
openssl x509 -in roots.pem -noout -fingerprint -sha256
```

The last command must print the fingerprint above. If the downloaded file is
already PEM, drop `-inform DER`. Do not use the file if the fingerprint differs.

`osslsigncode verify` also fetches certificate revocation lists over plain HTTP
from `microsoft.com` (the distribution points named in the certificates), so
the release machine must be able to reach that host. If it cannot, verification
fails and the stage refuses.

## Receipt and the manifest-signing step

`windows-stage.json` is a closed, version 3 record: tag, source commit, release
ID, all eight original digests, and for each Windows asset the old and new
digest plus, per signed file, the unsigned and signed SHA-256, the signer
subject and the booleans `signature_verified`, `eku_verified` and `timestamped`.
For each setup executable, `files` contains the signed wrapper, embedded
`citadel.exe` and embedded `Uninstall.exe`, plus `citadel-desktop.exe` for amd64
only. The `citadel.exe` row must equal the matching signed zip member row, and
the app row's unsigned digest must equal the CI receipt's `desktop_app_sha256`. It contains no credential, token or account name.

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
environment using jsign's `env:` password form. Every child process (jsign and
the verifiers) gets an allowlisted environment: `PATH`, `HOME`, `TMPDIR`, `LANG`,
`LC_*` and the standard proxy variables (`http_proxy`, `https_proxy`, `no_proxy`
in both cases). Nothing else is inherited, so JVM option variables and forge
tokens never reach them. Only jsign also receives the token. Failures print
fixed text only.

## Tools

| Need | How it is found |
|------|-----------------|
| jsign | `CITADEL_JSIGN_JAR`, an absolute path to the jar. Its SHA-256 is checked against the pin in `scripts/windows_sign.py` before every use, and a verified copy is what runs. |
| Java 11+ | `java` on `PATH` |
| `osslsigncode` 2.x | `PATH` |
| `openssl` 3.x | `PATH` |
| NSIS 3.08+ (`makensis`) | `PATH`; the Windows stage exports and repackages the uninstaller locally |
| 7-Zip (`7z`) | `PATH`; the Windows stage extracts the unsigned app and verifies the embedded executables |
| Trust roots | `CITADEL_AUTHENTICODE_CA_FILE`, absolute path to a PEM file (see Trust roots) |

The pinned jsign release and its download URL are constants in
`scripts/windows_sign.py` (`JSIGN_VERSION`, `JSIGN_URL`, `JSIGN_SHA256`) and
the error text names them. Moving to another release means reviewing it and
changing all three together. The jar is not vendored.

Before first use, confirm that the pinned hash is the maintainer's release, not
just whatever Maven Central served. The release is signed with the maintainer's
PGP key (fingerprint `B8CE4DE21080DCF903E16C40F513C419E4B9D0AC`):

```bash
curl -fsSLO https://repo1.maven.org/maven2/net/jsign/jsign/7.4/jsign-7.4.jar
curl -fsSLO https://repo1.maven.org/maven2/net/jsign/jsign/7.4/jsign-7.4.jar.asc
gpg --keyserver keyserver.ubuntu.com --recv-keys B8CE4DE21080DCF903E16C40F513C419E4B9D0AC
gpg --verify jsign-7.4.jar.asc jsign-7.4.jar
sha256sum jsign-7.4.jar
```

`gpg --verify` must report a good signature from that fingerprint, and the
`sha256sum` output must equal `JSIGN_SHA256`.

## Failure and recovery

Every refusal is a fixed message and names no secret, path or command output.
Nothing is retried automatically. The stage writes to the release only in its
last step, one delete-and-upload of the four Windows assets and the receipt on
an unchanged draft, so a failure before that leaves the draft as it was. If the
final replacement is reported uncertain, inspect the draft, reconcile it by
hand, and do not rerun blindly: the stage refuses a draft that already has a
Windows receipt.
