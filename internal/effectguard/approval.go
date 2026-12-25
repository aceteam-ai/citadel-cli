package effectguard

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aceteam-ai/citadel-cli/internal/redact"
)

// Approval is the viewer-only presentation of one held request (D6): the
// destination origin, the path, the query and the body fields, with credential
// values masked and every part bounded. It is built once from the paused
// request, kept in memory only while the request is held, and dropped when the
// request is decided, expires or the watcher stops. It is never part of status,
// an audit line, a log or a retained job record; Summary remains the only
// rendering those see.
type Approval struct {
	EffectID        string          `json:"effect_id"`
	Method          string          `json:"method"`
	Origin          string          `json:"origin"`
	Path            string          `json:"path"`
	PathTruncated   bool            `json:"path_truncated,omitempty"`
	Query           []ApprovalField `json:"query,omitempty"`
	QueryTruncated  bool            `json:"query_truncated,omitempty"`
	ResourceType    string          `json:"resource_type"`
	TopLevel        bool            `json:"top_level,omitempty"`
	BodyFormat      string          `json:"body_format"`
	BodyBytes       int             `json:"body_bytes"`
	Fields          []ApprovalField `json:"fields,omitempty"`
	FieldsTruncated bool            `json:"fields_truncated,omitempty"`
	ExpiresAt       time.Time       `json:"expires_at"`
}

