package cmd

import (
	"path/filepath"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/localaudit"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// The type selector/clear and key modifier arguments reach the browser and the
// audit record in the shapes the local classifier checks.
func TestLocalCobrowseTypeAndKeyEditArgs(t *testing.T) {
	ownerDir := t.TempDir()
	fb := newCmdFakeBrowser()
	fb.target = &platform.TargetInfo{Resolved: true, Tag: "input", Entry: true, Editable: true, Name: "Email"}
	rt := newLocalCobrowseRuntime(localCobrowseOptions{ownerDir: func() string { return ownerDir }, browser: fb, policy: allowAllURLs})
	defer rt.close()

	runLocalBridge(t, rt, nil, call(1, "local_cobrowse_start", nil))
	if err := rt.svc.Approve("cb-1", 0); err != nil {
		t.Fatal(err)
	}
	runLocalBridge(t, rt, nil,
		call(2, "local_cobrowse_type", map[string]any{"cobrowse_session": "cb-1", "selector": "#email", "clear": true}),
		call(3, "local_cobrowse_key", map[string]any{"cobrowse_session": "cb-1", "key": "a", "modifiers": platform.ModCtrl}))

	if fb.typeOpts.Selector != "#email" || !fb.typeOpts.Clear {
		t.Fatalf("type options = %+v", fb.typeOpts)
	}
	if fb.keyMods != platform.ModCtrl {
		t.Fatalf("key modifiers = %d", fb.keyMods)
	}

	recs, err := localaudit.Read(filepath.Join(ownerDir, localaudit.DirName), localaudit.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var typ, key bool
	for _, r := range recs {
		if r.ResultingAction != "ok" {
			continue
		}
		switch r.IntendedAction {
		case "type":
			typ = true
			if r.Selector != "#email" || !r.Cleared || r.TextLen != 0 || r.Label != "Email" {
				t.Errorf("type audit record = %+v", r)
			}
		case "key":
			key = true
			if r.Modifiers != platform.ModCtrl {
				t.Errorf("key audit record = %+v", r)
			}
		}
	}
	if !typ || !key {
		t.Fatalf("missing audit records (type=%v key=%v): %+v", typ, key, recs)
	}

	// The tools are advertised with the new arguments.
	tools := newLocalCobrowseTools(rt)
	var typSchema, keySchema map[string]any
	for _, tool := range tools {
		if tool.Name == "local_cobrowse_type" {
			typSchema, _ = tool.InputSchema["properties"].(map[string]any)
		}
		if tool.Name == "local_cobrowse_key" {
			keySchema, _ = tool.InputSchema["properties"].(map[string]any)
		}
	}
	for _, name := range []string{"selector", "clear"} {
		if _, ok := typSchema[name]; !ok {
			t.Errorf("local_cobrowse_type lacks %q", name)
		}
	}
	if _, ok := keySchema["modifiers"]; !ok {
		t.Error("local_cobrowse_key lacks modifiers")
	}
}
