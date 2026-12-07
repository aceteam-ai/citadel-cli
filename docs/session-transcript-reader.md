# Local session transcript reader

`citadel sessions show <lane>` prints the newest turns of a bound Claude Code
or Codex lane from this node's own harness files. `--json` prints the page and
an index entry; `--before <cursor>` pages further back and `--after
<newer_cursor>` returns turns appended since a page was read. It is local and
read only: no network, no backend, no logger.

`sessiontranscript.Reader` owns reading. It works on a file size plus
`ReadAt`, starts at the last newline and walks backwards over complete lines,
so it never loads or scans a whole file and has no per-file cap. A line over
4 MiB is skipped and counted; one call reads at most 32 MiB, and a cursor that
sits inside such a line resumes discarding it. A final line without its
newline is not returned until it is complete. Cursors are opaque, bound to the
session, and refused unless they sit on a line boundary of the current file.

Bounds: a page is at most 50 turns and 64 KiB marshaled; turn text is at most
32 KiB and ends with a visible marker when cut; each tool result keeps its
first and last 2 KiB plus its size. Reasoning blocks are never read into a
turn. `redact.Text` runs on the whole value before any clip, so a cut cannot
leave part of a secret behind.

`sessiontranscript.OpenSession` owns file choice. The lane's observed harness
session id (from the lane inventory's verified descriptors) is the only
selector. `allowedRel` is the per-adapter path allowlist: a Claude file is
`projects/<slug>/<id>.jsonl`, a Codex file is the dated `rollout-*-<id>.jsonl`.
Auth and credential files never match. Opening uses the same owner-checked,
no-symlink discipline as session search. Lookup reads directory names only, in
fixed bounds (a version 7 Codex id names its date), opens just the one match,
and refuses an id that matches twice.

Each adapter carries a version tag (`claude/1`, `codex/1`) and the release
line its synthetic fixtures were modelled on. A harness version outside that
line sets `degraded` with a fixed reason; turns that still parse are returned,
and the raw version text is never echoed. The fixtures are synthetic and no
real harness file was read to build them.

`Reader.Summary` gives the index entry: `turns` (a lower bound unless
`turns_exact`), `last_turn_at`, `bytes`, `adapter_version` and a digest of the
last turn, scrubbed and at most 280 characters.
