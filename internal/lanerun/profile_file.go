package lanerun

import (
	"github.com/aceteam-ai/citadel-cli/internal/harnessdriver"
	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
)

// LoadProfiles reads ProfileFileName from an owner-only directory (the same
// descriptor-anchored checks harness.yaml gets: directory 0700, file 0600, one
// link, owned by the caller, bounded, unchanged during the read) and parses it
// against reg. A platform without those checks refuses.
func LoadProfiles(dir string, reg *harnessregistry.Registry) (*ProfileSet, error) {
	raw, err := harnessdriver.ReadPrivateLeaf(dir, ProfileFileName)
	if err != nil {
		return nil, refuse(ReasonProfileInvalid, "profile file is missing, unreadable or not private")
	}
	return ParseProfiles(raw, reg)
}
