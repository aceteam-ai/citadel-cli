package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/laneop"
	"github.com/aceteam-ai/citadel-cli/internal/platformhttp"
	"github.com/spf13/cobra"
)

var errLaneBind = errors.New("lane binding refused")

func newLaneBindCommand() *cobra.Command {
	parent := &cobra.Command{Use: "lane", Short: "Bind a harness to its node lane and run lane tasks", Args: cobra.NoArgs}
	parent.AddCommand(&cobra.Command{
		Use: "bind", Short: "Bind this live harness to its node lane", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			device := getDeviceConfigFromFile()
			if device == nil || device.FabricNodeID == "" || device.APIBaseURL == "" ||
				!strings.HasPrefix(device.APIBaseURL, "https://") {
				return errLaneBind
			}
			key := os.Getenv("ACETEAM_API_KEY")
			if key == "" {
				return errLaneBind
			}
			reply, connection, err := laneop.DialBindTicket(cmd.Context(), nodePermissionsDir())
			if errors.Is(err, laneop.ErrBindPIDFDUnsupported) {
				return fmt.Errorf("%w: %v", errLaneBind, err)
			}
			if err != nil {
				return errLaneBind
			}
			defer connection.Close()
			bridge := &mcpBridge{
				apiKey: key, apiURL: strings.TrimRight(device.APIBaseURL, "/"), mcpServer: "aceteam",
				nodeID: device.FabricNodeID,
				httpClient: &http.Client{Timeout: 30 * time.Second,
					Transport: platformhttp.New(device.APIBaseURL, platformhttp.Options{})},
			}
			defer bridge.closeBackendSession()
			initRequest := &jsonRPCRequest{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "initialize",
				Params: json.RawMessage(`{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"citadel-lane-bind","version":"1"}}`)}
			if _, err := bridge.forwardToBackend(initRequest); err != nil {
				return errLaneBind
			}
			params, err := json.Marshal(map[string]any{
				"name": "lane_bind", "arguments": map[string]string{
					"lane": reply.Label, "node_id": device.FabricNodeID, "ticket": reply.Ticket,
				},
			})
			if err != nil {
				return errLaneBind
			}
			response, err := bridge.forwardToBackend(&jsonRPCRequest{
				JSONRPC: "2.0", ID: json.RawMessage("2"), Method: "tools/call", Params: params,
			})
			if err != nil || !laneBindSucceeded(response) {
				return errLaneBind
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "lane bound")
			return nil
		},
	})
	parent.AddCommand(newLaneRunCommand(liveLaneRunDeps()))
	parent.AddCommand(newLaneScoreCommand(liveLaneScoreDeps()))
	parent.AddCommand(newLaneACPRunCommand(liveLaneACPRunDeps()))
	parent.AddCommand(newLaneTaskCommand(liveLaneScoreDeps()))
	return parent
}

func laneBindSucceeded(raw []byte) bool {
	var response struct {
		Error  *jsonRPCError `json:"error"`
		Result struct {
			IsError           bool `json:"isError"`
			StructuredContent struct {
				Status string `json:"status"`
			} `json:"structuredContent"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &response) != nil || response.Error != nil || response.Result.IsError {
		return false
	}
	if response.Result.StructuredContent.Status == "bound" {
		return true
	}
	if len(response.Result.Content) != 1 || response.Result.Content[0].Type != "text" {
		return false
	}
	var result struct {
		Status string `json:"status"`
	}
	return json.Unmarshal([]byte(response.Result.Content[0].Text), &result) == nil && result.Status == "bound"
}

func init() { rootCmd.AddCommand(newLaneBindCommand()) }
