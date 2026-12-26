package cobrowseclass

import (
	"strings"
	"unicode"
)

// FieldCategory is what kind of personal information a field asks for.
type FieldCategory string

const (
	CategoryCredential FieldCategory = "credential"
	CategoryPayment    FieldCategory = "payment"
	CategoryContact    FieldCategory = "contact"
	CategoryIdentity   FieldCategory = "identity"
	CategoryAddress    FieldCategory = "address"
	CategoryNone       FieldCategory = "none"
)

// categoryRank orders categories, strictest first wins when several match.
var categoryRank = map[FieldCategory]int{
	CategoryNone:       0,
	CategoryAddress:    1,
	CategoryContact:    2,
	CategoryIdentity:   3,
	CategoryPayment:    4,
	CategoryCredential: 5,
}

func stricterCategory(a, b FieldCategory) FieldCategory {
	if categoryRank[b] > categoryRank[a] {
		return b
	}
	return a
}

// Descriptor is what the probe reports about a field. It carries attributes
// and the field's label text, never its value.
type Descriptor struct {
	Tag          string `json:"tag,omitempty"`
	Role         string `json:"role,omitempty"`
	InputType    string `json:"input_type,omitempty"`
	Autocomplete string `json:"autocomplete,omitempty"`
	Name         string `json:"name,omitempty"`
	ID           string `json:"id,omitempty"`
	Placeholder  string `json:"placeholder,omitempty"`
	Label        string `json:"label,omitempty"`
	// Search is the probe's own search signal (type=search, role=searchbox,
	// a search landmark or form).
	Search bool `json:"search,omitempty"`
	// FieldCategory is filled by Bounded from the other fields, so a refusal
	// always carries the category this node computed.
	FieldCategory FieldCategory `json:"field_category,omitempty"`
}

// Bounded returns a copy with every text field clipped and the category set.
func (d Descriptor) Bounded() Descriptor {
	out := Descriptor{
		Tag:          clip(d.Tag),
		Role:         clip(d.Role),
		InputType:    clip(d.InputType),
		Autocomplete: clip(d.Autocomplete),
		Name:         clip(d.Name),
		ID:           clip(d.ID),
		Placeholder:  clip(d.Placeholder),
		Label:        clip(d.Label),
		Search:       d.Search,
	}
	out.FieldCategory = Category(d)
	return out
}

// inputTypeCategory maps an input type that names its content.
var inputTypeCategory = map[string]FieldCategory{
	"password": CategoryCredential,
	"email":    CategoryContact,
	"tel":      CategoryContact,
}

// autofillCategory maps an autocomplete field token (HTML autofill detail
// tokens, after section-*, shipping or billing, and home, work, mobile, fax or
// pager for contact tokens).
var autofillCategory = map[string]FieldCategory{
	"username":         CategoryCredential,
	"current-password": CategoryCredential,
	"new-password":     CategoryCredential,
	"one-time-code":    CategoryCredential,

	"email": CategoryContact,
	"impp":  CategoryContact,

	"name":             CategoryIdentity,
	"honorific-prefix": CategoryIdentity,
	"given-name":       CategoryIdentity,
	"additional-name":  CategoryIdentity,
	"family-name":      CategoryIdentity,
	"honorific-suffix": CategoryIdentity,
	"nickname":         CategoryIdentity,
	"bday":             CategoryIdentity,
	"bday-day":         CategoryIdentity,
	"bday-month":       CategoryIdentity,
	"bday-year":        CategoryIdentity,
	"sex":              CategoryIdentity,

	"street-address": CategoryAddress,
	"address-line1":  CategoryAddress,
	"address-line2":  CategoryAddress,
	"address-line3":  CategoryAddress,
	"address-level1": CategoryAddress,
	"address-level2": CategoryAddress,
	"address-level3": CategoryAddress,
	"address-level4": CategoryAddress,
	"country":        CategoryAddress,
	"country-name":   CategoryAddress,
	"postal-code":    CategoryAddress,
}

