package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"github.com/aceteam-ai/citadel-cli/services"
)

// MeshChat is the operator's configuration of the caller-node mesh chat client
// socket (see internal/meshclient). It is deny-by-default: with no file, or an
// empty client_socket_uids, the node opens no socket at all.
type MeshChat struct {
	// ClientSocketUIDs are the local user ids allowed to connect to the client
	// socket. Explicit and exhaustive: the node's own user is NOT implied, and an
	// empty list refuses everyone.
	ClientSocketUIDs []uint32 `yaml:"client_socket_uids" json:"client_socket_uids"`

	// ClientSocketPath overrides where the socket is created. Empty means
	// <node config dir>/mesh-chat/client.sock. A user other than the node's own
	// must be able to reach the path, which a home directory often prevents; set
	// this to a location they can traverse.
	ClientSocketPath string `yaml:"client_socket_path" json:"client_socket_path"`

	// PeerGatewayPort is the port peers run their gateway on. Zero means the
	// gateway default (8443).
	PeerGatewayPort int `yaml:"peer_gateway_port" json:"peer_gateway_port"`

	// ClientHTTP lists per-lane loopback HTTP endpoints for callers that cannot
	// use a unix socket. Each entry fixes its own port, admitted users, target
	// peer and optional model; none of those can be chosen by a request. Absent
	// or empty means no HTTP listener.
	ClientHTTP []MeshChatHTTP `yaml:"client_http" json:"client_http"`

	// MaxInFlight is how many requests the client socket, and each loopback lane,
	// serves at once (each has its own count). Zero means the default (8). A request
	// body is buffered while it holds a slot, so a higher value raises the memory
	// the node may use: up to 8 MiB per slot.
	MaxInFlight int `yaml:"max_in_flight" json:"max_in_flight"`

	// BodyReadTimeoutSeconds is how long a client may take to send its request
	// body before the request is refused with 408 and its slot freed. Zero means
	// the default (30).
	BodyReadTimeoutSeconds int `yaml:"body_read_timeout_seconds" json:"body_read_timeout_seconds"`
}

// Bounds for the two limits above. A cap of zero or an unbounded wait would turn
// a typo into a node that serves nothing or holds slots for good.
const (
	MaxMeshChatInFlight        = 64
	MaxMeshChatBodyReadSeconds = 300
)

// MeshChatHTTP is one per-lane loopback HTTP endpoint (see internal/meshclient).
type MeshChatHTTP struct {
	// Port is the 127.0.0.1 port to listen on.
	Port int `yaml:"port" json:"port"`
	// UIDs are the local user ids admitted to this endpoint. Never empty.
	UIDs []uint32 `yaml:"uids" json:"uids"`
	// Target is the peer every request is sent to: a node name or stable node
	// id, never an address.
	Target string `yaml:"target" json:"target"`
	// Model, when set, is the only model a request may name.
	Model string `yaml:"model" json:"model"`
}

const (
	maxMeshChatHTTPEntries = 16
	maxMeshChatTargetLen   = 128
	maxMeshChatModelLen    = 256
)

// ValidMeshChatTarget reports whether t is acceptable as a mesh chat target: a
// bounded, printable node name or stable id that is not an address and has no path
// separators. It owns the form for the config file and for the request header.
func ValidMeshChatTarget(t string) bool {
	if t == "" || len(t) > maxMeshChatTargetLen {
		return false
	}
	if _, err := netip.ParseAddr(t); err == nil {
		return false
	}
	for _, r := range t {
		if r <= ' ' || r == 0x7f || r == '/' || r == '\\' {
			return false
		}
	}
	return true
}

// reservedMeshChatPort reports whether port is claimed by a listener or managed
// service citadel itself runs, or falls in a range citadel or the platform
// allocate from (services.LaneUnavailableHostPort), so a lane never collides with
// one at bind time or later.
func reservedMeshChatPort(port int) (string, bool) {
	return services.LaneUnavailableHostPort(port)
}

