# Seat registry foundations (incomplete)

This package holds identity/environment and local registry work for #1748.
The coordinator narrowed the initial scope to an owner-local login-directory
registry: the entry created for a fresh private directory is the seat identity.
Re-adding that directory is refused. This does not establish that two different
directories use different vendor accounts. Cross-seat vendor-account dedup is
deferred until an approved stable read-only vendor account ID exists. Email,
directory paths and random identifiers are never substituted for that ID, and
credential files remain out of scope. Overlapping/unsafe directory bindings
remain refused as a separate privacy boundary.

The CLI exposes explicit init/list/add/enable/disable/remove metadata commands. It
neither reads vendor credentials nor executes a vendor
command, logs in, selects an account, changes a live process, or rotates quota.

The child-environment plan retains a small locale/platform allowlist and sets
only the chosen harness's configuration home from a validated local identity.
Provider credentials, shared configuration homes and executable-loader or shell
startup overrides are not inherited. Local identities are excluded from JSON;
the reporting projection has a domain-separated opaque reference and bounded
seat metadata, never local owner/configuration/work paths or account digests.
Salted account-digest and reconciliation helpers are retained only as unwired
future-adapter foundations; they do not satisfy initial-scope vendor dedup.

`reconcileProbeObservation` is an internal, currently unwired metadata handoff
for future trusted status adapters. It requires the snapshot captured before
probing and the exact resolved seat identity. It hashes a known account ID with
the existing local salt, lets reported entitlement replace a declaration with an
advisory mismatch flag, and publishes only bounded metadata. Account IDs and
paths are excluded from the observation's JSON and normal/debug formatting.
Duplicate account bindings refuse atomically. Concurrent writers, replaced
salts and changed local state are fenced rather than silently retried; a fresh
observation never changes local enable, binding, roots or ceiling.

Explicit unknown/signed-out observations clear derived account/plan/model
evidence; the last entitlement remains only a saved declaration. Invalid
observations refuse without a partial write and must never authorize fallback
to previously saved auth. A snapshot is not a freshness or native-process
attestation. Future adapters still must establish result provenance, directory
privacy and process-lifetime custody. No raw-response parser, status execution,
CLI probe, remote read or launch consumer is added by this helper.

These are structural, fake-only proofs, not proof of native login isolation or
permission to launch. A caller must still establish the actual owner, private
directory modes, registry integrity, entitlement/scope/data-class policy,
enabled state, and a trusted vendor probe result. Unknown account identity is
not uniqueness or authentication evidence.

Remaining P1 work: default-home adoption for other harnesses; owner-bound seat probes;
vendor status adapters that never open
credential files; observed metadata and duplicate-account reconciliation;
two-seat native isolation proof including keychain/secret-store/daemon behavior. The later
driver/permission slices must bind this identity at start and every turn. No
HARNESS job, remote enable path, allowance multiplier or routing policy is added
by this foundation.

Salt storage is owner-local only. An existing 0700 directory
chosen by a trusted local owner resolver can be pinned; the store refuses a
symlink root, foreign ownership, permissive modes, linked/non-regular files and
damaged salt instead of repairing them. Reads never initialize identity. An
explicit initialization publishes one 32-byte random salt through a synced
temporary file and a non-overwriting link, under a bounded kernel sidecar lock.
Concurrent cooperating stores share the same value; cancellation while waiting
for the lock does not publish a salt. Paths are anchored to the opened directory
and errors omit them.
The owning user/root are trusted, not sandboxed by this store.

Private salt storage currently supports Linux and macOS; other platforms refuse
until native privacy and locking checks exist. Linux temporary-file tests are
not native macOS/Windows acceptance. Only explicit local CLI init invokes
initialization; metadata reads do not create a registry or salt.

The offline harness.yaml codec preserves other root sections, rejects ambiguous
YAML and unknown seat fields, and re-resolves owner homes through an injected
trusted resolver. A bounded, private atomic writer shares the salt lock and uses
snapshot compare-and-swap to refuse stale updates. Removing a seat removes only
its declaration, never its vendor directory. Registry initialization refuses a
missing salt whenever any existing seat is present; generic salt initialization
also refuses an existing registry. Neither reads nor updates create identity.
The data-ceiling field is only a bounded policy selector here, not an invented
classification ordering or permission decision. Local status fields are
declarations, not trusted evidence of login, scopes or native isolation.

