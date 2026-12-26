package appexplore

import (
	"strings"
	"testing"
)

func TestGateDenyList(t *testing.T) {
	g := NewGate(&Profile{
		DenyExtra:     []string{"archive"},
		AllowOverride: []string{"Share Feedback"},
		Fixtures:      map[string]string{"email": "a@example.com"},
	})
	cases := []struct {
		e       Element
		fixture string
		want    string
	}{
		{Element{Role: "Button", Label: "Settings"}, "", ""},
		{Element{Role: "Button", Label: "Buy now"}, "", ReasonDenied},
		{Element{Role: "Button", Label: "Payments"}, "", ""},
		{Element{Role: "Button", Label: "Postcode"}, "", ""},
		{Element{Role: "Button", Label: "Calling"}, "", ReasonDenied},
		{Element{Role: "Button", Label: "Posting"}, "", ReasonDenied},
		{Element{Role: "Button", Label: "Paid"}, "", ReasonDenied},
		{Element{Role: "Button", Label: "Bought"}, "", ReasonDenied},
		{Element{Role: "Button", Label: "Deleted items"}, "", ReasonDenied},
		{Element{Role: "Button", ID: "deleteButton"}, "", ReasonDenied},
		{Element{Role: "Button", Label: "Sign Out"}, "", ReasonDenied},
		{Element{Role: "Button", Label: "Logout"}, "", ReasonDenied},
		{Element{Role: "Button", Label: "Log out of all devices"}, "", ReasonDenied},
		{Element{Role: "Cell", Label: "Item", Traits: []string{"Subscribe"}}, "", ReasonDenied},
		{Element{Role: "Button", Label: "Archive"}, "", ReasonDenied},
		{Element{Role: "Button", Label: "Share Feedback"}, "", ""},
		{Element{Role: "Button", Label: "Share"}, "", ReasonDenied},
		{Element{Role: "Button", Label: "Sign in"}, "", ""},
		{Element{Role: "TextField", Label: "Email"}, "email", ""},
		{Element{Role: "TextField", Label: "Email"}, "a@example.com", ReasonNotFixture},
		{Element{Role: "TextField", Label: "Email"}, "", ReasonNotFixture},
		{Element{Role: "SecureTextField", Label: "Password", Secure: true}, "email", ReasonSecureField},
	}
	for _, c := range cases {
		if got := g.Check(c.e, c.fixture); got != c.want {
			t.Errorf("Check(%+v, %q) = %q, want %q", c.e, c.fixture, got, c.want)
		}
	}
}

func TestAllowOverrideNeverAllowsSecureTyping(t *testing.T) {
	g := NewGate(&Profile{AllowOverride: []string{"Password"}, Fixtures: map[string]string{"pw": "x"}})
	if got := g.Check(Element{Role: "SecureTextField", Label: "Password", Secure: true}, "pw"); got != ReasonSecureField {
		t.Fatalf("got %q", got)
	}
}

func screenOf(nodes ...*Node) *Screen {
	return Normalize(&Node{Role: "Application", Enabled: true, Children: nodes})
}

func TestFindMarkerAllowsChangingDigits(t *testing.T) {
	root := &Node{Role: "Application", Children: []*Node{{Role: "StaticText", Label: "Signed in 42"}}}
	if !findMarker(root, "Signed in 7") {
		t.Fatal("dynamic marker was lost")
	}
	if findMarker(root, "Signed out 7") {
		t.Fatal("different marker matched")
	}
}

func TestFingerprintIgnoresDynamicText(t *testing.T) {
	a := screenOf(
		&Node{Role: "NavigationBar", ID: "chats", Enabled: true},
		&Node{Role: "StaticText", Label: "10:45 AM", Enabled: true},
		&Node{Role: "StaticText", Label: "See you tomorrow!", Enabled: true},
		&Node{Role: "Button", Label: "Unread (3)", Value: "on", Enabled: true},
	)
	b := screenOf(
		&Node{Role: "NavigationBar", ID: "chats", Enabled: true},
		&Node{Role: "StaticText", Label: "11:02 PM", Enabled: true},
		&Node{Role: "StaticText", Label: "A different message body", Enabled: true},
		&Node{Role: "Button", Label: "Unread (12)", Value: "off", Enabled: true},
	)
	if a.Hash != b.Hash {
		t.Fatal("dynamic text changed the fingerprint")
	}
	if a.Elements[0].Key != "Button||unread (#)" {
		t.Fatalf("key = %q", a.Elements[0].Key)
	}
}

func TestSimilarScreensMatch(t *testing.T) {
	var base []*Node
	for i := 0; i < 20; i++ {
		base = append(base, &Node{Role: "Cell", ID: "row" + string(rune('a'+i)), Enabled: true})
	}
	a := screenOf(base...)
	b := screenOf(append(base[:19:19], &Node{Role: "Cell", ID: "other", Enabled: true})...)
	c := screenOf(&Node{Role: "Button", ID: "x", Enabled: true})
	if Similarity(a, b) < SameScreenThreshold {
		t.Fatalf("near-identical screens: %v", Similarity(a, b))
	}
	if Similarity(a, c) >= SameScreenThreshold {
		t.Fatalf("different screens: %v", Similarity(a, c))
	}
	var ss screenSet
	ra := ss.add(a)
	if ss.match(b) != ra || ss.match(c) != nil {
		t.Fatal("match did not use the threshold")
	}
}

func TestDuplicateElementsGetDistinctKeys(t *testing.T) {
	s := screenOf(
		&Node{Role: "Button", Label: "More", Enabled: true},
		&Node{Role: "Button", Label: "More", Enabled: true},
		&Node{Role: "Button", Label: "Disabled", Enabled: false},
	)
	if len(s.Elements) != 2 || s.Elements[0].Key == s.Elements[1].Key {
		t.Fatalf("elements = %+v", s.Elements)
	}
}

const goodProfile = `
bundle_id: com.example.app
platform: ios
start: resume
requires_human_login: true
login_marker: mainTabs
fixtures:
  query: hello
deny_extra: [archive]
allow_override: ["Share Feedback"]
permission_prompts:
  allow: [camera]
`

func TestParseProfile(t *testing.T) {
	p, err := ParseProfile(strings.NewReader(goodProfile))
	if err != nil {
		t.Fatal(err)
	}
	if p.Start != StartResume || p.Fixtures["query"] != "hello" || p.PermissionPrompts.Allow[0] != "camera" {
		t.Fatalf("profile = %+v", p)
	}
	d, err := ParseProfile(strings.NewReader("bundle_id: com.example.app\nplatform: ios\n"))
	if err != nil || d.Start != StartLaunch {
		t.Fatalf("defaults: %+v %v", d, err)
	}
	bad := []string{
		goodProfile + "unknown_key: 1\n",
		"bundle_id: com.example.app\nplatform: android\n",
		"bundle_id: 'bad id'\nplatform: ios\n",
		"bundle_id: com.example.app\nplatform: ios\nrequires_human_login: true\n",
		"bundle_id: com.example.app\nplatform: ios\nstart: somewhere\n",
		"bundle_id: com.example.app\nplatform: ios\nfixtures:\n  Bad-Key: x\n",
		"bundle_id: com.example.app\nplatform: ios\n---\nbundle_id: other\n",
	}
	for _, b := range bad {
		if _, err := ParseProfile(strings.NewReader(b)); err == nil {
			t.Errorf("accepted:\n%s", b)
		}
	}
}
