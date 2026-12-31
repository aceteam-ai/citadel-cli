package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/nexus"
)

const (
	ownerPinA = "123e4567-e89b-42d3-a456-426614174000"
	ownerPinB = "123e4567-e89b-42d3-a456-426614174002"
)

func readOwnerPin(t *testing.T, dir string) string {
	t.Helper()
	dc := readDeviceConfigFromDirs([]string{dir})
	if dc == nil {
		return ""
	}
	return dc.OwnerUserID
}

func writeOwnerPinFixture(t *testing.T, dir, pin, orgID, userEmail string) {
	t.Helper()
	content := "device_api_token: prior-bearer\napi_base_url: https://api.example.test\norg_id: " + orgID + "\n"
	if userEmail != "" {
		content += "user_email: " + userEmail + "\n"
	}
	if pin != "" {
		content += "owner_user_id: " + pin + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestSaveDeviceConfigPersistsAuthenticatedOwnerPin(t *testing.T) {
	dir := t.TempDir()
	token := &nexus.TokenResponse{
		DeviceAPIToken: "bearer",
		APIBaseURL:     "https://api.example.test",
		OrgID:          "org-test",
		UserEmail:      "user@example.test",
		OwnerUserID:    ownerPinA,
	}
	if err := saveDeviceConfigToDir(dir, token); err != nil {
		t.Fatal(err)
	}
	if got := readOwnerPin(t, dir); got != ownerPinA {
		t.Fatalf("owner pin = %q, want %q", got, ownerPinA)
	}
	pin, err := loadSessionSearchOwnerPin(dir, "org-test")
	if err != nil || pin != ownerPinA {
		t.Fatalf("session search pin = %q, %v", pin, err)
	}
}

func TestOwnerPinLegacyConfigWithoutPinRemainsReadable(t *testing.T) {
	dir := t.TempDir()
	writeOwnerPinFixture(t, dir, "", "org-test", "")
	if got := readOwnerPin(t, dir); got != "" {
		t.Fatalf("legacy config pin = %q, want empty", got)
	}
	pin, err := loadSessionSearchOwnerPin(dir, "org-test")
	if err != nil || pin != "" {
		t.Fatalf("legacy session search pin = %q, %v", pin, err)
	}
}

func TestEnrollDevicePersistsAuthenticatedOwnerPin(t *testing.T) {
	h := newEnrollHarness(t, 1)
	h.mock.SetSuccessToken(&nexus.TokenResponse{
		Authkey:        enrollTestAuthkey,
		DeviceAPIToken: enrollTestAPIToken,
		APIBaseURL:     "https://api.example.test",
		OrgID:          "org-test",
		OrgName:        "Test Org",
		UserEmail:      "user@example.test",
		OwnerUserID:    ownerPinA,
	})

	if _, err := h.run(context.Background()); err != nil {
		t.Fatalf("enroll: %v", err)
	}
	if got := h.config()["owner_user_id"]; got != ownerPinA {
		t.Fatalf("enrollment pin = %v, want %q", got, ownerPinA)
	}
}

func TestEnrollDeviceRotatesOwnerPinOnRelink(t *testing.T) {
	h := newEnrollHarness(t, 1)
	writeOwnerPinFixture(t, h.configDir, ownerPinA, "org-test", "user@example.test")
	h.opts.ForceNew = true
	h.deps.hasState = func() bool { return true }
	h.mock.SetSuccessToken(&nexus.TokenResponse{
		Authkey:        enrollTestAuthkey,
		DeviceAPIToken: enrollTestAPIToken,
		APIBaseURL:     "https://api.example.test",
		OrgID:          "org-test",
		OrgName:        "Test Org",
		UserEmail:      "user@example.test",
		OwnerUserID:    ownerPinB,
	})

	if _, err := h.run(context.Background()); err != nil {
		t.Fatalf("relink: %v", err)
	}
	if got := h.config()["owner_user_id"]; got != ownerPinB {
		t.Fatalf("relinked pin = %v, want %q", got, ownerPinB)
	}
}

func TestEnrollDeviceChangedOwnerCannotInheritPriorPin(t *testing.T) {
	h := newEnrollHarness(t, 1)
	writeOwnerPinFixture(t, h.configDir, ownerPinA, "prior-org", "prior@example.test")
	h.opts.ForceNew = true
	h.deps.hasState = func() bool { return true }
	// An older server omits the immutable owner ID, so relinking must clear
	// the previous pin regardless of the display account fields.
	h.mock.SetSuccessToken(&nexus.TokenResponse{
		Authkey:        enrollTestAuthkey,
		DeviceAPIToken: enrollTestAPIToken,
		APIBaseURL:     "https://api.example.test",
		OrgID:          "new-org",
		OrgName:        "New Org",
		UserEmail:      "new@example.test",
	})

	if _, err := h.run(context.Background()); err != nil {
		t.Fatalf("relink: %v", err)
	}
	if got, present := h.config()["owner_user_id"]; present {
		t.Fatalf("changed owner inherited the prior pin: %v", got)
	}
}

func TestEnrollDeviceSameEmailWithoutOwnerIDClearsPriorPin(t *testing.T) {
	h := newEnrollHarness(t, 1)
	writeOwnerPinFixture(t, h.configDir, ownerPinA, "org-test", "user@example.test")
	h.opts.ForceNew = true
	h.deps.hasState = func() bool { return true }
	h.mock.SetSuccessToken(&nexus.TokenResponse{
		Authkey:        enrollTestAuthkey,
		DeviceAPIToken: enrollTestAPIToken,
		APIBaseURL:     "https://api.example.test",
		OrgID:          "org-test",
		UserEmail:      "user@example.test",
	})

	if _, err := h.run(context.Background()); err != nil {
		t.Fatalf("relink: %v", err)
	}
	if got, present := h.config()["owner_user_id"]; present {
		t.Fatalf("relink without attested owner kept the prior pin: %v", got)
	}
}

func TestSaveDeviceConfigDropsPinWithoutAttestedOwnerOnSameEmailRefresh(t *testing.T) {
	dir := t.TempDir()
	base := &nexus.TokenResponse{
		DeviceAPIToken: "bearer",
		APIBaseURL:     "https://api.example.test",
		OrgID:          "org-test",
		UserEmail:      "user@example.test",
		OwnerUserID:    ownerPinA,
	}
	if err := saveDeviceConfigToDir(dir, base); err != nil {
		t.Fatal(err)
	}
	refresh := *base
	refresh.DeviceAPIToken = "bearer-2"
	refresh.OwnerUserID = ""
	if err := saveDeviceConfigToDir(dir, &refresh); err != nil {
		t.Fatal(err)
	}
	if got := readOwnerPin(t, dir); got != "" {
		t.Fatalf("same-org and same-email refresh retained an unattested owner pin: %q", got)
	}
}

func TestSaveDeviceConfigDropsPinWhenAuthenticatedAccountChanges(t *testing.T) {
	dir := t.TempDir()
	base := &nexus.TokenResponse{
		DeviceAPIToken: "bearer",
		APIBaseURL:     "https://api.example.test",
		OrgID:          "org-test",
		UserEmail:      "user@example.test",
		OwnerUserID:    ownerPinA,
	}
	if err := saveDeviceConfigToDir(dir, base); err != nil {
		t.Fatal(err)
	}
	next := &nexus.TokenResponse{
		DeviceAPIToken: "bearer-2",
		APIBaseURL:     "https://api.example.test",
		OrgID:          "org-test",
		UserEmail:      "other@example.test",
	}
	if err := saveDeviceConfigToDir(dir, next); err != nil {
		t.Fatal(err)
	}
	if got := readOwnerPin(t, dir); got != "" {
		t.Fatalf("changed account kept the prior pin: %q", got)
	}
}

func TestSaveDeviceConfigDropsPinWhenResponseOmitsAccount(t *testing.T) {
	cases := []struct {
		name         string
		storedEmail  string
		responseOrg  string
		responseMail string
	}{
		{
			name:        "same org, empty email",
			storedEmail: "user@example.test",
			responseOrg: "org-test",
		},
		{
			name:         "empty org, same email",
			storedEmail:  "user@example.test",
			responseMail: "user@example.test",
		},
		{
			name:        "both empty",
			storedEmail: "user@example.test",
		},
		{
			name:        "stored without email, same org and no email",
			storedEmail: "",
			responseOrg: "org-test",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeOwnerPinFixture(t, dir, ownerPinA, "org-test", tc.storedEmail)
			token := &nexus.TokenResponse{
				DeviceAPIToken: "bearer",
				APIBaseURL:     "https://api.example.test",
				OrgID:          tc.responseOrg,
				UserEmail:      tc.responseMail,
			}
			if err := saveDeviceConfigToDir(dir, token); err != nil {
				t.Fatal(err)
			}
			if got := readOwnerPin(t, dir); got != "" {
				t.Fatalf("pin kept without an attested owner ID: %q", got)
			}
		})
	}
}

func TestSaveRedisURLDropsOwnerPin(t *testing.T) {
	dir := t.TempDir()
	if err := saveDeviceConfigToDir(dir, &nexus.TokenResponse{
		DeviceAPIToken: "bearer",
		OrgID:          "org-test",
		OwnerUserID:    ownerPinA,
	}); err != nil {
		t.Fatal(err)
	}
	if err := saveRedisURLToDir(dir, "redis://api.example.test:6379"); err != nil {
		t.Fatal(err)
	}
	if got := readOwnerPin(t, dir); got != "" {
		t.Fatalf("redis transport kept the API owner pin: %q", got)
	}
}
