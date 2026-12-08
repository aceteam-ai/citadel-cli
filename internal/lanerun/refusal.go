// Package lanerun runs exactly one coding task through exactly one harness in a
// per-repo quarantined lane (citadel-cli#2205).
//
// The harness and the model are untrusted; the runner is the only trusted
// party. Every fact about a harness (binary, env names, flags, signals) comes
// from internal/harnessregistry, every fact about a repository comes from a
// lane profile, and neither is allowed to carry a command: argv is built from
// code tables and runner constants only. Anything the profile or registry
// cannot prove is a typed refusal, never a guess.
package lanerun

import "fmt"

// Reason is a closed, path-free code for why a run was refused before it
// started. Reasons are safe to print and to store.
type Reason string

const (
	ReasonGatewayWireUnsupported Reason = "gateway_wire_unsupported"
	ReasonSeatAuthUnsupported    Reason = "seat_auth_unsupported"
	ReasonProfileInvalid         Reason = "profile_invalid"
	ReasonProfileUnknown         Reason = "profile_unknown"
	ReasonProfileClass           Reason = "profile_class_unsupported"
	ReasonSoftLimit              Reason = "soft_limit_unsupported"
	ReasonHarnessUnknown         Reason = "harness_unknown"
	ReasonRegistryInvalid        Reason = "registry_invalid"
	ReasonTemplateUnsupported    Reason = "config_template_unsupported"
	ReasonApprovalUnverified     Reason = "approval_mode_unverified"
	ReasonUnsupportedPlatform    Reason = "unsupported_platform"
	ReasonRunnerRoot             Reason = "runner_is_root"
	ReasonEgressUnproven         Reason = "egress_lock_unproven"
	ReasonIdentity               Reason = "identity_check_failed"
	ReasonTaskInvalid            Reason = "task_invalid"
	ReasonBinaryUnavailable      Reason = "harness_binary_unavailable"
	ReasonRenderInvalid          Reason = "render_invalid"
	ReasonToolchainUnknown       Reason = "toolchain_unknown"
	ReasonInternal               Reason = "internal_error"
)

// Refusal is returned when a run is refused before the harness boots. Detail is
// a fixed string chosen by the caller; it never carries an error text from the
// filesystem or a value read from the profile.
type Refusal struct {
	Reason Reason
	Detail string
}

func (r *Refusal) Error() string {
	if r.Detail == "" {
		return "lane refused: " + string(r.Reason)
	}
	return fmt.Sprintf("lane refused: %s (%s)", r.Reason, r.Detail)
}

func refuse(reason Reason, detail string) *Refusal { return &Refusal{Reason: reason, Detail: detail} }
