package effectguard

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"reflect"
	"strings"
	"testing"
)

func TestPreviewFormFieldNames(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, body string
		want                    []string
	}{
		{"urlencoded", "application/x-www-form-urlencoded; charset=UTF-8", "email=private%40example.test&csrf_token=secret&email=again", []string{"csrf_token", "email"}},
		{"encoded name", "application/x-www-form-urlencoded", "first+name=value", []string{"first name"}},
		{"json is not a form", "application/json", `{"password":"secret"}`, nil},
		{"json with form content type", "application/x-www-form-urlencoded", `{"password":"secret"}`, nil},
		{"json with equals in form content type", "application/x-www-form-urlencoded", `{"password":"abc=def"}`, nil},
		{"raw control in value", "application/x-www-form-urlencoded", "field=secret\nvalue", nil},
		{"raw token with form content type", "application/x-www-form-urlencoded", "private-token", nil},
		{"valueless second segment", "application/x-www-form-urlencoded", "name=value&private-token", nil},
		{"empty segment", "application/x-www-form-urlencoded", "name=value&", nil},
		{"semicolon separator", "application/x-www-form-urlencoded", "name=value;private-token", nil},
		{"unknown encoding", "", "password=secret", nil},
		{"malformed escape", "application/x-www-form-urlencoded", "name=%zz", nil},
		{"malformed name escape", "application/x-www-form-urlencoded", "na%zzme=value", nil},
		{"oversized", "application/x-www-form-urlencoded", "name=" + strings.Repeat("x", maxPreviewBodyBytes), nil},
		{"oversized name", "application/x-www-form-urlencoded", strings.Repeat("x", maxPreviewFieldBytes+1) + "=value", nil},
		{"control name", "application/x-www-form-urlencoded", "bad%0Aname=value", nil},
		{"format name", "application/x-www-form-urlencoded", "bad%E2%80%AEname=value", nil},
		{"line separator name", "application/x-www-form-urlencoded", "bad%E2%80%A8name=value", nil},
		{"paragraph separator name", "application/x-www-form-urlencoded", "bad%E2%80%A9name=value", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := previewFormFieldNames(tc.contentType, []byte(tc.body)); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("names = %q, want %q", got, tc.want)
			}
		})
	}
	var many strings.Builder
	for i := 0; i <= maxPreviewFields; i++ {
		if i > 0 {
			many.WriteByte('&')
		}
		fmt.Fprintf(&many, "field%d=value", i)
	}
	if got := previewFormFieldNames("application/x-www-form-urlencoded", []byte(many.String())); got != nil {
		t.Fatalf("too many fields yielded names: %q", got)
	}
}

func TestPreviewMultipartFormNamesWithoutValuesOrFileNames(t *testing.T) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	f, err := w.CreateFormField("name")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte("private value"))
	f, err = w.CreateFormFile("attachment", "private-filename.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte("file content"))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got := previewFormFieldNames(w.FormDataContentType(), body.Bytes()); !reflect.DeepEqual(got, []string{"attachment", "name"}) {
		t.Fatalf("multipart names = %q", got)
	}
	if got := previewFormFieldNames("multipart/form-data", body.Bytes()); got != nil {
		t.Fatalf("missing boundary yielded names: %q", got)
	}
	if got := previewFormFieldNames(w.FormDataContentType(), []byte("--"+w.Boundary()+"--\r\n")); got != nil {
		t.Fatalf("empty multipart body yielded names: %q", got)
	}
}
