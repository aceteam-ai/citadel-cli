# Effect guard browser coverage

The S1 probe remains observe only. The S2 implementation is an explicit
`effect_guard: held_effects_v1` session opt-in with a fresh browser profile and
1 to 16 schemeful `granted_sites`. It starts behind a per-session proxy that
admits only its route canary until browser interception is armed. A lost
watcher closes the proxy and ends the browser session. No automatic fallback
to an unguarded browser is permitted.

Browser requests with a body, a method other than GET or HEAD, or an off-site
top-level navigation are held before send. Status reports an opaque effect id,
method, resource type and origin, without a URL path, headers or body. The
separate `COBROWSE_EFFECT_DECISION` node job resolves the held request once and
must be dispatched only from the platform's operator approval route. Denial,
expiry and session stop fail the request. Dedicated workers are left paused
where Fetch is unavailable, report `effect_guard_gap`, and require the caller
to use individually approved actions.

| Browser behavior | Current evidence | Guard eligibility |
| --- | --- | --- |
| Existing page target attaches through the browser CDP connection | Linux Chrome real-browser S1 CI passed | S2 real-browser CI pending |
| A click-triggered page POST pauses before the server receives it and continues once | Linux Chrome real-browser S1 CI passed | S2 real-browser CI pending |
| Top-level GET navigation reaches the same page target's Fetch handler | S1 fixture added | S2 real-browser CI pending |
| Out-of-process iframe and popup first request | Unproven | Ineligible |
| Dedicated worker POST after a click | Linux Chrome reports that the worker target has no Fetch domain; the follow-up fixture distinguishes paused traffic from a known coverage gap | Ineligible when worker traffic is not intercepted |
| Shared and restored service worker requests | Unproven | Ineligible |
| Keepalive after unload and background sync | Unproven | Ineligible |
| Redirect legs and off-site top-level navigation | Unproven | Ineligible |
| Beacon, link ping, CSP and Reporting API traffic | Unproven | Ineligible |
| Prerender, WebSocket, WebTransport and non-web schemes | Unproven | Ineligible |
| Watcher detach while a request is paused | Unproven | Ineligible |
| Per-request pause latency on ordinary pages | Unmeasured | Ineligible |

The opt-in must remain draft until its real-browser checks pass and the
platform's human-only decision dispatch is verified. Unproven target classes
stay ineligible or are left paused. The older session mode remains unchanged.
