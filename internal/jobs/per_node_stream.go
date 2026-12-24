package jobs

import "strings"

// IsPerNodeStream reports whether a source queue name is a per-node shell
// stream (jobs:v1:shell:org_<id>:node:<nodeid>) rather than the shared org
// pool. The per-node marker is the ":node:" segment appended by the platform
// when routing a job at a specific node.
//
// This is the single definition of the rule: internal/worker.IsPerNodeStream
// delegates here, so the handlers in this package (APPLY_DEVICE_CONFIG) gate on
// exactly the same marker as AGENT_UPDATE, MODULE_SET, EXPOSE_SET and
// APP_DEPLOY.
func IsPerNodeStream(sourceQueue string) bool {
	return strings.Contains(sourceQueue, ":node:")
}
