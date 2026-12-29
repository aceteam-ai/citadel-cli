package localviewer

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

func TestSetupStateReportsTheAppHost(t *testing.T) {
	for _, app := range []bool{true, false} {
		srv := New(Config{TokenDir: t.TempDir(), Setup: &SetupConfig{}, AppHosted: app})
		w := httptest.NewRecorder()
		srv.handleSetupState(w, httptest.NewRequest(http.MethodGet, "/api/setup/state", nil))
		if got := strings.Contains(w.Body.String(), `"host":"app"`); got != app {
			t.Errorf("app hosted %t: %s", app, w.Body)
		}
	}
}

// The page reads the connection and the worker from the state, on load, with
// no enrollment from this page and no parsing of the doctor's text.
func TestSetupPageUsesStructuredState(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node unavailable")
	}
	src, err := assets.ReadFile("assets/setup.js")
	if err != nil {
		t.Fatal(err)
	}
	script := setupFixture + `
let copied = "";
context.navigator = {clipboard:{writeText:async v=>{copied=v}}};
const text = id => element(id).textContent;
const poll = async()=>{await timers.get(5000)(); await settle()};
(async()=>{
  Object.assign(state, {disconnect_available:true, version:"9.9.9", host:"app",
    connection:{registered:true, node_name:"demo-node", org_name:"Demo Org"},
    worker:{running:false, autostart:"off"},
    checks:[{id:"worker", what:"Worker", status:"ok", tone:"ok", detail:"SYNTHETIC RAW DETAIL"},
      {id:"autostart", what:"Autostart", status:"ok", tone:"ok", detail:"raw autostart"},
      {id:"server", what:"Server", status:"ok", tone:"ok", detail:"raw server detail",
        display:"https://server.example.test (saved enrollment)"}]});
  vm.runInContext(` + strconv.Quote(string(src)) + `,context);
  await settle();
  assert.equal(text("status-title"),"Connected, not available");
  assert.equal(element("status-action").hidden,true,"no button when this page cannot start the worker");
  assert.equal(element("enroll-start").hidden,true);
  assert.equal(element("disconnect").hidden,false);
  assert.equal(text("enroll-done"),"Connected: \"demo-node\" in Demo Org.");
  assert.equal(text("availability-running"),"Off");
  assert.equal(text("setup-version"),"Version 9.9.9");
  const rows = () => element("checks").children.map(r=>r.textContent);
  assert.match(rows()[0],/^Background worker: Off\./);
  assert.match(rows()[1],/^Startup: Off\./,"the live worker state replaces the last check");
  assert.equal(rows()[2],"Server: OK. https://server.example.test (saved enrollment)");
  assert.ok(!rows().join().includes("SYNTHETIC RAW DETAIL"));
  assert.ok(!rows().join().includes("raw server detail"));

  state.worker={running:true, autostart:"elsewhere"};
  await poll();
  assert.equal(text("status-title"),"Needs attention");
  assert.equal(text("availability-running"),"On");
  assert.equal(element("advanced-autostart").hidden,false);
  assert.match(element("attention-list").children.at(-1)._message.textContent,/different copy/);

  state.worker={running:true, autostart:"on"};
  await poll();
  assert.equal(text("status-title"),"Ready");
  assert.match(text("status-summary"),/^AceTeam agents can use this PC/);
  await element("copy-report").onclick();
  assert.match(copied,/^Citadel 9\.9\.9 \(app\)\n\[ok\] Worker: SYNTHETIC RAW DETAIL\n/);
  assert.match(copied,/Worker now: running, autostart on$/);

  delete state.worker;
  await poll();
  assert.equal(element("availability").hidden,true,"an unknown worker is not reported as off");
  assert.equal(text("status-title"),"Ready");

  state.connection={registered:false};
  state.worker={running:false, autostart:"disabled_by_user"};
  await poll();
  assert.equal(text("status-title"),"Ready","worker state is not a problem on a local-only PC");
  assert.equal(element("enroll-start").hidden,false);
  assert.equal(element("disconnect").hidden,true);
  assert.equal(element("availability").hidden,true);

  state.checks=[{id:"test_launch", what:"Test launch", status:"FAIL", tone:"problem", reason:"policy_blocked"}];
  await poll();
  const row = element("attention-list").children.at(-1);
  assert.match(row._message.textContent,/organization blocks/);
  assert.equal(row._button.textContent,"Show details");
})().catch(e=>{console.error(e);process.exitCode=1});`
	if out, err := runNodeFixture(t, node, script); err != nil {
		t.Fatalf("structured state: %v\n%s", err, out)
	}
}

// When the server stops answering, the desktop app restarts its setup child,
// so the page says so; a browser tab has to be opened again.
func TestSetupLostServerFollowsHost(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node unavailable")
	}
	src, err := assets.ReadFile("assets/setup.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ host, title, summary string }{
		{"app", "Citadel stopped responding", "Restarting it..."},
		{"browser", "This page is no longer connected", "Close this tab and open Citadel again."},
	} {
		script := setupFixture + `
const text = id => element(id).textContent;
const poll = async()=>{await timers.get(5000)(); await settle()};
(async()=>{
  state.host = ` + strconv.Quote(tc.host) + `;
  vm.runInContext(` + strconv.Quote(string(src)) + `,context);
  await settle();
  assert.equal(text("status-title"),"Ready");
  context.fetch = async()=>{throw Error("connection refused")};
  await poll();
  assert.equal(text("status-title"),` + strconv.Quote(tc.title) + `);
  assert.equal(text("status-summary"),` + strconv.Quote(tc.summary) + `);
})().catch(e=>{console.error(e);process.exitCode=1});`
		if out, err := runNodeFixture(t, node, script); err != nil {
			t.Fatalf("host %s: %v\n%s", tc.host, err, out)
		}
	}
}
