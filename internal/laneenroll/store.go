package laneenroll

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/aceteam-ai/citadel-cli/internal/containersession"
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
	key, err := nodevault.OpenKeyCompartment(filepath.Join(s.NodeDir, keyFileName), create)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		return nil, ErrStorage
	}
	return &containersession.SealedFileStore{Dir: filepath.Join(s.NodeDir, storeDirName, dir), Sealer: key}, nil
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
	defer clear(credential)
	if err := store.Save(lane, containersession.Bundle{"credential": credential, "metadata": meta}); err != nil {
		return ErrStorage
	}
	return nil
}

func (s FileStore) Load(lane string) (Grant, error) {
	store, err := s.sealed("lanes", false)
	if err != nil {
		return Grant{}, ErrCredsMissing
	}
	bundle, err := store.Load(lane)
	if err != nil {
		return Grant{}, ErrCredsMissing
	}
	var meta grantMetadata
	if json.Unmarshal(bundle["metadata"], &meta) != nil {
		clear(bundle["credential"])
		return Grant{}, ErrCredsMissing
	}
	grant := Grant{Credential: bundle["credential"], NodeID: meta.NodeID, Lane: meta.Lane, Tools: meta.Tools, RequestsPerMinute: meta.RequestsPerMinute, AccountLabel: meta.AccountLabel, HostApproved: meta.HostApproved}
	if !validGrant(grant, grant.NodeID, lane) || grant.NodeID == "" {
		clear(grant.Credential)
		return Grant{}, ErrCredsMissing
	}
	return grant, nil
}
