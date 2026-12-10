package localviewer

import (
	"os/exec"
	"strings"
	"testing"
)

// TestDeniedSessionWithoutGrantsRenders runs the viewer's grant-text helpers
// under node (skipped when node is absent). A denied session can have no grants
// list at all, so the render path must not assume one (citadel-cli#2070).
func TestDeniedSessionWithoutGrantsRenders(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available")
	}
	src, err := assets.ReadFile("assets/app.js")
	if err != nil {
		t.Fatal(err)
	}
	source := string(src)
	start := strings.Index(source, "  function pausedNotice(s) {")
	end := strings.Index(source, "  function render() {")
	if start < 0 || end <= start {
		t.Fatal("pausedNotice/grantText not found in app.js")
	}
	script := source[start:end] + `
const assert = require("node:assert/strict");
const plain = "Agent writes here are paused for this session.";
assert.equal(pausedNotice({approval:"denied"}), plain);
assert.equal(grantText({approval:"denied"}), plain);
const settled = {approval:"denied", denied_until:"2026-11-08T13:00:00Z"};
assert.ok(grantText(settled).startsWith("Agent writes here are paused for this session until "), grantText(settled));
assert.equal(pausedNotice(settled), grantText(settled));
assert.ok(grantText({approval:"approved", domain:"a.test", grant_expires_at:"2026-11-08T13:00:00Z"}).startsWith("AI actions allowed on a.test until "));
`
	if out, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("denied render: %v %s", err, out)
	}
}
