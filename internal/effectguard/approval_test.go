package effectguard

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/url"
	"strings"
	"testing"
	"time"
)

const sentinel = "S3NT1NEL-value"

func postFacts(rawURL, contentType string) RequestFacts {
	return RequestFacts{Method: "POST", URL: rawURL, ResourceType: "Document", HasBody: true, TopLevel: true, TopLevelKnown: true, ContentType: contentType}
}

func fieldMap(fs []ApprovalField) map[string]ApprovalField {
	m := make(map[string]ApprovalField, len(fs))
	for _, f := range fs {
		m[f.Name] = f
	}
	return m
}

func TestApprovalFormShowsPathQueryAndMasksCredentials(t *testing.T) {
	body := "first_name=Ada&amount=10000&password=" + sentinel + "&accessToken=" + sentinel + "&card-number=" + sentinel + "&note=a%20b"
	a := BuildApproval(postFacts("https://Forms.Example.gov/apply/step2?lang=en&session_id="+sentinel, "application/x-www-form-urlencoded; charset=UTF-8"), []byte(body))
	if a.Origin != "https://forms.example.gov" || a.Path != "/apply/step2" || a.Method != "POST" || !a.TopLevel {
		t.Fatalf("destination = %+v", a)
	}
	q := fieldMap(a.Query)
	if q["lang"].Value != "en" || !q["session_id"].Masked || q["session_id"].Value != "" {
		t.Fatalf("query = %+v", a.Query)
	}
	if a.BodyFormat != BodyForm || a.BodyBytes != len(body) {
		t.Fatalf("body = %s %d", a.BodyFormat, a.BodyBytes)
	}
	f := fieldMap(a.Fields)
	if f["first_name"].Value != "Ada" || f["amount"].Value != "10000" || f["note"].Value != "a b" {
		t.Fatalf("fields = %+v", a.Fields)
	}
	for _, name := range []string{"password", "accessToken", "card-number"} {
		if !f[name].Masked || f[name].Value != "" {
			t.Fatalf("%s not masked: %+v", name, f[name])
		}
	}
	if got := a.Fields[0].Name; got != "first_name" {
		t.Fatalf("field order lost: %v", a.Fields)
	}
	b, _ := json.Marshal(a)
	if strings.Contains(string(b), sentinel) {
		t.Fatalf("credential value reached the presentation: %s", b)
	}
}

func TestApprovalJSONFlattensAndMasksNested(t *testing.T) {
	body := `{"recipient":"Bob","amount":12.5,"ok":true,"none":null,"auth":{"user":"x","pin":"` + sentinel + `"},"items":[{"sku":"A1"}],"jwt_like":"eyJhbGciOiJI.eyJzdWIiOiIx.c2lnbmF0dXJl","a":{"b":{"c":{"d":{"e":"` + sentinel + `"}}}}}`
	a := BuildApproval(postFacts("https://example.com/pay", "application/json"), []byte(body))
	if a.BodyFormat != BodyJSON {
		t.Fatalf("format = %s", a.BodyFormat)
	}
	f := fieldMap(a.Fields)
	if f["recipient"].Value != "Bob" || f["amount"].Value != "12.5" || f["ok"].Value != "true" || f["none"].Value != "null" || f["items[0].sku"].Value != "A1" {
		t.Fatalf("fields = %+v", a.Fields)
	}
	if !f["auth.user"].Masked || !f["auth.pin"].Masked || !f["jwt_like"].Masked {
		t.Fatalf("credentials not masked: %+v", a.Fields)
	}
	if !f["a.b.c.d"].Masked {
		t.Fatalf("too-deep value shown: %+v", a.Fields)
	}
	b, _ := json.Marshal(a)
	if strings.Contains(string(b), sentinel) || strings.Contains(string(b), "c2lnbmF0dXJl") {
		t.Fatalf("hidden value reached the presentation: %s", b)
	}
}

