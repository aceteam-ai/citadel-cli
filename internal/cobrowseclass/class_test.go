package cobrowseclass

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestCategory(t *testing.T) {
	cases := []struct {
		name string
		d    Descriptor
		want FieldCategory
	}{
		// input types
		{"password type", Descriptor{Tag: "input", InputType: "password"}, CategoryCredential},
		{"email type", Descriptor{Tag: "input", InputType: "email"}, CategoryContact},
		{"tel type", Descriptor{Tag: "input", InputType: "TEL"}, CategoryContact},
		{"plain text", Descriptor{Tag: "input", InputType: "text", Name: "q2"}, CategoryNone},
		// autofill tokens
		{"ac current-password", Descriptor{Autocomplete: "current-password"}, CategoryCredential},
		{"ac username webauthn", Descriptor{Autocomplete: "username webauthn"}, CategoryCredential},
		{"ac one-time-code", Descriptor{Autocomplete: "one-time-code"}, CategoryCredential},
		{"ac cc-number billing", Descriptor{Autocomplete: "billing cc-number"}, CategoryPayment},
		{"ac cc-exp section", Descriptor{Autocomplete: "section-a billing cc-exp"}, CategoryPayment},
		{"ac work email", Descriptor{Autocomplete: "work email"}, CategoryContact},
		{"ac tel-national", Descriptor{Autocomplete: "shipping mobile tel-national"}, CategoryContact},
		{"ac given-name", Descriptor{Autocomplete: "given-name"}, CategoryIdentity},
		{"ac bday", Descriptor{Autocomplete: "bday"}, CategoryIdentity},
		{"ac postal-code", Descriptor{Autocomplete: "shipping postal-code"}, CategoryAddress},
		{"ac address-line1", Descriptor{Autocomplete: "address-line1"}, CategoryAddress},
		{"ac organization", Descriptor{Autocomplete: "organization"}, CategoryNone},
		{"ac off", Descriptor{Autocomplete: "off"}, CategoryNone},
		{"ac two field tokens", Descriptor{Autocomplete: "email tel"}, CategoryNone},
		// keywords
		{"name otpCode", Descriptor{Name: "otpCode"}, CategoryCredential},
		{"id pin", Descriptor{ID: "pin"}, CategoryCredential},
		{"label card number", Descriptor{Label: "Card number"}, CategoryPayment},
		{"name cvv", Descriptor{Name: "cvv"}, CategoryPayment},
		{"placeholder iban", Descriptor{Placeholder: "IBAN"}, CategoryPayment},
		{"label e-mail", Descriptor{Label: "E-Mail"}, CategoryContact},
		{"name phone_number", Descriptor{Name: "phone_number"}, CategoryContact},
		{"label date of birth", Descriptor{Label: "Date of birth"}, CategoryIdentity},
		{"name first_name", Descriptor{Name: "first_name"}, CategoryIdentity},
		{"name lastName", Descriptor{Name: "lastName"}, CategoryIdentity},
		{"name OTPCode", Descriptor{Name: "OTPCode"}, CategoryCredential},
		{"name CVVCode", Descriptor{Name: "CVVCode"}, CategoryPayment},
		{"name SSNNumber", Descriptor{Name: "SSNNumber"}, CategoryIdentity},
		{"name DBPassword", Descriptor{Name: "DBPassword"}, CategoryCredential},
		{"label ssn", Descriptor{Label: "SSN"}, CategoryIdentity},
		{"name zip", Descriptor{Name: "zip"}, CategoryAddress},
		{"label street", Descriptor{Label: "Street address"}, CategoryAddress},
		{"bare name is none", Descriptor{Name: "name"}, CategoryNone},
		{"bare code is none", Descriptor{Name: "code"}, CategoryNone},
		{"cc recipients is none", Descriptor{Name: "cc"}, CategoryNone},
		{"repo name is none", Descriptor{Label: "Repository name"}, CategoryNone},
		// strictest wins
		{"email and password keywords", Descriptor{Label: "Email or password"}, CategoryCredential},
		{"email address", Descriptor{Label: "Email address"}, CategoryContact},
		{"type email, ac off, name pwd", Descriptor{InputType: "email", Autocomplete: "off", Name: "pwd"}, CategoryCredential},
		{"payment ac and password name", Descriptor{InputType: "text", Autocomplete: "cc-csc", Name: "password"}, CategoryCredential},
		{"payment ac and pin label", Descriptor{InputType: "text", Autocomplete: "cc-number", Label: "PIN"}, CategoryCredential},
		// non-text types
		{"checkbox named email", Descriptor{InputType: "checkbox", Name: "email"}, CategoryNone},
		{"checkbox with payment ac", Descriptor{InputType: "checkbox", Autocomplete: "cc-number"}, CategoryNone},
		{"hidden named ssn", Descriptor{InputType: "hidden", Name: "ssn"}, CategoryNone},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Category(c.d); got != c.want {
				t.Fatalf("Category(%+v) = %q, want %q", c.d, got, c.want)
			}
		})
	}
}

