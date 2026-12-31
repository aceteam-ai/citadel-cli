package network

// sessionPipeSDDL is the Windows DACL of the session control pipe: attach,
// status and stop are admin-only for v1 (#1121). Only Local System (the SCM
// service account) and Administrators get access. There is deliberately no
// ACE for the owning user: a UAC-filtered, non-elevated token of that same
// user still carries its user SID, while its Administrators SID is deny-only,
// so an owner ACE would let a non-elevated process stop the session.
//
// The owner never loses access by this: a pipe under the ProtectedPrefix
// Administrators name can only be created by SYSTEM or an elevated
// administrator, and the listener's later pipe instances need
// FILE_CREATE_PIPE_INSTANCE, which these two GENERIC_ALL ACEs grant. Do not
// rely on ProtectedPrefix alone for client access: its policy varies across
// supported Windows releases.
//
// Kept in an untagged file so its content is pinned on every platform.
const sessionPipeSDDL = "D:P(A;;GA;;;SY)(A;;GA;;;BA)"