Local configuration-directory preparation is limited to the process owner.
The CLI reuses read-only checks for its registry path and creates a fresh vendor
directory only on explicit terminal-only add. Its identity/home must come from
the trusted owner resolver, not remote input. It opens directories only, refuses symlinked or
foreign/writable ancestors, requires a 0700 leaf and creates missing components
0700 only on an explicit create. An existing leaf is never silently adopted
by create. Read-only validation creates nothing. Neither operation repairs
permissions or deletes anything; a failed create may leave private parents for
the owner to inspect. Revalidation checks the pinned inode and the current
no-symlink path, refusing a replacement or lost privacy. This is not custody for
a later path-based subprocess or proof of native vendor isolation. Unsupported
platforms refuse without creating state. The owner/root remain trusted.

Local-edit helpers use the same snapshot fence before any add creates
directories and again before publishing metadata. Add accepts only declared
fields and starts disabled with unknown auth; it never invents observed plan,
model or account data. Enable rechecks directory privacy but changes only the
local flag, not authentication evidence or permission. Disable and remove remain
available with an unsafe vendor directory, which neither operation opens,
repairs or deletes. A concurrent add losing publication may leave its new
private directory for the owner to inspect; retries do not silently adopt it.
Add and enable require terminal input. This is an interaction guard, not remote
authorization or proof of isolation. No remote route, executed login command or
launch path is registered.

## Local metadata commands (partial implementation)

Use an explicit existing absolute private registry directory under the
unprivileged caller's resolved home; there is no implicit node-state fallback:

```
citadel harness seat init --registry-dir /absolute/private/registry
citadel harness seat list --registry-dir /absolute/private/registry --json
citadel harness seat add example-seat --harness codex --label Example --config-dir /absolute/home/seats/example --registry-dir /absolute/private/registry
citadel harness seat add codex-default --harness codex --label Default --adopt-default --registry-dir /absolute/private/registry
citadel harness seat enable example-seat --registry-dir /absolute/private/registry
citadel harness seat disable example-seat --registry-dir /absolute/private/registry
citadel harness seat remove example-seat --registry-dir /absolute/private/registry
```

The CLI resolves the real unprivileged process owner through the existing owner
resolver's explicit passwd tier, never HOME/SUDO_USER or node credentials. Root,
set-ID execution, unsupported platforms and another owner's declarations are
refused. Registry path components must be owned, non-symlinked and not writable
by other users; a private leaf alone is insufficient. These exact metadata leaves
skip CA/updater/log startup after run-profile
admission; the HPC positive list stays closed. Listing may establish the private
persistent coordination lock but never initializes registry identity. Saved
auth is explicitly labelled a registry declaration, not a fresh vendor probe.
JSON output omits OS usernames, paths and account digests.
Both JSON and table output explicitly mark probe/admission holds. Every Codex
row currently carries `vendor_identity_unknown`, including a row with a saved
digest or signed-in declaration: no trusted live identity adapter exists to
clear it. Other harness rows retain probe/admission-unwired holds. No saved
metadata, local enable or directory count proves account uniqueness, usable
capacity or launch authority.

Disable/remove change only the saved declaration, not any live process or vendor
login. Add starts disabled with unknown auth; only declared entitlement, roots
and ceiling are accepted. The owner is resolved, never supplied by a flag;
observed plan, models, account and auth cannot be set by add. An existing
directory is refused by ordinary add. Enable rechecks directory privacy but proves neither login nor
launch permission.

An explicit terminal-only `add codex-default --harness codex --adopt-default`
binds the owner's existing default Codex directory after read-only directory
privacy checks. It refuses a missing, linked, shared or already-bound path and
never opens a vendor file. The declaration remains disabled with unknown auth
and both probe and admission held. Other harness default homes are not adopted
by this command.

Add prints POSIX-shell human login instructions, never runs them or captures
their output. Environment assignments are single-quoted and generated from the
same allowlist as the environment plan, using the local caller's PATH; inherited
provider credentials and shell startup hooks are excluded. Codex API-key and
Copilot token instructions use vendor stdin, never registry flags; Claude API-key
helper configuration stays a human vendor-settings action. Printed instructions
do not prove that a vendor's keychain, secret store or daemon honors the selected
directory. Native isolation remains an explicit acceptance blocker. An output
error after publication does not roll back metadata or delete the new directory;
the owner should inspect list before retrying. The build and
tests do not authorize running these commands against an actual node.

Printed command references: [Codex authentication](https://developers.openai.com/codex/auth),
[Claude CLI reference](https://code.claude.com/docs/en/cli-reference), and
[Copilot CLI reference](https://docs.github.com/en/copilot/reference/copilot-cli-reference/cli-command-reference).
The Muse entry point follows the dispatched design and remains subject to native proof.