func TestApprovalMultipartNamesFilesWithoutContents(t *testing.T) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("title", "Report")
	_ = mw.WriteField("otp", sentinel)
	fw, _ := mw.CreateFormFile("upload", "secret-name.pdf")
	_, _ = fw.Write([]byte(sentinel))
	_ = mw.Close()
	a := BuildApproval(postFacts("https://example.com/upload", mw.FormDataContentType()), buf.Bytes())
	f := fieldMap(a.Fields)
	if a.BodyFormat != BodyMultipart || f["title"].Value != "Report" || !f["otp"].Masked || !f["upload"].File || f["upload"].Value != "" {
		t.Fatalf("multipart = %s %+v", a.BodyFormat, a.Fields)
	}
	b, _ := json.Marshal(a)
	if strings.Contains(string(b), sentinel) || strings.Contains(string(b), "secret-name") {
		t.Fatalf("file or credential reached the presentation: %s", b)
	}
}

func TestApprovalMalformedAndUnparsedBodiesShowSizeOnly(t *testing.T) {
	cases := []struct {
		ct, body, want string
	}{
		{"application/json", `{"a":` + sentinel, BodyMalformed},
		{"application/json", `["` + sentinel + `"]`, BodyMalformed},
		{"application/json", `{"a":1} {"b":"` + sentinel + `"}`, BodyMalformed},
		{"multipart/form-data", sentinel, BodyMalformed},
		{"multipart/form-data; boundary=x", sentinel, BodyMalformed},
		{"application/x-www-form-urlencoded", "a=\xff" + sentinel, BodyMalformed},
		{"text/plain", sentinel, BodyUnparsed},
		{"", sentinel, BodyUnparsed},
		{"application/json", strings.Repeat(" ", MaxApprovalBodyBytes) + `{"a":"` + sentinel + `"}`, BodyTooLarge},
	}
	for _, c := range cases {
		a := BuildApproval(postFacts("https://example.com/x", c.ct), []byte(c.body))
		if a.BodyFormat != c.want || len(a.Fields) != 0 || a.BodyBytes != len(c.body) {
			t.Fatalf("%q: format=%s fields=%v", c.ct, a.BodyFormat, a.Fields)
		}
	}
	if a := BuildApproval(postFacts("https://example.com/x", "application/json"), nil); a.BodyFormat != BodyHidden {
		t.Fatalf("withheld body = %s", a.BodyFormat)
	}
	get := RequestFacts{Method: "GET", URL: "https://example.com/", ResourceType: "Document", TopLevelKnown: true}
	if a := BuildApproval(get, nil); a.BodyFormat != BodyNone || a.Path != "/" {
		t.Fatalf("no body = %+v", a)
	}
}

func TestApprovalBoundsPathQueryFieldsAndValues(t *testing.T) {
	long := strings.Repeat("é", MaxApprovalPathBytes)
	var q, body []string
	for i := 0; i < MaxApprovalFields+5; i++ {
		q = append(q, "q"+strings.Repeat("x", i)+"=1")
		body = append(body, strings.Repeat("n", MaxApprovalNameBytes*2)+"="+strings.Repeat("v", MaxApprovalValueBytes*2))
	}
	a := BuildApproval(postFacts("https://example.com/"+long+"?"+strings.Join(q, "&"), "application/x-www-form-urlencoded"), []byte(strings.Join(body, "&")))
	if len(a.Path) > MaxApprovalPathBytes || !a.PathTruncated {
		t.Fatalf("path %d bytes, truncated=%v", len(a.Path), a.PathTruncated)
	}
	if len(a.Query) != MaxApprovalQuery || !a.QueryTruncated {
		t.Fatalf("query %d, truncated=%v", len(a.Query), a.QueryTruncated)
	}
	if len(a.Fields) != MaxApprovalFields || !a.FieldsTruncated {
		t.Fatalf("fields %d, truncated=%v", len(a.Fields), a.FieldsTruncated)
	}
	for _, f := range a.Fields {
		if len(f.Name) > MaxApprovalNameBytes || len(f.Value) > MaxApprovalValueBytes || !f.Truncated {
			t.Fatalf("unbounded field %d/%d truncated=%v", len(f.Name), len(f.Value), f.Truncated)
		}
	}
	b, _ := json.Marshal(a)
	if len(b) > 16<<10 {
		t.Fatalf("presentation is %d bytes", len(b))
	}
}

func TestApprovalStripsControlAndFormatCharacters(t *testing.T) {
	a := BuildApproval(postFacts("https://example.com/x", "application/x-www-form-urlencoded"), []byte("to=%E2%80%AEevil%0Aline&amount=1"))
	if got := fieldMap(a.Fields)["to"].Value; got != "evilline" {
		t.Fatalf("value = %q", got)
	}
}

