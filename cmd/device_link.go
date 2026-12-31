package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/worklock"
	goversion "github.com/hashicorp/go-version"
	"gopkg.in/yaml.v3"
)

// deviceLinkEnforcedFrom is the first aceteam release whose link route creates
// or adopts the device configuration (aceteam#11743). An older server answers a
// grant approved without the onboarding wizard with 404, so its refusal says
// nothing about this enrollment and must not fail it.
var deviceLinkEnforcedFrom = goversion.Must(goversion.NewVersion("1.520.0"))

// enrollmentRollbackFn removes the device credentials this enrollment saved
// before linking, so a fatal refusal does not leave a half-enrolled node that
// the next `citadel init` treats as configured. A seam so tests never touch
// the machine's real config.
var enrollmentRollbackFn = func(token *nexus.TokenResponse) error {
	return rollbackEnrollmentCredentials(filepath.Join(nodeConfigDirFn(), "config.yaml"), token)
}

// deviceLinkRetryDelay spaces the single retry after a transport error or 5xx.
var deviceLinkRetryDelay = 2 * time.Second

// deviceLinkWarnFn reports an unverified link that was not fatal.
var deviceLinkWarnFn = func(msg string) { fmt.Fprintln(os.Stderr, msg) }

// deviceLinker is the slice of the device-auth client enrollment linking uses.
type deviceLinker interface {
	LinkRegisteredNode(ctx context.Context, deviceCode, nodeID string) error
	ServerVersion(ctx context.Context) (string, error)
}

// linkDeviceEnrollment uses only the grant just approved and the identity the
// network actually registered. Never fall back to saved credentials/hostname/IP:
// a stale reservation or a previously connected node must fail at the server.
//
// `citadel login` calls this directly: login reconciles login_node_uid itself
// before it registers (saved for a validated CSR bundle, cleared otherwise), so
// its link must not retire the serving name it just established. Init and
// Control Center use completeDeviceEnrollment instead.
func linkDeviceEnrollment(result *DeviceAuthResult) error {
	return linkDeviceEnrollmentGated(result, enrollmentNodeID, enrollDeviceLinkerFn(authServiceURL))
}

// completeDeviceEnrollment links an init or Control Center device grant and
// then runs the post-link step (finishDeviceEnrollmentLink).
func completeDeviceEnrollment(result *DeviceAuthResult) error {
	return finishDeviceEnrollmentLink(result, linkDeviceEnrollment)
}

// A completed init, enroll or Control Center device grant uses the operator's
// display hostname. Only after this grant has linked: try to retire a prior CSR
// login's serving-name override, then persist the grant's certificate. A grant
// refused by an admission check (init's org check) or by the link never
// reaches this point, so it leaves no leaf on disk.
func finishDeviceEnrollmentLink(result *DeviceAuthResult, link func(*DeviceAuthResult) error) error {
	if err := link(result); err != nil {
		return err
	}
	if err := clearLoginNodeUID(); err != nil {
		deviceLinkWarnFn("Warning: device linked, but the previous login serving name could not be cleared from local config.")
	}
	acceptLinkedDeviceIdentity(result)
	return nil
}

// acceptLinkedDeviceIdentity persists the certificate bundle carried by the
// linked grant's own token. It is additive and non-fatal, and runs once.
func acceptLinkedDeviceIdentity(result *DeviceAuthResult) {
	if result == nil || result.identity == nil {
		return
	}
	attempt := result.identity
	result.identity = nil
	result.identityNodeUID = attempt.accept(result.Token)
}

// registeredNodeID holds the Headscale node ID that this process's most recent
// connectToNetwork registration returned. connectToNetwork disconnects before
// it returns so tsnet flushes its state, and after that the global server can
// no longer report the ID; without this, init and enroll never linked.
var registeredNodeID struct {
	sync.Mutex
	id string
}

func setRegisteredNodeID(id string) {
	registeredNodeID.Lock()
	defer registeredNodeID.Unlock()
	registeredNodeID.id = id
}

// enrollmentNodeID is the identity the network actually registered: the live
// connection's node ID, else the one this process's registration just
// returned. Never a saved credential, hostname or IP.
func enrollmentNodeID(ctx context.Context) string {
	if id := network.GetGlobalNodeID(ctx); id != "" {
		return id
	}
	registeredNodeID.Lock()
	defer registeredNodeID.Unlock()
	return registeredNodeID.id
}

