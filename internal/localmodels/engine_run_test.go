package localmodels

import (
	"reflect"
	"testing"
)

func TestWindowsEngineRunArgsFixLoopbackAuthAndDisableTools(t *testing.T) {
	got, err := WindowsEngineRunArgs(`C:\models\model.gguf`, `C:\private\key.txt`, 41987)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"--model", `C:\models\model.gguf`,
		"--host", "127.0.0.1",
		"--port", "41987",
		"--api-key-file", `C:\private\key.txt`,
		"--cors-origins", "localhost",
		"--no-cors-credentials", "--no-webui", "--no-agent", "--no-ui-mcp-proxy",
		"--ctx-size", "32768",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("WindowsEngineRunArgs() = %q, want %q", got, want)
	}
}