func TestSearchExemption(t *testing.T) {
	cases := []struct {
		name string
		d    Descriptor
		want FieldCategory
	}{
		{"search flag with email keyword", Descriptor{Name: "email", Search: true}, CategoryNone},
		{"search type with address keyword", Descriptor{InputType: "search", Placeholder: "Search by address"}, CategoryNone},
		{"searchbox role", Descriptor{Role: "searchbox", Label: "Phone lookup"}, CategoryNone},
		{"search password is still credential", Descriptor{InputType: "password", Search: true}, CategoryCredential},
		{"search credential autocomplete", Descriptor{InputType: "search", Autocomplete: "current-password"}, CategoryCredential},
		{"search payment autocomplete", Descriptor{Role: "searchbox", Autocomplete: "cc-number"}, CategoryPayment},
		{"search passkey autocomplete", Descriptor{Search: true, Autocomplete: "username webauthn"}, CategoryCredential},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Category(c.d); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
	// The exemption covers the field, not the value: a detector still fires.
	if got := ValueClass("call me at +1 415 555 0100"); got != ClassPersonal {
		t.Fatalf("value in a search box: got %q, want personal", got)
	}
}

func TestDetectValue(t *testing.T) {
	cases := []struct {
		name string
		v    string
		want []string
	}{
		{"empty", "", []string{}},
		{"plain words", "best hiking trails near the lake", []string{}},
		{"date", "2024-01-15", []string{}},
		{"short number", "order 12345", []string{}},
		{"email", "write to someone@example.com today", []string{DetectEmail}},
		{"phone plus", "+44 20 7946 0958", []string{DetectPhone}},
		{"fully compact international phone twelve digits", "+447911123456", []string{DetectPhone}},
		{"fully compact international phone fifteen digits", "+123456789012345", []string{DetectPhone}},
		{"compact international phone grouped", "+44(020) 7946 0958", []string{DetectPhone}},
		{"compact international phone plain", "+44(020)79460958", []string{DetectPhone}},
		{"compact international phone mixed separators", "+1(555)123-4567", []string{DetectPhone}},
		{"compact international phone fifteen digits", "+123(4567) 1234 5678", []string{DetectPhone}},
		{"phone dashes", "555-123-4567", []string{DetectPhone}},
		{"phone parens", "(555) 123-4567", []string{DetectPhone}},
		{"card grouped", "4111 1111 1111 1111", []string{DetectCard}},
		{"card plain", "4111111111111111", []string{DetectCard}},
		{"amex", "3782 822463 10005", []string{DetectCard}},
		{"card bad luhn", "4111 1111 1111 1112", []string{}},
		{"iban", "DE89 3704 0044 0532 0130 00", []string{DetectIBAN}},
		{"iban then word", "pay DE89370400440532013000 and thanks", []string{DetectIBAN}},
		{"iban bad check", "DE88 3704 0044 0532 0130 00", []string{}},
		{"ssn", "123-45-6789", []string{DetectSSN}},
		{"ssn area 000", "000-45-6789", []string{}},
		{"ssn area 666", "666-45-6789", []string{}},
		{"sin grouped", "130 692 544", []string{DetectSIN}},
		{"sin bad luhn", "130 692 545", []string{}},
		{"sin unissued first digit", "046 454 286", []string{}},
		{"plain nine digits valid for both", "130692544", []string{DetectSIN, DetectSSN}},
		{"card followed by cvv", "4111 1111 1111 1111 123", []string{DetectCard}},
		{"ssn followed by phone", "123-45-6789 (555) 123-4567", []string{DetectPhone, DetectSSN}},
		{"two phones", "555-123-4567 555-987-6543", []string{DetectPhone}},
		{"parenthesized ssn", "(123-45-6789)", []string{DetectSSN}},
		{"parenthesized sin", "(130 692 544)", []string{DetectSIN}},
		{"unicode card spacing", "4111\u00a01111\u00a01111\u00a01111", []string{DetectCard}},
		{"unicode phone hyphen", "555\u2011123\u20114567", []string{DetectPhone}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := DetectValue(c.v)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("DetectValue(%q) = %v, want %v", c.v, got, c.want)
			}
		})
	}
	if got := ValueClass("+44(020)79460958"); got != ClassPersonal {
		t.Errorf("compact international phone value class = %q, want personal", got)
	}
	if got := ValueClass("+447911123456"); got != ClassPersonal {
		t.Errorf("fully compact international phone value class = %q, want personal", got)
	}
}

