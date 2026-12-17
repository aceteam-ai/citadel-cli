# Design (Spike): In-Process Mesh Service Relay — exposing localhost services on the mesh

Status: **SPIKE COMPLETE — recommendation: GO for a minimal v1** (design doc +
test-only verification harness; no production code in this change). Issue #502,
part of the Hermes epic (aceteam#5399). Cross-refs: aceteam#5399,
citadel-cli#787 (egress relay), #786 (`citadel socks`), #1055 (`citadel ingress`),
#1289 (serviceborrow), #1068 (verified-identity tightening), #286 (explicit-IP
mesh binds).

## 0. Scope

The spike asks for: a prototype relay (`tsnet.Listen(mesh) → proxy → localhost:<port>`)
over configurable mesh-port pairs, a throughput/latency assessment vs system-mode
direct binding, an auth decision (ACL isolation vs. own authn layer), a container
angle (bridge/compose consumption without a kernel TUN), and a go/no-go.

This document delivers the design and findings. What was and was not executed in
this authoring environment is stated honestly below:

- **No live-mesh measurement.** End-to-end WireGuard throughput/latency numbers
  against a system-mode kernel TUN require two enrolled nodes against a live
  coordination server; the authoring lane ran offline with no credentials. §5
  gives the first-principles path analysis, the two-node measurement plan, and
  the explicit falsification criteria.
- **No production code was committed.** The issue's deliverable is explicitly
  "findings + go/no-go design doc, not production code", and every non-trivial
  piece of the runtime already exists in-tree (§2). A test-only spike harness
  (`services/mesh_relay_spike_test.go`) exercises the minimal stdlib accept →
  same-owner gate → loopback dial → bidirectional `io.Copy` pump (including
  SigV4 byte preservation) and pins §3.2's target/port validation contract and
  example pair against `services/ports.go`.

## 1. Problem statement

On embedded (default) nodes citadel joins the mesh with userspace tsnet
(`internal/network/` wraps `tsnet.Server`; CLAUDE.md "Embedded Network (tsnet)").
The node's mesh IP has **no kernel interface**, so nothing outside the citadel
process can bind it: `docker -p <mesh-ip>:...` cannot work. This is already
documented where it bit us once — `internal/storage/gateway.go:49-54`:

> "It is also not bound to the node's mesh IP: that address is a userspace-tsnet
> virtual IP with no kernel interface, so `docker -p <mesh-ip>:...` cannot bind
> it. Mesh reachability for S3 needs a TCP-preserving relay (a path-rewriting
> gateway route would break SigV4, which signs host+path); that is deferred
> past M1."

Consequences today: the VersityGW S3 gateway (`127.0.0.1:8206`,
`services.StorageHostPort`) is loopback-only; node↔node file transfer and
mesh-mounted workspaces have no generic path. tsnet already exposes in-process
`Listen`/`ListenTLS`/`Dial` (`internal/network/server.go:491-526`), and per-org
Headscale ACLs already permit intra-org node↔node traffic — the mesh transport
is not the missing piece. The missing piece is a generic, operator-configurable
**TCP relay**: bind a mesh port, forward bytes to a localhost port.

## 2. What already exists (the spike's real finding)

The relay is mostly already built, in pieces:

