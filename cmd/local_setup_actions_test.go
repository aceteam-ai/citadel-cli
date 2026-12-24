package cmd

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/update"
)

func (f *setupFixture) post(path, body string) (int, string) {
	f.t.Helper()
	r := f.do("POST", path, body, f.good(), true)
	b, _ := io.ReadAll(r.Body)
	return r.StatusCode, string(b)
}

func TestSetupReplaceNeedsTheSecondConfirmation(t *testing.T) {
	for _, tc := range []struct{ app, file, orig, keep string }{
		{"copilot", ".copilot/mcp-config.json", `{"mcpServers":{"citadel":{"command":"old"},"other":{"command":"x"}}}`, `"other"`},
		{"codex", ".codex/config.toml", "model = \"m\"\n\n[mcp_servers.citadel]\ncommand = \"old\"\n", `model = "m"`},
	} {
		t.Run(tc.app, func(t *testing.T) {
			f := newSetupFixture(t)
			path := filepath.Join(f.home, filepath.FromSlash(tc.file))
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.orig), 0o600); err != nil {
				t.Fatal(err)
			}
			route, p := "/api/setup/connect/"+tc.app, jsonString(path)
			unchanged := func(when string) {
				t.Helper()
				if b, _ := os.ReadFile(path); string(b) != tc.orig {
					t.Fatalf("%s changed the file: %s", when, b)
				}
			}
			if code, body := f.post(route, `{"confirm":true,"path":`+p+`}`); code != 200 || !strings.Contains(body, `"outcome":"declined"`) {
				t.Fatalf("plain connect: %d %s", code, body)
			}
			unchanged("a plain connect")
			for _, confirm := range []string{``, `,"confirm_replace":"/elsewhere"`} {
				if code, _ := f.post(route, `{"confirm":true,"replace":true,"path":`+p+confirm+`}`); code != http.StatusBadRequest {
					t.Fatalf("replace with %q: %d", confirm, code)
				}
			}
			if code, _ := f.post(route, `{"confirm":true,"replace":true,"path":"/x","confirm_replace":"/x"}`); code != http.StatusConflict {
				t.Fatalf("a path other than the app's own: %d", code)
			}
			unchanged("a refused replace")

			full := `{"confirm":true,"replace":true,"path":` + p + `,"confirm_replace":` + p + `}`
			if err := f.enroller.beginAction(); err != nil {
				t.Fatal(err)
			}
			if code, _ := f.post(route, full); code != http.StatusConflict {
				t.Fatalf("replace during another action: %d", code)
			}
			f.enroller.endAction()
			unchanged("a busy replace")

			if code, body := f.post(route, full); code != 200 || !strings.Contains(body, `"outcome":"written"`) {
				t.Fatalf("replace: %d %s", code, body)
			}
			got, _ := os.ReadFile(path)
			if strings.Contains(string(got), `"old"`) || !strings.Contains(string(got), tc.keep) {
				t.Fatalf("replaced file: %s", got)
			}
			baks, _ := filepath.Glob(path + ".bak-*")
			if len(baks) != 1 {
				t.Fatalf("backups: %v", baks)
			}
			if b, _ := os.ReadFile(baks[0]); string(b) != tc.orig {
				t.Fatalf("backup: %s", b)
			}
		})
	}
}

func TestSetupReplaceFailureIsFixedCopy(t *testing.T) {
	f := newSetupFixture(t)
	path := filepath.Join(f.home, ".codex", "config.toml")
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	_ = os.WriteFile(path, []byte("not toml ["), 0o600)
	p := jsonString(path)
	code, body := f.post("/api/setup/connect/codex", `{"confirm":true,"replace":true,"path":`+p+`,"confirm_replace":`+p+`}`)
	if code != http.StatusConflict || !strings.Contains(body, "nothing was changed") || strings.Contains(body, "TOML") {
		t.Fatalf("%d %s", code, body)
	}
}

func TestSetupTurnOnUpdates(t *testing.T) {
	st, capable, writes := update.State{AutoUpdateConfigured: true}, false, 0
	d := &setupUpdateDeps{
		state: func() (*update.State, error) { c := st; return &c, nil },
		capability: func() update.SelfUpdateCapability {
			if capable {
				return update.SelfUpdateCapability{State: update.SelfUpdateAvailable}
			}
			return update.SelfUpdateCapability{State: update.SelfUpdatePrivileged}
		},
		chooseOn: func() error { writes++; st.AutoUpdate = true; return nil },
	}
	f := newSetupFixture(t, d)
	if code, _ := f.post("/api/setup/update/enable", `{}`); code != http.StatusBadRequest || writes != 0 {
		t.Fatalf("unconfirmed: %d, %d writes", code, writes)
	}
	if code, body := f.post("/api/setup/update/enable", `{"confirm":true}`); code != http.StatusConflict || writes != 0 || !strings.Contains(body, "can't update itself") {
		t.Fatalf("incapable: %d %s, %d writes", code, body, writes)
	}
	capable = true
	if code, body := f.post("/api/setup/update/enable", `{"confirm":true}`); code != 200 || writes != 1 || !d.view().Enabled {
		t.Fatalf("an explicit choice replaces a saved off: %d %s", code, body)
	}
	d.chooseOn = func() error { return errors.New("private detail") }
	if _, body := f.post("/api/setup/update/enable", `{"confirm":true}`); strings.Contains(body, "private detail") {
		t.Fatal(body)
	}
}

func TestSetupRevealTakesOnlyKnownNames(t *testing.T) {
	f := newSetupFixture(t)
	codex := filepath.Join(f.home, ".codex", "config.toml")
	for _, tc := range []struct {
		target, shown string
		code          int
	}{
		{"app_settings:codex", codex, 200},
		{"workspace", "/demo/workspace", 200},
		{"log_folder", "/demo/logs", 200},
		{"app_settings:nope", "", http.StatusConflict},
		{"app_settings:../../etc/passwd", "", http.StatusConflict},
		{"/etc/passwd", "", http.StatusConflict},
		{"file:///etc/passwd", "", http.StatusConflict},
	} {
		f.revealed = nil
		code, body := f.post("/api/setup/reveal", `{"confirm":true,"target":`+jsonString(tc.target)+`}`)
		if code != tc.code || strings.Join(f.revealed, ",") != tc.shown {
			t.Errorf("%s: %d %s, shown %v", tc.target, code, body, f.revealed)
		}
	}
	if code, _ := f.post("/api/setup/reveal", `{"target":"workspace"}`); code != http.StatusBadRequest {
		t.Errorf("unconfirmed: %d", code)
	}
	for _, tc := range []struct {
		err  error
		want string
	}{{&fs.PathError{Op: "stat", Path: "/private", Err: fs.ErrNotExist}, revealMissingCopy}, {errors.New("/private"), revealFailedCopy}} {
		f.revealErr = tc.err
		_, body := f.post("/api/setup/reveal", `{"confirm":true,"target":"workspace"}`)
		var got struct{ Error string }
		if json.Unmarshal([]byte(body), &got) != nil || got.Error != tc.want {
			t.Errorf("%v: %s", tc.err, body)
		}
	}
	if setupLogDir("linux") != nil {
		t.Error("linux has no per-user worker log folder")
	}
}
