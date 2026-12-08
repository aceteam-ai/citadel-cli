package cmd

import "testing"

func TestInitExpectedOrg(t *testing.T) {
	for _, id := range []string{"", "org-123", "org_123"} {
		if err := validateInitOrgID(id); err != nil {
			t.Fatalf("valid ID %q: %v", id, err)
		}
	}
	for _, id := range []string{"with space", "line\nbreak", "-bad", "https://example.test"} {
		if err := validateInitOrgID(id); err == nil {
			t.Fatalf("invalid ID %q accepted", id)
		}
	}
	if err := checkInitOrg("org-123", "org-123"); err != nil {
		t.Fatal(err)
	}
	if err := checkInitOrg("org-123", "org-456"); err == nil {
		t.Fatal("wrong approved organization accepted")
	}
	if err := checkInitOrg("org-123", ""); err == nil {
		t.Fatal("missing approved organization accepted")
	}
}
