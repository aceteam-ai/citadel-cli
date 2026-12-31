# Mobile mesh engine

Shared Go core for iOS and Android, using the repository's pinned `tailscale.com`
version. It does not import the node runtime or change the node binary.

Create a `Config` with the trusted enrollment service's HTTPS control origin,
call `ApprovePeer` for each authorized mesh address and TCP port, and pass it to
`New` with platform callbacks. Approvals are copied and cannot widen a running
session. IPv4 and IPv6 addresses each consume one of the 16 approval slots.

`Start(joinKey)` begins enrollment with a transient in-memory key. State and
preferences use an in-memory store; no state directory, local API, logger,
inbound application service, exit node or subnet router is created. The key is
passed directly to LocalBackend and is never saved in preferences or returned
in errors. Stop destroys the control client and its in-memory state. Durable,
platform-encrypted identity storage is a later native integration concern.

Bindings **must** use these Tailscale build tags:

```text
ts_omit_peerapiserver,ts_omit_logtail,ts_omit_netlog,ts_omit_dns
```

`Start` fails before allocating resources if these features were not omitted.
No process environment variables or node defaults are changed. In the dedicated
mobile Go runtime, one session sets a soft 24 MiB Go memory limit and restores the
previous limit on stop. This is a GC target, not a physical footprint guarantee.

## Platform adapter

- `SetRoutes(localAddresses, hostRoutes)` receives newline-separated prefixes.
  Apply them synchronously to the platform VPN and return an error on failure.
  Only approved `/32` and `/128` routes covered by the core's route set are sent.
  Empty arguments remove tunnel settings. DNS and ordinary traffic stay with
  the operating system. Callbacks must return promptly and must not reenter
  lifecycle methods. Serialize native settings updates with provider shutdown.
- Feed outbound IP packets with `WritePacket`. It copies the packet. On
  `ErrWouldBlock`, pause native TUN reads and retry; do not spin or accumulate an
  unbounded native queue. Packets must fit the fixed 1280-byte MTU.
- Drain inbound packets with `ReadPacket` into an MTU-sized buffer. Stop releases
  blocked reads and core writes. Check its error and retry platform route
  cleanup on failure. Both packet rings have 64 slots, reserve about
  160 KiB total, wipe consumed buffers, and never grow a pool under congestion.
- Only TCP to the approved address and port can leave. Only replies to bounded,
  recently initiated flows can enter. Fragments and IPv6 extension headers are
  rejected. LocalBackend also applies the coordination server's packet filter.
  Broad peer advertisements cannot become WireGuard allowed IPs.
- Backend Running reports `node unreachable` until platform settings succeed and
  a certificate-pinned target probe calls `ReportReachable(true)`. A failed
  probe calls `ReportReachable(false)`. Backend stop, control errors and network/control health failures report
  `offline` and block forwarding until recovery. A confirmed node-removal health
  notification revokes automatically. Enrollment's revocation notification also
  calls `Revoke`, which
  closes the engine and prevents restarting that instance.

The packet TUN is also the fake TUN: tests drive the same bounded queues without
creating a system interface. Platform integrations still need to protect outer
sockets from their VPN (Android `protect`, iOS excluded transport), handle network
changes, and authenticate enrollment/approval inputs. The server must supply
an ACL-limited peer map; this package bounds its approval and flow maps and
restricts lazy WireGuard peer configuration, but does not rewrite upstream
control-plane map storage.

## Focused verification and remaining gates

```sh
go test ./mobile/meshengine
go test -race -tags ts_omit_peerapiserver,ts_omit_logtail,ts_omit_netlog,ts_omit_dns ./mobile/meshengine
```

The tagged tests construct the real LocalBackend and wgengine over the fake TUN
with a fake control client. Other tests cover lifecycle, route callbacks, scope
filtering, flow/peer limits, queue backpressure and shutdown.

Direct-only transport enforcement is tracked separately in #2853. Native
XCFramework/AAR packaging, OS consent and TUN integration are separate slices.
This package does not establish release readiness: cold joins, large ACL-limited
maps, sustained traffic, handoffs and reconnects must measure **under 40 MiB peak
for the whole iOS extension on supported hardware** before release. Neither the
soft Go limit nor the queue bound proves that device gate.