// The approval is kept only in the held table and leaves through Approvals:
// List (status) and the public HeldRequest still carry the origin only, and a
// decided, expired or drained request takes its approval with it.
func TestHeldTableApprovalsAreViewerOnlyAndDropped(t *testing.T) {
	table, err := NewHeldTable("session")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0)
	facts := postFacts("https://example.com/apply?ref="+sentinel+"x", "application/x-www-form-urlencoded")
	h, err := table.Hold(PausedRequest{SessionID: "s", RequestID: "r1"}, facts, []byte("name=Ada&password="+sentinel), 1, now, true)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := json.Marshal(table.List(now))
	if strings.Contains(string(pub), "apply") || strings.Contains(string(pub), "Ada") || strings.Contains(string(pub), "ref") {
		t.Fatalf("status rendering carries approval details: %s", pub)
	}
	if got := table.Approvals(now, 2); len(got) != 0 {
		t.Fatalf("another browser generation read the approval: %+v", got)
	}
	approvals := table.Approvals(now, 1)
	if len(approvals) != 1 || approvals[0].EffectID != h.EffectID || approvals[0].Path != "/apply" || !approvals[0].ExpiresAt.Equal(h.ExpiresAt) {
		t.Fatalf("approvals = %+v", approvals)
	}
	if f := fieldMap(approvals[0].Fields); f["name"].Value != "Ada" || !f["password"].Masked {
		t.Fatalf("fields = %+v", approvals[0].Fields)
	}
	if _, err := table.Decide(h.EffectID, 1, now); err != nil {
		t.Fatal(err)
	}
	if got := table.Approvals(now, 1); len(got) != 0 {
		t.Fatalf("decided approval kept: %+v", got)
	}
	if _, err := table.Hold(PausedRequest{SessionID: "s", RequestID: "r2"}, facts, nil, 1, now, false); err != nil {
		t.Fatal(err)
	}
	if got := table.Approvals(now.Add(31*time.Second), 1); len(got) != 0 {
		t.Fatalf("expired approval shown: %+v", got)
	}
	table.Expire(now.Add(31 * time.Second))
	if _, err := table.Hold(PausedRequest{SessionID: "s", RequestID: "r3"}, facts, nil, 1, now, true); err != nil {
		t.Fatal(err)
	}
	table.Drain()
	if got := table.Approvals(now, 1); len(got) != 0 {
		t.Fatalf("drained approval kept: %+v", got)
	}
}

