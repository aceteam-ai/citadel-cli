package jobprivacy

import (
	"errors"
	"strings"
	"testing"
)

func TestObjectPullPayloadAndFailureNeverRetainURL(t *testing.T) {
	privateURL := "https://example.invalid/object?signature=synthetic-secret"
	payload := map[string]any{"url": privateURL, "dest_path": "archive/original.bin"}
	if Payload(ObjectPull, payload) != nil {
		t.Fatal("private payload retained")
	}
	reason := "transfer failed for " + privateURL
	for _, value := range []string{
		Text(ObjectPull, payload, reason),
		Error(ObjectPull, payload, errors.New(reason)).Error(),
		FailureData(ObjectPull, payload, errors.New(reason), map[string]any{"url": privateURL})["error"].(string),
	} {
		if strings.Contains(value, privateURL) || !strings.Contains(value, "[REDACTED]") {
			t.Fatalf("private URL exposed: %q", value)
		}
	}
	if _, ok := FailureData(ObjectPull, payload, errors.New(reason), map[string]any{"url": privateURL})["url"]; ok {
		t.Fatal("failure data retained URL")
	}
}