// linkDeviceEnrollmentGated links the enrollment and decides whether a failure
// is fatal. A server reporting v1.520.0 or later must confirm the link before
// enrollment reports success. Transport errors and 5xx are retried once; if
// confirmation remains unavailable, credentials are retained because the server
// may already have committed the link. Only a definite refusal with no earlier
// uncertain attempt removes this enrollment's saved credentials. A retry's
// refusal cannot disprove an earlier commit. Older or unknown versions retain the
// compatibility path, with an explicit unverified-link recovery warning. No
// grant is persisted or replayed for later recovery.
//
// A local precondition failure (no registered node, no current grant) means the
// link was never sent, so the key it would promote is certainly unlinked and
// expires within the hour. That says nothing about the server, so it is fatal
// on every version, is not retried, and removes this enrollment's credentials.
func linkDeviceEnrollmentGated(result *DeviceAuthResult, nodeID func(context.Context) string, client deviceLinker) error {
	return linkDeviceEnrollmentGatedWith(result, nodeID, client, enrollmentRollbackFn, deviceLinkWarnFn)
}

// linkDeviceEnrollmentGatedWith is linkDeviceEnrollmentGated with the
// credential rollback and the unverified-link warning supplied by the caller,
// so the non-interactive enrollment core (citadel-cli#1867) rolls back its own
// config dir and reports warnings without writing to a terminal. The gating
// rules are the same for every caller.
func linkDeviceEnrollmentGatedWith(result *DeviceAuthResult, nodeID func(context.Context) string, client deviceLinker, rollback func(*nexus.TokenResponse) error, warn func(string)) error {
	if warn == nil {
		warn = func(string) {}
	}
	attempt := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return linkDeviceEnrollmentWith(ctx, result, nodeID, client.LinkRegisteredNode)
	}
	linkErr := attempt()
	if isDeviceLinkUnsent(linkErr) {
		fatal := deviceEnrollmentRecoveryError(linkErr)
		if result != nil {
			if err := rollback(result.Token); err != nil {
				return fmt.Errorf("%w (removing this enrollment's saved credentials also failed)", fatal)
			}
		}
		return fatal
	}
	uncertainAttempt := linkErr != nil && !isDeviceLinkRefusal(linkErr)
	if uncertainAttempt {
		time.Sleep(deviceLinkRetryDelay)
		linkErr = attempt()
	}
	if linkErr == nil {
		return nil
	}
	// A fresh budget: a slow link attempt must not starve the version read.
	vctx, vcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer vcancel()
	version, versionErr := client.ServerVersion(vctx)
	if versionErr == nil {
		enforced, ok := deviceLinkEnforced(version)
		if ok && enforced {
			fatal := deviceEnrollmentRecoveryError(linkErr)
			if !uncertainAttempt && isDeviceLinkRefusal(linkErr) && result != nil {
				if err := rollback(result.Token); err != nil {
					return fmt.Errorf("%w (removing this enrollment's saved credentials also failed)", fatal)
				}
			}
			return fatal
		}
		if ok {
			warn("⚠️  Device link is unverified on this older server (" + nexus.DeviceLinkDiagnostic(linkErr) + "); continuing for compatibility. Saved credentials do not prove completed device binding. Run 'citadel logout && citadel init' with fresh browser approval to register again.")
			return nil
		}
	}
	warn("⚠️  Device link is unverified and the server version could not be verified (" + nexus.DeviceLinkDiagnostic(linkErr) + "); continuing for compatibility. Saved credentials do not prove completed device binding. Run 'citadel logout && citadel init' with fresh browser approval to register again.")
	return nil
}

func isDeviceLinkRefusal(err error) bool {
	var refused *nexus.DeviceLinkRefusedError
	return errors.As(err, &refused)
}

func isDeviceLinkUnsent(err error) bool {
	if err == nil {
		return false
	}
	kind, _ := nexus.DeviceLinkFailureDetails(err)
	return kind == nexus.DeviceLinkLocalPrecondition
}

// grantEnrollmentPrecheck refuses a re-register that would race another
// process holding this host's mesh state. A live worker may still hold the old
// registration in memory and write it back over the new state, and a running
// `citadel up` holds the mesh and ignores the new key.
func grantEnrollmentPrecheck() error {
	stateDir := network.GetStateDir()
	if held, _ := worklock.IsHeld(stateDir); held {
		return errors.New("a citadel worker is running on this host; stop the worker, run the relogin, then start the worker")
	}
	if mode, err := network.SelectBackend(stateDir); err == nil && mode == network.ModeAttached {
		return errors.New("'citadel up' holds the mesh on this host; stop 'citadel up' first, run the relogin, then start it again")
	}
	return nil
}