// Credentials hidden behind another name, a nested encoding, a numbered field,
// an invisible character or the path are masked too.
func TestApprovalMasksDisguisedCredentials(t *testing.T) {
	jwt := "eyJhbGciOiJIUzI1NiJ9." + strings.Repeat("QUJD", 60) + ".c2lnbmF0dXJl"
	for _, body := range []string{
		"otp1=" + sentinel, "cvv2=" + sentinel, "cc-number=" + sentinel, "creditcard=" + sentinel,
		"pass%E2%80%8Bword=" + sentinel, sentinel, "a=1&" + sentinel, "note=%zz" + sentinel,
		"next=https%3A%2F%2Fexample.com%2F%3Ftoken%3D" + sentinel,
		"next=https%253A%252F%252Fexample.com%252F%253Ftoken%253D" + sentinel,
		"variables=%7B%22password%22%3A%22" + sentinel + "%22%7D", "a=1;password=" + sentinel,
		"pw=" + sentinel, "userpwd=" + sentinel, "newpass=" + sentinel, "pincode=" + sentinel, "PINCode=" + sentinel,
		"PINnumber=" + sentinel, "userpin=" + sentinel, "otpcode=" + sentinel, "OTPCode=" + sentinel, "smscode=" + sentinel,
		"authcode=" + sentinel, "cardno=" + sentinel, "privatekey=" + sentinel, "accesskey=" + sentinel,
		"name=password&value=" + sentinel, "value=" + sentinel + "&name=userpwd", "label=Your+new+password&value=" + sentinel,
		"value=" + sentinel + strings.Repeat("&a=1", MaxApprovalFields) + "&name=password",
		"data=" + url.QueryEscape(`{"name":"password","value":"`+sentinel+`"}`),
		"data=" + url.QueryEscape(`["password","`+sentinel+`"]`),
		"data=" + url.QueryEscape(`{"name":"p\u0061ssword","value":"`+sentinel+`"}`),
		"data=" + url.QueryEscape("name=password&value="+sentinel),
		"data=" + url.QueryEscape("5% "+url.QueryEscape("name=password&value="+sentinel)),
	} {
		a := BuildApproval(postFacts("https://example.com/x?"+body, "application/x-www-form-urlencoded"), []byte(body))
		if b, _ := json.Marshal(a); strings.Contains(string(b), sentinel) || len(a.Fields) == 0 {
			t.Errorf("%q: %s", body, b)
		}
	}
	a := BuildApproval(postFacts("https://example.com/reset/"+jwt+"/a;jsessionid="+sentinel, "application/json"), []byte(`{"`+jwt+`":1}`))
	if b, _ := json.Marshal(a); a.Path != "/reset/[masked]/[masked]" || strings.Contains(string(b), "QUJD") {
		t.Errorf("path or name: %s", b)
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("blob", jwt)
	_ = mw.Close()
	a = BuildApproval(postFacts("https://example.com/x", mw.FormDataContentType()), buf.Bytes())
	if len(a.Fields) != 1 || !a.Fields[0].Masked {
		t.Errorf("long multipart token shown: %+v", a.Fields)
	}
	for _, body := range []string{
		`{"fields":[{"name":"password","value":"` + sentinel + `"}]}`,
		`{"name":"password","value":"` + sentinel + `"}`,
		`{"value":"` + sentinel + `","name":"PINCode"}`,
		`{"value":{"raw":["` + sentinel + `"]},"name":"password"}`,
		`{"field":{"name":"password"},"value":"` + sentinel + `"}`,
		`{"pair":["password","` + sentinel + `"]}`,
		`{"names":["user","password"],"values":["bob","` + sentinel + `"]}`,
		`{"data":"{\"name\":\"password\",\"value\":\"` + sentinel + `\"}"}`,
	} {
		a := BuildApproval(postFacts("https://example.com/x", "application/json"), []byte(body))
		if b, _ := json.Marshal(a); a.BodyFormat != BodyJSON || len(a.Fields) == 0 || strings.Contains(string(b), sentinel) {
			t.Errorf("%s: %s", body, b)
		}
	}
	buf.Reset()
	mw = multipart.NewWriter(&buf)
	_ = mw.WriteField("name", "password")
	_ = mw.WriteField("value", sentinel)
	_ = mw.Close()
	pairs := buf.String()
	for _, body := range []string{pairs, strings.ReplaceAll(pairs, `name="value"`, `x="y"`), strings.ReplaceAll(strings.ReplaceAll(pairs, `name="value"`, `x="y"`), "password", "Ada")} {
		a := BuildApproval(postFacts("https://example.com/x", mw.FormDataContentType()), []byte(body))
		if b, _ := json.Marshal(a); len(a.Fields) != 2 || strings.Contains(string(b), sentinel) {
			t.Errorf("multipart: %s", b)
		}
	}
	for path, want := range map[string]string{
		"/reset/0123456789abcdef0123456789abcdef": "/reset/[masked]",
		"/token/" + sentinel + "/done":            "/token/[masked]/done",
		"/blog/top-10-places-to-visit-in-2026":    "/blog/top-10-places-to-visit-in-2026",
	} {
		if got := maskPath(path); got != want {
			t.Errorf("path %s = %s, want %s", path, got, want)
		}
	}
	for _, v := range []string{"4111111111111111", "pay 4111 1111 1111 1111 123", "4111-1111-1111-1111"} {
		if !field("n", v).Masked {
			t.Errorf("card number shown: %s", v)
		}
	}
	// An ordinary form stays readable, or the human cannot decide on it.
	form := BuildApproval(postFacts("https://example.com/x", "application/x-www-form-urlencoded"),
		[]byte("shipping_address=12+Main+St&country=Philippines&email=kpinto%40example.com&site=https%3A%2F%2Fexample.com%2Fa&phone=415-555-0100"))
	for _, f := range form.Fields {
		if f.Masked {
			t.Errorf("ordinary field masked: %+v", f)
		}
	}
	plain := field("comment", "meet at 10:30, 50% off")
	if plain.Masked || plain.Value != "meet at 10:30, 50% off" {
		t.Errorf("ordinary text masked: %+v", plain)
	}
}
