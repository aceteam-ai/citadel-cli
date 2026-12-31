// Package localipc is the per-user endpoint between `citadel local mcp` (the
// short-lived process a harness starts) and `citadel local serve` (the
// long-lived local co-browse owner, aceteam#13503 S8). The harness's process
// only relays MCP lines; browser sessions live in the serve process, so they
// survive a harness restart.
//
// Only the same OS account may use the endpoint, in both directions: Listen
// admits only peers running as this user, and Dial refuses a server that is
// not running as this user (another account could otherwise squat the name and
// receive the harness's tool calls). On Unix it is a socket in an owner-only
// directory under the local state dir; on Windows a named pipe whose name
// carries the user's SID and whose DACL grants only that SID.
package localipc

import "errors"

// ErrNotServing means no `citadel local serve` is listening for this user.
// It is the only Dial error a caller may treat as "run in-process instead";
// every other error is a refusal.
var ErrNotServing = errors.New("no citadel local serve is running for this user")

// ErrNotOwner is returned when the endpoint or its peer belongs to another
// account.
var ErrNotOwner = errors.New("the local serve endpoint does not belong to this user")

// dirName is the owner-only subdirectory of the local state dir that holds the
// Unix socket.
const dirName = "ipc"

// socketName is the Unix socket's file name.
const socketName = "mcp.sock"

// pipePrefix is the Windows named pipe's name before the user's SID.
const pipePrefix = `\\.\pipe\citadel-local-mcp-`
