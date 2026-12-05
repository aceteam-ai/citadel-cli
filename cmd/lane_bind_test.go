package cmd

import "testing"

func TestLaneBindSucceededRequiresBoundToolResult(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"text bound", `{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"{\"status\":\"bound\"}"}]}}`, true},
		{"structured bound", `{"jsonrpc":"2.0","id":2,"result":{"structuredContent":{"status":"bound"}}}`, true},
		{"rejected", `{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"{\"status\":\"rejected\"}"}]}}`, false},
		{"tool error", `{"jsonrpc":"2.0","id":2,"result":{"isError":true,"structuredContent":{"status":"bound"}}}`, false},
		{"rpc error", `{"jsonrpc":"2.0","id":2,"error":{"code":-1,"message":"refused"}}`, false},
		{"missing result", `{"jsonrpc":"2.0","id":2}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := laneBindSucceeded([]byte(tc.raw)); got != tc.want {
				t.Fatalf("laneBindSucceeded = %v, want %v", got, tc.want)
			}
		})
	}
}
