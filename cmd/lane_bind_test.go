package cmd

import (
	"testing"

	"github.com/spf13/cobra"
)

func TestLaneBindCommandRecognition(t *testing.T) {
	bind, _, err := rootCmd.Find([]string{"lane", "bind"})
	if err != nil || !isLaneBindCommand(bind) {
		t.Fatalf("registered lane bind command not recognized: %v", err)
	}
	if isLaneBindCommand(rootCmd) || isLaneBindCommand(bind.Parent()) || isLaneBindCommand(nil) {
		t.Fatal("lane bind recognition admitted a different command")
	}
	other := &cobra.Command{Use: "other"}
	other.AddCommand(&cobra.Command{Use: "bind"})
	if isLaneBindCommand(other.Commands()[0]) {
		t.Fatal("unrelated bind command recognized")
	}
}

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
