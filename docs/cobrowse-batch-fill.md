# Co-browse batch fill (`batch_fill_v1`)

One `COBROWSE_SESSION` job with `action: fill` fills a form: up to 50 fields, in
order, in the same browser session, with no round trip to the platform between
fields. `CobrowseSessionManager.Fill` (`internal/platform/cobrowse_fill.go`) owns
the behavior; `jobs.parseFillAction` owns the payload.

## Discovery

A session's status carries `batch_fill: "batch_fill_v1"`, tracked or not, and
`action: capabilities` lists `batch_fill_v1` in `features`. A caller must not send
`fill` to a node whose session status lacks the marker: an older node answers
`unknown browser-session action`.

There is no write dedupe on this node yet, so `idempotency_v1` is not advertised.
A `fill` whose reply is lost must be resolved from status or a screenshot, never
by sending it again.

## Payload

| Field | Meaning |
| --- | --- |
| `session_id` | Required. |
| `fields` | Required. A JSON array (or its JSON text) of 1 to 50 objects. |
| `stop_on_error` | `true` (default) or `false`. |
| `frame` | Optional iframe, as for `type`. |
| `target_id` | Optional, tracked sessions only: asserts the active page, as for `type`. |
| `timeout_ms` | The dispatch budget. See below. |

Each field object has `selector` (1 to 1024 bytes) and exactly one of:

- `value`: text for an input, textarea or contenteditable host, up to 16384
  characters. `clear` (default `true`) replaces the content; an empty `value`
  needs `clear` and empties the field.
- `option`: choose a native select option by value.
- `option_label`: choose a native select option by exact label.
- `checked`: set a checkbox (`true` or `false`); it is clicked only when its
  state differs.

Any other key, an alternate-case key, or a wrong type refuses the whole job
before anything is sent, with `fill field <index>: <fixed reason>`.

## Time

With `timeout_ms`, the batch gets that budget less one second, bounded by the
job's own deadline and capped at 120 seconds; two seconds of it stay reserved
for reading the page back. Without `timeout_ms`, the batch gets the
single-action budget (11 seconds). When the time runs out mid-batch, the field in
progress fails with `timeout`, the rest are skipped, and the result still returns.

## Result

The session status, plus:

- `outcome`: `filled` (every field), `partial` (some input reached the page), or
  `failed` (nothing did).
- `filled_count`, `total_count`, `timed_out`, `done` (true only for `filled`).
- `stopped_reason`: the error code that ended the batch early, when one did.
- `results`: one entry per field, in order: `index`, `kind` (`text`, `select`,
  `checkbox`), `status` (`filled`, `failed`, `skipped`), `error_code` and a fixed
  `error`, `matched_tag` (`input`, `textarea`, `select` or `contenteditable`),
  `dispatched` (input may have reached the page, so do not retry it blindly) and
  `unconfirmed` (a replaced text field did not read back as exactly the value
  sent, for example after an input mask).

No value or selector appears in a result, an error or a log, and `fields` is
dropped from every retained copy of the job.

Fields already filled stay filled. A field failure skips the rest only with
`stop_on_error`; losing control to a human, a page or document change, a native
dialog, a broken connection and the time running out always stop the batch.
Refusals before anything was sent (unknown session, handed off, the page already
changed) are job errors, as for single actions.

Error codes: `not_found`, `not_editable`, `not_a_select`, `option_not_found`,
`not_a_checkbox`, `disabled`, `focus_lost`, `target_changed`,
`selection_changed`, `not_confirmed`, `page_changed`, `handed_off`,
`not_started`, `native_dialog`, `timeout`, `refused`, `failed`.
