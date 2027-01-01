# Effect guard browser coverage

The S1 probe remains observe only. The S2 implementation is an explicit
`effect_guard: held_effects_v1` session opt-in with a fresh browser profile and
1 to 16 schemeful `granted_sites`. It starts behind a per-session proxy that
admits only its route canary until browser interception is armed. A lost
watcher closes the proxy and ends the browser session. No automatic fallback
to an unguarded browser is permitted. A start URL must be empty, `about:blank`
or on one of the granted sites (`effectguard.GrantedSite`, the classifier's
top-level rule); any other start is refused before a browser launches
(`ErrEffectStartOffSite`), since its first navigation could only be held.

Browser requests with a body, a method other than GET or HEAD, or an off-site
top-level navigation are held before send. Subresource GET and HEAD requests
without a body pass whatever their site, so data placed in a subresource URL
(an image or script query string) is not held; that is a known limit of v1,
not a same-site rule. Status reports an opaque effect id, method, resource
type and origin, without a URL path, headers or body.

A held request is released in one of two ways. The attached viewer sends an
`effect_decision` input on the viewer stream (`HumanDecideEffect`, reached only
from the stream adapter); it needs an attached viewer, not control, and refuses
with `no_viewer` otherwise. The server sends an `effect_decision` session
action (`ServerDecideEffect`), accepted only from the bound node stream, and
success means Chrome acknowledged the decision. The node checks the stream but
cannot check that a person approved, so the server must authenticate the
approval and keep `effect_decision` and `arm_effect_guard` away from agent
tools. The same action from any other source is refused, so knowing an effect id
grants nothing. Denial, expiry, handoff and session stop fail the request.

The attached viewer's `held_effect` frame includes the site, method and up to
16 bounded form field names when a small URL-encoded or multipart body can be
parsed. It carries no path, query, field values, filename or raw body. Unknown
or oversized bodies show no names. Status and audit retain the origin-only
summary; names disappear when the held request is decided or removed.

The attached viewer, and only it, also receives a `held_effects` text frame
that shows what each held request would send, so the human approves the
request itself (D6). `effectguard.BuildApproval` owns that presentation:
origin, the path and its query parameters, and the body fields of a form,
JSON or multipart body, with credential values masked (by field name, and by
value shape, including tokens in a path segment and credential-named pairs
nested inside a value; a value with no name is hidden, and so is every value
beside one that itself names a credential, as in `name=password&value=...`), file parts named without their
file name or contents, and every part bounded. Other or malformed bodies, and
bodies over 64 KiB, show only their size. The presentation lives in the held
table entry and is dropped when the request is decided, expires or the
watcher stops. `withViewerHeldTable` is the one gate for this frame and
`held_effect`: an attached viewer, no handoff, a running browser of the same
generation, and an armed guard with no gap. Its only reader is the stream adapter
(`TestOnlyTheViewerStreamReadsEffectApprovals`), and it never reaches status,
audit lines, logs or job results.

Dedicated workers are left paused where Fetch is unavailable and report
`effect_guard_gap`; while it is set every input action (click, type, key,
select, scroll, navigate, file input) is refused with `ErrEffectGuardGap`.
WebSocket and WebTransport are never paused by Fetch and the proxy cannot
tell them from HTTPS, so the watcher asks the browser to block `ws:` and
`wss:` URLs and, as the backstop, ends the session (closing the proxy and its
open tunnels) as soon as the browser reports either channel. The backstop
runs after the browser creates the socket; the real-browser test asserts that
no data frame reaches the server.

While an attached viewer has explicit control, the person's own requests are
not held, but requests the classifier refuses (ping, reports, non-web
schemes) stay refused. A timer the agent planted before the handoff can still
send an ordinary request in that window.

A guarded session also keeps its last finished requests in memory for the
`network_read` action, and reports `network_capture: network_capture_v1`. The
log reads the Network events the guard already enables and takes no part in
its decisions. Unlike held-effect status, an entry has the URL path and the
query, with credentials replaced on the node before storage; it never has
headers or bodies. A credential placed in a path segment is not recognized. A
session without the guard has no such log.

| Browser behavior | Current evidence | Guard eligibility |
| --- | --- | --- |
| Existing page target attaches through the browser CDP connection | Linux Chrome real-browser S1 CI passed | S2 real-browser CI pending |
| A click-triggered page POST pauses before the server receives it and continues once | Linux Chrome real-browser S1 CI passed | S2 real-browser CI pending |
| Top-level GET navigation reaches the same page target's Fetch handler | S1 fixture added | S2 real-browser CI pending |
| Same-process iframe and popup first document requests | A focused local Linux Chrome 125 probe observed both through Fetch before the fixture server received them; cross-platform CI is pending | The guard still refuses an unexpected target until its watcher is armed |
| Out-of-process iframe first request | Unproven | An iframe target attached after arming reports `effect_guard_gap` and input actions are refused |
| Dedicated worker POST after a click | Linux Chrome reports that the worker target has no Fetch domain; the follow-up fixture distinguishes paused traffic from a known coverage gap | Ineligible when worker traffic is not intercepted |
| Shared and restored service worker requests | Unproven | Unproven; not refused, the classifier still applies |
| Keepalive after unload and background sync | Unproven | Unproven; not refused, the classifier still applies |
| Redirect legs and off-site top-level navigation | Unproven | Unproven; not refused, the classifier still applies |
| Beacon, link ping, CSP and Reporting API traffic | Unproven | Unproven; the classifier refuses ping and report resource types it sees |
| WebSocket and WebTransport | Blocked by URL pattern; creation ends the session | Refused (session ends) |
| WebRTC relayed through TURN over TLS on port 443 | Rides a proxy CONNECT tunnel that Fetch never sees | Known gap, documented; not held |
| Prerender and non-web schemes | Unproven | Unproven; the classifier refuses non-web schemes and prefetch it sees |
| Watcher detach while a request is paused | The `EffectProbeDetachWhilePaused` real-browser probe (Linux and Windows) pauses a click POST, closes only the DevTools connection that paused it, and logs one outcome: `released` (the server got it once), `failed` (the page saw a network error, nothing sent) or `stuck`. It fails on a duplicate delivery or on a page result that contradicts the server. No outcome has been recorded here yet | Unproven; the guard keeps closing the proxy before it detaches |
| First iframe and popup document pause to fixture arrival | The opted-in Linux and Windows probe logs each interval; this is a local fixture timing, not a production latency distribution | No eligibility claim from timing alone |
| Per-request pause latency on ordinary pages | A representative ordinary-form fixture reports 3 scripted inputs and 1 held effect; a per-action model would require 3 decisions. The live platform baseline, production latency and prompt-rate distribution remain unmeasured | Unproven pending broader measurements; not refused |

The opt-in must remain draft until its real-browser checks pass and the
platform's viewer offers the `effect_decision` input. "Unproven" in the table
means nothing refuses that class: the node does not detect it, the classifier
decides it like any other request it sees, and traffic Fetch never sees is not
held. Only the classes marked refused or reporting `effect_guard_gap` are
enforced. The older session mode remains unchanged.