// registerAndLinkGrantWith registers this host with the grant just approved and
// links that registration. A fresh grant never authorizes a session that was
// already up (a --relogin reconnect from preserved state): issuing the grant
// retires the prior registration, and the server links only a node registered
// with the grant's own key. network.Connect hands a live session back
// unchanged, so it is dropped first; the state directory, and with it the
// machine key, is kept. connect must force the login, because tsnet ignores the
// key when saved state exists. Registering as the same node as before the grant
// may mean the key was ignored, or that the server re-authenticated the existing
// node; the server decides at link time, and a refusal carries a hint to log out
// and enroll again.
//
// Every failure before the link is sent removes this enrollment's saved
// credentials, so the next `citadel init` authenticates again instead of
// treating the node as configured while its key expires.
func registerAndLinkGrantWith(result *DeviceAuthResult, nodeName string, precheck func() error, currentNodeID func(context.Context) string, disconnect func() error, connect func(nodeName, authKey string) error, link func(*DeviceAuthResult) error) error {
	fail := func(err error) error {
		if result != nil {
			if rbErr := enrollmentRollbackFn(result.Token); rbErr != nil {
				return fmt.Errorf("%w (removing this enrollment's saved credentials also failed)", err)
			}
		}
		return err
	}
	if err := precheck(); err != nil {
		return fail(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	preGrantID := currentNodeID(ctx)
	cancel()
	_ = disconnect()
	resumed := false
	// Without a registration key there is nothing to register; the link's own
	// precondition then refuses the enrollment.
	if result != nil && result.Token != nil && result.Token.Authkey != "" {
		if err := connect(nodeName, result.Token.Authkey); err != nil {
			return fail(fmt.Errorf("failed to connect to network: %w", err))
		}
		postCtx, postCancel := context.WithTimeout(context.Background(), 5*time.Second)
		resumed = preGrantID != "" && currentNodeID(postCtx) == preGrantID
		postCancel()
	}
	if err := link(result); err != nil {
		_ = disconnect()
		if resumed && isDeviceLinkRefusal(err) {
			return fmt.Errorf("the node resumed its previous registration; run `citadel logout && citadel init`: %w", err)
		}
		return err
	}
	return nil
}

// rollbackEnrollmentCredentials undoes saveDeviceConfigToFile /
// saveRedisURLToConfig for one enrollment, in the node config file only. It
// acts only when the file still holds this enrollment's own credential (proof
// that its save landed and nothing replaced it), and removes only the fields
// whose current values this enrollment wrote. Operator and node keys
// (aceteam_api_key, login_node_uid, nexus_url, node_config_dir, ...) and the
// legacy config location are never touched. Values the save itself overwrote
// cannot be restored; that is the save-before-link order #1350 tracks.
// rollbackEnrollmentCredentialsRestoring restores them when the caller
// snapshotted them before the save.
func rollbackEnrollmentCredentials(configFile string, token *nexus.TokenResponse) error {
	return rollbackEnrollmentCredentialsRestoring(configFile, token, nil)
}

// enrollmentSavedKeys are every config key saveDeviceConfigToDir or
// saveRedisURLToDir may set or delete.
var enrollmentSavedKeys = []string{
	"device_api_token", "api_base_url", "org_id", "org_name",
	"user_email", "user_name", "fabric_node_id", "redis_url", "owner_user_id",
}

// snapshotEnrollmentFields reads the values of enrollmentSavedKeys from
// configFile before a save overwrites them. A missing or unparseable file
// snapshots nothing.
func snapshotEnrollmentFields(configFile string) (map[string]interface{}, error) {
	data, err := os.ReadFile(configFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var config map[string]interface{}
	if err := yaml.Unmarshal(data, &config); err != nil || config == nil {
		return nil, nil
	}
	prior := make(map[string]interface{})
	for _, key := range enrollmentSavedKeys {
		if v, ok := config[key]; ok {
			prior[key] = v
		}
	}
	return prior, nil
}

// rollbackEnrollmentCredentialsRestoring is rollbackEnrollmentCredentials that,
// when it acts, also puts back each prior value (from snapshotEnrollmentFields)
// whose key is now absent. When the file no longer holds this enrollment's own
// credential it changes nothing, so a newer save is never overwritten.
func rollbackEnrollmentCredentialsRestoring(configFile string, token *nexus.TokenResponse, prior map[string]interface{}) error {
	if token == nil {
		return nil
	}
	return withNodePointerLock(configFile, func() error {
		data, err := os.ReadFile(configFile)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		var config map[string]interface{}
		if err := yaml.Unmarshal(data, &config); err != nil || config == nil {
			return nil // never rewrite what cannot be read
		}
		holds := func(key, want string) bool {
			got, ok := config[key].(string)
			return ok && want != "" && got == want
		}
		var remove []string
		switch {
		case holds("device_api_token", token.DeviceAPIToken):
			remove = append(remove, "device_api_token")
			for key, want := range map[string]string{
				"api_base_url":   token.APIBaseURL,
				"org_id":         token.OrgID,
				"org_name":       token.OrgName,
				"user_email":     token.UserEmail,
				"user_name":      token.UserName,
				"fabric_node_id": token.FabricNodeID,
				"owner_user_id":  token.OwnerUserID,
			} {
				if holds(key, want) {
					remove = append(remove, key)
				}
			}
		case token.DeviceAPIToken == "" && holds("redis_url", token.RedisURL):
			remove = append(remove, "redis_url")
		default:
			return nil
		}
		for _, key := range remove {
			delete(config, key)
		}
		for key, value := range prior {
			if _, present := config[key]; !present {
				config[key] = value
			}
		}
		if len(config) == 0 {
			return os.Remove(configFile)
		}
		out, err := yaml.Marshal(config)
		if err != nil {
			return err
		}
		return writeConfigFileAtomic(configFile, out)
	})
}

// writeConfigFileAtomic replaces path with data (mode 0600) via a temp file in
// the same directory and a rename, so a crash never leaves a truncated file.
func writeConfigFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config.yaml.tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// deviceLinkEnforced reports whether the server version is at or above
// deviceLinkEnforcedFrom. ok is false when the version does not parse.
func deviceLinkEnforced(version string) (enforced, ok bool) {
	v, err := goversion.NewVersion(strings.TrimPrefix(strings.TrimSpace(version), "v"))
	if err != nil {
		return false, false
	}
	return v.GreaterThanOrEqual(deviceLinkEnforcedFrom), true
}

// deviceEnrollmentRecoveryFailure keeps a cause available to typed callers
// without rendering arbitrary transport, server, or grant-bearing error text.
type deviceEnrollmentRecoveryFailure struct{ cause error }

func (e *deviceEnrollmentRecoveryFailure) Error() string {
	return "device enrollment link was not confirmed (" + nexus.DeviceLinkDiagnostic(e.cause) + "); saved credentials do not complete device binding. Run 'citadel logout && citadel init' with fresh browser approval to register again"
}

func (e *deviceEnrollmentRecoveryFailure) Unwrap() error { return e.cause }

func deviceEnrollmentRecoveryError(err error) error {
	return &deviceEnrollmentRecoveryFailure{cause: err}
}

func linkDeviceEnrollmentWith(ctx context.Context, result *DeviceAuthResult, nodeID func(context.Context) string, link func(context.Context, string, string) error) error {
	if result == nil || result.Token == nil || result.DeviceCode == "" || result.Token.Authkey == "" {
		return nexus.NewDeviceLinkFailure(nexus.DeviceLinkLocalPrecondition, 0)
	}
	id := nodeID(ctx)
	if id == "" {
		return nexus.NewDeviceLinkFailure(nexus.DeviceLinkLocalPrecondition, 0)
	}
	return link(ctx, result.DeviceCode, id)
}

// ccConnectDeviceEnrollmentWithIdentity carries this modal's CSR attempt into
// the post-link completion step.
func ccConnectDeviceEnrollmentWithIdentity(token *nexus.TokenResponse, deviceCode string, attempt *deviceAuthIdentityAttempt, connect func() error, link func(*DeviceAuthResult) error, disconnect func() error) error {
	return ccConnectDeviceEnrollmentWith(token, deviceCode, connect, func(result *DeviceAuthResult) error {
		result.identity = attempt
		return link(result)
	}, disconnect)
}

// ccConnectDeviceEnrollmentWith keeps the modal's current grant across network
// registration. A refused link disconnects and reaches the UI as an error,
// preventing its success callback from starting a worker for an unlinked grant.
func ccConnectDeviceEnrollmentWith(token *nexus.TokenResponse, deviceCode string, connect func() error, link func(*DeviceAuthResult) error, disconnect func() error) error {
	if token == nil || token.Authkey == "" || deviceCode == "" {
		return deviceEnrollmentRecoveryError(nexus.NewDeviceLinkFailure(nexus.DeviceLinkLocalPrecondition, 0))
	}
	current := *token
	// A prior enroll in this process is not this modal's current registration.
	// Reset at the injected connect boundary so ordering is directly testable.
	setRegisteredNodeID("")
	if err := connect(); err != nil {
		return err
	}
	if err := link(&DeviceAuthResult{DeviceCode: deviceCode, Token: &current}); err != nil {
		_ = disconnect()
		return err
	}
	return nil
}
