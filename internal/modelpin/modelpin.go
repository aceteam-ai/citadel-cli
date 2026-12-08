// Package modelpin reads the model a JSON request names, strictly enough that a
// gateway enforcing a pinned model and the upstream reading the same body cannot
// disagree about which model was asked for.
package modelpin

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// Requested returns the top-level "model" string of a JSON object. It reports
// false when the body is not exactly one object, has no key spelled exactly
// "model", has that key (in any letter case) more than once, has a non-string
// value, or has anything but whitespace after the object: each of those is
// something the peer could read differently from what was checked.
func Requested(body []byte) (string, bool) {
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
			if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				return "", false
			}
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
