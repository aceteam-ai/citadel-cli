# Co-browse page snapshot (`snapshot_v1`)

One `COBROWSE_SESSION` job with `action: snapshot` returns what a person could
see and use on the active page: controls, headings, containers and text, in
reading order. `CobrowseSessionManager.Snapshot`
(`internal/platform/cobrowse_snapshot.go`) owns the behavior and
`perceivableTextScript` owns which text counts as visible.

## Discovery

A session's status carries `snapshot: "snapshot_v1"`, tracked or not, and
`action: capabilities` lists `snapshot_v1` in `features`. Do not send the action
to a node whose status lacks the marker.

## Request

`session_id` is required. `target_id` and `frame` are refused: the read covers
the active page's top document and its open shadow roots. An iframe appears as a
node with role `iframe` and no content; read it with `extract` and `frame`.

It is a read. It never focuses, scrolls or sends input, and it is refused while a
human drives. A handoff during the read discards the result.

## Result

`{"nodes": [...], "dropped_nodes": 3, "truncated": false}`. Each node has:

| Field | Meaning |
| --- | --- |
| `role` | A fixed role such as `button`, `link`, `textbox`, `heading`, `dialog`, or `text`. |
| `name` | Visible text. Cut names end with an ellipsis. |
| `name_from` | `attribute` when the name is an `aria-label`, `alt`, `title` or `placeholder`. A person looking at the page may not see it, so treat it as less trusted. |
| `level`, `depth` | Heading level; number of enclosing container nodes. |
| `selector` | A positional selector for `click`, `type`, `select` and `extract`. Absent for text and inside a shadow root. |
| `x`, `y` | Viewport point, given when there is no selector and the element is in view. |
| `checked`, `expanded`, `disabled` | Control state. |
| `filled` | Whether a text field has content. |
| `sensitive` | A password, one-time code or card field. `filled` is then absent. |

The selector is only as fresh as the snapshot: if the page changes, take another
one, or check the element with `inspect_target` before a click.

## What is never returned

- Any field's value, including passwords and the content of editable elements.
- Text that is not visible: hidden, transparent, clipped, off screen, too small,
  too low in contrast, or on a background whose contrast cannot be proven (for
  example a background image). `dropped_nodes` counts these, without their text.
  Elements with `display: none` are skipped and not counted.
- Page-chosen identifiers (ids, classes, custom element names).

Text covered by another element is not detected.
