//go:build linux

package cirunner

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestBridgeStdinRejectsMalformedAndOversizedRequests(t *testing.T) {
	for _, input := range []string{"{}", "not-json\n", "{}\n{}\n", strings.Repeat("x", maxHandoffMessage+2) + "\n"} {
		var out bytes.Buffer
		if err := BridgeStdin(context.Background(), strings.NewReader(input), &out); err != nil {
			t.Fatal(err)
		}
		resp, err := decodeResponse(bytes.TrimSuffix(out.Bytes(), []byte{'\n'}))
		if err != nil || resp.OK || resp.Error != "malformed request" {
			t.Fatalf("input size %d: response=%+v err=%v", len(input), resp, err)
		}
	}
}
