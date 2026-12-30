# Dedicated user for unlocked browser profiles

Status: design decision required for the remaining part of citadel-cli#2597.

## Current boundary

On Linux, saved-profile sessions use the private browser debugging pipe. The
host runner starts the browser executable directly, passes only the pipe's two
child descriptors, and closes its copies after launch. A failed pipe launch
cannot fall back to a TCP debugging port. Throwaway sessions can still use TCP.

The decrypted profile working directory is private to the worker's Unix user,
but the worker and browser run under that same user. Another process with that
user identity can read the directory or inspect the browser. For this reason
`platform.ProfileIsolation` reports `none` on every OS. The pipe alone does not
justify `pipe_and_user`. Root access to the node remains outside this threat
model.

## Install modes that affect the decision

The Linux host runner in `internal/platform/cobrowse_runner.go` launches both
Xvfb and Chromium. `internal/platform/cobrowse_session.go` materializes the
profile before launch and seals it after the browser and its helpers stop.
Ownership must work for both directions, including crash recovery.

The repository has several worker install paths. `install.sh` creates a
dedicated unprivileged worker account and runs a systemd user service. The
`internal/service/systemd.go` manager can install either a user unit or a
system unit whose account is selected at installation. `cmd/worker_cmd.go`
documents per-user background workers on other platforms. An unprivileged
worker cannot create another system account, change the owner of its working
directory, or launch a process under an unrelated account by itself.

The current worker also decrypts and reseals the profile. Giving it ordinary
read permission on the browser-owned working directory would give every
process with the worker UID that same permission. Moving only the browser
process to another UID does not meet the second-process acceptance test.
The worker holds the pipe and unlock material in memory, so the design must
also address same-UID process inspection of its file descriptors and memory.

## Decision needed before implementation

Choose the Linux deployment modes that may claim `pipe_and_user` and the
privileged component allowed to provision the browser account, transfer
profile custody, and launch the browser. The following choices have different
security and rollout costs:

| Choice | Consequence |
| --- | --- |
| Support only a root-managed Linux service | A narrow first rollout, but an existing unprivileged worker still needs a separate trusted launcher. A root worker itself cannot be isolated from another root process. |
| Add a root-installed launcher for unprivileged workers | Can cover the existing systemd user service, but needs a reviewed local authorization protocol. Unix UID checks alone cannot distinguish the worker from another process using that UID. |
| Defer the dedicated user | Keep reporting `none` and retain the local access warning. The current private pipe remains useful without overstating isolation. |

No installer or launcher should be added until this choice and its trust
boundary are approved. A general-purpose privileged command runner would be
too broad for the browser custody operation.

## Contract for the implementation slice

1. Provision a separate, unprivileged browser identity only through the
   selected install path. Verify its ownership and refuse unexpected account
   reuse. Never silently switch a saved-profile session back to the worker UID.
2. Keep the decrypted working directory at mode 0700 under the browser
   identity while the browser can use it. A trusted component outside the
   worker UID must materialize and seal the directory; granting the worker
   UID read access would defeat the stated goal. Resolve paths under a
   trusted base without following attacker-controlled links. Define how
   unlock material reaches that component without exposing it to peers.
3. Keep the existing pipe requirement. Pass its descriptors only to the
   browser executable, not Xvfb, launcher scripts, or unrelated children.
   Tear down the browser and its helpers before sealing or removing the
   working directory.
4. Report `pipe_and_user` only after the launch has proved both the private
   pipe and distinct browser ownership. Report `none` on unsupported install
   modes and on macOS and Windows. Refuse a profile launch if it was advertised
   as isolated but either boundary cannot be established.
5. Test the actual process identities and directory access with a second
   process running as the worker user. It must fail to read the unlocked
   profile. Test a real browser session for the existing action set and for
   absence of a listening debugging port. Include failure and crash recovery
   paths, descriptor inheritance, process inspection, and capability accuracy
   in the test matrix.

The capability must describe the isolation actually established for a
session. Until the supported install mode and launcher are settled, the
current `none` report is the safe value.
