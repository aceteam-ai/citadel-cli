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
platform record or message, replayed approval, a redirect or focus change
to the wrong site, and a form on an allowed page that would submit the
credential to an origin the operator did not approve (see "Submission target
binding"). "Curious agent" includes an agent that tries to reveal or
copy a value after a fill by driving an ordinary, benign login page (a show
password toggle, select and copy, paste into a visible field); the post-fill
lock below covers that. It does not promise secrecy against a process running
as the node's operating-system user, a compromised node or browser, or a
malicious intended website after a fill. Such a website can echo the value
into arbitrary page content. Field masking alone cannot defeat a malicious
page. The operator must choose which sites to trust with each entry.

The grant signer is a further trust assumption. If a platform-held key signs
grants, a compromised signer can mint valid grants. In passphrase mode a local
human unlock still stands between that signer and a fill. In OS secret-store
mode it does not: a compromised signer can cause a fill on an allowed origin
with no human involved. Either the grant also carries a signature from an
enrolled human approval device that the node verifies, or OS secret-store mode
accepts this risk explicitly and the setup screen says so. Review gate 2
decides which.

## Local storage and unlock

- Store a versioned, bounded vault under a private node-owned directory with
  owner-only file permissions. Refuse symlinks, foreign ownership, malformed
  records, duplicate entry identifiers, and ambiguous writes. Serialize
  writers with a local lock; publish with an atomic replacement and durable
  file and directory sync. Backups and old generations remain encrypted.
- Keep only the entry identifier, human-readable label, exact allowed HTTPS
  origins, and creation/last-use times in cleartext. Labels are unique per
  node (compared case-insensitively after Unicode normalization); a duplicate
  label is refused at creation. Even this metadata reveals browsing interests,
  so only two bounded copies ever leave the node: the label, short entry
  identifier, page origin, and submission origin on an approval request and
  card, and the agent label listing
  described under management. Both cross the platform and can land in agent
  transcripts; nothing else does. Encrypt username, password, optional TOTP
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
tool. After normal session authorization an agent may list entries, but the
listing returns only the label and short identifier of entries whose allowed
origins include the live session's current origin. It never returns the full
origin list, times, or entries for other sites. Management and export remain
unavailable to agents. A deployment
that grants an agent unrestricted shell access as the vault-owning OS user
cannot enforce this separation; it needs a separate OS principal or a stronger
human-presence boundary before vault management is enabled.

## Request, approval, and one fill

1. The node authenticates the requester and checks that the requested entry
   exists, the session is live, and the intended page has one exact allowed
   HTTPS origin. Reject opaque origins, non-HTTPS schemes, cross-origin frames,
   and redirects. Wildcard domains and registrable-domain matching are not
   implicit. The node also resolves the submission origin of the target
   control's owning form (see "Submission target binding") and rejects the
   request if that origin is not one of the entry's exact allowed origins.
   The request contains only the entry label and short entry identifier, the
   page origin, the submission origin, requester, reason, and a random nonce.
   The approval card shows those facts and the one-fill scope, so a human
   never approves an ambiguous label. When the submission origin differs from
   the page origin, the card shows it as a separate line, so the human sees
   where the password will be sent and not only where it is typed.
2. An approval service returns a short-lived signed grant bound to the node,
   requester, live co-browse session, entry identifier, exact page origin,
   exact submission origin, nonce, approval decision, issue time, and expiry. The node verifies the signature
   against a pinned platform trust root and checks all bindings locally. Grant
   lifetime is short and capped (minutes, not hours). The node checks time
   against its own clock with a fixed skew allowance of at most 30 seconds:
   it refuses a grant whose issue time is further in the future than that,
   whose expiry has passed, or whose lifetime exceeds the cap. Skew cannot
   extend use, because single use comes from the consumption ledger, not the
   clock. A bare approval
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
   and eligible password control at execution time, where eligibility
   includes the submission target check below. A raw `Input.insertText`
   call after a separate origin check is not sufficient: navigation or focus
   can race it. The implementation must use a renderer-scoped operation that
   checks origin and element in the same execution context, or prove an
   equally strong binding for trusted input. If a site cannot be filled under
   that contract, fall back to human handoff. No browser protocol request
   containing a secret may be logged or retained.
5. The node records a fixed-shape audit event with decision, entry identifier,
   origin, requester, and outcome; it never records the secret, TOTP code,
   grant, raw browser error, page text, or selector. The agent receives only a
   bounded status such as filled, refused, denied, expired, cleared, or
   uncertain. Uncertain means a fill might have happened and must not be
   retried blindly.

## Submission target binding

The page origin says where a password is typed. The owning form says where it
is sent. A page on an allowed origin can hold a password input inside a form
that posts elsewhere: a legacy or third-party login widget, an embedded
"connect account" form, or script-free injected markup that wraps an input in
a `<form action=...>` or adds a submit button with `formaction`. The site
itself need not be malicious for this to happen, so the threat-model
exclusion for a malicious intended website does not cover it. Origin binding
therefore applies to the submission target as well as the page.

- An eligible password control is a connected `input` of type `password` in
  the bound frame and document whose form owner (including an owner named by
  the control's `form` attribute) exists. A control with no form owner has no
  declared destination the node can check. The first implementation refuses
  such a fill and falls back to human handoff; script-submitted logins need a
  separate reviewed contract.
- The owning form must submit with method `POST`, so the credential never
  lands in a URL, history entry, or referrer. Its resolved action (the
  `action` attribute resolved against the document base URL, or the document
  URL when absent or empty) must be HTTPS and its origin must equal the
  submission origin bound in the grant. Every submit control the form owns
  (including controls associated through the `form` attribute) must also
  resolve to that origin and method after applying its own `formaction` and
  `formmethod` overrides. If any does not, the fill is refused.
- These checks run inside the same renderer-scoped operation as the fill, so
  markup cannot change between check and fill. They run again inside the
  operation that performs the one permitted submit click or vault submit,
  against the specific submitter used. A mismatch at that point refuses the
  click, clears the value, and reports `cleared`.
- The fill operation also watches the owning form and its submit controls.
  A change to `action`, `method`, `formaction`, `formmethod`, or the set of
  submit controls during the lock clears the value and reports `cleared`.
- The node should also observe the outgoing submission request at the
  browser network layer and abort it if its origin is not the bound
  submission origin. Review gate 3 decides whether the browser protocol makes
  this reliable enough to require.
- These checks stop markup on an allowed page from redirecting the
  credential. They do not stop script running on the allowed origin, which
  can read the field or rewrite the target inside its own submit handler.
  That remains part of trusting the intended website.

## After a fill: agent lock and value clearing

A filled value sits in a live page that the agent can still drive. On an
ordinary login page the agent could click a show password toggle (the control
becomes `type=text`, which a type-keyed mask and extract guard no longer
recognize), or focus the field, select all, copy, and paste into a visible
control before taking a screenshot or extract. The node therefore holds a
post-fill lock on the session, keyed to the filled element's identity rather
than to `type=password`:

- The lock starts at the fill and ends only when the owning form has been
  submitted and the filled element's own frame has navigated to a new
  document (navigation of any other frame does not end it), or when a short
  bound (for example 60 seconds) expires, whichever comes first.
- While the lock is held the node refuses agent key, type, clipboard (copy,
  cut, paste), select, and focus actions anywhere in the session. It refuses
  agent clicks except on the submit control of the filled form, identified in
  the same renderer-scoped operation as the fill and rechecked against the
  bound submission origin at click time, or a dedicated vault submit action
  that submits the owning form under the same recheck. A refusal is a bounded status; it never
  echoes the target. This is deliberately wider than "the filled control or
  anything that can change its type or visibility", because the node cannot
  reliably tell which page controls do that.
- The renderer-scoped fill operation watches the filled element. If its type
  changes from password, it is detached or moved to another form, or its frame
  changes origin without a submit, the node clears the value, reports
  `cleared`, and requires a fresh grant. If the bound expires without submit,
  the node clears the value if still present, reports `cleared`, and releases
  the lock. A single-page login that submits without navigating is handled the
  same way at the bound.
- Agent navigation during the lock clears the value first. The vault session
  disables the back-forward cache (or evicts the filled document), so history
  navigation after submit or clearing cannot restore a filled value.
- Extract refuses the filled element's value by identity for the life of the
  document, whatever its current type. Capture stays paused for the whole lock
  and for as long as the filled control is unmasked, and resumes only as
  described under browser capture.
- A human may take over through handoff during the lock; the lock still
  applies to agent actions.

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
masked, after the post-fill lock has ended; on doubt, keep the stream
unavailable and require human handoff. This
still cannot prevent the intended website from deliberately drawing the
secret elsewhere. The implementation must make this limitation visible to
the operator and test the supported benign-page boundary.

The co-browse browser profile disables the browser's own password manager,
save-password prompt, and form autofill, so a fill is never offered for or
written to browser storage outside the vault.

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
3. Prove an origin- and element-bound browser operation, the submission
   target check at fill and at submit, the post-fill lock and value clearing, and a fail-closed capture pause with fake browser
   tests and a synthetic HTTPS test site.
4. Add adversarial tests for copied files, wrong passphrase, tampering,
   concurrent/replayed grants, grant issue time and expiry at the skew bound,
   duplicate labels, crash after consumption, redirect and focus races,
   cross-origin frames, and sentinel absence across all retained records.
   Submission target tests: a form whose `action` is cross-origin (fill
   refused); a submitter whose `formaction` is cross-origin (fill refused);
   a `GET` form or `formmethod=get` submitter (fill refused); a password
   control with no form owner (fill refused, handoff offered); a page script
   or injected markup that changes `action` or adds a cross-origin
   `formaction` submitter after the fill (value cleared, submit click
   refused); and an approval card that shows the submission origin when it
   differs from the page origin.
   Post-fill lock tests on a benign synthetic login page: a show password
   toggle (click refused, and a page-side type change clears the value);
   select all, copy, and paste into a visible text or contenteditable control
   (all refused, sentinel absent from extract and capture); type mutation by
   page script (value cleared, capture still paused, `cleared` reported);
   detaching the field (value cleared); no submit within the bound (value
   cleared, lock released); history back after submit (no restored value);
   extract of the filled element after a type change (refused); and no
   browser save-password prompt or stored credential after a fill. Native
   acceptance on a test node follows code review; no live credential or site
   is required for the design review.

Until these contracts are approved, login by human handoff remains the
supported path.
