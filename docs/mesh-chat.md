# Mesh chat

A process on one node can use a model served by another node in the same account
over the mesh, with no platform API key. The serving node meters each call so the
platform sees it. A local process that has no mesh access of its own (for example
a separate, restricted local user) can do the same through its own node.

## Serving a model to peers

`citadel work --gateway` (or `citadel serve`) routes `/v1/chat/completions` and
`/v1/completions` by model to the local engine, on the gateway's mesh listener
(port 8443 by default, TLS). A peer is admitted by its verified mesh identity
(same owner, or a login on the operator's allowlist); no key or header is ever a
credential.

Every call from a peer is metered: exactly one usage record per call, naming the
caller's stable node id and owner id, the model, the engine, token counts taken from
the engine's own `usage` object (including the last chunk of a stream when the
engine sends one), duration and outcome. Records go through the usage outbox that
`citadel work` already drains, exactly once. A response without a usage object is
recorded with `usage_reported: 0`; a usage object whose values are all zero is
recorded as reported (`usage_reported: 1`, zero tokens), so zero is
distinguishable from unknown.

A call whose usage cannot be recorded is refused with `503 usage_unavailable`
before the engine is contacted. The record is reserved first and completed after.
If the process dies, or completing the record fails, the worker's periodic sweep
releases the reservation as an interrupted call (unknown tokens) once it is older
than 15 minutes, so the call still shows up exactly once. The 10-minute handler
deadline (on the request, covering the engine, any model swap and the response
copy) is the outer bound on a call, so the age bound always exceeds how long a live
call can run and the sweep never releases a call another process (a concurrent
`citadel serve`) is still serving. In practice a response is cut sooner: the
gateway's own write timeout (120 seconds) ends any response, a stream included, so
a long stream is cut at 120 seconds, and the 10-minute deadline only matters if
that timeout is ever raised.

The usage database prefers WAL journaling. A filesystem that cannot provide it (a
network home directory, say) is not a reason to stop recording: the store logs a
warning and carries on in the mode the filesystem gave (rollback journal, less
concurrency between processes). Whether a call is served depends on the store
working, not on its journal mode.

A call the node answers without touching an engine (an unknown model, nothing to
swap in) writes no record. A model name longer than 256 bytes is refused before
anything is stored, and every caller-influenced string in a record is bounded.
Calls from the node itself (loopback) are not metered.

`citadel serve` writes the same records, but only a running `citadel work` drains
them to the platform.

## Calling a peer from the same account

```bash
citadel mesh models
citadel mesh chat --node gpu-node-1 --model llama3 "hello"
```

The request goes to the peer's gateway (`--gateway-port`, default 8443) after the
peer's identity and certificate are verified. If the peer does not run the gateway
the command says so.

## Calling a peer from a process with no mesh access

The caller node can open a local unix socket. A local process posts an
OpenAI-compatible request to it and names the target node; the node verifies the
peer and forwards the request under the node's own identity. The local process
never receives mesh access, node credentials or tokens.

Enable it in `mesh-chat.yaml` in the node config directory (owner-only file; the
node refuses a file other users can write):

```yaml
client_socket_uids: [1001]          # explicit local user ids; empty or absent = no socket
client_socket_path: /run/citadel-mesh/client.sock   # optional
peer_gateway_port: 8443             # optional
max_in_flight: 8                    # optional: per listener, 1-64 (default 8)
body_read_timeout_seconds: 30       # optional: 1-300 (default 30)
```

Then restart `citadel work`. Linux only. The kernel-reported user id of each
connecting process (`SO_PEERCRED`) is checked against `client_socket_uids`; the
node's own user is not implied, and a connection from anyone else is closed before
a byte is read. When only the node's own user is listed the socket is owner-only
(0600 in a 0700 directory). When another user is listed the socket has to be
connectable by them (0666 in a 0711 directory), so the user id check, not the file
mode, is the boundary. The default path is under the node config directory, which a
home directory often keeps other users out of: set `client_socket_path` to a
location they can traverse. Prefer a dedicated directory used only for the socket
(the node creates it, one level deep, if it is missing). The node never changes
the mode of a directory it did not create or that holds other files, such as
`/run` or a home directory: it uses one that already fits (owned by the node's
user, not writable by group or others, traversable by others when another user is
listed) and otherwise refuses to start and says why (the worker logs it and keeps
running without the socket). The directory is opened without following a link and
verified once; the stale-socket removal, the bind and the chmod then go through that
open handle, so swapping the directory for a symlink afterwards redirects nothing.