// ApprovalField is one query parameter or body field. A masked field carries
// its name only. A file part carries its name only.
type ApprovalField struct {
	Name      string `json:"name"`
	Value     string `json:"value,omitempty"`
	Masked    bool   `json:"masked,omitempty"`
	File      bool   `json:"file,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

// Body formats an Approval reports.
const (
	BodyNone      = "none"       // no body
	BodyForm      = "form"       // application/x-www-form-urlencoded
	BodyJSON      = "json"       // a JSON object, flattened
	BodyMultipart = "multipart"  // multipart/form-data
	BodyUnparsed  = "unparsed"   // another content type: size only
	BodyTooLarge  = "too_large"  // over MaxApprovalBodyBytes: size only
	BodyMalformed = "malformed"  // declared type that did not parse: size only
	BodyHidden    = "unreadable" // the browser withheld the body
)

// Bounds on an Approval. They keep one presentation under a few kilobytes so
// a hostile page cannot flood the viewer, and they cap the parsing work.
const (
	MaxApprovalPathBytes  = 512
	MaxApprovalFields     = 32
	MaxApprovalQuery      = 16
	MaxApprovalNameBytes  = 64
	MaxApprovalValueBytes = 128
	MaxApprovalBodyBytes  = 64 << 10
	maxApprovalJSONDepth  = 4
)

// BuildApproval presents a request for a human decision. body is the request
// body as the browser reported it; it is read here and not kept.
func BuildApproval(f RequestFacts, body []byte) Approval {
	s := Summarize(f)
	a := Approval{Method: s.Method, Origin: s.Origin, ResourceType: s.ResourceType, TopLevel: f.TopLevel && f.TopLevelKnown, BodyFormat: BodyNone, BodyBytes: len(body)}
	if u, err := url.Parse(f.URL); err == nil && s.Origin != "" {
		a.Path, a.PathTruncated = clip(maskPath(u.EscapedPath()), MaxApprovalPathBytes)
		if a.Path == "" {
			a.Path = "/"
		}
		a.Query, a.QueryTruncated = pairFields(u.RawQuery, MaxApprovalQuery)
	}
	switch {
	case len(body) == 0 && f.HasBody:
		a.BodyFormat = BodyHidden
	case len(body) == 0:
	case len(body) > MaxApprovalBodyBytes:
		a.BodyFormat = BodyTooLarge
	default:
		a.BodyFormat, a.Fields, a.FieldsTruncated = bodyFields(f.ContentType, body)
	}
	return a
}

func bodyFields(contentType string, body []byte) (string, []ApprovalField, bool) {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return BodyUnparsed, nil, false
	}
	switch {
	case mediaType == "application/x-www-form-urlencoded":
		if !utf8.Valid(body) {
			return BodyMalformed, nil, false
		}
		fields, more := pairFields(string(body), MaxApprovalFields)
		return BodyForm, fields, more
	case mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"):
		fields, more, ok := jsonFields(body)
		if !ok {
			return BodyMalformed, nil, false
		}
		return BodyJSON, fields, more
	case mediaType == "multipart/form-data":
		fields, more, ok := multipartFields(params["boundary"], body)
		if !ok {
			return BodyMalformed, nil, false
		}
		return BodyMultipart, fields, more
	}
	return BodyUnparsed, nil, false
}

// pairFields reads name=value pairs in their sent order.
func pairFields(raw string, limit int) ([]ApprovalField, bool) {
	var out []ApprovalField
	for _, pair := range strings.Split(raw, "&") {
		if pair == "" {
			continue
		}
		if len(out) == limit {
			return out, true
		}
		name, value, named := strings.Cut(pair, "=")
		n, nerr := url.QueryUnescape(name)
		v, verr := url.QueryUnescape(value)
		switch {
		case !named || nerr != nil:
			// Nothing names this value, so it is hidden whole.
			out = append(out, ApprovalField{Masked: true})
		case verr != nil:
			f := field(n, "")
			out = append(out, ApprovalField{Name: f.Name, Masked: true})
		default:
			out = append(out, field(n, v))
		}
	}
	return out, false
}

// maskPath hides each path segment that carries a credential shape or a
// credential-named path parameter.
func maskPath(p string) string {
	segments := strings.Split(p, "/")
	for i, seg := range segments {
		if credentialValue(seg) {
			segments[i] = "[masked]"
		}
	}
	return strings.Join(segments, "/")
}

func jsonFields(body []byte) ([]ApprovalField, bool, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var out []ApprovalField
	more := false
	var walk func(prefix string, depth int, masked bool) bool
	add := func(name, value string, masked bool) {
		if len(out) == MaxApprovalFields {
			more = true
			return
		}
		f := field(name, value)
		if masked && !f.Masked {
			f = ApprovalField{Name: f.Name, Masked: true}
		}
		out = append(out, f)
	}
	walk = func(prefix string, depth int, masked bool) bool {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		switch t := tok.(type) {
		case json.Delim:
			if depth >= maxApprovalJSONDepth {
				// Too deep to show: name it, hide its contents.
				add(prefix, "", true)
				return skipJSON(dec, t)
			}
			switch t {
			case '{':
				for dec.More() {
					kt, err := dec.Token()
					key, ok := kt.(string)
					if err != nil || !ok {
						return false
					}
					name := key
					if prefix != "" {
						name = prefix + "." + key
					}
					if !walk(name, depth+1, masked || credentialName(key)) {
						return false
					}
				}
			case '[':
				for i := 0; dec.More(); i++ {
					if !walk(prefix+"["+strconv.Itoa(i)+"]", depth+1, masked) {
						return false
					}
				}
			default:
				return false
			}
			end, err := dec.Token()
			return err == nil && (end == json.Delim('}') || end == json.Delim(']'))
		case string:
			add(prefix, t, masked)
		case json.Number:
			add(prefix, t.String(), masked)
		case bool:
			add(prefix, strconv.FormatBool(t), masked)
		case nil:
			add(prefix, "null", masked)
		}
		return true
	}
	first, err := dec.Token()
	if err != nil || first != json.Delim('{') {
		return nil, false, false
	}
	for dec.More() {
		kt, err := dec.Token()
		key, ok := kt.(string)
		if err != nil || !ok || !walk(key, 1, credentialName(key)) {
			return nil, false, false
		}
	}
	if end, err := dec.Token(); err != nil || end != json.Delim('}') {
		return nil, false, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false, false
	}
	return out, more, true
}

func skipJSON(dec *json.Decoder, open json.Delim) bool {
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		if d, ok := tok.(json.Delim); ok {
			if d == '{' || d == '[' {
				depth++
			} else {
				depth--
			}
		}
	}
	return open == '{' || open == '['
}

func multipartFields(boundary string, body []byte) ([]ApprovalField, bool, bool) {
	if boundary == "" {
		return nil, false, false
	}
	r := multipart.NewReader(bytes.NewReader(body), boundary)
	var out []ApprovalField
	for {
		part, err := r.NextPart()
		if err == io.EOF {
			return out, false, true
		}
		if err != nil {
			return nil, false, false
		}
		if len(out) == MaxApprovalFields {
			_ = part.Close()
			return out, true, true
		}
		name := part.FormName()
		if part.FileName() != "" {
			out = append(out, ApprovalField{Name: field(name, "").Name, File: true})
			_ = part.Close()
			continue
		}
		value, err := io.ReadAll(part) // whole, so masking sees all of it; the body is bounded
		_ = part.Close()
		if err != nil {
			return nil, false, false
		}
		out = append(out, field(name, string(value)))
	}
}

// field bounds one name and value and masks the value of a credential.
func field(name, value string) ApprovalField {
	name = cleanText(name) // before judging it: hidden characters must not split a word
	if credentialValue(name) {
		return ApprovalField{Masked: true}
	}
	n, _ := clip(name, MaxApprovalNameBytes)
	if credentialName(name) || credentialValue(value) {
		return ApprovalField{Name: n, Masked: true}
	}
	v, more := clip(cleanText(value), MaxApprovalValueBytes)
	return ApprovalField{Name: n, Value: v, Truncated: more}
}

// credentialWords mask a field whose name contains one of them as a word.
var credentialWords = map[string]struct{}{
	"pass": {}, "passwd": {}, "password": {}, "passcode": {}, "passphrase": {}, "pwd": {},
	"secret": {}, "token": {}, "otp": {}, "totp": {}, "mfa": {}, "pin": {},
	"cvv": {}, "cvc": {}, "csc": {}, "ssn": {}, "auth": {}, "authorization": {},
	"key": {}, "apikey": {}, "session": {}, "sessionid": {}, "sid": {}, "cookie": {},
	"csrf": {}, "xsrf": {}, "nonce": {}, "credential": {}, "credentials": {},
	"signature": {}, "sig": {}, "card": {}, "cardnumber": {}, "ccnum": {},
	"iban": {}, "code": {}, "jwt": {}, "bearer": {},
}

// credentialFragments mask a name that contains them anywhere, which covers
// names written without separators ("accesstoken", "userpassword").
var credentialFragments = []string{"password", "passwd", "passcode", "secret", "token", "apikey", "csrf", "xsrf", "credential", "cardnumber", "ccnumber", "creditcard", "securitycode", "passphrase", "sessionid", "jwt", "saml", "oauth"}

func credentialName(name string) bool {
	name = cleanText(name)
	words := nameWords(name)
	lower := strings.Join(words, "")
	for _, frag := range credentialFragments {
		if strings.Contains(lower, frag) {
			return true
		}
	}
	for _, w := range words {
		if _, ok := credentialWords[w]; ok {
			return true
		}
	}
	return false
}

// nameWords splits a field name on punctuation and lower-to-upper case
// changes ("cardNumber" is "card" and "number"). Digits separate words, so
// "otp1" and "cvv2" are still "otp" and "cvv".
func nameWords(name string) []string {
	var words []string
	var cur []rune
	var prev rune
	flush := func() {
		if len(cur) > 0 {
			words = append(words, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	for _, r := range name {
		switch {
		case !unicode.IsLetter(r):
			flush()
		case unicode.IsUpper(r) && unicode.IsLower(prev):
			flush()
			cur = append(cur, r)
		default:
			cur = append(cur, r)
		}
		prev = r
	}
	flush()
	return words
}

var jwtValue = regexp.MustCompile(`^[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}$`)

// namedPart finds the names inside a value that itself holds name=value or
// name: value pairs (a nested URL, form or JSON text).
var namedPart = regexp.MustCompile(`([\pL\pN_.\[\]-]+)["'\\]*\s*[=:]`)

// credentialValue masks values that carry their own credential shape, or that
// hold a credential-named pair, whatever the field is called. A value still
// encoded after several passes is hidden.
func credentialValue(v string) bool {
	for i := 0; i < 4; i++ {
		v = strings.TrimSpace(cleanText(v))
		lower := strings.ToLower(v)
		if jwtValue.MatchString(v) || strings.HasPrefix(lower, "bearer ") || strings.HasPrefix(lower, "basic ") || redact.Text(v) != v {
			return true
		}
		for _, m := range namedPart.FindAllStringSubmatch(v, -1) {
			if credentialName(m[1]) {
				return true
			}
		}
		next, err := url.PathUnescape(v)
		if err != nil || next == v {
			return false
		}
		v = next
	}
	return true
}

// cleanText drops invalid UTF-8 and control and format characters, so page
// text cannot reorder or hide what the viewer renders.
func cleanText(s string) string {
	s = strings.ToValidUTF8(s, "")
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}

// clip cuts s to at most n bytes on a rune boundary.
func clip(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}
