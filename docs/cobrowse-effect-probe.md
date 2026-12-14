# Effect guard browser coverage

The effect guard remains unavailable to sessions until every path used to
claim protection has a real-browser result. An unproven path keeps per-click
approval. The probe is observe only and continues intercepted requests
unchanged.

| Browser behavior | Current evidence | Guard eligibility |
| --- | --- | --- |
| Existing page target attaches through the browser CDP connection | Linux Chrome real-browser CI passed | Pending Windows Chrome and Edge |
| A click-triggered page POST pauses before the server receives it and continues once | Linux Chrome real-browser CI passed | Pending Windows Chrome and Edge |
| Top-level GET navigation reaches the same page target's Fetch handler | Fixture added; CI pending | Ineligible until confirmed |
| Out-of-process iframe and popup first request | Unproven | Ineligible |
| Dedicated worker POST after a click | Linux Chrome reports that the worker target has no Fetch domain; the follow-up fixture distinguishes paused traffic from a known coverage gap | Ineligible when worker traffic is not intercepted |
| Shared and restored service worker requests | Unproven | Ineligible |
| Keepalive after unload and background sync | Unproven | Ineligible |
| Redirect legs and off-site top-level navigation | Unproven | Ineligible |
| Beacon, link ping, CSP and Reporting API traffic | Unproven | Ineligible |
| Prerender, WebSocket, WebTransport and non-web schemes | Unproven | Ineligible |
| Watcher detach while a request is paused | Unproven | Ineligible |
| Per-request pause latency on ordinary pages | Unmeasured | Ineligible |

The held-request and decision path is not active. Its opt-in activation
requires the remaining coverage fixtures and the maintainer go/no-go recorded
on the tracking issue.