// keywordCategory is the versioned keyword list matched against the name, id,
// placeholder and label. A keyword matches a single word or two or three
// adjacent words joined ("first_name" and "First name" both give "firstname").
// Bare "name", "code", "cc" and "state" are deliberately absent: each names
// ordinary fields too often.
var keywordCategory = map[string]FieldCategory{
	// credential
	"password": CategoryCredential, "passwd": CategoryCredential, "pwd": CategoryCredential,
	"passcode": CategoryCredential, "passphrase": CategoryCredential, "pin": CategoryCredential,
	"otp": CategoryCredential, "totp": CategoryCredential, "mfa": CategoryCredential,
	"2fa": CategoryCredential, "onetimecode": CategoryCredential, "verificationcode": CategoryCredential,
	"authcode": CategoryCredential, "username": CategoryCredential, "userid": CategoryCredential,
	"login": CategoryCredential,

	// payment
	"cardnumber": CategoryPayment, "creditcard": CategoryPayment, "debitcard": CategoryPayment,
	"ccnumber": CategoryPayment, "ccnum": CategoryPayment, "cvv": CategoryPayment,
	"cvv2": CategoryPayment, "cvc": CategoryPayment, "csc": CategoryPayment,
	"securitycode": CategoryPayment, "expiry": CategoryPayment, "expirydate": CategoryPayment,
	"expirationdate": CategoryPayment, "iban": CategoryPayment, "routingnumber": CategoryPayment,
	"accountnumber": CategoryPayment, "sortcode": CategoryPayment, "cardholder": CategoryPayment,

	// contact
	"email": CategoryContact, "phone": CategoryContact, "telephone": CategoryContact,
	"tel": CategoryContact, "mobile": CategoryContact, "cellphone": CategoryContact,
	"fax": CategoryContact,

	// identity
	"firstname": CategoryIdentity, "lastname": CategoryIdentity, "fullname": CategoryIdentity,
	"surname": CategoryIdentity, "givenname": CategoryIdentity, "familyname": CategoryIdentity,
	"middlename": CategoryIdentity, "maidenname": CategoryIdentity, "dob": CategoryIdentity,
	"birthdate": CategoryIdentity, "birthday": CategoryIdentity, "dateofbirth": CategoryIdentity,
	"ssn": CategoryIdentity, "socialsecurity": CategoryIdentity, "socialinsurance": CategoryIdentity,
	"passport": CategoryIdentity, "nationalid": CategoryIdentity, "taxid": CategoryIdentity,
	"driverslicense": CategoryIdentity, "driverlicense": CategoryIdentity,

	// address
	"address": CategoryAddress, "street": CategoryAddress, "streetaddress": CategoryAddress,
	"city": CategoryAddress, "zip": CategoryAddress, "zipcode": CategoryAddress,
	"postcode": CategoryAddress, "postalcode": CategoryAddress, "postal": CategoryAddress,
	"apartment": CategoryAddress,
}

// Category computes the field category of a descriptor: the strictest of what
// the input type, the autocomplete tokens and the keywords say. A search
// control is none unless it is a password input or has a credential or payment
// autocomplete token; typing into it can still be personal through DetectValue.
func Category(d Descriptor) FieldCategory {
	ty := strings.ToLower(strings.TrimSpace(d.InputType))
	if ty == "password" {
		return CategoryCredential
	}
	ac := autofillFieldCategory(d.Autocomplete)
	if d.Search || ty == "search" || strings.EqualFold(strings.TrimSpace(d.Role), "searchbox") {
		if ac == CategoryCredential || ac == CategoryPayment {
			return ac
		}
		return CategoryNone
	}
	switch ty {
	case "hidden", "button", "submit", "reset", "checkbox", "radio", "file", "image", "range", "color":
		return CategoryNone
	}
	cat := CategoryNone
	if c, ok := inputTypeCategory[ty]; ok {
		cat = stricterCategory(cat, c)
	}
	cat = stricterCategory(cat, ac)
	for _, s := range []string{d.Name, d.ID, d.Placeholder, d.Label} {
		cat = stricterCategory(cat, keywordFieldCategory(s))
	}
	return cat
}

func autofillFieldCategory(ac string) FieldCategory {
	toks := strings.Fields(strings.ToLower(ac))
	cat := CategoryNone
	for _, t := range toks {
		if t == "webauthn" {
			return CategoryCredential
		}
	}
	i := 0
	if i < len(toks) && strings.HasPrefix(toks[i], "section-") && len(toks[i]) > len("section-") {
		i++
	}
	if i < len(toks) && (toks[i] == "shipping" || toks[i] == "billing") {
		i++
	}
	if i < len(toks) {
		switch toks[i] {
		case "home", "work", "mobile", "fax", "pager":
			// A contact hint precedes a contact token.
			if i+1 < len(toks) {
				i++
			}
		}
	}
	if len(toks)-i != 1 {
		return cat
	}
	f := toks[i]
	if c, ok := autofillCategory[f]; ok {
		return c
	}
	switch {
	case strings.HasPrefix(f, "cc-") && len(f) > 3:
		return CategoryPayment
	case f == "tel" || strings.HasPrefix(f, "tel-"):
		return CategoryContact
	}
	return cat
}

// words splits camelCase, then lowercases and splits on anything that is not a
// letter or digit.
func words(s string) []string {
	var b strings.Builder
	runes := []rune(s)
	for i, r := range runes {
		if i > 0 && unicode.IsUpper(r) && (unicode.IsLower(runes[i-1]) || unicode.IsDigit(runes[i-1]) ||
			(unicode.IsUpper(runes[i-1]) && i+1 < len(runes) && unicode.IsLower(runes[i+1]))) {
			b.WriteByte(' ')
		}
		b.WriteRune(r)
	}
	return strings.FieldsFunc(strings.ToLower(b.String()), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func keywordFieldCategory(s string) FieldCategory {
	w := words(s)
	cat := CategoryNone
	for i := range w {
		joined := ""
		for j := i; j < len(w) && j < i+3; j++ {
			joined += w[j]
			if c, ok := keywordCategory[joined]; ok {
				cat = stricterCategory(cat, c)
			}
		}
	}
	return cat
}