func TestDetectValueAfterRejectedNumericCandidate(t *testing.T) {
	cases := []struct {
		name, value, hit string
	}{
		{"year before card", "2026 4111 1111 1111 1111", DetectCard},
		{"newline before card", "2026\n4111 1111 1111 1111", DetectCard},
		{"zip before card", "90210 4111 1111 1111 1111", DetectCard},
		{"short number before ssn", "101 123456789", DetectSSN},
		{"short number before sin", "101 130692544", DetectSIN},
		{"group before sin", "100 130 692 544", DetectSIN},
		{"group before phone", "123 456 5551234567", DetectPhone},
		{"four six four card", "3622 720609 3210", DetectCard},
		{"nineteen digit grouped card", "4000 0000 0000 0000 006", DetectCard},
		{"phone with one and two digit groups", "+33 1 42 68 53 00", DetectPhone},
		{"phone with one digit group and dashes", "+81-3-1234-5678", DetectPhone},
		{"phone with trunk prefix", "+44 (0) 20 7946 0958", DetectPhone},
		{"phone with parenthesized area", "(020) 7946 0958", DetectPhone},
		{"phone with local two digit groups", "06 12 34 56 78", DetectPhone},
		{"international phone then year", "+44 20 7946 0958 2026", DetectPhone},
		{"international phone then zip", "+44 20 7946 0958 90210", DetectPhone},
		{"international phone then newline and zip", "+44 20 7946 0958\n90210", DetectPhone},
		{"short international phone then zip", "+81-3-1234-5678 10001", DetectPhone},
		{"international two digit groups then zip", "+33 1 42 68 53 00 90210", DetectPhone},
		{"reference token before iban", "ID00 DE89 3704 0044 0532 0130 00", DetectIBAN},
		{"reference token before iban on next line", "ID00\nDE89 3704 0044 0532 0130 00", DetectIBAN},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			hits, err := DetectValue(c.value)
			if err != nil {
				t.Fatal(err)
			}
			if !containsHit(hits, c.hit) {
				t.Fatalf("DetectValue(%q) = %v, missing %q", c.value, hits, c.hit)
			}
		})
	}
	for _, value := range []string{"123-45 6789", "130-692 544"} {
		hits, err := DetectValue(value)
		if err != nil {
			t.Fatal(err)
		}
		if containsHit(hits, DetectSSN) || containsHit(hits, DetectSIN) {
			t.Errorf("inconsistent grouping %q detected as SSN or SIN: %v", value, hits)
		}
	}
}

func containsHit(hits []string, want string) bool {
	for _, hit := range hits {
		if hit == want {
			return true
		}
	}
	return false
}

func TestDetectorErrorIsPersonal(t *testing.T) {
	for name, v := range map[string]string{
		"too long":     strings.Repeat("a", MaxDetectBytes+1),
		"invalid utf8": "abc\xff",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := DetectValue(v); err == nil {
				t.Fatal("want an error")
			}
			if got := ValueClass(v); got != ClassPersonal {
				t.Fatalf("ValueClass = %q, want personal", got)
			}
		})
	}
	if got := ValueClass("hello world"); got != ClassFill {
		t.Fatalf("clean value: got %q, want fill", got)
	}
}

func TestConsentControl(t *testing.T) {
	cases := []struct {
		label, container string
		want             bool
	}{
		{"Accept all cookies", "", true},
		{"Reject non-essential cookies", "", true},
		{"Allow cookies", "", true},
		{"Accept all", "onetrust-banner-sdk", true},
		{"Accept", "CybotCookiebotDialog", true},
		{"Reject all", "cookie-consent-bar", true},
		{"OK, got it", "gdpr cookie notice", true},
		{"OK, got it", "gdpr notice", false},
		{"Accept", "oauth-consent", false},
		{"Agree", "terms-consent", false},
		{"Allow", "cmp-checkout", false},
		{"Accept", "", false},
		{"Accept", "checkout-panel", false},
		{"Agree to the terms of sale", "cookie-banner", false},
		{"Accept and pay", "consent", false},
		{"Delete cookies", "", false},
		{"Cookies", "", false},
		{"", "cookie", false},
	}
	for _, c := range cases {
		if got := ConsentControl(c.label, c.container); got != c.want {
			t.Errorf("ConsentControl(%q, %q) = %v, want %v", c.label, c.container, got, c.want)
		}
	}
}

