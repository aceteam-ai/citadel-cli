// Package acpsession supervises one harness's Agent Client Protocol (ACP)
// stdio server as a lane session (citadel-cli#2265, slice 1).
//
// The supervisor starts the harness binary with only the argv the registry's
// code table gives for the entry's acp launch id, performs the ACP handshake,
// opens one session and then runs turns one at a time. It is deliberately a
// pull consumer: a WorkSource yields the next prompt and blocks when there is
// none, and the harness is neither started nor called while a lane is idle (no
// polling, no keep-alive). Everything the harness reports goes out through an
// EventSink as closed event kinds plus a lane state (busy, idle or blocked with
// a reason). Every session/request_permission is decided by a PermissionPolicy
// over the closed tool-kind enum; the default denies.
//
// Credentials: the supervisor serves seat-authenticated entries only. The
// harness runs as the invoking OS user with that user's home, where it is
// already signed in; this package never opens, reads, copies or renders
// anything under that home, and the environment it builds is a fixed allowlist
// (see EnvNames). Nothing from a platform message, prompt or ACP stream reaches
// the child's argv or environment.
//
// This package has no listener and no platform wiring (it imports no
// networking); internal/lanesession connects a WorkSource and an EventSink to
// the platform's session tools.
package acpsession
