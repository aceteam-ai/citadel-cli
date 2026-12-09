package localviewer

import (
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// The two entries are masked fields, so the page never shows the value back.
func TestSetupPasscodeFieldsAreMasked(t *testing.T) {
	html, err := assets.ReadFile("assets/setup.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"passcode-new", "passcode-confirm"} {
		if !strings.Contains(string(html), `id="`+id+`" type="password"`) {
			t.Errorf("%s is not a password field", id)
		}
	}
}

// Execute the complete setup and permission scripts with a synthetic DOM. The
// dialog must require two matching entries, clear both fields, send the value
// once, and never render it back.
func TestSetupPasscodeDialogTypesTwiceAndNeverRevealsTheValue(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node unavailable")
	}
	setup, err := assets.ReadFile("assets/setup.js")
	if err != nil {
		t.Fatal(err)
	}
	permissions, err := assets.ReadFile("assets/permissions.js")
	if err != nil {
		t.Fatal(err)
	}
	script := `const assert = require("node:assert/strict");
const vm = require("node:vm");
const elements = new Map();
const element = id => {
  if (!elements.has(id)) elements.set(id, {
    textContent: "", hidden: false, checked: false, disabled: false, value: "", open: false,
    dataset: {}, appendChild() {}, replaceChildren() {}, removeAttribute() {}, setAttribute() {},
    showModal() { this.open = true; }, close() { this.open = false; }, focus() {},
    set innerHTML(v) { throw Error("unexpected HTML rendering"); }
  });
  return elements.get(id);
};
const timers = new Map();
let state = {available: true, public_only: true, files: false, shell: false,
  passcode: false, console: false, desktop: false, workspace: "/synthetic/workspace"};
const posts = [];
const context = vm.createContext({
  document: {getElementById: element, createElement: () => element("child")},
  sessionStorage: {getItem: () => "fake-token"},
  window: {},
  setInterval: (fn, ms) => { timers.set(ms, fn); return ms; }, clearInterval() {},
  fetch: async (path, options = {}) => {
    let data;
    let ok = true;
    if (path === "/api/node-permissions") {
      data = {...state};
    } else if (path === "/api/node-passcode") {
      posts.push(JSON.parse(options.body));
      data = {...state, passcode: true};
      state.passcode = true;
    } else if (path === "/api/setup/state") {
      data = {enroll_available: false};
    } else throw Error("unexpected request: " + path);
    return {ok, json: async () => data};
  }
});
const settle = async () => { for (let i = 0; i < 8; i++) await new Promise(setImmediate); };
(async () => {
  vm.runInContext(` + strconv.Quote(string(setup)) + `, context);
  vm.runInContext(` + strconv.Quote(string(permissions)) + `, context);
  await settle();

  const button = element("perm-passcode");
  assert.equal(button.hidden, false);
  assert.equal(button.textContent, "Set passcode...");
  assert.match(element("perm-passcode-state").textContent, /Set a passcode before allowing commands/);

  button.onclick();
  const dialog = element("passcode-dialog");
  assert.equal(dialog.open, true);
  assert.equal(element("passcode-new").value, "");
  assert.equal(element("passcode-confirm").value, "");

  element("passcode-new").value = "2468";
  element("passcode-confirm").value = "9999";
  await element("passcode-save").onclick();
  assert.equal(posts.length, 0, "a mismatch must not send the passcode");
  assert.match(element("passcode-message").textContent, /didn't match/);
  assert.equal(element("passcode-new").value, "");
  assert.equal(element("passcode-confirm").value, "");

  element("passcode-new").value = "2468";
  element("passcode-confirm").value = "2468";
  element("passcode-cancel").onclick();
  assert.equal(dialog.open, false);
  assert.equal(posts.length, 0, "Cancel must not send the passcode");
  assert.equal(element("passcode-new").value, "");
  assert.equal(element("passcode-confirm").value, "");

  button.onclick();
  element("passcode-new").value = "2468";
  element("passcode-confirm").value = "2468";
  await element("passcode-save").onclick();
  await settle();
  assert.deepEqual(posts, [{confirm: true, passcode: "2468"}]);
  assert.equal(dialog.open, false);
  assert.equal(element("passcode-new").value, "");
  assert.equal(element("passcode-confirm").value, "");
  assert.equal(element("perm-passcode-state").textContent, "A passcode is set for this PC.");
  assert.equal(button.textContent, "Set passcode...");

  // Nothing in the page may retain or display the value.
  for (const el of elements.values()) {
    assert.ok(!String(el.value || "").includes("2468"));
    assert.ok(!String(el.textContent || "").includes("2468"));
  }
})().catch(e => { console.error(e); process.exit(1); });`
	if out, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("passcode dialog: %v\n%s", err, out)
	}
}