// validate checks the client_http list strictly. Any problem rejects the whole
// file (the caller falls back to the deny-all default), so a typo can never leave
// a lane more open than written.
func (c *MeshChat) validate() error {
	if c.MaxInFlight < 0 || c.MaxInFlight > MaxMeshChatInFlight {
		return fmt.Errorf("max_in_flight must be between 1 and %d (or absent for the default)", MaxMeshChatInFlight)
	}
	if c.BodyReadTimeoutSeconds < 0 || c.BodyReadTimeoutSeconds > MaxMeshChatBodyReadSeconds {
		return fmt.Errorf("body_read_timeout_seconds must be between 1 and %d (or absent for the default)", MaxMeshChatBodyReadSeconds)
	}
	if len(c.ClientHTTP) > maxMeshChatHTTPEntries {
		return fmt.Errorf("client_http: at most %d entries", maxMeshChatHTTPEntries)
	}
	ports := map[int]bool{}
	for i, e := range c.ClientHTTP {
		if e.Port < 1 || e.Port > 65535 {
			return fmt.Errorf("client_http[%d]: port must be 1-65535", i)
		}
		if ports[e.Port] {
			return fmt.Errorf("client_http[%d]: duplicate port %d", i, e.Port)
		}
		ports[e.Port] = true
		if owner, ok := reservedMeshChatPort(e.Port); ok {
			return fmt.Errorf("client_http[%d]: port %d is already claimed by citadel (%s)", i, e.Port, owner)
		}
		if len(e.UIDs) == 0 {
			return fmt.Errorf("client_http[%d]: uids must not be empty", i)
		}
		if !ValidMeshChatTarget(e.Target) {
			return fmt.Errorf("client_http[%d]: target must be a node name or stable id (not an address)", i)
		}
		if len(e.Model) > maxMeshChatModelLen {
			return fmt.Errorf("client_http[%d]: model is too long", i)
		}
		for _, r := range e.Model {
			if r < ' ' || r == 0x7f {
				return fmt.Errorf("client_http[%d]: model contains a control character", i)
			}
		}
	}
	return nil
}

const meshChatFile = "mesh-chat.yaml"

// ErrMeshChatConfigUntrusted is returned when mesh-chat.yaml could be edited by a
// user other than the node's own, which would let that user grant themselves
// access to the client socket.
var ErrMeshChatConfigUntrusted = errors.New("mesh-chat.yaml (or its directory) is writable by another user or owned by one; refusing to trust it")

// DefaultMeshChat is the fail-closed default: no socket, nobody admitted.
func DefaultMeshChat() *MeshChat { return &MeshChat{} }

// LoadMeshChat reads mesh-chat.yaml from configDir. A missing file is the
// default (no socket). A file that is unreadable, malformed, or editable by
// another user yields the default PLUS an error, so the caller can say why the
// socket stays off instead of silently ignoring the file.
func LoadMeshChat(configDir string) (*MeshChat, error) {
	path := filepath.Join(configDir, meshChatFile)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return DefaultMeshChat(), nil
	}
	if err != nil {
		return DefaultMeshChat(), fmt.Errorf("stat %s: %w", meshChatFile, err)
	}
	if !info.Mode().IsRegular() || !meshChatFileTrusted(info) {
		return DefaultMeshChat(), ErrMeshChatConfigUntrusted
	}
	// Someone who can write the directory can replace the file between the
	// checks above and the read below, so the directory must be ours too.
	if dirInfo, err := os.Stat(configDir); err != nil || !meshChatDirTrusted(dirInfo) {
		return DefaultMeshChat(), ErrMeshChatConfigUntrusted
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return DefaultMeshChat(), fmt.Errorf("read %s: %w", meshChatFile, err)
	}
	c := DefaultMeshChat()
	// Unknown keys are refused: a misspelled model or uids key must not silently
	// loosen a lane.
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil && !errors.Is(err, io.EOF) {
		return DefaultMeshChat(), fmt.Errorf("parse %s: %w", meshChatFile, err)
	}
	if err := c.validate(); err != nil {
		return DefaultMeshChat(), fmt.Errorf("%s: %w", meshChatFile, err)
	}
	return c, nil
}

// SaveMeshChat writes mesh-chat.yaml owner-only (0600).
func SaveMeshChat(configDir string, c *MeshChat) error {
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("marshal mesh chat config: %w", err)
	}
	return os.WriteFile(filepath.Join(configDir, meshChatFile), data, 0o600)
}
