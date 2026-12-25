# Co-browse console capture

While a co-browse session runs, the node keeps its last 500 console entries:
console API calls, uncaught exceptions and browser log entries. Check that the
session status reports `console_capture: console_capture_v1` first. The
`capabilities` action lists `console_capture_v1` in `features`.

`COBROWSE_SESSION` with `action: console_read` takes `session_id` and two
optional fields:

- `since_seq`: return entries whose `seq` is at least this value. Leave it out to
  start at the oldest entry kept.
- `limit`: the most entries to return, 500 at most.

```json
{"entries": [{"seq": 7, "level": "error", "text": "Uncaught Error: boom",
              "url": "https://example.com/app.js", "line": 12,
              "time": "2026-01-02T03:04:05.678Z"}],
 "next_seq": 8}
```

Entries come oldest first. Pass `next_seq` back as `since_seq` to read on. A gap
in `seq` means older entries were pushed out. `level` is `debug`, `log`, `info`,
`warning` or `error`. `line` starts at 1 and is 0 when unknown. `text` is cut at
4096 bytes and then ends in `…`.

`url` follows the network capture's rule: secret-named query values are replaced
and the fragment is dropped. `text` is not redacted and may hold a full address.

A page is captured only while its address is one the session may use. What a
refused page or a browser sign-in page prints is never recorded, even when the
page got there from an allowed one.

All open pages of a session share one buffer, in the order the node received
the entries. Output printed while a human drives is not captured, and the read
is refused during that time. The buffer is in memory only. It is dropped when the
session ends, and a worker restart starts an empty one at `seq` 1; a `since_seq`
from before the restart that lies beyond the new buffer reads from its start.
The node never logs the entries. Treat the text as untrusted page content.
