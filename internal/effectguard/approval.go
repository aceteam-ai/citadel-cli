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
	var names siblingNames
	i := 0
	for _, pair := range strings.Split(raw, "&") {
		if pair == "" {
			continue
		}
		name, value, named := strings.Cut(pair, "=")
		n, nerr := url.QueryUnescape(name)
		v, verr := url.QueryUnescape(value)
		if !named {
			v = n
		}
		// Every pair is judged, also past the display limit.
		if namesCredential(v) {
			names.add(i, i+1)
		}
		i++
		if len(out) == limit {
			continue
		}
		switch {
		case !named || nerr != nil:
			// Nothing names this value, so it is hidden whole.
			out = append(out, ApprovalField{Masked: true})
		case verr != nil:
			out = append(out, field(n, "").masked())
		default:
			out = append(out, field(n, v))
		}
	}
	names.maskOthers(out, 0)
	return out, i > len(out)
}

// siblingNames remembers which value of one pair list, object or array is
// itself the name of a credential ("name=password&value=..."). The other
// values beside it are then hidden, because one of them is the credential.
type siblingNames struct {
	count    int
	from, to int // the output range of the last such value
}

func (n *siblingNames) add(from, to int) { n.count, n.from, n.to = n.count+1, from, to }

// maskOthers hides out[start:] except the one value that named a credential.
// With two or more, each is beside another, so all are hidden.
func (n *siblingNames) maskOthers(out []ApprovalField, start int) {
	if n.count == 0 {
		return
	}
	for i := start; i < len(out); i++ {
		if n.count > 1 || i < n.from || i >= n.to {
			out[i] = out[i].masked()
		}
	}
}

func (f ApprovalField) masked() ApprovalField {
	return ApprovalField{Name: f.Name, Masked: true, File: f.File}
}

// maskPath hides each path segment that carries a credential shape, looks like
// an opaque token, or follows a segment that names a credential.
func maskPath(p string) string {
	segments := strings.Split(p, "/")
	afterName := false
	for i, seg := range segments {
		plain, err := url.PathUnescape(seg)
		if err != nil {
			plain = seg
		}
		if seg != "" && (afterName || credentialValue(seg) || opaqueToken(plain)) {
			segments[i] = "[masked]"
		}
		afterName = credentialWord(plain)
	}
	return strings.Join(segments, "/")
}

var (
	tokenChars = regexp.MustCompile(`^[A-Za-z0-9_-]{20,}=*$`)
	tokenRun   = regexp.MustCompile(`[A-Za-z0-9]{8,}`)
)

// opaqueToken reports a long segment that mixes letters and digits the way a
// generated token does and a readable slug does not.
func opaqueToken(seg string) bool {
	if !tokenChars.MatchString(seg) || !strings.ContainsAny(seg, "0123456789") {
		return false
	}
	if strings.ToLower(seg) != seg && strings.ToUpper(seg) != seg {
		return true
	}
	for _, run := range tokenRun.FindAllString(seg, -1) {
		if strings.ContainsAny(run, "0123456789") && strings.IndexFunc(run, unicode.IsLetter) >= 0 {
			return true
		}
	}
	return false
}