The socket path may be at most 107 bytes (a unix socket address holds 108 including
the terminating NUL). A longer path would bind but no client could connect to it, so
the node refuses to start the socket, says so, and `citadel doctor` shows the same
reason; set `client_socket_path` to a shorter path. When the node creates the
directory it checks, on the opened handle, that it is the empty directory it just
made (owned by the node user, with no more permission than asked for) and refuses to
use anything else that appeared at that name.

From the local process:

```bash
export CITADEL_MESH_CHAT_SOCKET=/run/citadel-mesh/client.sock
citadel mesh chat --local --node gpu-node-1 --model llama3 "hello"
```

or any HTTP client over the socket:

```bash
curl --unix-socket "$CITADEL_MESH_CHAT_SOCKET" http://x/v1/chat/completions \
  -H 'X-Citadel-Mesh-Target: gpu-node-1' -H 'Content-Type: application/json' \
  -d '{"model":"llama3","messages":[{"role":"user","content":"hello"}]}'
```

The target is a node name or a stable node id, never an address. Only
`/v1/chat/completions` and `/v1/completions` are forwarded, with the body verbatim
and only `Content-Type` and `Accept` set; streaming works. The serving node
meters the call against the caller node.

`citadel doctor` has a MESH CHAT section: whether this node serves mesh chat,
whether the client socket is enabled for which user ids, and each configured
loopback HTTP lane.

## Calling a peer over loopback HTTP (one lane per user)

Some harnesses speak the OpenAI API over HTTP and cannot use a unix socket as a
base URL. For them the node can listen on `127.0.0.1`, one port per lane, and admit
only the local users named for that lane. The lane is served by the same forwarding
handler as the socket (same discovery, same verified, pinned, mesh-only dial, same
fresh outbound request), so everything above about headers and paths holds.

```yaml
client_http:
  - port: 18080                  # 127.0.0.1 only
    uids: [1001]                 # who may use this lane; never empty
    target: gpu-node-1           # node name or stable id, fixed for the lane
    model: llama3                # optional: the only model a request may name
```

Then restart `citadel work`. Linux only; other systems refuse to start the listener
and `citadel doctor` says so. The harness uses `http://127.0.0.1:18080/v1` as its
base URL. It needs no credential: if its client insists on an API key, any dummy
value works, because the listener never reads `Authorization`.

- **Admission is by the owner of the connecting socket, not by anything the client
  sends.** For each accepted connection the node finds the client's own socket in
  the kernel's table (`/proc/net/tcp` and `tcp6`), by the connection's address and
  port pair, and reads the user id the kernel records for it. The connection is
  closed before a byte is read unless that id is in the lane's `uids`. Exactly one
  established entry must match: none (the client already left), several, or an
  unreadable table all refuse. IPv4-mapped addresses are matched as IPv4. The id
  is that of the user who created the socket; a process that inherited or was
  passed a descriptor created by an admitted user is that user's for this purpose,
  so keep the lane's user to processes you intend.
- **The request cannot steer the call.** The target is the lane's `target`;
  `X-Citadel-Mesh-Target` from the request is overwritten. When `model` is set, a
  request body must be one JSON object with exactly one key spelled `model`
  whose string value is that model. A different, missing, repeated (in any letter
  case), differently cased or non-string `model`, or anything but whitespace after
  the object, gets `403 model_not_permitted` before any peer is contacted.
  Without `model`, the body is not inspected beyond what the forwarding handler
  does.
- **Loopback only.** The listener binds `127.0.0.1`; there is no setting for
  another address. Other users on the machine can reach the port but are closed
  immediately unless they are in `uids`. While the lane is up the node also holds
  `[::1]` on the same port (when the host has IPv6 loopback) and applies the same
  admission there, so no one else can bind the IPv6 port. If that port is already
  taken the node logs who holds it and still serves IPv4.
