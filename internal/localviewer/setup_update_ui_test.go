package localviewer

import (
	"os/exec"
	"strconv"
	"testing"
)

func TestSetupUpdateOffControl(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node unavailable")
	}
	src, err := assets.ReadFile("assets/setup.js")
	if err != nil {
		t.Fatal(err)
	}
	script := `const assert = require("node:assert/strict");
const vm = require("node:vm");
const elements = new Map();
const element = id => {
  if (!elements.has(id)) elements.set(id, {textContent:"", hidden:true, disabled:false,
    replaceChildren(){}, removeAttribute(){}, appendChild(){}, dataset:{},
    set innerHTML(v){throw Error("HTML sink")}});
  return elements.get(id);
};
const timers = new Map(), posts = [], workerPosts = [];
let enabled = true, available = true, refuse = false, updateAvailable = "", workerEnabled = true;
const context = vm.createContext({
  document:{getElementById:element, createElement:()=>element("child")},
  sessionStorage:{getItem:()=>"fake-token"}, window:{confirm:()=>true},
  setInterval:(fn, ms)=>{timers.set(ms, fn);return ms}, clearInterval(){},
  fetch:async(path, options={})=>{
    let ok=true, data;
    if (path === "/api/setup/state") {
      data={max_sessions:1, auto_update:{available, enabled, update_available:updateAvailable, message:enabled?"Updates <on>":"Updates off"}, worker_auto_update:{available:true, enabled:workerEnabled, message:workerEnabled?"Worker automatic updates are on.":"Worker automatic updates are off."}};
    } else if(path === "/api/setup/update/disable" && options.method === "POST") {
      posts.push(JSON.parse(options.body));
      ok=!refuse;
      if(ok) enabled=false;
      data=ok?{ok:true, message:"Updates off"}:{error:"Synthetic failure"};
    } else if(path === "/api/setup/update/worker/disable" && options.method === "POST") {
      workerPosts.push(JSON.parse(options.body));
      workerEnabled=false;
      data={ok:true, message:"Worker automatic updates are off."};
    } else if(path === "/api/setup/update/worker/enable" && options.method === "POST") {
      workerPosts.push(JSON.parse(options.body));
      workerEnabled=true;
      data={ok:true, message:"Worker automatic updates are on."};
    } else throw Error("unexpected request: "+path);
    return {ok, json:async()=>data};
  }
});
const settle=async()=>{for(let i=0;i<6;i++)await new Promise(setImmediate)};
(async()=>{
  vm.runInContext(` + strconv.Quote(string(src)) + `,context);
  await settle();
  assert.equal(element("setup-updates").hidden,false);
  assert.equal(element("setup-updates-off").hidden,false);
  assert.equal(element("setup-updates-state").textContent,"Signed update checks: On. Citadel checks once a day while setup is open.");
  assert.equal(element("worker-updates").hidden,false);
  assert.equal(element("worker-updates-off").hidden,false);
  assert.equal(element("worker-updates-state").textContent,"Worker automatic updates are on.");
  updateAvailable="v2.300.0";
  await timers.get(5000)();
  assert.equal(element("setup-updates-state").textContent,"Signed update available: v2.300.0. Install it with citadel update install.");
  updateAvailable="";
  assert.equal(posts.length,0,"opening the page wrote a preference");
  refuse=true;
  await element("setup-updates-off").onclick();
  assert.equal(enabled,true);
  assert.equal(element("setup-updates-message").textContent,"Synthetic failure");
  assert.equal(element("setup-updates-off").hidden,false);
  refuse=false;
  await element("setup-updates-off").onclick();
  assert.equal(enabled,false);
  assert.equal(element("setup-updates-off").hidden,true);
  assert.equal(element("setup-updates-state").textContent,"Signed update checks: Off.");
  for(let i=0;i<3;i++)await timers.get(5000)();
  assert.equal(enabled,false);
  assert.deepEqual(posts,[{confirm:true},{confirm:true}]);
  await element("worker-updates-off").onclick();
  assert.equal(workerEnabled,false);
  assert.equal(enabled,false,"worker control changed local checks");
  assert.equal(element("worker-updates-on").hidden,false);
  await element("worker-updates-on").onclick();
  assert.equal(workerEnabled,true);
  assert.deepEqual(workerPosts,[{confirm:true},{confirm:true}]);
  available=false;
  enabled=true;
  await timers.get(5000)();
  assert.equal(element("setup-updates-off").hidden,true);
})().catch(e=>{console.error(e);process.exitCode=1});`
	if out, err := runNodeFixture(t, node, script); err != nil {
		t.Fatalf("setup update UI: %v\n%s", err, out)
	}
}
