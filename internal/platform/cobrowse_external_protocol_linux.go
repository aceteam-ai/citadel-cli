//go:build linux

package platform

// hostBlocksExternalProtocols enables effect-guard sessions on Linux. Its proof
// is TestCobrowseRealBrowserExternalProtocolBlocked, which runs in the Linux
// real-browser CI job: a real effect-guard browser, a test-owned handler the
// same browser does run without the policy, and a link and a script to its
// protocol that never start it.
const hostBlocksExternalProtocols = true
