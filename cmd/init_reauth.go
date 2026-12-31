package cmd

import (
	"context"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/redisapi"
)

// savedCredentialState is what the API said about the saved device credential.
type savedCredentialState int

const (
	// savedCredentialNone: no saved device API token to check.
	savedCredentialNone savedCredentialState = iota
	// savedCredentialAccepted: the API accepted the token.
	savedCredentialAccepted
	// savedCredentialRejected: the API answered 401 or 403.
	savedCredentialRejected
	// savedCredentialUnknown: the check could not reach a verdict (offline,
	// timeout, 5xx). Never treated as a rejection.
	savedCredentialUnknown
)

// savedCredentialCheckTimeout bounds the init-time credential probe.
const savedCredentialCheckTimeout = 10 * time.Second

// credentialProbe makes one authenticated request with token against baseURL.
type credentialProbe func(ctx context.Context, baseURL, token string) error

// probeDeviceCredential asks the worker-config route, the first call a worker
// makes with this token, whether the token is still accepted.
func probeDeviceCredential(ctx context.Context, baseURL, token string) error {
	client := redisapi.NewClient(redisapi.ClientConfig{
		BaseURL:   baseURL,
		Token:     token,
		Timeout:   savedCredentialCheckTimeout,
		DebugFunc: Debug,
	})
	_, err := client.FetchWorkerConfig(ctx)
	return err
}

// checkSavedDeviceCredential classifies the saved device credential. Only a
// typed 401/403 refusal is a rejection; every other failure is unknown, so a
// node that is merely offline keeps its credential.
func checkSavedDeviceCredential(ctx context.Context, dc *DeviceConfig, defaultBaseURL string, probe credentialProbe) savedCredentialState {
	if dc == nil || dc.DeviceAPIToken == "" || probe == nil {
		return savedCredentialNone
	}
	baseURL := dc.APIBaseURL
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	if baseURL == "" {
		return savedCredentialUnknown
	}
	ctx, cancel := context.WithTimeout(ctx, savedCredentialCheckTimeout)
	defer cancel()
	err := probe(ctx, baseURL, dc.DeviceAPIToken)
	if err == nil {
		return savedCredentialAccepted
	}
	if _, denied := redisapi.AsAuthorizationError(err); denied {
		return savedCredentialRejected
	}
	return savedCredentialUnknown
}

const (
	reauthReasonRejected  = "saved credential was rejected by the server; starting sign-in"
	reauthReasonNewDevice = "--new-device never reuses the saved credential; starting sign-in"
)

// initReauthDecision decides whether init must discard the saved credential
// and go straight to device authorization. An explicit authkey is itself a
// fresh credential, so it is never overridden. --new-device always forces a
// fresh sign-in; otherwise only a server rejection does.
func initReauthDecision(authkeyGiven, newDevice bool, state savedCredentialState) (force bool, reason string) {
	if authkeyGiven {
		return false, ""
	}
	if newDevice {
		return true, reauthReasonNewDevice
	}
	if state == savedCredentialRejected {
		return true, reauthReasonRejected
	}
	return false, ""
}