func jsonFields(body []byte) ([]ApprovalField, bool, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var out []ApprovalField
	more := false
	add := func(name, value string, masked bool) {
		if len(out) == MaxApprovalFields {
			more = true
			return
		}
		f := field(name, value)
		if masked {
			f = f.masked()
		}
		out = append(out, f)
	}
	// walk shows one value. names reports that the value only names a
	// credential, so the values beside it must be hidden.
	var walk func(prefix string, depth int, masked bool) (names, ok bool)
	walk = func(prefix string, depth int, masked bool) (bool, bool) {
		tok, err := dec.Token()
		if err != nil {
			return false, false
		}
		switch t := tok.(type) {
		case json.Delim:
			if depth >= maxApprovalJSONDepth {
				// Too deep to show: name it, hide its contents.
				add(prefix, "", true)
				return false, skipJSON(dec, t)
			}
			start, n := len(out), 0
			var names siblingNames
			for ; dec.More(); n++ {
				name, childMasked := prefix+"["+strconv.Itoa(n)+"]", masked
				if t == '{' {
					kt, err := dec.Token()
					key, ok := kt.(string)
					if err != nil || !ok {
						return false, false
					}
					name, childMasked = key, masked || credentialName(key)
					if prefix != "" {
						name = prefix + "." + key
					}
				}
				from := len(out)
				childNames, ok := walk(name, depth+1, childMasked)
				if !ok {
					return false, false
				}
				if childNames {
					names.add(from, len(out))
				}
			}
			names.maskOthers(out, start)
			_, err := dec.Token()
			// {"field":{"name":"password"},"value":...} and parallel lists of
			// names and values name a credential one level up.
			return names.count > 0 && (n == 1 || t == '['), err == nil
		case string:
			add(prefix, t, masked)
			return namesCredential(t), true
		case json.Number:
			add(prefix, t.String(), masked)
		case bool:
			add(prefix, strconv.FormatBool(t), masked)
		case nil:
			add(prefix, "null", masked)
		}
		return false, true
	}
	if !bytes.HasPrefix(bytes.TrimLeft(body, " \t\r\n"), []byte("{")) {
		return nil, false, false
	}
	if _, ok := walk("", 0, false); !ok {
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
	var names siblingNames
	for i := 0; ; i++ {
		part, err := r.NextPart()
		if err == io.EOF {
			names.maskOthers(out, 0)
			return out, i > len(out), true
		}
		if err != nil {
			return nil, false, false
		}
		var f ApprovalField
		if name := part.FormName(); part.FileName() != "" {
			f = ApprovalField{Name: field(name, "").Name, File: true}
		} else {
			value, err := io.ReadAll(part) // whole, so masking sees all of it; the body is bounded
			if err != nil {
				return nil, false, false
			}
			if namesCredential(string(value)) {
				names.add(i, i+1)
			}
			if f = field(name, string(value)); name == "" {
				f = f.masked() // nothing names this value
			}
		}
		_ = part.Close()
		if len(out) < MaxApprovalFields {
			out = append(out, f)
		}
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
	"pw": {}, "pan": {},
}

// credentialParts mask a name when one of its words contains them, which
// covers short words joined to others ("userpin", "smscode"). They come on top
// of redact.IsSensitiveName, which has the longer ones.
var credentialParts = []string{"pw", "pin", "otp", "cvv", "cvc", "csc", "ssn", "mfa", "code", "card", "iban", "cookie"}

// notPIN removes the common words that contain "pin" but are not one, so an
// address form stays readable.
var notPIN = strings.NewReplacer("pping", "", "philippin", "", "opinion", "")

// credentialFragments mask a name that contains them anywhere, which covers
// names written without separators ("accesstoken", "userpassword").
var credentialFragments = []string{"password", "passwd", "passcode", "secret", "token", "apikey", "csrf", "xsrf", "credential", "cardnumber", "ccnumber", "creditcard", "securitycode", "passphrase", "sessionid", "jwt", "saml", "oauth"}

// credentialName reports whether a field name probably marks a credential. It
// is deliberately broad: a wrongly hidden value is the safe mistake.
func credentialName(name string) bool {
	name = cleanText(name)
	if credentialWord(name) || redact.IsSensitiveName(name) {
		return true
	}
	for _, w := range nameWords(name) {
		w = notPIN.Replace(w)
		for _, part := range credentialParts {
			if strings.Contains(w, part) {
				return true
			}
		}
	}
	return false
}

// credentialWord is the narrower rule, for text that is not a field name: a
// whole credential word, or one of the long fragments.
func credentialWord(text string) bool {
	text = cleanText(text)
	letters := strings.ToLower(strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) {
			return r
		}
		return -1
	}, text))
	for _, frag := range credentialFragments {
		if strings.Contains(letters, frag) {
			return true
		}
	}
	for _, w := range nameWords(text) {
		if _, ok := credentialWords[w]; ok {
			return true
		}
	}
	return false
}

