package controlcenter

import (
	"errors"
	"strings"
	"testing"
)

func TestRenderSharingSectionLoading(t *testing.T) {
	got := renderSharingSection(nil, nil, true)
	if !strings.Contains(got, "loading...") {
		t.Fatalf("loading render = %q", got)
	}
	if strings.Contains(got, "Owner:") {
		t.Fatalf("loading render must not claim an owner yet: %q", got)
	}
}

func TestRenderSharingSectionNamesOrganizations(t *testing.T) {
	info := &SharingInfo{
		Owner: "Acme (owner-org)",
		Orgs: []SharingOrg{
			{ID: "org-b", Name: "Beta"},
			{ID: "org-c", Name: ""},
		},
	}
	got := renderSharingSection(info, nil, false)
	for _, want := range []string{"Owner:", "Acme (owner-org)", "Shared with:", "Beta", "org-c", sharingModalGrantsCopy, sharingModalNoShellCopy} {
		if !strings.Contains(got, want) {
			t.Errorf("render missing %q:\n%s", want, got)
		}
	}
}

func TestRenderSharingSectionEmpty(t *testing.T) {
	got := renderSharingSection(&SharingInfo{Owner: "Acme"}, nil, false)
	if !strings.Contains(got, "none") {
		t.Fatalf("empty render = %q", got)
	}
}

func TestRenderSharingSectionErrorIsSanitised(t *testing.T) {
	got := renderSharingSection(nil, errors.New("boom\nwith\x00control"), false)
	if strings.Contains(got, "\x00") || strings.Contains(got, "boom\n") {
		t.Fatalf("render retained control bytes: %q", got)
	}
	if !strings.Contains(got, "boom with control") {
		t.Fatalf("render = %q", got)
	}
}

func TestRenderSharingModalControls(t *testing.T) {
	loaded := renderSharingModal(&SharingInfo{Owner: "Acme"}, nil, false)
	if !strings.Contains(loaded, "Add organization") || !strings.Contains(loaded, "Remove organization") {
		t.Fatalf("loaded modal missing controls: %q", loaded)
	}
	loading := renderSharingModal(nil, nil, true)
	if strings.Contains(loading, "Add organization") {
		t.Fatalf("loading modal must not offer actions: %q", loading)
	}
}

func TestSharingSnapshotIsIndependent(t *testing.T) {
	cc := &ControlCenter{sharingInfo: &SharingInfo{Owner: "Acme", Orgs: []SharingOrg{{ID: "org-b", Name: "Beta"}}}}
	got := cc.sharingSnapshot()
	got.Orgs[0].Name = "Changed"
	if cc.sharingInfo.Orgs[0].Name != "Beta" {
		t.Fatal("sharingSnapshot must copy the org slice")
	}
}

func TestSharingOrgDisplayAndRemoveLabel(t *testing.T) {
	named := SharingOrg{ID: "org-b", Name: "Beta"}
	if named.Display() != "Beta" {
		t.Fatalf("display = %q", named.Display())
	}
	if !strings.Contains(named.removeLabel(), "org-b") || !strings.Contains(named.removeLabel(), "Beta") {
		t.Fatalf("remove label must keep id and name: %q", named.removeLabel())
	}
	unnamed := SharingOrg{ID: "org-c"}
	if unnamed.Display() != "org-c" || unnamed.removeLabel() != "org-c" {
		t.Fatalf("unnamed org = %q / %q", unnamed.Display(), unnamed.removeLabel())
	}
}

func TestSharingRemoveLabelEscapesServerName(t *testing.T) {
	org := SharingOrg{ID: "11111111-1111-4111-8111-111111111111", Name: "[red]Evil\x1b[2J[-]"}
	label := org.removeLabel()
	if strings.Contains(label, "\x1b") || strings.Contains(label, "[red]") {
		t.Fatalf("remove label not escaped: %q", label)
	}
	if !strings.Contains(label, org.ID) {
		t.Fatalf("remove label lost the id: %q", label)
	}
}
