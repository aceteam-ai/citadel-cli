package laneenroll

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/aceteam-ai/citadel-cli/internal/containersession"
	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/aceteam-ai/citadel-cli/internal/nodevault"
)

const (
	keyFileName  = "lane-credential.key"
	storeDirName = "lane-credentials"
)

// FileStore keeps lane credentials in the existing node-key compartment. The
// directory contains ciphertext only; the key remains private to the node user.
type FileStore struct{ NodeDir string }

type grantMetadata struct {
	NodeID            string   `json:"node_id"`
	Lane              string   `json:"lane"`
	Tools             []string `json:"tools"`
	RequestsPerMinute int      `json:"requests_per_minute"`
	AccountLabel      string   `json:"account_label"`
	HostApproved      bool     `json:"host_approved"`
}

func (s FileStore) sealed(dir string, create bool) (*containersession.SealedFileStore, error) {
	if !filepath.IsAbs(s.NodeDir) {
		return nil, ErrStorage
	}
	root := filepath.Join(s.NodeDir, storeDirName)
	sub := filepath.Join(root, dir)
	for _, p := range []string{root, sub} {
		if err := privateDir(p, create); err != nil {
			return nil, err
		}
	}
	key, err := nodevault.OpenKeyCompartment(filepath.Join(s.NodeDir, keyFileName), create)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		return nil, ErrStorage
	}
	sealer := contextSealer{inner: key, prefix: "lane-enroll/" + dir + "/"}
	return &containersession.SealedFileStore{Dir: sub, Sealer: sealer}, nil
}

// contextSealer gives each lane-credential store its own sealing context, so a
// blob sealed in one store (host approval, lane grants) never opens in another,
// nor in a declared session's store that shares the node key.
type contextSealer struct {
	inner  containersession.Sealer
	prefix string
}

func (c contextSealer) Seal(context string, plaintext []byte) ([]byte, error) {
	return c.inner.Seal(c.prefix+context, plaintext)
}

func (c contextSealer) Unseal(context string, ciphertext []byte) ([]byte, error) {
	return c.inner.Unseal(c.prefix+context, ciphertext)
}

// privateDir requires path to be a real directory (never a symlink) owned by
// this user with no group or other access. A missing directory is created 0700
// only when create is set; an unsafe one is refused, never repaired.
func privateDir(path string, create bool) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if !create {
			return os.ErrNotExist
		}
		if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return ErrStorage
		}
		info, err = os.Lstat(path)
	}
	if err != nil || !info.IsDir() || !ownedPrivate(info) {
		return ErrStorage
	}
	return nil
}

// regularLeaf refuses a sealed blob that is a symlink or not a regular file.
// A missing blob is left to the sealed store, which reports it as absent.
func regularLeaf(dir, name string) error {
	info, err := os.Lstat(filepath.Join(dir, name+".sealed"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return ErrStorage
	}
	return nil
}

// StatePaths names everything on disk that holds or protects a lane credential:
// the node key file and the directory of sealed bundles. The lane runner proves
// the harness identity cannot read any of them before it opens the store.
func (s FileStore) StatePaths() []string {
	return []string{filepath.Join(s.NodeDir, keyFileName), filepath.Join(s.NodeDir, storeDirName)}
}

func (s FileStore) HostApproved() (bool, error) {
	store, err := s.sealed("approval", false)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if regularLeaf(store.Dir, "host") != nil {
		return false, ErrStorage
	}
	bundle, err := store.Load("host")
	if errors.Is(err, containersession.ErrNoCredentials) {
		return false, nil
	}
	if err != nil {
		return false, ErrStorage
	}
	return string(bundle["approved"]) == "1", nil
}

// recordHostApproval is not exposed until an authenticated host-owner flow
// exists. Tests use it to exercise the future sealed approval record.
func (s FileStore) recordHostApproval() error {
	store, err := s.sealed("approval", true)
	if err != nil {
		return err
	}
	if err := store.Save("host", containersession.Bundle{"approved": []byte("1")}); err != nil {
		return ErrStorage
	}
	return nil
}

func (s FileStore) Save(lane string, g Grant) error {
	if !validGrant(g, g.NodeID, lane) || g.NodeID == "" {
		return ErrInvalidGrant
	}
	store, err := s.sealed("lanes", true)
	if err != nil {
		return err
	}
	meta, err := json.Marshal(grantMetadata{g.NodeID, g.Lane, g.Tools, g.RequestsPerMinute, g.AccountLabel, g.HostApproved})
	if err != nil {
		return ErrStorage
	}
	credential := append([]byte(nil), g.Credential...)
	defer wipeBytes(credential)
	if err := store.Save(lane, containersession.Bundle{"credential": credential, "metadata": meta}); err != nil {
		return ErrStorage
	}
	return nil
}

func (s FileStore) Load(lane string) (Grant, error) {
	if declaredsession.ValidateName(lane) != nil {
		return Grant{}, ErrCredsMissing
	}
	store, err := s.sealed("lanes", false)
	if err != nil || regularLeaf(store.Dir, lane) != nil {
		return Grant{}, ErrCredsMissing
	}
	bundle, err := store.Load(lane)
	if err != nil {
		return Grant{}, ErrCredsMissing
	}
	var meta grantMetadata
	if json.Unmarshal(bundle["metadata"], &meta) != nil {
		wipeBytes(bundle["credential"])
		return Grant{}, ErrCredsMissing
	}
	grant := Grant{Credential: bundle["credential"], NodeID: meta.NodeID, Lane: meta.Lane, Tools: meta.Tools, RequestsPerMinute: meta.RequestsPerMinute, AccountLabel: meta.AccountLabel, HostApproved: meta.HostApproved}
	if !validGrant(grant, grant.NodeID, lane) || grant.NodeID == "" {
		wipeBytes(grant.Credential)
		return Grant{}, ErrCredsMissing
	}
	return grant, nil
}
