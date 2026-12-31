# Stream host (`citadel stream serve`)

Slice ST2 of the streaming runtime (citadel-cli#1353). The host runs the ST1
rules engine over live, node-local sources and writes alerts to a durable
outbox. It sends nothing off the node: delivering the outbox, deploying
definitions over the wire, receipts, episodes and the heartbeat block are
later slices.

## Turning it on

Streams is off by default and only changes locally:

```bash
citadel permission streams enable
citadel permission streams allow-path /var/log/synthetic/   # trailing / allows a directory
citadel permission streams status
```

The allowlist lives in `stream.yaml` in the node config directory, next to
`permissions.yaml`. Syslog listeners bind to loopback unless their address is
added with `allow-bind`; a listener on any other address accepts only senders
inside an `allow-source` prefix. Nothing in a definition can widen any of this.

While Streams is on and at least one definition is in the store, `citadel
work` starts `citadel stream serve --supervised` as a child, restarts it with 1
to 30 s backoff, and stops it within one check (5 s) when Streams turns off.
The host also re-reads the permission every 2 s and stops on its own.

## Local store

Under `<node config dir>/stream/` (owner-only):

| Path | What |
|-|-|
| `definitions/<stream_id>.json` | `{"organization_id", "definition"}`, the v1 contract shape |
| `packs/<sha256 hex>/pack.yml` | the rule pack the definition pins by digest |
| `stream.db` | checkpoints and the alert outbox (SQLite, WAL, synchronous=FULL) |
| `deadletter.jsonl` | refused lines: envelope plus at most 512 redacted bytes |
| `status.sock` | status API (0600); `citadel stream status` reads it |

A definition loads only when its digest validates, its organization and node
id match this node's saved enrollment (`org_id`, `fabric_node_id`), every file
source is inside the allowlist after resolving directory symlinks, every bind
is loopback or allowlisted, and the pack is present with the pinned digest.
Anything else is refused with a fixed reason shown in status. Until the
platform sends a fabric node id, every definition is refused with
`enrollment_node_unknown`.

## Guarantees and their limits

- **Exactly-once on restart for files.** Alerts, source positions and engine
  state commit in one fsynced transaction, immediately after any alert and at
  least every second or 5,000 events. A crash replays only events whose effects
  never became durable, from a state that has not seen them. Alert ids are
  deterministic and the outbox ignores a repeated id.
- **Rotation.** The tailer keys on (inode, offset), drains the old descriptor to
  EOF before switching, rewinds after a copytruncate, and after a restart finds
  a rotated predecessor in the same directory by inode and drains it first.
  Only rotation names of the allowlisted file (`auth.log.1`, `auth.log-<date>`)
  are candidates, because inode numbers are reused. A predecessor that was
  compressed, renamed otherwise or moved away is counted as
  `rotated_while_stopped`. A checkpoint also records a hash of the file's first
  bytes (up to 4 KiB), and a file that reuses the inode number with different
  contents is read from the start and counted as `rotated_while_stopped`. A
  checkpoint taken on an empty file has no such anchor; it resumes from byte
  zero with no gap.
- **Upgrading from a build without the anchor.** A checkpoint written before
  the prefix anchor existed cannot be verified. On the first restart after the
  upgrade the current file is read again from the start, so alerts on lines
  already seen may repeat once, and lines left unread in a rotated predecessor
  are counted as `rotated_while_stopped` and not read. Later restarts are not
  affected.
- **First start** begins at the end of an existing file (`started_at_eof`); a
  file that appears later is read from the start. The starting position is
  checkpointed at once, so lines written before the first restart are not
  skipped.
- **Syslog.** TCP is lossless while connected (a full queue stops reading the
  socket); framing is RFC 6587 octet counting when a record starts with a
  count and a space, newline delimited otherwise, and a frame cut off by the
  sender is counted as `framing_error`. UDP drops the newest datagram when full (`udp_overflow`), and nothing
  received after the last checkpoint survives a crash.
- **Clock.** Ingest time continues across restarts and counts downtime as
  elapsed when the wall clock moved forward. Each event gets a strictly later
  stamp than the one before it.
- **Pack change** discards window state (`pack_changed`); source positions stay.
- **Outbox cannot be written:** the stream stops reading every source
  (`degraded_no_outbox`) and retries; sources back up to the files.
- **Evidence.** `sampled` adds the triggering line, cut to the definition's
  per-line limit and redacted; `digest` adds nothing beyond hashes. The node
  cannot see an org's NODE_LOCAL policy, so it honors the definition's mode and
  never widens it; forcing digest-only for those orgs is a deploy-time check.
- **Memory.** The host sets a 256 MiB GC target and exits (code 3) above
  512 MiB; the worker restarts it with backoff. Per-rule key caps bound state.
  There is no `systemd-run` scope yet: the ceiling is enforced by the host
  itself.
- **Latency.** Each alert commit snapshots the whole engine. Measured on x86:
  read-to-durable p99 about 46 ms with a small state; at 50,000 keyed windows
  the snapshot is about 6.5 MiB and takes about 30 ms, plus about 23 ms for the
  commit (`TestCheckpointCostAtFiftyThousandKeys`). arm64 is not measured yet.
- **Worker restart.** A new worker stops any host that still holds
  `serve.lock` (for example one left by an in-place self-update) before it
  starts its own.
- **Platforms.** Linux and macOS. Windows refuses: there is no inode to key
  rotation on and no owner-only socket boundary.
