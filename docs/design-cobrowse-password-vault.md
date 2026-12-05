# Node-local password vault for co-browse (design only)

Refs #2052. This document proposes a contract for review. It adds no vault,
approval route, browser job, credential, migration, or enabled capability.

## Boundary and threat model

The node owns encrypted credential entries and performs fills. The platform
may carry an approval request and a signed authorization, but never a password,
TOTP seed, passphrase, decrypted vault key, or browser command containing one.
An agent or Flow may request use of an entry **label**; it cannot create, read,
rotate, export, or directly select a secret. Existing co-browse domain approval
and commit approval do not authorize vault use. Vault approval is a separate,
single-use action.

The design protects against a copied disk, a curious agent, a compromised
platform record or message, replayed approval, and a redirect or focus change
to the wrong site. It does not promise secrecy against a process running as
the node's operating-system user, a compromised node or browser, or the
intended website after a fill. A website can echo the value into arbitrary
page content. Field masking alone cannot defeat a malicious page. The operator
must choose which sites to trust with each entry.

## Local storage and unlock

- Store a versioned, bounded vault under a private node-owned directory with
  owner-only file permissions. Refuse symlinks, foreign ownership, malformed
  records, duplicate entry identifiers, and ambiguous writes. Serialize
  writers with a local lock; publish with an atomic replacement and durable
  file and directory sync. Backups and old generations remain encrypted.
- Keep only the entry identifier, human-readable label, exact allowed HTTPS
  origins, and creation/last-use times in cleartext. Even this metadata reveals
  browsing interests, so never copy it to a server except the minimum label
  and origin on an approval card. Encrypt username, password, optional TOTP
  seed, and per-entry policy together with authenticated encryption. Bind the
  ciphertext to the vault version, entry identifier, and allowed origins as
  authenticated data. A change of origins or policy requires a fresh human
  management action and re-encryption.
- Default to a dedicated passphrase-grade key root. Reuse `nodevault`'s
  at-rest-grade checks and authenticated sealing only after confirming that
  the vault has its own key context and lifecycle. Never use the node master
  PIN or `nodevault.Unlock` with a short PIN as disk encryption. The existing
  saved-login browser profile has a separate passphrase and lifecycle; the
  password vault does not silently reuse its unlocked session or copy its
  profile files.
- An optional OS secret-store wrap is a separate, explicitly chosen mode
  (#1653). It permits the node to unseal after a remote approval without a
  passphrase prompt, but a same-user local process can also unseal it. A
  passphrase-only vault requires a local human unlock in addition to remote
  approval; mobile approval cannot derive or transmit that passphrase. Show
  this trade-off at setup. No unattended unlock or automatic mode conversion
  is assumed.
- Keep plaintext and derived keys only in the node process for the duration
  of the fill. Zero mutable buffers where practical; never place them in
  environment variables, command arguments, temporary files, browser profile
  snapshots, crash diagnostics, or persistent job payloads. Process-memory
  zeroing is best effort, not a defense against a compromised host.

Management starts with a local, human-only prompt. A future browser form may
encrypt client-side to a node-bound public key, but its key authenticity and
human-only access need a separate reviewed contract. Neither path is an agent
tool. Agents may list labels and origins only after normal session
authorization; management and export remain unavailable to them. A deployment
that grants an agent unrestricted shell access as the vault-owning OS user
cannot enforce this separation; it needs a separate OS principal or a stronger
human-presence boundary before vault management is enabled.

## Request, approval, and one fill

1. The node authenticates the requester and checks that the requested entry
   exists, the session is live, and the intended page has one exact allowed
   HTTPS origin. Reject opaque origins, non-HTTPS schemes, cross-origin frames,
   and redirects. Wildcard domains and registrable-domain matching are not
   implicit. The request contains only the entry label and origin, requester,
   reason, and a random nonce. The approval card shows those facts and the
   one-fill scope.
2. An approval service returns a short-lived signed grant bound to the node,
   requester, live co-browse session, entry identifier, exact origin, nonce,
   approval decision, and expiry. The node verifies the signature against a
   pinned platform trust root and checks all bindings locally. A bare approval
   status, ordinary domain grant, mobile push receipt, or unsigned response is
   insufficient. Denial, timeout, revocation, restart, or an unknown outcome
   leaves the entry locked. The platform contract and trust-root lifecycle
   require separate review before implementation.
3. The node durably records consumption of the grant before any fill attempt.
   A replay, concurrent request, timeout, crash, or uncertain browser result
   cannot use it again. The default grant permits exactly one attempt, not one
   success. A human may explicitly approve a new attempt after an uncertain
   result. A bounded time or session grant is a later policy, never the
   default.
4. The node obtains the local key through the chosen unlock mode, decrypts
   only this entry, and checks the live page and target field again. The fill
   must be bound to an exact browser target, frame, document, HTTPS origin,
   and eligible password control at execution time. A raw `Input.insertText`
   call after a separate origin check is not sufficient: navigation or focus
   can race it. The implementation must use a renderer-scoped operation that
   checks origin and element in the same execution context, or prove an
   equally strong binding for trusted input. If a site cannot be filled under
   that contract, fall back to human handoff. No browser protocol request
   containing a secret may be logged or retained.
5. The node records a fixed-shape audit event with decision, entry identifier,
   origin, requester, and outcome; it never records the secret, TOTP code,
   grant, raw browser error, page text, or selector. The agent receives only a
   bounded status such as filled, refused, denied, expired, or uncertain.
   Uncertain means a fill might have happened and must not be retried blindly.

A scheduled-use policy is a later, explicit administrator choice for an exact
origin and bounded daily count, with local revocation and durable quota
accounting. It needs its own risk review because it removes the human approval
from each use. TOTP generation is also a later slice; its seed and generated
codes stay within the same privacy boundary.

## Browser capture and retention

The current co-browse capture mask covers sensitive inputs in the main page
and same-origin frames, but cross-origin frames, some embedded content, and
closed shadow roots can be captured unmasked (see `docs/browser-appliance.md`
and #2060). During a credential fill, pause screenshots, recordings, and
stream publication before decryption. For the first implementation, refuse
vault fill when visible subframes or embedded content cannot be verified
masked. Resume only from a new, verified capture with the credential field
masked; on doubt, keep the stream unavailable and require human handoff. This
still cannot prevent the intended website from deliberately drawing the
secret elsewhere. The implementation must make this limitation visible to
the operator and test the supported benign-page boundary.

Existing `jobprivacy` redaction covers typed co-browse actions, not a new
vault command automatically. A vault implementation needs an explicit
redaction rule at every job, error, status, audit, log, dead-letter, and retry
boundary. No secret-bearing payload may enter a platform queue. A local retry
must retain only the entry reference and require a fresh grant after an
uncertain attempt. Pre-existing typed-text retention in API/WebSocket modes
is a separate server-side issue; a vault fill must not route through those
typed-text jobs.

## Review gates before implementation

1. Agree on the key mode, local storage format, rotation, recovery, and
   same-user-process limitation with the `nodevault` and saved-login owners.
2. Ratify the signed approval-grant schema, trust root, revocation behavior,
   replay ledger, and mobile card wording with the platform and mobile owners.
3. Prove an origin- and element-bound browser operation and a fail-closed
   capture pause with fake browser tests and a synthetic HTTPS test site.
4. Add adversarial tests for copied files, wrong passphrase, tampering,
   concurrent/replayed grants, crash after consumption, redirect and focus
   races, cross-origin frames, and sentinel absence across all retained
   records. Native acceptance on a test node follows code review; no live
   credential or site is required for the design review.

Until these contracts are approved, login by human handoff remains the
supported path.