| Piece | Where | Relevance |
|---|---|---|
| Mesh listeners | `network.Listen` / `ListenTLS` / `Dial` (`internal/network/server.go:491-526`) | The relay's mesh side is one call. |
| Explicit-IP mesh bind | `network.ListenVPN` (`internal/network/singleton.go:267`) | Binds the node's assigned mesh IP, not `:port` — required for reliable tsnet listener matching (#286). The relay MUST bind through this, never `:port`. |
| Mesh-only TCP relay with auth | `internal/egressrelay` + `cmd/egress_relay_server.go` (#787) | A mesh-facing relay that authorizes every inbound conn via verified same-owner mesh identity BEFORE protocol bytes run, with `MockIdentityResolver` for tests. The auth shape of v1 verbatim. |
| Listener lifecycle at worker start | `cmd/work.go:2647-2650` (`startEgressRelay`), `cmd/egress_relay_server.go`, `cmd/egress_relay_serve.go` | Exact template: resolve config → bind mesh-only via `ListenVPN` → serve until signal. |
| Persisted config | `internal/config/egress_relay.go` (`egress-relay.yaml`) | Template for `mesh-relay.yaml` (pairs list + enable flag). |
| Mesh & host port registry | `services/ports.go` (`EgressRelayPort = 7861`, `ReservedCitadelPorts`, `ClaimedHostPorts`, `LaneUnavailableHostPort`, `cmd/connect_dispatch.go:7`) | New mesh ports and relay targets must respect `ReservedCitadelPorts` and dodge claimed host ports, the 8100-8199 apps-catalog range, the 8200+ module block, and instance/app-pod ranges. |
| Client-side forwards | `cmd/proxy.go` (local port → fixed peer:port over mesh), `cmd/socks.go` (#786) | The consumer half already exists; a relay makes the *provider* half symmetric. |
| Generic service borrowing | `internal/serviceborrow` (#1289) | Proves the "advertise a service on the mesh, same-owner gate, typed errors" contract — `serviceborrow.Decide` already codifies the #1068 non-empty `StableID`/`OwnerID` rule. |
| Verified peer transport | `internal/meshtransfer` (cert pinning over verified mesh dial) | If the relay ever needs to trust a specific peer (not just any same-owner peer), this is the pattern. |
| In-process public reverse proxy | `cmd/ingress.go` (#1055), `internal/ingress` | Proves the "tsnet-joined process fronts a service with injected seams, fully testable under `go test` without a live mesh" architecture. |

**Finding:** the only genuinely new code for v1 is (a) the port-pair config
schema and validator, (b) the accept-loop that dials loopback and pumps bytes,
and (c) the CLI/config surface. All three have in-tree templates. That is the
main argument for GO: this is glue over three proven patterns, not a new
subsystem.

## 3. Proposed v1 design

### 3.1 New package: `internal/meshrelay`

Standalone by design (mirrors `internal/egressrelay`, `internal/serviceborrow`,
`internal/ingress`): stdlib-only, never imports `internal/network`. Injected:

- `Listener` factory (production: `network.ListenVPN`; tests: `127.0.0.1:0`),
- `DialLocal func(ctx context.Context, addr string) (net.Conn, error)` (tests: a loopback server),
- `IdentityResolver` — same shape as `serviceborrow.IdentityResolver` (including
  `StableID` and `OwnerID`), production wired to `network.WhoIsPeer` through the
  cmd layer.

Core loop per accepted connection, in order:

1. Resolve remote address → verified peer identity; refuse unless
   `SameOwner && StableID != "" && OwnerID != ""` (the #1068 "empty id means
   unverified → refuse" rule enforced by `serviceborrow.Decide` — egress-relay
   predates it, meshrelay must not).
2. Look up the fixed loopback destination of the listener's own mesh port in the
   validated pair table (each listener maps to exactly one pre-validated
   loopback destination — no client-chosen destination, so a peer cannot steer
   where the relay dials; contrast #787 where the peer chose the CONNECT target).
3. Dial the pinned loopback destination; on failure, close.
4. `io.Copy` both directions with half-close propagation and idle timeout; TCP
   preserves `Host` + path + header bytes end-to-end, so SigV4-signed requests
   (the S3 case) survive untouched — precisely the property
   `internal/storage/gateway.go:49-54` requires for mesh S3.

TLS: the mesh transport is already WireGuard-encrypted, so plain `Listen` via
`ListenVPN` is correct for v1. `ListenTLS` is reserved for services that must
present a certificate in-band (e.g. an endpoint that clients verify by TLS
hostname); it is an optional per-pair flag, not a global mode.

### 3.2 Config

`mesh-relay.yaml` in the node config dir (template: `internal/config/egress_relay.go`):

```yaml
enabled: false
pairs:
  - mesh_port: 7870        # clear of ReservedCitadelPorts and dynamic/module ranges
    target: 127.0.0.1:8206 # loopback only: VersityGW S3 (services.StorageHostPort)
```

Default OFF (same posture as #787). Env override only if operators need it; v1
can ship config-file-only to keep the surface small.

**Target and pair validation is a hard requirement, not advisory.** Both the
config loader (`work` / `serve`) and the CLI write paths (`set` / `enable`) MUST
unconditionally reject a configuration unless every pair satisfies all of the
following:

1. **Loopback-only target + port range check.** `target` MUST parse as
   `host:port` with an explicit TCP port in `1..65535` (port `0` and out-of-range
   ports rejected), and `host` MUST be a literal loopback IP (`127.0.0.1` or
   `::1`, canonicalized without IPv4-in-IPv6 ambiguity) — or, if `"localhost"`
   is accepted, resolved before dial with *every* answer verified loopback and
   pinned at dial time (the `egressrelay.PolicyDialer` pattern, preventing DNS
   rebinding). Wildcard (`0.0.0.0`, `::`), LAN (RFC1918/RFC4193), link-local,
   Docker-bridge, and mesh CGNAT (`100.64.0.0/10`) targets are hard-rejected:
   the relay exists solely to publish a local loopback service, and any
   non-loopback target would silently create a second egress/LAN-forward path
   that bypasses `#787`'s egress-relay policy.
2. **Rejection of `ReservedCitadelPorts` and the relay's own mesh port on
   `target`.** `target`'s port MUST NOT appear in `services.ReservedCitadelPorts`
   (gateway/status `8080`, gateway-HTTPS `8443`, control-mTLS `8444`, terminal
   `7860`, egress-relay `7861`, VNC `5900`/`6080`, deskstream `5910`, cobrowse
   `5911`, LiveKit `7880-7882`, wyze-bridge `8554`) — with no override flag — so
   the relay can never expose Citadel's own internal or control listeners over a
   raw TCP port bypassing their dedicated auth/mTLS/passcode gates (aligning with
   #2361's own-service-port refusal in the egress relay). `target`'s port MUST
   also NOT equal any configured `mesh_port` in `pairs` (including the pair's
   own `mesh_port`), preventing self-forwarding loops.
3. **`mesh_port` range and collision check.** `mesh_port` MUST be in `1..65535`,
   unique across `pairs`, not in `services.ReservedCitadelPorts` or
   `services.ClaimedHostPorts()`, and clear of every port/range reported by
   `services.LaneUnavailableHostPort` (`services.ServiceHostPorts` / `8200+`
   module block, `8100-8199` apps catalog range, `18800-18899` BYOC instance
   range, `18900-18999` hosted-app pod range, `SGLangHostPort`, and
   `OllamaHostPort`).

**Loopback-trust warning (operator-facing).** Many local services use a
`127.0.0.1` bind as their *entire* access-control boundary: Citadel's managed
inference engines in `services/ports.go` (`llamacpp` `8200`, `vllm` `8201`,
`gotenberg` `8209`, `voice-clone` `8215`, etc.), debug ports such as CDP
(`8208`), and ad-hoc local admin listeners perform **no authentication of their
own** and trust any caller that can reach host loopback (unlike VersityGW on
`StorageHostPort` `8206`, which authenticates requests with SigV4 credentials).
Publishing a loopback target through the relay widens its reachability from
"processes on this host" to "every verified same-owner node on the mesh". The
relay's verified same-owner gate (§3.1) authenticates *peer node ownership*, not
application-level user or request credentials. Consequently, targets that rely
solely on loopback for authorization (unauthenticated engines, debug sockets,
session-cookie or path-based local admin endpoints) MUST NOT be paired unless
mesh-wide same-owner access is explicitly intended. `citadel mesh-relay set` and
`citadel mesh-relay enable` MUST print this loopback-trust warning, and
`citadel mesh-relay status` MUST flag any pair targeting a known unauthenticated
`services.ServiceHostPorts` listener.

### 3.3 CLI and lifecycle

- `citadel mesh-relay status|enable|disable|set <mesh_port> <target>|remove <mesh_port>`
  (mirror `cmd/egress_relay.go`).
- Listener starts with `citadel work` when enabled (mirror
  `cmd/work.go:2647-2650`), plus `citadel mesh-relay serve` for standalone /
  containerized relay mode (mirror `cmd/egress_relay_serve.go`).
- Config writes are validated *before* persistence: `set` and `enable` run every
  §3.2 check (loopback-only target, `1..65535` port range on both ports,
  rejection of `services.ReservedCitadelPorts` on both `target` and `mesh_port`,
  rejection of any `target` port matching a configured relay `mesh_port`, no
  claimed/catalog/module/instance/app-pod `mesh_port` collision, and no
  duplicate `mesh_port`) and fail closed with a typed validation error rather
  than writing a file that `work`/`serve` would later refuse. `work`/`serve`
  re-run the exact same validator on load so a hand-edited `mesh-relay.yaml`
  cannot bypass the CLI checks, and `status` surfaces any validation error
  loudly instead of half-applying a broken file.
- `set` and `enable` print the §3.2 loopback-trust warning (calling out the
  widening from host loopback to all same-owner mesh peers, with an explicit
  notice when `target` matches a known no-auth `ServiceHostPorts` entry), and
  `status` marks unauthenticated-target pairs in its table output.

### 3.4 Explicitly NOT in v1

- UDP relays (tsnet `Listen` is TCP-only in our usage; S3/file workloads are TCP).
- Client-chosen destinations (that would be `citadel socks` server-side, already
  covered by #787 — do not conflate the two).
- Path rewriting or HTTP-aware routing (breaks SigV4; byte-preservation is the
  core requirement).
- Bandwidth shaping, quotas, metrics beyond the audit log line per connection
  (peer node/owner id, mesh port, target, bytes, duration).
- Cross-org serving (ACLs already confine reachability to the org; the
  same-owner gate makes that double-keyed).

## 4. Auth decision (spike question)

Options considered:

- **(a) ACL isolation suffices.** Org-scoped ACLs mean only same-org nodes can
  reach the mesh port at all. True today — but the repo has repeatedly decided
  ACL-only is not enough for a *relay* primitive: #787 requires verified
  same-owner peers even though ACLs already scope reachability, and #1068
  tightened that to "empty stable/owner id means unverified → refuse".
  `internal/serviceborrow`'s gate doc states the posture explicitly: identity
  keys ONLY on the coordination server's verified mesh identity, never on
  request headers or IPs.
- **(b) Own token/passcode layer.** Rejected: #787's owner decision was "no
  token or passcode fallback", and a token layer on a userspace-mesh listener
  adds a secret-distribution problem for no gain when the mesh already provides
  cryptographic node identity.
- **(c) Verified same-owner gate (recommended).** Reuse `serviceborrow.Decide` /
  `egressrelay.IdentityResolver` shape + `network.WhoIsPeer`, enforcing #1068's
  non-empty `StableID`/`OwnerID` rule. Cost is one identity resolution per TCP
  connection (already done by three in-tree mesh listeners), and it keeps the
  audit log attributable.

**Recommendation: (c).** ACL isolation is the transport boundary; the verified
same-owner gate is the application boundary. Even for v1's fixed-destination
pairs, (c) costs almost nothing, prevents shared-in nodes (`Sharer != 0`) from
reaching relayed loopback services, and matches house security posture.

## 5. Throughput/latency vs system-mode direct binding

**Live two-node WireGuard path not measured in this lane** (offline environment,
no second node — see §0). What the design establishes from first principles and
in-tree evidence:

- Path cost of the relay vs system-mode TUN: the relay adds one extra
  userspace netstack traversal (WireGuard decrypt → tsnet netstack → `io.Copy`
  to a loopback dial → kernel loopback → target service). System mode's TUN path
  also traverses userspace WireGuard crypto on this platform family. The
  marginal relay cost is one additional in-process socket copy and one kernel
  loopback hop — small relative to WireGuard crypto and storage/disk I/O for
  file workloads.
- Precedent: citadel already ships mesh-facing bulk paths over the same userspace
  tsnet transport — mesh cache transfer (`internal/meshtransfer`), file serving
  via the gateway, and the egress relay itself (#787). None of those required
  kernel TUN bindings, and none is throughput-blocked in practice.
- **Prediction:** within ~10-20% of system-mode direct-binding throughput for
  bulk transfers on AES-NI hardware; latency adds sub-millisecond per
  connection, not per byte. This is a prediction to be falsified on a two-node
  mesh, not a measured live-mesh result.

Measurement plan for the v1 implementation PR (run on a live two-node mesh):

1. Baseline: `iperf3` (TCP) and a 1 GiB S3 object push/pull against VersityGW
   bound directly to the mesh IP on a system-mode TUN node.
2. Relay: identical workload via `mesh_port → 127.0.0.1:8206` on an embedded
   tsnet node.
3. Record: bulk goodput, p50/p99 latency for small S3 requests (`HEAD`/`GET`),
   citadel process CPU under load, and netstack memory high-water mark.
4. Pass criterion for Hermes file/workspace workloads: bulk goodput within 20%
   of baseline, and small-request p50 latency within 2× baseline.

## 6. Container angle

Workloads run inside citadel-managed containers; the question is how containers
publish or consume mesh services via a local endpoint without any kernel TUN.

- **Option A — relay in the citadel host process only (or binding a host
  bridge/LAN address).** A container cannot reach the host process's
  `ListenVPN` port directly because the userspace tsnet IP has no kernel
  interface for Docker's bridge to route to. Exposing a host relay/proxy — or
  rebinding a host loopback service — onto `0.0.0.0` or the Docker bridge
  gateway IP so containers can dial it is **rejected**: `0.0.0.0` exposes
  loopback services to the LAN, and even a bridge-gateway bind exposes the
  endpoint to *every* container on the host with no per-workload isolation,
  depends on unstable bridge gateway addresses, and fails on Docker Desktop
  (the same reasons `docs/design-engine-bind-escape-hatch.md` rejects
  bridge-gateway publishing). Rejected as the container story; still the right
  architecture for exposing host-loopback services to remote mesh peers.
- **Option B — mesh-joined sidecar / compose service (`citadel mesh-relay serve`,
  recommended).** Run `citadel` inside a citadel-managed sidecar container that
  joins the mesh with its own persisted tsnet state volume (own node identity —
  `citadel ingress` #1055 already proves an unprivileged mesh-joined container
  process). Crucially, a containerized relay **cannot** target a service bound
  to the *host's* `127.0.0.1` through the Docker bridge gateway: `127.0.0.1`
  inside the container is the container's own network namespace, and the bridge
  gateway routes to the host's bridge interface rather than host loopback, so a
  host-loopback listener (such as `citadel storage`'s default
  `127.0.0.1:8206` publish) is unreachable from the container. Rebinding that
  host service to a bridge or LAN IP is forbidden because it recreates the exact
  host/bridge exposure Option A rejects. Instead, Option B's target MUST be a
  service the container can directly reach without widening host exposure:
  - *Shared-netns sidecar (`network_mode: "service:<workload>"`, v1 shape)*:
    the sidecar shares the workload container's network namespace. To **expose**
    the containerized workload to mesh peers, `citadel mesh-relay serve` binds
    its mesh IP via `ListenVPN` and targets `127.0.0.1:<port>` inside that
    shared container namespace — satisfying §3.2's loopback-only target rule
    with zero relaxation. Symmetrically, to let the workload container
    **consume** remote mesh services via a local endpoint without a kernel TUN,
    the same mesh-joined sidecar runs `citadel proxy` or `citadel socks` (#786)
    bound to `127.0.0.1:<local_port>` in that shared namespace.
  - *Isolated internal compose network (follow-up compose template)*: for
    multi-container stacks sharing a dedicated `internal: true` compose network
    (no host `0.0.0.0` or default-bridge publish), dialing a sibling compose
    service by compose DNS/IP requires an explicit container-mode target policy
    so §3.2's host-mode loopback-only rule is never silently weakened; that
    extension is deferred with the Option B compose template.
- **Option C — consumer-side forwards baked into each workload container.** Run
  `citadel proxy` or `citadel socks` (#786) inside every workload image itself.
  Works today with zero new code, but couples every workload image to a citadel
  binary and per-container tsnet state rather than isolating mesh state in a
  reusable sidecar.

**Recommendation:** v1 ships the host-process relay (§3) plus `citadel mesh-relay
serve`, which already supports Option B's shared-netns sidecar shape without
relaxing §3.2 validation. Option C remains an immediate zero-code stopgap for
consumer-only containers until compose sidecar templates land.

Note for the S3 case specifically: when VersityGW runs via `citadel storage` on
the host (`-p 127.0.0.1:8206:7070`, `services.StorageHostPort` in
`internal/storage/gateway.go:43,69`), the **host-process relay** (§3) closes the
M1 mesh-S3 deferral with zero changes to VersityGW — `127.0.0.1:8206` is on host
loopback, and byte-preserving TCP forwarding leaves credentials and SigV4
host+path signatures untouched. Under **Option B** (containerized relay), that
host-loopback port cannot be reached across the bridge gateway, and VersityGW
MUST NOT be rebound to a Docker bridge or LAN address (consistent with Option
A's rejection); instead, VersityGW runs as a compose service sharing its
container network namespace with the `mesh-relay serve` sidecar so its listener
stays `127.0.0.1`-only inside that container namespace.

## 7. Risks and open questions

1. **Port collisions.** Pair mesh ports live in operator-chosen space; §3.2's
   validator must reject `ReservedCitadelPorts`, `ClaimedHostPorts()`, and every
   port/range covered by `services.LaneUnavailableHostPort` (`8100-8199` apps
   catalog, `8200+` `ServiceHostPorts`, `18800-18899` BYOC instances,
   `18900-18999` hosted-app pods, `SGLangHostPort`, `OllamaHostPort`).
2. **Identity resolution latency per connection.** Fine for file/S3 transfers;
   for very high short-lived connection rates it is one `WhoIsPeer` lookup per
   TCP accept. Acceptable for v1; cache per `(peer addr, connection epoch)`
   later only if §5 measurements show overhead.
3. **Mesh identity count for sidecar containers.** Each Option B sidecar uses a
   tsnet node identity; operators running many containerized workloads on one
   host may prefer one shared internal compose relay per stack in a follow-up.
4. **Idle/half-open conns.** tsnet conns can outlive silent peer drops; the pump
   needs half-close (`CloseWrite`) propagation and an idle read/write deadline
   (mirroring egress relay's connection lifecycle tests).
5. **Live-mesh numbers pending.** §5 is a falsifiable plan, not live two-node
   benchmark output; the v1 PR should record the §5 measurements before closing
   the Hermes epic slices that depend on bulk throughput.

## 8. Verdict

**GO**, with this minimal v1: `internal/meshrelay` (fixed-destination loopback
pairs, #1068 verified same-owner gate, `ListenVPN` binds), `mesh-relay.yaml`
config + §3.2 fail-closed target/port validator and loopback-trust warnings,
`citadel mesh-relay` CLI + `citadel work` lifecycle hook + `serve` subcommand,
and port-collision helpers wired to `services/ports.go`. Estimated surface: one
new standalone package with adversarial unit tests (all seams injectable and
`go test`-friendly per #1055), one config loader/validator, one CLI surface, and
one worker-start hook — every file following an existing in-tree template.
NO-GO triggers: if §5's two-node measurement shows bulk goodput worse than 2×
baseline or prohibitive per-connection `WhoIsPeer` latency at target request
rates. Option B's v1 shared-netns sidecar shape preserves §3.2's strict
loopback-only target validation without ever traversing the Docker bridge
gateway to host loopback or rebinding host services to bridge/LAN interfaces.

Deferred past v1: UDP, per-pair tokens, HTTP-aware routing, bandwidth quotas,
cross-org serving, and the Option B multi-container compose network policy +
template.
