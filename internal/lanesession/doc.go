// Package lanesession connects a supervised ACP lane (internal/acpsession) to
// the platform's session tools (citadel-cli#2265, slice 2).
//
// Credential. The lane speaks to the platform with one lane-scoped bearer, for
// exactly its own session name, obtained through a CredentialProvider. This
// package never reads the node's device token, an API key from the environment,
// or any other credential, and it has no fallback: when the provider cannot
// supply a bearer the lane does not start. The production provider
// (NotProvisioned) says so until the node's sealed lane credential store
// exists.
//
// Transport. The session tools are MCP tools, so Client speaks the same
// JSON-RPC over HTTP the `citadel mcp` bridge does (initialize, then
// tools/call) against {base}/api/mcp/{server}/mcp. Every call has a deadline,
// every response is bounded, redirects are refused, and a failure is reported
// as a closed error kind without the response body.
//
// Bridge is the acpsession.WorkSource and acpsession.EventSink for one lane:
// it takes one inbox message at a time, sends the harness's final turn output
// back with session_send, reports lane state as heartbeats and streams events.
// All platform writes happen on one background goroutine behind bounded
// queues, so a slow platform never blocks the supervisor.
package lanesession
