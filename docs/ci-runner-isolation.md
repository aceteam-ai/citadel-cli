# CI runner isolation

The pilot supports one concurrent job. `sudo citadel ci-runner provision`
installs two root-owned systemd units. `citadel-ci-firewall.service` is a
required predecessor of `user@<job UID>.service`, so the job account's
lingering user manager cannot start before its egress rules are installed.
`citadel-ci-runner.service` runs the supervisor as root and owns the handoff
socket under `/run/citadel-ci`. The job account is not a member of the
handoff group. The worker checks the socket server's kernel-reported UID
before sending a JIT config.

The supervisor starts Podman commands with the job account's UID and GID.
The runner slot retains its rootless engine socket for container jobs, so a
job can start sibling containers. At supervisor start and after every slot,
the supervisor removes every job-account container, pod, volume, network and
image; terminates the job account's user manager and processes; wipes its
home, runtime and slot work area; restores empty directories; and starts the
firewall before the user manager. It verifies the engine is empty before the
next JIT mint. Disable and removal request the same reset. A failed reset
blocks new slots and remains visible as an unreconciled slot in status.

Operators must reprovision existing pilot nodes to install the new units and
move the handoff socket to the root supervisor. Provisioning resets the job
account and removes its image cache. Review the unit dependency with
`systemctl cat citadel-ci-firewall.service user@<job UID>.service` and check
`citadel ci-runner status` after reprovisioning. Deployment and any host
changes remain operator steps.
