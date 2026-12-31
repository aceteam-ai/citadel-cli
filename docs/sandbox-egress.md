# Sandbox egress allowlist (citadel-cli#2536)

Agent task sandboxes may reach a short per-task list of host names, such as a
git forge and package registries, and nothing else. This document covers the
first slice: the node-local filtering proxy in `internal/sandboxegress`.

## What the proxy decides

`sandboxegress.ParseAllowlist` owns what an allowlist entry may be: an exact DNS
name or a `*.name` wildcard below a name with at least two labels. Address
literals, ports, schemes, paths and more than `MaxAllowlistEntries` entries are
refused without echoing the entry.

`sandboxegress.Proxy` serves CONNECT only. For each attempt it checks, in order:
the CONNECT host is on the allowlist, the port is allowed (443 unless the
caller passes `Options.Ports`), a tunnel slot is free, the name resolves, and
every resolved address passes `egresspolicy.Policy`, the same address list the
co-browse egress guard, the VM slot network and the CI slots use (private,
CGNAT and mesh, link-local and metadata, loopback, this machine's own
networks). A name with any refused answer is refused outright. The proxy then
dials the checked address, never the name. Plain HTTP is refused.

Every attempt produces one `Record` (host reduced to host-name characters,
port, verdict, a reason from a closed set, bytes each way for an allowed
tunnel). `RunLog` is the bounded, memory-only collector whose `Summary` is
meant for the sandbox run record.

## Not built yet

- The `egress_allowlist` field on the container create job. The typed
  container protocol is shared with the platform through a pinned wire fixture,
  so the field lands only together with the platform task schema.
- Starting a proxy per sandbox, a sandbox network that can reach only that
  proxy, and writing `RunLog.Summary` into the run record.

Until then every container is created with network `none`, and a create
without an allowlist must keep that behavior.
