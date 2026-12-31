//go:build !linux

package platform

// hostBlocksExternalProtocols stays false until this OS has its own native
// blocked-launch fixture passing in CI.
const hostBlocksExternalProtocols = false
