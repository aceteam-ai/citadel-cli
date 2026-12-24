package botprobe

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

type fakeNav struct {
	final string
	err   error
	url   string
}

func (f *fakeNav) Navigate(ctx context.Context, url string) (string, error) {
	f.url = url
	return f.final, f.err
}

func TestProbeURLs(t *testing.T) {
	got, err := ProviderGoogle.ProbeURL()
	if err != nil || got != "https://myaccount.google.com/" {
		t.Errorf("google probe url = %q, err = %v", got, err)
	}
	got, err = ProviderMicrosoft.ProbeURL()
	if err != nil || got != "https://outlook.office.com/mail/" {
		t.Errorf("microsoft probe url = %q, err = %v", got, err)
	}
	if _, err := Provider("nonsense").ProbeURL(); err == nil {
		t.Error("unknown provider must be refused")
	}
}

func TestClassifyGoogle(t *testing.T) {
	cases := []struct {
		name string
		url  string
		want State
	}{
		{"account page stays", "https://myaccount.google.com/", StateSignedIn},
		{"account page without trailing slash", "https://myaccount.google.com", StateSignedIn},
		{"account page with query", "https://myaccount.google.com/?pli=1", StateSignedIn},
		{"multi-account root", "https://myaccount.google.com/u/1/", StateSignedIn},
		{"multi-account root without slash", "https://myaccount.google.com/u/0", StateSignedIn},
		// No positive evidence: any other page on the account host is unknown.
		{"other account path is unknown", "https://myaccount.google.com/personal-info", StateUnknown},
		{"interstitial on account host is unknown", "https://myaccount.google.com/signinoptions/rescuephone", StateUnknown},
		{"error page on account host is unknown", "https://myaccount.google.com/error", StateUnknown},
		{"traversal past multi-account root is unknown", "https://myaccount.google.com/u/0/../intro", StateUnknown},
		// Google's signed-out landing on the account host.
		{"signed-out intro landing", "https://myaccount.google.com/intro", StateSignedOut},
		{"signed-out intro landing with path", "https://myaccount.google.com/intro/security?hl=en", StateSignedOut},
		{"intro lookalike path is unknown", "https://myaccount.google.com/introduction", StateUnknown},
		{"redirect to sign-in host", "https://accounts.google.com/signin/v2/identifier?hl=en", StateSignedOut},
		{"redirect to sign-in host root", "https://accounts.google.com/", StateSignedOut},
		{"host case-insensitive", "https://ACCOUNTS.GOOGLE.com/signin", StateSignedOut},
		{"lookalike host is unknown", "https://accounts.google.com.evil.example/", StateUnknown},
		{"unrelated host is unknown", "https://example.com/", StateUnknown},
		{"non-https is unknown", "http://accounts.google.com/signin", StateUnknown},
		{"userinfo is unknown", "https://user@accounts.google.com/signin", StateUnknown},
		{"nonstandard port is unknown", "https://accounts.google.com:8443/signin", StateUnknown},
		{"empty url is unknown", "", StateUnknown},
		{"garbage is unknown", "not a url", StateUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(ProviderGoogle, tc.url); got != tc.want {
				t.Errorf("Classify(%q) = %q, want %q", tc.url, got, tc.want)
			}
		})
	}
}

func TestClassifyMicrosoft(t *testing.T) {
	cases := []struct {
		name string
		url  string
		want State
	}{
		{"stays on probe host", "https://outlook.office.com/mail/", StateSignedIn},
		{"mailbox folder", "https://outlook.office.com/mail/inbox", StateSignedIn},
		{"mailbox without slash", "https://outlook.office.com/mail", StateSignedIn},
		// No positive evidence: any other page on the probe host is unknown.
		{"probe host root is unknown", "https://outlook.office.com/", StateUnknown},
		{"other probe host path is unknown", "https://outlook.office.com/owa/", StateUnknown},
		{"mail lookalike path is unknown", "https://outlook.office.com/mailbox-error", StateUnknown},
		{"redirect to login.microsoftonline.com", "https://login.microsoftonline.com/common/oauth2/v2.0/authorize", StateSignedOut},
		{"redirect to login.live.com", "https://login.live.com/login.srf", StateSignedOut},
		{"redirect to login.microsoft.com", "https://login.microsoft.com/", StateSignedOut},
		{"host case-insensitive", "https://LOGIN.MICROSOFTONLINE.com/", StateSignedOut},
		{"lookalike host is unknown", "https://login.microsoftonline.com.evil.example/", StateUnknown},
		{"unrelated host is unknown", "https://example.com/", StateUnknown},
		{"non-https is unknown", "http://login.live.com/login.srf", StateUnknown},
		{"empty url is unknown", "", StateUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(ProviderMicrosoft, tc.url); got != tc.want {
				t.Errorf("Classify(%q) = %q, want %q", tc.url, got, tc.want)
			}
		})
	}
}

func TestCheckSignedInAndOut(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	nav := &fakeNav{final: "https://myaccount.google.com/"}
	v, err := Check(context.Background(), nav, ProviderGoogle, clock)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if v.State != StateSignedIn || v.Provider != ProviderGoogle || !v.CheckedAt.Equal(now) {
		t.Errorf("verdict = %+v", v)
	}
	want, _ := ProviderGoogle.ProbeURL()
	if nav.url != want {
		t.Errorf("navigated to %q, want the probe url", nav.url)
	}

	nav = &fakeNav{final: "https://accounts.google.com/signin"}
	v, err = Check(context.Background(), nav, ProviderGoogle, clock)
	if err != nil || v.State != StateSignedOut {
		t.Errorf("verdict = %+v, err = %v", v, err)
	}
}

func TestCheckNavigationErrorIsUnknown(t *testing.T) {
	nav := &fakeNav{err: errors.New("session died")}
	v, err := Check(context.Background(), nav, ProviderMicrosoft, nil)
	if err == nil {
		t.Fatal("navigation error must be reported")
	}
	if v.State != StateUnknown || v.Provider != ProviderMicrosoft {
		t.Errorf("verdict = %+v, want unknown with provider kept", v)
	}
	if strings.Contains(err.Error(), "http") {
		t.Errorf("error leaks the probe url: %v", err)
	}
}

func TestCheckUnknownProvider(t *testing.T) {
	if _, err := Check(context.Background(), &fakeNav{}, Provider("nonsense"), nil); err == nil {
		t.Fatal("unknown provider must be refused")
	}
}

func TestVerdictJSONIsOnlyVerdictFields(t *testing.T) {
	v := Verdict{Provider: ProviderGoogle, State: StateSignedIn, CheckedAt: time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"provider":"google","state":"signed_in","checked_at":"2026-11-17T12:00:00Z"}`
	if string(b) != want {
		t.Errorf("json = %s, want %s", b, want)
	}
	for _, bad := range []string{"email", "cookie", "token", "passphrase", "share"} {
		if strings.Contains(strings.ToLower(string(b)), bad) {
			t.Errorf("verdict json contains %q", bad)
		}
	}
}

func TestVerdictHasNoExtraFields(t *testing.T) {
	typ := reflect.TypeOf(Verdict{})
	allowed := map[string]bool{"Provider": true, "State": true, "CheckedAt": true}
	for i := 0; i < typ.NumField(); i++ {
		if !allowed[typ.Field(i).Name] {
			t.Errorf("Verdict has extra field %s; it must never carry emails, cookies or tokens", typ.Field(i).Name)
		}
	}
}
