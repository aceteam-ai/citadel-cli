package redact

import (
	"strings"
	"testing"
	"time"
)

func TestFingerprint(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"empty", "", "<empty>"},
		{"one char", "a", "<redacted>"},
		{"fifteen chars", "123456789012345", "<redacted>"},
		{"sixteen chars", "1234567890123456", "…3456"},
		{"long", "sk-abcdefghijklmnopqrstuvwxyz1234", "…1234"},
		{"unicode fifteen runes", strings.Repeat("é", 15), "<redacted>"},
		{"unicode sixteen runes", strings.Repeat("é", 12) + "日本語字", "…日本語字"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Fingerprint(tt.in); got != tt.want {
				t.Fatalf("Fingerprint(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestIsSensitiveName(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"Authorization", true},
		{"PROXY-AUTHORIZATION", true},
		{"Cookie", true},
		{"Set-Cookie", true},
		{"X-API-Key", true},
		{"access_token", true},
		{"client_secret", true},
		{"apikey", true},
		{"Password", true},
		{"passwd", true},
		{"sig", true},
		{"X-Signature", true},
		{"credentials", true},
		{"sessionid", true},
		{"Content-Type", false},
		{"Accept", false},
		{"page", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsSensitiveName(tt.name); got != tt.want {
				t.Fatalf("IsSensitiveName(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func TestHeader(t *testing.T) {
	secret := "abcdefghijklmnopqrstuvwxyz0123a1b2"
	tests := []struct {
		name, hname, value, want string
	}{
		{"bearer", "Authorization", "Bearer " + secret, "Bearer …a1b2"},
		{"mixed case proxy auth bearer", "proxy-authorization", "bearer " + secret, "bearer …a1b2"},
		{"basic has no tail", "Authorization", "Basic " + secret, "Basic <redacted>"},
		{"basic lowercase", "proxy-authorization", "basic " + secret, "basic <redacted>"},
		{"basic upper", "Authorization", "BASIC dXNlcjpwdw==", "BASIC <redacted>"},
		{"no scheme", "Authorization", secret, "…a1b2"},
		{"short token with scheme", "Authorization", "Bearer abc", "Bearer <redacted>"},
		{"empty authorization", "Authorization", "", "<empty>"},
		{"api key", "X-API-Key", secret, "…a1b2"},
		{"short api key", "x-api-key", "short", "<redacted>"},
		{"cookie", "Cookie", "session=" + secret, "…a1b2"},
		{"plain", "Content-Type", "application/json", "application/json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Header(tt.hname, tt.value)
			if got != tt.want {
				t.Fatalf("Header(%q, %q) = %q, want %q", tt.hname, tt.value, got, tt.want)
			}
			if len(tt.value) >= 16 && strings.Contains(got, tt.value) && tt.want != tt.value {
				t.Fatalf("full value leaked: %q", got)
			}
		})
	}
}

func TestURL(t *testing.T) {
	secret := "abcdefghijklmnopqrstuvwxyz0123a1b2"
	tests := []struct {
		name, in, want string
	}{
		{"no secrets", "https://example.com/a/b?x=1&y=2", "https://example.com?x=<redacted>&y=<redacted>"},
		{"userinfo password", "http://alice:" + secret + "@host:8000/p", "http://<redacted>:…a1b2@host:8000"},
		{"userinfo short password", "http://alice:pw@host/p", "http://<redacted>:<redacted>@host"},
		{"username only", "http://alice@host/p", "http://<redacted>@host"},
		{"git username hidden", "ssh://git@host/org/repo.git", "ssh://<redacted>@host"},
		{"short token as username", "https://fakeKey12345@example.test/secret", "https://<redacted>@example.test"},
		{"one-character username", "https://x@example.test/secret", "https://<redacted>@example.test"},
		{"empty username", "https://:short@example.test/x", "https://<empty>:<redacted>@example.test"},
		{"token as username", "https://ghp_" + secret + "@github.com/org/repo.git", "https://…a1b2@github.com"},
		{"token username and oauth password", "https://" + secret + ":x-oauth-basic@host/p", "https://…a1b2:<redacted>@host"},
		{"short username with long password", "http://alice:" + secret + "@host/p", "http://<redacted>:…a1b2@host"},
		{"fifteen rune username hidden", "http://123456789012345@host/p", "http://<redacted>@host"},
		{"token param", "http://h/sql?token=" + secret, "http://h?token=…a1b2"},
		{"mixed case names", "http://h/?API_Key=" + secret + "&Access_Token=" + secret + "&SIG=" + secret + "&q=hello", "http://h?API_Key=…a1b2&Access_Token=…a1b2&SIG=…a1b2&q=<redacted>"},
		{"short secret param", "http://h/?key=abc", "http://h?key=<redacted>"},
		{"empty secret param", "http://h/?key=&q=1", "http://h?key=<empty>&q=<redacted>"},
		{"webhook path omitted", "https://host/hooks/" + secret, "https://host"},
		{"escaped path omitted", "https://host/hooks/%61%62%63" + secret, "https://host"},
		{"oauth code", "https://host/callback?code=" + secret, "https://host?code=…a1b2"},
		{"unknown query value", "https://host/x?custom=" + secret, "https://host?custom=…a1b2"},
		{"bare query", "https://host/x?" + secret, "https://host?query=…a1b2"},
		{"opaque URL refused", "https:" + secret, "<unparseable url>"},
		{"fragment dropped", "http://h/p#access_token=" + secret, "http://h#redacted"},
		{"unparseable", "http://[::1", "<unparseable url>"},
		{"control char", "http://h/\x7f%zz", "<unparseable url>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := URL(tt.in)
			if got != tt.want {
				t.Fatalf("URL(%q) = %q, want %q", tt.in, got, tt.want)
			}
			if strings.Contains(got, secret) {
				t.Fatalf("full secret leaked: %q", got)
			}
		})
	}
}

func TestSensitiveCredentialAliases(t *testing.T) {
	const secret = "synthetic-credential-0123456789TAIL"
	for _, name := range []string{"X-Auth", "auth", "pwd", "pass", "bearer", "jwt"} {
		for _, variant := range []string{name, strings.ToUpper(name), " " + name + " "} {
			t.Run(variant, func(t *testing.T) {
				if !IsSensitiveName(variant) {
					t.Fatal("credential alias not recognized")
				}
				if got := Header(variant, secret); got != "…TAIL" {
					t.Fatal("credential alias header not fingerprinted")
				}
				if got := URL("http://example.test/?" + name + "=" + secret); strings.Contains(got, secret) || !strings.Contains(got, "…TAIL") {
					t.Fatal("credential alias query not fingerprinted")
				}
			})
		}
	}
}

func TestTextRedactsSecretShapes(t *testing.T) {
	secrets := map[string]string{
		"github":   "ghp_" + strings.Repeat("a1B2", 9),
		"aws":      "AKIA" + strings.Repeat("Q", 16),
		"bearer":   "Authorization: Bearer abcdefghijklmnop0123456789",
		"jwt":      "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dBjftJeZ4CVPmB92K27uhbUJU1p1r",
		"password": `{"password": "hunter2hunter2"}`,
		"url":      "postgres://admin:s3cr3tpw@db.internal/app",
		"pem":      "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASC\n-----END PRIVATE KEY-----",
	}
	for name, secret := range secrets {
		got := Text("before " + secret + " after")
		if !strings.Contains(got, Redacted) || !strings.HasPrefix(got, "before ") {
			t.Fatalf("%s not redacted: %q", name, got)
		}
		for _, frag := range []string{"hunter2", "s3cr3tpw", "MIIEvQ", "abcdefghijklmnop", "ghp_a1B2", "AKIAQQ", "dBjftJeZ"} {
			if strings.Contains(got, frag) {
				t.Fatalf("%s leaked %q: %q", name, frag, got)
			}
		}
	}
	if got := Text("plain words only"); got != "plain words only" {
		t.Fatalf("clean text altered: %q", got)
	}
}

func TestTextRedactsQuotedAndEscapedShapes(t *testing.T) {
	cases := map[string]string{
		"basic header":     `{"headers":{"Authorization":"Basic dXNlcjpwbGFudGVkcGFzcw=="}}`,
		"short quoted":     `{"Authorization":"Bearer abc"}`,
		"short token":      `{"authorization": "token xy"}`,
		"escaped export":   `export DB_PASSWORD=\"planted-pw-123\"`,
		"escaped json":     `curl -d '{\"password\":\"planted-pw-456\"}'`,
		"plain export":     `export DB_PASSWORD="planted-pw-123"`,
		"plain json":       `curl -d '{"password":"planted-pw-456"}'`,
		"sk-proj":          "sk-proj-" + strings.Repeat("aB3_", 12),
		"sk-ant api":       "sk-ant-api03-" + strings.Repeat("aB3_x", 20) + "AA",
		"sk-ant oat":       "sk-ant-oat01-" + strings.Repeat("aB3-", 12),
		"hugging face":     "hf_" + strings.Repeat("aB3dE", 8),
		"npm":              "npm_" + strings.Repeat("aB3dE", 8),
		"flag space":       "deploy --password planted-flag-pw now",
		"flag equals":      "deploy --password=planted-flag-pw now",
		"flag api key":     "tool --api-key planted-flag-pw",
		"sshpass":          "sshpass -p planted-flag-pw ssh host",
		"sshpass quoted":   `sshpass -p 'planted flag pw' ssh host`,
		"curl user":        "curl -u admin:planted-flag-pw https://x.example",
		"curl user quoted": `curl --user "admin:planted-flag-pw" https://x.example`,
		"aws ini":          "aws_secret_access_key = " + strings.Repeat("aB3/", 10),
		"aws env":          "AWS_SECRET_ACCESS_KEY=" + strings.Repeat("aB3/", 10),
		"aws json":         `{"aws_secret_access_key":"` + strings.Repeat("aB3/", 10) + `"}`,
	}
	for name, in := range cases {
		got := Text("before " + in + " after")
		if !strings.Contains(got, Redacted) {
			t.Fatalf("%s: not redacted: %q", name, got)
		}
		for _, frag := range []string{"planted-pw", "planted-flag-pw", "planted flag pw", "dXNlcjpw", "aB3_aB3_", "aB3dEaB3dE", "aB3/aB3/", "Bearer abc", "token xy", "aB3-aB3-"} {
			if strings.Contains(got, frag) {
				t.Fatalf("%s leaked %q: %q", name, frag, got)
			}
		}
	}
	if got := Text("ordinary: user passed the test, --verbose, -u 1000"); got != "ordinary: user passed the test, --verbose, -u 1000" {
		t.Fatalf("clean text altered: %q", got)
	}
}

func TestRangeNeverLeavesAFragmentAtTheCut(t *testing.T) {
	secret := "ghp_" + strings.Repeat("aB3dE5gH7", 4)
	for _, cut := range []int{len("xx") + 1, len("xx") + 10, len("xx") + len(secret) - 1} {
		s := "xx" + secret + "yy"
		head := Range(s, 0, cut)
		tail := Range(s, cut, len(s))
		if strings.Contains(head, "ghp_") || strings.Contains(tail, "aB3dE5") || strings.Contains(head+tail, secret[4:12]) {
			t.Fatalf("cut %d left a fragment: %q | %q", cut, head, tail)
		}
		if !strings.Contains(head, Redacted) || !strings.Contains(tail, Redacted) {
			t.Fatalf("cut %d: expected the span replaced on both sides: %q | %q", cut, head, tail)
		}
	}
	if Range("abc", 2, 1) != "" || Range("abc", -5, 99) != "abc" {
		t.Fatal("range bounds")
	}
}

func TestTextHasNoSuperlinearCost(t *testing.T) {
	inputs := []string{
		strings.Repeat("a", 64<<10),
		strings.Repeat("password ", 8<<10),
		strings.Repeat("Authorization: ", 4<<10),
		strings.Repeat("curl -u ", 8<<10),
		strings.Repeat("--password ", 6<<10),
		strings.Repeat("sshpass -p ", 6<<10),
		strings.Repeat(`\"\'"'`, 8<<10),
		strings.Repeat("secret_", 9<<10) + "=",
	}
	start := time.Now()
	for _, in := range inputs {
		_ = Text(in)
	}
	if d := time.Since(start); d > 60*time.Second {
		t.Fatalf("redaction of pathological input took %v", d)
	}
}
