package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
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
	if err := yaml.Unmarshal(data, c); err != nil {
		return DefaultMeshChat(), fmt.Errorf("parse %s: %w", meshChatFile, err)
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
