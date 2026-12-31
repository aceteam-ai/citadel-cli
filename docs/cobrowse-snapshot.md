# Co-browse page snapshot and find by text (`snapshot_v1`, `find_text_v1`)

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
| `x`, `y` | Viewport point of an element in view, given when it has no selector and for every find match. |
| `checked`, `expanded`, `disabled` | Control state. |
| `filled` | Whether a text field has content. |
| `sensitive` | A password, one-time code or card field. `filled` is then absent. |

The selector is only as fresh as the snapshot: if the page changes, take another
one, or check the element with `inspect_target` before a click.

## Find by text (`find_text_v1`)

`action: find_text` searches the same names and text over the whole page, not
only the first 300 nodes. `CobrowseSessionManager.FindText`
(`internal/platform/cobrowse_find_text.go`) owns it. The marker is
`find_text: "find_text_v1"` in status and `find_text_v1` in `features`.

`text` is required, 1 to 200 characters. Case and spacing are ignored. With
`exact: "true"` the whole name must match. The other request rules are the same
as for a snapshot.

The result is `{"matches": [...], "truncated": false}`: up to 20 nodes as above,
each with a `selector` where one exists. No match is an empty list. Text that a
link or button interrupts is searched as separate pieces. The search text stays
in the job payload like a selector does, so it must not be a secret.

## What is never returned

- Any field's value, including passwords and the content of editable elements.
- Text that is not visible: hidden, transparent, clipped, off screen, too small,
  squeezed together or too low in contrast.
- Text whose visibility cannot be proven. That covers SVG text, text over a
  background image, an inset shadow or a thick border, and text under a filter,
  mask, rotation, 3D transform, paint containment or text stroke. Where it is not
  certain that a background is painted (a rounded corner, `background-clip`, a
  part of the box), the text must be readable both with and without it. With no
  background, the page color follows the root's color scheme. A `position: fixed`
  box counts only where it is inside the viewport.
- Page-chosen identifiers (ids, classes, custom element names).

`dropped_nodes` counts withheld text, without its content. Elements with
`display: none` are skipped and not counted.

Text covered by another element is not detected, and neither is text in a page
font whose glyphs do not match its characters.

Find cannot match withheld text either, so it cannot be used to test for it.