- Only `POST /v1/chat/completions` and `/v1/completions` are forwarded (no model
  list endpoint); streaming is relayed. Each lane, and the socket, has its own cap of
  requests in flight (`max_in_flight`, default 8, at most 64), so one lane cannot
  starve another. A slot is held while the body is read, which must finish within
  `body_read_timeout_seconds` (default 30; otherwise `408` and the slot is freed),
  and while the call is forwarded. The body is read once per request and kept in
  memory (up to 8 MiB per slot), so the node's worst case is the number of
  listeners times `max_in_flight` times 8 MiB. Forwarding to a peer is bounded too:
  a peer that does not start answering within 150 seconds ends the call with
  `504` and frees the slot, and a response still running after 10 minutes is cut
  off.

### Keep the lane port from being taken

A lane port is only reserved while `citadel work` holds it. During an update
restart, a crash restart or a reboot, another local user can bind
`127.0.0.1:<port>` first. The worker then cannot serve the lane, logs a refusal that
names the user id holding the port, and anything configured to use that port
talks to the other user's listener instead of the node. Three things protect you:

- `citadel doctor` reads the kernel's socket table for each lane port and warns
  when the listener is not owned by the user the worker runs as (found from the
  running worker's process; with no running worker it falls back to the user
  running doctor, so run it as the node's user then). A bare "something answers" is never reported as healthy. Check it after
  every restart or reboot of the node.
- Configure the harness with the literal `http://127.0.0.1:<port>/v1`, never
  `localhost`: a resolver that prefers `::1` would otherwise reach whoever holds
  that address.
- Where the node's worker can bind a port below `net.ipv4.ip_unprivileged_port_start`
  (it runs as root or has `CAP_NET_BIND_SERVICE`; the default threshold is 1024),
  choose a port there: unprivileged users cannot bind it at all. Ports citadel
  already uses for its own listeners and managed services, and the ranges it and the
  platform allocate from (catalog apps, hosted-app pods, instances), are refused in
  the file.

Do not allowlist a user id that falls inside another user's subordinate id range
(`/etc/subuid`): that user can create sockets owned by that id through a user
namespace and would be admitted as the lane's user. Use ids outside every range.

`mesh-chat.yaml` is read with the same rules as above (regular file, not writable
by others, directory not writable by others). The `client_http` list is validated
strictly: a port outside 1-65535, an empty `uids`, a target that is not a node name
or stable id, a repeated port, or more than 16 lanes rejects the whole file, as does
any unknown key, so a typo can never leave a lane more open than written. A
rejected file enables nothing, including the client socket, and `citadel doctor`
shows the reason.

## Loopback and the egress relay

The gateway treats a loopback source as this node's own process, which is neither
gated nor metered, and so do other listeners on the node (co-browse debug ports,
the loopback lanes above, the status server, the engines). The node's exposure
relays refuse a target on the node's own gateway, status or control port.

The SOCKS5 egress relay refuses every one of the node's own addresses on every
port, whether or not `allow-lan` is on: loopback in every form (127.0.0.0/8, `::1`,
IPv4-mapped IPv6, `localhost`, `0.0.0.0` and `::`), the node's interface addresses
and its mesh addresses. A hostname is resolved and every answer checked. If the
relay cannot list the node's own addresses, it refuses the connection. A relayed
peer never reaches this node itself; it can use the mesh directly, under its own
identity.

`allow-lan` only removes the deny-list for other hosts on the LAN or mesh. It does
not cover Docker bridge networks: a container's bridge address is not one of the
node's own addresses, so an engine reachable on its container IP stays reachable
through the relay with `allow-lan` on, bypassing its loopback-only publish. Leave
`allow-lan` off on a node that runs engines unless that is acceptable.

## Not covered yet

- Admission by organization membership beyond the existing same-owner and
  operator-allowlist rule: it needs a membership source delivered to the node.
- Serving mesh chat without the full gateway.
- A signed work receipt for a served call (usage record only today).
- Metering on the caller side.
