# FILE_WRITE_CHUNK

`FILE_WRITE_CHUNK` uploads a large file into a node workspace as a series of
ordered chunks. The node stages the bytes, checks the size and SHA-256 of the
whole file, and publishes it once. A node advertises the job only on Linux, with
a workspace that supports create-only publication and the live Files permission.

## Request

| Field | Meaning |
|---|---|
| `upload_id` | 1 to 64 characters from `A-Z a-z 0-9 _ -`, chosen by the sender, the same for every chunk |
| `dest_path` | Clean workspace-relative destination |
| `total_size` | Size of the whole file in bytes, at most 16 GiB |
| `offset` | Position of this chunk in the file |
| `content` | Standard base64 of the chunk, at most 8 MiB decoded |
| `expected_sha256` | Hex digest of the whole file. Required on the chunk that reaches `total_size`, optional before it |

`upload_id`, `dest_path` and `total_size` together name an upload. Changing any of
them starts a different one. An empty file is one chunk with `total_size` 0.

The job must arrive on the node's own queue. A delivery from a shared pool is
refused, since the next chunk could land on another node. Send one chunk, wait
for its result, then send the next.

## Result

`{"path": "...", "next_offset": 16777216, "complete": false}`. The last chunk
returns `complete: true` with `size` and `sha256`.

## Ordering and retries

- A chunk that starts past the received length is refused as `out_of_order`. The
  error carries `next_offset`, the offset to send next. Zero means the node has
  nothing, for example because the upload was abandoned and removed.
- A chunk the node already has succeeds if its bytes are identical. If only part
  of it was received, the rest is appended. Different bytes are refused as
  `chunk_conflict`, and the staged content does not change.
- A worker restart does not lose an upload. Every acknowledged chunk is synced to disk.
- If the final result is lost, resend the final chunk. It succeeds when the
  destination holds the same content.
- Every refusal is terminal for that job. The node does not redeliver it, and
  the sender decides whether to resend.

The destination is write-once. If it already exists with the same size and digest,
the upload succeeds without changing it. With different content it is refused as
`destination_exists`. When `expected_sha256` is on an earlier chunk, the node can
answer at once with either `complete: true` or the refusal, so a sender that knows
the digest should include it from the start.

A digest mismatch is refused as `sha256_mismatch`. Nothing appears at the
destination and the staged bytes are deleted, so the upload restarts at offset 0.

## Refusal reasons

`invalid_*` names a bad field or queue. The others are `files_disabled`,
`workspace_unavailable`, `out_of_order`, `chunk_conflict`, `upload_busy` (another
delivery holds this upload), `too_many_uploads`, `insufficient_space`,
`free_space_unavailable`, `staging_unavailable`, `write_failed`, `size_mismatch`,
`sha256_mismatch`, `destination_exists`, `publish_failed` and `cancelled_or_timeout`.

## Limits on the node

Staged files are private to the worker user, under `.citadel-uploads` in the
workspace. At most 32 uploads can be unfinished. Starting a new upload removes any
that have received nothing for 24 hours. Each write needs room for the rest of the
file plus the same headroom as `OBJECT_PULL`. Chunks share the heavy lane, which
runs one job at a time, so at most one decoded chunk is in memory and the final
hash streams from disk.

Files is checked at the start of every chunk and again before publication. The
chunk bytes are dropped from logs, dead-letter entries and other retained copies,
and in direct Redis mode the stream entry is deleted on acknowledgment.

The platform must keep this job internal. Its generic dispatcher should refuse
`FILE_WRITE_CHUNK`, as it does for `FILE_FETCH`.
