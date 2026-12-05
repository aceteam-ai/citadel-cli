# Local lane binding

`citadel lane bind` is intended to run as a SessionStart command hook that is
still a child of the active harness process. The tmux pane root must inherit
`ACETEAM_SESSION_NAME` before the harness starts. The command does not accept a
lane name, node ID, pane ID, API URL, or ticket from its caller.

The node worker and hook process must run under the same non-root Linux user.
The worker creates a mode `0600` Unix socket in a private mode `0700` child of
the node configuration directory. It checks the socket peer's process
ancestry, the installed harness executable, the tmux pane and server, and the
lane label from the pane root's environment. A readable harness environment
must carry the same label. Linux `ptrace_scope` must be at least 1. The worker
holds the socket peer's pidfd (`SO_PEERPIDFD`, Linux 6.5 or newer) while it
checks the process proof, and refuses to issue a ticket if that process has
exited, even if its socket is still held open by a child. A kernel without
`SO_PEERPIDFD` cannot tie a process ID to the connection, so binding is refused
on it and `citadel lane bind` says so. The worker keeps a random ticket in memory for 60 seconds. The
hook keeps its socket connection open while it calls the `lane_bind` MCP tool.

The hook needs `ACETEAM_API_KEY` for the current lane lease. The CLI reads the
node ID and API base URL from the saved device configuration. The backend
requires an active owner-approved `lane:operate` grant for that exact key and
node. A missing proof, grant, or lease leaves the binding unchanged.

Capture and send jobs carry the node-attested tmux server and harness process
identity. The worker checks that identity again before capture and before each
send mutation. Shell permission and the node passcode continue to gate capture
and send. Verification of a local bind ticket is exempt from the passcode but not from the live shell permission, which is read again after the ticket is consumed.

Other operating systems currently refuse the local proof path.
