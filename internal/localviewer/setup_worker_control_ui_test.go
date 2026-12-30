package localviewer

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// The state carries worker_control only when both hooks are wired.
func TestSetupStateReportsWorkerControl(t *testing.T) {
	run := func() (SetupActionResult, error) { return SetupActionResult{OK: true}, nil }
	for _, c := range []struct {
		cfg  SetupConfig
		want bool
	}{
		{SetupConfig{}, false},
		{SetupConfig{PauseWorker: run}, false},
		{SetupConfig{ResumeWorker: run}, false},
		{SetupConfig{PauseWorker: run, ResumeWorker: run}, true},
	} {
		cfg := c.cfg
		srv := New(Config{TokenDir: t.TempDir(), Setup: &cfg})
		w := httptest.NewRecorder()
		srv.handleSetupState(w, httptest.NewRequest(http.MethodGet, "/api/setup/state", nil))
		if got := strings.Contains(w.Body.String(), `"worker_control":true`); got != c.want {
			t.Errorf("pause %t resume %t: %s", cfg.PauseWorker != nil, cfg.ResumeWorker != nil, w.Body)
		}
	}
}

// Pause shows only for a running worker, Resume only for a stopped one, both
// only on a connected PC whose worker state is known; Pause asks first.
func TestSetupPagePausesAndResumesTheWorker(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node unavailable")
	}
	src, err := assets.ReadFile("assets/setup.js")
	if err != nil {
		t.Fatal(err)
	}
	script := setupFixture + `
const posts = [];
const baseFetch = context.fetch;
context.fetch = async(path, options={})=>{
  if(options.method!=="POST") return baseFetch(path, options);
  posts.push([path, JSON.parse(options.body)]);
  if(path==="/api/setup/worker/pause") state.worker.running=false;
  if(path==="/api/setup/worker/resume") state.worker.running=true;
  return {ok:true, json:async()=>({ok:true, message:"Done here."})};
};
Object.assign(element("setup-dialog"), {showModal(){}, close(){}, setAttribute(){}});
const answer = async(pending, id)=>{await settle(); element(id).onclick(); await pending; await settle()};
(async()=>{
  Object.assign(state, {worker_control:true, connection:{registered:true, node_name:"demo-node"},
    worker:{running:true, autostart:"on"}});
  vm.runInContext(` + strconv.Quote(string(src)) + `,context);
  await settle();
  assert.equal(element("worker-control").hidden,false);
  assert.equal(element("worker-pause").hidden,false);
  assert.equal(element("worker-resume").hidden,true);

  await answer(element("worker-pause").onclick(), "dialog-cancel");
  assert.equal(posts.length,0,"cancel sends nothing");
  await answer(element("worker-pause").onclick(), "dialog-confirm");
  assert.deepEqual(posts.at(-1),["/api/setup/worker/pause",{confirm:true}]);
  assert.equal(element("worker-control-message").textContent,"Done here.");
  assert.equal(element("worker-pause").hidden,true);
  assert.equal(element("worker-resume").hidden,false);

  await element("worker-resume").onclick();
  await settle();
  assert.deepEqual(posts.at(-1),["/api/setup/worker/resume",{confirm:true}]);
  assert.equal(element("worker-pause").hidden,false);

  delete state.worker;
  await timers.get(5000)(); await settle();
  assert.equal(element("worker-pause").hidden,true,"no control for an unknown worker");
  assert.equal(element("worker-resume").hidden,true);

  state.worker={running:false, autostart:"off"};
  state.worker_control=false;
  await timers.get(5000)(); await settle();
  assert.equal(element("worker-control").hidden,true,"no control when the server does not wire it");

  state.worker_control=true;
  state.connection={registered:false};
  await timers.get(5000)(); await settle();
  assert.equal(element("worker-resume").hidden,true,"no control on a local-only PC");
})().catch(e=>{console.error(e);process.exitCode=1});`
	if out, err := runNodeFixture(t, node, script); err != nil {
		t.Fatalf("worker control: %v\n%s", err, out)
	}
}
