package meshclient

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// NewPinnedHandler wraps next (the forwarding Handler) for a lane whose target
// peer, and optionally model, are fixed in node config. The target header is
// always overwritten with the lane's value, whatever the request sent. When a
// model is pinned, a request must name exactly that model: a different, missing,
// duplicated or non-string model is refused before anything is resolved or sent.
func NewPinnedHandler(next http.Handler, target, model string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del(TargetHeader)
		r.Header.Set(TargetHeader, target)
		if model != "" && r.Method == http.MethodPost && allowedPaths[r.URL.Path] {
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRequestBytes))
			if err != nil {
				writeErr(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body too large or unreadable")
				return
			}
			if got, ok := requestModel(body); !ok || got != model {
				writeErr(w, http.StatusForbidden, "model_not_permitted", "this endpoint serves one fixed model; name it exactly in \"model\"")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
		}
		next.ServeHTTP(w, r)
	})
}

// requestModel returns the top-level "model" string of a JSON object. It reports
// false when the body is not exactly one object, has no key spelled exactly
// "model", has that key (in any letter case) more than once, has a non-string
// value, or has anything but whitespace after the object: each of those is
// something the peer could read differently from what was checked.
func requestModel(body []byte) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return "", false
	}
	model, seen, exact := "", 0, false
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return "", false
		}
		key, _ := kt.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return "", false
		}
		if strings.EqualFold(key, "model") {
			seen++
			exact = key == "model"
			if err := json.Unmarshal(raw, &model); err != nil {
				return "", false
			}
		}
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return "", false
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", false
	}
	return model, seen == 1 && exact
}
