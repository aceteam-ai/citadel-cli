# CI runner isolation

The pilot supports one concurrent job. `sudo citadel ci-runner provision`
installs two root-owned systemd units. `citadel-ci-firewall.service` is a
required predecessor of `user@<job UID>.service`, so the job account's
lingering user manager cannot start before its egress rules are installed.
`citadel-ci-runner.service` runs the supervisor as root and owns the handoff
socket under `/run/citadel-ci`. The job account is not a member of the
handoff group. The worker checks the socket server's kernel-reported UID
before sending a JIT config.

The supervisor starts Podman commands in transient scopes under the job
account's user slice, with that account's UID and GID. Job commands and their
helpers do not share the root supervisor's cgroup.
The runner slot retains its rootless engine socket for container jobs, so a
job can start sibling containers. At supervisor start and after every slot,
the supervisor kills the whole job user slice, stops the user manager and any
remaining processes with the account or subordinate UID in a real, effective,
saved or filesystem UID field, removes its cron and at jobs, and then wipes its home, runtime and slot work
area. This removes every job-account container, pod, volume, network and image
without running job-controlled Podman configuration during reset. It restores
empty directories and reapplies the firewall directly before starting the user
manager, avoiding a restart of the supervisor's required firewall unit. It
verifies the engine is empty before the
next JIT mint. Disable and removal request the same reset. A failed reset
blocks new slots and remains visible as an unreconciled slot in status.
Provisioning also denies the job account new cron and at submissions. An
existing scheduler allow list that admits the job account stops provisioning
until an operator changes that allow list.

The firewall refreshes on-link interface and route prefixes whenever it is
applied. This blocks LAN peers even when they use public IPv4 or global IPv6
addresses, while preserving DNS access to the configured resolvers.

Operators must reprovision existing pilot nodes to install the new units and
move the handoff socket to the root supervisor. Provisioning resets the job
account and removes its image cache. Review the unit dependency with
`systemctl cat citadel-ci-firewall.service user@<job UID>.service` and check
`citadel ci-runner status` after reprovisioning. Deployment and any host
changes remain operator steps.

## Windows WSL2 slots

On Windows 11 Home, the CI runner imports a dedicated WSL2 distro from a
signed, checksum-pinned release rootfs. The distro disables Windows drive
automount, interop and Windows PATH inheritance in `/etc/wsl.conf`. The host
refreshes the distro firewall with current on-link prefixes and runs its
confinement probe before a slot can be armed. A failed probe blocks the slot.
The controller re-imports the retained image when the supervisor starts,
after a failed account reset and when the module is disabled. Removal
unregisters only the distro whose ownership markers match this installation.

The opt-in Windows host acceptance test in `cmd/ci_runner_wsl_windows_test.go`
requires a disposable, dedicated Windows 11 Home test installation. It refuses
an existing CI distro, needs signed rootfs paths and a preloaded Postgres
image, and never runs in ordinary CI. It provisions, checks a Postgres service
with `docker exec` under the CI account, runs the in-distro account reset to
prove the container is gone, and unprovisions. Supply
`CITADEL_CI_WSL_HOST_ACCEPTANCE=1`, `CITADEL_CI_WSL_ROOTFS`,
`CITADEL_CI_WSL_CHECKSUMS`, `CITADEL_CI_WSL_SIGNATURE`,
`CITADEL_CI_WSL_RELEASE_TAG`, and `CITADEL_CI_WSL_POSTGRES_IMAGE` (a locally
preloaded image with a pinned digest), then run
`go test ./cmd/ -run '^TestCIWSLHostAcceptance$' -count=1`. The test does not
pull an image or publish a service port. Never run it on a production node. Record the
test result and a separate real CI job using `docker exec` against its
Postgres service in the issue before claiming real-host acceptance.

The supported service-container path is `docker exec` against the service
container. `ports:` with `localhost` service access is not supported by the
current rootless slot network, and a workflow requiring that pattern must not
be scheduled onto this pool.