// namesCredential reports whether a value is itself the name of a credential,
// as in {"name":"password","value":"..."}. An address or URL is not a name.
func namesCredential(v string) bool {
	v = strings.TrimSpace(cleanText(v))
	if v == "" || len(v) > MaxApprovalValueBytes || strings.Contains(v, "@") || strings.Contains(v, "://") {
		return false
	}
	if strings.IndexFunc(v, unicode.IsSpace) >= 0 {
		return credentialWord(v) // a label or a sentence
	}
	return credentialName(v)
}

// nameWords splits a field name on punctuation, digits and case changes
// ("cardNumber" is "card" and "number", "otp1" is "otp"). An upper-case run
// before lower case is ambiguous, so it is split both ways: "PINCode" gives
// "pin" and "code", and "PINnumber" gives "pin" and "number".
func nameWords(name string) []string {
	return append(splitWords(name, false), splitWords(name, true)...)
}

func splitWords(name string, wholeRun bool) []string {
	var words []string
	rs := []rune(name)
	start := 0
	flush := func(end int) {
		if end > start {
			words = append(words, strings.ToLower(string(rs[start:end])))
		}
		start = end
	}
	for i, r := range rs {
		if !unicode.IsLetter(r) {
			flush(i)
			start = i + 1
			continue
		}
		if i == start {
			continue
		}
		prevUpper := unicode.IsUpper(rs[i-1])
		switch {
		case unicode.IsUpper(r) && !prevUpper:
			flush(i)
		case !unicode.IsUpper(r) && prevUpper && i-1 > start:
			if wholeRun {
				flush(i)
			} else {
				flush(i - 1)
			}
		}
	}
	flush(len(rs))
	return words
}

var jwtValue = regexp.MustCompile(`^[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}$`)

// namedPart finds the names inside a value that itself holds name=value or
// name: value pairs (a nested URL, form or JSON text).
var namedPart = regexp.MustCompile(`([\pL\pN_.\[\]-]+)["'\\]*\s*[=:]`)

var encodedPair = regexp.MustCompile(`(?i)%(?:25)*(?:22|3a|3d|5b|7b)`)

var textWord = regexp.MustCompile(`[\pL\pN_-]+`)

// credentialText reports structured text (pairs, JSON or a list) that names a
// credential anywhere, as a key or as a value, so its partner may be in there.
func credentialText(v string) bool {
	if !strings.HasPrefix(v, "[") && !strings.HasPrefix(v, "{") && !namedPart.MatchString(v) {
		return false
	}
	if strings.Contains(v, `\u`) {
		return true // an escaped name cannot be judged
	}
	for _, w := range textWord.FindAllString(v, -1) {
		if credentialName(w) {
			return true
		}
	}
	return false
}

var digitGroups = regexp.MustCompile(`[0-9]+(?:[ -][0-9]+)*`)

// cardNumber reports a payment card number: 13 to 19 digits, alone or in
// groups, with a valid Luhn check digit.
func cardNumber(v string) bool {
	for _, run := range digitGroups.FindAllString(v, -1) {
		groups := strings.FieldsFunc(run, func(r rune) bool { return r == ' ' || r == '-' })
		for i := range groups {
			digits := ""
			for _, g := range groups[i:] {
				if digits += g; len(digits) > 19 {
					break
				}
				if len(digits) >= 13 && luhn(digits) {
					return true
				}
			}
		}
	}
	return false
}

func luhn(digits string) bool {
	sum := 0
	for i := range digits {
		d := int(digits[len(digits)-1-i] - '0')
		if i%2 == 1 {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return sum%10 == 0
}

// credentialValue masks values that carry their own credential shape, or that
// hold structured text naming a credential, whatever the field is called. A
// value still encoded after several passes is hidden.
func credentialValue(v string) bool {
	for i := 0; i < 4; i++ {
		v = strings.TrimSpace(cleanText(v))
		lower := strings.ToLower(v)
		if jwtValue.MatchString(v) || strings.HasPrefix(lower, "bearer ") || strings.HasPrefix(lower, "basic ") ||
			redact.Text(v) != v || credentialText(v) || cardNumber(v) {
			return true
		}
		next, err := url.PathUnescape(v)
		if err != nil {
			// A stray "%" stops the decoding: hide pairs that are still encoded.
			return encodedPair.MatchString(v)
		}
		if next == v {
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
