package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/notify"
	"github.com/spf13/pflag"
)

// isolateNotifyCmd snapshots every flag on the shared notifyCmd (value and
// Changed bit) and restores all of them, plus the command's output writers,
// when the test ends. Resetting only some flags would let another flag's
// Changed state leak into later cmd tests.
func isolateNotifyCmd(t *testing.T) {
	t.Helper()
	type saved struct {
		value   string
		changed bool
	}
	snap := map[string]saved{}
	notifyCmd.Flags().VisitAll(func(f *pflag.Flag) {
		snap[f.Name] = saved{f.Value.String(), f.Changed}
	})
	restore := func() {
		notifyCmd.Flags().VisitAll(func(f *pflag.Flag) {
			s, ok := snap[f.Name]
			if !ok {
				return
			}
			if err := f.Value.Set(s.value); err != nil {
				t.Errorf("restore flag %s: %v", f.Name, err)
			}
			f.Changed = s.changed
		})
	}
	t.Cleanup(func() {
		restore()
		notifyCmd.SetOut(nil)
		notifyCmd.SetErr(nil)
	})
	// Start from the registered defaults, not whatever an earlier test left.
	resetNotifyFlags(t)
}

// resetNotifyFlags returns every notifyCmd flag to its default between
// subtests.
func resetNotifyFlags(t *testing.T) {
	t.Helper()
	notifyCmd.Flags().VisitAll(func(f *pflag.Flag) {
		if err := f.Value.Set(f.DefValue); err != nil {
			t.Fatalf("reset flag %s: %v", f.Name, err)
		}
		f.Changed = false
	})
}

func TestNotifyFlagParsing(t *testing.T) {
	isolateNotifyCmd(t)
	if notifyCmd.Flags().Lookup("channel") == nil || notifyCmd.Flags().Lookup("severity") == nil {
		t.Fatal("notify delivery flags are not registered")
	}

	cases := []struct {
		name, channel, severity string
		args                    []string
		wantError               string
	}{
		{name: "defaults", args: []string{"--title", "Heads up", "--body", "Job finished"}},
		{name: "telegram critical", args: []string{"--title", "Action", "--body", "Review", "--channel", "telegram", "--severity", "critical"}, channel: "telegram", severity: "critical"},
		{name: "push info", args: []string{"--title", "Notice", "--body", "Ready", "--channel", "push", "--severity", "info"}, channel: "push", severity: "info"},
		{name: "push warning", args: []string{"--title", "Warning", "--body", "Review", "--channel", "push", "--severity", "warning"}, channel: "push", severity: "warning"},
		{name: "invalid channel", args: []string{"--title", "a", "--body", "b", "--channel", "email"}, wantError: "--channel must be push or telegram"},
		{name: "empty channel", args: []string{"--title", "a", "--body", "b", "--channel", ""}, wantError: "--channel must be push or telegram"},
		{name: "invalid severity", args: []string{"--title", "a", "--body", "b", "--severity", "urgent"}, wantError: "--severity must be info, warning, or critical"},
		{name: "empty severity", args: []string{"--title", "a", "--body", "b", "--severity", ""}, wantError: "--severity must be info, warning, or critical"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetNotifyFlags(t)
			if err := notifyCmd.ParseFlags(tc.args); err != nil {
				t.Fatalf("parse registered flags: %v", err)
			}
			got, err := notifyRequestFromFlags(notifyCmd)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("error = %v, want %q", err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("notifyRequestFromFlags: %v", err)
			}
			if got.Channel != notify.Channel(tc.channel) || got.Severity != notify.Severity(tc.severity) {
				t.Fatalf("channel and severity = %q, %q; want %q, %q", got.Channel, got.Severity, tc.channel, tc.severity)
			}
			if got.Title == "" || got.Body == "" {
				t.Fatalf("registered title/body flags were not parsed: %+v", got)
			}
		})
	}
}

// TestRunNotifyEndToEnd drives runNotify through parsed flags, a stubbed
// device config and a fake backend: the Telegram success path prints the
// handoff line and exits 0, and a flag validation error exits nonzero before
// any device config read or request.
func TestRunNotifyEndToEnd(t *testing.T) {
	isolateNotifyCmd(t)

	var gotBody map[string]any
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &gotBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	configReads := 0
	prev := notifyDeviceConfigFn
	notifyDeviceConfigFn = func() *DeviceConfig {
		configReads++
		return &DeviceConfig{DeviceAPIToken: "test-token", APIBaseURL: srv.URL}
	}
	t.Cleanup(func() { notifyDeviceConfigFn = prev })

	run := func(t *testing.T, args ...string) (int, string, string) {
		t.Helper()
		resetNotifyFlags(t)
		var out, errOut bytes.Buffer
		notifyCmd.SetOut(&out)
		notifyCmd.SetErr(&errOut)
		if err := notifyCmd.ParseFlags(args); err != nil {
			t.Fatalf("parse flags: %v", err)
		}
		return runNotify(notifyCmd), out.String(), errOut.String()
	}

	t.Run("telegram success", func(t *testing.T) {
		calls, configReads, gotBody = 0, 0, nil
		code, out, errOut := run(t, "--title", "Action", "--body", "Check the node", "--channel", "telegram", "--severity", "critical")
		if code != 0 {
			t.Fatalf("exit = %d, stderr = %q", code, errOut)
		}
		if !strings.Contains(out, "Telegram notification handed off by backend (HTTP 202).") {
			t.Fatalf("stdout = %q", out)
		}
		if calls != 1 || gotBody["channel"] != "telegram" || gotBody["severity"] != "critical" || gotBody["title"] != "Action" {
			t.Fatalf("calls = %d, body = %v", calls, gotBody)
		}
	})

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"invalid channel", []string{"--title", "a", "--body", "b", "--channel", "email"}, "--channel must be push or telegram"},
		{"empty severity", []string{"--title", "a", "--body", "b", "--severity", ""}, "--severity must be info, warning, or critical"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, configReads = 0, 0
			code, out, errOut := run(t, tc.args...)
			if code == 0 {
				t.Fatalf("exit = 0, want nonzero; stdout = %q", out)
			}
			if !strings.Contains(errOut, tc.want) {
				t.Fatalf("stderr = %q, want %q", errOut, tc.want)
			}
			if calls != 0 || configReads != 0 {
				t.Fatalf("validation failure reached config read (%d) or backend (%d)", configReads, calls)
			}
		})
	}
}
