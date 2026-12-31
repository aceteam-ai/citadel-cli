# Command test path fixtures

Refs #1468 and #1356. This slice redirects default host-state discovery; it
does not make the entire command suite a native-free or OS-sandboxed suite.

`network.OverrideStateDirectoriesForTesting` installs immutable node and
machine-config directories before `GetStateDir` constructs any production
inputs. `GetNodeConfigDir` still derives the parent of that state directory.
Machine-pointer operations use the fixture machine directory; reconnect
manifest discovery uses only the fixture node manifest. Fixture state creation
does not look up or chown to a real service account.

`platform.OverrideConfigDirectoryForTesting` similarly redirects `ConfigDir`
and its candidate enumeration to one fixture, before root/sudo/Windows discovery.
`platform.OverrideHomeDirectoryForTesting` redirects `HomeDir`, including named
and sudo-user lookups, before consulting environment variables or the account
database. The command package's former direct `os.UserHomeDir` callers and the
CLI log sink use this seam. Platform home fallbacks (including desktop paths)
also use it. A source audit test prevents reintroducing direct OS-home calls in
the command/default-log files. Cache and workspace path selection is separated
from directory creation so tests can check the destination before writing.

Internal packages now use `platform.UserHomeDir`, a function with the same
signature as the OS resolver that delegates to the scoped `HomeDir` seam. A
saved function reference consults the current provider when called; it does not
capture a path during package initialization. This covers jobs, app/instance
state, cache accounting, device services, network fallback, SSH sync, storage,
RAG, updater state and the remaining internal OS-home callers. The sole direct
OS-home call is the production fallback inside `platform.HomeDir`.

The repository source audit parses production Go files from the root and all
top-level packages, including `services/`, `cmd/`, `internal/` and platform
variants. It excludes `_test.go`, `testdata/`, `vendor/`, `node_modules/` and
hidden directories; checked-in Go source in the patched dependency modules
remains included. It rejects raw OS-home calls or saved function references
through normal or aliased imports, allowing only the fallback in
`internal/platform/platform.go`'s `HomeDir`. Coverage checks require the command,
internal and services trees, and a synthetic tree proves root/new-package
bypasses are caught and included parse errors fail. Package fixtures and a
command-level table check owned defaults before reads/writes under changed
HOME/USERPROFILE. App,
instance and SSH-sync tests exercise real temporary-file writes; SSH sync uses
only an explicit loopback `httptest` server with synthetic entries. Device
service tests resolve paths without installing or starting anything.

The podman provenance marker has its own scoped directory input. Production
still uses `/etc/citadel/rootless-worker-user`; fixtures choose an existing owned
directory before marker reads or writes. Root ownership, directory mode,
exclusive creation and marker-content checks remain unchanged. The fixture
writer test supplies a verifier for its temporary directory; production always
uses the original root/mode verifier. Provenance tests use a read-only core
separate from the native account/group/sudo audit and never provision users.

There is no environment switch. With no explicit override, existing production
resolution, pointer precedence and ownership behavior are unchanged.

Installers require absolute, existing, non-symlink leaf directories. The caller
must own the fixtures: validation does not prove ancestor-symlink absence, UID
ownership or resistance to hostile writers. Explicit arbitrary paths passed to
other APIs are not rewritten. This is dependency injection, not access control.

## Lifetime

Install providers before path-dependent work. Serialize scope changes; readers
use atomic immutable snapshots. Join all users and close open handles before
restoring a scope or deleting its directories. Nested scopes restore in reverse
order. Restoration is idempotent; an out-of-order restore fails and leaves the
current provider installed. A failed installation leaves the previous provider.

Command `TestMain` creates private fixtures, installs state/config/home/marker
providers and checks their selected paths before any default-path effect, then
wires credential/passcode hooks and constructs the diagnostic registry. On exit it
closes the CLI log handle, restores providers and removes the root. If provider
restoration fails, it retains the directories and exits unsuccessfully.
It first refuses a non-nil diagnostic registry, so a direct `init` assignment
cannot be hidden by later once-only construction.

The network package's `TestMain` independently installs owned node/machine
directories for its existing default-getter/state tests. Before running tests it
checks pointer and state selection, before any test can write through them.
Positive-control tests likewise check computed paths before invoking pointer
writes or state creation/deletion. The command tripwire seeds the pointer file
directly in its known fixture directory rather than trusting the writer under
test to choose that directory.

The legacy diagnostic registry no longer reads permissions or captures an index
path in package `init`. Its once-only construction happens at diagnostic job
execution, or explicitly after fixture setup in `TestMain`. Handler construction
takes permission/index inputs explicitly; live shell permission and strict
passcode callbacks retain their per-job behavior.

Tests that need a different HOME use `useCmdFixtureHome` to install all four
scoped paths.
Changing HOME alone cannot disable the process guard. The helper deliberately
does not create `~/citadel-node`: manifest tests must retain their absence oracle
for an explicitly selected alternate node. Logs close before scope restoration
and before the owning `TempDir` cleanup.

## Verification and remaining scope

Regression fixtures include discovery tripwires, actual credential clearing and
network-state deletion with unchanged foreign temporary sentinels, reconnect
manifest selection, invalid installs, ordered restoration and concurrent path
readers. They use synthetic temporary data, never a real enrolled node.

Command tests that discover and run host-installed native tools (Chromium,
ffmpeg, ffprobe, setsid, transient systemd scopes, systemd-analyze) skip unless
`CITADEL_CMD_NATIVE_TESTS=1`; an installed binary alone no longer enables them.
`requireCmdNativeOptIn` must run before any tool discovery, and
`TestCmdNativeTestsRequireExplicitOptIn` parses every command test file (all
build tags) and fails when a discovery call is not preceded by it. A job that
wants these tests sets the variable explicitly. Tests that run owned fixture
scripts through `/bin/sh` or `bash`, and the re-exec helpers, are not covered by
this opt-in.

Optional bash/process tests still exist. A child process does not
inherit Go's in-memory overrides. Whole-command local execution therefore remains
held pending independent review, opt-in coverage for the shell/process and
re-exec helpers, and the host-reader inventory work in #1468. Raw environment overrides (including
HF/XDG/Windows app-data paths), named account/UID lookups outside `HomeDir`,
explicit caller paths, native OS roots and optional processes are not
intercepted by the home seam. Their existing production precedence is retained;
tests must explicitly own their inputs. This change does not qualify all host
I/O or make the command suite safe for local execution. This draft does not
authorize real node configuration inspection/restoration, service operation,
model work or activation.

`internal/network/state.go` and `internal/update/state.go` retain matching
`getUserHomeDir` error fallbacks. On Unix, a failed `platform.UserHomeDir()` call
falls back to a raw `HOME` read. On Windows, non-empty `LOCALAPPDATA`, then
`APPDATA`, take precedence; only then is the shared home resolver attempted,
and an error falls back to raw `USERPROFILE`. These reads are outside the AST
audit's raw `os.UserHomeDir` rule and preserve production selection policy.
An installed, validated home fixture returns successfully, so it avoids the
HOME/USERPROFILE error branches, but does not override the earlier Windows
app-data selectors. Tests of those branches must explicitly own all environment
paths; these seams alone do not qualify them for local execution.
