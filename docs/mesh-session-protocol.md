# Checking the WireGuard session protocol per peer

The embedded mesh library negotiates a hybrid post-quantum WireGuard handshake
between peers that both support it and falls back to the classic handshake with
older peers. The protocol of a peer's current session is reported as:

| Value | Meaning |
|-------|---------|
| `wg-v1-ts-pqh-v1` | hybrid post-quantum handshake |
| `wg-v1` | classic WireGuard handshake |
| (absent) | no session with that peer yet, or the library did not report one |

## Why the worker's own sessions matter

Sessions belong to a process. A separate `citadel status` invocation starts its
own mesh instance and negotiates its own sessions, so what it sees says nothing
about the long-running worker. The worker therefore serves its own peer list,
with the protocol of its own sessions, on its existing loopback status port:

```
GET http://127.0.0.1:<status-port>/mesh/peers
```

The route is registered only when the worker runs its status server (a
`citadel work` started with `--status-port`). It is served only to callers whose
source address is loopback and whose request carries no forwarding header
(`X-Forwarded-For`, `Forwarded`, `X-Real-IP`); a mesh peer, a LAN caller or a
request an HTTP proxy relayed with such a header gets 403. This gate does not
identify the caller: any local process can read the route, and a plain TCP
forwarder that dials loopback and adds no header is admitted, because nothing
marks that connection as relayed. The reply is therefore limited to hostname,
mesh IP, online state and protocol per peer, capped at 512 peers, and should be
treated as readable by anything on the machine.

The control-center TUI's worker does not run a status
server, so it serves no `/mesh/peers`. Wiring the route there would need a new
loopback listener, which the control center deliberately does not open. With
only a control-center worker running, `citadel status` finds no worker answer
and reports `peersSource` as `local`; use `citadel work --status-port` for a
canary.

## Checking it

```bash
citadel status            # Peers section: "{wg-v1-ts-pqh-v1}" after each peer
citadel status --json     # .peers[].protocol and .peersSource
```

`peersSource` says whose sessions the values describe:

- `worker`: read from the running worker over loopback. This is the value to
  trust for a canary.
- `local`: no worker answered (no status server, a worker built before this
  route, or none running), so any protocol shown comes from the status command's
  own freshly started sessions. The text output says so; do not treat it as the
  worker's handshake. The interactive dashboards (`citadel dashboard` and
  `citadel status --interactive`) label the source in the Peers heading and do not
  show a protocol at all when the source is `local`; only `--json` and the text
  output still carry the local value.

For a release canary on a node that runs a worker, after the new binary is
running and the peer under test is online:

1. Run `citadel status --json` and confirm `peersSource` is `worker`.
2. Confirm the peer's `protocol` is `wg-v1-ts-pqh-v1`. A peer that is online but
   shows no protocol has not completed a handshake with the worker yet; wait for the worker to
   exchange traffic with it and check again. Traffic from a separate command
   such as `citadel ping` uses that command's own sessions, not the worker's.
3. A peer still on `wg-v1` is expected when that peer runs an older build.