func TestFieldClass(t *testing.T) {
	cases := map[FieldCategory]Class{
		CategoryNone:            ClassFill,
		CategoryCredential:      ClassSignIn,
		CategoryPayment:         ClassPersonal,
		CategoryContact:         ClassPersonal,
		CategoryIdentity:        ClassPersonal,
		CategoryAddress:         ClassPersonal,
		FieldCategory("banana"): ClassCommit,
	}
	for cat, want := range cases {
		if got := FieldClass(cat); got != want {
			t.Errorf("FieldClass(%q) = %q, want %q", cat, got, want)
		}
	}
}

func TestUnresolved(t *testing.T) {
	cases := map[string]Class{
		"click":  ClassCommit,
		"key":    ClassCommit,
		"select": ClassCommit,
		"type":   ClassCommit,
		"other":  ClassCommit,
	}
	for kind, want := range cases {
		if got := Unresolved(kind); got != want {
			t.Errorf("Unresolved(%q) = %q, want %q", kind, got, want)
		}
	}
}

func TestStricter(t *testing.T) {
	cases := []struct{ a, b, want Class }{
		{ClassFill, ClassNavigate, ClassFill},
		{ClassNavigate, ClassFill, ClassFill},
		{ClassPersonal, ClassFill, ClassPersonal},
		{ClassUpload, ClassPersonal, ClassUpload},
		{ClassSignIn, ClassUpload, ClassSignIn},
		{ClassCommit, ClassSignIn, ClassCommit},
		{ClassFill, ClassFill, ClassFill},
		{Class("future"), ClassFill, Class("future")},
		{ClassNavigate, Class(""), Class("")},
	}
	for _, c := range cases {
		if got := Stricter(c.a, c.b); got != c.want {
			t.Errorf("Stricter(%q, %q) = %q, want %q", c.a, c.b, got, c.want)
		}
	}
	// Every advertised class is known and ordered.
	for _, c := range TargetClasses() {
		if !Known(c) {
			t.Errorf("advertised class %q is not known", c)
		}
	}
	if len(TargetClasses()) != len(strictness) {
		t.Errorf("TargetClasses lists %d classes, strictness has %d", len(TargetClasses()), len(strictness))
	}
	if got := Stricter(Class("future"), ClassCommit); Permitted(got, []Class{ClassCommit}) {
		t.Errorf("unknown class merged with commit must remain refused, got %q", got)
	}
}

func TestPermitted(t *testing.T) {
	allowed := []Class{ClassNavigate, ClassFill}
	cases := map[Class]bool{
		ClassNavigate:   true,
		ClassFill:       true,
		ClassPersonal:   false,
		ClassCommit:     false,
		Class("future"): false,
	}
	for c, want := range cases {
		if got := Permitted(c, allowed); got != want {
			t.Errorf("Permitted(%q) = %v, want %v", c, got, want)
		}
	}
	if Permitted(ClassFill, nil) {
		t.Error("an empty allow list permits nothing")
	}
	if Permitted(Class("future"), []Class{Class("future")}) {
		t.Error("an unknown class is never permitted, even when listed")
	}
}

func TestRefusalShape(t *testing.T) {
	d := Descriptor{
		Tag: "input", InputType: "email", Autocomplete: "email", Name: "email",
		ID: "e1", Placeholder: "you@example.com", Label: strings.Repeat("x", 500),
	}
	r := NewRefusal(ClassPersonal, &d, "abc123")
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["class"] != "personal" || m["fingerprint"] != "abc123" || m["rule_version"] != RuleVersion {
		t.Fatalf("refusal = %s", b)
	}
	desc, ok := m["descriptor"].(map[string]any)
	if !ok {
		t.Fatalf("descriptor missing: %s", b)
	}
	if desc["field_category"] != "contact" {
		t.Fatalf("field_category = %v", desc["field_category"])
	}
	if n := len([]rune(desc["label"].(string))); n != MaxDescriptorRunes {
		t.Fatalf("label not bounded: %d runes", n)
	}
	for _, k := range []string{"tag", "input_type", "autocomplete", "name", "id", "placeholder", "label", "field_category"} {
		if _, ok := desc[k]; !ok {
			t.Errorf("descriptor lacks %q", k)
		}
	}
	if _, ok := desc["value"]; ok {
		t.Error("descriptor must never carry a value")
	}
	// The caller's descriptor is not modified.
	if len(d.Label) != 500 || d.FieldCategory != "" {
		t.Error("NewRefusal changed the caller's descriptor")
	}
	// Without a descriptor the key is omitted.
	b, _ = json.Marshal(NewRefusal(ClassCommit, nil, "f"))
	if strings.Contains(string(b), "descriptor") {
		t.Fatalf("nil descriptor serialized: %s", b)
	}
}

func TestDescriptorClipRemovesControlsAndFormatCharacters(t *testing.T) {
	got := clip("\u202eA\x00B\n\u200d C")
	if got != "AB C" {
		t.Fatalf("clip = %q", got)
	}
}
