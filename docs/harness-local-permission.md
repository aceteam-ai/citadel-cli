# Local harness permission checkpoint

Refs #1735. This is a local saved-setting checkpoint, not a working harness
relay or completed issue acceptance.

`permissions.yaml` gains an independent `harness` boolean, default off for a
new, missing, older or malformed configuration. `citadel permission harness
enable|disable` changes only this setting and writes a fixed audit log entry.
The command uses the enrolled node's existing machine-convergent permissions
directory. It refuses unreadable or malformed policy rather than rewriting it
from defaults, and saved policy retains its existing private-file behavior.

`citadel permission` reports the saved setting and explicitly says execution
is not wired. The Control Center's Built-in Services panel also shows a
read-only Harness row with saved enabled/disabled state, the same execution
qualification, and local CLI guidance. Enter and Space on that row do not write
the policy. Reopening the panel reloads the saved value. It does not count as an
enabled service in the existing summary.

Enabling the saved setting does not start a process, register a job, grant Shell,
open a listener or clear owner, identity, profile or isolation requirements.
Shell, console, desktop, files and every other permission remain independent.

The current whole-policy Control Center writer cannot edit this setting and
preserves its current value instead of restoring an older snapshot. Existing
generic toggles do not gain a harness option. Applying the restrictive setup
posture clears it along with the other interactive access settings. No remote
enable field or remote configuration path is added. Heartbeat advertisement and
an editable Control Center control remain future integration, not evidence of a
live capability.

## Supplied profile contract

`harnessdriver.ParseProfiles` adds an **unwired candidate** for supplied profile
YAML. It does not open `harness.yaml`, read permissions, resolve an OS user,
inspect a workspace or construct a native request. A parsed profile is content,
not file-owner proof, admission or permission to launch.

The version-1 document requires `version` and a nonempty `profiles` sequence.
Each profile declares `name`, `harness`, `workspace_roots`, `mcp_profile`,
`approval_timeout_seconds`, `quota_shown` and `os_user`. No field is silently
defaulted. The current subset supports only `codex` and an `empty` MCP profile;
it cannot inherit a user's MCP configuration. The declared quota-display boolean
does not grant probe or account access.

Inputs are limited to 64 KiB, 32 uniquely named profiles, eight unique roots
per profile, 2,048 YAML nodes and ten traversal levels. Names are lowercase
aliases of at most 64 characters; OS-user text is bounded to 128 bytes. Approval
timeouts are integer seconds from 1 through 3,600. Root text is bounded to
4,096 bytes and must be canonical absolute **native-style** path metadata, not
a volume root. These are conservative syntax restrictions, not cross-platform
path translation or proof of actual filesystem identity. No file contents or
directory metadata are read. Symlinks, junctions, mounts and owner boundaries
remain unverified.

Unknown or duplicate fields, unsupported harnesses/MCP profiles, missing fields,
YAML anchors/aliases, custom tags, multiple documents, scalar coercions and
control/replacement characters in user/root text are refused atomically with a
finite error. Explicit string/integer/boolean tags prevent YAML coercion such
as a numeric user or `yes` display setting. No partial profile set escapes.

The immutable set returns sorted names and owned root slices. Explicit fields
and names are configuration content and must not be logged as safe diagnostics.
Generic formatting and JSON serialization redact profiles, while parse errors
do not retain supplied content. Concurrent lookups do not mutate retained state.

## Private profile-file reader checkpoint

`harnessdriver.LoadPrivateProfiles` is an unwired local reader. On Linux and
macOS it opens only the fixed `harness.yaml` leaf, relative to an opened
directory descriptor. The supplied directory must be canonical and absolute;
its final component cannot be a symlink. Descriptor checks require directory
mode 0700 and file mode 0600, both owned by the process's effective user, with
no extra special mode bits. The file must be regular and have one hard link.
The fixed leaf is opened without following symlinks and without blocking on a
FIFO. Private descriptor metadata is checked before reading and again before
returning a result. A directory pathname replacement after acquisition cannot
redirect the leaf lookup.

Reads are limited to the parser's 64 KiB bound plus one overflow-detection byte.
Empty, oversized, unreadable or unsupported files return no profile set. Valid
bytes still pass through the full supplied-document parser. Missing files or
directories are not created or repaired; content and modes are never written.
File errors retain no path, OS error text or supplied content. Other platforms
refuse rather than treating Unix mode bits as equivalent to their native ACLs.
Linux fixtures exercise acquisition; macOS compilation alone is not native
runtime acceptance, and Windows private-file support is not implemented.

The caller must independently establish the authorized owner and the intended
owner-local directory. Intermediate directory selection is not pinned or
verified by this helper, and effective-user ownership is not proof that the
profile's declared OS user owns a vendor login. This is a bounded read, not an
atomic snapshot against a cooperating owner editing its own file. Workspace
roots remain unverified syntax. No production caller, native process, directory
discovery, credential access, permission grant or admission is added.

## Remaining acceptance

The typed job dispatcher, per-job local-disable checks, first-party remote
enable with pairing and step-up, owner/seat binding, live profile integration, declared sessions,
pending human approval correlation and process lifetime are not implemented
here. They must be implemented and reviewed with the unfinished driver before
any live operation. The permission bit is not an authorization decision on its
own, and the checkpoint creates no remote tool or admission surface.

Profile integration still needs authorized owner-local directory selection,
Windows private-file validation, safe root/workspace resolution and native
isolation, reviewed code-table request construction, and binding to the
authorized owner and driver. The parser and unwired file reader establish none
of those. No production caller is wired.

Tests use only synthetic temporary policies, an injected directory resolver and
a simulated terminal with an in-memory policy.
No actual node settings, vendor process, credential store, live session or
service is read or changed. Full live acceptance remains held.
